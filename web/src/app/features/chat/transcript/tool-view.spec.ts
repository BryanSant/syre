import { TestBed } from '@angular/core/testing';
import { describe, expect, it } from 'vitest';
import { AgentToolCall } from '../../../core/models/agent-chat.models';
import { ToolCallCardComponent } from './tool-call-card.component';
import { ansiSpans, clipLines, codexPatch, lineDiff, parseInput, shellResult, shortCommand, toolView } from './tool-view';

/**
 * Tool calls as the worker emits them (internal/worker/chat/claude.go claudeToolCall,
 * observe/codex.go codexToolCall, chat/codex.go codexToolCall), from real session shapes.
 */
const CLAUDE_BASH: AgentToolCall = {
  id: 'toolu_1',
  name: 'Bash',
  kind: 'execute',
  title: 'Run: cd web && npx ng test --watch=false',
  status: 'completed',
  input: '{"command":"cd web && npx ng test --watch=false","description":"Run the web unit tests"}',
  output: ' Test Files  3 passed (3)\n      Tests  45 passed (45)',
};
const CLAUDE_BASH_FAILED: AgentToolCall = {
  id: 'toolu_2',
  name: 'Bash',
  kind: 'execute',
  title: 'Run: go vet ./...',
  status: 'failed',
  input: '{"command":"go vet ./...","description":"Vet the Go packages"}',
  output: 'Exit code 1\n# github.com/x/y\n./a.go:3:2: unreachable code',
};
const CODEX_EXEC_CELL: AgentToolCall = {
  id: 'call_1',
  name: 'exec',
  kind: 'execute',
  title: 'Run: echo hi',
  status: 'completed',
  input: 'const r = await tools.exec_command({cmd:"echo hi"});\ntext(JSON.stringify(r));\n',
  output:
    'Script completed\nWall time 0.1 seconds\nOutput:\n{"chunk_id":"c0883e","wall_time_seconds":0.000009875,"exit_code":0,"original_token_count":1,"output":"hi\\n"}',
};
const CODEX_EXEC_FN: AgentToolCall = {
  id: 'call_2',
  name: 'exec_command',
  kind: 'execute',
  title: 'Run: make build',
  status: 'completed',
  input: '{"cmd":"make build"}',
  output: 'Exit code: 2\nWall time: 3.1 seconds\nOutput:\nmake: *** [build] Error 2',
};
const CODEX_LIVE_EXEC: AgentToolCall = {
  id: 'item_1',
  name: 'exec',
  kind: 'execute',
  title: 'Run: /bin/zsh -lc ls',
  status: 'failed',
  input: '/bin/zsh -lc ls',
  output: 'exit code 1',
};
const CLAUDE_EDIT: AgentToolCall = {
  id: 'toolu_3',
  name: 'Edit',
  kind: 'edit',
  title: 'Edit: /work/README.md',
  status: 'completed',
  paths: ['/work/README.md'],
  input: '{"file_path":"/work/README.md","old_string":"# Title\\nteh intro\\nend","new_string":"# Title\\nthe intro\\nend"}',
  output: 'The file /work/README.md has been updated successfully.',
};
const CLAUDE_WRITE: AgentToolCall = {
  id: 'toolu_4',
  name: 'Write',
  kind: 'edit',
  title: 'Write: /work/a.txt',
  status: 'completed',
  input: '{"file_path":"/work/a.txt","content":"one\\ntwo\\n"}',
  output: 'File created successfully at: /work/a.txt',
};
const CODEX_PATCH: AgentToolCall = {
  id: 'call_3',
  name: 'apply_patch',
  kind: 'edit',
  title: 'Edit: README.md',
  status: 'completed',
  paths: ['README.md'],
  input: '*** Begin Patch\n*** Update File: README.md\n@@\n-teh\n+the\n*** Add File: NEW.md\n+hello\n*** End Patch\n',
  output: 'Success. Updated the following files:\nM README.md\nA NEW.md\n',
};
const CODEX_LIVE_FILECHANGE: AgentToolCall = {
  id: 'item_2',
  name: 'patch',
  kind: 'edit',
  title: 'Edit: src/a.go',
  status: 'completed',
  paths: ['src/a.go'],
  input: '--- a/src/a.go\n+++ b/src/a.go\n@@ -1,3 +1,3 @@ package a\n func A() {\n-\treturn 1\n+\treturn 2\n }',
};

