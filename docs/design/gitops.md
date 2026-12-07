# GitOps environments: a release is a commit to a manifests repo (design)

Status: built (F8 part c). Linked from [factory.md](factory.md) ("Deploys"). Kubernetes
stays a handoff (plan section 4, item 6): Syre has no cluster client. A gitops
environment's deploy commits the release's image digests into the manifests repo that
Argo CD or Flux applies to a cluster.

## The apply seam

An environment has a **deployer**: `syred` (its target machines' syred applies a release,
[the applier](factory.md#the-applier)) or `gitops`. Both sit behind one interface of the
deploy domain, `deploy.Applier` (`internal/deploy/gitops.go`), with two real
implementations (decision 2):

| | `syredApplier` | `gitOpsApplier` |
|---|---|---|
| `Targets(e)`: the machines a deploy is queued with | the environment's targets | none |
| `Refusal(rel)`: a release it cannot apply | image services | binary, compose and static services |
| `Queued(ctx, d, e)`: a deploy just queued (no approval needed, or approved) | the scheduler places each target (`deploy.apply` over the link) | the gitops runner commits it |

Everything else is the domain's, whatever the deployer: releases, approval in Decisions
(production by default), superseding, promotion to the next environment, `manage_work
action=promote|rollback`, an incident's rollback, decision timing, retention. A release a
deployer refuses fails before anyone is asked to approve it, with the reason.

## The deploy file's image services

A gitops environment pins images, so the deploy file names them:

```toml
# .syre/deploy.toml
[service.shop]
kind = "image"                 # an image a gitops environment's manifests run
image = "shop"                 # an [[image]] of the pipeline, or an external image
                               # pinned by digest: "ghcr.io/acme/shop@sha256:…"
```

An image service has no artifact, run, compose file, health check, log matcher or secret
set: the cluster runs and watches it. The release pins its image like a compose service's
(`protocol.DeployImage`: the pipeline image a passed run of the commit built, or the
external reference), so the blob collector keeps a live release's pipeline image, and the
image's digest is its `Pin` (what "changed" means on the approval card). syred refuses an
image service; a gitops environment refuses every other kind.

## The environment

Settings → Environments (REST `POST /api/projects/{id}/environments`, `PATCH
/api/environments/{id}`):

```json
{"name": "production", "kind": "production", "deployer": "gitops",
 "gitops": {
   "repo": "manifests",                        // a repo of the project, or "url": "https://…"
   "branch": "main",
   "path": "k8s/prod",                         // where the edits' files are
   "edits": [
     {"rule": "kustomize", "service": "shop", "name": "shop", "repository": "ghcr.io/acme/shop"},
     {"rule": "yaml", "service": "shop", "file": "deployment.yaml",
      "key": "spec.template.spec.containers[name=shop].image", "repository": "ghcr.io/acme/shop"}
   ],
   "argocd": {"url": "https://argocd.acme.dev", "application": "shop-prod", "secret_set": "argocd"}
 }}
```

- **The manifests repo** is a repo of the project, hosted by Syre or with an external
  remote (`repo`: its id, sid or name), or any external git URL (`url`, http or https,
  with no credential in it). The branch must exist.
- A gitops environment takes **no target machine** (adding one is refused with why), so
  the rule that production takes only serving machines does not arise. The approval
  rules are the same as any environment's.
- Saved in the environment (`environments.deployer`, `environments.gitops_json`); the
  repo is resolved when saved.

## Edit rules

The smallest set that covers kustomize and plain Kubernetes manifests, deterministic and
changing nothing else (`internal/deploy/gitops`):

- **kustomize**: in a kustomization file (`file`, default `kustomization.yaml`), the
  `images:` entry whose `name` is `name` (default: the repository) gets `newName: <repository>`
  (when it differs from the name) and `digest: <digest>`; its `newTag` goes (the digest
  pins it); a missing entry, or `images:` list, is added. The file is written back as
  `kustomize edit set image` writes it, and only when it changed.
- **yaml**: one scalar of a YAML file found by a key path (keys joined by `.`, `[n]` for a
  list item, `[key=value]` for the list item whose key has that value) becomes
  `<repository>@<digest>`, in every document of the file that has the path (at least one
  must). It is replaced in place: the rest of the file, comments, quoting and other
  documents stay byte for byte. Block scalars are refused.

`repository` is where the cluster pulls the image. An external image defaults to its own
repository; a pipeline image needs one: the hub's registry's address
(`syre.acme.dev/shop/shop`), or an external repository the hub pushes it to
([registry.md](registry.md#external-registries): the push copies the manifest, so the
digest is the same there). Templates are not a rule: a manifest generated from a template
is the generator's business, and Helm values are a yaml rule on the values file.

## The commit

The hub's gitops runner (`deploy.Service.RunGitOps`, a background loop kicked when a
gitops deploy is queued, and every 10 s) applies one deploy per environment at a time,
oldest first:

1. `queued` → `applying`, recording the environment's current release as the deploy's
   previous release.
2. Clone the branch into `<hub data dir>/gitops/` (removed after); apply the edits under
   `path`; commit as `Syre <syre@syre.invalid>` with the message below; push, a
   fast-forward only.
   - A repo Syre hosts is cloned from its bare repository and pushed through the git host
     (`githost.Service.Clone`, `PushFrom`): under the repo's lock, recorded and published
     like any push (`RefsUpdated`: the manifests repo's own pipeline runs, if it has one).
   - An external repo is read and written over HTTPS with the forge token the hub stores
     for its host, as an `Authorization` header in git's environment (as ref polling reads
     remotes), never on git's command line or in a URL; without one, the hub machine's own
     git credential helpers.
   - A push the branch refused because it moved on is redone on a fresh clone (three
     tries). A commit already on the branch whose message carries the deploy's trailer
     (`Syre-Deploy: dp…`, among the last 50) is taken as made: a hub that stopped after
     pushing does not commit twice.
   - Edits that change nothing (the manifests pin the release already) push nothing; the
     deploy is applied at the branch's head.
   - A clone or push that fails is tried again (30 s, 60 s, … five times), then the deploy
     fails; an edit that cannot be made (a file or key path that is not there) fails it at
     once. Either way the manifests repo is unchanged.
3. Without Argo CD the deploy has **succeeded once the commit is pushed** (Flux: the
   commit is the handoff; Flux has no API Syre can read without a cluster client).
4. With Argo CD it moves to `health_check` and asks Argo CD's API (`GET
   /api/v1/applications/{name}`, bearer `ARGOCD_AUTH_TOKEN` from the environment's secret
   set `argocd.secret_set`; `?refresh=normal` until Argo CD has seen the commit). Synced at
   the commit and `Healthy`: **succeeded**. `Degraded` at the commit, or not synced and
   healthy at it within `timeout_ms` (default 10 minutes): **rolled back**, by a commit
   that writes the previous release's digests (the files as they were before the commit,
   when there was no previous release), carrying `Syre-Rollback: dp…`. A rollback commit
   that cannot be made fails the deploy saying the manifests still pin the release.

The commit message:

```
Deploy release rlq3x9k of Shop to production

Deploy dp7mz2a (release), asked for by syre.
Approved by alice.

Commits:
  app 3f2c…e1 (pipeline run pl8k2…)

Images:
  ghcr.io/acme/shop@sha256:…

Syre-Deploy: dp7mz2a
Syre-Release: rlq3x9k
```

**Rollback asked for** (`POST /api/environments/{id}/rollback`, `manage_work
action=rollback`, an incident in the watch window) is a deploy of the release the
environment ran before, so it commits that release's digests, approved like any deploy
(an incident's rollback needs none).

What the deploy did is on it (`Deploy.GitOps`, `deploys.gitops_json`): the commit, the
files it changed, whether the manifests already pinned the release, the failed attempts,
Argo CD's last answer (sync, revision, health, message) and the rollback commit. `inspect
kind=deploy` shows a gitops environment as `on gitops <repo>@<branch>` and a deploy's
`gitops: commit <sha>; argo Synced Healthy at <sha>`.

## The web app

Settings → Environments makes an environment that deploys through gitops (a deployer
switch, then the manifests repo: a repo of the project or a URL, its branch and directory,
the edits, and optionally Argo CD with the secret set holding `ARGOCD_AUTH_TOKEN`), hides the
machines of a gitops environment, and shows it as `gitops → repo@branch`. Ship shows the
same line on the environment, and a gitops deploy's commit (linked to the forge for a repo
with an external remote; a repo Syre hosts has no web page), its files, unchanged, failed
tries, Argo CD's sync and health, and the rollback commit.

## Tests

`internal/deploy/gitops` (the rules: in-place yaml edits that keep comments and quoting,
index and selector paths, refusals; kustomize set, add, drop `newTag`, no-op; Argo CD's
client and verdicts); `internal/deploy` `TestGitOpsDeploys` (a real bare repo as the
manifests repo, a fake Argo CD reading its branch: a push that meets a moved branch,
approval, the commit's content and message, a degraded release rolled back by commit, a
rollback asked for) and `TestDeployersRefuseOtherKinds`; the controller's
`TestGitOpsDeployEndToEnd` (a hosted manifests repo pushed by a person over smart HTTP;
two releases and a rollback, each approved over REST; the commit's files and message read
back by a clone; the push recorded by the git host).

## Deliberately not done

- No cluster client, no `kubectl`, no Flux API: Flux environments end at the push.
- No Helm or template rule, no rule for a whole directory: one file, one scalar or one
  kustomize entry per edit.
- No binary artifacts in manifests (an artifact's digest has nowhere standard to go).
- No pull request mode: the commit goes to the branch Argo CD or Flux follows; branch
  protection that requires a pull request refuses the push and the deploy fails saying so.
