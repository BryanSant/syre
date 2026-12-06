package install

import (
	"context"
	"fmt"
	"time"
)

// launchctl bootout returns before launchd has finished tearing the job down. A bootstrap
// of the same label right after it can then fail with "Bootstrap failed: 5: Input/output
// error" (or 37, "Operation already in progress"), which left a replaced hub or syred
// unloaded and down until setup ran again (SYR-APH9M). launchdBootstrap retries: it boots
// the label out again, waits until launchd no longer knows it, backs off and loads again.

// launchdBootstrapAttempts is how many times launchdBootstrap tries before giving up.
const launchdBootstrapAttempts = 5

// launchdGoneWait bounds the wait for a booted-out label to disappear before a retry.
const launchdGoneWait = 5 * time.Second

// launchdPoll is how often the wait asks launchd whether the label is gone.
const launchdPoll = 100 * time.Millisecond

// launchdBootstrap loads the LaunchAgent at path (label is its Label) into the user's gui
// domain. The caller has booted out any previous version.
func (in *Installer) launchdBootstrap(ctx context.Context, label, path string) error {
	target := in.domain() + "/" + label
	var err error
	for attempt := 0; attempt < launchdBootstrapAttempts; attempt++ {
		if attempt > 0 {
			// The previous job, or a half-finished load, may still be there: unload it and
			// wait for launchd to let go of the label, then give it a moment more.
			_, _ = in.Runner.Run(ctx, "", "launchctl", "bootout", target)
			if werr := in.launchdWaitGone(ctx, target); werr != nil {
				return fmt.Errorf("%w (after %w)", werr, err)
			}
			if serr := in.sleep(ctx, time.Duration(attempt)*250*time.Millisecond); serr != nil {
				return fmt.Errorf("%w (after %w)", serr, err)
			}
		}
		if _, err = in.Runner.Run(ctx, "", "launchctl", "bootstrap", in.domain(), path); err == nil {
			if attempt > 0 {
				in.printf("Loaded %s on attempt %d (launchd was still unloading the previous one)\n", label, attempt+1)
			}
			return nil
		}
	}
	return fmt.Errorf("%w (tried %d times; run the command again, or: launchctl bootstrap %s %s)", err, launchdBootstrapAttempts, in.domain(), path)
}

// launchdWaitGone waits, up to launchdGoneWait, until `launchctl print target` fails,
// i.e. launchd has no job by that label. It returns early when the label is gone, and
// only fails when ctx ends; a label that never goes away just ends the wait.
func (in *Installer) launchdWaitGone(ctx context.Context, target string) error {
	for waited := time.Duration(0); waited < launchdGoneWait; waited += launchdPoll {
		if _, err := in.Runner.Run(ctx, "", "launchctl", "print", target); err != nil {
			return nil //nolint:nilerr // launchctl print fails once the label is gone
		}
		if err := in.sleep(ctx, launchdPoll); err != nil {
			return err
		}
	}
	return nil
}

// sleep waits d, or until ctx ends. Tests replace it through Installer.Sleep.
func (in *Installer) sleep(ctx context.Context, d time.Duration) error {
	if in.Sleep != nil {
		return in.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
