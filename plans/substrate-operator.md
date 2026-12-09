# substrate-operator

substrate-operator runs agents, analyses of kind `agent`, as
[Agent Substrate](https://ate.dev) actors. It implements the
[operator API v1](operator-api-v1.md), so app-exposer schedules onto it like
any other operator, sending it only agents (see [Agents](#agents)). What it adds over
vice-operator:
- **Suspend and resume.** An idle analysis is checkpointed (memory and
  working directory) and uses no compute until the user comes back.
- **Stronger isolation.** Each analysis runs in its own gVisor sandbox or
  microVM, not a container on a shared kernel.

This document is the implementation plan. It starts with how an agent
differs from a VICE app, then the results of the C0 spikes, which were run on
the local single-node k0s Substrate v1.0.0 cluster, because several of them
changed the design.

## How an agent differs from a VICE app

A summary for app integrators and user documentation; the sections linked
give the details.

**Launching and placement**
- The spec sets `kind: agent`; empty means `vice`. Agents run only on
  substrate-operator, which runs nothing else. Each operator refuses the
  other kind with 422, and app-exposer sends a kind only to operators that
  run it ([Agents](#agents)).
- The DE can't launch agents yet. It doesn't record an app's kind or image
  digest, so app-exposer builds every spec as `vice`; for now agents are
  launched through substrate-operator's API directly.
- No GPUs, Data Store mount or image cache. A spec asking for a GPU gets 422.
- Each agent runs in its own gVisor sandbox or microVM, not a container on a
  shared kernel.

**Image**
- Pinned by digest: `container.digest` must be a `sha256:` digest, and
  `container.image` must not carry one. The operator runs `image@digest` and
  ignores the tag; vice-operator uses `image:tag` and ignores the digest.
- The operator never reads a registry at launch, so it needs no registry
  credentials.
- `container.uid` is ignored; the image's `USER` applies, since Substrate has
  no run-as setting.
- No sensitive environment variables: a spec with `sensitiveEnvironment` gets
  422. Substrate stores a template's environment as written, so anyone who
  can read the template could read them.

**Working directory**
- Required: `container.workingDir` must be a clean absolute path (no `..`,
  no trailing `/`) other than `/`. For VICE it's optional, and empty means
  the image's `WORKDIR`.
- It must be the image's `WORKDIR`. Substrate always starts the app there,
  and the operator mounts the durable working directory at the spec's path;
  a mismatch starts the app outside it, silently, and its work isn't kept
  across suspends. Nothing checks this at launch; integration is meant to
  ([Checking agent images](#checking-agent-images)).
- The image must leave that directory empty, since the durable dir hides
  whatever is there.

**Files: no automatic input or output** ([Files](#files))
- No input staging: a launch with inputs gets 422, and
  `download-input-files` and `save-output-files` answer 501.
- No output upload: save-and-exit, and expiry, just delete the analysis.
  Whatever the user didn't copy out is lost, which the DE's expiry warnings
  need to say for agents.
- Users move files themselves: through the app's UI (JupyterLab's file
  browser, RStudio's Files pane); from public URLs with `curl`, `pip` or
  `git clone`; or to and from the Data Store over HTTPS (WebDAV, or terrain
  with a token), which puts the user's credential in the sandbox. The last
  two need egress. iCommands and gocommands never work, since port 1247 is
  never reachable.

**Network egress** ([Files](#files))
- Off by default: without `allowHTTPEgress` the agent reaches nothing, and
  DNS doesn't resolve.
- `allowHTTPEgress` allows HTTP to any host on 80 and TLS passthrough on
  443, and nothing else: no SSH, git over SSH, database protocols, outbound
  WebSockets or iRODS.
- Nothing sets the flag yet; whether users or apps choose it is open.

**Suspend and resume** ([Idle suspend](#idle-suspend), [Storage](#storage))
- An agent with no user traffic for its idle timeout
  (`suspend.idleTimeoutSeconds`, or the operator's default) and CPU use at
  most 5% of its limit is suspended: memory and working directory are
  snapshotted, and it uses no compute. A long computation with the browser
  closed keeps running. A forgotten tab whose app polls also keeps it
  running, until per-app rules for which requests to ignore exist.
- A browser visit resumes it behind a loading page. Background requests get
  503 and don't wake it.
- After the suspend retention (7 days by default), save-and-exit runs, which
  for an agent means deletion.
- The working directory has no size limit yet, and every suspend uploads it
  with the memory.

**Runtime behaviour**
- Exceeding the memory limit crashes the whole agent. On VICE the OOM killer
  usually takes one process, such as a Jupyter kernel, and the app survives.
- The operator's edge proxy does the Keycloak login and allowed-users check,
  so no vice-proxy runs in the sandbox. It strips the DE's session cookies
  before requests reach the app, and passes the app's own OAuth callbacks
  through ([The edge proxy](#the-edge-proxy)).
- A retried launch of the same analysis must build the same template, or it
  gets 400 ([Agents](#agents)).

## C0 spike results

| # | Question                                                                    | Result
|---|-----------------------------------------------------------------------------|----------------------------------------------------------------------------------
| 1 | Does a WebSocket survive more than 5 minutes through `atenet-router`?       | Yes. Kernel WebSockets stayed open 8 minutes over both listeners, active and idle
| 2 | Resume time and snapshot size for a JupyterLab actor holding ~2.8 GiB       | See [Suspend and resume costs](#suspend-and-resume-costs)
| 3 | How does a multi-GB `durable_dir` behave?                                   | No quota; copied in full into every snapshot. See below
| 4 | Can a Go client outside the Substrate module drive the API with a SA token? | Yes. See [Talking to Substrate](#talking-to-substrate)
| 5 | Can the operator reach actors through the router over mTLS?                 | Yes, with a projected `podCertificate` volume; cert-manager isn't needed
| 6 | Terrain throughput for a 1 GB file with a locally signed DE JWT             | Dropped with file transfers (2026-12-03)

### Suspend and resume costs

Measured on one node, with RustFS on the same host, a 4 GiB / 2-core
JupyterLab actor on gVisor, and incompressible (random) data. Real
workloads compress better, and a real object store is slower.

| Scenario                                          | Suspend (sync) | Suspend (async) | Resume (local) | Resume (from S3) | Snapshot
|---------------------------------------------------|----------------|-----------------|----------------|------------------|---------
| Fresh JupyterLab                                  | 0.37 s         | 0.10 s          | 0.09 s         | 0.51 s           | ~110 KiB
| 2.5 GiB in kernel memory                          | 3.9 s          | –               | 0.19 s         | –                | 2.5 GiB
| 2.5 GiB in memory + 3 GiB file in the durable dir | 9.7 s          | 3.6 s           | 0.5–0.6 s      | 3.6 s            | 5.5 GiB

- **First boot** (CreateActor, then ResumeActor until the wakeup probe passes)
  takes about 1.5 s once the worker has the image.
- **Snapshots are full, not incremental.** Suspending an unchanged 5.5 GiB
  actor a second time took 8.6 s and uploaded 5.5 GiB again. A synchronous
  suspend deletes the previous snapshot, so storage holds one snapshot per
  actor. An async suspend keeps the previous one until the new one is durable.
- **Local resumes dominate.** atelet keeps the latest snapshot on the node for
  `--snapshot-detach-delay` (default 30 minutes), and resumes from it when it
  can. After that, or on another node, the resume downloads from object
  storage. The "from S3" column was measured by setting the detach delay to
  20 s, which also needs `--snapshot-upload-delay` (default 5 minutes) no
  larger than it, or atelet won't start.
- **The durable dir has no quota.** `statvfs` reports 2⁶³ bytes. It is
  disk-backed, not counted against the memory limit, and bounded only by the
  node's disk. Every byte in it is re-uploaded on every suspend.

### Other findings that change the design

- **Exceeding the memory limit crashes the whole actor**
  (`ACTOR_STATE_CRASHED`, "killed for exceeding its memory limit"). On
  vice-operator the kernel OOM killer takes one process, typically a Jupyter
  kernel, and the app survives. Here the analysis is gone until it is
  reverted to its last snapshot (`RevertActor`) or deleted.
- **Actors pack onto workers by resources.** A worker reports a CPU, memory
  and actor-count capacity, and actors are placed against it; suspended
  actors hold nothing. The counter demo sizes its workers to fit one actor,
  but a worker in a pool that doesn't set a size reports the whole node, and
  two such workers on one node each claim all of it. Production pools need
  explicit worker sizes, or capacity is overcounted.
- **Images must be pinned by digest.** CreateActorTemplate rejects a tag
  ("changing the image invalidates snapshots"), so an agent's spec carries
  the digest (see [Agents](#agents)).
- **Containers have no working-dir or run-as-UID setting.** atelet starts the
  process in the image's `WORKDIR`, or `/` without one
  (`cmd/atelet/oci.go`), and `spec.container.uid` can't be honored; the
  image's `USER` applies.
- **The router's HTTPS listener only reaches actor port 80.** Other ports need
  the CONNECT-TLS listener (8444), whose route timeout covers the whole tunnel.
  Most VICE images listen elsewhere (RStudio 8787, Jupyter 8888).
- **Egress WebSockets are denied** by `atenet-egress`, along with every
  non-HTTP protocol. Apps that open outbound WebSockets or SSH won't work.
- **Every request through the router calls `ResumeActor`.** That's the
  router's parking mechanism; it is cheap for running actors.
- **Deleting a missing actor returns `NotFound`.** The operator maps it to the
  contract's idempotent 204.
- **Importing `go.ate.dev/substrate/api/ateapi/v1` is light** (gRPC and
  protobuf only). But adding the module to app-exposer's `go.mod` raises every
  `k8s.io/*` module from v0.34 to v0.37 through minimal version selection. See
  [Module layout](#module-layout).

## Architecture

One binary, `substrate-operator`, running in its own namespace on the
Substrate cluster with two listeners:

1. **Control API** (`/v1/...`): the operator contract, behind `operatorauth`
   bearer auth, exactly as vice-operator serves it.
2. **Edge proxy** (`*.<base-domain>`): every analysis subdomain. It replaces
   vice-proxy and the per-analysis HTTPRoute:
   - Keycloak login and the allowed-users check, ported from `../vice-proxy`;
   - the loading page, from the shared `vicepages` package;
   - an explicit `ResumeActor` for a suspended analysis while showing the
     loading page, rather than holding the request in the router's park;
   - proxying to the actor through `atenet-router`;
   - recording activity per analysis, which drives idle suspend.

   The edge proxy runs in the same process as the control API and reads the
   same cache. Any replica can serve any analysis; each shares the traffic it
   sees through the analysis records (see Idle suspend).

Packages:

Packages, all under `substrate-operator/` (paths relative to it):

| Package              | Contents
|----------------------|---------------------------------------------------------------------------
| `.` (main)           | Flags, wiring, the listeners
| `substrateop`        | The v1 handlers, over `ateapi.ControlClient` and the record store
| `ate`                | Dialing ateapi with the ServiceAccount token and the servicedns CA
| `atefake`            | An in-memory `ateapi.ControlClient` for tests
| `naming`             | Atespace, template and actor names from analysis identity
| `store`              | The per-analysis record, one ConfigMap each
| `state`              | The actor poller, the analysis cache, the Lease-elected status publisher
| `edge`               | The edge proxy, loading page, activity tracking, idle suspend (phase 3)

The handlers use the generated `ateapi.ControlClient` interface directly;
`atefake` implements the RPCs the operator calls and panics on any other, so
a new dependency shows up in tests. The conformance suite
(`operatorapi/v1/conformance`) runs against `substrateop` over the fake, the
same way vice-operator runs it over a fake clientset.

From app-exposer the module imports only `operatorapi/v1`, its conformance
suite, `operatorauth` and `common`, none of which depend on Kubernetes. The
`operator` package does, so what substrate-operator needs from it moved to
k8s-free packages: the status publisher to `jobstatus`, the page templates to
`vicepages`, and the OAuth callback relay to `operatorauth`.

### Module layout

Adding `go.ate.dev/substrate` to app-exposer's module upgrades
`k8s.io/client-go` and friends from v0.34 to v0.37 for vice-operator and
app-exposer as well. The options:

| Option                                                       | Cost
|--------------------------------------------------------------|---------------------------------------------------------------------------
| Nested module `substrate-operator/go.mod` with `replace ../` | Two modules to keep in step; Justfile and Dockerfile need both
| Accept the k8s v0.37 upgrade in the main module              | vice-operator and app-exposer move to client-go v0.37 as part of this work
| Generate our own ateapi stubs from `ateapi.proto`            | A copy of a 3,000-line proto to keep in sync with every Substrate release

**Decided (2026-12-02): the nested module**, `substrate-operator/go.mod`,
module `github.com/cyverse-de/app-exposer/substrate-operator`, with
`replace github.com/cyverse-de/app-exposer => ../`. It keeps Substrate's
fast dependency cadence (v1.0.1 already followed v1.0.0) away from the
services in production.
- `go test ./...` at the repo root doesn't descend into it;
  `just test-substrate-operator` and `just test-conformance` cover it.
- A `replace` in the parent `go.mod` (such as `millicores`) doesn't apply to
  the nested module; repeat it there if the module ever needs that package.
- Editors need a `go.work` listing both modules to resolve imports; don't
  commit one, since it would merge the two dependency graphs.

## Talking to Substrate

Spike 4 drove CreateAtespace, CreateActorTemplate, CreateActor, ResumeActor,
SuspendActor (both modes), ListActors and DeleteActor from a separate module
that imports only `go.ate.dev/substrate/api/ateapi/v1`.

- **Authentication.** A projected ServiceAccount token with audience
  `api.<ate-namespace>.svc`, sent as `authorization: Bearer`. The client
  rereads the file on every call, since the kubelet rotates it.
- **Server verification.** A projected `clusterTrustBundle` volume for signer
  `servicedns.podcert.ate.dev/identity` (label
  `podcert.ate.dev/canarying=live`), with `ServerName` set to
  `api.<ate-namespace>.svc`. The dial target is
  `dns:///api.<ate-namespace>.svc:443` with round-robin balancing; the Service
  is headless.
- **Authorization.** The operator creates one atespace per user, which needs
  **global owner**. Grant it in the global access policy, not as a bootstrap
  owner, so it can be revoked through the API:

  ```yaml
  metadata:
    name: default
  bindings:
  - role: owner
    members:
    - user:system:serviceaccount:<operator-namespace>:substrate-operator
  ```

None of this needs client-go. `internal/ateclient` can't be imported, but
the parts the operator needs are about 60 lines.

## Reaching analyses

The edge proxy reaches actors through `atenet-router`, as spike 5 showed:

- The operator pod mounts a projected `podCertificate` volume from signer
  `podidentity.podcert.ate.dev/identity`, which gives it the SPIFFE ID
  `spiffe://cluster.local/ns/<operator-namespace>/sa/substrate-operator`.
  The kubelet rotates it; the proxy rereads it on each handshake.
- That SPIFFE ID is added to the router's `ingressAllowedSPIFFEIDs`. A pod
  whose ID isn't listed fails the TLS handshake.
- The router's serving CA comes from the same `servicedns` trust bundle as
  the API's.

**Ports.** The app's port is reached over the CONNECT-TLS listener (8444),
naming `<actor>:<port>` and sending `ate-target-actor: <atespace>/<actor>`.
The HTTPS listener would need the app on port 80, which would mean a
forwarder inside every sandbox.

Spike 1 held Jupyter kernel WebSockets open for 8 minutes through both
listeners: one sending a message every 30 seconds, one sending nothing.
None was cut, despite the router's 5-minute route timeout and the comment in
its source that the timeout covers a CONNECT tunnel's lifetime. The idle
sockets may still have carried WebSocket pings from the Jupyter server, so a
truly silent connection wasn't tested. Re-run this against the production
router configuration, and with RStudio, before relying on it.

## Analysis mapping

| v1 concept         | Substrate object
|--------------------|------------------------------------------------------------------------------------------------------
| User               | Atespace `u-<first 20 hex of sha256(userID)>`; created on first launch, never deleted by the operator
| Analysis           | Actor named `a-<externalID>` in the user's atespace
| `AnalysisSpec`     | ActorTemplate `t-<externalID>`, one per analysis, golden snapshot disabled
| `spec.container`   | The `app` container, running `image@digest`
| Working directory  | A `durable_dir` volume at `spec.container.workingDir`, which must be the image's `WORKDIR`
| Inputs and outputs | None; users move their own files (see [Files](#files))
| `spec.resources`   | `resources.limits`, clamped to the worker pool's per-worker size
| `spec.gpu`         | Rejected with 422 (`features.gpu` is false)

Templates are immutable and take no per-actor parameters, so each analysis
gets its own. The golden snapshot is disabled because it would boot every
template once at creation, holding a worker, for no gain: each template has
exactly one actor.

Substrate creates the durable dir, so nothing has to prepare the working
directory.

### Agents

The spec's `kind` says what an analysis is: `vice` (the default when empty)
or `agent`. Each operator lists the kinds it runs in `features.analysisKinds`
(vice-operator `vice`, substrate-operator `agent`; an operator without the
list runs `vice` only), and app-exposer's scheduler sends an analysis only to
operators that run its kind. An operator that refuses a launch with 422
anyway, as one upgraded since app-exposer last read its info would, is
skipped like one lacking a feature. `AnalysisSpec.ValidateKind`, called by
app-exposer before scheduling and (through `Validate`) by every operator at
launch, requires of an agent:
- `container.digest`, a `sha256:` digest, with `container.image` carrying
  none. The operator runs `image@digest` and never reads a registry, so it
  needs no registry credentials. vice-operator ignores the field.
- `container.workingDir`, a clean absolute path other than `/`. Substrate starts
  the app in its image's `WORKDIR` and can't change that, so the operator
  mounts the durable working directory at this path and relies on it being
  the image's `WORKDIR`.

A retried launch whose template already exists must build the same template,
or it gets a 400: templates are immutable, so it would otherwise run the
first attempt's settings. It isn't a 409 or 422, which app-exposer takes as a
cue to try another operator, leaving the first attempt's analysis behind.

Not yet done:
- **Integration** must check that an agent image's `WORKDIR` matches the
  working directory recorded for it, and that the image leaves that
  directory empty, since the durable dir hides whatever the image put there.
  The operator can't check either; a mismatch starts the app outside its
  durable dir, silently. app-exposer's endpoint checks the first (done
  2026-12-08); apps doesn't call it yet. See
  [Checking agent images](#checking-agent-images).
- **The DE** records agents as tools of a new `agent` tool type
  (de-database `000060`), which stay `interactive` and use the Interactive
  job type, and pins each agent tool's digest in `tools.container_image_digest`
  when apps saves it. apps sends the tool type as `component.type` and the
  digest as `container.image.digest` (model v10.1.0), and app-exposer builds
  an `agent` spec from them. In progress on the `substrate` branches of
  de-database, model, apps and app-exposer.

### Checking agent images

The image check goes in app-exposer, not a new service, and the apps service
calls it when an agent tool is saved or edited:
- app-exposer already reads images from Harbor: `imageinfo` returns an
  image's `Digest` and `WorkingDir`, and app-exposer is deployed with the
  Harbor credentials it needs. A new service would need its own copy of the
  client, its own credentials, and a new deployment role, service account
  and Keycloak client, for a check this small.
- apps owns tool and container records, including `working_directory`, and
  already calls app-exposer (`apps/src/apps/clients/vice.clj`).
- app-exposer already validates agent specs (`ValidateKind`), so the check
  sits next to that code.

`POST /agent-images/check` (done 2026-12-08, package `imagecheck`) takes
`{image, working_directory}`. It resolves the tag to a digest, compares the
working directory with the image's `WORKDIR` (an empty one takes the
image's, which must not be `/`), and returns
`{image, digest, working_directory}`, or a 400 whose `error_code` says why
the check failed: `ERR_INVALID_IMAGE` (a digest instead of a tag, or a
malformed name), `ERR_IMAGE_NOT_IN_REGISTRY`, `ERR_IMAGE_NOT_FOUND`,
`ERR_INVALID_WORKING_DIRECTORY` or `ERR_WORKING_DIRECTORY_MISMATCH`. A
registry it can't read is a 502. For a multi-arch image index it returns
the index's digest and compares the linux/amd64 image's `WORKDIR`. apps
stores the digest with the tool, which needs a de-database migration. At
launch, app-exposer only requires the stored digest, through
`ValidateKind`. It doesn't resolve the image again: that would add a Harbor
call to every launch, and a moved tag would change what runs.
substrate-operator still never reads a registry.

Checking at integration means the user sees a problem while creating the
tool, not when launching it. Keep the check in its own package, so it can
move to a separate service if image checks grow: vulnerability scans,
signatures or architecture rules, or callers besides apps.

`imageinfo` was fixed for it: per-call response decoding (concurrent calls
raced on a package-level struct), a request timeout, Harbor status codes
(404 is a typed `NotFoundError`), contexts, digest references, nested
repository names (Harbor wants them encoded twice; they were 404s), image
indexes, and an exact host match in `IsInRepo`, which matched any host the
registry's was a prefix of.

Open:
- `imageinfo` only reads our Harbor, so the endpoint requires agent images
  to live there. That's the simplest rule, but it's a policy decision;
  other registries would need a generic OCI client and credentials.
- Harbor's artifact API reports `WORKDIR` but not what's in it. Checking
  that the directory is empty means reading the image's layers. Until
  someone builds that, it's a documented requirement on image authors.

Substrate has no init containers either; with no inputs to stage, nothing
needs one.

Substrate resources carry no labels. The operator keeps one ConfigMap per
analysis in its own namespace, named for the external ID and labeled like
vice-operator's resources. It holds the analysis's identity (analysis ID,
external ID, user, app), its allowed users, and the spec's idle timeout. It
survives operator restarts, and it is how the poller maps an actor back to
an analysis.

### State mapping

| ActorState            | AnalysisState                                       | Notes
|-----------------------|-----------------------------------------------------|------------------------
| `SUSPENDED`, no boots | `pending`                                           | Created, never resumed
| `RESUMING`            | `starting` on first boot, otherwise `resuming`      |
| `RUNNING`             | `running`; `ready` from the wakeup probe            |
| `SUSPENDING`          | `suspending`                                        |
| `SUSPENDED`           | `suspended`; `suspendedAt` from the newest snapshot |
| `CRASHED`             | `failed`; `stateMessage` from `status.crash`        | See [Crashes](#crashes)
| `DELETING`            | `stopping`                                          |
| `REVERTING`           | `resuming`                                          |

### Crashes

A crash is usually the memory limit. vice-operator users see a dead kernel
and restart it; here the whole analysis stops. The operator:
1. reports `failed`, so the DE job ends with a clear message;
2. keeps the actor for a grace period, so an admin can revert it to its last
   snapshot.

A worker restart also crashes every actor it was running ("worker restarted
while hosting the actor"); after a host reboot on 2026-12-03,
`kubectl ate revert actor` returned each one to `SUSPENDED` at its last
snapshot, and they resumed normally.

Automatic revert-and-resume could loop on a workload that always exceeds its
limit, so it isn't in the first version. Raising the actor's limit above
the kernel's working set doesn't help either, because the limit is the
worker's size.

## Lifecycle

| v1 route                                             | Substrate calls
|------------------------------------------------------|----------------------------------------------------------------------------------------------------
| `POST /analyses`                                     | CreateAtespace (if new) → CreateActorTemplate → CreateActor → CreateActorEgressPolicy (if `allowHTTPEgress`) → ResumeActor
| `GET /analyses`, `GET /analyses/{id}`                | The analysis cache (below); never a live fan-out
| `DELETE /analyses/{id}`                              | DeleteActor, then DeleteActorTemplate; `NotFound` is success
| `POST …/suspend`                                     | SuspendActor, async
| `POST …/resume`                                      | ResumeActor
| `POST …/save-and-exit`                               | Delete; there are no outputs to save
| `POST …/download-input-files`, `…/save-output-files` | 501
| `GET …/url-ready`                                    | The cache's `ready`
| `GET …/logs`                                         | Worker pod logs for the actor, while it is running
| `GET …/instances`                                    | One instance: the actor
| `GET`/`PUT …/permissions`                            | The analysis ConfigMap's allowed users, read by the edge proxy

Launch is idempotent. A retry after a partial failure finds the existing
template or actor (`AlreadyExists`) and carries on. A failed egress policy
undoes the launch only if this attempt created the actor; one an earlier
attempt created may already be in use.

**Drain.** On shutdown, or when the operator is marked draining, idle
analyses are suspended synchronously, so the snapshots are durable before
nodes go away.

## State and status

Substrate has no watch API, so the operator polls. The cache lives in memory
and is rebuilt from scratch, so replicas stay stateless: durable state lives
only in the record ConfigMaps and in Substrate.

- **Polling.** Every replica polls on its own, every few seconds
  (`--poll-interval`, default 5s). Each poll lists the record ConfigMaps and
  calls `ListActors` once with no atespace, paging through every actor, then
  rebuilds the cache by joining the two. Each replica makes one paginated
  call per interval however many users there are, instead of one call per
  atespace.
- **Permission.** Listing across atespaces needs global viewer or owner; the
  operator's global owner grant ([Talking to Substrate](#talking-to-substrate))
  covers it. Tested on the local cluster on 2026-12-03:
  - an atespace editor can list its own atespace but gets `PermissionDenied`
    (`can_list_actors` on `global:root`) across atespaces;
  - a global viewer can list across atespaces and is denied suspend.
- **Reads.** List, get, url-ready and capacity read the cache, so
  app-exposer's reconciler and listings never cause ateapi fan-out.
  - Until its first full poll, a replica answers them with 503 rather than
    an empty listing.
  - Launch, suspend, resume and delete put the actor the RPC returned into
    the handling replica's cache, so it reads its own writes. Other replicas
    catch up on their next poll.
  - A cache miss on a single analysis, such as one another replica launched
    since the last poll, is read live rather than reported missing.
  - A record with no actor reads as `stopping`; that happens briefly partway
    through a launch or a delete.
- **Publishing.** Only the replica that holds a Kubernetes Lease publishes,
  as vice-operator's status informer does. It compares each poll's states
  with the last ones it published and sends transitions to job-status-listener
  through `StatusPublisher`.
  - Observers run on their own goroutine with the newest poll, so a slow
    job-status-listener never holds up the cache.
  - Followers track the analyses they see too, and remember ones that
    disappear for a minute, so a new leader still reports deletions made
    during the handoff. A new leader republishes each analysis's current
    status once; as with vice-operator, duplicates around a handoff are
    bounded but possible.
  - Within a term nothing follows Failed. Across terms it can: app-exposer's
    reconciler treats the cluster as the truth, so an admin reverting a
    crashed analysis moves its job back to Running either way.
- **DE mapping.** One function maps `AnalysisState` to the DE job status:
  - Running on the first `running`;
  - Completed when an analysis leaves the cache after a delete or
    save-and-exit;
  - Failed on `failed` (`CRASHED`);
  - nothing for `suspending`, `suspended` or `resuming`, so the DE status
    stays Running.

  The poller sees every transition, including resumes started by the
  router's request parking and crashes, so new DE states for suspension
  would change only this function and app-exposer's reconciler mapping (see
  [Open questions](#open-questions)).
- **No database.** The cache is a map behind a `sync.RWMutex`: a few
  thousand rows, rebuilt each poll and read with the six equality filters.
  An embedded database such as DuckDB would need cgo, which the
  `CGO_ENABLED=0` build rules out, and would add nothing over a map.

## Capacity

A running actor holds its resource limits on a worker; a suspended one holds
nothing.

Capacity sums the `capacity` and `allocated` resources of the workers that
match `--worker-selector`:
- `maxAnalyses` and `availableSlots` count default-sized analyses
  (`--default-cpu-millicores`, `--default-memory-bytes`) in the total and
  the free resources;
- `runningAnalyses` counts the operator's actors in `RESUMING`, `RUNNING`
  and `SUSPENDING`;
- a launch is refused with 409 when no default-sized analysis fits.

A resume that finds no room fails with `ResourceExhausted` ("no worker has
room for the actor"). The edge proxy keeps the loading page up and retries
rather than failing the analysis.

Grants are clamped to `--max-cpu-millicores` and `--max-memory-bytes`, which
must not exceed one worker's size, or a large analysis could never be placed.

## The edge proxy

The edge listens on `--edge-port` behind a wildcard `*.<base-domain>` route
(TLS ends at the Gateway) and finds the analysis by subdomain in the cache.

- **Login.** The same flow as vice-proxy: the OAuth state is signed with the
  `viceauth` codec and carries the analysis URL; Keycloak redirects to the one
  registered callback (`--edge-callback-url`, path `/auth/callback`), which
  the edge itself serves with vice-operator's relay; the relay sends the
  browser back to the analysis host, which redeems the code. The session is a
  signed, host-only cookie (`--edge-session-ttl`), so every replica needs the
  same `EDGE_COOKIE_SECRET`. The client secret and the state and cookie keys
  come from env vars, with flag fallbacks.
- **Session cookies can't be edited.** The cookie is the session (user,
  admin flag, expiry) and an HMAC-SHA256 of it under `EDGE_COOKIE_SECRET`;
  a cookie whose signature doesn't verify counts as no session, so the
  browser is sent to log in again. The admin flag comes from the verified
  Keycloak token's entitlements at login. Since every user holds a signed
  cookie, a short secret could be brute-forced offline to forge sessions,
  admin ones included, so the edge refuses to start with a cookie secret
  under 32 bytes (`openssl rand -base64 32` makes one). Anyone with the
  secret can forge sessions, so it belongs in a Kubernetes Secret, not on
  the command line. Sessions can't be revoked: an admin whose entitlement is
  removed keeps admin access until the cookie expires, while allowed-users
  changes apply on the next request. The edge strips its cookies before
  proxying, so code in the analysis never sees a visitor's session.
- **Access.** The record's allowed users, or an admin entitlement
  (`--edge-admin-entitlements`), checked on every request, so a permissions
  change applies at once without a logout.
- **Not running.** A page load (`Sec-Fetch-Mode: navigate`, or a GET
  accepting HTML from older browsers) gets the loading page; its polls of
  `/loading/status` are answered by the edge. Anything else gets 503 with
  `Retry-After`. A suspended analysis is resumed only by a page load or the
  loading page's poll, never by a script on an already open tab, so a
  forgotten tab can't undo an idle suspend. A resume that fails, for example
  with no room on a worker, is retried by the next poll.
- **Running.** Proxied through `atenet-router`'s CONNECT-TLS listener with the
  pod's podidentity certificate, keeping the browser's `Host`. Connections are
  pooled per actor.

Sessions and logout (`GET …/sessions`, `POST …/logout-user`) still answer
501: sessions live in cookies, so there is no session list to show or revoke.
Removing a user from the allowed users cuts them off instead.

Measured on the local k0s cluster (2026-12-03), with a cached JupyterLab
image: the first page load during boot got the loading page and a script's
fetch got 503; the app was proxied about 3 seconds after launch; idle suspend
fired 79 seconds after the last request with a 75-second timeout; a script's
fetch left it suspended; a page load resumed it, and the app answered again
1.0 seconds later, the same Jupyter process restored from its snapshot; a
kernel WebSocket round trip worked through the edge. Only Running and, on
delete, Completed were published.

## Idle suspend

The edge proxy records traffic for every proxied request and every read or
write on an upgraded connection such as a WebSocket. Each replica writes its
latest traffic to the record's `substrate-operator.cyverse.org/last-activity`
annotation, at most once per `--activity-flush-interval` (15 seconds) per
analysis, with a patch that can't clobber other changes to the record. The
leader reads it with each poll and suspends a running analysis when the
latest traffic on any replica, or its actor's last update if later, is older
than `spec.suspend.idleTimeoutSeconds`, or `--default-idle-timeout` (1
minute, a starting point to tune) when the spec sets none. The actor's update time is no earlier than its last resume,
so a resumed analysis gets a full timeout; Substrate doesn't rewrite a running
actor on a timer, as the live run confirmed. Timeouts under about twice the
flush interval would see other replicas' traffic too late; the operator warns
at startup. A 15-second flush costs one ConfigMap patch per active analysis
every 15 seconds, across all replicas. The suspend is async;
the snapshot uploads in the background.

app-exposer doesn't set `spec.suspend` yet, so the default applies to every
analysis.

**CPU.** Traffic alone would suspend a long computation running with the
browser closed, so the leader also requires the analysis's CPU use to be at
most `--idle-cpu-percent` (5) of its CPU limit; 0 judges by traffic alone.
ateapi reports no usage, but each node's atelet publishes
`ate_actor_stats_cpu_time_seconds_total` per actor template on its metrics
port (9090), and the operator creates one template per analysis. The leader
scrapes every atelet every `--cpu-sample-interval` (30 seconds) and averages
over at least `--cpu-window` (2 minutes): atelet itself samples once a
minute, so a shorter span can't tell an unchanged counter from an idle actor.
- An analysis whose CPU can't be measured counts as busy: right after a
  resume (only samples since then count), after an atelet restart resets its
  counter, or while an atelet that last reported its template can't be
  scraped. Such a template's samples are dropped, since the atelets still
  read could report a flat old counter while the actor runs on the
  unreadable one; a broken metrics path stops idle suspends there rather
  than causing wrong ones. On the local cluster
  (2026-12-03), an analysis was idle-suspended while a Pending stand-in
  atelet failed every scrape.
- So in practice an analysis is suspended no sooner than about the window
  plus a scrape after its last resume, even with a 1-minute idle timeout.
- Measured on the local k0s cluster (2026-12-03), with the defaults: an idle
  JupyterLab was suspended 2.5 minutes after its last request, at 0.000 of
  2 cores; one whose kernel spun a thread used 1 of its 2 cores (50%) and was
  still running 6 minutes later.

An open browser tab generates traffic by itself. JupyterLab, for example,
polls `/api/kernels`, `/api/sessions` and `/api/terminals`, so "any request"
would keep a forgotten tab's analysis running forever. Which requests count
as user activity is app-specific, so it lives in configuration: per app, a
list of request paths (and WebSocket message types) to ignore. Apps without
an entry fall back to "any request or frame", which is safe but never
suspends while a tab is open. The JupyterLab and RStudio entries have to be
worked out by watching real sessions; none of this was measured in C0.
**Not implemented yet:** every app is in the fallback today, and WebSocket
traffic is counted by bytes, so control frames such as pings count too.

## Resume holds

app-exposer suspends an analysis at its time limit rather than ending it, so
the user can extend the limit and carry on. Without more, the edge would
resume it on the user's next page load, and the expiration sweep would
suspend it again about 15 seconds later. So before suspending it, app-exposer
holds it with `PUT /v1/analyses/{id}/resume-hold` (advertised as
`features.resumeHold`).

- The hold is the record's `substrate-operator.cyverse.org/resume-hold`
  annotation, set to `time-limit` with a patch like `last-activity`'s, so any
  replica can take the request and every replica sees it on its next read.
- The edge won't resume a held analysis. A page load gets a "time limit
  reached" page and the loading page's poll an error saying so. The edge
  reads the record before resuming rather than trusting its cache, which can
  lag a hold placed on another replica by a poll; if the read fails, the
  cached hold applies.
- `POST …/resume` clears the hold before resuming. app-exposer only calls it
  for an analysis within its time limit, such as after an extension.
- Idle and user suspensions aren't held, so traffic still resumes them.
- On its first sweep with operators registered, app-exposer holds analyses
  already suspended at their limit, which predate holds.

## Files

substrate-operator moves no files (decided 2026-12-03). Starting without an
input-staging step gets users into their analyses sooner, and keeps the
operator and the sandbox simpler. A data path may come back later; the
design that was built and tested, then removed, is commit `b5368e2`
(vice-transfers, a data broker on the edge authenticating actor JWTs, and
terrain reached with operator-signed DE JWTs).

What that means:
- `/v1/info` reports `fileTransfers: false`, so app-exposer's scheduler
  sends analyses with inputs to other operators, and a launch with inputs
  sent here anyway gets 422.
- `download-input-files` and `save-output-files` answer 501.
- `save-and-exit` just deletes. So does expiry after the suspend retention,
  which calls it. Whatever the user didn't copy out is lost; the DE's
  expiry warnings need to say so for these analyses.
- **Egress is blocked by default** (decided 2026-12-03). Substrate's
  egress router refuses any actor without an egress policy, so the operator
  creates one only when the spec sets `allowHTTPEgress`. That policy, made
  at launch before the first resume, allows `http "*"` on 80 and
  `tls_passthrough "*"` on 443. Even when allowed, SSH, git over SSH,
  database protocols, outbound WebSockets and iRODS's own protocol (1247)
  aren't available. app-exposer doesn't set the flag yet; where users or
  apps choose it is open.
- Measured on the local k0s cluster (2026-12-03). Without the flag the
  analysis couldn't resolve names, and requests by IP to ports 80, 443 and
  53 (TCP and UDP) were reset or timed out; an SSH connect was accepted
  locally but closed with no data. With it, HTTP and HTTPS by name and by
  IP worked, `pypi.org` included, and nothing else got through. A policy
  created or deleted on a running actor took effect for the next request,
  so egress could be toggled on a running analysis later; connections
  already open when a policy is deleted weren't tested.

Ways users can move files, for the user documentation:
- **The app's own UI.** JupyterLab's file browser and RStudio's Files pane
  upload and download through the browser, over the edge proxy.
- **Public URLs**, in analyses launched with `allowHTTPEgress`: `curl`,
  `wget`, `git clone` over https, `pip`, `conda`.
- **The Data Store over HTTPS**, with `allowHTTPEgress`. WebDAV (davrods) on 443, or terrain's API
  with a token. Both put the user's own Data Store credential in the
  sandbox, which they should treat as they would on any shared machine.
- Not gocommands or iCommands: they need port 1247.

## Storage

Every suspend uploads the actor's memory and its whole durable dir, so:
- the durable dir needs a limit. Substrate has none, so the operator enforces
  `spec.resources.minDiskBytes` (or a default) by checking usage before each
  suspend; how to measure it is open, now that there is no transfers
  container. Over the limit, it skips the idle suspend and tells the user
  through the loading page;
- object storage holds about `memory + durable dir` per suspended analysis.
  At the 7-day suspend retention (`-suspend-retention`) that sizes the
  bucket. Lifecycle rules can't help, because Substrate deletes old
  snapshots itself;
- node disk holds local snapshot copies for `--snapshot-detach-delay`. Size
  `/var/lib/ate` for it, or give snapshot I/O its own disk
  (`docs/guides/node-storage.md`).

## Implementation phases

1. **Skeleton and core lifecycle — done (2026-12-02).** The nested module;
   `ate`, `atefake`, `naming`, `store`, `images` (since removed); `/v1/info`, capacity,
   launch, list, get, delete, suspend, resume, url-ready, permissions and
   instances. Conformance passes over the fake, and a JupyterLab launch,
   suspend, resume and delete worked against the local k0s Substrate. Logs,
   sessions, logout and the file-transfer routes answer 501. List and get
   still call ateapi per request.
2. **State — done (2026-12-03).** The per-replica poller and in-memory cache
   behind list, get, url-ready, instances and capacity; Lease-elected status
   publishing through the new shared `jobstatus` package (the publisher and
   the Lease loop, both moved out of `operator` so vice-operator uses the
   same code); re-driving resumes lost to an operator restart
   (`--pending-resume-after`); and worker logs. On the local k0s cluster a
   JupyterLab analysis published Running once, nothing on suspend or resume,
   Failed when its worker pod was deleted, nothing on deleting it afterwards;
   a second analysis was republished as Running after an operator restart
   and published Completed on delete. SIGTERM releases the Lease.
3. **Edge proxy — done (2026-12-03), except the per-app activity rules.**
   Router dialing, Keycloak login and allowed users, the loading page,
   resume on page load, activity tracking shared through the records, and
   leader-run idle suspend; see The edge proxy for the live results. The
   login flow is tested against a fake token endpoint only; it needs a run
   against real Keycloak with the edge client registered (phase 5).
4. **Data path — dropped (2026-12-03).** Built and tested end to end, then
   removed in favour of users moving their own files; see Files. What
   remains is the opt-in egress policy and `save-and-exit` as a delete.
5. **Deployment.** Starts with choosing the target cluster: Substrate runs
   only on the local k0s cluster so far, so QA or prod first needs it
   installed, which is a deployments-repo job of its own.
   - **Cluster prerequisites.** Substrate on Kubernetes 1.36 or 1.37, with
     S3 snapshot storage, KVM and the patched `ate-setup`; node-level image
     pull credentials for Harbor, since Substrate has no pull secrets; and
     wildcard DNS and a certificate for the analysis base domain.
   - **Image.** The root `Dockerfile` ships only `app-exposer` and
     `vice-operator`; it, or a new one, has to build `substrate-operator`
     (a nested module, built from its own directory as in the Justfile).
   - **Substrate access.** A projected ServiceAccount token with audience
     `api.<ate-namespace>.svc`; the `servicedns.podcert.ate.dev/identity`
     trust bundle to verify the API server; and global owner for the
     operator's ServiceAccount in Substrate's global access policy (see
     Talking to Substrate).
   - **Reaching actors.** The podCertificate volume that gives the operator
     its SPIFFE identity, and that ID in atenet-router's
     `ingressAllowedSPIFFEIDs`.
   - **Manifests in the deployments repo.** The wildcard
     `*.<base-domain>` route from the Gateway to the edge, with TLS ending
     at the Gateway; `list` on pods in the atelet namespace and network
     access to atelet's metrics port (CPU checks).
   - **Kubernetes RBAC.** ConfigMaps and Leases in the operator's own
     namespace, and `get` on `pods/log` in the worker pool namespaces.
   - **Keycloak and secrets.** The edge's Keycloak client, with
     `--edge-callback-url` as a redirect URI, and a first run of the login
     flow against real Keycloak. Secrets from env vars: the edge's client
     secret, the OAuth state key, and `EDGE_COOKIE_SECRET` (at least 32
     random bytes), shared by every replica; plus the operator API's bearer auth, so app-exposer can call
     it.
   - **Storage sizing.** Object storage for about `memory + durable dir`
     per suspended analysis over the 7-day suspend retention, and node disk
     for local snapshot copies (see Storage).
   - **Registration** with `vice-operator-tool add`, last in priority or
     draining until it should take general traffic.
6. **End to end** on the local k0s cluster: JupyterLab launch → idle suspend
   → browser resume → delete.

## Open questions

- Telling users their analysis was suspended at its time limit. Today they
  get the day and hour warnings before the limit and the termination notice
  once retention runs out, but nothing at the suspend itself. A notice needs a
  new sent-status column in de-database's notification statuses, a new
  `WarningKind` in app-exposer, and a notification-agent template.
- New DE job states for suspension (likely before release). Besides the
  operator's mapping function, they need new `messaging.JobState` values,
  de-database's job statuses, job-status-listener, app-exposer's reconciler
  mapping (`reconciler/reconciler.go`) and the UI.
- The idle-suspend default, and whether apps can opt out.
- Idle suspend's CPU threshold: 5% of the limit is a guess; check it
  against real JupyterLab and RStudio sessions with the per-app traffic rules.
  A computation that waits on I/O at low CPU still looks idle; letting users
  pin an analysis may be needed.
- Whether a `CRASHED` analysis should offer the user a "restore to last
  suspend" button rather than failing.
- Worker pool shapes for production, and how many of each.
- Multi-node behavior: remote resume times on real object storage, and
  whether resumes should prefer the node holding the local snapshot.
- Upgrading Substrate: the operator pins `go.ate.dev/substrate`, and the API
  is versioned (`ateapi/v1`), but releases are frequent.
