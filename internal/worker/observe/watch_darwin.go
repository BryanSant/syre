//go:build darwin

package observe

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// kqWatcher watches directories with kqueue. A directory's vnode reports its entries
// changing (a file created, removed or renamed), not writes to the files in it; files
// are watched on their own only where asked (AddDir with files, WatchFile), so a large
// session store costs one descriptor per directory, not one per transcript as with
// fsnotify's kqueue backend. FSEvents would need cgo.
type kqWatcher struct {
	kq     int
	events chan string
	errors chan error
	done   chan struct{}

	mu       sync.Mutex
	fds      map[string]int // watched path → its descriptor
	paths    map[int]string
	dirs     map[string]bool // directories added with AddDir
	dirFiles map[string]bool // directories whose files are watched too
	closed   bool
}

const kqVnodeNotes = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE

func newDirWatcher() (dirWatcher, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(kq)
	// An EVFILT_USER event wakes the loop on Close.
	var wake unix.Kevent_t
	wake.Ident, wake.Filter, wake.Flags = 0, unix.EVFILT_USER, unix.EV_ADD|unix.EV_CLEAR
	if _, err := unix.Kevent(kq, []unix.Kevent_t{wake}, nil, nil); err != nil {
		unix.Close(kq)
		return nil, err
	}
	w := &kqWatcher{kq: kq, events: make(chan string, 256), errors: make(chan error, 1), done: make(chan struct{}),
		fds: map[string]int{}, paths: map[int]string{}, dirs: map[string]bool{}, dirFiles: map[string]bool{}}
	go w.loop()
	return w, nil
}

func (w *kqWatcher) add(path string) error {
	if _, ok := w.fds[path]; ok {
		return nil
	}
	fd, err := unix.Open(path, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	var k unix.Kevent_t
	unix.SetKevent(&k, fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR|unix.EV_ENABLE)
	k.Fflags = kqVnodeNotes
	if _, err := unix.Kevent(w.kq, []unix.Kevent_t{k}, nil, nil); err != nil {
		unix.Close(fd)
		return err
	}
	w.fds[path], w.paths[fd] = fd, path
	return nil
}

func (w *kqWatcher) removeLocked(path string) {
	fd, ok := w.fds[path]
	if !ok {
		return
	}
	delete(w.fds, path)
	delete(w.paths, fd)
	unix.Close(fd) // closing the descriptor drops its kevent
}

// scanFiles watches the files now in dir and forgets those gone.
func (w *kqWatcher) scanFilesLocked(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := map[string]bool{}
	for _, e := range ents {
		if e.Type().IsRegular() {
			p := filepath.Join(dir, e.Name())
			now[p] = true
			_ = w.add(p)
		}
	}
	for p := range w.fds {
		if filepath.Dir(p) == dir && !now[p] && !w.dirs[p] {
			w.removeLocked(p)
		}
	}
}

func (w *kqWatcher) AddDir(dir string, files bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("watcher closed")
	}
	if err := w.add(dir); err != nil {
		return err
	}
	w.dirs[dir] = true
	if files {
		w.dirFiles[dir] = true
		w.scanFilesLocked(dir)
	}
	return nil
}

func (w *kqWatcher) Remove(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dirFiles[path] {
		delete(w.dirFiles, path)
		for p := range w.fds {
			if filepath.Dir(p) == path && !w.dirs[p] {
				w.removeLocked(p)
			}
		}
	}
	delete(w.dirs, path)
	w.removeLocked(path)
}

func (w *kqWatcher) WatchFile(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("watcher closed")
	}
	return w.add(path)
}

func (w *kqWatcher) Events() <-chan string { return w.events }
func (w *kqWatcher) Errors() <-chan error  { return w.errors }

func (w *kqWatcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.done)
	var trigger unix.Kevent_t
	trigger.Ident, trigger.Filter, trigger.Fflags = 0, unix.EVFILT_USER, unix.NOTE_TRIGGER
	_, _ = unix.Kevent(w.kq, []unix.Kevent_t{trigger}, nil, nil)
	w.mu.Unlock()
	return nil
}

func (w *kqWatcher) loop() {
	defer func() {
		w.mu.Lock()
		for p := range w.fds {
			w.removeLocked(p)
		}
		unix.Close(w.kq)
		w.mu.Unlock()
		close(w.events)
	}()
	buf := make([]unix.Kevent_t, 64)
	for {
		n, err := unix.Kevent(w.kq, nil, buf, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			select {
			case w.errors <- err:
			default:
			}
			return
		}
		var changed []string
		w.mu.Lock()
		for _, k := range buf[:n] {
			if k.Filter == unix.EVFILT_USER {
				w.mu.Unlock()
				return
			}
			path, ok := w.paths[int(k.Ident)]
			if !ok {
				continue
			}
			changed = append(changed, path)
			if k.Fflags&(unix.NOTE_DELETE|unix.NOTE_RENAME|unix.NOTE_REVOKE) != 0 {
				delete(w.dirs, path)
				delete(w.dirFiles, path)
				w.removeLocked(path) // gone or moved: the registry adds it again if it comes back
				continue
			}
			if w.dirFiles[path] && k.Fflags&unix.NOTE_WRITE != 0 {
				w.scanFilesLocked(path) // entries changed: watch the new files
			}
		}
		w.mu.Unlock()
		for _, p := range changed {
			select {
			case w.events <- p:
			case <-w.done:
				return
			}
		}
	}
}
