# The OCI registry and Syre's OCI client (design)

Status: built (F6): the hub's registry at `/v2/`, Syre's own OCI client, blob garbage
collection by mark and sweep, and the images pipeline runs build pushed into it
([Pipeline pushes](#pipeline-pushes)), which `kind = "compose"` services deploy by digest
(factory.md, "Images" and "Compose services"). F8 part b adds [external
registries](#external-registries): GHCR, Docker Hub, ECR and GAR credentials, the hub
pushing pipeline images there, and compose services running external images pinned by
digest. Linked from [factory.md](factory.md); a domain as [modules.md](modules.md)
describes.

The hub hosts container images itself, so a project needs no external registry (plan
decision 7: the OCI registry is the hub's own implementation over one blob store).
Every layer, config and manifest is a blob in the hub's blob store, the same store that
keeps pipeline artifacts and mirror bundles; the registry keeps its own record of
repositories, tags and manifests beside it. There is one OCI client in Syre (plan
section 4 item 3), used by syred to push and pull images and by the hub and its targets
to reach GHCR, Docker Hub, ECR and GAR.

## Repositories and their names

A repository is named **`<project>/<path>`**: the first component is a Syre project,
the rest any path the OCI Distribution spec allows (`factory/api`,
`factory/tools/builder`). Pushing to a repository of an existing project creates it;
pushing to a project that does not exist is `NAME_UNKNOWN`. A name with one component
(no project) is `NAME_INVALID`.

The project component is the project's **key**: its name in lower case, every run of
characters other than letters and digits made one `-` ("My App" → `my-app`), or the
project's **sid** (`p7qk3m`) when that key is empty, not a valid component, or shared with
another project. The sid always works too. Repositories are recorded by project id and
path, so renaming a project changes its images' names (like a hosted repo's URL) and
never moves what is stored. Deleting a project forgets its repositories (subscriber
`registry.forget-deleted-project`); their blobs go with the next collection.

`GET /v2/_catalog` lists every repository, `GET /v2/<name>/tags/list` a repository's
tags, both sorted, with the spec's `n`/`last` pagination and a `Link: <…>; rel="next"`
header when a page follows.

## The API

The OCI Distribution Specification v1.1, at `/v2/` on the hub's own listener
(`internal/registry/registryhttp`). Every response carries
`Docker-Distribution-API-Version: registry/2.0`; every error is the spec's body,
`{"errors":[{"code":"…","message":"…","detail":null}]}`, with the spec's codes.

| Request | |
|---|---|
| `GET /v2/` | the version check (200 `{}` once signed in) |
| `HEAD`/`GET /v2/<name>/blobs/<digest>` | a blob the repository holds (ranges, `Docker-Content-Digest`, `ETag`) |
| `DELETE /v2/<name>/blobs/<digest>` | the repository stops holding it (202); its bytes go when nothing names them |
| `POST /v2/<name>/blobs/uploads/` | a new upload (202, `Location`, `Range`, `Docker-Upload-UUID`); `?digest=` with the body: the whole blob in one request (201); `?mount=<digest>&from=<repo>`: a cross-repository mount (201), or a new upload when `from` does not hold it |
| `PATCH <upload>` | a chunk, streamed or with `Content-Range: <start>-<end>` (202); a chunk that does not start where the upload is: 416 |
| `PUT <upload>?digest=` | the last bytes (optional) and the digest: checked, moved into the blob store (201) |
| `GET`/`DELETE <upload>` | where it is (204 with `Range`), cancel (204) |
| `HEAD`/`GET /v2/<name>/manifests/<tag or digest>` | a manifest with its own media type and `Docker-Content-Digest` |
| `PUT /v2/<name>/manifests/<tag or digest>` | store a manifest (201, `Location`, `Docker-Content-Digest`, `OCI-Subject` when it has a subject) |
| `DELETE /v2/<name>/manifests/<tag>` | delete the tag (202; the manifest stays) |
| `DELETE /v2/<name>/manifests/<digest>` | delete the manifest and every tag of it (202) |
| `GET /v2/<name>/tags/list`, `GET /v2/_catalog` | listings, `n`/`last` |
| `GET /v2/<name>/referrers/<digest>[?artifactType=]` | an image index of the manifests whose subject is the digest (`OCI-Filters-Applied: artifactType` when filtered; an empty index for none) |

**Manifests.** The OCI image manifest and image index, and Docker's v2 schema 2
manifest and manifest list, are accepted (the request's `Content-Type`, which must agree
with the body's own `mediaType`); at most 4 MiB. A manifest is checked before it is
stored: every blob it names (config, layers; not a non-distributable or foreign layer)
must be held by the repository and still be in the blob store, and every manifest an
index lists must be in the repository (`MANIFEST_BLOB_UNKNOWN` otherwise: push those
first). Its subject need not exist (a signature may come before what it signs). A
manifest's bytes are a blob; its row records its media type, size, artifact type (its
`artifactType`, else its config's media type), subject and annotations, which is what
the referrers API lists, and what it names (`registry_manifest_refs`, for garbage
collection). Digests are SHA-256 only (`DIGEST_INVALID` otherwise).

**Uploads.** An upload's bytes are a file in `<blobs dir>/uploads` (the blob store reads
only its `sha256/` directory), named by the upload's UUID; its row
(`registry_uploads`) is its session. One upload's requests are taken one at a time. A
chunk that fails part way is cut back, so an upload only ever holds whole chunks; a
client resumes from the `Range` a `GET` of the upload reports. The closing `PUT` streams
the file into `blob.Store.Put`, which hashes and checks it; a digest that does not match
drops the upload. An upload with no request for **a day** (`registry.UploadExpiry`) is
dropped (on its next request, and by the retention step). A blob larger than `[blobs]
max_size_mb` is refused (413 `SIZE_INVALID`).

**Mounts.** `?mount=&from=` links a blob another repository holds into this one with no
bytes moving (the blob store has one copy). There is no automatic mount: a mount without
`from` starts an upload, as the spec allows.

**Tables** (`internal/registry/registrysql/schema.sql`, its own schema file, Settings →
Storage line "Registry"): `registry_repos` (id, project id, path), `registry_blobs` (the
blobs a repository holds: uploaded, mounted; with when it was linked),
`registry_manifests`, `registry_manifest_refs`, `registry_tags`, `registry_uploads`. No
foreign key or join leaves the file; projects are named by id.

## Pipeline pushes

A pipeline's `[[image]]` reaches the registry without `/v2/` (factory.md, "Images"). The
machine that built it uploads every blob (config, layers, manifest) to the hub's blob
store over its link, like an artifact (`blob.put`, scoped to the running run): the hub's
own machine and machines it attaches to over SSH may have no route to the hub's HTTP port
and hold no machine credential, and the link is the one path every machine has, so no
machine needs a registry credential, a route to `/v2/` or HTTPS. When the run's result
arrives, the pipeline domain asks the registry (`registry.Service.PushImage`, through its
consumer interface `pipeline.Registry`) to record each image:

- the repository `<project key>/<name>` is made (or found) for the run's project;
- every blob the root manifest reaches must be in the blob store (`BLOB_UNKNOWN`
  otherwise), is kept from the collector (`Keep`) and linked to the repository;
- every manifest, children before their index, is stored exactly as a `PUT` stores one
  (`MANIFEST_BLOB_UNKNOWN`, `MANIFEST_INVALID` the same), the root **tagged with the
  commit** (its 40 hex characters);
- it answers the reference (`<project key>/<name>:<commit>`), the size of everything and
  every digest reached, which the pipeline domain records with the run's end
  (`pipeline_images`) and the deploy domain pins in a release.

A refusal ends the run in `error`. Recording an image again (a run's result redelivered,
the same commit built twice) is harmless: a tag moves to the newest image of its commit.

The image is then like any pushed one: it pulls over `/v2/` (`docker pull
<hub>/<project key>/<name>:<commit>` from outside with HTTPS, Syre's client inside), shows
in Projects and repos → Images, and a person may delete its tag. When pipeline retention
drops the run's image row (its repo's last N passed runs are kept, and any image a live
release pins), it deletes the tag too, **only while the tag still names that image**
(`registry.Service.UntagImage`); the registry forgets the untagged manifest a day later. A
release that still runs the image keeps every blob of it through the collector: the deploy
domain's Referrer names the manifest, the config and every layer, so a target can always
pull what it runs (over its link, from the blob store; the registry's records are not
needed for that).

## Who may pull, push and delete

The registry authenticates exactly as git over smart HTTP does (githost.md, "Who may
read and write"): **HTTP Basic, the password being a token the hub knows** (the user
name is ignored), or a bearer token. The hub's `tokenAuth` (`hubapi.Authenticator`,
shared with `githosthttp`) turns it into a `hubapi.Principal`; `registry.Authorize`
decides:

| Credential | Principal | Pull | Push, delete |
|---|---|---|---|
| A person's device credential (`syre login`), the recovery key, a trusted Tailscale identity; anyone with `--no-auth` | person | yes | yes |
| A machine credential (`smc_…`) | machine | yes | yes |
| An MCP credential | mcp | yes | **no** (403 `DENIED`): the Orchestrator's credential is not a way to ship an image around Review |

No credential, a wrong one, a revoked one: 401 `UNAUTHORIZED` with
`WWW-Authenticate: Basic realm="Syre"`, so `docker login` and `podman login` ask for a
user name and password (any user name, a Syre token as the password). There is no token
service: Docker's and podman's clients send Basic on every request to a registry that
asks for it. A browser session never signs in, and a request a browser sends from
another site (an `Origin` that is not the hub, `Sec-Fetch-Site: cross-site`) is refused,
so a page cannot use credentials a browser remembers for the hub. As with hosted repos
there are no per-project grants: every authenticated principal may pull every
repository.

```
docker login hub.example:8420           # user: anything; password: a Syre token
docker push hub.example:8420/factory/api:v1
```

**HTTPS.** Docker and podman refuse a registry over plain HTTP unless it is on the
machine itself (`localhost`) or listed as insecure (`--tls-verify=false`, Docker's
`insecure-registries`). So `docker pull` from outside the fleet works when the hub has
HTTPS: behind Tailscale Serve or a reverse proxy, with `public_url` set. Inside the
fleet it does not matter: syred pushes and pulls with Syre's own client, which speaks to
the hub on the scheme of the hub's URL (plan F6).

## Garbage collection

The blob store has **one deletion path**, the blob domain's collector
(`blob.Service.Collect`), a mark and sweep run as the last step of every compaction pass
(hourly, and Compact now):

1. **Mark.** Every domain names what it still needs through a `blob.Referrer`, with
   no domain imported by the collector: the pipeline domain its artifact rows; through
   `blob.Pins` (the composition root's list), the deploy domain the digests live
   releases pin, the git host the bundles of pending mirror syncs, and the registry
   every digest it still records (its manifests, what they name, the blobs its
   repositories hold). A Referrer that fails stops the run: nothing is deleted.
2. **Sweep.** Every blob not marked, older than **a day** (`blob.Grace`) and not kept
   within it is deleted.

**Keep** is how a domain closes the race between marking and naming: before it tells a
client a blob is there (a registry `HEAD`, a mount, a manifest naming a layer) or a
machine that its upload landed, it calls `blob.Service.Keep(digest)`, then checks the
blob. The collector's check and delete of one blob happen under the same lock, so a
Keep either comes first (the blob stays for a day) or finds the blob gone (and the
client uploads it again).

**What the registry keeps** is decided in its retention step (`registry.Service.Compact`,
step `registry`, which runs just before the collector):

- a manifest is **live** when a tag names it, when a live index lists it, when its
  subject is live (a referrer of a live manifest: its signature, its SBOM), or when it was
  pushed within **a day** (`registry.Grace`: a push in progress, an index's images
  before the index, a manifest before its tag). Other manifests are forgotten (with their
  tags and refs);
- a blob a repository holds is kept while one of its manifests names it, or for a day
  after it was linked (an upload before its manifest); a client asking about an old link
  (`HEAD`) renews it, since it is about to name it;
- uploads with no request for a day are dropped with their files (and stray files of
  the upload directory with no upload after a day); repositories with nothing in them
  for a day go.

So a tag moved to a new image frees the old one a day later; `docker push` of the same
tag every build keeps one image per tag. This replaced F2's sweep ("unreferenced blobs a
day old"), which was the same path with fewer marks.

**Settings → Storage** shows the registry's size (repositories, tags, manifests, the
bytes of every distinct blob it names) and the collector's last run (when, digests in
use, blobs deleted, bytes freed; kept in memory: "none since the hub started" after a
restart). REST: `GET /api/storage` fields `registry` and `blob_gc`.

## The web app

Projects and repos → a project's **Images** opens its registry view
(`web/src/features/registry`): each repository with its tags, the digest and size
(the manifest and everything it names) each names, the `docker pull` command on the
browser's hub address, and a button that deletes a tag. REST (person routes,
`internal/registry/registryapi`): `GET /api/projects/{id}/registry` (`{project_id, key,
repositories: [{id, name, path, tags: [{name, digest, media_type, size, updated_at}]}]}`),
`DELETE /api/registry/repositories/{repo}/tags/{tag}`.

