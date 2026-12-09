package providers

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/BryanSant/syre/internal/textutil"
)

// RefreshRejectedError is a vendor's token endpoint refusing a refresh token (HTTP 400,
// 401 or 403): the login is revoked or expired and only a new sign-in brings it back.
// The refresher tells it apart from a transient failure with errors.As, never by
// reading the message.
//
// It carries the OAuth error code and description the endpoint returned (RFC 6749
// §5.2), never the response body: the message is shown to the user (the subscription's
// status reason, push notifications), and a body may echo what was sent.
type RefreshRejectedError struct {
	Provider    string
	Status      int
	Code        string // "invalid_grant", …; "" when the body had none
	Description string
}

func (e *RefreshRejectedError) Error() string {
	msg := fmt.Sprintf("%s sign-in was rejected (HTTP %d)", e.Provider, e.Status)
	switch {
	case e.Code != "" && e.Description != "":
		msg += ": " + e.Code + ": " + e.Description
	case e.Code != "":
		msg += ": " + e.Code
	}
	return msg
}

// RefreshFailedError is a token endpoint failing for a reason a later try may not meet
// (a 5xx, a 429, an unexpected status). It carries no part of the response body.
type RefreshFailedError struct {
	Provider string
	Status   int
}

func (e *RefreshFailedError) Error() string {
	return fmt.Sprintf("%s token refresh failed (HTTP %d)", e.Provider, e.Status)
}

// maxOAuthErrorText bounds the code and description kept from an error response.
const maxOAuthErrorText = 160

// refreshStatusError turns a non-2xx token endpoint response into a RefreshRejectedError
// (400, 401, 403) or a RefreshFailedError (anything else).
func refreshStatusError(provider string, status int, body []byte) error {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		code, desc := oauthErrorFields(body)
		return &RefreshRejectedError{Provider: provider, Status: status, Code: code, Description: desc}
	}
	return &RefreshFailedError{Provider: provider, Status: status}
}

// oauthErrorFields reads "error" and "error_description" from an OAuth error body,
// keeping printable text only and bounding its length. Anything else is dropped.
func oauthErrorFields(body []byte) (code, desc string) {
	var doc struct {
		Error            any    `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return "", ""
	}
	switch v := doc.Error.(type) {
	case string:
		code = v
	case map[string]any: // {"error": {"type": "...", "message": "..."}} (Anthropic)
		if t, ok := v["type"].(string); ok {
			code = t
		}
		if m, ok := v["message"].(string); ok && doc.ErrorDescription == "" {
			doc.ErrorDescription = m
		}
	}
	return cleanOAuthText(code), cleanOAuthText(doc.ErrorDescription)
}

func cleanOAuthText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.TrimSpace(s))
	return textutil.EllipsizeRunes(s, maxOAuthErrorText+1)

}
