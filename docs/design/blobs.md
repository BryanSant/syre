# The blob store in a bucket: S3-compatible and Cloud Storage (design)

Status: built (F8 part c). Linked from [factory.md](factory.md) ("Blobs and artifacts").

The hub keeps every blob (pipeline artifacts, image layers and manifests, mirror and
snapshot bundles) in one content-addressed store, `blob.Store` (`internal/blob`). The disk
store under `<home>/blobs` stays the default. A hub that should not keep gigabytes on its
own disk, or that runs on a small VPS, keeps them in a bucket instead:

```toml
# hub.toml
[blobs]
backend = "s3"                       # disk (default) | s3 | gcs
bucket = "acme-syre"
prefix = "hub-1"                     # blobs are <prefix>/sha256/<hex>
endpoint = "https://s3.us-west-002.backblazeb2.com"   # "" for AWS: https://s3.<region>.amazonaws.com
region = "us-west-002"               # "" is us-east-1; R2 takes "auto"
path_style = true                    # bucket in the path (MinIO); default: true with an endpoint
access_key_id = "0024a…"
secret_access_key = "enc:v2:blob_store:…"   # `syre blobs seal secret_access_key < key.txt`
max_size_mb = 2048
```

```toml
[blobs]
backend = "gcs"
bucket = "acme-syre"
prefix = "hub-1"
service_account = "enc:v2:blob_store:…"     # `syre blobs seal service_account < key.json`
```

## One protocol, two dialects

Amazon S3, MinIO, Cloudflare R2, Backblaze B2 and Cloud Storage's XML API speak the same
protocol for everything the store needs: `HEAD`, `GET` with `Range`, `PUT` and `DELETE`
of an object, `ListObjectsV2`, and multipart uploads (create, upload a part, complete,
abort, list). So there is one implementation, `blob.Object`, with the standard library
only, and two ways to authorize a request:

- **s3** (`blob.NewS3`): Signature Version 4 from `internal/sigv4` (the signer the ECR
  credential source already uses), with `X-Amz-Content-Sha256` set to the body's hash.
  Path-style (`https://host/bucket/key`) or virtual-host style (`https://bucket.host/key`)
  URLs, any endpoint and region.
- **gcs** (`blob.NewGCS`): a service account's OAuth token from `internal/gcpauth` (the JWT
  bearer grant the GAR credential source already used; it moved out of the registry so
  both share it), scope `devstorage.read_write`, minted on first use and renewed five
  minutes before it expires. The XML API at `https://storage.googleapis.com`.

No SDK, no metadata server, no workload identity, no assumed roles: a key in hub.toml or
the hub's environment.

## Credentials

Sealed in hub.toml, or from the hub's environment; never in plain text in hub.toml.

- `syre blobs seal <secret_access_key|session_token|service_account>` reads the value on
  standard input and prints it sealed with the Syre home's secret key, bound to that
  `[blobs]` key (`secrets.BlobStore`), for hub.toml. A value sealed for another key, or
  another hub's key, does not open; a value in plain text is refused at start with the
  command to run.
- Without them: `$AWS_ACCESS_KEY_ID`, `$AWS_SECRET_ACCESS_KEY` and `$AWS_SESSION_TOKEN`
  (s3), or the key file `$GOOGLE_APPLICATION_CREDENTIALS` names (gcs).
- `access_key_id` and `secret_access_key` are set together or not at all (config
  validation). A session token is not renewed: use a long-lived key for a hub that runs
  for days.

The hub opens the store at start without a request. In the background it then lists the
bucket once and aborts unfinished uploads: a bucket it cannot reach, or credentials it
refuses, are logged as an error at start (with the store's own words, such as
`SignatureDoesNotMatch`), not discovered at the first artifact. Settings → Storage shows
the store (`backend`, `location` such as `s3://acme-syre/hub-1/`) and its size; a listing
that fails shows `error`.

## A put is verified before anything is visible

The disk store's guarantee holds: a blob is visible only once it is complete and its
bytes matched the digest (and the announced size, and the size limit); a mismatch, a
reader that fails, a canceled context or one byte past the limit leaves nothing.

- A put first asks whether the object exists (`HEAD`); a stored blob is not read again.
- It reads the first part (16 MiB) into memory, hashing it. A blob that fits is checked
  there, then sent in one `PUT` to its final key.
- A larger blob is a multipart upload to its final key: each part is sent as it is read,
  hashed on the way; after the last byte the digest and size are checked, and only then
  is the upload completed (the object appears, whole). Otherwise it is aborted: nothing
  appears. A complete that S3 answers 200 with an error in its body is an error.

**Concurrent puts of one digest** write the same bytes. Each upload is its own; the later
completion replaces the object with identical content, so a reader sees no object or a
whole one, never part of one. What differs from the disk store, where the first rename
wins and the others find the blob:

