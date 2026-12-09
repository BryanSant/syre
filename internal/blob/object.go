package blob

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/gcpauth"
	"github.com/BryanSant/syre/internal/sigv4"
	"github.com/BryanSant/syre/internal/textutil"
)

// Object is a Store in an object storage bucket (docs/design/blobs.md), spoken to with
// the S3 protocol and the standard library only: Amazon S3 and the S3-compatible stores
// (MinIO, Cloudflare R2, Backblaze B2) signed with Signature Version 4 (NewS3), or Google
// Cloud Storage's XML API, which is the same protocol, with a service account's OAuth
// token (NewGCS). A blob is the object
//
//	<prefix>sha256/<64 hex characters>
//
// A put hashes the bytes as it streams them and makes the object visible only once they
// matched the digest: a blob that fits one part is checked in memory before its single
// PUT; a larger one is a multipart upload whose parts are sent as they are read, and it
// is completed (the object appears, whole) only after the last byte matched, else
// aborted (nothing appears). Concurrent puts of one digest write the same bytes: the
// later completion replaces the object with identical content, and a reader sees no
// object or a whole one. Multipart uploads a crash left behind are aborted by Sweep.
//
// What differs from Disk: two concurrent puts of one digest both upload (Disk lets the
// first rename win, and the other's bytes are thrown away, the same work); a replaced
// object's modification time moves forward, which only delays the collector; and a blob
// deleted while a reader has it open may end that reader early (Disk lets it finish).
type Object struct {
	kind      ObjectKind
	endpoint  *url.URL
	bucket    string
	pathStyle bool
	prefix    string
	maxSize   int64
	partSize  int64
	hc        *http.Client
	sign      func(req *http.Request, body []byte) error
	now       func() time.Time
}

var _ Store = (*Object)(nil)

// ObjectKind is the dialect of an object store: how its requests are authorized.
type ObjectKind string

const (
	// ObjectS3: Amazon S3 or an S3-compatible store, Signature Version 4.
	ObjectS3 ObjectKind = "s3"
	// ObjectGCS: Google Cloud Storage's XML API, a service account's bearer token.
	ObjectGCS ObjectKind = "gcs"
)

// DefaultPartSize is the size of a multipart upload's parts, and the largest blob put
// in one request. S3 wants at least 5 MiB for every part but the last.
const DefaultPartSize = 16 << 20

// minPartSize is S3's smallest part (but the last).
const minPartSize = 5 << 20

// staleUpload is how old an unfinished multipart upload must be before Sweep aborts it.
const staleUpload = time.Hour

// S3Config configures an S3 or S3-compatible bucket.
type S3Config struct {
	Bucket string
	// Prefix is put before every key ("" none; a "/" is added when it lacks one).
	Prefix string
	// Endpoint is the store's URL ("": https://s3.<region>.amazonaws.com). MinIO, R2 and
	// B2 give their own.
	Endpoint string
	// Region signs the requests ("": us-east-1; R2 takes "auto").
	Region string
	// PathStyle puts the bucket in the path (https://host/bucket/key) instead of the host
	// name (https://bucket.host/key). MinIO wants it.
	PathStyle bool
	// Credentials sign the requests.
	Credentials sigv4.Credentials
	// MaxSize is the largest blob accepted (0: no limit).
	MaxSize int64
	// HTTP is the client (nil: one with no overall timeout; requests follow their context).
	HTTP *http.Client
}

// GCSConfig configures a Cloud Storage bucket.
type GCSConfig struct {
	Bucket string
	Prefix string
	// Endpoint is the XML API's URL ("": https://storage.googleapis.com).
	Endpoint string
	// ServiceAccount is the account's JSON key; its token is minted with gcpauth and
	// renewed before it expires.
	ServiceAccount gcpauth.ServiceAccount
	MaxSize        int64
	HTTP           *http.Client
}

