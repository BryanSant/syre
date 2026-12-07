// Package sigv4 signs HTTP requests with AWS Signature Version 4, with the standard
// library only. Syre signs two kinds of AWS calls with it instead of carrying the AWS
// SDK: ECR's GetAuthorizationToken (docs/design/registry.md, "External registries") and
// the S3 protocol of the hub's blob store in a bucket (docs/design/blobs.md: the caller
// sets X-Amz-Content-Sha256 before signing). Header signing of a request whose body is
// in memory, nothing else: no presigned URLs, no chunked payloads.
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Credentials are an AWS access key (and a session's token, for temporary ones).
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	// SessionToken is sent as X-Amz-Security-Token ("" for a long-term key).
	SessionToken string
}

// String never shows the secret key or the token.
func (c Credentials) String() string { return "aws credentials " + c.AccessKeyID }

// Algorithm is the Authorization header's scheme.
const Algorithm = "AWS4-HMAC-SHA256"

// timeFormat is X-Amz-Date's layout; dateFormat the credential scope's day.
const (
	timeFormat = "20060102T150405Z"
	dateFormat = "20060102"
)

// Sign signs req for service in region at t: it sets X-Amz-Date (and
// X-Amz-Security-Token with a session token) and the Authorization header. body is the
// request's body (nil for none); req.Body is left alone. Every header req has when Sign
// is called is signed, with Host.
func Sign(req *http.Request, body []byte, cred Credentials, region, service string, t time.Time) error {
	if cred.AccessKeyID == "" || cred.SecretAccessKey == "" {
		return errors.New("sigv4: an access key id and secret access key are required")
	}
	t = t.UTC()
	req.Header.Set("X-Amz-Date", t.Format(timeFormat))
	if cred.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", cred.SessionToken)
	}
	creq, signed := canonicalRequest(req, body)
	scope := t.Format(dateFormat) + "/" + region + "/" + service + "/aws4_request"
	sts := Algorithm + "\n" + t.Format(timeFormat) + "\n" + scope + "\n" + hexSum([]byte(creq))
	key := SigningKey(cred.SecretAccessKey, t.Format(dateFormat), region, service)
	sig := hex.EncodeToString(hmacSum(key, []byte(sts)))
	req.Header.Set("Authorization", Algorithm+" Credential="+cred.AccessKeyID+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
	return nil
}

// SigningKey derives the key that signs a day's requests to service in region.
func SigningKey(secret, date, region, service string) []byte {
	k := hmacSum([]byte("AWS4"+secret), []byte(date))
	k = hmacSum(k, []byte(region))
	k = hmacSum(k, []byte(service))
	return hmacSum(k, []byte("aws4_request"))
}

// canonicalRequest is the request as SigV4 hashes it, and its signed header list.
func canonicalRequest(req *http.Request, body []byte) (string, string) {
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string][]string{"host": {host}}
	for k, vs := range req.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "user-agent" {
			continue
		}
		for _, v := range vs {
			headers[lk] = append(headers[lk], strings.Join(strings.Fields(v), " "))
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, k := range names {
		ch.WriteString(k + ":" + strings.Join(headers[k], ",") + "\n")
	}
	signed := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	return req.Method + "\n" + path + "\n" + canonicalQuery(req.URL.Query()) + "\n" + ch.String() + "\n" + signed + "\n" + hexSum(body), signed
}

// canonicalQuery sorts the query by key, then value, each URI-encoded as AWS encodes.
func canonicalQuery(q url.Values) string {
	type kv struct{ k, v string }
	var all []kv
	for k, vs := range q {
		for _, v := range vs {
			all = append(all, kv{escape(k), escape(v)})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].k != all[j].k {
			return all[i].k < all[j].k
		}
		return all[i].v < all[j].v
	})
	parts := make([]string, len(all))
	for i, p := range all {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

// escape is RFC 3986 encoding: unreserved characters as they are, every other byte %XX.
func escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
	}
	return b.String()
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSum(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}