- both puts upload (the bandwidth twice; the disk store writes both temporary files too);
- a replaced object's modification time moves forward, which only delays the collector;
- a blob deleted while a reader has it open may end that reader early (the disk keeps an
  open file readable).

**Unfinished uploads.** A hub that stops mid-put leaves a multipart upload whose parts are
stored (and billed) until it is aborted. The disk store removes stale temporary files when
it opens; a bucket's uploads of blobs begun more than an hour ago are aborted at start and
by every collector pass (`Object.Sweep`), never another prefix's.

## Reading, listing, collecting

- `Get` answers a reader that seeks: the first read streams the object; a seek drops the
  answer and the next read asks for the rest from there (`Range: bytes=n-`).
  `http.ServeContent` (`GET /api/blobs/{digest}` with ranges, the registry's blob GETs)
  works on it as on a file.
- `Walk` pages through `ListObjectsV2` under `<prefix>/sha256/`; keys that are not a
  digest are left alone, as is everything outside the prefix (one bucket can hold several
  hubs, or other data).
- The collector (`blob.Service.Collect`, [registry.md](registry.md#garbage-collection))
  runs unchanged: it marks every digest the domains name and sweeps the other blobs
  whose modification time (`LastModified`) is older than the grace (a day), and that were
  not kept (`Keep`) within it. The store's `Delete` answers `ErrNotFound` for a blob that
  is gone, like the disk's.

The registry's uploads in progress (chunked `PATCH`es) stay in `<blobs dir>/uploads` on
the hub's disk whatever the backend, and go into the store with one put when they finish.
`syre backup` lists no blobs of a bucket (the bucket keeps them; the backup says so).

## Tests

One contract suite runs against every backend (`internal/blob/contract_test.go`):
round trips of small, large (several parts) and empty blobs, refused bytes of every
kind leaving nothing (no object, no unfinished upload), concurrent puts of one digest
with a racing reader, and seeking readers. `TestDiskContract`, `TestS3Contract`,
`TestS3VirtualHostContract` and `TestGCSContract` run it; the object stores against
`internal/blob/objecttest`, an in-memory bucket that checks SigV4 the way S3 does (or a
bearer token, and serves the token endpoint, for GCS). Beside it: keys and part counts,
a refused part aborting the upload, wrong credentials, paged listings, the sweep of stale
uploads, the collector over a bucket, GCS reusing its token. `TestRealS3Contract` runs the
suite (and a three-part upload) against a real S3-compatible store when
`SYRE_TEST_S3_ENDPOINT`, `_BUCKET`, `_ACCESS_KEY` and `_SECRET_KEY` are set
(`_REGION`, `_PATH_STYLE=1`); it passed against SeaweedFS's S3 gateway under Podman in
WSL (MinIO no longer publishes free images). The controller's `TestBlobStoreInABucket`
runs a hub whose `[blobs]` is an S3 bucket with a sealed key: a REST put lands in the
bucket, a ranged get reads it back.

Settings → Storage shows where the blobs are (the backend and its location) and, when
listing the store failed, why; the backend is set in `hub.toml` only.

## Machines' uploads and downloads

A syred puts a blob into the store (`blob.put`) and gets one out of it (`blob.get`) over
its link to the hub, whatever the backend. The control messages (`blob.put`, `.ready`,
`.ack`, `.close`, `.done`, `.abort` and the same for `blob.get`) travel on the control
link; the bytes travel as binary frames on the link's **bulk socket**, uncompressed by
the websocket (see "The bulk channel" in [transfer-channel.md](transfer-channel.md)).
Frames are `[0x11 upload | 0x12 download][id][seq][≤256 KiB]`, numbered from 1, at most 8
unacked, and either side gives up after 60 s without progress; the uploader and the
downloader then try again from the start.

- **Encoding.** The sender picks `none` or `zstd` per blob and says so in `blob.put` /
  `blob.get.ready`: `zstd` only on a link that crosses a network (ssh, outbound) and only
  when the blob is not compressed already (the test is the transfer channel's). The
  frames carry the encoded bytes; sizes and digests are always of the decoded blob, the
  receiver decodes at most the announced size, and the digest is checked on what was
  decoded.
- **Order.** The control link and the bulk socket are separate connections, so the
  sender waits for the ack of its last frame before it sends `blob.put.close` /
  `blob.get.done`: the end never overtakes the data.
- A transfer that fails stops sending. An upload whose file cannot be read is aborted on
  the hub at once (`blob.put.abort`).

## Deliberately not done

- No Azure Blob Storage (not S3-compatible); no IAM roles, instance metadata or workload
  identity; no automatic renewal of an STS session token.
- No server-side encryption settings, storage classes or object lock: the bucket's
  defaults apply.
- No `If-None-Match` conditional writes (not every S3-compatible store has them); the
  content addressing makes a second write harmless.
- No migration between backends: a hub that changes `backend` starts with an empty store
  (pre-1.0: no migrations; copy the objects yourself, the layout is `<prefix>/sha256/<hex>`).
