package host

import (
	"bufio"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

// The single-instance channel: the first app for a Syre home listens on a unix socket.
// A second one connects, sends "show", waits for "ok" and exits; the first brings its
// window forward.

const (
	cmdShow     = "show"
	dialTimeout = time.Second
	ioTimeout   = 2 * time.Second
)

// Show asks the app listening on path to bring its window forward. It reports whether
// one answered.
func Show(path string) bool {
	c, err := net.DialTimeout("unix", path, dialTimeout)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(ioTimeout))
	if _, err := c.Write([]byte(cmdShow + "\n")); err != nil {
		return false
	}
	reply, err := bufio.NewReader(c).ReadString('\n')
	return err == nil && strings.TrimSpace(reply) == "ok"
}

// Claim makes this process the app for path. running is true when another app already
// answered Show (this one should exit); otherwise ln is the listener to Serve. A socket
// file nobody answers on is a crashed app's and is replaced.
func Claim(path string) (ln net.Listener, running bool, err error) {
	for range 3 {
		if Show(path) {
			return nil, true, nil
		}
		ln, err = net.Listen("unix", path)
		if err == nil {
			_ = os.Chmod(path, 0o600)
			return ln, false, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, false, err
		}
		// Taken: by a stale file, or by an app that started just now. Ask again before
		// removing it.
		if Show(path) {
			return nil, true, nil
		}
		_ = os.Remove(path)
	}
	return nil, false, err
}

// Serve answers Show on ln, calling onShow for each, until ln is closed.
func Serve(ln net.Listener, onShow func()) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(ioTimeout))
			line, err := bufio.NewReader(c).ReadString('\n')
			if err != nil || strings.TrimSpace(line) != cmdShow {
				return
			}
			onShow()
			_, _ = c.Write([]byte("ok\n"))
		}()
	}
}
