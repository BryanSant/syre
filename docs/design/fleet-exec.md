# The Orchestrator's deterministic tools: fleet commands, dispatch batches, no local tools

The Orchestrator is a reasoning model, and every turn of it costs tokens and wall time. Three
rules keep it on the work that needs judgment:

* **A command needs no agent.** `fleet_exec` has syred run a shell command on the machines
  that match. No agent starts on the machine and no model reads the output there.
* **Syre waits, the Orchestrator does not.** A long command and a batch of dispatched work
  each end with one pulse. Nothing is polled, and no job's life depends on a model turn.
* **The Orchestrator acts through Syre alone.** Its own agent has no shell and no
  file-writing tool, so everything it does passes the hub's scope, hold and pause checks and
  is in the timeline.

Code: `internal/protocol/exec.go` (messages), `internal/worker/control_exec.go` (syred's
supervisor), `internal/worker/exec_host.go` (the process that hosts a command),
`internal/controller/fleet_exec.go` (the tool), `internal/fleetapi/exec.go` (its
schema), `internal/controller/batch_barrier.go` (dispatch batches),
`internal/worker/chat/manager.go` `restrictOrchestrator` (no local tools).

## Fleet commands (`fleet_exec`)

```
fleet_exec action=run command="…" machines=[…] | all=true | group/os/arch/virtualization/tools/gpu
           timeout_seconds=N | check_interval_seconds=N [idle_timeout_seconds=N]
           [dir] [shell] [env] [max_output_bytes]
fleet_exec action=status|cancel exec_ids=[…]
```

### Which machines

`machines` names them (name, id or short id); `all=true` takes every machine; the filters
narrow either, or select on their own. One of the three is required: a run never falls on
"every machine" by omission. A machine gets the command only when it is

