/**
 * Turns a tool call, as each agent reports it, into what a person reads: the command that
 * ran and its output, the diff an edit made, the file read, the pattern searched. Every
 * agent's input shape is normalised here, so the card templates never look at raw JSON.
 * Pure; no Angular.
 */
import { ShownToolCall } from '../../../core/models/agent-chat.models';
import { stripTerminal } from '../../../core/state/agent-text';

export type DiffLine = { op: ' ' | '-' | '+'; text: string } | { op: '@'; text: string };

export interface FileDiff {
  path: string;
  lines: DiffLine[];
  added: number;
  removed: number;
  /** The file was created (all lines added). */
  created?: boolean;
}

export type ToolView =
  | { shape: 'shell'; description: string; command: string; output: string; exitCode: number | null }
  | { shape: 'edit'; files: FileDiff[]; output: string }
  | { shape: 'read'; path: string; range: string; output: string }
  | { shape: 'search'; pattern: string; path: string; output: string }
  | { shape: 'fetch'; url: string; query: string; output: string }
  | { shape: 'agent'; description: string; agentType: string; prompt: string; output: string }
  | { shape: 'skill'; skill: string; args: string; output: string }
  | { shape: 'markdown'; output: string }
  | { shape: 'websearch'; query: string; sources: WebSource[]; output: string }
  | { shape: 'generic' };

export interface WebSource {
  title: string;
  url: string;
}

type Obj = Record<string, unknown>;

/**
 * Each call's last view and the fields it was made from. A streaming turn asks for every
 * tool call's view on each token (the activity steps are rebuilt), and a view parses the
 * input and may diff an edit; a call that has not changed keeps its view. Keyed by the
 * call object, compared by field: a store draft updates a call in place.
 */
const viewCache = new WeakMap<ShownToolCall, { deps: readonly unknown[]; view: ToolView }>();

/** The view for one call; 'generic' when nothing better is known. */
export function toolView(call: ShownToolCall): ToolView {
  const deps = [call.name, call.kind, call.title, call.status, call.exit_code, call.input, call.output, call.paths?.join('\0')];
  const hit = viewCache.get(call);
  if (hit && hit.deps.every((d, i) => d === deps[i])) return hit.view;
  const view = buildToolView(call);
  viewCache.set(call, { deps, view });
  return view;
}

