package runbook

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/textutil"
)

// TargetView is a target with its machine's name.
type TargetView struct {
	Target
	Machine string `json:"machine"`
}

// ApplicationView is an application as the web app and REST show it: names, the
// revision's commit, its targets with machine names, and the proofs of its targets' OS.
type ApplicationView struct {
	Application
	Project     string       `json:"project"`
	Repo        string       `json:"repo"`
	Environment string       `json:"environment"`
	Production  bool         `json:"production"`
	SHA         string       `json:"sha"`
	Privileged  bool         `json:"privileged"`
	Targets     []TargetView `json:"targets"`
	Proofs      []Proof      `json:"proofs"`
}

// View is a's view.
func (s *Service) View(ctx context.Context, a Application) ApplicationView {
	v := ApplicationView{Application: a, Project: a.ProjectID, Repo: a.RepoID, Environment: a.EnvironmentID, Targets: []TargetView{}, Proofs: []Proof{}}
	v.Application.Targets = nil
	if p, err := s.projects.Project(ctx, a.ProjectID); err == nil {
		v.Project = p.Name
	}
	if e, err := s.envs.Environment(ctx, a.ProjectID, a.EnvironmentID); err == nil {
		v.Environment, v.Production = e.Name, e.Production
	}
	if rev, err := s.store.GetRevision(ctx, a.RevisionID); err == nil {
		v.Repo, v.SHA, v.Privileged = rev.Repo, rev.SHA, rev.Privileged
	}
	for _, t := range a.Targets {
		v.Targets = append(v.Targets, TargetView{Target: t, Machine: s.machineLabel(ctx, t.MachineID)})
	}
	for _, k := range targetImages(a) {
		if p, err := s.store.LatestProof(ctx, a.Digest, k.image, k.arch); err == nil {
			v.Proofs = append(v.Proofs, p)
		}
	}
	return v
}

// broadcast tells browsers about an application.
func (s *Service) broadcast(ctx context.Context, id string) {
	if s.updates == nil {
		return
	}
	a, err := s.store.GetApplication(ctx, id)
	if err != nil {
		return
	}
	s.updates.Broadcast(protocol.FleetKindRunbook, map[string]any{"application": s.View(ctx, a)})
}

// broadcastProof tells browsers about a proof.
func (s *Service) broadcastProof(ctx context.Context, id string) {
	if s.updates == nil {
		return
	}
	p, err := s.store.GetProof(ctx, id)
	if err != nil {
		return
	}
	s.updates.Broadcast(protocol.FleetKindRunbook, map[string]any{"proof": p})
}

// RunbookView is one repo's runbook in a project: its latest revision (scripts without
// content), the proofs of its digest, and each environment's latest application of it.
type RunbookView struct {
	RepoID       string            `json:"repo_id"`
	Repo         string            `json:"repo"`
	Revision     Revision          `json:"revision"`
	Proofs       []Proof           `json:"proofs"`
	Applications []ApplicationView `json:"applications"`
}

// Runbooks lists a project's runbooks: the repos whose default branch has one.
func (s *Service) Runbooks(ctx context.Context, projectRef string) ([]RunbookView, error) {
	proj, err := s.FindProject(ctx, projectRef)
	if err != nil {
		return nil, err
	}
	revs, err := s.store.LatestRevisions(ctx, proj.ID)
	if err != nil {
		return nil, err
	}
	apps, err := s.store.ListApplications(ctx, ApplicationFilter{ProjectID: proj.ID, Limit: 500})
	if err != nil {
		return nil, err
	}
	out := make([]RunbookView, 0, len(revs))
	for _, rev := range revs {
		v := RunbookView{RepoID: rev.RepoID, Repo: rev.Repo, Revision: rev, Proofs: []Proof{}, Applications: []ApplicationView{}}
		if ps, err := s.store.ListProofs(ctx, rev.Digest); err == nil {
			v.Proofs = ps
		}
		seen := map[string]bool{}
		for _, a := range apps {
			if a.RepoID != rev.RepoID || seen[a.EnvironmentID] {
				continue
			}
			seen[a.EnvironmentID] = true
			full, err := s.store.GetApplication(ctx, a.ID)
			if err != nil {
				continue
			}
			v.Applications = append(v.Applications, s.View(ctx, full))
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b RunbookView) int { return strings.Compare(a.Repo, b.Repo) })
	return out, nil
}

// Change is how a file of a runbook changed since the version last applied.
type Change string

const (
	ChangeAdded     Change = "added"
	ChangeChanged   Change = "changed"
	ChangeRemoved   Change = "removed"
	ChangeUnchanged Change = "unchanged"
)

// FileChange is one file of the approval card: the runbook's file or a script.
type FileChange struct {
	Path   string `json:"path"`
	Change Change `json:"change"`
	Digest string `json:"digest,omitempty"`
	// Privileged: a privileged step runs this script as root.
	Privileged bool `json:"privileged,omitzero"`
	// Diff is a changed file's unified diff; Content an added file's (or every file's on
	// a first apply) whole text.
	Diff    string `json:"diff,omitempty"`
	Content string `json:"content,omitempty"`
}

