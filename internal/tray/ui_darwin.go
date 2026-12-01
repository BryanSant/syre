package tray

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/syrehome"
)

// The macOS shell: the prebuilt NSStatusItem helper (mactray/tray.m) draws the icon and
// the menu; this side builds the menu and runs its actions (JSON lines over its stdin and
// stdout).
//
//go:embed mactray/syre-tray
var macHelper []byte

type macUI struct{}

func newUI() UI { return macUI{} }

func writeIfChanged(path string, b []byte, mode os.FileMode) error {
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, b) {
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type macMsg struct {
	Type    string `json:"type"`
	ID      any    `json:"id,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	Items   []Item `json:"items,omitempty"`
	Tooltip string `json:"tooltip,omitempty"`
	Title   string `json:"title,omitempty"`
	Message string `json:"message,omitempty"`
	Confirm string `json:"confirm,omitempty"`
	// App, on quit, is the bundle id of an app the helper quits too (Syre.app).
	App string `json:"app,omitempty"`
}

// quitMsg is the helper's quit after a confirmed Quit: Syre.app quits with it when it
// shows this home (it always runs the default home, ~/.syre).
func quitMsg(home string) macMsg {
	m := macMsg{Type: "quit"}
	if def, err := syrehome.Default(); err == nil && filepath.Clean(home) == def {
		m.App = AppBundleID
	}
	return m
}

func (macUI) Run(ctx context.Context, p *Provider) error {
	if len(macHelper) == 0 {
		return errors.New("this syre carries no menu bar helper")
	}
	dir := filepath.Join(p.Home, "app")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	helper := filepath.Join(dir, "syre-tray")
	icon1, icon2 := filepath.Join(dir, "tray-16.png"), filepath.Join(dir, "tray-32.png")
	for _, f := range []struct {
		path string
		b    []byte
		mode os.FileMode
	}{{helper, macHelper, 0o755}, {icon1, TemplatePNG(16), 0o644}, {icon2, TemplatePNG(32), 0o644}} {
		if err := writeIfChanged(f.path, f.b, f.mode); err != nil {
			return err
		}
	}
	cmd := exec.Command(helper, "--icon", icon1, "--icon2x", icon2)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var wmu sync.Mutex
	send := func(m macMsg) {
		b, err := json.Marshal(m)
		if err != nil {
			return
		}
		wmu.Lock()
		defer wmu.Unlock()
		_, _ = stdin.Write(append(b, '\n'))
	}
	menu := NewMenu(p)
	menu.Start(ctx)
	confirms := map[float64]chan bool{}
	var cmu sync.Mutex
	var nextID float64
	confirm := func(title, message, ok string) bool {
		cmu.Lock()
		nextID++
		id := nextID
		ch := make(chan bool, 1)
		confirms[id] = ch
		cmu.Unlock()
		send(macMsg{Type: "confirm", ID: id, Title: title, Message: message, Confirm: ok})
		select {
		case v := <-ch:
			return v
		case <-ctx.Done():
			return false
		}
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			var m macMsg
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			switch m.Type {
			case "opening":
				menu.Refresh()
			case "click":
				id, _ := m.ID.(string)
				go func() {
					if exit, _ := menu.Activate(ctx, id, confirm); exit {
						send(quitMsg(p.Home))
					}
				}()
			case "confirmed":
				id, _ := m.ID.(float64)
				cmu.Lock()
				ch := confirms[id]
				delete(confirms, id)
				cmu.Unlock()
				if ch != nil {
					ch <- m.OK
				}
			}
		}
	}()
	send(macMsg{Type: "menu", Items: menu.Items(), Tooltip: menu.Tooltip()})
	for {
		select {
		case <-ctx.Done():
			send(macMsg{Type: "quit"})
			_ = stdin.Close()
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
			}
			return nil
		case <-exited:
			_, _ = io.Copy(io.Discard, stdout)
			return cmd.Wait()
		case <-menu.Changed():
			send(macMsg{Type: "menu", Items: menu.Items(), Tooltip: menu.Tooltip()})
		}
	}
}