function buildToolView(call: ShownToolCall): ToolView {
  const name = (call.name || '').toLowerCase();
  const input = parseInput(call.input ?? '');
  const output = tidyOutput(call.output ?? '');
  const kind = call.kind || '';

  if (isShell(name, kind)) {
    const shell = shellOf(input, call.input ?? '', call.title ?? '');
    if (shell.command) {
      const res = shellResult(call.output ?? '');
      let exitCode = typeof call.exit_code === 'number' ? call.exit_code : res.exitCode;
      // Without a structured result, a completed call ran to a zero exit (a failed one
      // is reported as failed); a wrapped result that omits the code keeps it unknown.
      if (exitCode === null && !res.known && call.status === 'completed' && !BACKGROUND.test(res.output)) exitCode = 0;
      return { shape: 'shell', description: shell.description, command: shell.command, output: res.output, exitCode };
    }
  }
  if (isEdit(name, kind)) {
    const files = editFiles(name, input, call.input ?? '', call.paths ?? [], output);
    if (files.length) return { shape: 'edit', files, output: editOutput(output) };
  }
  if (kind === 'read' || /^(read|read_file|view|view_file|cat)$/.test(name)) {
    const path = str(input, 'file_path', 'path', 'target_file', 'AbsolutePath', 'Path', 'notebook_path') || call.paths?.[0] || '';
    if (path) return { shape: 'read', path, range: readRange(input), output: stripReadNumbers(output) };
  }
  if (kind === 'fetch' || kind === 'search' || /^(websearch|web_search|search_web)$/.test(name)) {
    const found = webSearchSources(output);
    if (found.sources.length) {
      return { shape: 'websearch', query: str(input, 'query', 'Query', 'search_term') || found.query, sources: found.sources, output: found.text };
    }
  }
  if (kind === 'search' || /^(grep|glob|search|find|find_by_name|grep_search|file_search|codebase_search)$/.test(name)) {
    const pattern = str(input, 'pattern', 'glob_pattern', 'query', 'Query', 'Pattern', 'regex', 'glob');
    if (pattern) return { shape: 'search', pattern, path: str(input, 'path', 'paths', 'SearchPath', 'directory', 'target_directory') || call.paths?.[0] || '', output };
  }
  if (kind === 'fetch' || /^(webfetch|websearch|web_fetch|web_search|fetch|search_web|read_url_content)$/.test(name)) {
    const url = str(input, 'url', 'Url', 'URL');
    const query = str(input, 'query', 'Query', 'search_term');
    if (url || query) return { shape: 'fetch', url, query, output };
  }
  if (name === 'skill') {
    const skill = str(input, 'skill', 'name', 'command').replace(/^\//, '');
    if (skill) return { shape: 'skill', skill, args: str(input, 'args', 'arguments'), output };
  }
  if (isMcp(name) && looksLikeMarkdown(output)) return { shape: 'markdown', output };
  const subagentName = name === 'other' ? str(input, '_toolName', 'variant').toLowerCase() : name;
  if (/^(task|agent|spawn_agent|invoke_subagent|collabagenttoolcall|subagentactivity)$/.test(subagentName)) {
    const prompt = str(input, 'prompt', 'Prompt', 'message') || (input ? '' : (call.input ?? ''));
    const titleDesc = call.title && call.title.toLowerCase() !== name ? call.title.replace(/^(Agent|Sub-agent|Task): /i, '') : '';
    return {
      shape: 'agent',
      description: str(input, 'description', 'task_name', 'Role') || titleDesc,
      agentType: str(input, 'subagent_type', 'agent_type', 'TypeName'),
      prompt,
      output: agentResult(output),
    };
  }
  return { shape: 'generic' };
}

/** An MCP tool: Claude's mcp__server__tool, Codex's server.tool. */
function isMcp(name: string): boolean {
  return name.startsWith('mcp__') || /^[\w-]+\.[\w-]+$/.test(name);
}

/** Output with a heading or a fenced code block, as Playwright's "### Result" sections. */
export function looksLikeMarkdown(out: string): boolean {
  return /^#{1,6} \S/m.test(out) || /^ {0,3}(```|~~~)/m.test(out);
}

/**
 * The sources of a web search, from each agent's output: Claude's 'Links: [{title, url}]'
 * after "Web search results for query"; Grok's {"action": {"sources": [...]}} envelope;
 * Codex's {"action": {"type": "openPage", "url"}} item. text is what is left to read
 * (Claude's summary).
 */
export function webSearchSources(out: string): { sources: WebSource[]; query: string; text: string } {
  const sources: WebSource[] = [];
  const seen = new Set<string>();
  const add = (v: unknown) => {
    const o = typeof v === 'string' ? { url: v } : v && typeof v === 'object' ? (v as Obj) : null;
    const url = o && typeof o['url'] === 'string' ? o['url'].trim() : '';
    if (!url || seen.has(url)) return;
    seen.add(url);
    const title = o && typeof o['title'] === 'string' ? o['title'].trim() : '';
    sources.push({ title: title || url, url });
  };
  let query = '';
  let text = out;
  // Claude: one "Links: [json]" line per search.
  text = text.replace(/^Links: (\[.*\])[ \t]*$/gm, (line, json: string) => {
    try {
      const list = JSON.parse(json) as unknown;
      if (!Array.isArray(list)) return line;
      list.forEach(add);
      return '';
    } catch {
      return line;
    }
  });
  if (sources.length) {
    query = text.match(/^Web search results for query: "(.*)"$/m)?.[1] ?? '';
    text = text.replace(/^Web search results for query:.*$/m, '').replace(/^\s*REMINDER:[\s\S]*$/m, '').replace(/\n{3,}/g, '\n\n').trim();
    return { sources, query, text };
  }
  // Grok and Codex: a JSON envelope with an action.
  const t = out.trim();
  if (t.startsWith('{')) {
    try {
      const action = ((JSON.parse(t) as Obj)['action'] ?? null) as Obj | null;
      if (action && typeof action === 'object') {
        const list = action['sources'];
        if (Array.isArray(list)) list.forEach(add);
        add({ url: action['url'] });
        const q = action['query'];
        if (typeof q === 'string') query = q;
        else if (Array.isArray(action['queries'])) query = (action['queries'] as unknown[]).filter((x) => typeof x === 'string').join(', ');
        if (sources.length) return { sources, query, text: '' };
      }
    } catch {
      /* not an envelope */
    }
  }
  return { sources: [], query: '', text: out };
}

// --- input parsing ----------------------------------------------------------------------

/**
 * The input as an object: JSON, or, when the worker cut a long input short, the string
 * fields that survived the cut. null when the input is not JSON at all.
 */
export function parseInput(raw: string): Obj | null {
  let t = raw.trim();
  // Copilot passes apply_patch its patch as a JSON string.
  if (t.startsWith('"')) {
    try {
      const v = JSON.parse(t);
      if (typeof v === 'string') t = v.trim();
    } catch {
      /* not a JSON string */
    }
  }
  if (!t.startsWith('{')) return null;
  try {
    const v = JSON.parse(t);
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Obj) : null;
  } catch {
    return salvageJson(t);
  }
}

