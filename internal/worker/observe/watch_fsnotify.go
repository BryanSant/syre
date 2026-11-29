//go:build !darwin

package observe

import (
	"github.com/fsnotify/fsnotify"
)

// fsWatcher watches directories with fsnotify: inotify on Linux, ReadDirectoryChangesW
// on Windows. Both report writes to the files in a watched directory, so no file is
// watched on its own.
type fsWatcher struct {
	w      *fsnotify.Watcher
	events chan string
	done   chan struct{}
}

func newDirWatcher() (dirWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	fw := &fsWatcher{w: w, events: make(chan string, 256), done: make(chan struct{})}
	go fw.loop()
	return fw, nil
}

func (fw *fsWatcher) loop() {
	defer close(fw.events)
	for {
		select {
		case <-fw.done:
			return
		case ev, ok := <-fw.w.Events:
			if !ok {
				return
			}
			if ev.Op == fsnotify.Chmod {
				continue // an attribute alone: no session changed
			}
			select {
			case fw.events <- ev.Name:
			case <-fw.done:
				return
			}
		}
	}
}

func (fw *fsWatcher) AddDir(dir string, _ bool) error { return fw.w.Add(dir) }
func (fw *fsWatcher) Remove(path string)              { _ = fw.w.Remove(path) }
func (fw *fsWatcher) WatchFile(string) error          { return nil }
func (fw *fsWatcher) Events() <-chan string           { return fw.events }
func (fw *fsWatcher) Errors() <-chan error            { return fw.w.Errors }

func (fw *fsWatcher) Close() error {
	close(fw.done)
	return fw.w.Close()
}