// NewS3 opens an S3 or S3-compatible bucket as a Store. It makes no request.
func NewS3(c S3Config) (*Object, error) {
	region := cmp.Or(strings.TrimSpace(c.Region), "us-east-1")
	endpoint := strings.TrimSpace(c.Endpoint)
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	o, err := newObject(ObjectS3, endpoint, c.Bucket, c.Prefix, c.PathStyle, c.MaxSize, c.HTTP)
	if err != nil {
		return nil, err
	}
	if c.Credentials.AccessKeyID == "" || c.Credentials.SecretAccessKey == "" {
		return nil, errors.New("the s3 blob store needs an access key id and a secret access key")
	}
	cred := c.Credentials
	o.sign = func(req *http.Request, body []byte) error {
		sum := sha256.Sum256(body)
		req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
		return sigv4.Sign(req, body, cred, region, "s3", o.now())
	}
	return o, nil
}

// NewGCS opens a Cloud Storage bucket as a Store, through its XML API. It makes no
// request; the first one mints a token.
func NewGCS(c GCSConfig) (*Object, error) {
	o, err := newObject(ObjectGCS, cmp.Or(strings.TrimSpace(c.Endpoint), "https://storage.googleapis.com"), c.Bucket, c.Prefix, true, c.MaxSize, c.HTTP)
	if err != nil {
		return nil, err
	}
	if c.ServiceAccount.ClientEmail == "" || c.ServiceAccount.PrivateKey == "" {
		return nil, errors.New("the gcs blob store needs a service account key")
	}
	ts := &tokenSource{account: c.ServiceAccount, hc: o.hc, now: func() time.Time { return o.now() }}
	o.sign = func(req *http.Request, _ []byte) error {
		tok, err := ts.token(req.Context())
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		return nil
	}
	return o, nil
}

func newObject(kind ObjectKind, endpoint, bucket, prefix string, pathStyle bool, maxSize int64, hc *http.Client) (*Object, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("the %s blob store's endpoint %q is not an http(s) URL", kind, endpoint)
	}
	u.Path, u.RawPath = strings.TrimSuffix(u.Path, "/"), ""
	bucket = strings.TrimSpace(bucket)
	if !validBucket(bucket) {
		return nil, fmt.Errorf("the %s blob store's bucket %q is not a bucket name (3 to 63 lower-case letters, digits, '.', '-')", kind, bucket)
	}
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix != "" {
		if !validPrefix(prefix) {
			return nil, fmt.Errorf("the %s blob store's prefix %q may hold letters, digits, '-', '_', '.' and '/' only", kind, prefix)
		}
		prefix += "/"
	}
	if hc == nil {
		hc = defaultObjectClient
	}
	return &Object{kind: kind, endpoint: u, bucket: bucket, pathStyle: pathStyle, prefix: prefix, maxSize: maxSize,
		partSize: DefaultPartSize, hc: hc, now: time.Now}, nil
}

// defaultObjectClient talks to an object store when no client is given: no overall
// timeout (a part may take long to send), but a store that stops answering does not hold
// a Put or Get forever.
var defaultObjectClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	return &http.Client{Transport: tr}
}()

func validBucket(b string) bool {
	if len(b) < 3 || len(b) > 63 {
		return false
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
			return false
		}
	}
	return true
}

