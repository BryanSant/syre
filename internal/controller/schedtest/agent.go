package schedtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
)

// EnvOrchestrator picks the orchestrator: unset or "scripted" for the scripted one (CI);
// an agent CLI name ("claude") runs that agent as the orchestrator, for manual
// evaluation. It needs the CLI installed and signed in, and spends its quota.
const EnvOrchestrator = "SYRE_SCHED_EVAL_ORCHESTRATOR"

// Agent is a real orchestrator agent CLI playing the scenarios over the orchestrator
// chat's MCP server, with the scheduler skill installed in PluginDir. Its tool calls
// go through a recording proxy, so it is scored like the scripted one.
type Agent struct {
	CLI          string // "claude"
	MCPURL       string // the chat's relayed MCP endpoint
	Token        string // the chat's bearer token
	PluginDir    string // syred's plugin folder with skills/syre-scheduler/SKILL.md
	SystemPrompt string // the orchestrator prompt the chat would carry
	Rec          *Recorder
	Timeout      time.Duration // per situation (default 5 minutes)
	WorkDir      string
}

func (a *Agent) Name() string { return "agent:" + a.CLI }

// Handle gives the agent the situation's prompt and returns its final answer.
func (a *Agent) Handle(ctx context.Context, s Situation) (Outcome, error) {
	if a.CLI != "claude" {
		return Outcome{}, fmt.Errorf("agent orchestrator %q is not supported (only claude)", a.CLI)
	}
	proxyURL, stop, err := recordingProxy(a.MCPURL, a.Rec)
	if err != nil {
		return Outcome{}, err
	}
	defer stop()
	dir := a.WorkDir
	if dir == "" {
		dir = os.TempDir()
	}
	cfg := map[string]any{"mcpServers": map[string]any{"syre": map[string]any{
		"type": "http", "url": proxyURL, "headers": map[string]string{"Authorization": "Bearer " + a.Token},
	}}}
	raw, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(dir, "sched-eval-mcp.json")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		return Outcome{}, err
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := []string{"-p", "--output-format", "text", "--mcp-config", cfgPath, "--strict-mcp-config",
		"--plugin-dir", a.PluginDir, "--allowedTools", "mcp__syre,Skill"}
	if a.SystemPrompt != "" {
		args = append(args, "--append-system-prompt", a.SystemPrompt)
	}
	cmd := executil.CommandContext(ctx, a.CLI, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(s.Prompt)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return Outcome{Summary: out.String()}, fmt.Errorf("%s: %w: %s", a.CLI, err, strings.TrimSpace(errb.String()))
	}
	return Outcome{Summary: strings.TrimSpace(out.String())}, nil
}

// recordingProxy serves a local endpoint that forwards to target and records each
// tools/call request in rec.
func recordingProxy(target string, rec *Recorder) (string, func(), error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", nil, err
	}
	rp := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: u.Scheme, Host: u.Host})
	rp.FlushInterval = -1 // MCP answers stream (SSE)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && rec != nil {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var msg struct {
				Method string `json:"method"`
				Params struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"params"`
			}
			if json.Unmarshal(body, &msg) == nil && msg.Method == "tools/call" {
				rec.Record(Call{Tool: msg.Params.Name, Args: msg.Params.Arguments})
			}
		}
		rp.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	stop := func() { _ = srv.Close() }
	return "http://" + ln.Addr().String() + u.Path, stop, nil
}

// ErrNoAgent is returned when the agent CLI is not installed.
var ErrNoAgent = errors.New("agent CLI not found")

// LookAgent checks the agent CLI is on PATH.
func LookAgent(cli string) error {
	if _, err := exec.LookPath(cli); err != nil {
		return fmt.Errorf("%w: %s", ErrNoAgent, cli)
	}
	return nil
}