describe('toolView: shell', () => {
  it('Claude Bash: description, command, output and a zero exit', () => {
    expect(toolView(CLAUDE_BASH)).toEqual({
      shape: 'shell',
      description: 'Run the web unit tests',
      command: 'cd web && npx ng test --watch=false',
      output: ' Test Files  3 passed (3)\n      Tests  45 passed (45)',
      exitCode: 0,
    });
  });

  it('Claude Bash failure: the exit code comes out of the output', () => {
    expect(toolView(CLAUDE_BASH_FAILED)).toMatchObject({ exitCode: 1, output: '# github.com/x/y\n./a.go:3:2: unreachable code' });
  });

  it('Codex exec cell: the command from the cell, output and exit code from its JSON result', () => {
    expect(toolView(CODEX_EXEC_CELL)).toMatchObject({ shape: 'shell', command: 'echo hi', output: 'hi', exitCode: 0 });
  });

  it('Codex exec_command and the live engine', () => {
    expect(toolView(CODEX_EXEC_FN)).toMatchObject({ command: 'make build', exitCode: 2, output: 'make: *** [build] Error 2' });
    expect(toolView(CODEX_LIVE_EXEC)).toMatchObject({ command: '/bin/zsh -lc ls', exitCode: 1, output: '' });
  });

  it('argv commands run through bash -lc show the script; agy and Cursor shapes', () => {
    expect(toolView({ id: 'a', name: 'shell', kind: 'execute', input: '{"command":["bash","-lc","ls -la"]}' })).toMatchObject({ command: 'ls -la' });
    expect(toolView({ id: 'b', name: 'run_command', kind: 'execute', input: '{"CommandLine":"npm test","toolSummary":"Run tests"}' })).toMatchObject({
      command: 'npm test',
      description: 'Run tests',
    });
    expect(toolView({ id: 'c', name: 'Shell', kind: 'execute', input: '{"command":"git status"}', status: 'running' })).toMatchObject({
      command: 'git status',
      exitCode: null,
    });
  });

  it('a Codex poll of a running command (write_stdin) is not a command: generic', () => {
    expect(toolView({ id: 'd', name: 'exec', kind: 'execute', input: 'const r = await tools.write_stdin({session_id:1});' }).shape).toBe('generic');
  });

  // Real outputs from Cursor, Copilot, Antigravity and Codex session files (redacted).
  it('Cursor Shell: exit code, the fenced body, no trailer', () => {
    expect(
      toolView({
        id: 'cu',
        name: 'Shell',
        kind: 'execute',
        status: 'completed',
        input: '{"command":"hostname; whoami","description":"Check host identity"}',
        output:
          'Exit code: 0\n\nCommand output:\n\n```\nhost-mac.local\nuser\n\n```\n\nCommand completed in 375 ms.\n\nShell state (cwd, env vars) persists for subsequent calls.',
      }),
    ).toEqual({ shape: 'shell', description: 'Check host identity', command: 'hostname; whoami', output: 'host-mac.local\nuser', exitCode: 0 });
  });

  it('Copilot bash: the <shellId> trailer gives the exit code', () => {
    expect(
      toolView({
        id: 'co',
        name: 'bash',
        kind: 'execute',
        status: 'completed',
        input: '{"command":"du -d 1 -h ~/.local/share | sort -h","description":"Identify large local data folders","initial_wait":30}',
        output: '4.0K\t/u/.local/share/zsh\n8.5G\t/u/.local/share\n<shellId: 8 completed with exit code 3>',
      }),
    ).toMatchObject({ description: 'Identify large local data folders', output: '4.0K\t/u/.local/share/zsh\n8.5G\t/u/.local/share', exitCode: 3 });
  });

  it('Antigravity run_command: CRLF output after "Command exited with code N."', () => {
    expect(
      toolView({
        id: 'ag',
        name: 'run_command',
        kind: 'execute',
        status: 'completed',
        input: '{"BypassSandbox":true,"CommandLine":"go test ./internal/controller \\u0026\\u0026 make build","toolSummary":"Controller tests and build"}',
        output: 'Created At: 2026-11-22T18:52:25-07:00\nCompleted At: 2026-11-22T18:53:44-07:00\nCommand exited with code 0.\n\nCommand output:\nok  \tx/controller\t13.481s\r\ngo build -o bin/k ./cmd/k\r\n',
      }),
    ).toEqual({
      shape: 'shell',
      description: 'Controller tests and build',
      command: 'go test ./internal/controller && make build',
      output: 'ok  \tx/controller\t13.481s\ngo build -o bin/k ./cmd/k',
      exitCode: 0,
    });
  });

  it('Codex unified-exec header, legacy shell JSON and ACP terminal JSON', () => {
    expect(
      shellResult('Chunk ID: 1a2b3c\nWall time: 4.2 seconds\nProcess exited with code 0\nOriginal token count: 12\nOutput:\ngo build -o bin/syred ./cmd/syred\n'),
    ).toEqual({ output: 'go build -o bin/syred ./cmd/syred', exitCode: 0, known: true });
    expect(shellResult('{"output":"a.txt\\nb.txt\\n","metadata":{"exit_code":0,"duration_seconds":0.1}}')).toMatchObject({ output: 'a.txt\nb.txt', exitCode: 0 });
    expect(shellResult('{"exitCode":2,"stdout":"out","stderr":"err"}')).toMatchObject({ output: 'out\nerr', exitCode: 2 });
    expect(shellResult('{"type":"Bash","output":[104,105,10],"exit_code":0}')).toEqual({ output: 'hi', exitCode: 0, known: true });
  });

  it("Claude's <tool_use_error> shows as its message", () => {
    expect(
      toolView({ id: 'e', name: 'Bash', kind: 'execute', status: 'failed', input: '{"command":"cat x"}', output: '<tool_use_error>Cancelled: parallel tool call errored</tool_use_error>' }),
    ).toMatchObject({ output: 'Cancelled: parallel tool call errored', exitCode: null });
  });

  it('a command sent to the background has no exit code yet (Claude, Cursor)', () => {
    for (const output of ['Command running in background with ID: b1. Output is being written to: /t/b1.output.', 'Background command started successfully.\nShell ID: 2']) {
      expect(toolView({ id: 'bg', name: 'Bash', kind: 'execute', status: 'completed', input: '{"command":"make"}', output })).toMatchObject({ exitCode: null });
    }
  });

  it('salvages the command of an input the worker cut short', () => {
    expect(parseInput('{"command":"echo \\"a\\" && make","description":"Build it","run_in')).toEqual({ command: 'echo "a" && make', description: 'Build it' });
  });

  it('reads Codex results that omit the exit code as unknown', () => {
    expect(shellResult('Script completed\nWall time 1.2 seconds\nOutput:\n{"chunk_id":"d","output":""}')).toEqual({ output: '', exitCode: null, known: true });
  });

  it('prefers AgentToolCall.exit_code over parsing output text (SYR-QYAA4)', () => {
    // Non-zero exit_code with plain output that carries no exit code in text (Codex live).
    expect(
      toolView({ id: 'c1', name: 'exec', kind: 'execute', status: 'failed', input: 'go test ./...', output: 'FAIL\tpkg', exit_code: 2 }),
    ).toMatchObject({ shape: 'shell', command: 'go test ./...', output: 'FAIL\tpkg', exitCode: 2 });
    // Explicit exit_code: 0 wins even if output text happens to look like another code.
    expect(
      toolView({ id: 'c2', name: 'Bash', kind: 'execute', status: 'completed', input: '{"command":"echo hi"}', output: 'Exit code 9\nhi', exit_code: 0 }),
    ).toMatchObject({ shape: 'shell', output: 'hi', exitCode: 0 });
  });
});

