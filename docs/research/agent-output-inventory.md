> Research snapshot (2026-11-29) for SYR-XBS8G-agent-output-inventory: every output shape the
> six agents put into a Syre chat, and how the web rendered it. Gathered on one macOS host
> from local session files; paths, hosts and prompts left out. Counts drift as agents change:
> re-run before relying on them.

# Agent output inventory

## Method

- Real session files were fed through the real producers: a throwaway test called each
  observe source's `Read` (`ClaudeSource`, `CodexSource`, `CopilotSource`, `CursorSource`,
  `GrokSource`, `AgySource`) over every local session and dumped the `AgentChatEvent`s,
  which a script aggregated. Nothing was committed from that run except the redacted
  fixtures.
- The live engines (`internal/worker/chat/claude.go`, `codex.go`, `acp.go`) were read, with
  their testdata streams; no live runs.
- Rendering was read from `web/src/app/core/state/chat-transcript.ts`, the transcript
  components and `shared/markdown-view.component.ts`, as of a4ab48d (before the rest of
  SYR-77450-rich-chat-view).

| Agent | Session files | Sessions | Tool calls |
|---|---|---|---|
| Claude | `~/.claude/projects/*/*.jsonl` (+ `subagents/`) | 197 | 12,731 |
| Codex | `~/.codex/sessions/Y/M/D/rollout-*.jsonl` | 9 (code-mode `exec` only) | 14 |
| Copilot | `~/.copilot/session-state/*/events.jsonl` | 16 | 38 |
| Cursor | `~/.cursor/chats/*/*/store.db` | 14 | 55 |
| Grok | `~/.grok/sessions/*/*/updates.jsonl` | 27 | 3,279 |
| Antigravity (agy) | `~/.gemini/antigravity-cli/conversations/*.db` | 86 | 4,986 |

No real Codex `shell`, `exec_command`, `apply_patch` or `update_plan` calls, and no real
Claude Grep, Glob, TodoWrite or MultiEdit calls were on the host; those shapes come from
testdata or were built from the Go code.

## Fixture gallery

`web/src/testing/agent-output.fixtures.ts` holds 72 tool calls as the worker emits them
(49 from real files, redacted; each says its source). The dev-only route `/dev/transcript`
(`web/src/app/dev/transcript-gallery.component.ts`; `ng serve`, signed in) renders all of
them through the real tool cards, plus a two-turn transcript with the prose shapes: GFM
table, nested and task lists, quote, fence, a prompt carrying a `<system-reminder>`, a
`<task-notification>` prompt, terminal escapes. Its spec fails when a shape stops
rendering or a wrapper, escape or envelope leaks into what is shown.

## How the web rendered each item (a4ab48d) and what changed

