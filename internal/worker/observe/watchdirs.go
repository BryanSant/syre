package observe

import (
	"path/filepath"
	"time"
)

// The directories each source's sessions appear and change in (Watched), and the
// process caches the registry drops when a live session's process exits (ProcExpirer).

// WatchDirs implements Watched: projects/<slug>/ holds the transcripts, sessions/ the
// live pid files (rewritten as the status changes).
func (c *ClaudeSource) WatchDirs() []WatchDir {
	var out []WatchDir
	if c.Dirs == nil {
		return nil
	}
	for _, d := range c.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "projects"), Depth: 1},
				WatchDir{Path: filepath.Join(d.Dir, "sessions"), Files: true})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (c *ClaudeSource) ExpireProcs() {
	c.mu.Lock()
	c.tableAt = time.Time{}
	c.mu.Unlock()
}

// WatchDirs implements Watched: sessions/YYYY/MM/DD/rollout-*.jsonl.
func (c *CodexSource) WatchDirs() []WatchDir {
	if c.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range c.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "sessions"), Depth: 3})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (c *CodexSource) ExpireProcs() { c.procFinder().expire() }

// WatchDirs implements Watched: sessions/<cwd>/<id>/updates.jsonl (grok 1.x); for grok
// 2.0 agent-host/sessions/<id>/ (meta.json, session.sqlite and its WAL) and
// agent-host/session-leases/<id>.lock (taken while a grok runs the session).
func (g *GrokSource) WatchDirs() []WatchDir {
	if g.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range g.Dirs() {
		if d.Dir != "" {
			host := grokHostDir(d.Dir)
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "sessions"), Depth: 2},
				WatchDir{Path: filepath.Join(host, "sessions"), Depth: 1},
				WatchDir{Path: filepath.Join(host, "session-leases"), Files: true})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (g *GrokSource) ExpireProcs() { g.procFinder().expire() }

// WatchDirs implements Watched: session-state/<id>/ holds events.jsonl and the
// inuse.<pid>.hold of the copilot running it.
func (c *CopilotSource) WatchDirs() []WatchDir {
	if c.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range c.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "session-state"), Depth: 1})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (c *CopilotSource) ExpireProcs() {
	c.mu.Lock()
	c.tableAt = time.Time{}
	c.mu.Unlock()
}

// WatchDirs implements Watched: conversations/<id>.db, presence/<id>.lock, and the data
// dir's top-level files (conversation_summaries.db, history.jsonl).
func (a *AgySource) WatchDirs() []WatchDir {
	if a.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range a.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "conversations")},
				WatchDir{Path: filepath.Join(d.Dir, "presence")},
				WatchDir{Path: d.Dir, Files: true})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (a *AgySource) ExpireProcs() { a.procFinder().expire() }

// WatchDirs implements Watched: sessions/<yyyy>/<mm>/<dd>/<id>/ holds session.jsonl and the
// .session.lock of the muse running it.
func (m *MuseSource) WatchDirs() []WatchDir {
	if m.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range m.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "sessions"), Depth: 4})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (m *MuseSource) ExpireProcs() { m.procFinder().expire() }

// WatchDirs implements Watched: <sessions>/--<cwd>--/<time>_<id>.jsonl.
func (p *PiSource) WatchDirs() []WatchDir {
	if p.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range p.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: d.Dir, Depth: 1})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (p *PiSource) ExpireProcs() { p.procFinder().expire() }

// WatchDirs implements Watched: the data folder's opencode.db and its WAL.
func (o *OpencodeSource) WatchDirs() []WatchDir {
	if o.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range o.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: d.Dir, Files: true})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (o *OpencodeSource) ExpireProcs() { o.procFinder().expire() }

// WatchDirs implements Watched: sessions/<hash>/sess_<id>/ (session.json, rewritten as
// the status changes, and messages.jsonl) and session-leases/ (taken while kiro runs the
// session).
func (k *KiroSource) WatchDirs() []WatchDir {
	if k.Dirs == nil {
		return nil
	}
	var out []WatchDir
	for _, d := range k.Dirs() {
		if d.Dir != "" {
			out = append(out, WatchDir{Path: filepath.Join(d.Dir, "sessions"), Depth: 2},
				WatchDir{Path: filepath.Join(d.Dir, "session-leases"), Files: true})
		}
	}
	return out
}

// ExpireProcs implements ProcExpirer.
func (k *KiroSource) ExpireProcs() { k.procFinder().expire() }
