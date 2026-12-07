# Alert sources (design)

Status: built (F8 part b). The hub polls the alerting systems a team already runs
(Prometheus Alertmanager, Datadog, Grafana) and turns the alerts that fire for a
project's services into incidents, exactly as a failing check of a deployed service
becomes one ([factory.md](factory.md#checks-and-incidents)). A domain as
[modules.md](modules.md) describes: `internal/alert` (the Service, the three sources),
`internal/alert/alertsql` (its schema file `alert.sql`), `internal/alert/alerthttp`
(REST). Linked from [factory.md](factory.md).

## Why polling, and why the incident path

- **Outbound polling only** (plan decision 6). Alertmanager, Datadog and Grafana can all
  call a webhook, but that needs a public endpoint on the hub, which Syre does not add. Each
  configured source is asked every interval what fires now. The cost is latency (one
  interval, 60 s by default, 15 s at least) and one request per interval per source.
- **One incident path.** An alert that fires for a service is a check of kind `alert`
  (`protocol.CheckAlert`) whose signature is the alert's labels. From then on nothing is
  new: the same fingerprint (project, environment, service, kind, signature), the same
  dedupe, the watch window's rollback of a fresh deploy, one bug issue per incident, the
  project's cap on open incident issues, the loop guard, the pulse triggers, retention.
  The alert domain only decides *which* alerts belong to which service and *when* one
  started or stopped; it calls the incident domain through its consumer interface
  `alert.Incidents` (`ReportAlert`, satisfied by `incident.Service`).

## A source

A source belongs to a project, optionally to one of its environments:

| Field | |
|---|---|
| `kind` | `alertmanager`, `datadog` or `grafana` (`alert.SourceKind`) |
| `url` | Alertmanager's base URL (`http://alertmanager:9093`), Datadog's API site (`https://api.datadoghq.com`, `https://api.datadoghq.eu`, …), Grafana's base URL |
| credentials | Alertmanager: none, or a user name and password (Basic), or a token (Bearer, for one behind a proxy); Datadog: an API key and an application key; Grafana: a service account token. Sealed with the hub's secret key, bound to the source's id (`secrets.AlertSource`); never in a REST answer, a log line, a pulse or an MCP payload |
| `interval` | how often it is polled (`"60s"` by default, 15 s to 1 h) |
| `environment` | the environment its alerts are in unless a route says otherwise |
| `routes` | label matchers that map an alert to an environment and a service (below) |
| `enabled` | a disabled source is not polled, and what it had firing is reported stopped |

**What each source reads.**

| Kind | Request | An alert is | Its key | Its labels |
|---|---|---|---|---|
| Alertmanager | `GET /api/v2/alerts?active=true&silenced=false&inhibited=false&unprocessed=false` | each alert with `status.state` `active` | Alertmanager's `fingerprint` | its labels |
| Datadog | `GET /api/v1/monitor?group_states=alert&page=N&page_size=1000` (headers `DD-API-KEY`, `DD-APPLICATION-KEY`) | each group of a monitor whose status is `Alert` (a monitor in Alert with no groups: the monitor) | monitor id and group | the monitor's tags and the group's scope as `name:value` labels, `alertname` = the monitor's name, `monitor_id` |
| Grafana | `GET /api/prometheus/grafana/api/v1/alerts` (Bearer token) | each Grafana-managed alert whose state is `Alerting` (pending, normal, no data and error are not) | a hash of its labels | its labels |

The incident's detail is the alert's name, its summary (Alertmanager's `summary` or
`description` annotation, a Datadog monitor's message's first line, Grafana's `summary`)
and a link (the generator URL, the monitor, the alert rule). Grafana's own Alertmanager
(`/api/alertmanager/grafana/api/v2/alerts`) has Alertmanager's format, so a Grafana that
routes through it can also be read as kind `alertmanager`.

## Routes: from an alert to a service

A route is a list of matchers (`label`, `op` one of `=`, `!=`, `=~`, `!~`, `value`;
Prometheus's operators, regular expressions anchored), an `environment` (a name of one of
the project's environments; empty: the source's), and the service: `service` by name, or
`service_label`, the label that holds it (default `service`). The **first** route whose
matchers all hold maps the alert. An alert no route maps, or that maps to no environment
or an empty service, is **unmapped**: counted on the source (`unmapped`), reported
nowhere. A source with no routes has one that takes every alert, its service from its
`service` label, in the source's environment.

```json
{"routes": [
  {"match": [{"label": "alertname", "op": "=", "value": "DiskFilling"}], "service": "db"},
  {"match": [{"label": "severity", "op": "=~", "value": "page|critical"}], "environment": "production"}
]}
```

The service is a name, not checked against the release: an alert about a service the
deploy file names binds its issue to that service's repo (from the environment's current
release), any other files the issue unbound, as an incident with no repo does.

## Only changes are reported

The domain keeps, per source, what it reported firing (`alert_firing`: the alert's key,
where it was mapped, its labels, the incident it reported to). Each poll compares:

- an alert that fires and was not firing (or now maps elsewhere) is reported **failing**
  once (`incident.ReportAlert`), then recorded. A report that fails (the database was
  busy) is not recorded, so the next poll reports it again;
- an alert that was firing and is gone (stopped, silenced, resolved, or now unmapped) is
  reported **ok** once and forgotten;
- an alert that still fires is not reported again: an incident's count is the times its
  alert started firing, not polls.

A restarted hub reads the same table, so it reports nothing twice. Disabling or deleting a
source reports everything it had firing ok.

**Resolving: the incident rule, not the source's word.** An alert that stops firing is an
`ok` report; the incident turns green and **resolves after `resolve_after` of the
source's intervals** (`[incidents] resolve_after`, 3 by default: three minutes at the
default interval), like a check. Decided this way rather than resolving at once when the
source says resolved because a polled source cannot tell "resolved" from "flapped for a
moment" or "silenced", an alert that flaps would otherwise open, resolve and reopen its
incident (and comment on its issue) at the alerting system's rhythm, and the timing is
then the same for every kind of incident. A person resolves one at once from the Ship
view (`POST /api/incidents/{id}/resolve`).

**Errors back off.** A source that cannot be reached, answers an error, or refuses its
credentials changes nothing that fires (an unreachable Alertmanager must not resolve
every incident); its `last_error` says why, `failures` counts the failures in a row, and
it is left alone until `backoff_until`: its interval doubled per failure, at most 30
minutes. A rate limit (`429`, Datadog's `X-RateLimit-*` headers, `Retry-After`) waits
until the API says (`internal/ratelimit`, the same transport the forge and tracker
clients use). The next poll that works clears it.

## What the incident shows

Kind `alert`, the source's id as its reporter (`incident_machines.machine_id` is
`alert:<source sid>`, named "alert source al…" in the incident's detail), the alert's
labels as its signature (`alertname="HighErrorRate" env="production" service="api"
severity="page"`, names sorted with `alertname` first), the alert's detail, the source's
interval as its interval, and the environment's current release as its release. Its issue
is titled `Incident: api alert HighErrorRate in production`. The pulse trigger and
`inspect kind=incident` show it like any incident (`api alert in production`).

## REST (a person's)

| Route | |
|---|---|
| `GET /api/alert-sources?project=` | `{sources: AlertSource[]}` |
| `POST /api/alert-sources` | make one: `{project, name, kind, url, environment?, interval?, routes?, enabled?, username?, password?, token?, api_key?, app_key?}` → 201 `AlertSource` |
| `GET /api/alert-sources/{id}` | `{source: AlertSource, firing: Firing[]}` |
| `PATCH /api/alert-sources/{id}` | change it (the same fields, each optional; secrets left out are kept; `clear_credentials: true` forgets them) |
| `DELETE /api/alert-sources/{id}` | delete it (what it had firing is reported stopped) |
| `POST /api/alert-sources/{id}/poll` | poll it now → `{source, firing}`, or 502 `{error, source}` |

`{id}` is an id or sid (`al…`). Unknown members of a body are refused (a misspelt key
would otherwise drop a credential silently). MCP credentials get 403: what files issues
and with what credentials is a person's to decide. Browsers get `fleet.update` of kind
`alert_source` on every change (the frame carries the source, never its credentials).
There is no MCP surface (the Orchestrator sees alerts as incidents).

The web app (`web/src/features/alert`): Projects and repos → a project's **Alerts** lists its
sources with their status line (last poll, failures, backoff, what fires and what is
unmapped), Poll now, and what fires with its labels as chips and a link to its incident; the
form takes the kind, URL, environment, interval, routes (matchers to an environment and a
service) and the kind's credentials, which are write-only: a stored one shows as "stored"
and an empty field keeps it. Ship lists each project's sources with their status.

`AlertSource`: `id, sid, project_id, environment_id, name, kind, url, username, has_secret,
interval_ms, routes, enabled, last_poll_at, last_ok_at, last_error, firing, unmapped,
failures, backoff_until, created_by, created_at, updated_at`. `Firing`: `source_id, key,
environment_id, service, labels, detail, incident_id, since, last_seen`.

## Deliberately not done

- No webhooks (decision 6). No PagerDuty, Opsgenie, New Relic or CloudWatch (on demand,
  through the same `Source` interface).
- No acknowledgement or silencing back to the source: Syre reads alerts, never writes them.
- Datadog: at most 20 pages of 1,000 monitors per poll; Datadog's monitor search and
  SLO alerts are not read.
- Severity is not mapped to issue priority: every incident issue is P1, as for checks.