* connected, and matches the filters (`routing.SelectorMismatch`, the rule dispatch uses);
* not sandboxed (a command runs as syred's user, which is full access);
* inside the asking chat's machines (`chatScope`);
* not on hold, for a request the user did not make themselves (`holdBlocking`).

A **named** machine that fails a check is in the result as `skipped` with the reason; a held
machine is always listed. A machine the filters leave out is not listed. While the fleet is
paused the Orchestrator's run is refused; the user's own is not. Each run is one `fleet_exec`
event in the timeline.

### Limits: the machine enforces them

`timeout_seconds` is required (1 to 86400), unless the run has check-ins (below). The
command runs in its own process group, and its whole tree is killed at that limit
(`timed_out`), after `idle_timeout_seconds` without a byte of output when that is set
(`stalled`) and on cancel (`canceled`). The limits are timers in the command's host process
on the machine (below): they hold with the hub asleep, the link down, the Orchestrator's
chat closed, or syred stopped. A machine runs at most 32 commands at once and refuses the
next (`rejected`).

### Check-ins: for the job no limit fits

A limit defends against the usual failure: a model starts a command it expects to finish,
and it never does. But a rare job is rightly long (a data load of three days), and any limit
would kill it healthy. For that job only, `check_interval_seconds` (300 to 86400) replaces
the need for a limit:

* `timeout_seconds` becomes optional, and may be up to 30 days when given.
* At each interval syred sends `exec.checkin`, and the hub records an `exec_checkin` pulse
  for the chat that ran the command: how long it has run, **how long since it last wrote
  anything**, and its last line. That is what tells a hung job from a busy one. The
  Orchestrator reads more with `action=status` if it needs to, cancels a hung job, and
  otherwise does nothing.
* **A check-in kills nothing.** A pulse that finds the Orchestrator rate-limited, asleep or
  closed costs only that check-in; the next one comes at the next interval. The job dies of
  a limit it was given or a cancel, never of a late answer.
* Check-ins fall at whole intervals from the command's start. A syred that restarts sends
  the next one when it is due: it neither starts the interval again nor repeats one.
* Check-ins are not spooled: one from an hour ago says nothing now.

Each check-in is a turn of the Orchestrator's model, so the interval is 5 minutes at least
and this is the exception: a limit costs nothing and is the rule.

### One call, or one call and one pulse

The hub asks every target at once and waits up to **45 s** (`fleetExecInlineWait`, below the
tool-call timeout agents get). A command whose limit is shorter is waited for to its limit and a
few seconds more, so its `timed_out` comes back in the call.

* A command that ends in that time returns in the call: status, exit code, duration and the
  tail of stdout and of stderr.
* A longer one returns `running` with its `exec_id`. When it ends, syred sends one
  `exec.event`; the hub records an `exec_finished` pulse for the chat that ran it, with the
  id, machine, outcome, duration, the command's first line and, when it did not complete, its
  last line of output. `action=status` reads the output so far; `action=cancel` kills it.
  A cancel is answered in its own call and sends no pulse.

`exec.event` is spooled (`spool.ClassReport`, `spool.md`): an end that happens while the hub
is away is delivered when the link is back.

A command that no chat ran (an external MCP client or the CLI called `fleet_exec`) has no
chat to pulse: its `exec_finished` and `exec_checkin` pulses reach external MCP subscribers
and the fleet timeline, and wake no Orchestrator chat ([autopilot.md](autopilot.md#board-pulse-hub--orchestrator)).

### Output is bounded

A result carries the **tail** of each stream: 4 KiB by default, `max_output_bytes` up to
32 KiB, cut at a line start and at a UTF-8 boundary, with known secret shapes redacted.
The machine keeps little more than that per stream (an output file that passes 128 KiB is
cut back to its last 32 KiB). Long output belongs in a file on the machine, read in part by
a second command.

### The hub keeps no record

An exec id is `x-<machine short id>-<8 hex>`: `status` and `cancel` route by the id alone,
and the end event carries the asking chat's id (syred got it with the run). A hub restart
loses nothing. syred keeps a finished command for an hour (200 at most) so its result can
still be read; after that its directory is removed and its id is `unknown`.

### Commands outlive syred

A Syre update restarts syred, and a job of three days must not die of it. So syred does not
own a command. For each one it starts a **host**: the syred binary run as
`syred exec-host --dir <run dir>`, detached, which starts the command as its child,
enforces the limits, and records the end. syred stopping, restarting or crashing ends no
command.

The host and syred share no socket, only the files of the command's directory,
`<state dir>/exec/<worker id>/<exec id>/`:

| File | Written by | What |
|---|---|---|
| `request.json` | syred, before it starts the host | the `exec.run` payload, the resolved shell invocation and folder |
| `lock` | the host | locked for as long as the host lives (`internal/filelock`): a pid can be reused, a lock cannot |
| `state.json` | the host, each time through a temporary file renamed over it | at the start: `version`, `holder_pid`, `child_pid`, `started_at`, status `running`; at the end: the status, `exit_code`, `ended_at`, `duration_ms`, `error` |
| `stdout.log`, `stderr.log` | the host | the command's output, bounded as above. The last output time is the newer of their two change times |
| `cancel` | syred | asks the host to kill the tree; the host looks every 200 ms and ends as `canceled` |
| `detached` | syred | `exec.run` was answered as `running`: the end is owed as `exec.event` |
| `reported` | syred | the end was delivered, in the answer to `exec.run` or as `exec.event` |

The command's environment is the host's own: syred starts the host with it, so it is in no
file.

syred's supervisor is a watcher over these directories. `exec.run` writes the request,
starts the host and waits for `state.json` to say the command ended; `exec.status` reads the
state and the tails of the two files; `exec.cancel` writes `cancel`. Check-ins stay in syred.

**Adoption.** A syred that starts reads every directory:

* the state says `running` and the host holds its lock: the command is adopted. It counts
  against the 32, answers `status` and `cancel`, gets its check-ins, and its end is reported
  with `exec.event` to the chat in `request.json`;
* the command ended while no syred ran, and there is no `reported`: its `exec.event` is
  sent now. With `reported`, it is only kept for `status`;
* the host is gone and the state has no end: the command is `failed` ("its host process
  died"). Nothing enforces its limits any more, so what is left of its tree is killed. A
  process is killed by an id read from a file only when it started at the time the record
  says: ids are reused, most of all after a reboot.

`reported` is written after the event is handed to the spool, so an end is told once across
restarts (twice only if syred dies between the two).

**Another version's record.** `version` in `state.json` is 1. A syred that finds any other
number does not read the rest: it kills that host and that command's tree by the two ids
(which every version keeps, with `version` and `started_at`), and reports the command
`canceled`, saying that a Syre update changed how commands are hosted. There is no reader
for an older format.

**Service managers.** The host must not die with the service that runs syred:

* systemd: the unit Syre writes has `KillMode=mixed`, which kills every process left in the
  unit's control group when syred exits. A syred run by a systemd unit therefore starts each
  host in a user scope of its own (`systemd-run --user --scope`), outside that group. If the
  scope cannot be made the host starts without one, and then lives only as long as the unit;
* launchd: a host is in a session of its own (`setsid`), which launchd leaves alone when
  the job ends;
* Windows: a host is in a new process group with a hidden console of its own, and leaves
  syred's job when the job allows it. A Scheduled Task's job does not allow it, and does
  not end its processes either when the task ends.

## Dispatch batches (`manage_work action=dispatch batch_notify=on_all_done_or_failure`)

Dispatching five issues used to wake the Orchestrator five times to hear "in review". With
`batch_notify=on_all_done_or_failure` the items of the call form a batch (its id is in the
result), and:

* an item's routine completion (`review`, a completed task) is **held**;
* a failure, a question (`awaiting_decision`, `waiting_input`) and a completion with
  followups to triage are told **at once**, with the batch's progress
  ("batch b-1a2b3c4d: 2/5 settled, 1 failed");
* when **every** item has settled (done, failed, or canceled or taken off the board) one
  `batch_completed` pulse counts them and names those that did not complete.

Every outcome settles an item, so a failed or canceled item cannot leave a batch waiting.
An item that ended before the batch existed is settled when it is registered. An item
dispatched again belongs to its newest batch. A failed item that is retried and completes
after its batch was told is told on its own.

The record is in memory and fails open: after a hub restart, or for a batch older than 48
hours, each item is told on its own as if there were no batch.

## No local tools for the Orchestrator

An Orchestrator chat (`FleetTools`) is opened by syred in **Ask**, whatever approval mode
the chat was given, and a later change of mode is ignored (`restrictOrchestrator`). In Ask
every local action that runs or changes something asks first, and the engine answers the
request itself, never showing it:

| Engine | Removed outright | A request to act |
|---|---|---|
| Claude | `--disallowedTools Bash,PowerShell,Edit,MultiEdit,Write,NotebookEdit` | refused unless the tool is an MCP tool |
| Codex | read-only sandbox, `untrusted` approvals | refused |
| ACP agents (Grok, Antigravity, Copilot, Cursor, OpenCode, Kiro) | OpenCode: `edit`, `bash`, `write` denied in its config | Syre's own tools allowed, the rest refused |
| Pi | `--tools read,grep,find,ls` (not `--no-tools`, which removes Syre's tools too) | none arise |

The Orchestrator's composer shows no access-mode menu for the same reason: there is one
mode ("Syre tools only"), and the hub sends Ask.

Reading stays: the Orchestrator can look at files on its own machine. To run or change
something there it uses `fleet_exec` or dispatches work, like on any other machine.

## Worker sessions: `forge_status`

A managed session that is not an Orchestrator gets one read-only tool, `forge_status`
(`internal/controller/mcp_worker_tools.go`): the pull request of its own task (`view=pr`),
the CI checks of a commit (`view=checks`) and pipeline runs (`view=pipelines`), from the
hub's records and forge client. Checks and pipeline runs are read within the session's
project only; a session with no project reads none.
