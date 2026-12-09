package bitbucket_test

import (
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/forge/bitbucket"
	"github.com/BryanSant/syre/internal/forge/forgetest"
)

func TestContract(t *testing.T) {
	a := forgetest.Adapter{
		Kind: forge.Bitbucket,
		New: func(repo forge.Repo, srv *httptest.Server) forge.Client {
			return bitbucket.New(repo, "tok", srv.Client())
		},
		PR: `{"id":1,"state":"OPEN"}`,
	}
	forgetest.Run(t, a)
}
