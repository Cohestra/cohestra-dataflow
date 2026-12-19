# Backend Compatibility Contracts

This inventory is the frozen frontend/POC contract for the Go cutover. Unless a
route explicitly returns a redirect, successful responses are JSON with
`Content-Type: application/json; charset=utf-8`. Errors are
`{"error":"message"}`. JSON request bodies are limited to 5 MiB. Authenticated
Errors use `{"error":"message","code":"ERR_*","details":{...}}`; `code` and
`details` are omitted when not applicable, and unexpected server details are
never returned. Routes accept `Authorization: Bearer <JWT-or-API-token>`; browser refresh auth
uses the existing HttpOnly refresh cookie. CORS permits the configured
`APP_URL`, credentials, `Authorization`, and `Content-Type`. OAuth callbacks
validate signed state and redirect to the existing frontend connector routes.
OIDC login sends a `nonce` and verifies the returned ID token's signature
against the issuer's `jwks_uri` (RS/PS/ES algorithms only), plus `iss`, `aud`,
`azp`, `sub`, `exp`, `iat` and the nonce; the discovery document must name the
configured `OIDC_ISSUER`. Failures redirect to `/login?error=oidc_token`.
Refresh tokens rotate atomically: only one request can redeem a token. A token
redeemed less than 10 seconds ago (two tabs refreshing at once) gets 401
without side effects; an older one is treated as stolen and revokes every
session of that user. `POST /api/auth/forgot-password` always answers
`{"ok":true}` and emails a single-use, one-hour link to `/reset-password`
(at most one a minute per account). `POST /api/auth/reset-password`
(`{"token","password"}`) sets the password, marks the email verified and
revokes all refresh tokens.
The Razorpay webhook consumes the unmodified request bytes and validates
`X-Razorpay-Signature` before decoding JSON.

Pipeline webhook triggers (`POST /api/hooks/{path}`) verify
`X-Signature-Sha256`: the hex HMAC-SHA256 of `"<X-Signature-Timestamp>.<raw
body>"` under the trigger's signing secret, where the timestamp is Unix seconds
within 5 minutes of the server clock. A repeated delivery (same signature) is
rejected with 409. A delivery with an `Idempotency-Key` header that already
started a run returns 200 with that run's `executionId` and `duplicate: true`
(409 while the first delivery is still being processed); a delivery that fails
before starting a run can be retried. Body-only signatures are accepted only with
`WEBHOOK_LEGACY_SIGNATURES=true`. Signing secrets are write-only: API responses
return `trigger.secret` blank with `secretSet: true`, and saving a version with
a blank secret keeps the previous one. Secrets shorter than 16 characters or
placeholders such as `change-me` are rejected, and a path already active in
another workspace cannot be activated or promoted.

Public lookups that run before a tenant is known (webhook triggers, payment
webhooks, OAuth invitations, OpenLineage keys) go through `SECURITY DEFINER`
resolvers so they work under row-level security as `dataflow_app`. Runs and
logs (`/api/executions...`) need the same pipeline role as the pipeline: viewer
to read, editor to retry or control. The monitoring overview only counts and
lists pipelines the caller can view (workspace owners see all). Saving a new version of an existing
pipeline key needs editor access to its latest version, and carries that
version's sharing forward.

Public/operational routes:

- `GET /health`, `GET /metrics`
- `POST /api/auth/register`, `POST /api/auth/login`, `POST /api/auth/refresh`, `POST /api/auth/logout`, `POST /api/auth/forgot-password`, `POST /api/auth/reset-password`
- `GET /api/auth/google`, `GET /api/auth/google/callback`, `GET /api/auth/oidc`, `GET /api/auth/oidc/callback`, `GET /api/auth/accept-invite`
- `POST /api/billing/webhook`, `POST /api/hooks/{path}`, `POST /api/openlineage`
- `GET /api/analytics/shared/{token}`

Authenticated control-plane routes:

- `GET /api/auth/me`
- `GET /api/edition`, `PUT /api/edition/features/{feature}`, `GET /api/edition/audit-export`
- `GET /api/alerts`, `POST /api/alerts/{id}/acknowledge`, `POST /api/alerts/{id}/resolve`, `POST /api/alerts/{id}/retry-notification`
- `GET|POST /api/team/invitations`, `DELETE /api/team/invitations/{email}`, `GET /api/team/members`, `PATCH|DELETE /api/team/members/{id}` (owner only; refuses to remove or demote the last owner), `GET|POST /api/team/tokens`, `DELETE /api/team/tokens/{id}`
- `GET|POST /api/pipelines`, `GET /api/pipelines/{rowId}`, `POST /api/pipelines/{rowId}/activate`, `POST /api/pipelines/{rowId}/run`, `POST /api/pipelines/{rowId}/promote`, `POST /api/pipelines/{rowId}/stage`
- `POST /api/pipelines/{rowId}/backfills/plan`, `GET|POST /api/pipelines/{rowId}/backfills`, `DELETE /api/pipelines/{rowId}/backfills/{jobId}`, `POST /api/pipelines/{rowId}/backfills/{jobId}/retry`
- `GET|POST /api/pipelines/{rowId}/access`, `DELETE /api/pipelines/{rowId}/access/{userId}`
- `POST /api/pipelines/lineage/openlineage`, `POST|DELETE /api/pipelines/lineage/openlineage-key`, `GET /api/pipelines/lineage/changes`, `GET /api/pipelines/lineage/workspace`
- `GET /api/executions`, `GET /api/executions/logs`, `GET /api/executions/monitoring/overview`, `GET /api/executions/{id}`, `GET /api/executions/{id}/status`, `GET /api/executions/{id}/trace`, `POST /api/executions/{id}/retry`, `POST /api/executions/{id}/{pause|resume|cancel}`
- `GET /api/connectors/catalog`, `GET|POST /api/connectors`, `DELETE /api/connectors/{connectionId}`, `POST /api/connectors/{connectionId}/refresh`, `POST /api/connectors/{connectionId}/test`, `GET|PUT|DELETE /api/connectors/{connectionId}/cdc`
- `GET /api/connectors/google/auth`, `GET /api/connectors/google/callback`, `GET /api/connectors/google/spreadsheets`, `GET /api/connectors/google/spreadsheets/{id}/sheets`, `GET /api/connectors/google/spreadsheets/{id}/sheets/{name}/preview`, `GET /api/connectors/google/drive/folders`, `GET /api/connectors/google/drive/files/{id}/preview`
- `GET /api/connectors/microsoft/auth`, `GET /api/connectors/microsoft/callback`, `GET /api/connectors/microsoft/drives`, `GET /api/connectors/microsoft/drives/{driveId}/items`, `GET /api/connectors/microsoft/workbooks/{itemId}/sheets`, `GET /api/connectors/microsoft/workbooks/{itemId}/sheets/{name}/preview`
- `POST /api/connectors/zendesk/auth`, `GET /api/connectors/zendesk/callback`, `GET /api/connectors/zendesk/resources`
- `GET /api/analytics/datasets`, `GET /api/analytics/datasets/{name}/schema`, `GET /api/analytics/datasets/{name}/rows`, `POST /api/analytics/query`, `GET|POST /api/analytics/dashboards`, `GET|PUT|DELETE /api/analytics/dashboards/{id}`, `POST /api/analytics/dashboards/{id}/share`, `GET /api/analytics/dashboards/{id}/shares`, `DELETE /api/analytics/dashboards/{id}/shares/{hash}`
- `POST /api/ai/generate`, `POST /api/ai/refine`
- `GET /api/billing/usage`, `POST /api/billing/orders`, `GET /api/billing/history`

Temporal activity names are exactly `prepareScheduledExecution`,
`fetchSourcePage`, `commitSourceCursors`, `commitDedupeKeys`, `dispatchNode`,
`mergeRefs`, `evalEdgeCondition`, and `markExecution`. Workflow name remains
`DynamicDAGWorkflow`; workflow queues remain `dynamic-dag-{test,prod}` and
activity queues remain `dynamic-activities-{test,prod}`. Signals remain
`pause`, `resume`, and `cancel`; query name remains `status`.

Canonical JSON examples, including `PipelineDefinition`, activity inputs,
`DataRef`, `NodeResult`, connector manifest, and AES-GCM bytes, live in
`tests/contracts/backend-wire.json`.

A `DataRef` of type `chunked` carries no data itself: `chunks` lists ordinary
refs (`inline`, `pg`, `s3`) whose record arrays are read in order as one array,
and `sizeBytes`/`recordCount` are their totals. `mergeRefs` returns one for a
concat whose inputs total more than `MAX_PAYLOAD_BYTES`, which is how source
pages reach the next step. Each part stays under the limit. `dispatchNode` runs
per-record transforms and row sinks once per part and returns their outputs as
a `chunked` ref; other steps read the whole input, which the limit still caps.
Parts are never themselves chunked. Activity workers that predate this type fail on it,
so upgrade them together.