The same view's **Publish to** lists where the project's pipeline images are pushed (an
image and a repository), each target's recent pushes with their state and Retry on a failed
one, live through `fleet.update` kind `registry_push`. Settings → **Registries** lists the
outside registries with their credential's kind and public parts and sets a credential with
the kind's own form (GHCR, Docker Hub, ECR, GAR's JSON key from a file, or the hub's
environment); secrets are write-only ("stored"), and Check signs in now.

There is no MCP surface: no `inspect` kind or `manage_work` action (the MCP schema is at
2,492 of 2,500 tokens); images are a person's and a build's business.

## The client

`internal/oci` is Syre's one OCI client, with no container runtime binary and nothing of
the hub (syred links it). It speaks the Distribution API to any registry.

```go
type Credential struct{ Username, Password, Token string }
type CredentialSource interface {
	Credential(ctx context.Context, registry string) (Credential, bool, error) // false: anonymous
}
type Credentials map[string]Credential                // a fixed source: registry host → credential

type Client struct {
	HTTP        *http.Client                    // nil: http.DefaultClient
	Credentials CredentialSource                // nil: anonymous
	PlainHTTP   func(registry string) bool      // nil: loopback registries only
	ChunkSize   int64                           // 0: 8 MiB
	Parallel    int                             // 0: 4 blobs at once
	UserAgent   string
}

ref, _ := oci.ParseReference("hub.example:8420/factory/api:v1")  // registry host required

c.Push(ctx, src oci.Source, root oci.Descriptor, dst oci.Reference, oci.PushOptions{MountFrom: ""}) (oci.Descriptor, error)
c.Pull(ctx, src oci.Reference, dst oci.Target, oci.PullOptions{Platform: &oci.Platform{OS: "linux", Architecture: "amd64"}}) (oci.Descriptor, error)
c.Copy(ctx, src, dst oci.Reference) (oci.Descriptor, error)       // same registry: every blob mounted
c.Resolve / GetManifest / PutManifest / Delete / Tags / BlobExists / FetchBlob / PushBlob / Ping
```