describe('toolView: edits', () => {
  it('Claude Edit: a line diff with context, and the CLI confirmation dropped', () => {
    const v = toolView(CLAUDE_EDIT);
    expect(v).toMatchObject({ shape: 'edit', output: '' });
    if (v.shape !== 'edit') return;
    expect(v.files[0]).toMatchObject({ path: '/work/README.md', added: 1, removed: 1 });
    expect(v.files[0].lines).toEqual([
      { op: ' ', text: '# Title' },
      { op: '-', text: 'teh intro' },
      { op: '+', text: 'the intro' },
      { op: ' ', text: 'end' },
    ]);
  });

  it('Claude Write: the content as added lines of a new file', () => {
    const v = toolView(CLAUDE_WRITE);
    if (v.shape !== 'edit') throw new Error(v.shape);
    expect(v.files[0]).toMatchObject({ path: '/work/a.txt', added: 2, removed: 0, created: true });
  });

  it('Claude MultiEdit: each edit as its own hunk', () => {
    const v = toolView({
      id: 'm',
      name: 'MultiEdit',
      kind: 'edit',
      input: '{"file_path":"/w/a.ts","edits":[{"old_string":"a","new_string":"b"},{"old_string":"c","new_string":"d"}]}',
    });
    if (v.shape !== 'edit') throw new Error(v.shape);
    expect(v.files[0].lines.map((l) => l.op)).toEqual(['-', '+', '@', '-', '+']);
  });

  it('Codex apply_patch: one diff per file', () => {
    const v = toolView(CODEX_PATCH);
    if (v.shape !== 'edit') throw new Error(v.shape);
    expect(v.files.map((f) => [f.path, f.added, f.removed, !!f.created])).toEqual([
      ['README.md', 1, 1, false],
      ['NEW.md', 1, 0, true],
    ]);
    expect(v.output).toBe('');
  });

  it('Codex live fileChange: a unified diff', () => {
    const v = toolView(CODEX_LIVE_FILECHANGE);
    if (v.shape !== 'edit') throw new Error(v.shape);
    expect(v.files[0]).toMatchObject({ path: 'src/a.go', added: 1, removed: 1 });
    expect(v.files[0].lines[0]).toEqual({ op: '@', text: 'package a' });
  });

  it('Copilot str_replace_editor and agy replace_file_content', () => {
    expect(toolView({ id: 'c', name: 'str_replace_editor', kind: 'edit', input: '{"path":"/w/x","old_str":"1","new_str":"2"}' })).toMatchObject({
      shape: 'edit',
      files: [{ path: '/w/x', added: 1, removed: 1 }],
    });
    expect(
      toolView({ id: 'g', name: 'replace_file_content', kind: 'edit', input: '{"TargetFile":"/w/y","TargetContent":"a","ReplacementContent":"b"}' }),
    ).toMatchObject({ shape: 'edit', files: [{ path: '/w/y' }] });
  });

  it('Copilot apply_patch (a JSON string), agy edit_file and a Write cut short by the worker', () => {
    const co = toolView({ id: 'p', name: 'apply_patch', kind: 'edit', input: '"*** Begin Patch\\n*** Add File: /w/plan.md\\n+# Plan\\n*** End Patch\\n"' });
    expect(co).toMatchObject({ shape: 'edit', files: [{ path: '/w/plan.md', added: 1, created: true }] });
    const ag = toolView({ id: 'a', name: 'edit_file', kind: 'edit', input: '{"Path":"/w/p.go","Target":"\\tA = 1","Replacement":"\\tA = 1\\n\\tB = 2"}', output: 'Created At: x\nCompleted At: y\nMade 1 replacement in /w/p.go' });
    expect(ag).toMatchObject({ shape: 'edit', files: [{ path: '/w/p.go', added: 1, removed: 0 }], output: '' });
    // 93% of Claude Write inputs are longer than the worker keeps: historical ones were cut mid-string.
    const cut = toolView({ id: 'w', name: 'Write', kind: 'edit', input: '{"file_path":"/w/big.go","content":"package big\\n\\nfunc A() {}\\nfunc B() {\\n\\tretu' });
    expect(cut).toMatchObject({ shape: 'edit', files: [{ path: '/w/big.go', added: 5, created: true }] });
  });

  it('Write of a 50 KB file cut inside content stays valid JSON and renders its path and start as a diff', () => {
    const start = Array.from({ length: 40 }, (_, i) => `line ${i + 1}: const x${i + 1} = ${i + 1};`).join('\n') + '…';
    const input = JSON.stringify({ content: start, file_path: '/w/fifty-kb.ts' });
    expect(() => JSON.parse(input)).not.toThrow();
    const v = toolView({ id: 'w50', name: 'Write', kind: 'edit', input });
    if (v.shape !== 'edit') throw new Error(v.shape);
    expect(v.files[0]).toMatchObject({ path: '/w/fifty-kb.ts', added: 40, removed: 0, created: true });
    expect(v.files[0].lines[0]).toEqual({ op: '+', text: 'line 1: const x1 = 1;' });
    expect(v.files[0].lines[39].text.endsWith('…')).toBe(true);
  });

  it('keeps context to three lines either side of a change', () => {
    const old = Array.from({ length: 20 }, (_, i) => `l${i}`).join('\n');
    const d = lineDiff(old, old.replace('l10', 'L10'));
    expect(d.filter((l) => l.op === ' ').length).toBe(6);
    expect(d.filter((l) => l.op === '@').length).toBe(0);
    expect(codexPatch('*** Begin Patch\n*** Delete File: gone.txt\n*** End Patch')).toEqual([
      { path: 'gone.txt', lines: [], added: 0, removed: 0, created: false },
    ]);
  });

  it('Grok and ACP edits with unified diff output render the diff without duplicating it in output (SYR-CG12A)', () => {
    const grok = toolView({
      id: 'g1',
      name: 'SearchReplace',
      kind: 'edit',
      input: '{"variant":"SearchReplace","file_path":"/work/calc.go","old_string":"return a - b","new_string":"return a + b"}',
      output: '--- /work/calc.go\n+++ /work/calc.go\n@@ -1,1 +1,1 @@\n-return a - b\n+return a + b',
      paths: ['/work/calc.go'],
    });
    expect(grok).toMatchObject({ shape: 'edit', output: '', files: [{ path: '/work/calc.go', added: 1, removed: 1 }] });

    const acpOnlyOutput = toolView({
      id: 'g2',
      name: 'edit',
      kind: 'edit',
      input: '{"file_path":"/work/calc.go"}',
      output: '--- /work/calc.go\n+++ /work/calc.go\n@@ -1,1 +1,1 @@\n-return a - b\n+return a + b',
      paths: ['/work/calc.go'],
    });
    expect(acpOnlyOutput).toMatchObject({ shape: 'edit', output: '', files: [{ path: '/work/calc.go', added: 1, removed: 1 }] });
  });
});

