package githost_test

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	wgithost "github.com/BryanSant/syre/internal/worker/githost"
	"github.com/BryanSant/syre/internal/worker/hublink"
)

type saved struct{ creds []string }

func (s *saved) SaveCredential(c string) error {
	s.creds = append(s.creds, c)
	return nil
}

func (s *saved) Send(string, any) {}

func (s *saved) Download(context.Context, string, string, string) (int64, error) { return 0, nil }

func (s *saved) StateDir() string { return "" }

// The credential the hub sends a machine it attaches to is kept; an empty one is not.
func TestKeepsTheHubsCredential(t *testing.T) {
	var r hublink.Registry
	host := &saved{}
	wgithost.NewModule(&r, host, nil)
	for _, cred := range []string{"smc_abc.def", ""} {
		raw, err := protocol.NewEnvelope(protocol.MsgGitCredential, "", protocol.GitCredential{Credential: protocol.Secret(cred)})
		if err != nil {
			t.Fatal(err)
		}
		env, err := protocol.DecodeEnvelope(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !r.Dispatch(context.Background(), env) {
			t.Fatal("not handled")
		}
	}
	if len(host.creds) != 1 || host.creds[0] != "smc_abc.def" {
		t.Fatalf("kept %v", host.creds)
	}
}
