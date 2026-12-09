// Package objecttest is an in-memory object store for tests: the subset of the S3
// protocol the blob store's Object speaks (HEAD, GET with Range, PUT and DELETE of an
// object; ListObjectsV2; multipart uploads: create, upload a part, complete, abort, list),
// with Signature Version 4 checked as S3 checks it (NewS3) or a bearer token checked as
// Cloud Storage's XML API does (NewGCS, which also serves the token endpoint a service
// account's JWT grant goes to).
package objecttest

import (
	"bytes"
	"crypto/md5" //nolint:gosec // an S3 ETag is the MD5 of the bytes
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/sigv4"
)

// Server is the fake store. Its methods are safe for concurrent use.
type Server struct {
	*httptest.Server
	// Bucket is the one bucket it serves.
	Bucket string
	// Credentials and Region check S3 requests' signatures (NewS3).
	Credentials sigv4.Credentials
	Region      string
	// Token is the bearer token GCS requests must carry (NewGCS); the token endpoint
	// (TokenURL) hands it out.
	Token string

	mu      sync.Mutex
	objects map[string]object
	uploads map[string]*upload
	seq     int
	// Requests counts the requests by method and kind ("PUT part", "GET", ...).
	requests map[string]int
	// Now is the store's clock (Last-Modified, Initiated).
	Now func() time.Time
	// FailPart, when set, fails that part number of every upload.
	FailPart int
	// MaxKeys caps a list page (0: the client's max-keys).
	MaxKeys int
}

type object struct {
	data    []byte
	modTime time.Time
}

type upload struct {
	key       string
	parts     map[int][]byte
	initiated time.Time
}

