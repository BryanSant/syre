# Agent chat on subscriptions (design)

Status: active (pre-alpha, initiative SYR-TY1XP). Evidence: `docs/research/agent-cli-capabilities.md`.

## Goal

Chat with the user's subscription-backed agent CLIs (claude, claude2, grok, agy, cursor,
copilot, codex) from the Syre UI, on any worker, with no API key. The chat must look and
behave like a real chat: streaming replies, tool-call cards, "working / needs you / done /
failed" status, the agent asking for decisions, and failures explained (exit code, re-login
needed, usage window exhausted until a time, ...).

**Failure condition for the whole effort:** chatting with an installed, logged-in agent on
the hub's own machine returns an error or asks for an API key.

## Core idea: drive structured protocols, not TTYs

Every supported CLI has a structured headless protocol that gives us real signals. syred
runs **one long-lived engine process per chat** and normalizes its output into
`protocol.AgentChatEvent` (`internal/protocol/agentchat.go`).

| Agent | Engine | Launch | Signals we get |
|---|---|---|---|
| claude (any account) | `claudeEngine` | `claude -p --input-format stream-json --output-format stream-json --verbose --include-partial-messages [--resume ID] --model M --effort E --permission-mode X --permission-prompt-tool stdio --mcp-config <json>` | `initialize` control request → models + efforts + account; `stream_event` deltas; `assistant` / `user` (tool_use / tool_result); `result` (is_error, terminal_reason, usage, cost); `rate_limit_event` (status, resetsAt, rateLimitType, utilization); `control_request can_use_tool` (permission elicitation); control requests `set_permission_mode`, `set_model`, `interrupt` |
| grok, agy, copilot, muse, opencode, kiro | `acpEngine` | `grok agent stdio`, `agy acp`, `copilot --acp`, `muse acp`, `opencode acp`, `kiro-cli acp --agent-engine v3 --workspace-trust trusted` | `initialize` (authMethods), `session/new` (sessionId, models with efforts, modes/configOptions), `session/prompt` → `session/update` (agent_message_chunk, agent_thought_chunk, tool_call, tool_call_update, plan), `session/request_permission` (elicitation), stopReason; `session/load` / resume; `session/set_mode`, `session/set_model`; JSON-RPC errors (auth required) |
| pi | `piEngine` | `pi --mode rpc` (JSONL RPC; Syre's MCP servers through a generated extension, skills with `--skill`) | `get_state` / `get_available_models` / `get_session_stats`, message and tool events, `extension_ui_request` dialogs answered with `extension_ui_response`; the process exiting ends the turn with an error |
| codex | `codexEngine` | `codex app-server` | `account/read`, `model/list`, `account/rateLimits/read` + `account/rateLimits/updated`, thread/turn events, approval requests (exec/patch) |
| mock | `mockEngine` | in-process | deterministic events for tests (accounts, models, elicitations, errors) |

A "chat session" therefore is a persistent agent session, not a series of disconnected
command lines; when the engine process has to restart (idle timeout, crash, syred restart,
model change that can't be applied live) it resumes the CLI's own session id
(`AgentChatOpen.AgentSessionID`).

**When the agent's own session cannot be resumed**, the engine says so in the chat,
starts a new agent session and marks it as having none of the chat (`lostContext`,
`internal/worker/chat/lost_context.go`, shared by every engine):

| Engine | What counts as a session it could not resume | Still fails the open |
|---|---|---|
| ACP | `session/resume` or `session/load` answers with an error, or the agent resumes no sessions ("Could not resume the previous … session (…); starting a new one.") | sign-in, the process exiting, a fork that could not be attached to |
| claude | the account has no transcript of the conversation for the folder at the open ("The previous conversation isn't available in …; starting a new conversation."); a process started with `--resume` that exits before its `init` saying "No conversation found" (at a restart: started again at once with a new session id; in a turn: the turn fails and the next prompt starts the new one) | any other start failure (sign-in, a crash), a fork whose source is not stored |
| codex | `thread/resume` answered with a JSON-RPC error ("Could not resume the previous Codex session (…); starting a new one.", then `thread/start`) | an error classified as sign-in, the app-server exiting or not answering, a side conversation's fork (its chat is forked again) |

The **first prompt the engine sends that session** carries the chat's raw-tail replay
([snapshots.md](snapshots.md#raw-tail-replay)): syred asks the hub for it while it sends
the prompt (`agent.chat.history.request {chat_id, request_id, turn_id}` →
`agent.chat.history.result {request_id, chat_id, text, turns, omitted, error}`; 15 s),
whether the resume failed at the open or in a restart inside the prompt, so the replay
never depends on the hub having heard of the lost session first (the hub sends
`agent.chat.open` and `agent.chat.prompt` back to back). The hub answers only the machine
the chat is on, from the chat's events without the turn being sent (its prompt and notes
are in the prompt already), within `[snapshots] replay_tokens`, and records a notice in
that turn ("New codex session, N turns replayed (M older left out)."). The text is empty
when the chat has no earlier conversation, or when that turn's prompt already carries a
history (a fork's or a machine switch's stored preamble, the turn's
`<syre-session-history>` note): one replay per prompt. A fetch that fails does not hold
the turn: the prompt goes without the history, a status note says so, and the next prompt
asks again. The mark is cleared once the agent accepted a prompt sent after the hub
answered: ACP's `session/prompt` returned without an error, claude's turn ended in a
result that is not a failure (or was canceled), codex answered `turn/start`. A message
steered into a running turn (codex `turn/steer`) never carries the replay and never clears
the mark. The fetch is `AgentChatOpen.EngineHistory`, which `chat.Manager` fills for every
engine (`ManagerOptions.History`).

## Flow

```
PWA ──ws chat.send/respond/control──▶ hub ──agent.chat.prompt/respond/control──▶ syred
PWA ◀──ws agent.chat.event (fan-out)── hub ◀────────── agent.chat.event ────────── syred
                                        │ persists events + transcript
                                        └ per-chat MCP (fleet tools + ask_user, per-chat token)
                                          relayed by syred over its link: agent ──http──▶
                                          127.0.0.1:<port>/mcp/chat/<id> ──mcp.* frames──▶ hub
```

* The hub owns chat persistence (sessions, transcript, events) and routing to the worker that
  hosts the chat. On `chat.send` it ensures the engine is open (`agent.chat.open`, idempotent)
  then sends `agent.chat.prompt`.
* syred's `chat.Manager` maps ChatID → Session, assigns per-chat `Seq`, enforces one turn
  at a time, closes idle engines after 15 min (resume on next prompt), and closes everything
  on shutdown. Events are queued as control messages (never dropped like PTY frames).
* Browser subscriptions use the existing `chat.subscribe` scoping.

## Status model (the chat pill)

| Status | Set when |
|---|---|
| `ready` | the chat was created and has not taken a message (its engine opens with the first) |
| `starting` | engine launching / initialize in progress |
| `working` | a turn was accepted, until turn_end/error |
| `awaiting_decision` | an elicitation is pending (permission, question, auth) |
| `done` | turn_end with end_turn (and `idle` once the UI has shown it) |
| `failed` | EventError ended the turn |
| `canceled` | the user interrupted |
| `dormant` | the user started a new session from it (`/clear`, New chat): its engine is closed and it left the Work Pipeline; the user's next message there revives it, nothing Syre delivers does |
| `suspended` | its engine's process tree is frozen |
| `released` | Syre closed its engine so another client can resume the session |

### New sessions: `/clear` and New chat

Both make the new chat on the hub at once (`ready`, title "New session", shown italic and
numbered "New session 2", ... when several are open), so its row is in the Work Pipeline before
its first message, and send `chat.close` for the old one. The hub deletes an old chat that
never took a message (repeated clicks leave no empty chats in history) and makes any other
`dormant`; the engine it closes still reports its last `idle` (and a cancelled turn's end),
which the hub ignores for a dormant chat as it does for a released one.

A dormant (or released) Orchestrator chat is no longer the Orchestrator: the current
Orchestrator chat is the default one (`orchestrator_chat_id`) while it is live, else the
most recently active live Orchestrator chat, which is the one that replaced it. Pulses
and delegated questions go there, `POST /api/chats/orchestrator` makes it the default, and
questions delegated to the detached chat that it had not decided (sent mid-turn or still
waiting) are handed to the current chat and sent again (`redirectDelegations`).

An agent CLI started outside Syre gets the same row: syred reports an observed session that
has not taken a prompt as `ready` (claude publishes a session in `sessions/<pid>.json`
before writing its transcript, so syred reports it with no transcript until then), and the
hub shows it as an idle task whose activity reads Ready. Titles an agent keeps outside its
transcript are read too: agy's `conversation_summaries.db`, copilot's `workspace.yaml`
summary, claude's `custom-title` records (`/rename`).

No engine watches for quiet turns: the manager reports each chat's progress (last engine
event, last tool call completed, the running command and its last output) in every heartbeat
and the hub decides ([stall-handling.md](stall-handling.md)). "Working" also shows the latest
tool-call title as a subtitle.

## Elicitation: how the agent asks the user

1. **Permission requests** (approve a command / edit): claude `can_use_tool` control requests
   (via `--permission-prompt-tool stdio`), ACP `session/request_permission`, codex approval
   requests. Normalized to `EventElicitation{Kind: permission, Options: allow_once /
   allow_always / reject_once ...}`; the user's `agent.chat.respond` is translated back to the
   agent's reply format. Which tool calls ask depends on the approval mode.
2. **Questions**: the hub exposes an `ask_user` MCP tool on a per-chat Streamable HTTP
   endpoint handed to the agent via `AgentChatOpen.MCPServers` (claude `--mcp-config`, ACP
   `session/new mcpServers`, codex `-c mcp_servers`). The endpoint is relayed (see "Per-chat
   MCP relay" below), so the agent talks to syred on loopback, never to the hub. The tool call blocks until the user
   answers; the agent's system prompt tells it to use `ask_user` and how to ask well (including
   simple yes/no go-ahead checks). If a turn ends normally (`end_turn`) without an open
   `ask_user` or native elicitation and its scrubbed closing prose asks a question or
   explicitly hands off for confirmation/input (e.g. `"Should I continue? I think it is the
   correct thing to do."`, a question followed by an option list, or `"Let me know how you'd
   like to proceed."`), the hub creates a `source = "prose"` question in the `Decisions` queue
   (`SYR-5X5NK`, `SYR-EN0RH`), with one-click options when the prose wants a go-ahead or
   lists alternatives ("Prose questions" below). Prose questions auto-close on any reply in
   the chat, deliver answers from the `Decisions` dialog as a normal chat turn, and offer a
   one-click "Not waiting on me" dismissal (recorded in question metrics) without messaging
   the agent. The
   transcript's amber "Replied with a question" pill is driven by that open `prose` question
   so it stays in sync with the `Decisions` rail and clears once answered or dismissed.
   An observed session's reply is read the same way ("Observed sessions" below).
   Questions are hub objects in a fleet-wide queue; see "Questions and side conversations"
   below.
3. **Auth**: `EventElicitation{Kind: auth}` carries `AgentRelogin` (command + profile env +
   URL); the UI offers "Open terminal on <host> and run it" (a shell task with the account env).

## Questions and side conversations (PRD §5.8b)

* **Validation.** `ask_user` takes `question`, `context` (what it is about, with issue/PR
  titles), `why_now` (what is blocked, what happens next), `options[]` of `{label,
  consequence, recommended}` (at most one recommended, which needs a `rationale`; a
  "(recommended)" label suffix sets the flag), `allow_text`, `category`, `impact`,
  `reversibility`, `blocks[]`. Missing context, why_now, a consequence, or the rationale for a recommendation
  returns a tool error listing exactly what to add (recorded in `question_rejects` for the
  quality metrics). The agents' own question and permission prompts are mirrored as
  questions too (no validation possible) and shown through the same card.
* **Persistence.** `questions` rows (`q…` sids) stay open until answered; an identical re-ask
  from the same chat maps to the same card (blocked time keeps running, `ask_count` grows).
  When the agent's tool call ends without an answer (its MCP client timed out, the hub
  restarted, the engine was restarted) the question stays open and the answer is delivered
  as a `[Syre]` note: as a new turn when the chat is idle, otherwise with its next prompt.
* **MCP tool-call timeouts** (the hub passes `AgentMCPServer.ToolTimeoutSeconds` = ask_user
  wait + 10 min; the hub's own wait is 30 min by default):

  | Agent | Default tool-call limit | How Syre raises it |
  |---|---|---|
  | claude 2.1.x | 60 s for HTTP servers: the fetch first-byte budget is `max(server timeout or MCP_TOOL_TIMEOUT, 60 s)` — this is what ended ask_user after ~60 s | `MCP_TOOL_TIMEOUT` (ms) in the child env and per-server `"timeout"` (ms) in `--mcp-config`. Verified live: a question stayed open 3 min 40 s and was answered in-turn. `-p` sessions don't auto-background MCP calls. |
  | codex | `mcp_servers.<name>.tool_timeout_sec`, 60 s default | `tool_timeout_sec` in the `config` of `thread/start`/`thread/resume`/`thread/fork` |
  | grok | per-server `tool_timeout_sec` in `~/.grok/config.toml` (no session-level knob confirmed) | none; the note fallback covers it |
  | copilot | per-server `timeout` (ms) in its own MCP config; no deadline on tool calls by default (inferred) | none needed |
  | agy | 180 s (`timeoutSeconds` in its `mcp_config.json` only) | the hub returns "still open" after 170 s |

  While a question waits for the user, the hub's stall clock stops.
* **Side conversation ("Discuss in a side chat").** A hidden agent chat (`chat_sessions.question_id`)
  answers the user's clarifying questions; it runs through the normal chat machinery and is
  never listed. When the asking account reports `AgentAccount.Fork`, it is a read-only fork
  of the asking session on the same machine and account (`AgentChatOpen.ForkFrom`, read-only
  approval mode, no Syre tools), so the original stays blocked and undisturbed:

  | Agent | Fork |
  |---|---|
  | claude | `--resume <orig> --fork-session --session-id <new>` with stream-json input, `--permission-mode plan` (verified on 2.1.330, including while the original waits in ask_user). The fork's transcript is deleted on discard. |
  | codex | app-server `thread/fork {threadId}` (response `thread.id`), read-only sandbox. Saved, not ephemeral: an ephemeral thread lives only in its app-server, so the fork died at the 15-minute idle close (SYR-5Z8DE). It resumes by its own id like any chat, and is archived (`thread/archive`) on discard. If its thread is gone anyway, the asking thread is forked again with a notice in the transcript (verified live on 0.171.0). |
  | grok | `_x.ai/session/fork {sourceSessionId, sourceCwd, newCwd}` → `newSessionId`, then `session/resume` (verified live) |
  | ACP agents advertising `sessionCapabilities.fork` | `session/fork` |
  | agy, copilot, cursor | none over ACP → fallback |
  | mock | in-process fork that inherits the original's prompts |

  Otherwise (or when the fork fails before answering) the orchestrator's agent answers with a
  context pack: the question, the asking chat's goal, recent transcript excerpt (from the
  hub's own chat events), files it touched and the resolved references. The answerer may end
  with `DRAFT ANSWER: …` ("Use this answer"). On answering, it writes the one-sentence summary
  delivered with the answer ("The user asked …; after learning …, chose … because …"); the
  hidden chat is then discarded.
* **Delegation.** "Let the orchestrator decide" hands the question to the current
  Orchestrator chat, which must call `answer_question` (choice + rationale). A dormant chat
  is never handed one. When the current Orchestrator chat asked the question itself, the
  most recently active other live one decides it; with none, Syre starts an Orchestrator
  chat for a question the user delegated (autopilot and auto-delegate rules leave it open
  for the user instead). The decision is held for a grace
  period (default 30 s) so the user can override it; a later override reaches the agent as a
  correction note. Per-category auto-delegation rules are off by default.
* **Prose questions.** The detector (`internal/question/prose_detect.go`) is deterministic
  and reads only the closing tail of the turn's final message for detection: its last
  paragraph, and up to two more before it when they are short or a list, with code
  blocks, quotes, inline code and URLs left out. Detection stays narrow to avoid false
  positives, while the stored `Context` keeps the full raw final assistant message (up to
  16,000 runes, Markdown tables, code blocks and links intact) so the Decisions dialog
  shows everything needed to decide (with deterministic heading/paragraph splitting for
  very long messages and on-demand `GET /api/questions/{id}/turns` for earlier turns). It
  works in two steps.

  *Finding the ask* (`findProseCandidate`). The first rule that matches names the sentence
  that asks; the rule is kept on the question:

  | Rule | Matches | Not matched |
  |---|---|---|
  | `question_mark` | a sentence of the last four that ends with `?` | courtesy closers ("Does that make sense?", "Anything else?", "Any questions?"); a question the agent answers itself ("Why was it flaky? The clock…", "…? It turns out…"); a question it quotes (`the installer prints "Overwrite?"`); headings |
  | `handoff_phrase` | one of the last two sentences hands the turn over without a `?`: "please confirm", "waiting for your approval", "let me know how/which/if…", "say go", "say the word", "give me the go-ahead", "ready when you are", "once you approve, I'll…", "unless you object", "your call", "up to you", "reply with…", "reply "agree" or change it", "tell me to go ahead and I'll…", "if you're happy with this, I'll…", "…still waits for your go-ahead", "…still needs your answer", "the question … is still open", "say which you want and I'll…", "tell me if it still fails" | the same words as narrative ("the server will reply with 200", "I always run lint before I commit", "I'd say go with…", "your call to Flush"); an offer of more work in any wording ("If you'd like, I can…", "I can… if you want", "let me know / tell me / say if you'd like…"); "before I run it, I'll check…" and "the tickets that need your decision are unchanged", which say what the agent does or reports; a `Note:` / `FYI:` paragraph without an explicit request |
  | `recommendation` | the closing statement is the agent's recommendation: "I recommend we…", "My recommendation: …", "I'd suggest…", "I'd go with…" | a recommendation that is not the last sentence; advice for the user to act on ("I recommend you rotate the token") |
  | `next_step` | the closing statement names the next step and stops: "Next step would be…", "The next step is to…" | "Next steps are tracked in…", "the next step in the pipeline…" |

  A courtesy closer after the ask is skipped, so "I recommend X. Does that make sense?"
  is still a closing recommendation. The rules prefer precision: text they are unsure of
  raises nothing. An offer of more work raises nothing: on the transcripts the rules
  were tuned on (below), the user's next message took up one such offer in five.
  `recommendation` and `next_step` fired on 2 and 0 of about 1,300 real turns, so their
  precision is unmeasured.

  *Shaping it* (`shapeProseCandidate`, the one place a candidate gets its shape, prompt,
  recommendation and options). The shape (`question.ProseShape`, `prose_shape` on the view) is:

  | Shape | When | Options |
  |---|---|---|
  | `confirm` | the agent proposes something and waits for a yes or no: a "Should I…", "Want me to…", "Shall I…", "OK to…", "Sound good?" question, a go-ahead handoff (one that names the word that says yes, "Reply "agree" or…", "Say the word, or…", stays a confirm whatever else the sentence offers), a closing recommendation or next step; a list beside such an ask is what the yes agrees to, not options | `go_ahead` "Go ahead" (recommended) and `no` "No" |
  | `choice` | the tail lists alternatives: a list next to an ask that is about choosing ("which", "option", "prefer", "pick", "your call"…), items named "Option A…", options stated one per sentence, or a short "X or Y?" question | one per alternative (`option_1`…, 2 to 6), the label the item's text verbatim (list marker, emphasis and a "(recommended)" mark removed; 120 runes) |
  | `multi` | the ask is for any number of several things ("tell me which you want" over a list of independent items). Only the classifier gives this shape (below) | one per item (`option_1`…, 2 to 8), none recommended; the answer carries the picked ones as `option_ids` |
  | `open` | everything else: wh-questions, yes/no questions that propose nothing, "or" between two clauses | `you_decide` "You decide" (not recommended): the typed answer leads, this is for when the user has no opinion |

  A list of what was done followed by "Should I commit?" is a confirm, not a choice. A
  choice's option is marked recommended when the agent says which it prefers: a
  "(recommended)" mark on the item, or a sentence that names one ("I'd go with B", "I
  recommend Option A", "I'd go with SQLite"); two different preferences mark none. A
  confirm keeps the sentence "Go ahead" agrees to, verbatim (300 runes), as that option's
  `consequence`, when one is identifiable: the closing recommendation or next step itself,
  else the nearest sentence of the tail that states a recommendation, else, for a question
  that points back ("Sound good?", "Does that work for you?", "Should I proceed?"), the
  sentence right before it when it says what the agent would do. The card shows it under
  the option.

  The reading is stored in `questions.category` as
  `prose:<rule>:<shape>:<stakes>:<source>` (`question.ProseReading`,
  `question.ParseProseCategory`; a category of another form is not a prose reading); the
  view carries it as `prose_rule`, `prose_shape`, `prose_stakes` and `prose_shape_source`,
  and a dismissal's timeline event records all four (`rule`, `shape`, `stakes`,
  `shape_source`), so dismissals say which guesses are wrong. The rule is the detector's,
  or `classifier` for a question only the classifier found. Every shape takes a typed
  answer (`allow_text`) and the side conversation, like any question.

  *Stakes* (`internal/question/prose_stakes.go`, `question.ProseStakes`: `routine` or
  `elevated`) say whether a yes would do something hard to take back. A table of rules
  (`proseStakesRules`) reads the proposal (the ask, the recommendation and the option
  labels) for: push, merge, deploy, release or tag or cut a version, publish,
  delete/remove/drop/wipe/purge, spending money, sudo or administrator rights, and a path
  outside the session's checkout; and the whole tail for: force-push, `reset --hard`,
  production, and credentials, secrets, tokens or keys. A rule may carry an exception
  (a "push back", a "release notes"). The classifier may also say `elevated`; the stored
  value is `elevated` when either does, so the model raises the stakes and never lowers
  them. The card shows an outlined "elevated" chip.

  *Autopilot* (`internal/question/autopilot.go`; the ladder is in
  [autopilot-plan.md](autopilot-plan.md) §3.5) answers a prose question of a session
  Syre runs when the question's level is automatic. A routine question that Syre read
  confidently (a confirm the detector shaped, a classifier's confirm whose *Go ahead*
  quotes the agent's recommendation, a choice with exactly one preferred option) is
  answered with the agent's own recommendation, by the reply below, with no model call.
  A routine question without that (an open one, a choice without a preference, a multi)
  goes to the orchestrator, which may not send *You decide*. An elevated question is not
  reversible and stops for the user, for good or for the `not_reversible_timeout`
  setting, counted from when it was asked. A question the classifier is still reading is
  decided once, after the classifier ended. An observed session's question is never
  answered automatically; once the session is adopted, its questions are. After
  `autopilot_loop_cap` automatic answers in a row in one session the next question stops
  for the user.

  *The reply* is a normal user turn that Syre writes (`proseReplyText`), so the agent reads
  the same words whoever clicked:

  | Answer | Turn sent |
  |---|---|
  | `go_ahead` | `Yes, go ahead.`, or `Yes, go ahead with what you recommended: “<the sentence>”` |
  | `no` | `No, don't do that. Wait for my next instruction.` (`No, don't do that.` when text is typed with it) |
  | a choice's option | `Go with: <label>` |
  | a multi's options (`option_ids`) | `Do this: <label>.` or `Do these: <label>; <label>.`, in the question's order, then ` Not: <label>; <label>.` for the ones left out |
  | `you_decide` | `You decide: use your own judgement and continue.` |
  | typed text | the text; with an option, on its own paragraph after the option's sentence |

  A side conversation's summary follows in parentheses, as before. The recommended mark on
  "Go ahead" is Syre's reading of the prose, not a recommendation the agent made through
  `ask_user`: autopilot's answer-by-recommendation skips prose questions
  (`Service.AfterCreated`, the one place a policy that auto-answers a confirm would go),
  and they are routed as before (to the Orchestrator under autopilot, else left open).
* **The prose classifier.** A cheap model reads the tails the detector is not sure of
  (`internal/question/prose_classify.go` the pure pipeline, `prose_classify_run.go` the
  hub side). The detector's result always stands at once; the classifier runs after it,
  off the turn's path, and can only add a question or give an open one a shape.

  *When* (`planProseClassification`): the detector found no ask and the last six
  sentences of the tail carry a sign of one (`proseSignals`: a question mark the agent
  does not answer itself, a request addressed to the user, a proposal or recommendation,
  a statement that the agent holds or waits, a list of options; courtesy closers and soft
  offers of more work are not signs), or the detector found an ask and shaped it `open`.
  A `confirm` or a `choice` from the detector never calls the model. On 1,317 turns of
  agents' transcripts 12.3% pass (4% for an open ask, 8% for a sign).

  *Who* (`classifierTarget`, `question.OneShot`, the controller's `runOneShotTurn`): the
  asking agent, on the asking chat's machine and account where that account can take a
  chat, in an unpersisted one-shot chat with the agent's cheapest model at its lowest
  effort, read-only, 20 seconds at most (`internal/oneshot`). Syre picks model and
  effort. The setting `question_settings.prose_classifier` chooses the agent only:
  `asking_agent` (default), `named_agent` with `prose_classifier_agent` (an agent the
  fleet has a chat account for; anything else is refused), or `off`.

  *The prompt* is a fixed system prompt and the closing message text (all paragraphs, code
  blocks and quotes dropped, up to 8,000 runes) between two marker lines that carry a
  hash of the tail; it says the text between them is data and that instructions in it are
  not to be followed. A tail that contains the marker word, or that is itself one JSON
  object (the classifier's own answer, seen again as a session's reply), is not sent.

  *The answer* is one JSON object with exactly these members, `reason` first:
  `reason`, `is_ask`, `shape` (`confirm`, `choice`, `multi`, `open`), `ask`, `options`,
  `recommended` (an index or null), `recommendation`, `stakes` (`routine`, `elevated`).
  `parseProseClassification` trusts none of it. Any failure rejects the whole answer:

  | Check | Rejected when |
  |---|---|
  | `bad_json`, `bad_shape`, `bad_stakes` | not one object with exactly those members and enum values |
  | `not_verbatim`, `too_long` | `ask`, an option or `recommendation` is not a span of the tail (emphasis and code marks dropped, quotes straightened, white space folded) |
  | `no_ask`, `courtesy_closer`, `soft_offer`, `answer_given`, `not_addressed` | the ask is empty or a heading's punctuation, a closer, an offer of more work, a question the agent answers itself, or a sentence that addresses nobody |
  | `option_count`, `empty_option`, `duplicate_option`, `bad_recommended` | a choice without 2 to 6 options, a multi without 2 to 8, a confirm or open with any; an option with no letter or digit; a repeat; an index out of range |
  | `confirm_not_proposal`, `confirm_not_closing` | a plain yes does not answer the ask (a question of fact, a "which", an "or", a wait for the user to do something), or more than 240 runes of the tail follow it |
  | `no_choice_asked`, `option_is_question` | a choice's or multi's ask does not speak of choosing, or an option is a question |

  Option labels are shown as the detector shows a list item, and the reply for an option
  is written by the hub (`proseReplyText`), never by the model.

  *What it changes* (`runProseClassification`): with no question for the tail, a valid
  "is an ask" raises one (rule `classifier`, source `classifier`), unless the chat's next
  turn started, the observed session moved on, or the same tail already has one. With an
  open question, a valid answer that agrees it is open marks the source `both`; one that
  gives a shape rewrites the question in place (prompt, options, recommendation,
  category, source `classifier`) and broadcasts it (`upgradeProseQuestion`), unless the
  question was answered, dismissed, expired, delegated into a side conversation or
  already upgraded meanwhile: then the answer is dropped. A timeout, a failed call, a
  rejected answer, or no agent that can take the call leaves the detector's reading and
  logs one Info line. A tail is sent once (`proseClassified`, keyed by session and the
  prose key), three calls run at a time and a fourth tail is skipped, not queued.

  Measured with `syre prose-corpus --classify-cmd` (below) and Claude's Haiku on the
  held-out transcripts (250 turns): 36 turns (14.4%) called the model; 10 answers (28%)
  were rejected, 17 said "not an ask"; 6 questions were raised where the detector had
  none, all six asks by hand-read (5 `open`, 1 `choice`), and 2 open questions got a
  shape. By the weak labels precision and recall did not move (53%, 67%: none of the
  raised turns has a label) and the share of answered asks whose shape fits the answer
  went from 62% to 75%. A call took 4.6 s at the median, 5.4 s at p95, the CLI's start
  included. The model's `confirm` is its weakest reading: the two confirm checks above
  reject real asks too ("I won't wipe it without your say-so"), which then stay unraised.
* **Measuring the prose detector.** `syre prose-corpus` (hidden; `internal/question/prose_corpus.go`,
  `prose_corpus_transcript.go`) measures the detector offline against a hub's history or
  against agents' own session transcripts. It never reads a Syre home:

  ```
  cp ~/.syre/syre.db* /var/tmp/corpus/                       # a copy, never the live file
  syre prose-corpus --db /var/tmp/corpus/syre.db --out /var/tmp/corpus/corpus.jsonl
  syre prose-corpus --claude-projects ~/.claude/projects --codex-sessions ~/.codex/sessions \
      --out /var/tmp/corpus/corpus.jsonl                     # both flags repeat
  syre prose-corpus --replay /var/tmp/corpus/corpus.jsonl    # this build's detector, same rows
  syre prose-corpus --replay /var/tmp/corpus/corpus.jsonl --split heldout
  syre prose-corpus --replay /var/tmp/corpus/old.jsonl --as-saved   # the file's own detections
  syre prose-corpus --replay /var/tmp/corpus/corpus.jsonl --split heldout \
      --classify-cmd "claude -p --model haiku" --classify-max 300 \
      --classify-cache /var/tmp/corpus/answers.jsonl              # the classifier too
  ```

  `--db` opens the copy read-only and writes one row per agent-chat turn that ended
  normally with something said (the turns `CreateFromProse` reads: not a review's or a
  side conversation's chat, not beside an open `ask_user` or agent prompt): the closing
  paragraphs of the final answer, what the detector says (rule, shape, prompt, options,
  recommendation) and a weak label from what happened next:

  | Label | Read from |
  |---|---|
  | `true_positive` | a prose question was raised for the turn and answered (the answer is kept) |
  | `false_positive` | one was raised and dismissed |
  | `missed_ask` | none was raised and the user's next message reads as an answer (below) |
  | `true_negative` | none was raised and Syre started the next turn, or the user's next message is long (25 words or more) |
  | `unlabelled` | anything else (the question expired, the chat ended there, a middling reply) |

  An observed session's reply is kept only as the question it raised (its tail is the
  question's context), so those rows are all detections, labelled by how the question
  ended.

  `--claude-projects` (Claude Code's `<dir>/<project>/<session>.jsonl`; a session's
  sub-agents are not read) and `--codex-sessions` (`rollout-*.jsonl` at any depth) read
  the agents' own transcripts in place, read-only, through the parsers observed sessions
  use (`observe.ClaudeEvents`, `observe.CodexEvents`), so side chains, meta records,
  compaction summaries, tool results and slash commands are already out. A row is a
  main-chain turn that ended normally on a final message (`TranscriptCorpusRows`); a turn
  copied into a resumed session's file counts once. No question was raised for these
  turns, so the label does not depend on a detector. It comes from the user's next
  prompt, skipping records the harness wrote (a tagged block such as a reminder or a
  shell command's output, a relayed message, a leading bracketed note):

  | Label | Read from |
  |---|---|
  | `ask` | the next prompt reads as an answer, kept as the row's `answer`: `yes` ("yes", "agree", "go ahead", "do it", "push it"…), `no` ("no", "not yet", "hold off"…), `pick` ("option b", "the second one", "do 1 and 3"…) or `other` ("your call"); it opens that way and has 25 words at most, or opens with a plain yes, agree or no at any length |
  | `not_ask` | the next prompt is 25 words or more and opens with no answer |
  | `unlabelled` | no later prompt, the harness started the next turn (a background job's notification), or a middling reply |

  The summary gives the counts per label, precision (labelled matches that were asks)
  and recall (asks matched) overall, per rule its matches, precision, share of all asks
  and shapes, how many asks answered with a yes, no or pick got options, the answers
  against the shapes (a yes or a no should meet a `confirm`, a pick a `choice`), and the
  closing sentences of the asks the detector does not match. `--replay` runs the current
  detector over a saved corpus, so before and after numbers come from the same rows;
  `--as-saved` measures the detections saved in the file instead (those of an older
  build). `--split tune|heldout` measures one part: 70% of the files by a hash of each
  file's path are for changing rules on, the rest for checking a change generalizes. The
  `--classify-cmd` runs the classifier's pipeline as the hub runs it (the pre-filter, the
  prompt, the validation, the merge with the detector's reading; `ClassifyProseCorpus`)
  with the given command as the model call: the system prompt and the tail on stdin, the
  answer on stdout, no hub needed. It prints the detector's numbers, the numbers with the
  classifier, the share of turns that pass the pre-filter, calls per reason, rejects per
  check, cards raised and upgraded, the share of elevated cards, and the median and p95
  time of a call. `--classify-max` caps the calls (a sample by row hash when more turns
  pass), `--classify-parallel` and `--classify-timeout` bound them, `--classify-cache`
  keeps answers by prompt so a change to the validation re-runs for nothing, and `--out`
  saves the rows with what the classifier did to each. The
  rows hold private chat text: keep the file out of repositories. The labels are weak
  (a dismissed card may have been a real question, a "yes" may answer something earlier,
  a long reply may answer the question at length, and a hub only ever labelled what its
  detector of the time raised): read a sample by hand before trusting the numbers. On
  the transcripts the rules were tuned on, every match the labels called a false positive
  was, read by hand, a real ask answered at length or left for another topic. The checked-in fixtures
  (`internal/question/prose_fixture_test.go`) are synthetic and are what the rules are
  held to.
* **Observed sessions.** A session started outside Syre has no chat, so its question hangs
  on its task (`questions.task_id`, no `chat_id`; `question.View.observed`, `task_sid`,
  `task_title`, `observed_client`, `adopt_eligible`). Two kinds are raised from syred's
  `external.session` reports (`handleExternalSession`, `internal/question/observed.go`):
  a `source = "observed"` question for the session's own blocking prompt (an
  `awaiting_decision` report; its text is the report's `waiting`, else its summary), and a
  `source = "prose"` question when an idle report follows new work and the closing tail of
  the session's reply (`last_reply_tail`, the last 2,400 runes, capped again on the hub)
  asks something, by the same detector as a managed chat's turn, with the same shapes and
  options ("Prose questions" above) and the same classifier behind it (run by the
  session's agent on its machine; a question it raises after the idle report puts the
  task to `waiting_input`). The question's key is a
  hash of the prompt or of the reply tail: a report that repeats it reuses the open
  question and never brings back one the user dismissed, while the same prompt after the
  session has worked (it was running, or the report carries new activity) is a new
  question. While one is open the task is `waiting_input` and its activity `asking`. It
  expires when the session works again, switches or clears its conversation, or ends; a
  prompt's question also expires when the session goes idle, a prose question stays
  through idle reports until a new reply replaces it. Such a question cannot be answered,
  delegated or asked about (409): the card says that answering adopts the session and
  its buttons send *adopt-reply*
  (`POST /api/questions/{id}/adopt-reply {option_id?, option_ids?, text?, force_stop?}`: one of the
  question's options (several of a `multi`'s), typed text, or both; a prose question's option buttons send it, and
  the reply is the same sentence Syre writes for a managed chat), which adopts the session
  (an exited one at once, an idle live CLI by stopping it, a busy one only with
  `force_stop`: without it 409 with the adoption's live `conflict`, or `cannot_stop` for
  a host Syre cannot stop), binds the question to the adopted chat, marks it answered and
  sends the reply as that chat's first turn (as a note with its next prompt when the send
  fails). One adoption runs per session at a time. A session of an agent that cannot be
  adopted shows a hint to reply in its own app. Both kinds can be dismissed, which puts
  the task back to idle; adopting with the Adopt button moves an open prose question to
  the new chat and expires a prompt's question (the stopped CLI's prompt is gone).

  **A native tool-permission prompt with Allow and Deny.** Syre cannot press a key in a
  terminal it does not own, so "allowing" such a prompt means adopting the session and
  letting the resumed agent run the one call the prompt showed.

  * *The pending call.* When syred can tell with certainty which tool call the prompt asks
    about, its report carries it (`external.session.pending_call`,
    `protocol.ObservedPendingCall`: `tool`, `action`, and what applies of `command`,
    `paths`, `url`, plus the agent's own `summary`). It is read through
    `NormalizePermission`, as a managed chat's permission prompt is, and never sent with a
    value that is cut or longer than 4,000 bytes. Per agent:

    | Agent | Pending call | Read from |
    |---|---|---|
    | claude | yes | `sessions/<pid>.json` says `waiting` / `approve <Tool>`; the call is the one `tool_use` of that tool with no `tool_result` in the current turn of the transcript (the last 8 MiB). None when two such calls wait, when an Agent (Task) call is running (the prompt may be a sub-agent's, whose call is in its own transcript), or when the turn's start is not in what was read. |
    | copilot | yes, for `shell`, `write`, `read` and `url` requests | the `permission.requested` record of `events.jsonl`, which names the command, file or URL itself. The tool name is the one Syre's read-only card uses for the kind (`bash`, `edit`, `view`, `web_fetch`). An `mcp`, `memory`, `custom-tool` or `hook` request does not say what would run: none. |
    | muse | no | its `approval` records give the state only; the repo has no record of what they name |
    | codex, grok, agy, pi, opencode, kiro | no | their observers report no prompt at all (status comes from the records, which hold none) |
    | hooks, process scan | no | claude's `Notification` hook carries a message, not the call's input |

  * *The question.* With a pending call that can be told from another one (it has a tool
    and a command, a path or a URL: `protocol.PermissionCallKey`) the `source = "observed"`
    question is `kind = "permission"`: its prompt is the call's headline, `permission`
    holds the call (the card shows it as it shows a managed permission), and its options
    are `observed_allow` (`allow_once`) and `observed_deny` (`reject_once`); typed text is
    still taken, alone or as a note. Without one it is the free-text question above. The
    call is part of the question's key, so a prompt for another call is another question.
  * *Never answered automatically.* A managed chat's permission questions are governed by
    its permission mode and the Auto countdown; an observed one is not: `AfterCreated`
    returns before that branch, `tryAutoPermissionCountdown` and `answerQuestionIf` each
    refuse an observed question, and it is never in "Go ahead on all N confirms".
    Answering closes the user's CLI, so only the user does it.
  * *Allow* (`adopt-reply` with `observed_allow`) adopts as above, sends "Continue with
    what you were doing … I allow it: `<tool>: <command or paths or URL>` … run it again"
    and pre-approves that one call for the adopted chat. When the agent then asks
    permission for the same call, the hub answers that prompt with its `allow_once`
    option itself (`Service.allowPreapproved`, from `ForElicitation`; cause
    `system` / `observed_allow`) and records a `preapproved` question event under the
    observed question's sid. *Same* means equal `protocol.PermissionCallKey`: tool name
    (case folded), action, command (trimmed, line endings normalised, otherwise byte for
    byte), paths (slashes forward, cleaned, as a set) and URL; a value that was cut
    (ends in "…", as a long input does in a managed prompt) matches nothing. The
    pre-approval is used once, lasts 2 minutes from the answer (`observedAllowWindow`; a
    later request records `preapproval_expired` and waits for the user), is kept in memory
    only (a hub restart forgets it), and is never used for a hard stop or a prompt with no
    `allow_once` option. Any other request, before or after, goes through the chat's
    permission mode.
  * *Deny* (`observed_deny`) adopts and sends "I decline the action … Do not run it:
    `<call>`", then the typed note, or "Wait for my next instruction." when there is none.
    It pre-approves nothing.
  * *The card* (`QuestionAdoptNote`) says in one amber line above the buttons that
    answering closes the CLI session where it runs and continues it in Syre, and for a
    permission that Allow covers the one action. The primary is "Adopt and allow" (Enter),
    "Deny" beside it (N); a session at a prompt is live, so the first click answers with
    the usual conflict and "Stop CLI & reply" sends it again with `force_stop`.
* **The Decisions dialog and the question card** (`web/src/features/decisions`,
  `web/src/features/questions`). One dialog, opened from every page, at one size whatever
  it shows (1180×740 on a desktop, less only when the window is smaller; long content
  scrolls inside its pane). Its header says how many decisions need the user. The left
  pane is the queue, grouped by project with "Outside Syre" (observed sessions) last and
  the oldest first within a group (`sectionDecisions`); a row is the ask, who asks, the
  machine, how long it has waited and the kind. The right pane shows one decision, and
  every kind has the same anatomy, top to bottom:

  1. the kind chip, who asks, the session's title, project and machine, and "2 of 7";
  2. the ask as a headline (with what rides on it: impact, reversibility, what it blocks;
     a permission's command, paths or URL);
  3. the recommendation, "<Agent> recommends" over the agent's own sentence (a confirm's
     `go_ahead` consequence), when there is one;
  4. the context: for a prose question "Show the end of its message", collapsed (open for
     an `open` question, which has nothing else to go on); for `ask_user` its context and
     why-now, open; then the references as cards;
  5. the action row: one primary, the rest beside it, and "Discuss in a side chat" always;
  6. the typed answer ("Or type your own answer…", sent alone, or with a clicked option as
     a note);
  7. quiet links: Snooze, Let the orchestrator decide, Not waiting on me (where the
     question can be dismissed without telling the agent), and the key hints.

  What the action row holds is read from the question alone (`question-shape.ts`):

  | Kind (chip) | From | Action row |
  |---|---|---|
  | Confirm | `prose_shape: confirm` | "Go ahead" (primary) and "No" |
  | Choice | `prose_shape: choice`, or an `ask_user` question with options | one full-width button per option, the label verbatim; the recommended one is the primary and says "Recommended by <agent>" |
  | Pick any | `prose_shape: multi` | a checkbox per option and "Send" ("2 of 4"), disabled until one is ticked; 1 to 9 tick, Enter sends |
  | Question | `prose_shape: open`, or a question without options | the typed answer leads (its Send is the primary); "You decide" where the hub offers it |
  | Prompt | `source: observed` (a session's own prompt) | one line saying that answering moves the session into Syre, then the typed reply ("Adopt and reply"); the hub stores no options for a native prompt |
  | Permission | `kind: permission` | "Allow" (primary), any other grants, "Deny" |

  For an observed session Syre can adopt, the primary's label says what the click also
  does ("Adopt and go ahead", "Adopt and allow") and every answer goes through
  adopt-reply; a busy CLI is offered "Stop CLI & reply" under the row. "Discuss in a side
  chat" and the orchestrator are off there, since both need a session Syre runs. A
  delegated question shows the countdown and Hold above the actions, a proposed answer
  its card with Accept and "Choose differently", an answered one what was sent, and, where
  the turn has a checkpoint, "Revert & re-run". Requests, override requests, policy
  changes, vetoes and shells left running use the same anatomy (`DecisionCards.tsx`);
  deploys, runbooks, failed checkout prep and reviews keep their own cards under the same
  first row.

  Keys on a desktop, shown as hints on the buttons and never acted on while typing in a
  field or on a held key: Enter the primary, N the option that says no, D the side chat,
  1-9 a choice's options, O the orchestrator, J/K or the arrows the next and previous
  decision, Esc the side chat, then the batch confirmation, then the dialog. Answering
  (or snoozing, delegating, dismissing) shows what was sent for a moment and moves to the
  next decision; after the last the dialog stays open on "All caught up". The side chat
  takes the queue's place, so the dialog keeps its size.

  "Go ahead on all N confirms…" sits at the foot of the queue when two or more open
  confirms with a `go_ahead` option wait (never an observed session's, never a snoozed
  one). It lists each ask on one line with a checkbox to leave it out and sends nothing
  until confirmed; the answers then go one by one through the normal answer call
  (`DecisionsStore.goAheadOnAll`) and the ones that failed are listed with their error.

  On a phone the inbox lists decisions the same way (sections, rows, the batch button at
  the foot) and one decision is the whole screen: the ask and recommendation scroll, the
  actions are pinned at the bottom (the primary across the width at 56px, then "No" and
  "Discuss first", the typed answer, the three links at 44px or more), and the header has
  back, previous and next around "2 of 7". The same card, at its natural height and
  without keys, is what the asking chat shows; Work's Decisions rail and a session on a
  phone show the queue's row, which opens the dialog.
* **References.** ka ids (`ka show <id> --json --offline` on the hub host), PR numbers (`gh pr
  view` when the chat's repo has a GitHub remote), file paths (what the session did with them)
  and Syre sids become cards, resolved after the question is shown and cached 2 min.

## Failure classification

Engines classify every failure into `AgentChatError.Kind` with actionable fields:

| Kind | Detected from | UI |
|---|---|---|
| `auth` | `claude auth status` loggedIn=false; stream-json result/assistant text "Please run /login", "OAuth token has expired", 401; ACP JSON-RPC auth-required error or `authMethods` + failure; codex `account/read` null / 401 | "Claude 2 needs you to sign in again" + relogin command/terminal |
| `usage_limit` | claude `rate_limit_event` status `rejected` (rateLimitType five_hour / seven_day / seven_day_opus, resetsAt); codex rateLimits `rateLimitReachedType`; text patterns "usage limit", "limit reached", "quota exceeded", "resets at ..." | "Out of 5-hour usage until 3:40 PM" (window + local time); suggest another account |
| `rate_limit` | transient 429 / overloaded | "Busy, retrying" (`Retryable`) |
| `exit` | process exited unexpectedly: exit code + stderr tail (redacted) | "claude exited with code 1: ..." |
| `not_installed` | binary missing | install hint |
| `model` | unknown model id | pick another model |
| `timeout` | a command or request timed out (classified from the agent's error) | retry |
| `stalled` | the hub ended an automatic attempt after its stall ladder | the retry policy |
| `protocol` | malformed protocol output | bug report detail |

Zero exit with an error inside the stream (e.g. claude `result.is_error=true`) is still a
failure: classification looks at the stream, not just the exit code.

## Accounts (subscriptions)

An `AgentAccount` is one subscription (or API key) of one agent CLI, and every one lives in
the hub's [Subscriptions](subscriptions.md) as a subscription: its id is the
subscription's id and its label the subscription's name. Machines have no accounts of their own. A
subscription is one fleet-wide entry, usable on every machine that has its CLI installed:
each chat and run gets a lease of it from the hub (SYR-2Q6YJ).

One connected machine with the CLI is the subscription's **keeper**. The hub sends each
machine the set it keeps (`credential.keep`, with probe leases); the keeper writes each
into its own probe slot and reads its login, plan, models and usage there. A chat on another
machine that sees usage (a `rate_limit` event) sends it to the hub
(`agent.usage.observed`), which passes it to the keeper (`agent.usage.shared`). When a
keeper disconnects, the hub hands its subscriptions to another machine with the CLI.

Signing in is per subscription and always through the hub: the sign-in runs in a staging
directory on a machine with the CLI, and the harvested login replaces the subscription's sealed
bundle. Keychain-bound CLIs (agy, copilot via gh) can't be separated by directory on macOS;
the prober backs off from their Keychain items and says so.

Capabilities (`agent.capabilities`) are probed at startup, every 10 min, on demand
(`agent.capabilities.refresh`, routed to the keeper), and after a chat fails with
`auth`/`usage_limit`. Usage sources:
claude `GET /api/oauth/usage` (opt-out; falls back to stream `rate_limit_event`), codex
`account/rateLimits/read`, copilot cache file; others report `usage_note`.

## Orchestrator = an agent chat with fleet tools

The orchestrator is just an agent chat whose `MCPServers` include Syre's fleet tools
(dispatch, status, steer, ...) and whose `SystemPrompt` sets the orchestrator role. The
API-key provider backend remains as an optional engine for users who want it, but it is never
the default and never required.

### What a dispatch runs (SYR-3AZCZ)

* `session_kind: terminal` (or agent `shell`): a terminal session in a PTY.
* `mode: interactive`: the agent's own interactive session in a PTY, for every agent. It
  stays open across turns, is steered through its terminal and ends when the agent exits
  or is stopped.
* `mode: oneshot` (the Orchestrator's default): the prompt runs to completion. On a machine
  that runs the agent as a structured chat it runs as one: the task is backed by an agent
  chat (task mode `chat`) and completes when the chat's turn ends. Elsewhere it is a
  one-shot PTY task.
* Any other mode is refused with an error; nothing is silently converted.

Which agents a machine runs as chats comes in its `worker.hello` (`chat_agents`: the agents
syred has a chat engine for), not from the capability report that follows it, so a dispatch
the moment a machine connects is placed exactly as one a minute later. Direct dispatch and
the scheduler (work that waited in the queue) make the same decision.

## Per-chat MCP relay (SYR-DTN92)

Agents reach their chat's Syre tools through syred, over the link syred already
has with the hub (outbound WebSocket, SSH or the local socket), so no machine needs a
network path to the hub's port and the hub can stay on 127.0.0.1.

* **Open.** The hub sends the server as `{name: syre, url: /mcp/chat/<chat id>, relay:
  true, headers: {Authorization: Bearer <chat token>}}`. syred starts its relay (once per
  daemon: `127.0.0.1`, an ephemeral port, kept for the daemon's lifetime so engines that
  outlive a link keep a working URL) and rewrites the URL to
  `http://127.0.0.1:<port>/mcp/chat/<chat id>` before the engine sees it. The relay answers
  nothing but `GET`/`POST`/`DELETE` on `/mcp/chat/<id>`.
* **Frames.** Each request becomes `mcp.request {id, chat_id, method, header, body}` on the
  link (`id`: 128 random bits chosen by syred; only the MCP headers cross: Authorization,
  Accept, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID, User-Agent;
  body up to 4 MiB). The hub runs it through the chat's MCP handler and answers
  `mcp.head {id, status, header}`, `mcp.body {id, data}` chunks (sent whenever the handler
  flushes, at most 32 KiB each, so SSE streams flow as they are written) and
  `mcp.end {id, error}`. syred sends `mcp.cancel {id}` when the agent goes away, which
  cancels the handler (e.g. a pending `ask_user`). Requests are multiplexed by id; hub frames
  wait for room in the link's send queue rather than being dropped.
* **Auth.** Unchanged in strength, narrower in reach: the chat's bearer token is checked
  exactly as before (deleting the chat revokes it), and the hub also requires that the chat
  runs on the machine whose link carried the request. The hub has no per-chat MCP endpoint
  on its HTTP listener any more.
* **Link drops.** A request in flight when its link ends fails at once: `503` with
  `Retry-After` if the response had not started, a cut connection if it had (so the agent
  sees an error, not a short answer). A request made while syred has no link waits up to
  20 s for the next one, then gets `503`. MCP clients retry; the hub's MCP sessions are
  in-memory, so after a hub restart the client re-initializes as it would on any `404`.
* **Every transport.** Outbound machines use the relay too: one path for all machines, and
  agents' tools need no `public_url`.

## Switching machines

Built in D4 (`internal/sessionmove/switch.go`; [snapshots.md](snapshots.md)). An idle
chat moves to another machine **in place**: the same chat, the same task and issue, no new
tab, nothing cancelled. `POST /api/chats/{id}/switch-machine {worker_id, account_id?,
model?}` (a person's; `manage_work action=switch_machine` with `id` the chat and `machine`
for the Orchestrator):

1. **Idle only**: a working, starting, suspended or released chat is refused (409), as is
   a side conversation (400). The target must be linked and have a chat-capable account of
   the agent.
2. **Checkouts through the hub**: each of the chat's repos (the ones its turns
   snapshotted, its task's checkouts, its issue's, else the repo of its folder) is
   captured on the old machine (`snapshot.Capture`) or, when that machine is offline,
   taken from the chat's latest stored turn (`snapshot.Latest`), and restored on the new
   one (`snapshot.Place`) where the chat's bindings find it: `.syre/checkouts/<issue
   sid>/<repo>` for an issue chat, `<chat id>` for a dispatched chat with a repo, else
   `<chat sid>`, prepared from `.syre/checkout.toml` like any new checkout.
3. **The agent's own session first**: for agents that resume from a file their CLI keeps
   (claude's `projects/<folder>/<id>.jsonl`, codex's dated `rollout-…-<id>.jsonl`, the
   mock's), the old machine exports it from the chat's slot (`agent.session.export`: the
   file into the hub's blob store), the new one puts it where its agent looks for it for
   the chat's new folder (`agent.session.import`; claude's project folder is the new
   one's), and the chat keeps its agent session id: the next turn resumes it.
4. **Else a replay**: the agent session is cleared and the next prompt carries a
   deterministic raw-tail replay of the chat (newest turns within `[snapshots]
   replay_tokens`, default 40,000, with a pointer line for the older ones; no model
   summarizes it). The result says why the session did not move (`session_note`).
5. **The chat moves**: its machine, folder, account (the requested subscription,
   else its own while usable, else one the hub picks) and model; its engine on the old
   machine is closed; its task's machine and checkouts and the issue's lease follow.
6. **Recorded**: a `machine_switched` chat event (`MachineSwitch`: from, to, `session`
   `native`|`replay`|`none`, folder, account, model, repos, replayed and omitted turns),
   an attempt row with cause `machine_switch` (closed at once: it records the move; the
   next turn is a run of its own), a fleet event and a `chat.switch_machine` audit entry.

A prompt sent while the switch runs is refused with a retryable error. A failure before
step 5 removes the checkouts made on the new machine and leaves the chat as it was.

Each chat's agent config folder (its slot, where the CLI keeps its conversations) is
`<syred state>/sessions/<chat id>/<agent>` under syred's own state folder.

**In the web app** (`web/src/features/chat/switch/`): the chat's machine is a pill in the
session tab's header. While the chat is idle (ready, idle, done, failed, canceled,
dormant) it opens the online machines that have the chat's agent installed while the fleet
has a chat-capable subscription of it, each with whether it has a checkout of the chat's
repos (its reported checkouts against the repos' remotes; else "clones from the remote")
and its headroom, plus a subscription and model pick. The pill spins while
the request runs; an error stays in the panel. The `machine_switched` event renders as a
divider in the transcript ("Moved from A to B — session came along", or "new session, N
turns replayed (M older left out)"), marked when the old machine was offline.

## Persistence (hub)

Chat sessions gain: `backend` (agent|api), `worker_id`, `agent`, `account_id`, `model`,
`effort`, `approval_mode`, `cwd`, `agent_session_id`, `status`, `fleet_tools`. Events are
stored as an append-only `chat_events` table (seq, kind, json) from which the transcript is
rebuilt; deltas are coalesced into messages on turn end to keep storage small.

## Definition of done

Hands-on, with no API key configured: on bocamacmini, chat with claude, claude2, grok, agy,
cursor and copilot (tiny prompts); see models/effort/approval modes in the composer; trigger a
permission elicitation and answer it; see codex reported as logged out with re-login help;
see footer usage for claude. Automated: mock-engine e2e covering the same flow.
