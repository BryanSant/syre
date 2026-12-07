// Package githostssh serves the hub's hosted repos over SSH (docs/design/githost.md,
// "SSH"), with golang.org/x/crypto/ssh: no shell, no PTY, no port forwarding. It takes
// public keys only, asks an Authenticator the hub supplies who a key is (a machine's
// fleet identity, a person's added key), and accepts exactly one kind of request: an exec
// of `git-upload-pack '<project>/<repo>.git'` or `git-receive-pack '<project>/<repo>.git'`.
// The conversation is piped through githost.Service.Serve, the code smart HTTP uses, so
// authorization, the per-repo lock of a push and the RefsUpdated it records are the same.
package githostssh

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/crypto/ssh"

	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubkey"
)

// Authenticator says who presents a public key. It returns an error wrapping
// hubapi.ErrUnauthorized for a key the hub does not know.
type Authenticator interface {
	Principal(ctx context.Context, key ssh.PublicKey) (hubapi.Principal, error)
}

// Defaults of Options.
const (
	DefaultMaxConns         = 64
	DefaultHandshakeTimeout = 30 * time.Second
	DefaultIdleTimeout      = 10 * time.Minute
)

// Options tune the server. Zero fields take the defaults.
type Options struct {
	// MaxConns bounds the connections served at once; more are closed at once.
	MaxConns int
	// HandshakeTimeout bounds the SSH handshake and the wait for the exec request.
	HandshakeTimeout time.Duration
	// IdleTimeout closes a connection with no traffic for this long (git itself is
	// bounded by [git] timeout_minutes).
	IdleTimeout time.Duration
	// Track, when set, is called when a connection starts (true) and ends (false): the
	// hub waits for the connections at shutdown before closing its database.
	Track  func(start bool)
	Logger *slog.Logger
}

// Server is the SSH server.
type Server struct {
	svc    *githost.Service
	auth   Authenticator
	config *ssh.ServerConfig
	opts   Options
	logger *slog.Logger
	sem    chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	lns    map[net.Listener]struct{}
	conns  map[net.Conn]struct{}
}

// Permissions extensions carrying the principal from the key check to the session.
const (
	extKind    = "syre-principal-kind"
	extName    = "syre-principal-name"
	extMachine = "syre-principal-machine"
)

// New returns a server for svc's repos with the host key hostKey.
func New(svc *githost.Service, auth Authenticator, hostKey ssh.Signer, opts Options) *Server {
	if opts.MaxConns <= 0 {
		opts.MaxConns = DefaultMaxConns
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{svc: svc, auth: auth, opts: opts, logger: logger, sem: make(chan struct{}, opts.MaxConns), ctx: ctx, cancel: cancel,
		lns: map[net.Listener]struct{}{}, conns: map[net.Conn]struct{}{}}
	// x/crypto's default key exchanges, ciphers and MACs: no weak ones.
	s.config = &ssh.ServerConfig{
		ServerVersion:     "SSH-2.0-Syre",
		MaxAuthTries:      6,
		PublicKeyCallback: s.checkKey,
	}
	s.config.AddHostKey(hostKey)
	return s
}

// checkKey authenticates a public key (the client proved it holds the private key).
func (s *Server) checkKey(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	p, err := s.auth.Principal(ctx, key)
	if err != nil {
		s.logger.Info("git ssh: key refused", "remote", meta.RemoteAddr().String(), "fingerprint", ssh.FingerprintSHA256(key), "err", err)
		return nil, errors.New("unknown key")
	}
	return &ssh.Permissions{Extensions: map[string]string{extKind: string(p.Kind), extName: p.Name, extMachine: p.MachineID}}, nil
}

// Serve accepts connections on ln until Close (it then returns nil) or ln fails.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	s.lns[ln] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.lns, ln)
		s.mu.Unlock()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		select {
		case s.sem <- struct{}{}:
		default:
			s.logger.Warn("git ssh: too many connections; closing one", "remote", conn.RemoteAddr().String(), "max", s.opts.MaxConns)
			_ = conn.Close() // over the limit: refused
			continue
		}
		if !s.track(conn, true) {
			<-s.sem
			_ = conn.Close() // the server is closing
			return nil
		}
		s.wg.Go(func() {
			defer func() {
				s.track(conn, false)
				<-s.sem
			}()
			s.serveConn(conn)
		})
	}
}

// track records a connection starting or ending; false when the server is closed.
func (s *Server) track(c net.Conn, start bool) bool {
	s.mu.Lock()
	if start {
		if s.closed {
			s.mu.Unlock()
			return false
		}
		s.conns[c] = struct{}{}
	} else {
		delete(s.conns, c)
	}
	s.mu.Unlock()
	if s.opts.Track != nil {
		s.opts.Track(start)
	}
	return true
}