- **Sources and targets.** `oci.Layout` is an OCI image layout directory (a `Source`
  and a `Target`: `CreateLayout`, `OpenLayout`, `Tag(desc, name)`); a layout kept
  between pulls skips what it holds. `oci.OpenArchive(path)` reads, in place, a tar a
  runtime saved: an **oci-archive** (`podman save --format oci-archive`, `buildah push
  oci-archive:`) or a **docker-archive** (`docker save`, `podman save --format
  docker-archive`; Docker 25+ writes an image layout inside, which is read; older ones
  get an OCI manifest made from `manifest.json`, uncompressed layers as they are). It
  must be uncompressed. `oci.Root(src, name)` picks the image to push (the only one,
  or the one named). `oci.WriteArchive(w, src, root, name)` writes an oci-archive that
  `podman load` reads.
- **Digests.** Every blob and manifest read is checked against its digest and size:
  what a pull writes to a `Target` is kept only once it matches; a manifest fetched by
  tag must match the registry's `Docker-Content-Digest`; a push hashes what it reads
  from the source before closing the upload.
- **Pushes** walk the image (children before their index), push blobs a few at a time
  (`HEAD` first: a blob the repository holds is skipped; mounted from `MountFrom` when
  given), then manifests, the root last under the tag. A blob up to `ChunkSize` goes in
  one `PUT`; a larger one in `PATCH` chunks, and a chunk that fails (a dropped
  connection, a 5xx, a 416) asks the registry where the upload is (`GET`) and goes on
  from there, a few times. A download that breaks resumes with `Range`.
