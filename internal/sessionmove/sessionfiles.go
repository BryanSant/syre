package sessionmove

import (
	"context"
	"sync"

	"github.com/BryanSant/syre/internal/blob"
)

// SessionFiles are the agent session files in transit (a machine switch's): the old
// machine's upload and the new machine's download of each, scoped to the move's op id.
// It is a blob.UploadScope, a blob.DownloadScope and a blob.Referrer.
type SessionFiles struct {
	mu  sync.Mutex
	ops map[string]*sessionFile
}

// sessionFile is one session file in transit: the machines it moves between and, once
// the old machine uploaded it, its digest.
type sessionFile struct {
	from, to string
	digest   string
}

// begin opens the move opID of a session file from one machine to another.
func (s *SessionFiles) begin(opID, from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ops == nil {
		s.ops = map[string]*sessionFile{}
	}
	s.ops[opID] = &sessionFile{from: from, to: to}
}

// allow lets the new machine download the uploaded file with digest.
func (s *SessionFiles) allow(opID, digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op := s.ops[opID]; op != nil {
		op.digest = digest
	}
}

// end closes the move opID.
func (s *SessionFiles) end(opID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ops, opID)
}

// AcceptsUpload admits the old machine's upload of a session file (blob.UploadScope).
func (s *SessionFiles) AcceptsUpload(_ context.Context, machine, scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.ops[scope]
	return op != nil && op.from == machine
}

// AcceptsDownload admits the new machine's download of it (blob.DownloadScope).
func (s *SessionFiles) AcceptsDownload(_ context.Context, machine, scope string, d blob.Digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.ops[scope]
	return op != nil && op.to == machine && op.digest != "" && op.digest == string(d)
}

// ReferencedDigests keeps the files in transit from the blob collector (blob.Referrer).
func (s *SessionFiles) ReferencedDigests(context.Context) ([]blob.Digest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []blob.Digest
	for _, op := range s.ops {
		if op.digest != "" {
			out = append(out, blob.Digest(op.digest))
		}
	}
	return out, nil
}
