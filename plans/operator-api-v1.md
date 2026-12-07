# Operator API v1

app-exposer launches and manages VICE analyses through an *operator*: one
service per cluster. Until v1 the only operator was vice-operator, and its API
had grown into the shape of Kubernetes:
- the listing returned Deployments and Pods;
- "exists" meant "a Deployment exists";
- status came from pod phases.

v1 makes the API a versioned, implementation-neutral contract, so a second
operator (substrate-operator, which runs analyses as suspendable Agent
Substrate actors) can implement it without pretending to be Kubernetes.

## Where things live

| Artifact                      | Purpose
|-------------------------------|----------------------------------------------------------------------------------------------
| `operatorapi/v1/openapi.yaml` | The contract and its source of truth. Embedded as `opapi.OpenAPI`
| `operatorapi/v1/*.go`         | Shared wire types (`AnalysisSpec`, `Analysis`, `Info`, `Capacity`, …) and the route constants
| `operatorapi/v1/conformance`  | A contract test suite that any operator runs against its own handler
| `operator/handlers_v1.go`     | vice-operator's v1 adapter over its existing handlers
| `operatorclient/*.go`         | app-exposer's client: `v1.go` for v1-only calls, `legacy.go` for operators that predate v1
| `operatorauth`                | Bearer and Swagger auth, shared by every operator binary

`just operator-api-lint` validates `openapi.yaml` and checks that it documents
every route constant. `just test-conformance` runs the contract suite against
vice-operator.

## Versioning policy

- The version is in the path: `/v1/...`. A breaking change means a new prefix
  (`/v2`). The operator serves both prefixes until app-exposer no longer calls
  the old one.
- These changes are **compatible** within v1:
  - adding optional request fields;
  - adding response fields;
  - adding routes;
  - adding values to `Features`;
  - adding `AnalysisState` values that clients treat as an existing state.

  Clients must ignore unknown response fields.
- `AnalysisSpec` has its own version (`specVersion`, currently 1). Bump it when
  an older operator could not build a spec faithfully. Purely additive,
  optional fields don't need a bump. Operators list the versions they accept in
  `Info.specVersions`.
- `Capacity.specVersion` is deprecated in favor of `Info.specVersions`. It stays
  until the legacy API is removed.

## Capability negotiation

`GET /v1/info` returns `apiVersion`, `operatorKind`, `specVersions`, `baseURL`,
`clusterName`, and `features`:

| Feature                | Meaning                                                          | vice-operator   | substrate-operator
|------------------------|------------------------------------------------------------------|-----------------|-------------------
| `suspend`              | `/suspend` and `/resume` work, and the operator can idle-suspend | false           | true
| `gpu`                  | GPU requests can be scheduled                                    | when configured | false
| `dataStoreMount`       | The Data Store can be mounted into the analysis (CSI)            | when configured | false
| `fileTransfers`        | Inputs and outputs can be staged by transfer                     | true            | false
| `imageCache`           | The `/image-cache` routes work                                   | true            | false
| `sensitiveEnvironment` | `sensitiveEnvironment` is kept out of anything readable as plain | true            | false
| `analysisKinds`        | The spec kinds the operator runs; absent means `vice` only       | `vice`          | `agent`

The app-exposer client probes `/v1/info` lazily, the first time a `Client` is
used.
- A **404** marks the operator as legacy, and the client keeps using the
  unversioned routes.
- Any **other failure** is returned and not cached, so the next call probes
  again.

`Scheduler.Sync` rebuilds clients on every operator sync, so an upgraded
operator is picked up without a restart.

The scheduler skips a v1 operator when `AnalysisSpec.UnsupportedFeature`
reports a gap, or when the operator doesn't list the spec's version. If no
operator is left, the launch fails with `ErrNoCapableOperator`. That closes a
gap in the legacy GPU check, which counted an operator advertising no GPU
vendor as compatible. Legacy operators keep the old vendor and model checks.

A spec's `kind` (`vice` when empty, or `agent`) must be in the operator's
`analysisKinds`; a legacy operator runs `vice` only. The scheduler validates a
spec before offering it to any operator, so an agent without a digest or a
proper working directory fails at once (see the substrate-operator plan).

