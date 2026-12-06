package pipeline

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/pipeline/spec"
)

// IssueVerifyStep names the issue's own verify_cmd among a gate's steps.
const IssueVerifyStep = "issue"

// GateRepo is one repo bound to an issue run.
type GateRepo struct {
	Name     string
	Worktree string
	// BaseSHA is the commit the worktree started from.
	BaseSHA string
	// Pipeline is the repo's hub-stored pipeline (TOML). Empty: the repo carries
	// .syre/pipeline.toml, or has no pipeline.
	Pipeline string
}

// Gate is what an issue's gate runs when an agent's turn ends.
type Gate struct {
	// Steps are the issue's verify_cmd (when it has one), then each repo's gate steps
	// in run order, repos by name.
	Steps []Step
	// SyreChanged names the repos whose diff touches .syre/.
	SyreChanged []string
}

// GateError is a pipeline the gate cannot read. The gate fails with it, so a broken or
// unreadable pipeline never lets a change through unchecked.
type GateError struct {
	// Repo is the repo whose pipeline it is; Source says where it was read from.
	Repo, Source string
	Err          error
}

func (e *GateError) Error() string {
	return fmt.Sprintf("%s: %s: %v", e.Repo, e.Source, e.Err)
}

// Result is the failed gate run the error stands for.
func (e *GateError) Result() Result {
	return Result{Steps: []StepResult{{
		Name:   e.Repo + "/pipeline",
		Run:    e.Source,
		Exit:   -1,
		Output: []byte(fmt.Sprintf("%s: %v\n", e.Source, e.Err)),
	}}}
}

// IssueGate builds an issue run's gate. verifyCmd is the issue's own focused check: it
// runs first, in the worktree when the issue has one repo, else in issueDir. Each repo's
// pipeline is its hub-stored one when it has one, else .syre/pipeline.toml as it is in
// the worktree's base commit. That is the worktree's own file unless the run changed
// .syre/, and an agent's change to .syre/ must not weaken its own gate: such a repo is
// named in SyreChanged. Every step gets timeout. With no verify_cmd and no pipeline the
// gate has no steps.
func IssueGate(ctx context.Context, verifyCmd, issueDir string, repos []GateRepo, timeout time.Duration) (Gate, error) {
	var g Gate
	repos = append([]GateRepo(nil), repos...)
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].Name < repos[j].Name })
	if cmd := strings.TrimSpace(verifyCmd); cmd != "" {
		dir := issueDir
		if len(repos) == 1 {
			dir = repos[0].Worktree
		}
		g.Steps = append(g.Steps, Step{Name: IssueVerifyStep, Run: cmd, Dir: dir, Timeout: timeout})
	}
	for _, r := range repos {
		if strings.TrimSpace(r.Worktree) == "" {
			return g, &GateError{Repo: r.Name, Source: spec.Path, Err: fmt.Errorf("the worktree is missing")}
		}
		changed, err := gitutil.ChangedUnder(ctx, r.Worktree, r.BaseSHA, spec.Dir)
		if err != nil {
			return g, &GateError{Repo: r.Name, Source: spec.Dir, Err: fmt.Errorf("cannot tell whether the run changed it: %w", err)}
		}
		if changed {
			g.SyreChanged = append(g.SyreChanged, r.Name)
		}
		p, found, src, err := repoPipeline(ctx, r)
		if err != nil {
			return g, &GateError{Repo: r.Name, Source: src, Err: err}
		}
		if !found {
			continue
		}
		for _, s := range p.GateSteps() {
			g.Steps = append(g.Steps, Step{Name: r.Name + "/" + s.Name, Run: s.Run, Dir: r.Worktree, Timeout: timeout})
		}
	}
	return g, nil
}

// repoPipeline reads r's pipeline: the hub-stored one, else the file at the base commit.
func repoPipeline(ctx context.Context, r GateRepo) (spec.Pipeline, bool, string, error) {
	if strings.TrimSpace(r.Pipeline) != "" {
		const src = "the hub's pipeline for the repo"
		p, err := spec.Parse([]byte(r.Pipeline))
		return p, err == nil, src, err
	}
	src := fmt.Sprintf("%s at %s", spec.Path, shortSHA(r.BaseSHA))
	data, found, err := gitutil.ShowFile(ctx, r.Worktree, r.BaseSHA, spec.Path)
	if err != nil || !found {
		return spec.Pipeline{}, false, src, err
	}
	p, err := spec.Parse(data)
	return p, err == nil, src, err
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
