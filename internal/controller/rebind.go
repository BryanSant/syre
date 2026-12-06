package controller

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// SwapListener wraps a net.Listener so a running http.Server can hot-rebind between
// addresses (e.g. 127.0.0.1:8420 <-> :8420) without exiting Serve or dropping active
// HTTP/WebSocket connections.
type SwapListener struct {
	mu      sync.Mutex
	inner   net.Listener
	retired *atomic.Bool
	closed  bool
	conns   chan net.Conn
	done    chan struct{}
}

// NewSwapListener wraps ln and begins accepting connections from it.
func NewSwapListener(ln net.Listener) *SwapListener {
	s := &SwapListener{
		inner:   ln,
		retired: &atomic.Bool{},
		conns:   make(chan net.Conn, 64),
		done:    make(chan struct{}),
	}
	go s.acceptLoop(ln, s.retired)
	return s
}

func (s *SwapListener) acceptLoop(ln net.Listener, retired *atomic.Bool) {
	var tempDelay time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			if retired.Load() {
				return
			}
			select {
			case <-s.done:
				return
			default:
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else {
					tempDelay = min(tempDelay*2, time.Second)
				}
				select {
				case <-time.After(tempDelay):
					continue
				case <-s.done:
					return
				}
			}
			return
		}
		tempDelay = 0
		select {
		case s.conns <- c:
		case <-s.done:
			_ = c.Close()
			return
		}
	}
}

// Accept returns the next incoming connection from whichever listener is currently active.
func (s *SwapListener) Accept() (net.Conn, error) {
	select {
	case c := <-s.conns:
		return c, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

// Close stops accepting new connections and closes the active underlying listener.
func (s *SwapListener) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.retired.Store(true)
	ln := s.inner
	close(s.done)
	s.mu.Unlock()

	err := ln.Close()
	for {
		select {
		case c := <-s.conns:
			_ = c.Close()
		default:
			return err
		}
	}
}

// Addr returns the address of the currently active underlying listener.
func (s *SwapListener) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.Addr()
}

// Rebind replaces the underlying listener with a new TCP listener on addr. Existing
// accepted connections are untouched. If listening on addr fails, Rebind attempts to
// restore the previous listener before returning the error.
func (s *SwapListener) Rebind(addr string) (net.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	oldLn := s.inner
	oldAddr := oldLn.Addr().String()
	oldRetired := s.retired

	oldRetired.Store(true)
	_ = oldLn.Close()

	newLn, err := net.Listen("tcp", addr)
	if err != nil {
		// Best-effort rollback to the previous address so the hub stays reachable.
		if restored, rerr := net.Listen("tcp", oldAddr); rerr == nil {
			rFlag := &atomic.Bool{}
			s.inner = restored
			s.retired = rFlag
			go s.acceptLoop(restored, rFlag)
		}
		return nil, err
	}
	newFlag := &atomic.Bool{}
	s.inner = newLn
	s.retired = newFlag
	go s.acceptLoop(newLn, newFlag)
	return newLn.Addr(), nil
}