/** Top-level "key": "string" pairs of a truncated JSON object, the last one possibly unclosed. */
function salvageJson(t: string): Obj | null {
  const out: Obj = {};
  const re = /"([A-Za-z_][\w]*)"\s*:\s*"((?:[^"\\]|\\.)*)("|$)/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(t))) {
    try {
      out[m[1]] = JSON.parse(`"${m[2].replace(/\\$/, '')}"`);
    } catch {
      out[m[1]] = m[2];
    }
  }
  return Object.keys(out).length ? out : null;
}

function str(o: Obj | null, ...keys: string[]): string {
  if (!o) return '';
  for (const k of keys) {
    const v = o[k];
    if (typeof v === 'string' && v.trim()) return v;
  }
  return '';
}

// --- shell ----------------------------------------------------------------------------

function isShell(name: string, kind: string): boolean {
  return (
    kind === 'execute' ||
    /^(bash|powershell|shell|exec|exec_command|run_command|run_terminal_cmd|write_bash|write_powershell|local_shell|container\.exec)$/.test(name)
  );
}

/** A call that started a background command returns before it exits: no exit code yet. */
const BACKGROUND = /^(Command running in background with ID|Background command started successfully)/;

/** argv run through `bash -lc <script>` is the script. */
function commandLine(argv: unknown[]): string {
  const a = argv.filter((x): x is string => typeof x === 'string');
  const n = a.length;
  if (n >= 3 && (a[n - 2] === '-lc' || a[n - 2] === '-c')) return a[n - 1];
  return a.join(' ');
}

/** Codex's JavaScript exec cell: the commands it runs through tools.exec_command. */
const CODEX_CELL = /exec_command\(\{\s*"?cmd"?\s*:\s*"((?:[^"\\]|\\.)*)"/g;