func validPrefix(p string) bool {
	if len(p) > 200 || strings.Contains(p, "//") || strings.Contains(p, "..") {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

// Kind is the store's dialect.
func (o *Object) Kind() ObjectKind { return o.kind }

// MaxSize is the largest blob the store accepts (0: no limit).
func (o *Object) MaxSize() int64 { return o.maxSize }

// Location names the bucket and prefix ("s3://bucket/prefix/", "gs://bucket/").
func (o *Object) Location() string {
	scheme := "s3"
	if o.kind == ObjectGCS {
		scheme = "gs"
	}
	return scheme + "://" + o.bucket + "/" + o.prefix
}

// blobsPrefix is where blobs are under the store's prefix.
func (o *Object) blobsPrefix() string { return o.prefix + Algorithm + "/" }

func (o *Object) key(d Digest) string { return o.blobsPrefix() + d.Hex() }

// url is the URL of key (the bucket itself for "") with query q.
func (o *Object) url(key string, q url.Values) string {
	u := *o.endpoint
	if o.pathStyle {
		u.Path += "/" + o.bucket + "/" + key
	} else {
		u.Host = o.bucket + "." + u.Host
		u.Path += "/" + key
	}
	if key == "" && o.pathStyle {
		u.Path = strings.TrimSuffix(u.Path, "/")
	}
	if len(q) > 0 {
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	}
	return u.String()
}

// do sends one request with body (nil: none), authorized. A response the caller does not
// want (not in ok) is read into an error that names the request and the store's answer.
func (o *Object) do(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header, ok ...int) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.url(key, q), rd)
	if err != nil {
		return nil, err
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if err := o.sign(req, body); err != nil {
		return nil, fmt.Errorf("%s blob store: %w", o.kind, err)
	}
	what := cmp.Or(key, "bucket "+o.bucket)
	resp, err := o.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s blob store: %s %s: %w", o.kind, method, what, err)
	}
	for _, s := range ok {
		if resp.StatusCode == s {
			return resp, nil
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	return nil, storeError(o.kind, method, what, resp)
}

// storeError reads a store's error answer (S3's <Error><Code>…<Message>…).
func storeError(kind ObjectKind, method, key string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10)) //nolint:errcheck // what could be read is the message
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	msg := strings.TrimSpace(string(raw))
	if xml.Unmarshal(raw, &e) == nil && e.Code != "" {
		msg = e.Code + ": " + e.Message
	}
	msg = textutil.TruncateBytes(msg, 300)

	return fmt.Errorf("%s blob store: %s %s answered %d: %s", kind, method, key, resp.StatusCode, msg)
}

func (o *Object) Stat(ctx context.Context, d Digest) (Info, error) {
	if _, err := ParseDigest(string(d)); err != nil {
		return Info{}, err
	}
	resp, err := o.do(ctx, http.MethodHead, o.key(d), nil, nil, nil, http.StatusOK)
	if err != nil {
		return Info{}, err
	}
	_ = resp.Body.Close() // a HEAD has no body
	return Info{Digest: d, Size: resp.ContentLength, ModTime: lastModified(resp.Header)}, nil
}

