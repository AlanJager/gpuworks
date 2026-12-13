# Audit Events

Audit events answer who did what, in which tenant, to what, and how it ended ([ADR 0104](../adr/0104-audit-events.md)). This page is their reference: what the table records, when, how it is read, the hash chain's canonical encoding and the export format. The routes that read and verify them are in the [REST API](api.md#audit审计事件), and the command-line verification in the [CLI](cli.md#gpuworks-audit-verify).

## What is recorded

One row is one management write that happened, or one write request that was refused or failed:

| Column | Description |
|---|---|
| `id` | The position on the chain: the head's `id` plus one, written explicitly by the insert |
| `at` | When the row was appended, Unix milliseconds UTC; a refusal written by the queue keeps the time the request was refused |
| `tenant_id` | The tenant of the action: the object's tenant for tenant data, the default tenant for platform data (nodes, storage, settings and the like), and the caller's tenant when the request was refused before an object |
| `actor_kind` | `session` (a console sign-in session), `platform_token` (a platform token), `api_key` (a write on `/v1`), `system` (the platform acting from a closed set of sources), `extension` (an extension acting on its own) |
| `actor_user_id`, `actor_name` | The acting user's id (empty for `system` and `extension`) and their name then, or the name of the system source or extension |
| `on_behalf_of` | The delegate that sent the request for the user: an extension id, `assistant` or `mcp`; empty when the user sent it |
| `action` | The route's action (such as `deployments.delete`, see [Route actions in the REST API](api.md#路由的动作)), the audit-only `auth.sign_in`, `auth.sign_out`, `auth.password`, `auth.display_name` and `audit.trim`, or an extension's `<extension>.<verb>` |
| `object_kind`, `object_id`, `object_name` | The object's kind (`user`, `node`, `deployment`, `audit_event` and so on), its stable id as text and its name then; route-level events and refused requests carry only the id the path gave |
| `result`, `code` | `ok`, `refused` or `failed`; the product code when it is not `ok` (its parameters are not stored) |
| `request_id` | The request id, the same as the access log's `request_id` (`r<8 hex digits>-<sequence>`, unique across restarts and cluster members) |
| `client_addr`, `peer_addr` | The client address, resolved through `trusted_proxies` as the access log and the sign-in throttle resolve it; `peer_addr` is the proxy when a trusted proxy forwarded the request, otherwise empty |
| `credential_ref` | A reference to the credential used: `s:` and 12 hex digits for a session (the same as that session's `auth.sign_in` event), the prefix for a platform token or an API key; never the token or its hash |
| `hash_version`, `prev_hash`, `hash`, `anchor_hash` | The hash chain (below); `anchor_hash` is set only on the anchors a trim leaves |

Never recorded: request bodies and query strings, headers and cookies, tokens, keys, passwords, sign-in tickets, and the subject of an outside identity source.

## When it is recorded

- **Successful writes**: appended in the write's own transaction, committed and rolled back with it. A core route's write that finds nothing to change (a repeated cancel, a batch write whose every item was refused or already done) records nothing, while a successful write of an extension or plugin route always has an event, and the items a batch write's answer refuses get no event of their own. One object has one event; each resource with an identity of its own that a deletion takes with it has one too, in its own tenant: the deployments deleted with a node or a model, the nodes deleted with a Slurm entry, the models deleted with a storage, the versions deleted with an image series, and the series deleted with its last version. The other rows deleted along (a deployment's instances, a node's cards, a storage's model files, a cloud account's instances) get none.
- **Writes whose effect is not in the core database**: RPCs to agents, cloud and cluster APIs, files on a node or a storage, the plugin host, `server.yaml` and the server process itself. Once the effect returned and before the request ends, `ok` (2xx) or `failed` (5xx, or a 4xx after the effect was attempted: the server has begun sending the agent the request's RPC or stream, or part of the effect is done) is appended in a transaction of its own; an effect that completes while the process stops before that append is not recorded. A refusal before sending the effect began, including one after reads sent to an agent only to check the request, is recorded `refused` as below. The object is the one the path gives (such as a node, a storage or a plugin). The same holds for an effect a core route has outside the database before its own write: a node deletion's 4xx after the agent was uninstalled over SSH (`NODE_UNINSTALL_UNCONFIRMED` when the uninstall is not confirmed, or `NODE_IN_USE` when a deployment is found using the node only after it) is recorded `failed`, while a refusal before the uninstall (no saved SSH credentials) is still `refused`.
- **Refused and failed write requests**: a write route's 4xx is recorded as `refused` and its 5xx as `failed`, with the response's product code; a write request whose client goes before the server answers is recorded as `failed` with the code `REQUEST_ABANDONED`. When the write has committed and a later step fails (for example a benchmark cancel whose stop of the execution is not confirmed, answering 503 `BENCHMARK_CANCEL_UNCONFIRMED`), the request has only the write's `ok` event and no `failed` one; a node create is the exception: when the node's server address cannot be saved after the node was made, the server deletes the node and records the request's `failed` (`INTERNAL_ERROR`) in the same transaction. They go through a bounded in-process queue written in a batch at most once a second, rate-limited per actor (the route-level events recorded after successes on write routes have ten times the allowance); when the queue is full or an actor is over its rate the event is dropped and counted in the metric `gpuworks_audit_dropped_total{reason}` (`queue_full`, `rate_limited`, `write_failed`, and `invalid` for an event without an actor or action). Unauthenticated requests (401) and cross-origin refusals are not recorded.
- **Sign-ins and sign-outs**: a successful password or identity-source sign-in records `auth.sign_in`, a sign-out `auth.sign_out`, a change of one's own password `auth.password`, a change of one's own display name `auth.display_name` (the event names the account, never the value; an administrator's change is the route event `users.manage`, and a connector's is an extension event, as its rename is). A failed password sign-in is recorded as `refused` only when the username names an account (`INVALID_CREDENTIALS`, `USER_DISABLED`, `ACCOUNT_LOCKED`, `LOGIN_THROTTLED`).
- **System events**: the first administrator and the pull source rule the startup flag `--model-endpoint` adds, created at startup (`seed`), `gpuworks reset-password` and the experience environment's password changes (`reset_password`), and the trim's anchors (`retention`).
- **Audited reads**: an export and a chain verification each record one event when they end (`audit.read`, `audit.verify`).

Not recorded: GET and other reads, inference on `/v1` and the console's playground, the AI assistant's questions and MCP, and requests computed only in the server such as the deploy form's evaluation.

## Reading

- A platform administrator (an administrator of the default tenant) reads every event and may also filter by client address and credential reference. Where there is only the default tenant, the readers of audit events are the platform administrators, and the two points below about other tenants do not apply.
- Where tenants other than the default exist, a tenant's administrator (action `audit.read`) reads the tenant's events, without `tenant_id`, `peer_addr` or the chain columns.
- In what such a reader sees, when the actor is not an account of the tenant (which only a platform administrator acting on the tenant's resources can be), a reader who is not a platform administrator sees only that a platform administrator acted: `actor_platform_administrator` is true and `actor_user_id`, `actor_name`, `client_addr` and `credential_ref` are empty, and filtering by an `actor_user_id` that is not an account of the tenant finds nothing, as an id nobody has, so the filter cannot tell which platform administrator it was either; in the list, the export and an extension's read through the host alike. The table stores every fact: a platform administrator's reads and exports and the chain's verification see every column.
- Pages go newest first by (`at`, `id`), with an opaque cursor; at most 200 events per page.
- When a tenant has new events, the bus topic `audit_event` carries an event keyed by the tenant's id (reason `appended`); it is only a hint, and readers read the table.

## Retention

The data retention setting's `audit_days` (default 180, 30 to 1825). The leader deletes from the oldest row by `id`, at most 200 rows per transaction, and stops at the first row not yet expired; each batch appends an anchor in the same transaction: action `audit.trim`, the last deleted row as its object (`audit_event`), and that row's `hash` as `anchor_hash`. The chain head is never deleted. The retention status (`audit` in `GET /api/v1/data-retention/status`) reports the row count and an estimated size.

## Hash chain

`hash = SHA-256(prev_hash ‖ enc(row))`. The first row's `prev_hash` is 32 zero bytes, and each later row's `prev_hash` is the previous row's `hash`; after a trim, the first remaining row links to the latest anchor's `anchor_hash`. The whole installation has one chain.

Canonical encoding version 1, `enc`, in order:

1. one version byte: the row's `hash_version` (1);
2. `id`, `at`, `tenant_id`: 8 bytes big-endian two's complement each;
3. `actor_kind`: text;
4. `actor_user_id`: a presence byte, then 8 bytes big-endian when set;
5. `actor_name`: text;
6. `on_behalf_of`: nullable text;
7. `action`: text;
8. `object_kind`, `object_id`, `object_name`: nullable text;
9. `result`: text;
10. `code`, `request_id`, `client_addr`, `peer_addr`, `credential_ref`: nullable text;
11. `anchor_hash`: a presence byte, then the 32 raw bytes when set.

A text is a 4-byte big-endian length and the stored UTF-8 bytes (not normalized; invalid byte sequences and C0 control characters, NUL included, are replaced by U+FFFD before the row is written, so the text in the database and in an export is always valid UTF-8, and a replicated database never cuts it at a NUL); a nullable column starts with a presence byte (0 NULL, 1 a value), so an empty text and NULL encode differently. Version 1 never changes once released; a new column means a new version, which also raises the version of the core marker `audit`.

The chain finds changes made without recomputing it: changing, deleting or swapping a middle row breaks it from that row on. It cannot find the latest rows deleted, a whole stretch recomputed, or the oldest rows deleted and a forged anchor appended; those need a chain head kept outside the database (the head a verification prints, an export, or an extension's signing and forwarding) and a copy.

## Export format

`GET /api/v1/audit-events/export` answers NDJSON, one JSON object per line. A platform administrator's export is in ascending `id` order, a run of consecutive `id`s, each line with the keys:

`id`, `hash_version`, `prev_hash`, `hash` (hex), `at_ms` (the stored `at`), `tenant_id`, `actor_kind`, `actor_user_id`, `actor_name`, `on_behalf_of`, `action`, `object_kind`, `object_id`, `object_name`, `result`, `code`, `request_id`, `client_addr`, `peer_addr`, `credential_ref`, `anchor_hash` (hex); NULL is written as `null`.

The export sends its status first and streams the rows page by page, so whether it reached its end is in the HTTP trailer `Gpuworks-Export-Complete` (`true`/`false`): when a read fails, or the retention trim deletes rows the export has not reached yet, the export ends early rather than leave a gap; what it sent is still a run of consecutive `id`s that verifies, and its `audit.read` event is recorded as `failed`.

An outside tool verifies an export by recomputing each line's `hash` with the encoding above and checking that each line's `prev_hash` is the previous line's `hash`; with the previous export's `to` as the next one's `from`, the next export's first `prev_hash` is the previous export's last `hash`. A tenant's administrator's export holds only the tenant's rows, shaped like the list's items, without the chain columns, and does not verify.

<!-- translation-source-sha256: 8fca5a642c13f4ab3e150c6b0590fdfb2520f9c423c222e233e9aabc5d8c18ea # Audit Events -->

<!-- translation-source-sha256: 91f3ec1344f27c960c7c225818d8b84c98f3630974ce2c519fcb8426d2773821 ## What is recorded -->

<!-- translation-source-sha256: 6037eb49652211f9b683e7467c94cb0b5e571d3e3593e7e19e07bcb37d332014 ## When it is recorded -->

<!-- translation-source-sha256: f7991a503c7a9c70cb63cf53eb013ef2d8515cabedd247d95bf2080000aa0aae ## Reading -->

<!-- translation-source-sha256: 6a6b9200478951d1b9cf1607b0a3e0230dd1b4d982e0579cc885f710ab3227b3 ## Retention -->

<!-- translation-source-sha256: 8ca2d806952f4a9bdfa2c65bfba500bf2aab341bd2602ddc62a0fa0a0ea4c60b ## Hash chain -->

<!-- translation-source-sha256: 91acfd4d34847d36a781b6b03604b6970aac32c991aeba25cc368a328a07bbcf ## Export format -->
