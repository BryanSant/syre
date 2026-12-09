package guest

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/filelock"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/syrehome"
)

const registryFileName = "guests.json"

type registryFile struct {
	Guests map[string]Entry `json:"guests"`
}

// Registry maps guest worker IDs to their host-side proxy entries (<stateDir>/guests.json).
type Registry struct {
	guests map[string]Entry
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{guests: map[string]Entry{}}
}

// RegistryPath returns the path to guests.json under stateDir (defaulting to syrehome.StateDir()).
func RegistryPath(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		dir = syrehome.StateDir()
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, registryFileName)
}

// LoadRegistry loads guests.json from stateDir. A missing file returns an empty Registry.
func LoadRegistry(stateDir string) (*Registry, error) {
	path := RegistryPath(stateDir)
	if path == "" {
		return NewRegistry(), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewRegistry(), nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return NewRegistry(), nil
	}
	var f registryFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	r := NewRegistry()
	for id, e := range f.Guests {
		if e.WorkerID == "" {
			e.WorkerID = id
		}
		r.guests[strings.ToLower(e.WorkerID)] = e
	}
	return r, nil
}

// Save writes guests.json atomically with 0600 permissions inside a user-only directory.
func (r *Registry) Save(stateDir string) error {
	path := RegistryPath(stateDir)
	if path == "" {
		return errors.New("no state directory for guests.json")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := install.RestrictDir(dir); err != nil {
		return fmt.Errorf("restrict %s: %w", dir, err)
	}
	f := registryFile{Guests: make(map[string]Entry, len(r.guests))}
	for _, e := range r.guests {
		f.Guests[e.WorkerID] = e
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicfile.Write(path, raw, 0o600)
}

// registryLockWait bounds how long UpdateRegistry waits for another update of the same
// guests.json to finish.
const registryLockWait = 10 * time.Second

// UpdateRegistry applies fn to stateDir's guests.json under a cross-process lock
// (<guests.json>.lock) and saves the result, so concurrent guest operations, in this
// process or another, each see the others' entries. Nothing is saved when fn fails.
func UpdateRegistry(stateDir string, fn func(*Registry) error) error {
	path := RegistryPath(stateDir)
	if path == "" {
		return errors.New("no state directory for guests.json")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := lockRegistry(path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Release()
	reg, err := LoadRegistry(stateDir)
	if err != nil {
		return err
	}
	if err := fn(reg); err != nil {
		return err
	}
	return reg.Save(stateDir)
}

func lockRegistry(path string) (*filelock.Lock, error) {
	deadline := time.Now().Add(registryLockWait)
	for {
		l, err := filelock.TryLock(path)
		if !errors.Is(err, filelock.ErrLocked) {
			return l, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("lock %s: still held after %s", path, registryLockWait)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Get returns the Entry for workerID (case-insensitive).
func (r *Registry) Get(workerID string) (Entry, bool) {
	if r == nil {
		return Entry{}, false
	}
	e, ok := r.guests[strings.ToLower(strings.TrimSpace(workerID))]
	return e, ok
}

// FindByTarget returns the Entry for a given (kind, target), if registered.
func (r *Registry) FindByTarget(kind Kind, target string) (Entry, bool) {
	if r == nil {
		return Entry{}, false
	}
	for _, e := range r.guests {
		if e.Kind == kind && strings.EqualFold(e.Target, target) {
			return e, true
		}
	}
	return Entry{}, false
}

// Put inserts or replaces an Entry.
func (r *Registry) Put(e Entry) {
	if r.guests == nil {
		r.guests = map[string]Entry{}
	}
	r.guests[strings.ToLower(strings.TrimSpace(e.WorkerID))] = e
}

// Delete removes workerID from the registry and reports whether it was present.
func (r *Registry) Delete(workerID string) bool {
	if r == nil {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(workerID))
	_, ok := r.guests[key]
	delete(r.guests, key)
	return ok
}

// All returns all entries sorted by WorkerID.
func (r *Registry) All() []Entry {
	if r == nil {
		return nil
	}
	out := make([]Entry, 0, len(r.guests))
	for _, e := range r.guests {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerID < out[j].WorkerID })
	return out
}