describe('toolView: read, search, fetch, agent', () => {
  it('Claude Read: path and line range, line numbers stripped', () => {
    expect(
      toolView({ id: 'r', name: 'Read', kind: 'read', input: '{"file_path":"/w/a.go","offset":10,"limit":5}', output: '    10→package a\n    11→' }),
    ).toEqual({ shape: 'read', path: '/w/a.go', range: 'lines 10–14', output: 'package a\n' });
  });

  it('Claude Grep and WebFetch', () => {
    expect(toolView({ id: 's', name: 'Grep', kind: 'search', input: '{"pattern":"TODO","path":"/w"}', output: 'Found 2 files\na\nb' })).toMatchObject({
      shape: 'search',
      pattern: 'TODO',
      path: '/w',
    });
    expect(toolView({ id: 'f', name: 'WebFetch', kind: 'fetch', input: '{"url":"https://example.com","prompt":"title?"}' })).toMatchObject({
      shape: 'fetch',
      url: 'https://example.com',
    });
  });

  it('Claude Agent: prompt and the markdown result without the CLI usage note', () => {
    expect(
      toolView({
        id: 'a',
        name: 'Agent',
        kind: 'think',
        title: 'Agent: Find callers',
        input: '{"description":"Find callers","subagent_type":"Explore","prompt":"Find **all** callers"}',
        output: 'Found 3.\n\nagentId: a1b2 (use SendMessage)\n<usage>total_tokens: 10</usage>',
      }),
    ).toEqual({ shape: 'agent', description: 'Find callers', agentType: 'Explore', prompt: 'Find **all** callers', output: 'Found 3.' });
  });

  it("every agent's sub-agent call uses the agent card view (SYR-YY6DS)", () => {
    const cases: { label: string; call: AgentToolCall; desc: string; agentType?: string }[] = [
      {
        label: 'Cursor Task',
        call: { id: 'c1', name: 'Task', kind: 'think', title: 'Agent: Check callers', input: '{"description":"Check callers","prompt":"Find callers","subagent_type":"generalPurpose"}' },
        desc: 'Check callers',
        agentType: 'generalPurpose',
      },
      {
        label: 'ACP Task (legacy name=other)',
        call: { id: 'c2', name: 'other', kind: 'other', title: 'Task: Count files', input: '{"_toolName":"task","description":"Count files","prompt":"Run ls"}' },
        desc: 'Count files',
      },
      {
        label: 'Codex observed spawn_agent',
        call: { id: 'c3', name: 'spawn_agent', kind: 'think', title: 'Agent: pong_only', input: '{"task_name":"pong_only","message":"Reply pong"}' },
        desc: 'pong_only',
      },
      {
        label: 'Codex live collabAgentToolCall',
        call: { id: 'c4', name: 'collabAgentToolCall', kind: 'think', title: 'Start a sub-agent', input: 'Reply pong' },
        desc: 'Start a sub-agent',
      },
      {
        label: 'Codex live subAgentActivity',
        call: { id: 'c5', name: 'subAgentActivity', kind: 'think', title: 'Sub-agent: pong_only' },
        desc: 'pong_only',
      },
      {
        label: 'agy invoke_subagent',
        call: { id: 'c6', name: 'invoke_subagent', kind: 'think', title: 'Agent: Code Reviewer', input: '{"Prompt":"Review code","Role":"Code Reviewer","TypeName":"research"}' },
        desc: 'Code Reviewer',
        agentType: 'research',
      },
      {
        label: 'Copilot task',
        call: { id: 'c7', name: 'task', kind: 'think', title: 'Agent: Reply ok', input: '{"description":"Reply ok","prompt":"Say ok","agent_type":"general-purpose"}' },
        desc: 'Reply ok',
        agentType: 'general-purpose',
      },
    ];
    for (const c of cases) {
      const v = toolView(c.call);
      expect(v.shape, c.label).toBe('agent');
      if (v.shape === 'agent') {
        expect(v.description, c.label).toBe(c.desc);
        if (c.agentType) expect(v.agentType, c.label).toBe(c.agentType);
      }
    }
  });

  it('MCP output written in markdown gets a markdown view', () => {
    const out = '### Ran Playwright code\n```js\nawait page.goto("https://x.test");\n```\n### Page\n- Title: X';
    for (const name of ['mcp__plugin_playwright_playwright__browser_navigate', 'playwright.browser_navigate']) {
      const v = toolView({ id: 'x', name, kind: 'other', status: 'completed', input: '{"url":"https://x.test"}', output: out });
      expect(v.shape, name).toBe('markdown');
      if (v.shape === 'markdown') expect(v.output).toContain('### Page');
    }
    expect(toolView({ id: 'x', name: 'mcp__ka__ka_get', output: 'plain text, no markdown' }).shape).toBe('generic');
    expect(toolView({ id: 'x', name: 'Frobnicate', output: '# heading' }).shape).toBe('generic');
  });

  it('the card renders MCP markdown as headings and code blocks, never as HTML', () => {
    const fixture = TestBed.createComponent(ToolCallCardComponent);
    fixture.componentRef.setInput('call', {
      id: 'x',
      name: 'mcp__playwright__browser_snapshot',
      status: 'completed',
      output: '### Result\n```js\nfoo()\n```\n<img src=x onerror=alert(1)>',
    } as AgentToolCall);
    fixture.componentRef.setInput('open', true);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const box = el.querySelector('[data-testid="tool-markdown"]')!;
    expect(box.querySelector('h1,h2,h3,h4,h5,h6')?.textContent).toContain('Result');
    expect(box.querySelector('pre, code')).toBeTruthy();
    expect(box.querySelector('img')).toBeNull();
  });

  it('web searches list their sources, for Claude, Grok and Codex', () => {
    const claude = toolView({
      id: 'a',
      name: 'WebSearch',
      kind: 'fetch',
      input: '{"query":"angular signals"}',
      output:
        'Web search results for query: "angular signals"\n\nLinks: [{"title":"Signals","url":"https://angular.dev/guide/signals"},{"title":"Blog","url":"https://blog.example/s"}]\n\nSignals are reactive.\n\nREMINDER: You MUST include the sources above.',
    });
    expect(claude.shape).toBe('websearch');
    if (claude.shape === 'websearch') {
      expect(claude.query).toBe('angular signals');
      expect(claude.sources).toEqual([
        { title: 'Signals', url: 'https://angular.dev/guide/signals' },
        { title: 'Blog', url: 'https://blog.example/s' },
      ]);
      expect(claude.output).toBe('Signals are reactive.');
    }
    const grok = toolView({
      id: 'b',
      name: 'WebSearch',
      kind: 'search',
      input: '{"query":"go 1.26"}',
      output: '{"action":{"type":"search","query":"go 1.26","sources":[{"url":"https://go.dev/doc/go1.26","title":"Go 1.26"},{"url":"https://go.dev/blog"}]}}',
    });
    expect(grok.shape).toBe('websearch');
    if (grok.shape === 'websearch') expect(grok.sources.map((s) => s.title)).toEqual(['Go 1.26', 'https://go.dev/blog']);
    const codex = toolView({
      id: 'c',
      name: 'web_search',
      kind: 'fetch',
      title: 'Search the web: x',
      output: '{"action":{"type":"openPage","url":"https://example.com/a"}}',
    });
    expect(codex.shape).toBe('websearch');
    if (codex.shape === 'websearch') expect(codex.sources).toEqual([{ title: 'https://example.com/a', url: 'https://example.com/a' }]);
    // No sources: the old views.
    expect(toolView({ id: 'd', name: 'WebSearch', kind: 'fetch', input: '{"query":"q"}', output: 'plain' }).shape).toBe('fetch');
  });

  it('the card links http(s) sources only, with rel noopener noreferrer', () => {
    const fixture = TestBed.createComponent(ToolCallCardComponent);
    fixture.componentRef.setInput('call', {
      id: 'x',
      name: 'WebSearch',
      kind: 'fetch',
      status: 'completed',
      input: '{"query":"q"}',
      output: 'Links: [{"title":"Ok","url":"https://ok.test/a"},{"title":"Bad","url":"javascript:alert(1)"}]',
    } as AgentToolCall);
    fixture.componentRef.setInput('open', true);
    fixture.detectChanges();
    const anchors = Array.from((fixture.nativeElement as HTMLElement).querySelectorAll('[data-testid="tool-sources"] a'));
    expect(anchors.length).toBe(1);
    expect(anchors[0].getAttribute('href')).toBe('https://ok.test/a');
    expect(anchors[0].getAttribute('rel')).toBe('noopener noreferrer');
    expect((fixture.nativeElement as HTMLElement).querySelectorAll('[data-testid="tool-sources"] li').length).toBe(2);
  });

  it('an unknown tool stays generic', () => {
    expect(toolView({ id: 'x', name: 'mcp__ka__ka_get', input: '{"id":"SYR-1"}' }).shape).toBe('generic');
  });
});