- **Signing in.** On a 401 the client answers the challenge: Basic (it then signs
  every request to that registry) or Bearer, the Docker token protocol (`WWW-Authenticate:
  Bearer realm=…,service=…,scope=…`: it gets a token for the scope from the realm, with
  the credential, and keeps it per scope; an expired token is answered with the challenge
  again and a new one is fetched). The hub's registry and ECR take Basic; GHCR, Docker Hub
  and GAR take Bearer. A `CredentialSource` per host gives the credential
  ([External registries](#external-registries)); ECR and GAR mint theirs.
  `PullCredential(ref)` asks for the narrowest credential that pulls one image, to hand
  to another client: a token for that repository's pull scope where the registry hands
  tokens out, else the source's own Basic credential. Docker Hub's names (`docker.io`,
  `index.docker.io`) answer at `registry-1.docker.io` (`oci.APIHost`); references are
  still `docker.io/library/postgres`.

Errors: `oci.ErrNotFound` (a 404), `oci.ErrUnauthorized`, `oci.ErrDigestMismatch`,
`oci.ErrInvalidManifest`, `oci.ErrInvalidReference`, and `*oci.Error` with the status
and the registry's codes (`HasCode("DENIED")`).

## External registries

GHCR, Docker Hub, ECR and GAR speak the Distribution API and differ only in how a
credential is obtained, so there is no driver per registry: one client and
**`registry.Externals`**, the hub's `oci.CredentialSource` for every external host (built
in the composition root whether or not the hub has a blob store).

**Credentials** (`registry_credentials`, by host; kind from the host's name or given):

| Kind | Hosts | What is stored | How the registry credential is made |
|---|---|---|---|
| `ghcr` | `ghcr.io` | a GitHub token (optional) and user name | the stored token, else **the forge token store's token for github.com** (the same discovery as the forge: a pasted token, git's credential helper, `gh auth token`; it needs `read:packages`/`write:packages`). With neither, GHCR is read anonymously |
| `dockerhub` | `docker.io` | a user name and an access token | Basic to Docker Hub's token service (`auth.docker.io`), through the bearer challenge |
| `ecr` | `<account>.dkr.ecr.<region>.amazonaws.com` | an access key id, its secret and an optional session token, or `from_environment` (the hub's `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`) | ECR's `GetAuthorizationToken` (`POST https://api.ecr.<region>.amazonaws.com/`, `X-Amz-Target: AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken`), signed with Signature Version 4 by Syre's own signer (`internal/sigv4`, standard library only, checked against AWS's published test vectors): user `AWS`, a password valid 12 hours |
| `gar` | `<region>-docker.pkg.dev`, `gcr.io` | a service account's JSON key, or `from_environment` (the file `GOOGLE_APPLICATION_CREDENTIALS` names) | the OAuth 2.0 JWT bearer grant (RFC 7523): a JWT signed RS256 with the key (`iss` the account, `scope` cloud-platform, `aud` its `token_uri`), traded at the key's `token_uri` for an access token: user `oauth2accesstoken`, valid an hour |

The secrets (a token, a secret key, a JSON key) are one JSON value sealed with the hub's
secret key, bound to the host (`secrets.RegistryCredential`); no REST answer, log line or
error carries them (`oci.Credential` prints without them). A minted ECR or GAR password is
kept in memory until five minutes before it expires. Every use records the outcome on the
row (`last_error`, `last_used_at`). No AWS or Google SDK.

**Pushing pipeline images out.** A project names, per pipeline image, the external
repositories it is published to (`registry_push_targets`: image name → `ghcr.io/acme/api`).
After every **passed run on a repo's default branch**, the registry domain's subscriber to
`pipeline.RunFinished` (`registry.push-external-images`) queues a push of each image to
each target, **tagged with the commit** (`registry_pushes`, one per target and run, so a
redelivered event queues nothing); the push loop (`Externals.RunPushes`, one at a time)
sends the image from the hub's blob store with the client, signing in with the target
host's credential. A failure is tried again after a minute, doubling to an hour, eight
times, then left `failed` for a person to retry; a rate limit waits until it ends.

- **The hub pushes, not syred.** The hub holds the image (every blob is in its blob store
  once the run passed) and the credentials; the machine that built the image runs agents
  and gets no registry secret. Pushing from the build machine would mean sending it a
  long-lived token or key. The hub reaches out; it needs egress to the registry, nothing
  inbound.
- **Configured in the hub, not in `[[image]]`.** Where a project publishes, and with whose
  credential, spans its environments and is a person's decision like environments and
  approval policy (plan decision 5): an agent editing `.syre/pipeline.toml` cannot send an
  image to another registry or namespace the hub's credential can write to.
- An image whose run's row retention dropped before it was pushed (its blobs collected)
  fails its push; push again from a newer run.

**External images in compose services.** A deploy file's `images` may map a compose
service to an **external image pinned by digest** instead of a pipeline image:
`images = { db = "ghcr.io/acme/db@sha256:…" }` (a reference without a digest is refused:
a release runs exactly what was reviewed). The release pins it as a
`protocol.DeployImage` with `external: true`, its reference, and the local name
`localhost/<registry>/<repository>` (a name no runtime pulls from instead); the compose
file runs it as `<local name>:sha256-<hex>`, a tag naming the digest, because the target
pulls only its own platform's image of an index, which the runtime knows by that image's
digest. Nothing of it is in the hub's blob store (`DeployService.Digests()` leaves it
out). On the target, the applier pulls it **from its registry with Syre's client**
(digest-checked, `linux/<arch>` of an index), writes an oci-archive, loads it and tags it
with the release, as for pipeline images; an image the runtime holds already is only
tagged.

