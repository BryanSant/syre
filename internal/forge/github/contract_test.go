package github_test

import (
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/forge/forgetest"
	"github.com/BryanSant/syre/internal/forge/github"
)

func TestContract(t *testing.T) {
	a := forgetest.Adapter{
		Kind: forge.GitHub,
		New:  func(repo forge.Repo, srv *httptest.Server) forge.Client { return github.New(repo, "tok", srv.Client()) },
		PR:   `{"number":1,"node_id":"PR_1","state":"open","head":{"sha":"abc123","ref":"feat"},"base":{"ref":"main"}}`,
	}
	a.UpdateBase.Method, a.UpdateBase.PathSuffix, a.UpdateBase.Field = "PATCH", "/pulls/7", "base"
	forgetest.Run(t, a)
}