## Node activity policies

New workflow executions honor node `timeoutSec` as each activity attempt's
start-to-close timeout, including every source page and source-page merge.
`retry.maximumAttempts: 1` disables automatic retries. Omitted/null optional
values, including an empty `retry` object, retain the existing ten-minute
timeout and five-attempt policy. Execution bookkeeping retains these defaults;
a node override does not change parallel siblings. The heartbeat timeout is
lowered when necessary to fit the node timeout.

Explicit values must be positive integers: `timeoutSec` cannot exceed
9,223,372,036 seconds (Go duration range), and `maximumAttempts` cannot exceed
2,147,483,647 (Temporal's signed 32-bit field). Zero does not request unlimited
retries. Save, execution admission and schedule creation reject invalid values.
Explicit node policies are supported only by the `workflow` engine; other
engines reject them instead of silently ignoring them.

The `node-activity-policy-v1` Temporal version marker preserves the old global
options for existing histories, including previously ignored node settings.
Rollout must retain this compatibility branch while old histories remain
replayable. Pause/cancel behavior is unchanged by this policy increment.


## Pipeline size limits

Saving a version (`POST /api/pipelines`) and activating, running or promoting
a stored one reject a definition over any of these limits with `400` and an
`error` naming the limit, so a graph too large for one Temporal history never
starts. The re-check covers versions saved before the limits existed or under
a higher setting. Each limit is a per-deployment environment variable on the
API; `0` leaves that limit unenforced:

| Limit | Variable | Default |
|---|---|---|
| Nodes | `MAX_PIPELINE_NODES` | 500 |
| Edges | `MAX_PIPELINE_EDGES` | 1000 |
| Outgoing edges per node | `MAX_FANOUT` | 50 |
| JSON size of one node's `config` | `MAX_PIPELINE_CONFIG_BYTES` | 65536 |
| `concurrency.maxParallelNodes` | `MAX_PIPELINE_MAX_PARALLEL` | 100 |
| Source `ingestion.pageSize` | `MAX_PIPELINE_NODE_PAGE_SIZE` | 100000 |

`GET /api/pipelines/limits` returns them for any signed-in member as
`{"maxNodes", "maxEdges", "maxFanout", "maxConfigBytes", "maxParallelNodes",
"maxPageSize"}` (`0` is unlimited). The pipeline builder shows node and edge
counts against them, and Save, Activate and Run stay disabled while the draft
is over any of them, naming the limit.

Triggered runs are checked too: a webhook, retry or backfill of an active
version that is over a limit fails with the same `400` (a backfill partition
is marked failed with it), and an event or asset event is rejected once and
audited as `pipeline.event_rejected` instead of being retried. Backfills read
at least 10000 rows a page but never more than `MAX_PIPELINE_NODE_PAGE_SIZE`.
Cron runs are the exception: Temporal starts them from the copy saved at
activation, so a cron pipeline over a lowered limit keeps running on its
schedule until a version within the limits is activated in its place.

## Reserved agent node contract (B1)

`tests/contracts/agent-pipeline.json` is the shared TypeScript/Go wire fixture.
Agent nodes pin a UUID `agentId` and positive safe-integer `agentVersion`, use
`type: agent` / `activityType: agent.run`, and accept exactly one predecessor.
`inputBinding` requires `mode: batch`, unique nonempty literal top-level `fields`
(no dotted paths, bracket paths or templates), and integer `maxRecords` from 1 to 100.
Only the workflow engine supports this contract. Unknown configuration fields,
including credentials, instructions and model tags, are rejected.

B1 reserves this shape only: saves, runs, activation and promotion reject agent
pipelines until the B3 child workflow is implemented. There is no enable flag or
catalog entry. `ValidateAgentNodes` checks the reusable shape;
`ValidateAgentAdmission` enforces the temporary execution boundary. Future runtime
preparation must validate immutable version ownership, input/output schemas,
every projected field, and byte/record limits before any model or tool call.
Data-only pipeline admission remains unchanged.

Direct Temporal starts and scheduled preparation also reject reserved agents
under the `agent-admission-v1` version marker; older histories retain their
original behavior. Stored/imported definitions are checked before backfill job
creation or webhook payload storage. The database CI job tests these entry
points against PostgreSQL as well as running the workflow admission regression.