function shellOf(input: Obj | null, raw: string, title: string): { command: string; description: string } {
  if (input) {
    const c = input['command'] ?? input['cmd'];
    let command = '';
    if (Array.isArray(c)) command = commandLine(c);
    else if (typeof c === 'string') command = c;
    command ||= str(input, 'CommandLine', 'commandLine', 'script');
    const description = str(input, 'description', 'explanation', 'toolSummary', 'justification');
    return { command, description: description === command ? '' : description };
  }
  const cell = [...raw.matchAll(CODEX_CELL)].map((m) => {
    try {
      return JSON.parse(`"${m[1]}"`) as string;
    } catch {
      return m[1];
    }
  });
  if (cell.length) return { command: cell.join('\n'), description: '' };
  if (/\btools\.\w+\(/.test(raw)) return { command: '', description: '' }; // another cell (write_stdin…)
  // A plain command line (Codex's live engine), or the title when no input was kept.
  const command = raw.trim() || title.replace(/^Run: /, '');
  return { command, description: '' };
}

/**
 * A tool output without the envelope its agent CLI put around it: line endings as \n,
 * Antigravity's "Created At / Completed At" header, and wrapper tags (Claude's
 * <tool_use_error>, <persisted-output> and trailing <system-reminder>s, Cursor's
 * <workspace_result>). Terminal colours are kept for the shell view.
 */
export function tidyOutput(raw: string): string {
  let s = raw.replace(/\r\n?/g, '\n');
  s = s.replace(/^Created At: [^\n]*\n(?:Completed At: [^\n]*\n)?/, '');
  s = s.replace(/^[ \t]*<system-reminder>[\s\S]*?<\/system-reminder>[ \t]*\n?/gm, '');
  s = s.replace(/^\s*<(tool_use_error|persisted-output|workspace_result|error)(?:\s[^>]*)?>\n?([\s\S]*?)\n?<\/\1>\s*$/, '$2');
  return s.replace(/\s+$/, '');
}

/** Header lines unified-exec style outputs start with, before "Output:". */
const RESULT_HEADER =
  /^(?:Exit code:? (-?\d+)|Process exited with code (-?\d+)|Command exited with code (-?\d+)\.?|Chunk ID: [^\n]*|Wall time:? [^\n]*|Original token count: [^\n]*|Script (?:completed|running))[ \t]*\n/i;

/**
 * The output to show and the exit code it reports, from each agent's envelope: Claude's
 * "Exit code N" before a failure; Codex's "Script completed / Wall time / Output:" cell
 * with a JSON result, unified-exec "Process exited with code N" headers and shell JSON;
 * Cursor's "Exit code: N / Command output:" with a fenced body; Antigravity's "Command
 * exited with code N."; Copilot's trailing <shellId: … exit code N>; ACP's
 * {exitCode, stdout, stderr}; a bare "exit code N".
 */
export function shellResult(raw: string): { output: string; exitCode: number | null; known: boolean } {
  let out = tidyOutput(raw);
  let exitCode: number | null = null;
  let known = false;
  const code = (v: string | undefined) => {
    if (v !== undefined) exitCode = Number(v);
  };
  for (let m = out.match(RESULT_HEADER); m; m = out.match(RESULT_HEADER)) {
    code(m[1] ?? m[2] ?? m[3]);
    known = true;
    out = out.slice(m[0].length).replace(/^\n+/, '');
  }
  if (known) {
    out = out.replace(/^(?:Command )?Output:[ \t]*\n\n?/i, '');
    // Cursor's trailer: "Command completed in N ms." and a note on shell state.
    out = out.replace(/(?:\n+(?:Command completed in [^\n]*|Shell state \(cwd, env vars\) persists[^\n]*))+\s*$/, '');
    const fenced = out.match(/^```[^\n]*\n([\s\S]*?)\n?```\s*$/);
    if (fenced) out = fenced[1];
  }
  const shellId = out.match(/\n*<shellId: [^>]*?exit code (-?\d+)>\s*$/);
  if (shellId) {
    code(shellId[1]);
    known = true;
    out = out.slice(0, shellId.index);
  }
  const t = out.trim();
  if (t.startsWith('{') && t.endsWith('}')) {
    try {
      const j = JSON.parse(t) as Obj;
      const meta = (j['metadata'] ?? {}) as Obj;
      const ec = j['exit_code'] ?? j['exitCode'] ?? meta['exit_code'];
      if ('output' in j || 'stdout' in j || ec !== undefined) {
        if (typeof ec === 'number') exitCode = ec;
        if (typeof j['output'] === 'string') {
          out = j['output'];
        } else if (Array.isArray(j['output']) && j['output'].every((b) => typeof b === 'number' && b >= 0 && b <= 255)) {
          out = new TextDecoder().decode(Uint8Array.from(j['output'] as number[]));
        } else {
          out = [j['stdout'], j['stderr']].filter((x): x is string => typeof x === 'string' && x !== '').join('\n');
          if (!out && typeof j['output_for_prompt'] === 'string') {
            out = (j['output_for_prompt'] as string).replace(/^exit: -?\d+\r?\n?/, '');
          }
        }
        known = true;
      }
    } catch {
      /* plain output that happens to look like JSON */
    }
  }
  const only = out.trim().match(/^exit code (-?\d+)$/i);
  if (only) {
    exitCode = Number(only[1]);
    out = '';
    known = true;
  }
  return { output: out.replace(/\s+$/, ''), exitCode, known };
}

/** Runners whose next word names what runs (`npx ng`, `npm run build`, `uv run pytest`). */
const RUNNERS = new Set(['npx', 'bunx', 'pnpx', 'npm', 'pnpm', 'yarn', 'bun', 'uv', 'poetry', 'cargo', 'go', 'docker', 'podman', 'kubectl', 'gh', 'git']);
/** Prefixes that say how a command runs, not what it is. */
const PREFIXES = new Set(['sudo', 'time', 'env', 'nice', 'nohup', 'exec', 'command', 'timeout']);
/** Steps that set up a command line rather than do its work. */
const SETUP = /^(cd|pushd|popd|export|set|source|\.|true|unset|ulimit|umask)$/;

/**
 * A few words naming what a command runs, for a card whose agent gave no description:
 * `cd web && npx ng test --watch=false` → `npx ng test`, `git -C repo status` → `git status`.
 */
export function shortCommand(command: string): string {
  let cmd = command.trim();
  // `bash -lc '<script>'` and friends: the script.
  const wrapped = cmd.match(/^(?:\S*\/)?(?:ba|z|da|k)?sh\s+-l?c\s+(?:(['"])([\s\S]*)\1|([\s\S]+?))\s*$/);
  if (wrapped) cmd = wrapped[2] ?? wrapped[3];
  const steps = cmd.split(/\n|&&|\|\||;|\|/).map((x) => x.trim()).filter(Boolean);
  for (const step of steps) {
    const words = step.split(/\s+/).filter((w) => !/^\w+=/.test(w)); // VAR=value
    while (words.length && PREFIXES.has(words[0])) {
      words.shift();
      if (words[0] && /^-/.test(words[0])) words.shift(); // `timeout 30`, `nice -n`
      if (words[0] && /^\d+[smh]?$/.test(words[0])) words.shift();
    }
    if (!words.length || SETUP.test(words[0])) continue;
    const prog = words[0].replace(/^.*\//, '').replace(/^['"]|['"]$/g, '');
    const out = [prog];
    const rest = words.slice(1);
    // Skip option pairs such as `git -C dir` or `go -C dir` before the subcommand.
    while (rest.length && /^-/.test(rest[0])) {
      if (/^-[A-Za-z]$/.test(rest[0])) rest.shift();
      rest.shift();
    }
    const word = (w: string | undefined) => !!w && /^[A-Za-z][\w:.-]*$/.test(w);
    if (word(rest[0])) {
      out.push(rest[0]);
      if (RUNNERS.has(prog) && ['run', 'exec', 'x'].includes(rest[0]) && word(rest[1])) out.push(rest[1]);
      else if (['npx', 'bunx', 'pnpx'].includes(prog) && word(rest[1])) out.push(rest[1]);
    }
    return out.join(' ');
  }
  return '';
}

// --- edits ----------------------------------------------------------------------------

function isEdit(name: string, kind: string): boolean {
  return (
    kind === 'edit' ||
    /^(edit|multiedit|write|create|str_replace|str_replace_editor|strreplace|search_replace|searchreplace|apply_patch|applypatch|patch|edit_file|write_file|replace_file_content|multi_replace_file_content|notebookedit|write_to_file)$/.test(name)
  );
}

function editFiles(name: string, input: Obj | null, raw: string, paths: string[], output = ''): FileDiff[] {
  if (!input && raw.trim().startsWith('"')) {
    try {
      raw = JSON.parse(raw.trim()) as string;
    } catch {
      /* keep as is */
    }
  }
  if (!input) {
    if (raw.includes('*** Begin Patch') || /^\*\*\* (Update|Add|Delete) File: /m.test(raw)) return codexPatch(raw);
    if (/^(---|\+\+\+|@@) /m.test(raw)) return unifiedDiff(raw, paths);
    if (/^(---|\+\+\+|@@) /m.test(output)) return unifiedDiff(output, paths);
    return [];
  }
  const path = str(input, 'file_path', 'path', 'target_file', 'TargetFile', 'Path', 'AbsolutePath', 'notebook_path') || paths[0] || '';
  const patch = str(input, 'patch', 'input', 'diff');
  if (patch && /^\*\*\* Begin Patch/m.test(patch)) return codexPatch(patch);
  if (patch && /^(---|\+\+\+|@@) /m.test(patch)) return unifiedDiff(patch, paths);
  const edits = input['edits'] ?? input['ReplacementChunks'] ?? input['replacements'];
  if (Array.isArray(edits) && edits.length) {
    const lines: DiffLine[] = [];
    for (const e of edits as Obj[]) {
      const d = lineDiff(str(e, 'old_string', 'old_str', 'TargetContent', 'oldText'), str(e, 'new_string', 'new_str', 'ReplacementContent', 'newText'));
      if (lines.length) lines.push({ op: '@', text: '' });
      lines.push(...d);
    }
    return [summarise(path, lines)];
  }
  const oldText = str(input, 'old_string', 'old_str', 'TargetContent', 'Target', 'oldText', 'old_text');
  const newText = str(input, 'new_string', 'new_str', 'ReplacementContent', 'Replacement', 'newText', 'new_text');
  if (oldText || newText) return [summarise(path, lineDiff(oldText, newText))];
  const content = str(input, 'content', 'Content', 'file_text', 'CodeContent', 'code_edit', 'contents', 'new_source');
  if (content) return [{ ...summarise(path, splitLines(content).map((text) => ({ op: '+' as const, text }))), created: /write|create/.test(name) }];
  if (/^(---|\+\+\+|@@) /m.test(output)) return unifiedDiff(output, paths);
  return [];
}

function summarise(path: string, lines: DiffLine[]): FileDiff {
  return { path, lines, added: lines.filter((l) => l.op === '+').length, removed: lines.filter((l) => l.op === '-').length };
}

function splitLines(s: string): string[] {
  const lines = s.replace(/\r\n?/g, '\n').split('\n');
  if (lines.length > 1 && lines[lines.length - 1] === '') lines.pop();
  return lines;
}

/** A Codex apply_patch envelope: one diff per file. */
export function codexPatch(patch: string): FileDiff[] {
  const files: FileDiff[] = [];
  let cur: FileDiff | null = null;
  for (const line of splitLines(patch)) {
    const f = line.match(/^\*\*\* (Update|Add|Delete) File: (.+?)\s*$/);
    if (f) {
      cur = { path: f[2], lines: [], added: 0, removed: 0, created: f[1] === 'Add' };
      files.push(cur);
      continue;
    }
    if (!cur || /^\*\*\* (Begin|End) Patch/.test(line) || line.startsWith('*** End of File')) continue;
    const mv = line.match(/^\*\*\* Move to: (.+)$/);
    if (mv) {
      cur.path = `${cur.path} → ${mv[1]}`;
      continue;
    }
    pushDiffLine(cur, line);
  }
  return files;
}

/** A unified diff (git or codex fileChange): one diff per file. */
export function unifiedDiff(diff: string, paths: string[] = []): FileDiff[] {
  const files: FileDiff[] = [];
  let cur: FileDiff | null = null;
  for (const line of splitLines(diff)) {
    if (line.startsWith('diff --git') || line.startsWith('index ')) continue;
    if (line.startsWith('--- ')) {
      cur = { path: paths[files.length] ?? '', lines: [], added: 0, removed: 0, created: line.includes('/dev/null') };
      files.push(cur);
      continue;
    }
    if (line.startsWith('+++ ') && cur) {
      const p = line.slice(4).replace(/^b\//, '').trim();
      if (p !== '/dev/null' && !cur.path) cur.path = p;
      continue;
    }
    if (!cur) {
      cur = { path: paths[0] ?? '', lines: [], added: 0, removed: 0 };
      files.push(cur);
    }
    pushDiffLine(cur, line);
  }
  return files;
}

function pushDiffLine(f: FileDiff, line: string): void {
  if (line.startsWith('@@')) f.lines.push({ op: '@', text: line.replace(/^@@\s*/, '').replace(/\s*@@$/, '').replace(/^-\d.*?@@\s*/, '') });
  else if (line.startsWith('+')) {
    f.lines.push({ op: '+', text: line.slice(1) });
    f.added++;
  } else if (line.startsWith('-')) {
    f.lines.push({ op: '-', text: line.slice(1) });
    f.removed++;
  } else if (line.startsWith('\\')) return;
  else f.lines.push({ op: ' ', text: line.startsWith(' ') ? line.slice(1) : line });
}

/** Above this many lines a side, an edit shows as all-removed then all-added. */
const DIFF_MAX = 400;

/** A line diff of old → new (LCS), with unchanged runs cut to three lines of context. */
export function lineDiff(oldText: string, newText: string): DiffLine[] {
  const a = oldText ? splitLines(oldText) : [];
  const b = newText ? splitLines(newText) : [];
  if (a.length > DIFF_MAX || b.length > DIFF_MAX) {
    return [...a.map((text) => ({ op: '-' as const, text })), ...b.map((text) => ({ op: '+' as const, text }))];
  }
  const n = a.length;
  const m = b.length;
  const lcs: number[][] = Array.from({ length: n + 1 }, () => new Array<number>(m + 1).fill(0));
  for (let i = n - 1; i >= 0; i--) for (let j = m - 1; j >= 0; j--) lcs[i][j] = a[i] === b[j] ? lcs[i + 1][j + 1] + 1 : Math.max(lcs[i + 1][j], lcs[i][j + 1]);
  const out: DiffLine[] = [];
  let i = 0;
  let j = 0;
  while (i < n || j < m) {
    if (i < n && j < m && a[i] === b[j]) {
      out.push({ op: ' ', text: a[i++] });
      j++;
    } else if (i < n && (j === m || lcs[i + 1][j] >= lcs[i][j + 1])) out.push({ op: '-', text: a[i++] });
    else out.push({ op: '+', text: b[j++] });
  }
  return trimContext(out, 3);
}

function trimContext(lines: DiffLine[], ctx: number): DiffLine[] {
  const keep = lines.map((l) => l.op !== ' ');
  const near = lines.map((_, k) => {
    for (let d = -ctx; d <= ctx; d++) if (keep[k + d]) return true;
    return false;
  });
  const out: DiffLine[] = [];
  let gap = false;
  lines.forEach((l, k) => {
    if (near[k]) {
      if (gap && out.length) out.push({ op: '@', text: '' });
      out.push(l);
      gap = false;
    } else gap = true;
  });
  return out;
}

/** Claude's "The file … has been updated. Here's the result of running `cat -n`…" adds nothing to a diff. */
function editOutput(out: string): string {
  const t = out.trim();
  if (/^(---|\+\+\+|@@) /m.test(t)) return '';
  if (
    /^(The file .* has been (updated|created)|File created successfully|Success\. Updated the following files|edited |created |Added \d+ file\(s\)|Made \d+ replacements? in|Created file\.|Applied \d+ edits? to)/i.test(t)
  )
    return '';
  return t;
}

// --- read / agent ---------------------------------------------------------------------

function readRange(input: Obj | null): string {
  if (!input) return '';
  const num = (k: string) => (typeof input[k] === 'number' ? (input[k] as number) : typeof input[k] === 'string' && /^\d+$/.test(input[k] as string) ? Number(input[k]) : null);
  const offset = num('offset') ?? num('StartLine') ?? num('start_line') ?? num('line');
  const limit = num('limit');
  const end = num('EndLine') ?? num('end_line') ?? (offset !== null && limit !== null ? offset + limit - 1 : null);
  if (offset !== null && end !== null) return `lines ${offset}–${end}`;
  if (offset !== null) return `from line ${offset}`;
  if (limit !== null) return `first ${limit} lines`;
  return '';
}

/** Claude's Read output numbers each line ("    12→text"); the card shows the text. */
function stripReadNumbers(out: string): string {
  const lines = out.split('\n');
  const body = /^Showing lines \d+-\d+ of \d+\n/.test(out) ? lines.slice(1) : lines; // Antigravity
  const num = /^\s*\d+(?:→|\t|: )/;
  const numbered = body.filter((l) => num.test(l)).length;
  if (numbered < Math.max(1, body.length * 0.8)) return out;
  return body.map((l) => l.replace(num, '')).join('\n');
}

/** A sub-agent's result without the CLI's trailing "agentId: … <usage>…</usage>" note. */
function agentResult(out: string): string {
  return out
    .replace(/\n*agentId: [^\n]*(\n<usage>[\s\S]*?<\/usage>)?\s*$/, '')
    .replace(/\n*<usage>[\s\S]*?<\/usage>\s*$/, '')
    .trim();
}

// --- terminal output --------------------------------------------------------------------

export interface AnsiSpan {
  text: string;
  /** CSS classes for the span's colour and weight ('' when plain). */
  cls: string;
}

const FG = ['black', 'red', 'green', 'yellow', 'blue', 'magenta', 'cyan', 'white'];

/** Terminal output as styled spans: SGR colours and bold/dim kept, every other escape dropped. */
export function ansiSpans(src: string): AnsiSpan[] {
  const out: AnsiSpan[] = [];
  let fg = '';
  let bold = false;
  let dim = false;
  const push = (text: string) => {
    const t = stripTerminal(text);
    if (!t) return;
    const cls = [fg && `sy-ansi-${fg}`, bold && 'font-semibold', dim && 'opacity-70'].filter(Boolean).join(' ');
    const last = out[out.length - 1];
    if (last && last.cls === cls) last.text += t;
    else out.push({ text: t, cls });
  };
  let last = 0;
  for (const m of src.matchAll(/\x1b\[([0-9;]*)m/g)) {
    push(src.slice(last, m.index));
    last = m.index + m[0].length;
    const codes = m[1] === '' ? [0] : m[1].split(';').map(Number);
    for (let k = 0; k < codes.length; k++) {
      const c = codes[k];
      if (c === 0) [fg, bold, dim] = ['', false, false];
      else if (c === 1) bold = true;
      else if (c === 2) dim = true;
      else if (c === 22) [bold, dim] = [false, false];
      else if (c >= 30 && c <= 37) fg = FG[c - 30];
      else if (c >= 90 && c <= 97) fg = `bright-${FG[c - 90]}`;
      else if (c === 39) fg = '';
      else if (c === 38 || c === 48) k += codes[k + 1] === 5 ? 2 : codes[k + 1] === 2 ? 4 : 0; // 256/true colour: skipped
    }
  }
  push(src.slice(last));
  return out;
}

/** Long output is shown as its head and tail until expanded. */
export const OUTPUT_HEAD = 12;
export const OUTPUT_TAIL = 20;

export interface Clipped {
  head: string;
  tail: string;
  hidden: number;
}

/** Splits output longer than head + tail lines (plus a few) into its two ends. */
export function clipLines(text: string, head = OUTPUT_HEAD, tail = OUTPUT_TAIL): Clipped | null {
  const lines = text.split('\n');
  if (lines.length <= head + tail + 5) return null;
  return { head: lines.slice(0, head).join('\n'), tail: lines.slice(-tail).join('\n'), hidden: lines.length - head - tail };
}
