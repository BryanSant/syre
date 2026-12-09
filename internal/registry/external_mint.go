package registry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gcpauth"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/sigv4"
	"github.com/BryanSant/syre/internal/textutil"
)

// Minting the cloud registries' passwords, with the standard library only (no AWS or
// Google SDK): ECR's GetAuthorizationToken signed with Signature Version 4, and Google's
// OAuth 2.0 JWT bearer grant signed with a service account's RSA key.

// awsKey is an AWS access key.
type awsKey = sigv4.Credentials

// ecrTarget is GetAuthorizationToken's X-Amz-Target.
const ecrTarget = "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken"

// ecrToken asks ECR in region for a registry password (user AWS; 12 hours).
func (e *Externals) ecrToken(ctx context.Context, region string, key awsKey) (minted, error) {
	if key.AccessKeyID == "" || key.SecretAccessKey == "" {
		return minted{}, errors.New("ECR needs an AWS access key (stored, or AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY in the hub's environment)")
	}
	body := []byte("{}")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.ecrURL(region), bytes.NewReader(body))
	if err != nil {
		return minted{}, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", ecrTarget)
	if err := sigv4.Sign(req, body, key, region, "ecr", e.now()); err != nil {
		return minted{}, err
	}
	raw, err := e.call(req, "ECR GetAuthorizationToken")
	if err != nil {
		return minted{}, err
	}
	var out struct {
		AuthorizationData []struct {
			AuthorizationToken string  `json:"authorizationToken"`
			ExpiresAt          float64 `json:"expiresAt"`
		} `json:"authorizationData"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return minted{}, fmt.Errorf("ECR GetAuthorizationToken: the answer does not read: %w", err)
	}
	if len(out.AuthorizationData) == 0 {
		return minted{}, errors.New("ECR GetAuthorizationToken: an answer without a token")
	}
	ad := out.AuthorizationData[0]
	dec, err := base64.StdEncoding.DecodeString(ad.AuthorizationToken)
	user, pass, ok := strings.Cut(string(dec), ":")
	if err != nil || !ok || pass == "" {
		return minted{}, errors.New("ECR GetAuthorizationToken: the token is not base64 user:password")
	}
	expires := time.Unix(int64(ad.ExpiresAt), 0)
	if ad.ExpiresAt == 0 {
		expires = e.now().Add(12 * time.Hour)
	}
	return minted{cred: oci.Credential{Username: user, Password: pass}, expires: expires}, nil
}

// garToken trades a service account key for an access token (the JWT bearer grant,
// RFC 7523, internal/gcpauth): a registry password for user oauth2accesstoken, for about
// an hour.
func (e *Externals) garToken(ctx context.Context, raw []byte) (minted, error) {
	k, err := gcpauth.ParseServiceAccount(raw)
	if err != nil {
		return minted{}, err
	}
	tok, err := k.Token(ctx, e.http, gcpauth.ScopeCloudPlatform, e.now())
	if err != nil {
		return minted{}, err
	}
	return minted{cred: oci.Credential{Username: "oauth2accesstoken", Password: tok.AccessToken}, expires: tok.Expires}, nil
}

// call sends a minting request and reads its answer (an error names the API and its
// status, never the request's secrets).
func (e *Externals) call(req *http.Request, what string) ([]byte, error) {
	resp, err := e.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		msg = textutil.TruncateBytes(msg, 300)

		return nil, fmt.Errorf("%s answered %d: %s", what, resp.StatusCode, msg)
	}
	return body, nil
}
