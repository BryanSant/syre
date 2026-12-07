# Runbooks: host preparation that syred applies (design)

Status: built (F7 part a; OpenTofu steps in F8 part c, [below](#opentofu-steps)).
Scheduled maintenance checks, part b, are [maintenance.md](maintenance.md); its drift
check runs a runbook's checks again. Linked from [factory.md](factory.md) and
[modules.md](modules.md).

A **runbook** is a repo's `.syre/host.toml`: ordered, idempotent steps that take a host
from what it is to what the project needs (a reverse proxy, a database, a firewall, what
syred's deploys need). It follows the factory's decision 3, **syred applies, agents
author**: an agent writes a runbook in an ops issue's checkout like any code, a person
reviews it, it is **proven on a disposable guest**, and only deterministic syred code runs
it on a real host. No agent and no model ever gets a shell there.

## The file

```toml
# .syre/host.toml
[[step]]
name = "caddy"                                     # lower case, digits, - and _
check = "grep -qs 'syre-managed v1' /etc/caddy/Caddyfile && systemctl is-active --quiet caddy"
apply = ".syre/host/caddy.sh"                      # a script in the repo
privileged = true                                  # check and apply run as root
timeout = "15m"                                    # apply's limit (default 10m; at most 2h)
requires = { os = "linux", distro = "debian" }     # the step runs only where these hold
```

- `check` is a shell command that exits 0 when the host already has what the step makes.
  It runs before `apply` (0: the step is **satisfied**, nothing changes) and after it (0:
  the step was **applied**). A check is bounded to a minute.
- `apply` is a **path** to a script in the repo, never inline shell: scripts are reviewed
  and diffed as code. A value that looks like a command line is refused.
- `privileged` steps run their check and apply as root (below). The others run as
  syred's user.
- `requires` uses the issue hints' `os` and `arch`, plus `distro` (os-release `ID`, or an
  `ID_LIKE` of it: `debian` takes Ubuntu) and `version` (`VERSION_ID`, or a dotted prefix
  of it: `24` takes `24.04`). A step whose requires a host does not meet is **skipped**
  there, with why.
- The parser (`internal/runbook/spec`) is strict like the pipeline and deploy files:
  unknown keys are refused, every problem is reported at once, and a key that would name
  machines, environments, approval, grants, sudo or a password says those live in the
  hub. At most 64 steps, 32 scripts, 64 KiB per file. The file says nothing about where it
  runs: environments and their targets are the hub's (Settings → Environments).

Scripts see `SYRE_RUNBOOK_STEP` (the step), `SYRE_RUNBOOK_DIR` (where the scripts are) and
`SYRE_RUNBOOK_USER` (the unprivileged user the runbook is applied for: syred's user on a
host, the guest's user in a proof; a privileged step uses it to set something up for that
user, such as lingering). They run with `/bin/sh` in the scripts' directory.

A step may instead be an OpenTofu module (`kind = "tofu"`, [OpenTofu steps](#opentofu-steps)).

An example that takes a fresh Debian or Ubuntu VPS from bare to serving (Caddy with
automatic TLS in front of a deployed service, PostgreSQL, ufw, lingering for syred's
user) is in [`docs/examples/runbook-vps`](../examples/runbook-vps/.syre/host.toml).

## OpenTofu steps

A step of `kind = "tofu"` (the default kind is `"script"`) applies an OpenTofu module
from the repo, for what a host needs outside itself: a DNS record, a cloud firewall, a
bucket, a managed database.

```toml
[[step]]
name = "dns"
kind = "tofu"
dir = "infra/dns"                                   # the module's directory in the repo
vars = { zone = "acme.dev", ttl = "300" }           # -var name=value (plain values)
backend = { bucket = "acme-tfstate", key = "dns" }  # -backend-config key=value at init
secrets = "dns"                                     # the environment's secret set
timeout = "20m"                                     # each of init, plan and apply
```

- Its **check** is `tofu init` then `tofu plan -detailed-exitcode -out=<plan file>`: exit 0
  (no changes) is **satisfied**; 2 (changes) goes on to apply; anything else fails the
  step. Its **apply** is `tofu apply -auto-approve <plan file>`: exactly the plan the check
  made, never a fresh one; then the check again, which must find no changes.
- It runs **where the runbook is applied**, on each target's syred, as syred's user:
  `privileged`, `check` and `apply` are refused for it. The `tofu` binary comes from the
  target's `PATH` (a script step earlier in the runbook can install it).
- **Secrets** come from the environment's secret set (`secrets`, Settings → Environments):
  its values go to the target in that `runbook.apply` only (never in a revision, a proof,
  a grant or a report) and are tofu's environment, so a key `TF_VAR_token` sets
  `var.token` and a key `CLOUDFLARE_API_TOKEN` reaches the provider. Every tail and plan
  is redacted of them (and of anything that looks like a credential). `vars` and
  `backend` are in the repo, so they hold no secret.
- The module is **every file under `dir` at the commit** (subdirectories included: local
  modules there work; a module that reaches outside `dir` does not), read with the
  runbook and pinned in the revision's digest like scripts: a change to a `.tf` file is a
  new digest, so a new approval, and the approval card diffs the module's files like
  scripts. A directory with no `.tf` file is a problem of the revision. A runbook holds at
  most 8 module directories, and 128 scripts and module files of 64 KiB, 2 MiB in all.
- **Never proven on a guest**: a proof skips a tofu step (applying it twice from a guest
  would change real infrastructure twice). Its review is its plan, below. Maintenance's
  drift check skips it too.

**A person approves the plan.** An application waits for a person under the same rules as
any (privileged, the environment's approval, unproven; a grant of the digest needs no
one). When it waits and has tofu steps, it first **plans** (state `planning`): each
target gets `runbook.apply` with `plan` set and runs every step's check and nothing else.
A script step whose check fails is reported `planned` (applying would run its script); a
tofu step with changes is `planned` with its **plan** (`tofu plan`'s output, redacted, its
last 32 KiB), and syred keeps its plan file under `<state>/runbooks/plans/<application>/`
(0700). Once every target planned, the application awaits approval, and the card carries
each target's plan (`plans`). After the approval the apply applies the **saved plan**, so
what applies is what the person read; tofu refuses a plan made stale by a change to the
infrastructure since (the step fails saying to apply again, which plans anew). Plans
nobody applied are removed after a week. An application that needs no one plans and
applies in one pass.

## Revisions: a reviewed commit, read at the commit

The hub has no copy of a repo, and a runbook must be exactly what was reviewed. So the
runbook is read the way the deploy file is ([factory.md](factory.md), "The deploy file is
read at the commit"): the machine that runs a repo's pipeline at a commit reads
`.syre/host.toml` and every script it names **from the commit** (`git show`, never a
checkout) and sends them with `pipeline.result` (`host_file`, `host_scripts`: at most 32 of
64 KiB). The pipeline domain carries them on `pipeline.RunFinished`, and the runbook domain
records a **revision** when the run was on the repo's **default branch** (merged after
Review, or pushed to a hosted repo by a person) and **passed** or was **skipped** (a
runbook-only repo with no pipeline; a failing pipeline records nothing). A revision pins
the runbook by its **digest**: SHA-256 over the file's digest and each script's path and
digest. A revision whose file does not parse or names a script missing at the commit is
recorded with its problem and cannot be applied.

Chosen over a dedicated "read this file" message: it reuses the one path that already
reads a commit on a machine with a checkout, and it ties a runbook to a commit whose
pipeline ran, as releases are.

## Proofs: a disposable guest first

Before a revision reaches a real machine it is **proven**: applied to a fresh disposable
guest of the target's OS, **twice**. The first pass must succeed; the second must find
every step that runs there **satisfied** (a step applied again is not idempotent, or its
check does not see what its script made). The proof is recorded with both passes' steps
and shown on the approval card.

- **The guest's OS** is the target's: its os-release `ID` and `VERSION_ID` (machine facts
  `os_id`, `os_version`) name the distribution's official base image,
  `docker.io/library/<id>:<version>` (`ubuntu:24.04`, `debian:12`), on the target's
  architecture (native, never emulated). Targets of two OSes need two proofs.
- **The guest** (`internal/guest`, "Disposable guests") is that base image made to look
  like a fresh server: systemd as its init where the backend can boot it, and an
  unprivileged user `syre` for the steps that do not run as root (privileged ones run as
  the guest's root). It is destroyed after the proof, whatever happened.
- **Backends**, by platform (a machine reports what it has in its facts,
  `proof_backends`; `Available` is a `LookPath`-cheap check):

  | Platform | Backends | Notes |
  |---|---|---|
  | Linux | Podman, Docker | Podman boots systemd (`--systemd=always`); Docker runs without an init, so `systemctl` does not work there |
  | macOS | Podman, Docker | through Podman's machine or Docker Desktop |
  | Windows | Podman, Docker, then WSL | WSL imports the base image's root filesystem (pulled with Syre's own OCI client; a one-layer, Debian-family image) as a distribution `syre-proof-<hex>`, prepares it once (systemd on, the user) and caches the prepared filesystem, so later guests import in seconds. See the network caveat below |

  Apple's `container`, Lima and OrbStack could host guests too; they are not implemented.

  **WSL guests share the network.** Every WSL 2 distribution on a machine shares one
  kernel network namespace, so a runbook that enables a firewall (ufw) or changes a
  network sysctl inside a WSL guest changes it for every distribution, and it would
  outlive the guest (found the hard way: a proof's `ufw enable` cut loopback in the
  user's own distribution). A WSL guest therefore records the netfilter ruleset and the
  network sysctls when it is made (with a private `nft` kept in the prepared filesystem;
  the nftables package itself is removed again, so the guest still looks fresh) and puts
  them back before it is unregistered; only one WSL guest exists at a time; and on
  Windows containers (Podman, Docker), which have a network of their own, are preferred.
  Ports a guest's services open (Caddy's 80 and 443, PostgreSQL's 5432) are on the shared
  network while the proof runs. Containers have none of this.
  Measured here (Ubuntu 24.04, until systemd runs): WSL 30 s cold, 4 s cached; Podman in
  WSL 23 s cold (image build), 3 s cached.
- **Where it runs.** A proof is placed by the scheduler on a machine that reports a proof
  backend (of the target's architecture), as work of class **`pipeline`**: it runs a
  repo's code, in a guest, like a pipeline run, so the policy keeps it off serving
  machines and admission holds a slot (2 GiB peak). A machine that refuses it (its
  directives or policy, now) has it placed again; after three refusals it ends in error.
- **Never skipped.** With no machine able to make a guest, or a target that does not
  report its distribution, the proof is **unavailable**, not passed: the application then
  waits for a person whatever else would have let it through, and the approval card says,
  in a warning, that nothing ran the runbook before it reaches the machines. A proof that
  **fails** fails the application, and asking again for the same digest fails again (a fix
  is a new digest). A proof that could not run (**error**: an image pull failed) fails the
  application; asking again tries again.
- A passed proof of a digest on an image is reused by every later application of it.

## Applications, approval and grants

An **application** applies a repo's latest revision to an environment's targets. It is
asked for by a person (REST, the web app) or by the Orchestrator
(`manage_work action=apply_runbook`, items `{project, repo, id: environment}`), never
approved by the Orchestrator.

| State | Meaning |
|---|---|
| `proving` | waiting for the proofs of its targets' OS images |
| `planning` | it has tofu steps and waits for a person: its targets plan first ([OpenTofu steps](#opentofu-steps)) |
| `awaiting_approval` | a card in Decisions waits for a person |
| `queued` | its targets wait to be placed (offline, busy, held) |
| `applying` | a target got `runbook.apply` |
| `succeeded` | every target ran every step that is for it |
| `failed` | a proof failed, or a step failed on a target (the steps after it did not run there) |
| `canceled` | denied |

It waits for a person (its **reasons**) when:

- `privileged`: it has steps that run as root and no **grant** of the environment covers
  its digest;
- `environment`: the environment requires approval (production by default, as for
  deploys) and no grant covers its digest;
- `unproven`: a proof was unavailable.

Non-privileged runbooks therefore apply on staging with no one asked; on production they
follow the environment's approval policy, like deploys. **Approving** records a **grant**:
that environment may run that repo's runbook of **exactly that digest** (its file and
every script's digest are listed in it) with no new approval. Any changed byte is a new
digest: a new proof and a new approval. A grant is per environment: staging's does not
cover production. Asking again while an application of the same digest is live in the
environment returns it.

**The approval card** (`GET /api/runbook-applications/{id}/card`) shows the repo and
commit, the environment and its targets, the reasons, every proof with both passes, a
warning when unproven, and the files: on a **first apply** in the environment every file
whole; otherwise each file against the revision last applied there with success:
**added** (whole), **changed** (a unified diff), **removed**, or unchanged. Scripts a
privileged step runs are marked. A runbook with tofu steps also shows each target's plan
pass (`plans`: every step's outcome, each tofu plan).

**Approving is a person's only.** Every runbook route is a `hubapi.Person` route, so MCP
credentials never reach approve or deny (they get 403; `TestRunbookApprovalRefusesMCPCredentials`),
and no MCP action approves.

**Placement.** Each target is placed on its machine as work of class **`deploy`**, like a
deploy's target: environment targets already allow it (a production target is a serving
machine, which takes only deploy work), and applying a runbook is the same trust as
applying a release: hub-decided, reviewed content, syred-applied. A new `runbook` class
would add policy vocabulary and a setting on every serving machine for no different
decision. One application applies in an environment at a time; a target holds a slot
while it runs. A failed target cancels the targets not yet started. Runbooks do not roll
back: a step that failed leaves the host as the steps before it made it, which their
checks describe.

## On the machine

syred's side is `internal/worker/runbook` (registered with the daemon's handler
registry). For an application it admits the work like a deploy (directives, the policy for
class `deploy`; Linux only, like deploy targets), then:

1. checks every script it got matches its digest, else runs nothing;
2. reads the host (GOOS, GOARCH, `/etc/os-release`) and marks the steps not for it
   skipped;
3. when a step to run is privileged, checks `sudo -n true` **before any step**: syred
   never stores or asks for a password, and a host where sudo would ask fails with what to
   add (`<user> ALL=(ALL) NOPASSWD: ALL` in `/etc/sudoers.d/syre-<user>`, or a narrower
   rule naming what the scripts run). `internal/elevate` is Windows' UAC relaunch, which
   needs a person at the desktop, so it has no part here;
4. writes the scripts into a fresh directory under `<state>/runbooks/` (0700, scripts
   0700), removed after;
5. runs each step: check; apply when the check failed (privileged ones as
   `sudo -n -- /usr/bin/env SYRE_…=… /bin/sh <script>`), in its own process group, killed
   at its timeout; check again. The first failure stops the run.

Every step is reported as it moves (`runbook.step`) and the result lists them all
(`runbook.result`), each with its outcome (`pending`, `running`, `satisfied`, `applied`,
`failed`, `skipped`, and `planned` in a plan pass), a tofu step's plan, a note saying why it was skipped or failed, the script's exit, its
duration and the end of its output (4 KiB, redacted with `internal/worker/redact`). A proof
(`runbook.prove`) runs the same loop through a guest (`runbook.Guest`) and answers
`runbook.proof`.

## Protocol

| Message | Direction | Payload |
|---|---|---|
| `runbook.apply` | hub → syred | application id/sid, project, repo, commit, digest, steps (name, kind, check, apply, privileged, timeout, requires; a tofu step's dir, vars, backend, secret set and its values), scripts and module files (path, digest, content), `plan` for a plan pass |
| `runbook.step` | syred → hub, spooled (task event) | application id, one step's report |
| `runbook.result` | syred → hub, spooled (final status) | application id, outcome `succeeded` or `failed`, error, every step |
| `runbook.prove` | hub → syred | proof id/sid, image, arch, digest, steps, scripts |
| `runbook.proof` | syred → hub, spooled (final status) | proof id, state (`passed`, `failed`, `error`, `unavailable`), backend, error, refused, both passes' steps |

`worker.hello` lists what syred still runs (`active.runbook`, `active.runbook_proof`); once
a machine caught up, an application or proof it neither runs nor reported is lost
(syred restarted) and fails.

## The hub

The runbook domain ([modules.md](modules.md)): `internal/runbook` (the Service, its
consumer interfaces `Projects`, `Environments` (the deploy domain's environments),
`Machines` (OS facts and provers), `Updates`), `runbooksql` (tables `runbook_revisions`,
`runbook_proofs`, `runbook_applications`, `runbook_targets`, `runbook_grants` in its own
schema file `runbook.sql`; Settings → Storage line "Runbooks"), `runbookhttp`. Events:
`runbook.approval_requested` and `runbook.application_finished` (no subscribers yet);
subscribers: `runbook.record-revision` (pipeline.RunFinished),
`runbook.forget-deleted-repo`, `runbook.forget-deleted-project`. Browsers get
`fleet.update` kind `runbook` with `{application}`, `{proof}` or `{revision}`. Sids: `ap…`
applications, `gp…` proofs.

| REST route (a person's) | |
|---|---|
| `GET /api/projects/{id}/runbooks` | each repo's latest revision (scripts without content), the proofs of its digest, each environment's latest application |
| `POST /api/projects/{id}/runbooks/{repo}/apply` `{environment}` | ask for the repo's latest runbook in an environment |
| `GET /api/runbook-applications?project=&environment=&state=&limit=` | applications, newest first |
| `GET /api/runbook-applications/{id}` | one application: targets with their steps, proofs |
| `GET /api/runbook-applications/{id}/card` | its approval card |
| `POST /api/runbook-applications/{id}/approve`, `…/deny` `{note?}` | decide one awaiting approval |
| `GET /api/runbook-proofs/{id}` | one proof with both passes |

**The Orchestrator** reads runbooks with `inspect kind=runbook` (a project: one line per
runbook with its proofs and each environment's latest application; an application `ap…`:
its proofs and each target's steps; both well inside the 250-token digest budget) and asks
for one with `manage_work action=apply_runbook`. The MCP schema stays within its budget
(2,498 of 2,500 tokens after this phase).

**The web app** (`web/src/features/runbook`): Ship lists each project's runbooks (repo at
the revision's commit, its steps, a privileged badge, a problem that keeps it from being
applied, its proofs: an unavailable proof says it was not proven), and for each environment
the latest application with every machine's steps as chips (satisfied, applied, failed,
skipped, would change; a step's note on hover and its output's tail behind a click) and
Apply. An application awaiting approval is a Decisions card (`ap:<id>`; the desktop dialog
and the phone's full-screen sheet): the reasons in words, a warning when it is unproven,
each proof with both passes, each target's plan with a tofu step's redacted plan colored by
what it creates, changes or destroys, the grant approving gives (this environment, this
repo, this digest), and the files: every one whole on a first apply, else the unified diff
against the version last applied (unchanged files collapsed, scripts a privileged step runs
badged). `/ap…` opens Ship on the application. Live through `fleet.update` kind `runbook`.

## Deliberately not done

- Runbook variables and secrets for script steps: a script carries no secret (secret sets
  are the hub's, sent at deploy time, and to tofu steps); per-host values (a domain name)
  live in the repo's scripts.
- A tofu step's plan as drift (maintenance skips tofu steps); a shared provider plugin
  cache between applications; tofu workspaces (one module, one state, as the backend
  says).
- Rollback of a runbook; runbooks are idempotent and re-applied, not undone.
- Retention: revisions, proofs and applications are small and kept; a deleted repo or
  project takes its rows. Grants of a deleted environment stay (they cover nothing).
- A pulse trigger for an application awaiting approval.
- Targets other than Linux; Docker guests without systemd; Apple container, Lima and
  OrbStack guests.
