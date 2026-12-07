package sigv4

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"
)

// AWS's published Signature Version 4 test suite (aws4_testsuite, as botocore and the
// AWS SDKs carry it): the example key, region us-east-1, service "service", the
// 2015-08-30T12:36:00Z clock.
var (
	suiteCred = Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	suiteTime = time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
)

func TestAWSTestSuite(t *testing.T) {
	for _, tc := range []struct {
		name, method, url, body string
		headers                 map[string]string
		signed, sig             string
	}{
		{name: "get-vanilla", method: "GET", url: "https://example.amazonaws.com/",
			signed: "host;x-amz-date", sig: "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{name: "post-vanilla", method: "POST", url: "https://example.amazonaws.com/",
			signed: "host;x-amz-date", sig: "5da7c1a2acd57cee7505fc6676e4e544621c30862966e37dddb68e92efbe5d6b"},
		{name: "get-vanilla-query-order-key-case", method: "GET", url: "https://example.amazonaws.com/?Param2=value2&Param1=value1",
			signed: "host;x-amz-date", sig: "b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500"},
		{name: "post-x-www-form-urlencoded", method: "POST", url: "https://example.amazonaws.com/", body: "Param1=value1",
			headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			signed:  "content-type;host;x-amz-date", sig: "ff11897932ad3f4e8b18135d722051e5ac45fc38421b1da7b9d196a0fe09473a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, tc.url, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			var body []byte
			if tc.body != "" {
				body = []byte(tc.body)
			}
			if err := Sign(req, body, suiteCred, "us-east-1", "service", suiteTime); err != nil {
				t.Fatal(err)
			}
			want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=" + tc.signed + ", Signature=" + tc.sig
			if got := req.Header.Get("Authorization"); got != want {
				t.Fatalf("authorization\n got %s\nwant %s", got, want)
			}
			if req.Header.Get("X-Amz-Date") != "20150830T123600Z" {
				t.Fatalf("x-amz-date %q", req.Header.Get("X-Amz-Date"))
			}
		})
	}
}

// The signing key derivation example of AWS's documentation (IAM, 2012-02-15).
func TestSigningKey(t *testing.T) {
	got := hex.EncodeToString(SigningKey("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "20120215", "us-east-1", "iam"))
	if got != "f4780e2d9f65fa895f9c67b32ce1baf0b0d8a43505a000a1a9e090d414db404d" {
		t.Fatalf("signing key %s", got)
	}
}

// A session token is sent and signed.
func TestSessionToken(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://api.ecr.eu-west-1.amazonaws.com/", nil)
	cred := suiteCred
	cred.SessionToken = "token-example"
	if err := Sign(req, []byte("{}"), cred, "eu-west-1", "ecr", suiteTime); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("X-Amz-Security-Token") != "token-example" ||
		!strings.Contains(req.Header.Get("Authorization"), "SignedHeaders=host;x-amz-date;x-amz-security-token,") {
		t.Fatalf("headers %v", req.Header)
	}
	if strings.Contains(cred.String(), "EXAMPLEKEY") || strings.Contains(cred.String(), "token-example") {
		t.Fatalf("String shows a secret: %s", cred)
	}
	if err := Sign(req, nil, Credentials{}, "eu-west-1", "ecr", suiteTime); err == nil {
		t.Fatal("signed without a key")
	}
}