// Close stops accepting, closes every connection and waits for their sessions.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancel()
	for ln := range s.lns {
		_ = ln.Close() // Serve returns
	}
	for c := range s.conns {
		_ = c.Close() // its sessions end
	}
	s.mu.Unlock()
	s.wg.Wait()
	return nil
}

// serveConn runs one SSH connection.
func (s *Server) serveConn(raw net.Conn) {
	conn := &idleConn{Conn: raw}
	conn.timeout.Store(int64(s.opts.HandshakeTimeout))
	defer func() { _ = conn.Close() }() // the connection is done
	sc, chans, reqs, err := ssh.NewServerConn(conn, s.config)
	if err != nil {
		s.logger.Debug("git ssh: handshake failed", "remote", raw.RemoteAddr().String(), "err", err)
		return
	}
	defer func() { _ = sc.Close() }() // the connection is done
	p := hubapi.Principal{Kind: hubapi.PrincipalKind(sc.Permissions.Extensions[extKind]), Name: sc.Permissions.Extensions[extName],
		MachineID: sc.Permissions.Extensions[extMachine]}
	go ssh.DiscardRequests(reqs)
	// Until an exec arrives the handshake timeout applies; git then runs bounded by its own.
	first := time.AfterFunc(s.opts.HandshakeTimeout, func() { _ = sc.Close() })
	var sessions sync.WaitGroup
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "Syre serves git only") // the client is told
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		sessions.Go(func() {
			s.session(p, ch, creqs, func() {
				first.Stop()
				conn.timeout.Store(int64(s.opts.IdleTimeout))
			})
		})
	}
	first.Stop()
	sessions.Wait()
}

// session handles one session channel: env GIT_PROTOCOL, then one exec.
func (s *Server) session(p hubapi.Principal, ch ssh.Channel, reqs <-chan *ssh.Request, started func()) {
	defer func() { _ = ch.Close() }() // the session is done
	protocol := ""
	for req := range reqs {
		switch req.Type {
		case "env":
			var kv struct{ Name, Value string }
			ok := ssh.Unmarshal(req.Payload, &kv) == nil && kv.Name == "GIT_PROTOCOL"
			if ok {
				protocol = kv.Value
			}
			reply(req, ok)
		case "exec":
			var c struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &c); err != nil {
				reply(req, false)
				return
			}
			reply(req, true)
			started()
			s.exec(p, ch, c.Command, protocol)
			return
		case "shell":
			reply(req, true)
			finish(ch, 1, fmt.Sprintf("Hi %s. Syre serves git over SSH, and no shell.\n", p.Name))
			return
		default:
			// pty-req, subsystem, x11-req, port forwarding, agent forwarding: none.
			reply(req, false)
		}
	}
}

// exec runs one git command and sends its exit status.
func (s *Server) exec(p hubapi.Principal, ch ssh.Channel, command, protocol string) {
	svc, project, repoRef, err := ParseCommand(command)
	if err != nil {
		finish(ch, 128, "fatal: "+err.Error()+"\n")
		return
	}
	ctx := s.ctx
	if err := githost.Authorize(p, svc); err != nil {
		finish(ch, 128, "fatal: "+err.Error()+"\n")
		return
	}
	repo, err := s.svc.Resolve(ctx, project, repoRef)
	if err != nil {
		finish(ch, 128, fmt.Sprintf("fatal: no hosted repo %s/%s\n", project, repoRef))
		return
	}
	err = s.svc.Serve(ctx, githost.Session{Principal: p, Repo: repo, Service: svc, Protocol: protocol, Stdin: ch, Stdout: ch})
	if err == nil {
		finish(ch, 0, "")
		return
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		s.logger.Info("git ssh: git failed", "service", svc, "repo_id", repo.RepoID, "by", p.Name, "err", err)
		finish(ch, uint32(ee.ExitCode()), "")
		return
	}
	s.logger.Warn("git ssh: session failed", "service", svc, "repo_id", repo.RepoID, "by", p.Name, "err", err)
	finish(ch, 128, "fatal: the hub could not serve the request\n")
}

// reply answers a request that wants one.
func reply(req *ssh.Request, ok bool) {
	if req.WantReply {
		_ = req.Reply(ok, nil) // the client went away: the session ends anyway
	}
}

