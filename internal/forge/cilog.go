package forge

import (
	"fmt"
	"io"
	"regexp"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/digest"
)

// LogTailBytes is how much of a failed CI job's log is read for its digest: its end.
const LogTailBytes = 64 << 10

// ReadTail reads r to its end (at most limit bytes in all, 0 for no limit) and returns
// its last n bytes. A job's log can be large; only its end says why it failed.
func ReadTail(r io.Reader, n int, limit int64) ([]byte, error) {
	if limit > 0 {
		r = io.LimitReader(r, limit)
	}
	ring := make([]byte, 0, n)
	buf := make([]byte, 32<<10)
	for {
		k, err := r.Read(buf)
		if k > 0 {
			ring = append(ring, buf[:k]...)
			if len(ring) > n {
				ring = append(ring[:0], ring[len(ring)-n:]...)
			}
		}
		if err == io.EOF {
			return ring, nil
		}
		if err != nil {
			return ring, err
		}
	}
}

var (
	// actionsStamp is the time GitHub Actions puts before every log line.
	actionsStamp = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z ?`)
	// gitlabSection is GitLab CI's collapsible section marker.
	gitlabSection = regexp.MustCompile(`section_(start|end):\d+:[A-Za-z0-9_.-]+(\[[^\]]*\])?\r?`)
)

// FailureDigest is the digest of a failed CI job (system: "GitHub Actions", "GitLab CI"):
// what failed, on which commit, the failing tests the log names and its last meaningful
// lines. Its Text stays within the 250-token digest budget.
func FailureDigest(system, job, sha string, log []byte) protocol.RunDigest {
	clean := gitlabSection.ReplaceAll(actionsStamp.ReplaceAll(log, nil), nil)
	sha = gitutil.ShortSHA(sha)
	return digest.Build(digest.Input{

		TaskStatus:      protocol.TaskStatusFailed,
		FailureCategory: protocol.ErrKindVerify,
		Summary:         fmt.Sprintf("%s job %s failed on %s.", system, job, sha),
		Output:          clean,
		ExitCode:        1,
	})
}
