package controller

import (
	"github.com/BryanSant/syre/internal/registry/registryhttp"
)

// mountRegistry serves the hub's OCI registry under /v2/ (docs/design/registry.md), with
// the same token authentication as git over smart HTTP.
func (s *Server) mountRegistry() {
	if s.hub.mods.registry == nil {
		return
	}
	s.mux.Handle(registryhttp.Prefix, registryhttp.New(s.hub.mods.registry, tokenAuth{s}, s.logger))
}