A spec with `sensitiveEnvironment` (spec version 2) has no fallback: the
legacy bundle path refuses it, so the scheduler skips any operator that
doesn't list the spec's version, vice-operator included, and any v1 operator
without `sensitiveEnvironment`. vice-operator delivers the values through a
per-analysis Secret and `envFrom`. substrate-operator can't: a template's
environment is stored as written, readable by anyone who can read the
template.

`mountDataStore` in a spec is a preference. An operator without
`dataStoreMount` stages files instead. A spec with inputs is rejected only when
the operator has neither a mount nor file transfers.

## Analysis state

`Analysis.state` is one of:

| State        | Meaning                                                | DE job status (reconciler)
|--------------|--------------------------------------------------------|---------------------------------------
| `pending`    | Accepted, not yet placed                               | Submitted
| `starting`   | Placed, containers not yet running (e.g. image pull)   | Submitted, but never overrides Running
| `running`    | Containers running; `ready` says whether it is serving | Running
| `suspending` | A suspend is in progress                               | Running
| `suspended`  | Checkpointed, using no compute                         | Running
| `resuming`   | A resume is in progress                                | Running
| `stopping`   | Being deleted                                          | unchanged
| `completed`  | Exited successfully                                    | Succeeded
| `failed`     | Exited with an error, or could not start               | Failed

Suspension is invisible to the DE: a suspended analysis is still Running from
the user's point of view. Only app-exposer and the operator see the sub-state.

A legacy operator's k8s listing converts to one `Analysis` per Deployment. Its
state comes from the newest pod's phase, and because a legacy listing carries
no readiness, a running pod counts as ready.

## Routes

Every v1 route is relative to `/v1`. The authoritative list is
`openapi.yaml`.

- **Idempotent DELETE.** `DELETE /analyses/{id}` returns 204 even when the
  analysis is already gone.
- **Neutral listing.** `GET /analyses` filters on the fixed set `analysis-id`,
  `external-id`, `username`, `user-id`, `app-id` and `subdomain`. Arbitrary
  label selectors are no longer accepted.
- **Neutral logs.** `GET …/logs` takes a `component` (`app`, `proxy`,
  `transfers`) instead of a container name. The client translates the
  container names that app-exposer's own logs endpoint still accepts.
- **Instances.** `GET …/instances` replaces `/pods`. An instance is a pod on
  vice-operator and an actor on substrate-operator.
- **Launch.** `POST /analyses` takes an `AnalysisSpec` and returns 201 with the
  `Analysis`. It returns 409 when the operator is at capacity, and 422 when the
  spec needs a feature the operator lacks. v1 has no legacy-bundle launch.
- **Suspend and resume.** These return 202, 409 for an invalid state, and 501
  when `features.suspend` is false.

These stay unversioned vice-operator admin extras, outside the contract:
`swap-route`, `regenerate-network-policies`, the loading page, and
`/auth/callback`.

## app-exposer consumers

| Consumer                                  | Uses
|-------------------------------------------|-------------------------------------------------------------------
| Reconciler                                | `ListAnalyses`, mapped through the state table above
| Quota enforcer                            | `ListAnalyses` filtered by `username`
| canonical-url, url-ready, admin url-ready | `ListAnalyses` filtered by `subdomain` (`findAnalysisBySubdomain`)
| async-data                                | `GetAnalysis`
| `FindAnalysis` / `HasAnalysis`            | `GET /v1/analyses/{id}` (200 or 404)
| `/vice/listing*`, describe endpoints      | `Client.Listing`: native on vice-operator, synthesized elsewhere

The k8s-shaped `/vice/listing/{deployments,pods,configmaps,services,routes}`
endpoints are marked deprecated in `api.yml`. For operators other than
vice-operator, app-exposer synthesizes one deployment entry and one pod entry
per analysis, and returns no ConfigMaps, Services, or routes.

The launch-time millicores reservation comes from the analysis container's
resource requirements (`resourcing.Requirements`). It no longer comes from a
locally built Deployment. It still uses app-exposer's defaults rather than the
chosen operator's, because the reservation is recorded before an operator is
picked.

## Removing the legacy API

Once every registered operator answers `/v1/info`, remove:
- the unversioned vice-operator routes;
- `AnalysisBundle` and `POST /analyses` (bundle) / `POST /analyses/spec`;
- the legacy branches in `operatorclient` and `legacy.go`;
- `Capacity.specVersion`.

That also finishes phases 4–6 of
[operator-side-bundle-construction-migration.md](operator-side-bundle-construction-migration.md).
