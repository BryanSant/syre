package worker

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// attachGitHandlers registers the git messages about a working directory: inspect,
// commit, info, push, merge and checkout cleanup. Each goes through serveWorkdir.
func (d *Daemon) attachGitHandlers() {
	d.handlers.Handle(protocol.MsgGitInspect, d.recvGitInspect)
	d.handlers.Handle(protocol.MsgGitCommit, d.recvGitCommit)
	d.handlers.Handle(protocol.MsgGitInfo, d.recvGitInfo)
	d.handlers.Handle(protocol.MsgGitPush, d.recvGitPush)
	d.handlers.Handle(protocol.MsgGitMerge, d.recvGitMerge)
	d.handlers.Handle(protocol.MsgGitCheckoutCleanup, d.recvGitCheckoutCleanup)
}

// attachCheckpointHandlers registers the decision checkpoint messages: create and
// revert. Each goes through serveWorkdir.
func (d *Daemon) attachCheckpointHandlers() {
	d.handlers.Handle(protocol.MsgCheckpointCreate, d.recvCheckpointCreate)
	d.handlers.Handle(protocol.MsgCheckpointRevert, d.recvCheckpointRevert)
}

// serveWorkdir answers a request about a working directory (git, checkpoints) in its own
// goroutine within timeout: the request's directory (workdir) must be one syred may work
// in (allowed_roots), then run answers it. A malformed request gets no answer; an invalid
// directory, or run's error, gets refused's answer.
func serveWorkdir[Req, Res any](d *Daemon, daemonCtx context.Context, env protocol.Envelope, resultType string, timeout time.Duration,
	workdir func(Req) string, refused func(error) Res, run func(ctx context.Context, dir string, req Req) (Res, error),
) {
	req, err := protocol.DecodePayload[Req](env)
	if err != nil {
		return
	}
	go func(reqID string) {
		ctx, cancel := context.WithTimeout(daemonCtx, timeout)
		defer cancel()
		dir, err := gitutil.ValidateWorkdir(workdir(req), d.cfg.AllowedRoots)
		if err != nil {
			d.sendJSONWithID(resultType, reqID, refused(err))
			return
		}
		res, err := run(ctx, dir, req)
		if err != nil {
			d.sendJSONWithID(resultType, reqID, refused(err))
			return
		}
		d.sendJSONWithID(resultType, reqID, res)
	}(env.ID)
}

// recvGitInspect answers with a working tree's changed files.
func (d *Daemon) recvGitInspect(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgGitInspectResult, 10*time.Second,
		func(r protocol.GitInspectRequest) string { return r.Workdir },
		func(err error) *protocol.GitInspectResult {
			return &protocol.GitInspectResult{Error: err.Error(), Files: []protocol.GitChangedFile{}}
		},
		func(ctx context.Context, dir string, _ protocol.GitInspectRequest) (*protocol.GitInspectResult, error) {
			return gitutil.InspectWorkingTree(ctx, dir)
		})
}

// recvGitCommit commits a working tree's changes.
func (d *Daemon) recvGitCommit(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgGitCommitResult, 15*time.Second,
		func(r protocol.GitCommitRequest) string { return r.Workdir },
		func(err error) *protocol.GitCommitResult { return &protocol.GitCommitResult{Error: err.Error()} },
		func(ctx context.Context, dir string, r protocol.GitCommitRequest) (*protocol.GitCommitResult, error) {
			return gitutil.CommitChanges(ctx, dir, r.Message, r.StageAll)
		})
}

// recvGitInfo answers with a repository's git facts.
func (d *Daemon) recvGitInfo(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgGitInfoResult, 15*time.Second,
		func(r protocol.GitInfoRequest) string { return r.Workdir },
		func(err error) protocol.GitInfoResult { return protocol.GitInfoResult{Error: err.Error()} },
		func(ctx context.Context, dir string, _ protocol.GitInfoRequest) (protocol.GitInfoResult, error) {
			return gitutil.RepoGitInfo(ctx, dir), nil
		})
}

