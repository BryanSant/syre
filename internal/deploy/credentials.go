package deploy

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/protocol"
)

// External images (docs/design/registry.md, "External images in compose services"). A
// compose service may pin an image of another registry by digest; the target pulls it
// from there with Syre's OCI client. It asks the hub for a credential when it needs one
// (deploy.credential, on its link), so the hub's own secrets never leave it and a
// short-lived pull token is asked for again when it expires mid-pull. The hub answers
// only for an image a release pins that a deploy is applying on that very machine.

// Registries mints the credential a target pulls an external image with: the registry
// domain's Externals.
type Registries interface {
	PullCredential(ctx context.Context, reference string) (oci.Credential, time.Time, bool, error)
}

// credentialTimeout bounds minting one credential (the registry, its token service,
// ECR's or Google's API).
const credentialTimeout = time.Minute

// onCredential answers a target's deploy.credential, in the background (minting asks
// other services).
func (s *Service) onCredential(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.DeployCredentialRequest](env)
	if err != nil || req.ID == "" {
		s.logger.Warn("decode deploy.credential failed", "machine", from.Machine, "err", err)
		return
	}
	answer := func(ctx context.Context, out protocol.DeployCredential) {
		out.ID = req.ID
		if out.Error != "" {
			s.logger.Warn("refused a target's registry credential", "machine", from.Machine, "deploy", req.DeployID, "image", req.Reference, "err", out.Error)
		}
		if err := s.fleet.Reply(ctx, from, protocol.MsgDeployCredentialResult, out); err != nil {
			s.logger.Warn("answer deploy.credential failed", "machine", from.Machine, "err", err)
		}
	}
	started := s.bg.Go(func(hub context.Context) {
		ctx, cancel := context.WithTimeout(hub, credentialTimeout)
		defer cancel()
		answer(ctx, s.pullCredential(ctx, from.Machine, req))
	})
	if !started {
		answer(ctx, protocol.DeployCredential{Error: "the hub is shutting down"})
	}
}

// pullCredential is the answer to req from machine.
func (s *Service) pullCredential(ctx context.Context, machine string, req protocol.DeployCredentialRequest) protocol.DeployCredential {
	refuse := func(format string, args ...any) protocol.DeployCredential {
		return protocol.DeployCredential{Error: fmt.Sprintf(format, args...)}
	}
	d, t, ok := s.targetOn(ctx, machine, req.DeployID)
	if !ok || (t.State != protocol.DeployApplying && t.State != protocol.DeployHealthCheck) {
		return refuse("deploy %s is not applying on this machine", req.DeployID)
	}
	rel, err := s.store.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		return refuse("deploy %s: its release: %v", d.SID, err)
	}
	pinned := slices.ContainsFunc(rel.Services, func(sv protocol.DeployService) bool {
		return slices.ContainsFunc(sv.Images, func(im protocol.DeployImage) bool { return im.External && im.Reference == req.Reference })
	})
	if !pinned {
		return refuse("release %s pins no external image %s", rel.SID, req.Reference)
	}
	if s.registries == nil {
		return refuse("this hub has no external registries")
	}
	cred, expires, ok, err := s.registries.PullCredential(ctx, req.Reference)
	switch {
	case err != nil:
		return refuse("a credential for %s: %v", req.Reference, err)
	case !ok:
		return protocol.DeployCredential{Anonymous: true}
	}
	return protocol.DeployCredential{Username: cred.Username, Password: cred.Password, Token: cred.Token, ExpiresAt: expires.UTC()}
}