describe('terminal output', () => {
  it('keeps SGR colours as classes and drops other escapes', () => {
    expect(ansiSpans('\x1b[1;31mFAIL\x1b[0m ok\x1b[2K\x1b[32m✓\x1b[39m')).toEqual([
      { text: 'FAIL', cls: 'sy-ansi-red font-semibold' },
      { text: ' ok', cls: '' },
      { text: '✓', cls: 'sy-ansi-green' },
    ]);
  });

  it('clips long output to its head and tail', () => {
    const text = Array.from({ length: 100 }, (_, i) => String(i)).join('\n');
    expect(clipLines(text)).toMatchObject({ hidden: 68 });
    expect(clipLines('a\nb')).toBeNull();
  });
});

describe('ToolCallCardComponent', () => {
  function render(call: AgentToolCall): HTMLElement {
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', call);
    f.detectChanges();
    const el = f.nativeElement as HTMLElement;
    el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    f.detectChanges();
    return el;
  }

  it('a shell call shows its description, $ command, output and exit; no JSON until Raw', () => {
    const el = render(CLAUDE_BASH_FAILED);
    expect(el.querySelector('[data-testid="tool-title"]')?.textContent?.trim()).toBe('Vet the Go packages');
    expect(el.querySelector('[data-testid="tool-command"]')?.textContent).toBe('$ go vet ./...');
    expect(el.querySelector('[data-testid="tool-output"]')?.textContent).toContain('unreachable code');
    expect(el.querySelector('[data-testid="tool-exit"]')?.textContent?.trim()).toBe('exit 1');
    expect(el.textContent).not.toContain('"command"');
  });

  it('collapsed, a shell card shows its description beside the icon and no command or output', () => {
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', CLAUDE_BASH);
    f.detectChanges();
    const el = f.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="tool-title"]')?.textContent).toBe('Run the web unit tests');
    expect(el.querySelector('[data-testid="tool-command"]')).toBeNull();
    expect(el.querySelector('[data-testid="tool-output"]')).toBeNull();
    expect(el.textContent).not.toContain('npx ng test');
  });

  it('shortCommand names what a command runs, without its setup', () => {
    const cases: [string, string][] = [
      ['make build', 'make build'],
      ['ls -la', 'ls'],
      ['cd web && npx ng test --watch=false', 'npx ng test'],
      ['git -C /w/repo status --short', 'git status'],
      ['/bin/zsh -lc ls', 'ls'],
      ["bash -lc 'cd /w && go test ./...'", 'go test'],
      ['FOO=1 sudo npm run build', 'npm run build'],
      ['timeout 30 uv run pytest -q', 'uv run pytest'],
      ['sleep 20; echo done; exit 2', 'sleep'],
      ['du -x -d 1 -h ~/.local/share | sort -h', 'du'],
      ['./scripts/release.sh v1', 'release.sh v1'],
      ['cd /w', ''],
    ];
    for (const [cmd, short] of cases) expect(shortCommand(cmd), cmd).toBe(short);
  });

  it('a shell card without a description says "Shell command: <program>" (Codex)', () => {
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', CODEX_EXEC_FN);
    f.detectChanges();
    const title = (f.nativeElement as HTMLElement).querySelector('[data-testid="tool-title"]')!;
    expect(title.textContent).toBe('Shell command: make build');
    expect(title.querySelector('code')?.textContent).toBe('make build');
  });

  it('a Skill card names its skill: "Using skill: ka", the name in bold', () => {
    const call: AgentToolCall = {
      id: 'sk',
      name: 'Skill',
      kind: 'other',
      title: 'Skill',
      status: 'completed',
      input: '{"skill":"ka","args":"SYR-77450"}',
      output: 'Launching skill: ka',
    };
    expect(toolView(call)).toEqual({ shape: 'skill', skill: 'ka', args: 'SYR-77450', output: 'Launching skill: ka' });
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', call);
    f.detectChanges();
    const title = (f.nativeElement as HTMLElement).querySelector('[data-testid="tool-title"]')!;
    expect(title.textContent).toBe('Using skill: ka');
    expect(title.querySelector('b')?.textContent).toBe('ka');
  });

  it('Raw shows the input JSON for any tool', async () => {
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', CODEX_EXEC_CELL);
    f.detectChanges();
    const el = f.nativeElement as HTMLElement;
    el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    f.detectChanges();
    el.querySelector<HTMLButtonElement>('[data-testid="tool-raw"]')!.click();
    f.detectChanges();
    expect(el.querySelector('[data-testid="tool-raw-input"]')?.textContent).toContain('tools.exec_command');
    expect(el.querySelector('[data-testid="tool-raw"]')?.getAttribute('aria-pressed')).toBe('true');
  });

  it('an edit shows a diff with +/− counts', () => {
    const el = render(CODEX_PATCH);
    expect(el.querySelectorAll('[data-testid="tool-diff"]').length).toBe(2);
    expect(el.querySelector('[data-op="-"]')?.textContent).toContain('teh');
    expect(el.querySelector('[data-op="+"]')?.textContent).toContain('the');
    expect(el.querySelector('[data-testid="tool-badge"]')?.textContent).toBe('+2 −1');
  });

  it('long shell output shows head and tail until Show more', () => {
    const output = Array.from({ length: 80 }, (_, i) => `line ${i}`).join('\n');
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', { ...CLAUDE_BASH, output });
    f.detectChanges();
    const el = f.nativeElement as HTMLElement;
    el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    f.detectChanges();
    const out = () => el.querySelector('[data-testid="tool-output"]')!.textContent!;
    expect(out()).not.toContain('line 40');
    expect(out()).toContain('line 79');
    el.querySelector<HTMLButtonElement>('[data-testid="tool-show-all"]')!.click();
    f.detectChanges();
    expect(out()).toContain('line 40');
  });

  it('shows a step count when collapsed and renders nested sub-agent steps inside the Agent card (SYR-YY6DS)', () => {
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', {
      id: 'ag1',
      name: 'Agent',
      kind: 'think',
      title: 'Agent: Run tests',
      status: 'completed',
      input: '{"description":"Run tests","prompt":"Run go test"}',
      output: 'All tests passed.',
    });
    f.componentRef.setInput('children', [
      {
        type: 'tool',
        key: 'tc:sub1',
        turnId: 't1',
        call: { id: 'sub1', name: 'Bash', kind: 'execute', title: 'Run: go test', status: 'completed', input: '{"command":"go test"}', output: 'PASS' },
        at: '2026-11-29T00:00:01Z',
      },
      {
        type: 'tool',
        key: 'tc:sub2',
        turnId: 't1',
        call: { id: 'sub2', name: 'Read', kind: 'read', title: 'Read: main.go', status: 'completed', input: '{"file_path":"/w/main.go"}' },
        at: '2026-11-29T00:00:02Z',
      },
    ]);
    f.detectChanges();
    const el = f.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="tool-badge"]')?.textContent).toBe('2 steps');
    expect(el.querySelector('[data-testid="tool-children"]')).toBeNull();

    // Expanding the Agent card reveals the nested steps inside it.
    el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    f.detectChanges();
    const childrenEl = el.querySelector('[data-testid="tool-children"]');
    expect(childrenEl).toBeTruthy();
    expect(childrenEl!.textContent).toContain('Steps (2)');
    expect(childrenEl!.querySelectorAll('sy-tool-call-card')).toHaveLength(2);
  });
});
