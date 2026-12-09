package worker

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/syrehome"
)

// Syre's own disk use: the disk meter's "Syre agents" part (protocol.WorkerMetrics
// SyreDiskMB). A background walk, never the heartbeat, sums the space taken by syred's
// state directory and every work root's .syre tree (checkouts, clones, linked files,
// pipeline runs) on the root volume the heartbeat reports. It runs syreDiskFirst after
// start and then every syreDiskEvery, on one goroutine with one lstat per entry
// (Windows: none, the directory listing carries the size), and stops at syreDiskBudget:
// the reading is then a lower bound (SyreDiskPartial). Heartbeats carry the last reading.

const (
	syreDiskFirst  = 30 * time.Second
	syreDiskEvery  = 10 * time.Minute
	syreDiskBudget = 20 * time.Second
)

// syreDiskReading is one walk's result.
type syreDiskReading struct {
	mb      uint64
	partial bool
}

// syreDiskLoop measures Syre's disk use until ctx ends.
func (d *Daemon) syreDiskLoop(ctx context.Context) {
	timer := time.NewTimer(syreDiskFirst)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		r := measureSyreDisk(ctx, d.syreDiskRoots(), syreDiskBudget)
		if ctx.Err() != nil {
			return
		}
		d.metrics.syreDisk.Store(&r)
		timer.Reset(syreDiskEvery)
	}
}

// syreDiskRoots are the directories whose files are Syre's: the state directory and the
// .syre tree of each work root syred may put checkouts under (its checkout roots, allowed
// roots, the policy's workspace roots and the default work root).
func (d *Daemon) syreDiskRoots() []string {
	cands := []string{d.stateDir()}
	work := append(slices.Clone(d.checkoutRoots()), d.cfg.AllowedRoots...)
	if pol := d.policySnapshot(); pol != nil {
		work = append(work, pol.WorkspaceRoots...)
	}
	if root, err := peekWorkdirRoot("", d.cfg.AllowedRoots); err == nil {
		work = append(work, root)
	}
	for _, r := range work {
		if p := gitutil.ExpandHome(r); p != "" {
			cands = append(cands, filepath.Join(p, gitutil.MetaDir))
		}
	}
	return syreDiskTargets(cands, onRootVolume)
}

// syreDiskTargets are the existing directories among cands on the root volume (onRoot),
// absolute, each once and none inside another (it would be counted twice).
func syreDiskTargets(cands []string, onRoot func(string) bool) []string {
	var dirs []string
	for _, c := range cands {
		if c == "" {
			continue
		}
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if fi, err := os.Stat(abs); err != nil || !fi.IsDir() || !onRoot(abs) {
			continue
		}
		dirs = append(dirs, abs)
	}
	// Shortest first, so a parent is kept before its children are looked at.
	slices.SortFunc(dirs, func(a, b string) int { return len(a) - len(b) })
	var out []string
	for _, d := range dirs {
		if !slices.ContainsFunc(out, func(o string) bool { return syrehome.Within(d, o) }) {
			out = append(out, d)
		}
	}
	return out
}

// measureSyreDisk sums the space the files under roots take (a hard-linked file once),
// stopping when ctx ends or after budget (partial).
func measureSyreDisk(ctx context.Context, roots []string, budget time.Duration) syreDiskReading {
	deadline := time.Now().Add(budget)
	var total uint64
	var n int
	partial := false
	seen := map[fileID]bool{}
	for _, root := range roots {
		// The callback returns no error, so neither does the walk.
		_ = filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // an unreadable entry is skipped
			}
			if n++; n%256 == 0 && (ctx.Err() != nil || !time.Now().Before(deadline)) {
				partial = true
				return fs.SkipAll
			}
			info, err := e.Info()
			if err != nil {
				return nil //nolint:nilerr // gone meanwhile
			}
			size, id, linked := diskUsage(info)
			if linked {
				if seen[id] {
					return nil
				}
				seen[id] = true
			}
			total += size
			return nil
		})
		if partial {
			break
		}
	}
	return syreDiskReading{mb: total >> 20, partial: partial}
}