// finish writes msg to the client's stderr, sends the exit status and ends the output.
func finish(ch ssh.Channel, status uint32, msg string) {
	if msg != "" {
		_, _ = io.WriteString(ch.Stderr(), msg) // the client went away: nothing to tell
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], status)
	_, _ = ch.SendRequest("exit-status", false, b[:]) // the client went away: nothing to tell
	_ = ch.CloseWrite()                               // the client went away: nothing to end
}

// ParseCommand reads an exec request's command: git-upload-pack or git-receive-pack and
// one path, quoted as git quotes it ('<project>/<repo>.git', a leading '/' allowed). The
// path is a project and a repo, each one segment: no traversal, nothing that names a
// file. git-upload-archive and anything else are refused.
func ParseCommand(cmd string) (svc githost.GitService, project, repo string, err error) {
	name, arg, ok := strings.Cut(strings.TrimSpace(cmd), " ")
	if !ok {
		return "", "", "", errors.New("only git-upload-pack and git-receive-pack are served over SSH")
	}
	if name == "git-upload-archive" {
		return "", "", "", errors.New("git archive is not served over SSH")
	}
	svc, err = githost.ParseGitService(name)
	if err != nil {
		return "", "", "", errors.New("only git-upload-pack and git-receive-pack are served over SSH")
	}
	path, err := unquote(strings.TrimSpace(arg))
	if err != nil {
		return "", "", "", err
	}
	project, repo, err = splitPath(path)
	if err != nil {
		return "", "", "", err
	}
	return svc, project, repo, nil
}

// unquote reads a path as git's sq_quote writes it ('a'\”b' for a'b), or a bare path
// with no shell syntax.
func unquote(s string) (string, error) {
	if s == "" {
		return "", errors.New("no repository path")
	}
	if s[0] != '\'' {
		for _, r := range s {
			if !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-", r)) {
				return "", fmt.Errorf("unquoted path %q", s)
			}
		}
		return s, nil
	}
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '\'' {
			return "", fmt.Errorf("badly quoted path %q", s)
		}
		end := strings.IndexByte(s[i+1:], '\'')
		if end < 0 {
			return "", fmt.Errorf("badly quoted path %q", s)
		}
		out.WriteString(s[i+1 : i+1+end])
		i += end + 2
		if i == len(s) {
			break
		}
		// Between quoted parts only an escaped quote or bang: \' or \!.
		if i+2 >= len(s) || s[i] != '\\' || (s[i+1] != '\'' && s[i+1] != '!') {
			return "", fmt.Errorf("badly quoted path %q", s)
		}
		out.WriteByte(s[i+1])
		i += 2
	}
	return out.String(), nil
}

// splitPath splits "<project>/<repo>[.git]" (one leading or trailing '/' allowed).
func splitPath(p string) (string, string, error) {
	p = strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
	parts := strings.Split(p, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("a repository path is <project>/<repo>.git, not %q", p)
	}
	for _, seg := range parts {
		if !validSegment(seg) {
			return "", "", fmt.Errorf("a repository path is <project>/<repo>.git, not %q", p)
		}
	}
	return parts[0], parts[1], nil
}

func validSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || len(seg) > 200 || strings.HasPrefix(seg, "-") || strings.HasPrefix(seg, "~") {
		return false
	}
	for _, r := range seg {
		if r == '\\' || r == 0 || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// idleConn closes a connection with no traffic for its timeout.
type idleConn struct {
	net.Conn
	timeout atomic.Int64
}

func (c *idleConn) extend() {
	if d := time.Duration(c.timeout.Load()); d > 0 {
		_ = c.SetDeadline(time.Now().Add(d)) // a closed connection fails its next read anyway
	}
}

func (c *idleConn) Read(b []byte) (int, error) {
	c.extend()
	return c.Conn.Read(b)
}

func (c *idleConn) Write(b []byte) (int, error) {
	c.extend()
	return c.Conn.Write(b)
}

// HostKeyFileName is the server's host key in the Syre home (ed25519, 0600; the public
// key beside it with ".pub").
const HostKeyFileName = "syre-git-host-key"

// LoadOrCreateHostKey returns the host key at path, generating it the first time.
func LoadOrCreateHostKey(path string) (ssh.Signer, error) {
	if _, err := hubkey.LoadOrCreate(path, "syre-git-host"); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("the git host key %s: %w", path, err)
	}
	return signer, nil
}

// Info is the SSH server listening on addr with hostKey, as people see it.
func Info(addr net.Addr, hostKey ssh.Signer) githost.SSHInfo {
	info := githost.SSHInfo{Listen: addr.String(), HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey.PublicKey()))),
		Fingerprint: ssh.FingerprintSHA256(hostKey.PublicKey())}
	if ta, ok := addr.(*net.TCPAddr); ok {
		info.Port = ta.Port
	}
	return info
}