func lastModified(h http.Header) time.Time {
	t, err := http.ParseTime(h.Get("Last-Modified"))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func (o *Object) Delete(ctx context.Context, d Digest) error {
	if _, err := o.Stat(ctx, d); err != nil {
		return err
	}
	resp, err := o.do(ctx, http.MethodDelete, o.key(d), nil, nil, nil, http.StatusNoContent, http.StatusOK)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (o *Object) Put(ctx context.Context, d Digest, size int64, r io.Reader) (Info, error) {
	if _, err := ParseDigest(string(d)); err != nil {
		return Info{}, err
	}
	if o.maxSize > 0 && size > o.maxSize {
		return Info{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, o.maxSize)
	}
	if info, err := o.Stat(ctx, d); err == nil {
		return info, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Info{}, err
	}
	src := io.Reader(ctxReader{ctx: ctx, r: r})
	if o.maxSize > 0 {
		src = io.LimitReader(src, o.maxSize+1)
	}
	h := NewHasher()
	// One buffer, reused for every part: sized for the blob when it is small and its size
	// is known, grown as read otherwise (never a whole part for a small blob).
	var buf bytes.Buffer
	if size >= 0 {
		buf.Grow(int(min(size+1, o.partSize)))
	}
	first, last, err := o.readPart(src, h, &buf)
	if err != nil {
		return Info{}, err
	}
	n := int64(len(first))
	if last {
		if err := o.check(d, size, n, h); err != nil {
			return Info{}, err
		}
		resp, err := o.do(ctx, http.MethodPut, o.key(d), nil, first, http.Header{"Content-Type": {"application/octet-stream"}}, http.StatusOK)
		if err != nil {
			return Info{}, err
		}
		_ = resp.Body.Close() // the answer is its status
		return o.Stat(ctx, d)
	}
	return o.multipart(ctx, d, size, src, h, first, &buf)
}

func (o *Object) PutFile(ctx context.Context, path string, want Digest) (Info, error) {
	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	info, err := o.putOpenFile(ctx, f, want)
	_ = f.Close() // read-only; closed before the remove (Windows)
	if err != nil {
		return Info{}, err
	}
	return info, os.Remove(path)
}

// putOpenFile puts f's bytes, hashing them first when want is unset.
func (o *Object) putOpenFile(ctx context.Context, f *os.File, want Digest) (Info, error) {
	d, size := want, int64(-1)
	if d == "" {
		var err error
		if d, size, err = hashFile(ctx, f, "", o.maxSize); err != nil {
			return Info{}, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return Info{}, err
		}
	}
	return o.Put(ctx, d, size, f)
}

// readPart reads up to a part's bytes from src into buf (emptied first), hashing them,
// and returns them (valid until the next read into buf); last is true when src ended
// within them.
func (o *Object) readPart(src io.Reader, h *Hasher, buf *bytes.Buffer) ([]byte, bool, error) {
	buf.Reset()
	n, err := buf.ReadFrom(io.LimitReader(src, o.partSize))
	if err != nil {
		return nil, false, err
	}
	_, _ = h.Write(buf.Bytes()) // a hash never fails
	return buf.Bytes(), n < o.partSize, nil
}

// check compares what was read with the digest, the announced size and the limit.
func (o *Object) check(d Digest, size, n int64, h *Hasher) error {
	switch {
	case o.maxSize > 0 && n > o.maxSize:
		return fmt.Errorf("%w: more than %d bytes", ErrTooLarge, o.maxSize)
	case size >= 0 && n != size:
		return fmt.Errorf("%w: %d bytes, not the %d announced", ErrDigestMismatch, n, size)
	case h.Digest() != d:
		return fmt.Errorf("%w: the bytes are %s", ErrDigestMismatch, h.Digest())
	}
	return nil
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// multipart uploads a blob larger than a part: every part as it is read, then completes
// the upload only if the bytes matched (else aborts it: nothing appears).
func (o *Object) multipart(ctx context.Context, d Digest, size int64, src io.Reader, h *Hasher, first []byte, buf *bytes.Buffer) (Info, error) {
	key := o.key(d)
	resp, err := o.do(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, []byte{}, http.Header{"Content-Type": {"application/octet-stream"}}, http.StatusOK)
	if err != nil {
		return Info{}, err
	}
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	err = decodeXML(resp, &init)
	if err == nil && init.UploadID == "" {
		err = fmt.Errorf("%s blob store: a multipart upload without an upload id", o.kind)
	}
	if err != nil {
		return Info{}, err
	}
	id := init.UploadID
	abort := func(cause error) (Info, error) {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if aerr := o.abort(actx, key, id); aerr != nil {
			// The upload's parts stay until Sweep aborts it; the put's own error matters.
			slog.Default().Warn("blob store: abort a multipart upload failed", "key", key, "err", aerr)
		}
		return Info{}, cause
	}
	var parts []completePart
	n := int64(0)
	part, last := first, false
	for {
		n += int64(len(part))
		if o.maxSize > 0 && n > o.maxSize {
			return abort(fmt.Errorf("%w: more than %d bytes", ErrTooLarge, o.maxSize))
		}
		if len(part) > 0 || len(parts) == 0 {
			etag, err := o.uploadPart(ctx, key, id, len(parts)+1, part)
			if err != nil {
				return abort(err)
			}
			parts = append(parts, completePart{PartNumber: len(parts) + 1, ETag: etag})
		}
		if last {
			break
		}
		if part, last, err = o.readPart(src, h, buf); err != nil {
			return abort(err)
		}
	}
	if err := o.check(d, size, n, h); err != nil {
		return abort(err)
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name       `xml:"CompleteMultipartUpload"`
		Parts   []completePart `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		return abort(err)
	}
	resp, err = o.do(ctx, http.MethodPost, key, url.Values{"uploadId": {id}}, body, http.Header{"Content-Type": {"application/xml"}}, http.StatusOK)
	if err != nil {
		return abort(err)
	}
	// S3 may answer 200 and put the error in the body.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close() // read
	if err != nil {
		return abort(err)
	}
	var done struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(raw, &done) == nil && done.XMLName.Local == "Error" {
		return abort(fmt.Errorf("%s blob store: complete %s: %s: %s", o.kind, key, done.Code, done.Message))
	}
	return o.Stat(ctx, d)
}

func (o *Object) uploadPart(ctx context.Context, key, id string, number int, part []byte) (string, error) {
	resp, err := o.do(ctx, http.MethodPut, key, url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {id}}, part, nil, http.StatusOK)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close() // the answer is its ETag
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("%s blob store: part %d of %s answered without an ETag", o.kind, number, key)
	}
	return etag, nil
}

func (o *Object) abort(ctx context.Context, key, id string) error {
	resp, err := o.do(ctx, http.MethodDelete, key, url.Values{"uploadId": {id}}, nil, nil, http.StatusNoContent, http.StatusOK)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func decodeXML(resp *http.Response, v any) error {
	defer resp.Body.Close()
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(v); err != nil {
		return fmt.Errorf("blob store: the answer does not read: %w", err)
	}
	return nil
}

func (o *Object) Get(ctx context.Context, d Digest) (io.ReadSeekCloser, Info, error) {
	if _, err := ParseDigest(string(d)); err != nil {
		return nil, Info{}, err
	}
	resp, err := o.do(ctx, http.MethodGet, o.key(d), nil, nil, nil, http.StatusOK)
	if err != nil {
		return nil, Info{}, err
	}
	info := Info{Digest: d, Size: resp.ContentLength, ModTime: lastModified(resp.Header)}
	if info.Size < 0 {
		_ = resp.Body.Close() // unusable without its size
		st, err := o.Stat(ctx, d)
		if err != nil {
			return nil, Info{}, err
		}
		info.Size = st.Size
		return &objectReader{o: o, ctx: ctx, key: o.key(d), size: info.Size}, info, nil
	}
	return &objectReader{o: o, ctx: ctx, key: o.key(d), size: info.Size, body: resp.Body}, info, nil
}

// objectReader reads an object from where it was asked: a seek drops the open answer and
// the next read asks for the rest from there (a Range request).
type objectReader struct {
	o    *Object
	ctx  context.Context
	key  string
	size int64
	pos  int64
	// body is an open answer whose next byte is at bodyAt.
	body   io.ReadCloser
	bodyAt int64
}

func (r *objectReader) Read(p []byte) (int, error) {
	if r.pos >= r.size {
		return 0, io.EOF
	}
	if r.body != nil && r.bodyAt != r.pos {
		_ = r.body.Close() // read no further
		r.body = nil
	}
	if r.body == nil {
		resp, err := r.o.do(r.ctx, http.MethodGet, r.key, nil, nil,
			http.Header{"Range": {"bytes=" + strconv.FormatInt(r.pos, 10) + "-"}}, http.StatusPartialContent, http.StatusOK)
		if err != nil {
			return 0, err
		}
		if resp.StatusCode == http.StatusOK && r.pos > 0 {
			// The store ignored the range: skip to the position.
			if _, err := io.CopyN(io.Discard, resp.Body, r.pos); err != nil {
				_ = resp.Body.Close() // failed
				return 0, err
			}
		}
		r.body, r.bodyAt = resp.Body, r.pos
	}
	n, err := r.body.Read(p)
	r.pos += int64(n)
	r.bodyAt = r.pos
	if errors.Is(err, io.EOF) && r.pos < r.size {
		_ = r.body.Close() // ended early; the next read asks again
		r.body = nil
		if n > 0 {
			return n, nil
		}
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func (r *objectReader) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = r.pos + offset
	case io.SeekEnd:
		abs = r.size + offset
	default:
		return 0, errors.New("blob store: bad whence")
	}
	if abs < 0 {
		return 0, errors.New("blob store: seek before the start")
	}
	r.pos = abs
	return abs, nil
}

func (r *objectReader) Close() error {
	if r.body == nil {
		return nil
	}
	err := r.body.Close()
	r.body = nil
	return err
}

func (o *Object) Walk(ctx context.Context, fn func(Info) error) error {
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {o.blobsPrefix()}, "max-keys": {"1000"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := o.do(ctx, http.MethodGet, "", q, nil, nil, http.StatusOK)
		if err != nil {
			return err
		}
		var page struct {
			Contents []struct {
				Key          string `xml:"Key"`
				Size         int64  `xml:"Size"`
				LastModified string `xml:"LastModified"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		if err := decodeXML(resp, &page); err != nil {
			return err
		}
		for _, c := range page.Contents {
			if err := ctx.Err(); err != nil {
				return err
			}
			hex, ok := strings.CutPrefix(c.Key, o.blobsPrefix())
			if !ok {
				continue
			}
			d, err := ParseDigest(prefix + hex)
			if err != nil {
				continue // not a blob
			}
			t, _ := time.Parse(time.RFC3339Nano, c.LastModified) //nolint:errcheck // a time that does not read is the zero time: the collector takes the blob as old
			if err := fn(Info{Digest: d, Size: c.Size, ModTime: t.UTC()}); err != nil {
				return err
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return nil
		}
		token = page.NextContinuationToken
	}
}

// Check reads the bucket once (a list of at most one blob): an error says the store
// cannot be reached or the credentials are refused.
func (o *Object) Check(ctx context.Context) error {
	resp, err := o.do(ctx, http.MethodGet, "", url.Values{"list-type": {"2"}, "prefix": {o.blobsPrefix()}, "max-keys": {"1"}}, nil, nil, http.StatusOK)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%s blob store: bucket %s does not exist", o.kind, o.bucket)
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// pendingUpload is a multipart upload of a blob that has not been completed or aborted.
type pendingUpload struct {
	Key       string
	UploadID  string
	Initiated time.Time
}

// pending lists the store's multipart uploads of blobs in progress (or left behind).
func (o *Object) pending(ctx context.Context) ([]pendingUpload, error) {
	var out []pendingUpload
	keyMarker, idMarker := "", ""
	for {
		q := url.Values{"uploads": {""}, "prefix": {o.blobsPrefix()}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
			q.Set("upload-id-marker", idMarker)
		}
		resp, err := o.do(ctx, http.MethodGet, "", q, nil, nil, http.StatusOK)
		if err != nil {
			return out, err
		}
		var page struct {
			Uploads []struct {
				Key       string `xml:"Key"`
				UploadID  string `xml:"UploadId"`
				Initiated string `xml:"Initiated"`
			} `xml:"Upload"`
			IsTruncated        bool   `xml:"IsTruncated"`
			NextKeyMarker      string `xml:"NextKeyMarker"`
			NextUploadIDMarker string `xml:"NextUploadIdMarker"`
		}
		if err := decodeXML(resp, &page); err != nil {
			return out, err
		}
		for _, u := range page.Uploads {
			if !strings.HasPrefix(u.Key, o.blobsPrefix()) {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, u.Initiated)
			if err != nil {
				continue // an upload whose start does not read is left alone
			}
			out = append(out, pendingUpload{Key: u.Key, UploadID: u.UploadID, Initiated: at})
		}
		if !page.IsTruncated || page.NextKeyMarker == "" {
			return out, nil
		}
		keyMarker, idMarker = page.NextKeyMarker, page.NextUploadIDMarker
	}
}

// Sweep aborts the multipart uploads of blobs begun more than an hour ago (a put the hub
// did not finish: it stopped), whose parts are stored and billed until then. It returns
// how many it aborted.
func (o *Object) Sweep(ctx context.Context) (int, error) {
	cutoff := o.now().Add(-staleUpload)
	ups, err := o.pending(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, u := range ups {
		if !u.Initiated.Before(cutoff) {
			continue
		}
		if err := o.abort(ctx, u.Key, u.UploadID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// tokenSource keeps a GCS access token, minting a new one five minutes before it expires.
type tokenSource struct {
	account gcpauth.ServiceAccount
	hc      *http.Client
	now     func() time.Time

	mu  sync.Mutex
	tok gcpauth.Token
}

func (t *tokenSource) token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tok.AccessToken != "" && t.now().Before(t.tok.Expires.Add(-5*time.Minute)) {
		return t.tok.AccessToken, nil
	}
	tok, err := t.account.Token(ctx, t.hc, gcpauth.ScopeStorageReadWrite, t.now())
	if err != nil {
		return "", err
	}
	t.tok = tok
	return tok.AccessToken, nil
}