// Card is the approval card of an application (Decisions): why it waits, its proofs,
// and its scripts: the diff against the version last applied in the environment, or
// every script whole on a first apply.
type Card struct {
	Application ApplicationView `json:"application"`
	Reasons     []Reason        `json:"reasons"`
	// Against is the revision last applied with success in the environment (nil: a first
	// apply).
	Against *Revision    `json:"against,omitempty"`
	Files   []FileChange `json:"files"`
	// Unproven says, when a proof was unavailable, that the runbook was never run on a
	// guest of that OS.
	Unproven string `json:"unproven,omitempty"`
	// Plans are each target's plan pass, for a runbook with tofu steps: which steps would
	// change the machine, and each tofu step's plan (redacted), which is what applies.
	Plans []TargetPlan `json:"plans,omitempty"`
}

// TargetPlan is one target's plan pass.
type TargetPlan struct {
	MachineID string                       `json:"machine_id"`
	Machine   string                       `json:"machine"`
	Steps     []protocol.RunbookStepReport `json:"steps"`
}

// Card returns the approval card of the application ref names.
func (s *Service) Card(ctx context.Context, ref string) (Card, error) {
	a, err := s.Application(ctx, ref)
	if err != nil {
		return Card{}, err
	}
	rev, err := s.store.GetRevision(ctx, a.RevisionID)
	if err != nil {
		return Card{}, err
	}
	c := Card{Application: s.View(ctx, a), Reasons: a.Reasons, Files: []FileChange{}}
	if c.Reasons == nil {
		c.Reasons = []Reason{}
	}
	for _, t := range c.Application.Targets {
		if len(t.Plan) > 0 {
			c.Plans = append(c.Plans, TargetPlan{MachineID: t.MachineID, Machine: t.Machine, Steps: t.Plan})
		}
	}
	var unproven []string
	for _, p := range c.Application.Proofs {
		if p.State == protocol.ProofUnavailable {
			unproven = append(unproven, imageLabel(p.Image)+": "+p.Error)
		}
	}
	if len(unproven) > 0 {
		c.Unproven = "Not proven on a disposable guest: " + strings.Join(unproven, "; ") + ". Nothing has run this runbook before it reaches the machines."
	}
	var before map[string]string
	prev, err := s.store.LastApplied(ctx, a.EnvironmentID, a.RepoID)
	switch {
	case err == nil && prev.ID != rev.ID:
		c.Against = &prev
		before = files(prev)
		c.Against.HostFile, c.Against.Scripts = "", stripContent(prev.Scripts)
	case err == nil, errors.Is(err, ErrNotFound):
	default:
		return Card{}, err
	}
	privileged := map[string]bool{}
	for _, st := range rev.Steps {
		if st.Privileged {
			privileged[st.Apply] = true
		}
	}
	after := files(rev)
	paths := make([]string, 0, len(after)+len(before))
	for p := range after {
		paths = append(paths, p)
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			paths = append(paths, p)
		}
	}
	// The runbook's own file first, then the scripts by path.
	slices.SortFunc(paths, func(a, b string) int {
		return cmp.Or(cmp.Compare(boolRank(a != spec.Path), boolRank(b != spec.Path)), strings.Compare(a, b))
	})
	for _, p := range paths {
		now, inNow := after[p]
		was, inBefore := before[p]
		fc := FileChange{Path: p, Privileged: privileged[p], Digest: digestOf(now)}
		switch {
		case before == nil:
			fc.Change, fc.Content = ChangeAdded, now
		case !inBefore:
			fc.Change, fc.Content = ChangeAdded, now
		case !inNow:
			fc.Change, fc.Digest, fc.Diff = ChangeRemoved, "", UnifiedDiff(p, was, "")
		case was == now:
			fc.Change = ChangeUnchanged
		default:
			fc.Change, fc.Diff = ChangeChanged, UnifiedDiff(p, was, now)
		}
		c.Files = append(c.Files, fc)
	}
	return c, nil
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// files are a revision's runbook file and scripts by path.
func files(r Revision) map[string]string {
	out := map[string]string{spec.Path: r.HostFile}
	for _, sc := range r.Scripts {
		out[sc.Path] = sc.Content
	}
	return out
}

func stripContent(in []Script) []Script {
	out := make([]Script, len(in))
	for i, sc := range in {
		sc.Content = ""
		out[i] = sc
	}
	return out
}

// Summary is one line of an application for the Orchestrator's inspect.
func (v ApplicationView) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s@%s → %s %s", v.SID, v.Repo, gitutil.ShortSHA(v.SHA), v.Environment, v.State)
	if len(v.Reasons) > 0 && v.State == StateAwaitingApproval {
		parts := make([]string, len(v.Reasons))
		for i, r := range v.Reasons {
			parts[i] = string(r)
		}
		fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
	}
	if v.Error != "" {
		e := v.Error
		if len(e) > 120 {
			e = textutil.TruncateBytes(e, 117) + "..."

		}
		b.WriteString(": " + e)
	}
	return b.String()
}
