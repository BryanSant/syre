package registry

import (
	"sync"
	"testing"
)

// An upload's lock serializes its requests and is gone once none holds it, so requests
// for ids that name no upload leave nothing behind.
func TestUploadLocksAreDroppedWhenUnused(t *testing.T) {
	s := &Service{uploads: map[string]*uploadLock{}}
	var wg sync.WaitGroup
	inside := 0
	for range 50 {
		wg.Go(func() {
			defer s.lockUpload("u1")()
			inside++ // the lock makes this safe (-race)
		})
		wg.Go(func() { s.lockUpload("unknown-" + t.Name())() })
	}
	wg.Wait()
	if inside != 50 {
		t.Fatalf("inside = %d", inside)
	}
	if len(s.uploads) != 0 {
		t.Fatalf("%d locks left", len(s.uploads))
	}
}