| Transcript item | Before | After SYR-77450 |
|---|---|---|
| assistant message | marked GFM view | Same, after `cleanProse`: escapes, CRLF and CLI wrappers (`<system-reminder>`, command echoes, `<tools-used-before-summary>`) out; a `<task-notification>` becomes a line. Tags quoted in code stay. |
| thought | pre-wrap text | Terminal escapes stripped |
| tool call | Input as pretty JSON, Output as a raw `<pre>`, for every tool | Per-kind view (`tool-view.ts`): shell (description, `$ command`, coloured output with head/tail, exit code from every agent's envelope), edit (diff from old/new strings, MultiEdit, Write, Codex patch, unified diff), read (path, range), search (pattern, path), fetch (URL/query, markdown result), sub-agent (prompt, markdown result). Raw input/output one click away. Output envelopes removed (agy "Created At", `<tool_use_error>`, `<persisted-output>`, `<workspace_result>`, `<shellId…>`). |
| user prompt | pre-wrap text | CLI wrappers dropped, a task notification becomes a notice |
| turns | flat list | Grouped: prompt, work (folds to "Worked · N tool calls · time" once a long turn ends), answer, footer with stop reason, usage, time and a per-turn Copy (markdown, plus HTML for rich paste) |
| `parent_tool_call_id` | ignored | still ignored (SYR-YY6DS) |

## Matrix: agent × output shape × today's rendering

Legend:
- **OK** = renders sensibly.
- **RAW** = raw JSON or raw tool text shown.
- **DROP** = never reaches the transcript.
- **LEAK** = wrapper/markup or metadata text visible.
- **TRUNC-JSON** = input cut mid-JSON, so the pretty-print falls back to one long raw line.

### Assistant text, thoughts, plans, notices, errors, prompts

| Shape | Claude obs | Claude live | Codex obs | Codex live | Copilot obs | Cursor obs | Grok obs | agy obs | ACP live (grok/agy/copilot/cursor) |
|---|---|---|---|---|---|---|---|---|---|
| Assistant markdown | message ×4026. OK (54 with tables, 13 with fences) | message_delta + message. OK | message ×9. OK | delta + message. OK | message ×19. OK (1 non-http link shown RAW) | message ×25. OK (2 non-http links RAW) | message ×136. OK (9 tables) | message ×219. **63 contain `[x](/path)` or `file://` links → raw source** (agy cites files this way) | delta + message. Non-text content blocks (image, resource_link) **DROP** (`blockText`) |
| Thoughts | **DROP**: thinking blocks ignored (≈2k non-empty in files; 11.5k are empty/redacted) | thought_delta (thinking_delta) | **DROP** (reasoning not read) | thought_delta (reasoning summary/text deltas) | **DROP** (27 `reasoning` items in files) | **DROP** | **DROP** by design (1,192 `agent_thought_chunk` in files) | **DROP** | thought_delta |
| Plans/todos | TodoWrite → plan event + card "Update plan" (0 in sample) | same | **DROP** (`update_plan` has no plan event, shows as an `other` card) | `turn/plan/updated` → plan | **DROP**: todos go through the `sql` tool (INSERT INTO todos) and `exit_plan_mode`. Plain `other` cards | **DROP** (none in sample) | plan ×24 OK. TodoWrite is also a `think` card whose output is RAW JSON `{"type":"Todo","TodosUpdated":…}` | **DROP**: `update_steps` ×180 is only a `think` card (input `{"steps":[{status,title}]}`) | `plan` update → plan |
| Notices / task notifications | notice ×226 from `<task-notification>` user records ("Background command … completed (exit code N)", "Agent … finished") | notice | none | notice (codex.go:750) | none | none | none | none | none |
| Errors | none (API errors only end the turn with stop_reason error) | error (classified) | none | error | none | none | none | none | error |
| Permission prompts / questions | **none**: observed sessions only set status | elicitation (permission, AskUserQuestion choices) | none | elicitation (exec, patch, extra permissions, user-input questions) | **none**: `permission.requested` ×14 only sets awaiting_decision and the Waiting text | none | none (not recorded) | none | elicitation (`request_permission`) |
| Sub-agents | Agent/Task card, kind think. Output: launch text or a `[Subagent hand-back]` report with **`<tools-used-before-summary>` LEAK** | card + sub-agent's own tool calls with parent_tool_call_id (**rendered flat**) | `spawn_agent`/`wait_agent`/`list_agents`/`interrupt_agent` as `other` cards, **RAW JSON** outputs | `collabAgentToolCall`/`subAgentActivity` cards, kind think | (sub-agent tool calls shown, messages not) | `Task` card kind **other** (not think) | `other` cards (TaskOutput RAW JSON) | `invoke_subagent` kind other, output RAW JSON plus "Created At" LEAK | ACP Task card, name = kind ("other"), output RAW JSON `{"durationMs":…}` |
| Background jobs | job events → dock (761) | job/subagent | job (exec sessions, sub-agents) | job | job (shells) | job (Shell bg ×3) | none | job (21) | job (copilot ACP) |
| Images | Read of image → output `[image]` (81). 219 image blocks in files, **never shown** | same `[image]` | – | `view_image` card, path only | – | – | ReadFile `image` variant → RAW | – | **DROP** |
| Citations / web results | WebSearch output = "Web search results… Links: [{json}]" **RAW** | same | – | `web_search` card: query in title, **results DROP** | – | – | WebSearch variant output RAW JSON `{"action":{"type":"search",…sources}}` | `search_web` output = model summary text | – |
| User prompts | user_message (`<module>` ×119 is a literal placeholder in the prompt text, not a wrapper) | from hub | user_message | hub | user_message (1 `<system-instructions>`) | user_message | user_message (6 `<system-instructions>`, literal `<root>` etc.) | user_message | hub |

### Wrapper tags / escapes in **assistant prose** (message events)

| Agent | `<system-reminder>` | `<task-notification>` | ANSI | CRLF | leading whitespace |
|---|---|---|---|---|---|
| Claude | 0 | 3, all inside backticks (prose about the tag, not leaks) | 0 | 0 | 0 |
| Codex | 0 | 0 | 0 | 0 | 0 |
| Copilot | 0 | 0 | 0 | 0 | 0 |
| Cursor | 0 | 0 | 0 | 0 | 0 |
| Grok | 0 | 0 | 0 | 0 | 0 |
| agy | 0 | 0 | 0 | 0 | 0 |

The producers trim message text, so in this sample assistant prose is clean. Literal placeholder tags such as `<sid>`, `<id>`, `<ticket>` and `<br>` (agy 12) appear as text: markdown-view shows inline HTML as source, which is fine. The real leaks are in **tool output**:

| Agent | Tool outputs with ANSI | with CRLF | with wrapper tags | other prefix noise |
|---|---|---|---|---|
| Claude | 95 (Bash: vitest/go colours) | 71 | 56: `<persisted-output>` 39, `<system-reminder>` 18, `<tools-used-before-summary>` 18, `<tool_use_error>` 10, `<error>` 2 | Bash output starts with "Exit code N" when is_error (173) |
| Cursor | 0 | 3 | 15: Grep output wrapped in `<workspace_result workspace_path=…>` | Shell: "Exit code: N\n\nCommand output:\n\n```…```" (fenced inside a pre) |
| Grok | 13 | 0 | 0 | many outputs are serialized JSON envelopes `{"type":"Bash","output":[…]}`, `{"type":"TaskOutput",…}`, `{"type":"ListDir",…}` |
| agy | 0 | **860** | 1 | **4,681 outputs start with "Created At: …\nCompleted At: …"**. run_command: "Command exited with code N.\n\nCommand output:\n…". read_file: "Showing lines a-b of n\n1: …" |
| Copilot | 0 | 0 | 0 | bash output ends with `<shellId: 0 completed with exit code 0>` |
| Codex | 0 | 0 | 0 | exec: "Script completed\nWall time X seconds\nOutput:\n" then nested JSON `{"chunk_id",…,"exit_code","output"}` |

## Tool shapes per agent (name → kind, INPUT keys, output form)

Input is emitted as follows:
- **Claude**: the raw `tool_use.input` JSON, cut at 2000 bytes (`claudeInputMax`).
- **Observed codex/copilot/cursor/agy**: the raw args, cut at 4000.
- **ACP**: compact `rawInput`, cut at 2000.

Cutting mid-JSON makes the input unparseable. Counts of unparseable inputs:
- Claude: Bash 973 (8%), **Write 245/263 (93%)**, Agent 29, Edit 17.
- agy: write_file 174, edit_file 141.
- Grok: edit 68.

Outputs are capped at 4000 (Claude Bash 1,687 outputs at the cap, agy read_file 1,364).

### Claude (observed = live mapping; `claudeToolCall`)
| Tool | kind | Input keys | Output | Before |
|---|---|---|---|---|
| Bash ×11,883 | execute | `command`, `description`, `timeout`, `run_in_background` | stdout+stderr text. `is_error` sets failed and the text starts with `Exit code N`. bg: "Command running in background with ID: … Output is being written to: ….output" | RAW pre, ANSI and wrapper tags leak, exit code not structured |
| Edit ×107 | edit | `file_path`, `old_string`, `new_string`, `replace_all` | "The file … has been updated successfully." | pretty JSON of old/new strings |
| Write ×263 | edit | `file_path`, `content` | "File created successfully at: …" | mostly TRUNC-JSON |
| MultiEdit (0) | edit | `file_path`, `edits[{old_string,new_string,replace_all}]` | summary text | pretty JSON |
| Read ×136 | read | `file_path`, `offset`, `limit` | cat -n text `N\t…`, or `[image]` | RAW |
| Grep/Glob (0) | search | Grep: `pattern`, `path`, `glob`, `output_mode`, `-n`/`-i`/`-A`… ; Glob: `pattern`, `path` | path or line list | RAW |
| WebFetch ×3 / WebSearch ×2 | fetch | `url`,`prompt` / `query`,`mode` (+`allowed_domains`) | model summary / "Web search results… Links: [json]" | RAW |
| Agent/Task ×102 | think | `description`, `prompt`, `subagent_type`, `run_in_background`, `isolation`, `model` | launch notice + agentId, or hand-back report | RAW + LEAK |
| TodoWrite | think | `todos[{content,status,activeForm}]` | boilerplate | plan card + card |
| AskUserQuestion ×3 | other | `questions[{question,header,options[{label,description}],multiSelect}]` | "Your questions have been answered: …" | RAW (live also elicitation) |
| ToolSearch ×47 | other | `query`, `max_results` | **empty**: `tool_reference` blocks are dropped | "No details"-style empty output |
| Skill ×29, SendMessage ×17, TaskStop ×12, Monitor ×6 | other | `skill`/`args`; `to`,`message`,`summary`; `task_id`; `command`,`description`,`timeout_ms` | short text / JSON | RAW |
| `mcp__server__tool` | other, title "server: tool" | tool-specific | text, often markdown (`### Result`, fenced js) or JSON | RAW (markdown shown as text) |
| `tool` ×20 (observed only) | – | none | output only | tool_result read in a later chunk than its tool_use: the name is overwritten to "tool" |

### Codex observed (`observe/codex.go` codexToolCall; name = response_item name; input = `input` (custom) or `arguments` (function) verbatim)
| Tool | kind | Input | Output | Before |
|---|---|---|---|---|
| `exec` (code-mode JS cell) ×8 | execute when it calls `tools.exec_command({cmd:"…"})`, else other | **JavaScript source**, e.g. `const r = await tools.exec_command({cmd:"…",yield_time_ms:…});\ntext(r.output);` | "Script completed\nWall time X seconds\nOutput:\n" + text or nested JSON `{chunk_id,wall_time_seconds,session_id?,exit_code?,output}` | RAW. Status always completed even for exit 3 |
| `exec_command` (function_call) | execute | JSON `{"cmd":"…","workdir"?,"yield_time_ms"?,"max_output_tokens"?}` | unified-exec text ("Process exited with code N" …) | RAW, status never failed |
| `shell` (legacy) | execute | JSON `{"command":["bash","-lc","…"],"workdir","timeout_ms"}` | string (legacy JSON envelope with `metadata.exit_code`) | RAW |
| `apply_patch` (custom) | edit, paths from `*** Update/Add/Delete File:` | raw patch text `*** Begin Patch…*** End Patch` | "Success. Updated the following files:\nM path" | raw patch in a pre (no diff colouring) |
| `spawn_agent`, `wait_agent`, `list_agents`, `interrupt_agent` | other | `{task_name,fork_turns,message(encrypted)}`, `{timeout_ms}`, `{}`, `{target}` | JSON | RAW, kind other (not think) |
| `wait` polls | – | – | – | skipped by design |

### Codex live (`chat/codex.go` codexToolCall on app-server items)
| Item | name / kind | Input | Output |
|---|---|---|---|
| commandExecution | `exec` / execute | **raw command string** (`ls -la`), not JSON | aggregatedOutput. If empty and exited: `exit code N`. Nonzero exit sets failed. exitCode/cwd/durationMs otherwise dropped |
| fileChange | `patch` / edit, paths | unified diffs joined by `\n` | none, or `declined` |
| mcpToolCall | `server.tool` / other | arguments JSON | content text / error message |
| dynamicToolCall | tool / other | arguments JSON | – |
| webSearch | `web_search` / fetch | none (query only in title) | none |
| imageView | `view_image` / read | none | none (path only) |
| collabAgentToolCall | `collabAgentToolCall` / think | prompt text | – |
| subAgentActivity (started) | `subAgentActivity` / think | – | – |

### Copilot observed (`copilotToolCall`; input = arguments JSON; title = toolTitle when present)
| Tool | kind | Input keys | Output |
|---|---|---|---|
| bash ×24 (also powershell, write_bash) | execute | `command`, `description`, `initial_wait`, `mode` | text + `<shellId: N completed with exit code N>`; rejected: "The user rejected this tool call." (failed) |
| apply_patch | edit | **a JSON string** of patch text (`"*** Begin Patch\n…"`). Paths not extracted (no `path` key) | "Added N file(s): …" |
| edit/create/str_replace_editor (0) | edit | `path`, … | – |
| view/read (0) | read | `path` | – |
| glob/grep | search | `pattern`, `paths` | text |
| ask_user | other | `message`, `requestedSchema{properties{…enum}}` | "User responded: X" |
| exit_plan_mode, sql, get_context_remaining, MCP (`slow-wait`) | other | `summary`,`recommendedAction` / `description`,`query` / `{}` | text/JSON |

### Cursor observed (`cursorToolCall`; input = args JSON)
| Tool | kind | Input keys | Output |
|---|---|---|---|
| Shell ×26 | execute | `command`, `description`, `block_until_ms` | "Exit code: N\n\nCommand output:\n\n```\n…\n```\n\nCommand completed in N ms…"; bg: "Background command started successfully.\nShell ID…PID…Output will be written to …". Failed only when the result has is_error; the exit code is only in the text |
| Read ×8 | read | `path`, `limit`, `offset` | text (or "Error: Path is a directory…", still completed) |
| Grep ×15 | search | `pattern`, `path`, `glob`, `-i`, `head_limit` | `<workspace_result workspace_path=…>` wrapper (LEAK) |
| Glob ×2 | search | `glob_pattern`, `target_directory` | "Result of search in '…' (total N files):\n- …" |
| Task ×2 | **other** | `description`, `prompt`, `subagent_type`, `run_in_background` | "This is the output of the subagent: …" / bg notice |
| Edit/StrReplace/Write/Delete (0 in sample) | edit | `path`/`file_path`/`target_file`, … | – |
| GetDynamicTools / CallDynamicTools | other | `namespace`,`toolName`,`arguments`(stringified JSON) | JSON |

### Grok observed (ACP update stream replayed through the ACP reducer)
`tc.Name` falls back to the ACP **kind**, so every card is named `read`/`search`/`edit`/`execute`/`think`/`other`. The real tool is `input.variant`.

| name (variant) | Input keys | Output |
|---|---|---|
| read (ReadFile) ×1381 | `variant`, `target_file`, `offset`, `limit` | `N→line` numbered text |
| search (Grep ×1005, WebSearch) | `variant`, `pattern`, `path`, `glob`, `-i`, `type`, `multiline`, `head_limit`, `-A` | "found N matches" (the matches themselves are not in the output). WebSearch: RAW JSON sources |
| edit (SearchReplace) ×535 | `variant`, `file_path`, `old_string`, `new_string`, `replace_all` (or `content`) | "edited <path> (-a +b lines)" / "created …" (ACP diff summary) |
| execute (Bash) ×229 | `variant`, `command`, `description`, `is_background`, `block_until_ms` | text, sometimes RAW `{"type":"Bash","output":[],…}`. ANSI 13 |
| think (TodoWrite) ×24 | `variant`, `merge`, `todos[{id,content,status}]` | RAW `{"type":"Todo","TodosUpdated":…}` (plan event also emitted) |
| other (TaskOutput, ListDir, AskUserQuestion, MCP `tool_name`/`tool_input`, image) ×103 | varies | mostly RAW JSON envelopes |
| `""` ×1 | `tool_name`, `tool_input` | – (empty name and kind) |

### agy observed (`agyCallFrom`; input = args JSON; title = `toolSummary` when present)
| Tool | kind | Input keys | Output |
|---|---|---|---|
| run_command ×865 | execute | `CommandLine`, `Cwd`, `WaitMsBeforeAsync`, `BypassSandbox`, `NotificationTimeoutSeconds`, `toolSummary`, `toolAction` | "Created At…\nCompleted At…\nCommand exited with code N.\n\nCommand output:\n…" with **CRLF**. Status completed on nonzero exit. "The tool's output was truncated…" ×139 |
| edit_file ×1481 | edit | `Path`, `Target`, `Replacement` | "Created At…\nMade 1 replacement in … starting at line N (+a/-b lines)." |
| write_file ×285 | edit | `Path`, `Content`, `Overwrite` | "Created At…\nCreated file." |
| read_file ×2019 | read | `Path`, `StartLine`, `EndLine` | "Created At…\nShowing lines a-b of n\n1: …" |
| search_web ×13 | fetch | `query`, `domain` | model summary text |
| update_steps ×180 | think | `steps[{status,title}]` | "OK" (**no plan event**) |
| invoke_subagent ×7 / send_message / manage_task | other | `Prompt`,`Role`,`TypeName` / `Message` / `Action`,`TaskId`,`Input` | RAW JSON |
| call_mcp_tool / `mcp_<server>_<tool>` | other | `ServerName`,`ToolName`,`Arguments` / tool args + `toolSummary` | text |
| ask_question | other | `questions[{question,options,is_multi_select}]` | answer / "cancelled" |

### ACP live (`chat/acp.go` mergeToolCall)
- **Name** = `_meta.toolName`, `tool_name`, `name` or `claudeCode.toolName`, and otherwise the **kind**. `rawInput._toolName` (cursor) is ignored.
- **Input** = compact `rawInput`.
- **Output**, in order:
  - content text, where a `diff` block becomes "edited/created <path> (-a +b lines)" (**the diff text is dropped**) and a `terminal` block becomes "[terminal output]";
  - otherwise `rawOutput.{output,stdout,content,text,result}`;
  - otherwise compact rawOutput JSON (e.g. `{"exitCode":0,"stdout":"","stderr":""}`).
- **Paths** come from `locations`.

## Gaps and follow-ups

Fixed in SYR-77450 (web): tool output cleaning (ANSI kept as colour, CR, wrappers), the agy
"Created At" header, exit codes read from each agent's envelope for display, and cut-off
JSON inputs salvaged for display.

| Gap | Ticket |
|---|---|
| Non-zero exits read as success in observed Codex, Cursor and agy; no structured exit code | SYR-QYAA4-tool-exit-status |
| Inputs cut mid-JSON at 2000/4000 bytes (Claude Write 93%, Bash 8%, agy edits) | SYR-NBZ9V-tool-input-valid-json |
| Observed sessions drop thinking (Claude, Copilot, Grok) | SYR-DNNDT-observed-thoughts |
| No plan card for agy `update_steps`, Codex `update_plan`, Copilot todos | SYR-4ZFE4-observed-plans |
| Grok and Cursor-over-ACP tool names fall back to the ACP kind | SYR-YQHJF-acp-tool-names |
| ACP drops diff and terminal text; raw JSON envelopes as output | SYR-CG12A-acp-tool-content |
| Observed Claude result read in a later chunk renames its card "tool" | SYR-CR4RZ-observed-tool-name-lost |
| Sub-agent steps render flat in the parent turn | SYR-YY6DS-subagent-nesting |
| Non-http links in agent text show as raw markdown (agy ×63) | SYR-A55D7-local-path-links |
| Images never render | SYR-5FQ0H-chat-images |
| Web search results dropped or raw JSON | SYR-4F83X-web-search-results |
| Claude ToolSearch output empty | SYR-SJSBE-toolsearch-output |
| Observed Copilot permission prompts show no card | SYR-YWPE6-observed-permission-card |
| MCP markdown output shown as plain text | SYR-NNFPC-mcp-markdown-output |
