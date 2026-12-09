package gitlab_test

import (
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/forge/forgetest"
	"github.com/BryanSant/syre/internal/forge/gitlab"
)

func TestContract(t *testing.T) {
	a := forgetest.Adapter{
		Kind: forge.GitLab,
		New:  func(repo forge.Repo, srv *httptest.Server) forge.Client { return gitlab.New(repo, "tok", srv.Client()) },
		PR:   `{"iid":1,"state":"opened","sha":"abc123","source_branch":"feat","target_branch":"main"}`,
	}
	a.UpdateBase.Method, a.UpdateBase.PathSuffix, a.UpdateBase.Field = "PUT", "/merge_requests/7", "target_branch"
	forgetest.Run(t, a)
}
