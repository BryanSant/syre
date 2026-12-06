package deploy

import (
	"context"
	"slices"
	"strings"
)

// Views: records as the REST API, the web app and fleet updates show them.

// DeployView is a deploy with what a person approving it needs: where it goes, the
// commits it brings per repo since what the environment runs, the pipeline runs that
// passed them, and which services change.
type DeployView struct {
	Deploy
	Project         string          `json:"project"`
	Environment     string          `json:"environment"`
	EnvironmentKind EnvironmentKind `json:"environment_kind"`
	ReleaseSID      string          `json:"release_sid"`
	// FromReleaseSID is the release the environment runs (a deploy that has not started)
	// or ran when the deploy started ("" none).
	FromReleaseSID string `json:"from_release_sid,omitempty"`
	// Commits are the release's repos: the commit range since FromRelease and the run
	// that passed the new commit.
	Commits []RepoChange `json:"commits"`
	// Services are the release's services and those it drops, with how each changes.
	Services []ServiceChange `json:"services"`
	// Targets are the deploy's machines with their names.
	Targets []TargetView `json:"targets"`
}

// RepoChange is one repo of a release: from the commit the environment runs to the
// release's, and the pipeline run that passed it.
type RepoChange struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	// From is the commit the environment runs ("" none: the repo is new to it).
	From   string `json:"from,omitempty"`
	To     string `json:"to"`
	RunID  string `json:"run_id"`
	RunSID string `json:"run_sid"`
}

// Change is how a service changes between two releases.
type Change string

const (
	ChangeAdded     Change = "added"
	ChangeChanged   Change = "changed"
	ChangeRemoved   Change = "removed"
	ChangeUnchanged Change = "unchanged"
)

// ServiceChange is how a service changes: its artifact's digest before and after.
type ServiceChange struct {
	Name   string `json:"name"`
	Repo   string `json:"repo,omitempty"`
	Change Change `json:"change"`
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
}

// TargetView is a deploy's target with its machine's name.
type TargetView struct {
	Target
	Machine string `json:"machine"`
}

// View decorates a deploy (with its targets).
func (s *Service) View(ctx context.Context, d Deploy) DeployView {
	v := DeployView{Deploy: d, Commits: []RepoChange{}, Services: []ServiceChange{}, Targets: []TargetView{}}
	if p, err := s.projects.Project(ctx, d.ProjectID); err == nil {
		v.Project = p.Name
	}
	if e, err := s.store.GetEnvironment(ctx, d.EnvironmentID); err == nil {
		v.Environment, v.EnvironmentKind = e.Name, e.Kind
	}
	for _, t := range d.Targets {
		tv := TargetView{Target: t, Machine: t.MachineID}
		if m, ok := s.fleet.Machine(ctx, t.MachineID); ok && m.Name != "" {
			tv.Machine = m.Name
		}
		v.Targets = append(v.Targets, tv)
	}
	rel, err := s.store.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		return v
	}
	v.ReleaseSID = rel.SID
	fromID := d.PreviousReleaseID
	if d.StartedAt == nil {
		cur, err := s.CurrentRelease(ctx, d.EnvironmentID)
		if err != nil {
			s.logger.Warn("read an environment's release failed", "environment_id", d.EnvironmentID, "err", err)
		}
		fromID = cur
	}
	var from Release
	if fromID != "" {
		if r, err := s.store.GetRelease(ctx, fromID); err == nil {
			from = r
			v.FromReleaseSID = r.SID
		}
	}
	v.Commits, v.Services = Changes(from, rel)
	return v
}

// Changes compares two releases: each repo's commit range and each service's change
// (from may be the zero Release: everything is new).
func Changes(from, to Release) ([]RepoChange, []ServiceChange) {
	commits := make([]RepoChange, 0, len(to.Repos))
	for _, r := range to.Repos {
		c := RepoChange{RepoID: r.RepoID, Repo: r.Repo, To: r.SHA, RunID: r.RunID, RunSID: r.RunSID}
		if old, ok := from.Repo(r.RepoID); ok {
			c.From = old.SHA
		}
		commits = append(commits, c)
	}
	slices.SortFunc(commits, func(a, b RepoChange) int { return strings.Compare(a.Repo, b.Repo) })
	before := map[string]string{}
	for _, sv := range from.Services {
		before[sv.Name] = sv.Artifact.Digest
	}
	services := make([]ServiceChange, 0, len(to.Services))
	for _, sv := range to.Services {
		c := ServiceChange{Name: sv.Name, Repo: sv.Repo, To: sv.Artifact.Digest, Change: ChangeAdded}
		if old, ok := before[sv.Name]; ok {
			c.From, c.Change = old, ChangeChanged
			if old == sv.Artifact.Digest {
				c.Change = ChangeUnchanged
			}
			delete(before, sv.Name)
		}
		services = append(services, c)
	}
	for _, sv := range from.Services {
		if _, gone := before[sv.Name]; gone {
			services = append(services, ServiceChange{Name: sv.Name, Repo: sv.Repo, Change: ChangeRemoved, From: sv.Artifact.Digest})
		}
	}
	slices.SortFunc(services, func(a, b ServiceChange) int { return strings.Compare(a.Name, b.Name) })
	return commits, services
}

// EnvironmentView is an environment with its targets' names and roles, its secret sets
// (names and keys only), the release it runs and its latest deploy.
type EnvironmentView struct {
	Environment
	Targets    []TargetMachine `json:"targets"`
	SecretSets []SecretSet     `json:"secret_sets"`
	// CurrentRelease is the release it runs ("" none).
	CurrentReleaseID  string `json:"current_release_id,omitempty"`
	CurrentReleaseSID string `json:"current_release_sid,omitempty"`
	// LastDeploy is its latest deploy (nil none).
	LastDeploy *Deploy `json:"last_deploy,omitzero"`
}

// TargetMachine is a target with its machine's name and role.
type TargetMachine struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Role         string `json:"role,omitempty"`
	AllowsDeploy bool   `json:"allows_deploy"`
}

// EnvironmentView decorates an environment.
func (s *Service) EnvironmentView(ctx context.Context, e Environment) EnvironmentView {
	v := EnvironmentView{Environment: e, Targets: []TargetMachine{}, SecretSets: []SecretSet{}}
	for _, id := range e.Targets {
		tm := TargetMachine{ID: id, Name: id}
		if m, err := s.machines.Machine(ctx, id); err == nil {
			tm = TargetMachine{ID: m.ID, Name: m.Name, Role: m.Role, AllowsDeploy: m.AllowsDeploy}
		}
		v.Targets = append(v.Targets, tm)
	}
	if sets, err := s.SecretSets(ctx, e.ID); err == nil && sets != nil {
		v.SecretSets = sets
	}
	if id, err := s.CurrentRelease(ctx, e.ID); err == nil && id != "" {
		v.CurrentReleaseID = id
		if r, err := s.store.GetRelease(ctx, id); err == nil {
			v.CurrentReleaseSID = r.SID
		}
	}
	if ds, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID, Limit: 1}); err == nil && len(ds) > 0 {
		v.LastDeploy = &ds[0]
	}
	return v
}
