package worker

import (
	"context"
	"strings"
	"testing"
)

func TestReplayLoopbackOAuthCallbackValidation(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		url     string
		wantErr string
	}{
		{"rejects https", "https://localhost:8080/callback?code=1", "must use http://"},
		{"rejects non-loopback host", "http://evil.example.com:8080/callback?code=1", "not loopback"},
		{"rejects metadata ip", "http://169.254.169.254:80/latest/meta-data", "not loopback"},
		{"rejects missing port", "http://localhost/callback?code=1", "explicit port"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := replayLoopbackOAuthCallback(ctx, tc.url)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("replayLoopbackOAuthCallback(%q) = %v, want error containing %q", tc.url, err, tc.wantErr)
			}
		})
	}
}
