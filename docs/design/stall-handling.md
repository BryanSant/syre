# Stall handling

Status: built for agent chat sessions (claude, codex, every ACP engine, the mock). PTY
sessions report signals but are not classified yet (see [Not built yet](#not-built-yet)).

Long agent sessions get stuck waiting for something that will never happen: a background
shell or monitor after the turn ended, or a foreground command that hangs. Agents have no
sense of wall time. Syre notices a session that has gone quiet and deals with it by a fixed
ladder, without wasting tokens and without micro-managing: it never kills a command on its
own judgement, it tells the session the facts and escalates only as far as needed. A session
that waits legitimately (a CI run, a remote service) says so, and is left alone.

Everything here is detected, timed and decided by `syred` and hub code on a wall clock
(AGENTS.md, Deterministic Over Prompted). No model is asked whether a session is stuck, and
Syre never reads an agent's prose to decide anything. There is one quiet-turn detector, in
the hub (`internal/stall`, wired in by `internal/controller/wire_stall.go`); the chat engines' own 10-minute watchdogs and
the hub code that ignored their `timeout` errors are gone.

## What each engine can do

Determined from each engine's code and the CLI protocol as the engine uses it.

| Session kind | Message during a turn (and when the agent sees it) | Interrupt keeping the session | Foreground command on interrupt |
|---|---|---|---|
| claude (stream-json) | The CLI queues a `user` line written mid-turn and takes it in at its next tool-result boundary (with `--replay-user-messages` it echoes it with `isReplay`). Syre does **not** use it: an unconsumed queued message starts a turn of its own after the current one, which the engine (one turn at a time) cannot attribute. Notes mid-turn are held. | Yes: `control_request` `interrupt`; the next prompt continues the session (`--resume`). | Claude Code aborts the running Bash tool and ends its process tree; `run_in_background` shells survive. |
| codex (app-server) | Yes: `turn/steer` (`expectedTurnId`, `clientUserMessageId`). codex takes it in at its next model request, i.e. after the running command returns; it then records a `userMessage` item with that `clientId`, which the engine reports as `steer_heard`. | Yes: `turn/interrupt`; the thread continues. | codex aborts the exec call and kills its process. Background terminals survive. |
| pi (`--mode rpc`) | Yes: `prompt` with `streamingBehavior: "steer"` (Pi 1.8.0 answers disposition `queued`). Pi takes it in after the running tool calls finish, before its next model request, and emits it as a user `message_start`/`message_end` in the same run; the engine reports `steer_heard` then. A steer still queued when the run settles was never heard. | Yes: `abort`; the session continues on the next `prompt`. | Pi kills the running command (its result reads "Command aborted"). |
| ACP (grok, agy, copilot, muse, opencode, kiro, gemini, …) | No: ACP has one `session/prompt` per turn. | Yes: `session/cancel`; the session stays and the next `session/prompt` continues it. | Up to the agent: the protocol says it should stop its tool calls. Syre does not advertise `terminal/*`, so the agent runs commands itself. |
| mock | Yes (`Steer`), taken in at its next scripted step, never while blocked in a command. | Yes (cancels the turn). | The mock ends its helper's tree. |
| PTY task (agent or shell in a terminal) | Typing into the terminal (`SteerTask`): the TUI reads it when it reads input; Syre cannot tell when. | No: what interrupts depends on the TUI's key bindings. | n/a |

`protocol.EngineCanSteer` (codex, pi, mock) and `protocol.EngineCanInterrupt` (every chat engine)
encode the table. Where an engine cannot take a message mid-turn the note is held (shown on
the card and in the transcript, not delivered) and the interrupt step decides.

## Progress signals

`syred` reports, in every heartbeat (`WorkerHeartbeatPayload.Progress`, one
`protocol.SessionProgress` per hosted chat, jobs capped at `MaxJobs`), when it last saw:

| Signal | Source |
|---|---|
| agent stream (`stream_at`) | the chat manager: any engine event that is the agent doing something (not status, usage, rate limits, readiness) |
| a tool call completing (`tool_done_at`) | the chat manager |
| CPU (`cpu_at`) | the shells tracker: a command tree's CPU use was sustained: ticks in which it used at least 5% of the tick add up to half of the last 30 seconds. One busy tick is not counted (a polling loop spends a moment of CPU on every probe) |
| I/O (`io_at`) | the shells tracker: a command tree's summed I/O bytes grew, or a process joined it (a polling loop spawns its probes) |
| output (`output_at`) | the running command tool call's output updates (codex streams them; claude reports output at the end) |
| a job changing state (`job_at`) | the job list (agent-reported jobs merged with the process tree): a job started or finished, or one the agent reports changed state. A process going busy or idle is not counted (a polling loop looks idle between two probes) |

Per foreground command (`foreground`: the newest running command tool call of the main
agent, matched to the newest live shell started with it) and per unfinished node of its tree but its servers (`jobs`, from `nodes`) it
reports CPU and I/O too, and when the command's process already exited while its tool call
still runs. That splits "busy" into **working** (sustained CPU), **polling** (I/O without
sustained CPU: it is still talking to something, and a loop that runs a probe every few
seconds is this, however much CPU each probe takes) and **inert** (neither).

Only the commands under the agent count for CPU and I/O, not the agent process itself (its
own timers and pipes would make every session look busy). The tracker samples the process
table once a second for hosted sessions as it already did for the shell count; CPU and I/O
are read only for processes in a session's tree:

| OS | CPU | I/O |
|---|---|---|
| Linux | `/proc/<pid>/stat` utime+stime | `/proc/<pid>/io` rchar+wchar: every read and write, pipes and sockets included |
| Windows | `GetProcessTimes` | `GetProcessIoCounters` read+write+other transfer bytes (sockets go through the AFD driver as "other") |
| macOS | `proc_pid_rusage` (V4) user+system | `proc_pid_rusage` `ri_diskio_bytesread/written`: disk only. Network and pipe I/O are not visible, so a command polling a remote service looks inert there. Other users' processes are unknown unless syred runs as root. |

The heartbeat goes every 10 s while a session runs a turn or a chat's commands still run,
and once more when that stops. The hub moves the report's times onto its own clock by the
machine's estimated clock skew, never by the heartbeat's own delay: a late report is not
later progress.

## Session states

At any moment a live session is exactly one of (`protocol.SessionStall.State`):

- **active**: a progress signal within the quiet window;
- **waiting_user**: a question or permission prompt is pending, or the session is between
  turns with no unfinished job (it waits for its next message);
- **declared**: in a declared wait that has not passed its deadline;
- **quiet**: none of these for the quiet window. Two shapes: *between turns* with unfinished
  jobs (the turn ended expecting something to wake it), and *mid-turn* with a silent
  foreground command or a silent agent.

What counts as progress for the quiet clock: the agent's own stream and completed tool calls
(except inside a turn Syre started with a note: answering a note is not progress), CPU,
output, a job changing state, a new turn someone else started, a declaration. CPU counts
only when sustained (busy for half of the last 30 seconds), so a polling loop's probes do
not keep a session active. **I/O alone does not** either: a command that only polls for an hour has shown nothing the
session can use. It does mark the command as polling, which matters for the interrupt.

The clock stops while the session is suspended, its machine is offline, or a question waits
for the user; it resumes where it stopped (`paused` on the record says why). A turn someone
else started stops it too until the turn's session is ready (`starting`: its checkouts are
being provisioned, its engine is launching): that is Syre's work, not the agent's silence,
and the turn's clock starts when the agent has its prompt.

Which sessions are **automatic** (the whole ladder): issue runs and Orchestrator-dispatched
tasks and chats, Autopilot chats. **User-driven** (notes only, never interrupted or ended): the
user's chats and direct sessions, cross-review chats. Orchestrator chats (fleet tools) are not
watched: pulses drive them, and they have no wait tools to answer a note with.

## Declared waits

Two MCP tools on every agent chat Syre runs except the Orchestrator's (which waits on pulses):

- **`wait_for`**: Syre does the waiting. The session names a condition and a required
  `timeout_minutes`, ends its turn, and Syre wakes it with a message when the condition is
  met, fails, or times out (`[Syre] wait_for: CI checks of PR 12 met at 14:02: …`, "timed out
  after 2h00m"). An automatic run whose session ends its turn in a `wait_for` stays open: the
  issue stays Running and keeps its lease (renewed while its machine is up), the task its slot.
- **`waiting_on`**: the session keeps its own watcher but says what it waits on and until
  when (`minutes`, required), optionally with the same checkable condition so Syre can verify
  it. When Syre sees that condition resolve while the session still waits, it tells the
  session at once (steered into the turn where the engine takes it, else as the next prompt).

Conditions Syre checks itself, at zero tokens (`protocol.WaitCondition`):

| Kind | Checked by | Met when |
|---|---|---|
| `time` | hub clock | the moment passes |
| `job` | the machine's heartbeat | the named job of the session (its id, the agent's id for it, its pid or its command) is no longer running |
| `issue` | hub store | the issue reaches the status (default: any of review, done, failed, canceled) |
| `ci_checks` | `internal/forge` (`GetPR(...).Checks`, GitHub, GitLab, Forgejo), once a minute | the PR's checks are no longer pending (failed → the wait *failed*) |

A condition already resolved when declared returns at once ("Already resolved: …"). A
declaration validates the condition (the job must be running, the issue must exist, the PR's
checks must be readable). While a declared wait holds, there are no notes and no interrupt,
and the card says what the session waits on and until when. Declaring the same kind again
while it holds extends it; each extension is recorded (`extensions`) and audited.

For automatic work the total declared waiting per attempt is capped (`stall_max_wait_minutes`,
240): a wait past the cap is cut to it, and the Orchestrator is told once (a
`stalled_session` pulse). It may allow more with `control action=allow_wait minutes=N`
(session or issue scope), which also holds off the ladder that long.

## The ladder

Thresholds are minutes on the quiet clock (pauses left out). Defaults:

1. **Quiet 10 min** (`stall_quiet_minutes`): one note with the facts Syre has — which
   command or job, when it started, how long it has shown no CPU, no I/O and no output (or that
   its process already exited and when), the wall time now and the elapsed quiet — asking the
   session to act or to declare its wait with `waiting_on` / `wait_for`. Between turns it is a
   new message. Mid-turn it is steered in where the engine takes it (codex, pi, mock) and Syre
   records whether the session heard it (`steer_heard`); elsewhere it is held.
2. **Mid-turn, no note heard, automatic** (`stall_interrupt_minutes`, 30): while the
   foreground command shows I/O it is not interrupted (it is polling something remote). If it is
   inert (or no command runs and the agent is silent), Syre interrupts the turn and sends the
   note as a new turn, saying the interrupt ended only the watcher and how to wait properly
   next time. A command using no CPU is waiting on something external, which survives the
   interrupt, so a wrong interrupt costs only the watcher; local computation shows CPU and is
   never interrupted by this rule. An interrupted turn's cancelled end is not the run's end.
   No interrupt once the Orchestrator has been woken.
3. **Still quiet** (the session answered without declaring a wait — Syre only sees that no
   wait was declared and no progress followed — or it is still quiet): a second note 30 minutes
   after the first (`stall_second_note_minutes`), a third 90 minutes after that
   (`stall_third_note_minutes`): about three messages in two hours.
4. **Automatic work only**: 30 minutes after the third note (`stall_orchestrator_minutes`),
   or at once when a `waiting_on` deadline passes with no progress since it was declared, the
   Orchestrator is woken once with a compact fact sheet (`stalled_session` pulse trigger:
   elapsed, last progress, what it waits on and its state, notes sent, tokens spent, diff so
   far). It can steer the session (`reply`), allow a longer wait (`control allow_wait`) or stop
   it. If 30 minutes more pass with still no progress (`stall_end_minutes`), the hub ends the
   attempt as **`stalled`**: an error of kind `stalled` on the chat, which takes the normal
   end-of-run path (the attempt is finished with failure category `stalled` and the facts as
   its detail, the retry policy decides what follows — by default retry once, then Decisions —,
   the lease is released, the task ends and with it the machine slot and the subscription run
   slot, the engine is closed). The next attempt's dispatch packet carries `previous attempt:
   Stalled: …` (which command, how long).

Sessions the user drives get steps 1 and 3 only; `stall_note_user_sessions` (default on)
turns those notes off (the card still shows the facts).

Real progress at any step resets the ladder. Every note, interrupt, Orchestrator wake, wait
declaration and resolution, and stalled ending is written to the audit log (`stall.note`,
`stall.interrupt`, `stall.orchestrator`, `stall.stalled`, `stall.wait`, `stall.wait_resolved`,
with the facts in the metadata) and shown in the session's transcript as a notice.

## Display

The hub broadcasts the record's view (`protocol.SessionStall`) as fleet update kind `stall`
(`stall_deleted` when it goes) whenever it changes, and the fleet snapshot carries `stalls`.
The browser computes the quiet minutes from `quiet_since`. One function in
`web/src/core/state/work-logic.ts` turns it into the line the Plan board card and the
Work view show, beside "Waiting for you":

- `Quiet 12m: \`npm test\` shows no CPU or output` (polling: "shows I/O only"; the agent with
  no command: "the agent is silent"; between turns: the job or "2 background jobs")
- `Waiting on CI checks of PR 12 until 15:40`
- `Interrupted after 30m of no activity`
- `Stalled: attempt ended`

## Settings

With the autopilot and policy settings (`GET/PUT /api/settings` field `stall`):

| Setting | Default | Bounds |
|---|---|---|
| `stall_quiet_minutes` | 10 | 1–1440 |
| `stall_interrupt_minutes` | 30 | 2–1440, more than quiet |
| `stall_second_note_minutes` | 30 | 1–1440 |
| `stall_third_note_minutes` | 90 | 1–1440 |
| `stall_orchestrator_minutes` | 30 | 1–1440 |
| `stall_end_minutes` | 30 | 1–1440 |
| `stall_max_wait_minutes` | 240 | 10–10080 |
| `stall_note_user_sessions` | true | |

`SYRE_STALL_MINUTE` (a Go duration) shortens one settings-minute for end-to-end suites only.

## Storage and wire

- `session_stalls` (chat id → the record as JSON: the view, the quiet clock, the ladder, the
  declared wait and the declared waiting of the attempt), so a hub restart neither forgets a
  declared wait nor restarts a ladder.
- Heartbeat `progress`, `agent.chat.prompt` `steer`/`steer_id`, chat event `steer_heard`
  (never stored), error kind `stalled`, pulse trigger `stalled_session`, packet field
  `lesson`, recovery category `stalled`, fleet update kinds `stall`/`stall_deleted`, control
  action `allow_wait` (`minutes`).

## Not built yet

- **PTY sessions** (an agent CLI or a shell in a terminal, including the Orchestrator's
  interactive and non-chat one-shot dispatches): their shells' CPU and I/O are sampled like a
  chat's, but they are not classified. Plan: report them in `Progress` with the terminal's
  last output as `stream_at` (the runner sees every PTY byte) and `turn_active` from the
  agent's prompt state (`waiting_input`); notes through `SteerTask` for automatic sessions only
  (typing into a terminal the user may be typing in is not acceptable), no interrupt; the
  stalled ending through `cancelTaskWithGrace` with a pending failure category `stalled` that
  `onTaskStatus` applies to the attempt.
- **claude mid-turn notes**: steer through the stream-json input with a `uuid` and
  `--replay-user-messages`, heard on the `isReplay` echo — once the engine can adopt a turn the
  CLI starts by itself from a queued message that arrived too late for the running turn.
- **More conditions**: CI checks on a commit (needs a combined-status call per forge client:
  GitHub `GET /repos/{o}/{r}/commits/{sha}/check-runs`, GitLab pipelines by `sha`, Forgejo
  `/commits/{sha}/status`); a TCP port or URL answering on the session's machine and a file
  appearing or changing (a new `MsgWaitProbe` request answered by syred, checked on the stall
  sweep at most once a minute).
- **Background shell output**: the time a background shell last wrote to its output file
  (claude's `output_file`) as `output_at` of its job.
