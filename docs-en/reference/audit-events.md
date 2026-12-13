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
| `on_behalf_of` | The agent that sent the request for the user: an extension id, `assistant` or `mcp`; empty when the user sent it |
| `action` | The route's action (such as `deployments.delete`, see [Route actions in the REST API](api.md#路由的动作)), the audit-only `auth.sign_in`, `auth.sign_out`, `auth.password` and `audit.trim`, or an extension's `<extension>.<verb>` |
| `object_kind`, `object_id`, `object_name` | The object's kind (`user`, `node`, `deployment`, `audit_event` and so on), its stable id as text and its name then; route-level events and refused requests carry only the id the path gave |
| `result`, `code` | `ok`, `refused` or `failed`; the product code when it is not `ok` (its parameters are not stored) |
| `request_id` | The request id, the same as the access log's `request_id` (`r<8 hex digits>-<sequence>`, unique across restarts and cluster members) |
| `client_addr`, `peer_addr` | The client address, resolved through `trusted_proxies` as the access log and the sign-in throttle resolve it; `peer_addr` is the proxy when a trusted proxy forwarded the request, otherwise empty |
| `credential_ref` | A reference to the credential used: `s:` and 12 hex digits for a session (the same as that session's `auth.sign_in` event), the prefix for a platform token or an API key; never the token or its hash |
| `hash_version`, `prev_hash`, `hash`, `anchor_hash` | The hash chain (below); `anchor_hash` is set only on the anchors a trim leaves |

Never recorded: request bodies and query strings, headers and cookies, tokens, keys, passwords, sign-in tickets, and the subject of an outside identity source.

## When it is recorded

- **Successful writes**: appended in the write's own transaction, committed and rolled back with it.
- **Refused and failed write requests**: a write route's 4xx is recorded as `refused` and its 5xx as `failed`, with the response's product code. They go through a bounded in-process queue written in a batch at most once a second, rate-limited per actor; when the queue is full or an actor is over its rate the event is dropped and counted in the metric `gpuworks_audit_dropped_total{reason}` (`queue_full`, `rate_limited`, `write_failed`). Unauthenticated requests (401) and cross-origin refusals are not recorded.
- **Sign-ins and sign-outs**: a successful password or identity-source sign-in records `auth.sign_in`, a sign-out `auth.sign_out`, a change of one's own password `auth.password`. A failed password sign-in is recorded as `refused` only when the username names an account (`INVALID_CREDENTIALS`, `USER_DISABLED`, `ACCOUNT_LOCKED`, `LOGIN_THROTTLED`).
- **System events**: the first administrator created at startup (`seed`), `gpuworks reset-password` and the experience environment's password changes (`reset_password`), and the trim's anchors (`retention`).
- **Audited reads**: an export and a chain verification each record one event when they end (`audit.read`, `audit.verify`).

Not recorded: GET and other reads, inference on `/v1` and the console's playground, the AI assistant's questions and MCP, and requests computed only in the server such as the deploy form's evaluation.

## Reading

- A tenant's administrator (action `audit.read`) reads the tenant's events, without `tenant_id`, `peer_addr` or the chain columns; a platform administrator reads every tenant's and may also filter by client address and credential reference.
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

A text is a 4-byte big-endian length and the stored UTF-8 bytes (not normalized; an invalid byte sequence is replaced by U+FFFD before the row is written, so the text in the database and in an export is always valid UTF-8); a nullable column starts with a presence byte (0 NULL, 1 a value), so an empty text and NULL encode differently. Version 1 never changes once released; a new column means a new version, which also raises the version of the core marker `audit`.

The chain finds changes made without recomputing it: changing, deleting or swapping a middle row breaks it from that row on. It cannot find the latest rows deleted, a whole stretch recomputed, or the oldest rows deleted and a forged anchor appended; those need a chain head kept outside the database (the head a verification prints, an export, or an extension's signing and forwarding) and a copy.

## Export format

`GET /api/v1/audit-events/export` answers NDJSON, one JSON object per line. A platform administrator's export is in ascending `id` order, a run of consecutive `id`s, each line with the keys:

`id`, `hash_version`, `prev_hash`, `hash` (hex), `at_ms` (the stored `at`), `tenant_id`, `actor_kind`, `actor_user_id`, `actor_name`, `on_behalf_of`, `action`, `object_kind`, `object_id`, `object_name`, `result`, `code`, `request_id`, `client_addr`, `peer_addr`, `credential_ref`, `anchor_hash` (hex); NULL is written as `null`.

An outside tool verifies an export by recomputing each line's `hash` with the encoding above and checking that each line's `prev_hash` is the previous line's `hash`; with the previous export's `to` as the next one's `from`, the next export's first `prev_hash` is the previous export's last `hash`. A tenant's administrator's export holds only the tenant's rows, shaped like the list's items, without the chain columns, and does not verify.

<!-- translation-source-sha256: 8fca5a642c13f4ab3e150c6b0590fdfb2520f9c423c222e233e9aabc5d8c18ea # Audit Events -->

<!-- translation-source-sha256: 60215ecc003bb40a16d6dcb57c3972a5c57cac487a4e6fbbae1f6560c03de872 ## What is recorded -->

<!-- translation-source-sha256: 593db39cd56f966c9afb5b2492434f58de3486db3d1d3409afcecae7fec4d0d3 ## When it is recorded -->

<!-- translation-source-sha256: 1bd74ff11056bfe85401321eb71b78c8a3ecd3026a6b200d9dcf50805040c1e5 ## Reading -->

<!-- translation-source-sha256: 6a6b9200478951d1b9cf1607b0a3e0230dd1b4d982e0579cc885f710ab3227b3 ## Retention -->

<!-- translation-source-sha256: 79efd05349f0f4c0a517fc108d6ce474a95e27dd1e30ffe6667859c9deb4fd28 ## Hash chain -->

<!-- translation-source-sha256: 2481dc75e1a5bc9214028b7758bfc1746f0edb2e65bd0f9b18e3687a2ea45064 ## Export format -->