The target signs in by asking the hub over its link: **`deploy.credential`** (syred →
hub, not spooled: the deploy, the image reference) answered by
**`deploy.credential.result`** (`protocol.DeployCredential`: a user and password, or a
token, until when; anonymous; or why not). The deploy domain answers only for an image the
release pins that a deploy is applying (or health-checking) on **that** machine, and asks
the registry domain (`deploy.Registries`, satisfied by `Externals.PullCredential`). The
answer is the narrowest credential the registry allows: a **pull-only token for that one
repository** (GHCR, Docker Hub, GAR: minted now through the token service with the hub's
credential), or ECR's minted 12-hour password. The hub's own GitHub token, access key or
JSON key never leaves it. The target asks again when the token is about to expire, so a
long pull outlives a five-minute Docker Hub token. Machines need egress to the registry
for these images (pipeline images keep coming over the link).

**REST** (a person's; MCP credentials get 403; `internal/registry/registryapi`,
`ExternalsHandler`):

| Route | |
|---|---|
| `GET /api/registries` | `{registries: ExternalRegistry[]}`: host, kind, user name, ECR key id and region, GAR account, `from_environment`, `has_secret`, `last_error`, `last_used_at` |
| `PUT /api/registries/{host}/credential` | set it: `{kind?, username?, token?, access_key_id?, secret_access_key?, session_token?, region?, service_account_json?, from_environment?}`; secrets left out keep the stored ones |
| `DELETE /api/registries/{host}/credential` | forget it |
| `POST /api/registries/{host}/check` | sign in now (`GET /v2/`): 200, or 502 `{error, registry}` |
| `GET /api/projects/{id}/push-targets?limit=` | `{targets: PushTarget[], pushes: ImagePush[]}` (newest pushes first) |
| `POST /api/projects/{id}/push-targets` | `{image, repository}` → 201 |
| `DELETE /api/push-targets/{id}` | stop pushing there |
| `POST /api/pushes/{id}/retry` | queue a failed push again |