// recvGitPush pushes a branch.
func (d *Daemon) recvGitPush(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgGitPushResult, 60*time.Second,
		func(r protocol.GitPushRequest) string { return r.Workdir },
		func(err error) protocol.GitPushResult { return protocol.GitPushResult{Error: err.Error()} },
		func(ctx context.Context, dir string, r protocol.GitPushRequest) (protocol.GitPushResult, error) {
			return gitutil.PushBranch(ctx, dir, r), nil
		})
}

// recvGitMerge merges a branch.
func (d *Daemon) recvGitMerge(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgGitMergeResult, 60*time.Second,
		func(r protocol.GitMergeRequest) string { return r.Workdir },
		func(err error) protocol.GitMergeResult { return protocol.GitMergeResult{Error: err.Error()} },
		func(ctx context.Context, dir string, r protocol.GitMergeRequest) (protocol.GitMergeResult, error) {
			return gitutil.MergeBranch(ctx, dir, r), nil
		})
}

// recvGitCheckoutCleanup removes a checkout Syre made.
func (d *Daemon) recvGitCheckoutCleanup(ctx context.Context, env protocol.Envelope) {
	// The checkout need not exist (cleanup is idempotent), but its work root must be one
	// syred may work in; RemoveCheckout refuses anything that is not a checkout's
	// directory under a work root's .syre.
	serveWorkdir(d, ctx, env, protocol.MsgGitCheckoutCleanupResult, 15*time.Second,
		func(r protocol.GitCheckoutCleanupRequest) string {
			if l, ok := gitutil.SplitCheckoutPath(filepath.Clean(gitutil.ExpandHome(r.Workdir))); ok {
				return l.Root
			}
			return r.Workdir
		},
		func(err error) protocol.GitCheckoutCleanupResult {
			return protocol.GitCheckoutCleanupResult{Error: err.Error()}
		},
		func(ctx context.Context, _ string, r protocol.GitCheckoutCleanupRequest) (protocol.GitCheckoutCleanupResult, error) {
			dir := filepath.Clean(gitutil.ExpandHome(r.Workdir))
			if _, ok := gitutil.SplitCheckoutPath(dir); !ok {
				return protocol.GitCheckoutCleanupResult{}, fmt.Errorf("%s is not a checkout Syre made", dir)
			}
			return protocol.GitCheckoutCleanupResult{OK: true}, gitutil.RemoveCheckout(ctx, dir, true)
		})
}

// recvCheckpointCreate records a decision checkpoint of a working tree.
func (d *Daemon) recvCheckpointCreate(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgCheckpointCreateResult, 10*time.Second,
		func(r protocol.CheckpointCreateRequest) string { return r.Workdir },
		func(err error) protocol.CheckpointCreateResult {
			return protocol.CheckpointCreateResult{Error: err.Error()}
		},
		func(ctx context.Context, dir string, r protocol.CheckpointCreateRequest) (protocol.CheckpointCreateResult, error) {
			ref, sha, err := gitutil.CreateDecisionCheckpoint(ctx, dir, r.QuestionSID)
			return protocol.CheckpointCreateResult{OK: true, Ref: ref, SHA: sha}, err
		})
}

// recvCheckpointRevert reverts a working tree to a decision checkpoint.
func (d *Daemon) recvCheckpointRevert(ctx context.Context, env protocol.Envelope) {
	serveWorkdir(d, ctx, env, protocol.MsgCheckpointRevertResult, 15*time.Second,
		func(r protocol.CheckpointRevertRequest) string { return r.Workdir },
		func(err error) protocol.CheckpointRevertResult {
			return protocol.CheckpointRevertResult{Error: err.Error()}
		},
		func(ctx context.Context, dir string, r protocol.CheckpointRevertRequest) (protocol.CheckpointRevertResult, error) {
			return protocol.CheckpointRevertResult{OK: true}, gitutil.RevertToDecisionCheckpoint(ctx, dir, r.Ref)
		})
}