// NewS3 starts a fake S3 bucket that checks SigV4 with cred in region.
func NewS3(bucket, region string, cred sigv4.Credentials) *Server {
	s := newServer(bucket)
	s.Credentials, s.Region = cred, region
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// NewGCS starts a fake Cloud Storage bucket (XML API) that wants bearer token; its
// TokenURL answers any JWT grant with it.
func NewGCS(bucket, token string) *Server {
	s := newServer(bucket)
	s.Token = token
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func newServer(bucket string) *Server {
	return &Server{Bucket: bucket, objects: map[string]object{}, uploads: map[string]*upload{}, requests: map[string]int{},
		Now: func() time.Time { return time.Now().UTC() }}
}

// TokenURL is the fake OAuth token endpoint (GCS).
func (s *Server) TokenURL() string { return s.URL + "/token" }

// Keys lists the stored objects' keys, sorted.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.objects))
	for k := range s.objects {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Uploads lists the keys of the multipart uploads in progress.
func (s *Server) Uploads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, u := range s.uploads {
		out = append(out, u.key)
	}
	slices.Sort(out)
	return out
}

// Requests returns how many requests of kind the store answered.
func (s *Server) Requests(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[kind]
}

// SetModTime backdates (or forwards) an object's modification time.
func (s *Server) SetModTime(key string, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, ok := s.objects[key]; ok {
		o.modTime = t
		s.objects[key] = o
	}
}

// StartUpload begins a multipart upload of key at t, as a client that never finished.
func (s *Server) StartUpload(key string, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.uploads[strconv.Itoa(s.seq)] = &upload{key: key, parts: map[int][]byte{}, initiated: t}
}

func (s *Server) count(kind string) {
	s.mu.Lock()
	s.requests[kind]++
	s.mu.Unlock()
}

func xmlError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, msg)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" && s.Token != "" {
		s.serveToken(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		xmlError(w, http.StatusBadRequest, "IncompleteBody", err.Error())
		return
	}
	if msg := s.authorize(r, body); msg != "" {
		xmlError(w, http.StatusForbidden, "SignatureDoesNotMatch", msg)
		return
	}
	// Path style: /<bucket>/<key>; virtual host: <bucket>.<host>/<key>.
	p := strings.TrimPrefix(r.URL.Path, "/")
	if host, _, _ := strings.Cut(r.Host, ":"); strings.HasPrefix(host, s.Bucket+".") {
		p = s.Bucket + "/" + p
	}
	bucket, key, _ := strings.Cut(p, "/")
	if bucket != s.Bucket {
		xmlError(w, http.StatusNotFound, "NoSuchBucket", "no bucket "+bucket)
		return
	}
	q := r.URL.Query()
	switch {
	case key == "" && r.Method == http.MethodGet && q.Has("uploads"):
		s.count("GET uploads")
		s.listUploads(w, q)
	case key == "" && r.Method == http.MethodGet:
		s.count("GET list")
		s.list(w, q)
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.count("POST uploads")
		s.initiateUpload(w, key)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		s.count("PUT part")
		s.putPart(w, q, key, body)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		s.count("POST complete")
		s.complete(w, key, q.Get("uploadId"), body)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		s.count("DELETE upload")
		s.abortUpload(w, key, q.Get("uploadId"))
	case r.Method == http.MethodPut:
		s.count("PUT")
		s.mu.Lock()
		s.objects[key] = object{data: body, modTime: s.Now()}
		s.mu.Unlock()
		w.Header().Set("ETag", etag(body))
	case r.Method == http.MethodHead || r.Method == http.MethodGet:
		s.count(r.Method)
		s.getObject(w, r, key)
	case r.Method == http.MethodDelete:
		s.count("DELETE")
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		xmlError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

// serveToken answers an OAuth JWT-bearer token request with s.Token.
func (s *Server) serveToken(w http.ResponseWriter, r *http.Request) {
	s.count("token")
	if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.PostForm.Get("assertion") == "" {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"token_type":"Bearer"}`, s.Token)
}

// initiateUpload begins a multipart upload of key and answers its id.
func (s *Server) initiateUpload(w http.ResponseWriter, key string) {
	s.mu.Lock()
	s.seq++
	id := strconv.Itoa(s.seq)
	s.uploads[id] = &upload{key: key, parts: map[int][]byte{}, initiated: s.Now()}
	s.mu.Unlock()
	fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", s.Bucket, key, id)
}

// putPart stores body as a part of the multipart upload of key, unless
// FailPart refuses it.
func (s *Server) putPart(w http.ResponseWriter, q url.Values, key string, body []byte) {
	n, _ := strconv.Atoi(q.Get("partNumber")) //nolint:errcheck // a bad number is part 0, refused below
	s.mu.Lock()
	u, ok := s.uploads[q.Get("uploadId")]
	fail := s.FailPart != 0 && n == s.FailPart
	if ok && n > 0 && !fail {
		u.parts[n] = body
	}
	s.mu.Unlock()
	switch {
	case !ok || u.key != key:
		xmlError(w, http.StatusNotFound, "NoSuchUpload", "no upload")
	case fail:
		xmlError(w, http.StatusInternalServerError, "InternalError", "part refused")
	case n <= 0:
		xmlError(w, http.StatusBadRequest, "InvalidArgument", "partNumber")
	default:
		w.Header().Set("ETag", etag(body))
	}
}

// abortUpload drops the multipart upload id of key.
func (s *Server) abortUpload(w http.ResponseWriter, key, id string) {
	s.mu.Lock()
	u, ok := s.uploads[id]
	if ok && u.key == key {
		delete(s.uploads, id)
	}
	s.mu.Unlock()
	if !ok {
		xmlError(w, http.StatusNotFound, "NoSuchUpload", "no upload")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// getObject answers a HEAD or GET of key, honouring an open-ended byte Range
// on a GET.
func (s *Server) getObject(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	o, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		xmlError(w, http.StatusNotFound, "NoSuchKey", "no key "+key)
		return
	}
	w.Header().Set("Last-Modified", o.modTime.UTC().Format(http.TimeFormat))
	w.Header().Set("ETag", etag(o.data))
	w.Header().Set("Accept-Ranges", "bytes")
	data, status := o.data, http.StatusOK
	if rg := r.Header.Get("Range"); rg != "" && r.Method == http.MethodGet {
		from, ok := strings.CutPrefix(rg, "bytes=")
		start, err := strconv.ParseInt(strings.TrimSuffix(from, "-"), 10, 64)
		if !ok || !strings.HasSuffix(from, "-") || err != nil || start < 0 || start > int64(len(data)) {
			xmlError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", rg)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		data, status = data[start:], http.StatusPartialContent
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data) // the client may have gone
	}
}

func etag(b []byte) string {
	sum := md5.Sum(b) //nolint:gosec // an S3 ETag is the MD5 of the bytes
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (s *Server) complete(w http.ResponseWriter, key, id string, body []byte) {
	var req struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(body, &req); err != nil {
		xmlError(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.uploads[id]
	if !ok || u.key != key {
		xmlError(w, http.StatusNotFound, "NoSuchUpload", "no upload")
		return
	}
	var data []byte
	for i, p := range req.Parts {
		part, ok := u.parts[p.PartNumber]
		if !ok || p.PartNumber != i+1 || etag(part) != p.ETag {
			// S3 answers 200 with the error in the body.
			fmt.Fprintf(w, "<Error><Code>InvalidPart</Code><Message>part %d</Message></Error>", p.PartNumber)
			return
		}
		data = append(data, part...)
	}
	delete(s.uploads, id)
	s.objects[key] = object{data: data, modTime: s.Now()}
	fmt.Fprintf(w, "<CompleteMultipartUploadResult><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>", key, etag(data))
}

func (s *Server) list(w http.ResponseWriter, q url.Values) {
	if q.Get("list-type") != "2" {
		xmlError(w, http.StatusBadRequest, "InvalidArgument", "only ListObjectsV2")
		return
	}
	prefix := q.Get("prefix")
	limit, err := strconv.Atoi(q.Get("max-keys"))
	if err != nil || limit <= 0 {
		limit = 1000
	}
	s.mu.Lock()
	if s.MaxKeys > 0 {
		limit = min(limit, s.MaxKeys)
	}
	s.mu.Unlock()
	after := q.Get("continuation-token")
	var keys []string
	s.mu.Lock()
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b bytes.Buffer
	b.WriteString("<ListBucketResult>")
	truncated := len(keys) > limit
	if truncated {
		keys = keys[:limit]
	}
	for _, k := range keys {
		o := s.objects[k]
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified></Contents>", k, len(o.data),
			o.modTime.UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	s.mu.Unlock()
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", truncated)
	if truncated {
		fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", keys[len(keys)-1])
	}
	b.WriteString("</ListBucketResult>")
	_, _ = w.Write(b.Bytes()) // the client may have gone
}

func (s *Server) listUploads(w http.ResponseWriter, q url.Values) {
	prefix := q.Get("prefix")
	var b bytes.Buffer
	b.WriteString("<ListMultipartUploadsResult>")
	s.mu.Lock()
	ids := make([]string, 0, len(s.uploads))
	for id := range s.uploads {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		u := s.uploads[id]
		if strings.HasPrefix(u.key, prefix) {
			fmt.Fprintf(&b, "<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>%s</Initiated></Upload>", u.key, id,
				u.initiated.UTC().Format("2006-01-02T15:04:05.000Z"))
		}
	}
	s.mu.Unlock()
	b.WriteString("<IsTruncated>false</IsTruncated></ListMultipartUploadsResult>")
	_, _ = w.Write(b.Bytes()) // the client may have gone
}

// authorize checks a request's credentials ("" when they are good): SigV4 recomputed
// over the headers the client signed, or the bearer token.
func (s *Server) authorize(r *http.Request, body []byte) string {
	if s.Token != "" {
		if r.Header.Get("Authorization") != "Bearer "+s.Token {
			return "wrong or missing bearer token"
		}
		return ""
	}
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, sigv4.Algorithm+" ")
	if !ok {
		return "not signed with " + sigv4.Algorithm
	}
	var signed []string
	for f := range strings.SplitSeq(rest, ", ") {
		if v, ok := strings.CutPrefix(f, "SignedHeaders="); ok {
			signed = strings.Split(v, ";")
		}
	}
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		return "x-amz-content-sha256 does not match the body"
	}
	at, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return "no X-Amz-Date"
	}
	check, err := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	if err != nil {
		return err.Error()
	}
	for _, h := range signed {
		if h == "host" || h == "x-amz-date" || h == "x-amz-security-token" {
			continue
		}
		check.Header[http.CanonicalHeaderKey(h)] = r.Header.Values(h)
	}
	if err := sigv4.Sign(check, body, s.Credentials, s.Region, "s3", at); err != nil {
		return err.Error()
	}
	if check.Header.Get("Authorization") != auth {
		return "the signature does not match"
	}
	return ""
}