Browsers get `fleet.update` of kind `registry_push` on every push change. No MCP surface.

GAR's token comes from `internal/gcpauth` (the JWT bearer grant), which the blob store
in a Cloud Storage bucket shares ([blobs.md](blobs.md)).

## Conformance

The OCI distribution-spec conformance suite runs against a real hub in CI (job "Go Race
Tests & Cross-Builds", step "OCI distribution conformance"; its report is uploaded) and
locally with `make registry-conformance` (`test/registry/conformance.sh`): it builds
`syre`, starts it with authentication on in a throwaway home, makes the project
`conformance`, builds the suite at release `v1.1.1` and runs the pull, push, content
discovery and content management workflows against `conformance/repo-a` (mounts from
`conformance/repo-b`), signing in with the recovery key as the Basic password. **75 of 79
pass; 4 are skipped by the suite itself**: two read content named by environment
variables instead of pushing their own ("Get tag name from environment", "Populate
registry with test tags (no push)"); one checks the answer of a mount the registry did
not do ("Cross-mounting of nonexistent blob should yield session id", run only when the
mount before it answered 202; the hub mounted it, 201); and one is for registries that
mount without `from` ("automatic content discovery enabled"), which the hub does not
(`OCI_AUTOMATIC_CROSSMOUNT=0`, so its "disabled" counterpart runs and passes).

Podman against the registry is a test too (`TestPodmanPushAndPull`, run with
`SYRE_TEST_PODMAN=1` where podman is installed): podman pushes over plain HTTP
(`--tls-verify=false`) and Syre's client pulls; Syre's client pushes what `podman save`
wrote in both archive formats and podman pulls the same digests.

## Deliberately not done

- External registries: no Azure ACR (plan section 4 item 8; a `CredentialSource` kind on
  demand), no push of a tag other than the commit, no copy of an external image into the
  hub's registry, no pull of an external image through the hub for a target without
  egress.
- No token service, no per-project grants, no automatic cross-repository mount, no
  repository deletion through the API (delete its tags and manifests; the empty
  repository goes after a day).
- No retention by tag count or age for what clients push over `/v2/`: such a tag is kept
  until it is deleted or moved. A pipeline run's tag goes with the run's image row
  ([Pipeline pushes](#pipeline-pushes)).
- No digest algorithm but SHA-256 (the blob store's).
- No MCP surface (schema budget).
- The collector's last run is kept in memory only.
