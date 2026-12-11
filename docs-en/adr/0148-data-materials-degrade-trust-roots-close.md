# ADR 0148: Key files come in two tiers: trust roots still close a member, data classes only degrade, and missing bytes fail only the request that uses them, with a retryable code

Date: 2026-12-10 · Status: Proposed

## Background

Members of a control-plane cluster replicate key files among themselves ([ADR 0095](0095-material-references-bind-through-publication.md), [ADR 0115](0115-material-receipts-share-one-grant-per-group.md), [ADR 0120](0120-member-local-data-in-a-cluster.md)). Today every class takes the same path: each source scans its own files, writes them into a manifest, and publishes it after a majority of members acknowledge it; the eligibility proof checks every source's published manifest, the consumer references and the installed files, and any negative finding about any class closes the whole member's business admission (ADR 0109 decision 17).

The writers of data-class files (catalog packages, offline images, benchmark tokenizers, benchmark detail, model logos, batch files) all commit the reference without waiting for the other members to hold the bytes: uploads and imports do not wait for a majority (ADR 0120 product-owner decision 7), and catalog packages are written straight into the local package store by template clone and edit. So "the file is on only some members for now" is a normal state, and the eligibility proof judges it a negative finding. ADR 0095 added exemptions class by class for it (decisions 1, 2, 12, 13 and 14, and the same patch for benchmark input), once more for every new class and every new edge; the rules grew to 17 and the problem keeps arriving one ticket at a time:

- Importing a catalog package, adding or deleting an offline image, or creating a server-origin benchmark on an uploaded tokenizer stops the eligibility proof of all three members at `consumer_references`; with a member down they stay closed until it returns, and if it is lost for good only manual recovery helps. With every member online they close too: receivers answer `MATERIAL_MANIFEST_REFERENCES_NOT_PORTABLE` to any manifest that does not list the new reference yet, the importer's own periodic check judges it (`unpublished catalog-package material`), and the receivers close on "missing material" every pass until the bytes arrive; over 120 s of observation there was no moment when all three members were ready at once, and neither peer received the package (GWKS-1105).
- When a source stops after its pointer commits and before its peers install, a peer holds the bytes only in its canonical copies (`material-replicas/`) and not at the consumer path, and its inventory reports them missing on every pass (11 passes out of 11), never recovering (GWKS-1105).
- When a tokenizer is only on the member that wrote it and that member is lost before it publishes, the other members close on every pass and never recover (GWKS-1098).
- Deleting a benchmark deletes detail files still in the published manifest, and the member closes on missing published bytes (GWKS-869).
- A manifest published during a partition arrives only with the next full send, and the follower becomes ready again about 167 s after the partition heals (GWKS-941).
- The first member's transport policy is rewritten on every admission and revocation and closes it as a negative finding about member-identity material (GWKS-1092, GWKS-884).

The common design flaw: **"is the data complete" and "is the member trustworthy" are measured with the same rule, and both conclude by closing the whole member.** The first is replication progress that heals by itself; only the second is a security boundary. The product owner decided on 2026-12-10: missing or inconsistent data-class material only degrades and never closes a member; only the business request that uses it fails, with a retryable code; trust roots (the master key, member identity and transport, SSH host keys) still close. Uploads and imports still do not wait for a majority (ADR 0120 decision 7 stands).

## Decision

1. **Key files come in two tiers, recorded in the member data registry as part of each class's definition.** Every class in `memberdata` declares its tier, and a new class must declare one; code no longer branches on class names to decide whether something closes.
   - **Trust-root tier**: `master-secret`, `member-identity`, `ssh-host-keys`, `agent-override`. The first three decide whether a member is the member it claims to be, whether it can decrypt the replicated secrets, and which hosts it trusts; `agent-override` decides what runs as root on every GPU node, its only check is the manifest kept in the same directory (`agentbin`'s manifest), and no database row can authorize it. Degrading them silently is a security gap (ADR 0120 decision 7.3). `agent-override` behaves as today: a difference is a negative finding; a ready member has installed every source's published overrides (the proof's `installed_paths`), so `agentbin` falls back to its embedded binary only when no override was put in place, never because one member lacks the bytes and so serves a different program from the others.
   - **Data tier**: `catalog-package`, `runtime-asset`, `offline-image`, `benchmark-input`, `benchmark-detail`, `model-logo`, `batch-file`. Each of their items is named by a row in the replicated database that gives its digest (or is named by content), so a reader can trust the bytes once it has checked the digest: the database is the trust root, and members talk over mutual TLS with pinned fingerprints.
   - **Secrets never leave their member.** The bytes of the master key and of member identity are never copied into `material-replicas/` and never served by a member endpoint; the manifest carries only their paths, sizes and digests. A receiver compares the master key's digest with its own copy (`ReceiveCheckOnly`); member identity is checked only by its own member against its own publication (`ReceiveOwnIdentity`). `GET /_cluster/material-replicas/{digest}` serves only digests of the data tier, `ssh-host-keys` and `agent-override`, and only to current members that are not revoked.
   - **Once SSH host keys move into the replicated database** (ADR 0143, proposed): the `ssh-host-keys` class stays in the append-only class list and in the trust-root tier, but registers no paths; the old `ssh-hostkeys.json` and `compshare-hostkeys.json` are imported once, renamed to `*.imported`, and registered as member-local. The `stats.db` row's reason becomes: the rollups moved into the replicated database, card time and capacity stay on the member. The three rows land in the same change as ADR 0143's implementation. Until then, `ssh-hostkeys.json` is rewritten by this process when it trusts a host on first use (TOFU): the writer keeps the digest it wrote in memory, and when the self-check finds that the current bytes' digest is the one this process last wrote, the difference is pending republication, not a negative finding; any other difference is still a negative finding.

2. **The manifest's class list is unchanged and its files list only the trust-root tier; the eligibility proof covers only the trust-root tier.**
   - The manifest's `Classes` still lists every class, in an order that is member protocol and only appended to; its `Files` hold only trust-root entries. `materialManifestVersion` goes up by one.
   - Publication still needs fresh receipts from a majority (ADR 0095 decision 15), and the proof's `received_manifest`, `installed_paths`, remote check and recheck read only this manifest. Data-tier files enter neither the manifest nor the proof: adding, changing or deleting them changes no member's published pointer.
   - `checkMaterialConsumerReferences` (which today knows the tables of four features: benchmark input, benchmark detail, offline images and catalog packages) is removed from the proof and from the receiver's confirmations, and the code only it produces, `MATERIAL_MANIFEST_REFERENCES_NOT_PORTABLE`, is removed with it. The reads of those four tables move to one place, the "wanted set" of decision 4.
   - **Mixed versions.** Upgrading to the version with this decision requires every member to stop first and then start on the new version, not a rolling mixed run: an old member answers a manifest without the data tier with a refusal code, which ADR 0095 decisions 7 and 8 treat as a negative finding. The new version treats an answer from a different manifest version as unanswered (`pending_undecided`), not as a negative finding.

3. **What still closes a member is a negative finding about the trust-root tier, and membership itself.**
   - Trust-root tier: bytes at a published path missing or different, a digest mismatch, a path that leaves its directory or passes through a link, a file that is not regular or cannot be read; a receiver's coded refusal of a trust-root manifest; a master key that differs from the source's.
   - Membership and transport: `member_absent`, `own_origin_changed`, `origin_registered`, `transport_refresh_refused`, `writer_refused`, and the proof's own expiry and cancellation, unchanged.
   - The close causes `material_probe_rejected`, `material_startup_rejected`, `material_check_rejected` and `material_pass_rejected` keep their names and narrow to "a negative finding about the trust-root tier"; no finding about the data tier produces them.
   - **A file rewritten during a pass is no negative finding (GWKS-884).** Bytes that change between the scan and the persisted copy (`persist_local_digest_mismatch`) make the pass pending, and the next one scans again. "Stable" means: two consecutive passes scan the same bytes (same digest, size and modification time); only stable bytes that differ from the published content are a negative finding. A file unstable for 3 passes in a row becomes a gap `material_unstable` (class, path) in the member's self-report; it neither closes nor publishes.
   - **The first member's transport policy is a trust root, but it is not replicated (GWKS-1092).** A file's class is the most specific registered path that covers it. `gpuworks.db.dqlite/.transport/policy.json` and its writer's temporary files `.transport-policy-*` are registered as a new kind, "a trust root this member derives from the replicated database, not replicated", the same kind as a joined member's `gpuworks.db.join/transport-policy.json`, and stay out of the manifest. Its guard, written in the registry row's reason, is its writer: it is rebuilt from the replicated admissions every second (`RefreshTransportAuthorization`); publishing requires the revision to advance by one, the authority to stay, the source revision not to decrease, revocation tombstones never to be dropped and removed keys to be revoked (`identity.PublishTransportPolicy`); a file on disk that disagrees with the replicated database in an unsafe direction makes the refresh fail and closes the member with `transport_refresh_refused`. When the published manifest is compared with the current scan, both sides take only the entries the current registry counts as trust-root tier. Certificate renewal rewriting `member.pem` stays member identity and is handled in a separate ticket.

4. **The data tier is completed in the background from a "wanted set", and the member missing bytes fetches them itself.**
   - **The wanted set** is a `[]wantedMaterial`, each item a class, the key of its fetch unit and its consumer path. The fetch unit by class:
     | Class | Key | Fetch unit and check |
     |---|---|---|
     | `offline-image` | `offline_blob_sha256` on the row | One file, by digest |
     | `batch-file` | The digest of `batch_file` | One file, by digest |
     | `model-logo` | The content digest in the name | One file, by digest |
     | `benchmark-detail` | The path on the row, resolved to a digest through the holders' replica index | One file, by digest |
     | `benchmark-input` | The digest prefix in the name, resolved to a full digest through the holders | One file, by digest; a prefix that matches two or more digests counts as no holder and logs a warning |
     | `catalog-package`, `runtime-asset` | The package digest on the row (the tree digest of `inferencecatalog.PackageDigest`) | The whole package directory: a holder serves its installed package as an archive stream by package digest, the receiver unpacks it into a staging directory and renames it atomically to the consumer path only when `PackageDigest` recomputes the same; runtime assets come with the package |
   - There is one deriving function, which reads inside a read-only transaction the caller gives (`materialWantedAt(ctx, tx)`), shared by completion, the join baseline, status and backup. Rows of the wrong shape still only warn (ADR 0095 decisions 10 and 12). A member that cannot read the replicated database (no leader, a read timeout) neither derives nor cleans up this pass and keeps the last result.
   - **Holders**: a writer puts the bytes in its own canonical copy (`material-replicas/`) and writes the replica index row, then commits the reference; apart from batch files it does not wait for the other members (`memberdata.Materials.Keep`, a local hold beside `Put`, which waits for a majority; both only through `memberdata.Materials`). The replica index and the receipts in the replicated database are hints of "who may have it" (ADR 0120 decision 1.3), and a reader counts on them only after checking the digest.
   - **Completion**: at every full pass each member compares the wanted set with the files at its consumer paths (every pass, never skipped). What is missing it first installs from its own canonical copies; what it does not have locally either it streams through `fetchMaterialToPath` (`Holder.Fetch`): its own copy first, then each holder by digest, hashing while it receives, and writing atomically at the consumer path after the check. **For every digest the wanted set needs that is in this member's canonical copies, completion also writes this member's replica index row**, however the bytes got there. So when a source stops before its peers install, a peer installs from its own copy first and becomes a holder the other members can find (GWKS-1105). As long as any holder is online and reachable, the member missing the bytes receives them within its next full pass, whether or not the source's pass succeeded or published. Sources no longer push data-tier files in their publication pass. A failed fetch is only logged and counted, and the next pass retries. Why neither peer receives the package in today's all-online import is checked link by link on the same scenario in step 3 of the implementation and recorded in its commit message.
   - **Cleanup of files no longer referenced** follows these rules, and deletes nothing otherwise:
     - a pass whose derivation fails, wholly or in part, cleans up nothing; a failure is never taken as an empty set;
     - when a file is first seen outside the wanted set, only the moment is recorded (in memory); it is deleted only when two consecutive complete derivations leave it out and its modification time is more than one full pass interval before that first sighting, and a new read-only transaction checks once more just before the delete;
     - only final file names at consumer paths are deleted, never staging or temporary names (`.material-stages/`, writers' temporary files);
     - at most 100 files are deleted a pass;
     - canonical copies are cleaned up by the same rules: a digest in no member's wanted set and in no published manifest loses its bytes and this member's replica index row;
     - batch files are deleted only under their own retention rule, ADR 0120 decision 1.6.
     - A writer deleting its own file (such as detail files when a benchmark is deleted) is no negative finding on any member (GWKS-869).
   - **Scale**: each pass reads only the rows changed since the last one (by each table's primary key and update time, with the watermarks kept in memory; a leader change, a restart or a failed derivation starts again from a complete read); a complete read runs at most once every 12 full passes, for cleanup and to catch what incremental reads missed. The deriving queries use indexes, and the implementation checks their `EXPLAIN QUERY PLAN`. The status endpoint reads the last result and never derives it in a request.

5. **A consumer that reads a data-tier file this member lacks first fetches it from a holder within a deadline, and when it cannot, fails with a retryable code; the member keeps serving.**
   - A new code `MATERIAL_NOT_ON_THIS_MEMBER`, params `class` and `digest` (the prefix for a tokenizer, the package digest for a package), written as 503 with `Retry-After`, with en/zh copy. It is returned through ADR 0147's retryable errors (proposed); the read paths of this ADR are implemented after 0147's writer is merged, and this step waits until then.
   - The read paths:
     | Class | Read path | When the bytes are missing |
     |---|---|---|
     | `catalog-package`, `runtime-asset` | Deployment creation, template rendering and asset delivery | Fetch the package; when that fails, this request answers 503 `MATERIAL_NOT_ON_THIS_MEMBER` |
     | `offline-image` | Offline image download, node import | Forward to a holder rather than waiting for the whole fetch (a multi-GB image fetched first would outlast the request deadline); the connection, the first byte and idle time all have deadlines, and when no holder answers, 503 `MATERIAL_NOT_ON_THIS_MEMBER`; the node still checks `offline_blob_sha256` end to end. Completion fetches the whole file separately |
     | `benchmark-input` | Fetching the tokenizer before a server-origin benchmark starts | Fetch; when that fails, wait at most two full pass intervals (retrying once each), and only then fail before sending any request with the persisted failure code `BENCHMARK_TOKENIZER_UNAVAILABLE` (`params.tokenizer_ref`); the run row's reference is not rewritten (ADR 0120 decision 2.4) |
     | `benchmark-detail` | Reading per-request detail | Fetch; when that fails, 503 `MATERIAL_NOT_ON_THIS_MEMBER` |
     | `model-logo` | Reading a logo | Same |
     | `batch-file` | Reading and executing batch files | Unchanged: fetch, and `BATCH_FILE_MEMBER_UNAVAILABLE` when that fails (ADR 0120 decision 1.3) |
   - **Consumers that are not requests**: when controller reconcile or deployment scheduling reads a package whose bytes are missing, it records this code on the resource and retries on the next reconcile, without a terminal failure; the batch executor is unchanged; cluster backup is under Consequences.
   - **No fetch storms**: only one fetch of a digest is in flight per member and the others wait for its result; concurrent fetches from each holder are capped; a failed fetch is cached for 5 seconds, during which the same digest answers the same 503 and `Retry-After` at once; digests that reads asked for go ahead of completion's.
   - A file whose source is lost for good and that no member holds any more keeps answering this code to the requests that use it; uploading or importing the same content again (named by content, so the reference is the same) recovers it.
   - **The fetch guarantee holds for every data-tier class, including classes added later** (such as ADR 0143's batch result segments): when `memberdata.Materials` finds nothing locally it checks its own canonical copies first, then fetches from a holder by the key and checks the bytes; when no reachable member holds them it returns `*memberdata.NotHeldError`, which the consumer maps to its own code, by default `MATERIAL_NOT_ON_THIS_MEMBER` (`BATCH_FILE_MEMBER_UNAVAILABLE` for batch files). A failed fetch never closes the member. `Materials.Fetch` accepts every single-file data-tier class (today it accepts only the classes `Put` uses), and packages go through `Materials.FetchPackage`. A test that walks the data-tier classes of the registry holds this.
   - Business code reads and writes data-tier files only through `memberdata.Materials`, and never decides on the cluster, the tier or the publication state.

6. **A gap is visible information, not a close, and not part of the readiness verdict.** Each member reports the files of its wanted set that it lacks: a count per class and how long the oldest has been missing.
   - The member's self-report and the cluster observation carry a separate field `materials` (the count per class and the oldest age), which `cluster-status` shows; it does not change `Verdict`, it is not a gap in the cluster-status verdict table, and the install, expand and upgrade steps that wait for `Verdict == ready` do not wait for it. Otherwise one file lost for good would keep expansion and upgrades waiting forever, and every upload would flip the verdict back and forth.
   - `readyz` is not affected by the data tier; the metrics are `gpuworks_cluster_material_missing{class}` (the count) and `gpuworks_cluster_material_missing_oldest_seconds{class}` (the oldest age); a gap appearing and clearing each log one line.

7. **Two internal interfaces for joining and replacing members.** Before a joining member enters the control plane it imports a verified baseline of the wanted set at one read point:
   - `materialWantedAt(ctx, tx)`: answers the wanted set (decision 4) inside the caller's read-only transaction, the same one the caller reads membership in;
   - `fetchVerifiedMaterial(ctx, item wantedMaterial)`: fetches the item by its fetch unit from any holder and checks it (one file by digest, a tokenizer resolved by prefix, a package recomputed by package digest).
   - A file of the wanted set that no reachable member holds right now is already a gap of the whole cluster; it does not block the join and becomes a gap of the new member after it joins. Otherwise a file lost for good would forever prevent replacing the lost member (GWKS-1087; confirmed by the product owner on 2026-12-10).

8. **When the proof lacks a source's published manifest, it fetches it by the digest in the pointer on the spot (GWKS-941).** A manifest file is itself stored by digest in the canonical copies of its source and of the members that received it; when the proof finds at `received_manifest` that this member does not have the manifest, it fetches it from a holder, checks the digest and continues, instead of waiting for the source's next full send. When the fetch fails this proof is not ready (no negative finding).

9. **A receiver that stops or withdraws a request itself answers a coded "interrupted", which the sender treats as unreachable (GWKS-1094).** A single-file transfer in progress when the receiver stops or withdraws no longer answers 422, an empty 200 or an uncoded 503; the receiver answers 503 with a new code `MATERIAL_TRANSFER_INTERRUPTED`, which, like the existing `MATERIAL_MANIFEST_INTERRUPTED` of manifest confirmations, is classified as `pending_unreachable`; both have en/zh copy. A receiver refusing an `installed` confirmation logs why (GWKS-741).

## Where each ticket goes

| Ticket | Outcome |
|---|---|
| GWKS-1105 | Decisions 2 and 4 resolve the three scenarios: a member down, every member online (receivers no longer check consumer references, and the data tier is in neither the manifest nor the proof), and bytes held only in canonical copies (completion installs locally first and writes the replica index row, and the other members fetch from it); catalog packages are fetched by package digest |
| GWKS-1098 | Resolved by decisions 2, 4 and 5; at execution a bounded wait, then failure with `BENCHMARK_TOKENIZER_UNAVAILABLE` |
| GWKS-869 | Resolved by decisions 2 and 4 |
| GWKS-1055 | The test changes to: no member closes, and every member holds the tokenizer within a bounded number of full passes (decision 4); it no longer asserts that every member received it after one source pass |
| GWKS-1092 | Decision 3: the policy file is a trust root that is not replicated, guarded by its writer and `transport_refresh_refused`; the comparison takes only the current trust-root tier |
| GWKS-884 | Decision 3: a rewrite during a pass is pending, and "stable" is defined and bounded |
| GWKS-1076 | Still open. The ticket's title says the restored seed member keeps its old voters and stops at `received_manifest`; in one log the restored seed fails to publish a new manifest on the policy file's `persist_local_digest_mismatch`, which is only a hypothesis. Step 2 of the implementation reproduces and locates it with the restore test on its own, and until that is confirmed it is under no decision of this ADR |
| GWKS-941 | Decision 2 makes pointers change less, decision 8 removes the wait |
| GWKS-1094, GWKS-741 | Decision 9, a small change each |
| GWKS-1070 | Not about material tiers: it is the forwarding of offline-package downloads through the member that holds the directory (the forwarding path of GWKS-762). Fixed separately under the same rule as the offline image row of decision 5: deadlines on the connection, the first byte and idle time, and 503 with `Retry-After` when the holder does not answer |
| GWKS-1093 | Deferred: without the data tier the proof has fewer steps; after implementation the standard tier's renewal assumption is re-checked against measurements, and the timing constants change only if it is still exceeded |
| GWKS-966 | Not about material tiers: a proof canceled by a leader change is an interruption, not a failure, and is fixed separately under the proof's own cancellation rules, after ADR 0146 is implemented and on its structure |

## Earlier decisions reversed or narrowed

- **ADR 0095**: decision 3 (negative findings) holds for the trust-root tier only; decisions 1, 2, 13 and 14, the class-by-class "pending" exemptions of the 2026-12-05 and 2026-12-07 addenda, and step 2 of decision 5 (offline images, benchmark files and catalog packages entering the manifest with the reference coverage check) are withdrawn for the data tier, which no longer has publication or pending states; decision 6 loses `MATERIAL_MANIFEST_REFERENCES_NOT_PORTABLE`; decision 7 applies to the trust-root manifest only; decision 8 (mixed versions need no protocol version) does not hold for this version, see "Mixed versions" in decision 2; the "findings from the replicated row alone" of decision 12 become the warnings of decision 4; the 2026-12-05 addendum's "managed tokenizers keep every check" is withdrawn; decisions 15, 16 and 17 apply to the trust-root manifest only.
- **ADR 0109 decision 17**: "for key files only a negative finding closes business admission" narrows to negative findings about the trust-root tier.
- **ADR 0120**: decision 2.3 gains what happens when the fetch fails (the benchmark input row of decision 5's table); decision 7.2, "`Materials.Put` waits for a majority", stays for batch files, and the other data-tier classes use the new `Materials.Keep`, with the budget `material_holds_outside_materials` unchanged; decision 7.4's test still requires every class to be inventoried, backed up and restored, with the data tier's backup semantics under Consequences; decision 1's batch file holding rule and decision 7 are unchanged.
- **ADR 0115**: canonical copies and the replica index gain one use (holder hints for the data tier) and one cleanup rule (decision 4); the master key and member identity no longer enter canonical copies.
- **ADR 0137 decision 9**: "a completed join always has its materials" becomes: a completed join always has the trust-root tier, and every data-tier file of the wanted set that a reachable member held at the time of the join.

**Tests whose expectations change** (listed one by one in the implementing commits, each with the decision it follows, under "when a check fails, fix the code or data, not the check"): the cases about data-tier pending states and consumer references in `material_detail_reference_test`, `material_inventory_test`, `material_manifest_refusal_test`, `material_member_pending_test`, `material_proof_failure_test` and `material_replication_restart_fixture_test`; `material_tokenizer_reference_dqlite_test` (GWKS-1055); the cases in `closed_material_*` where a data class closes a member. The budgets `material_row_reads_outside_rows` and `material_holds_outside_materials` are not relaxed.

## What business code no longer needs to know

- Whether its files are "published", "pending", "read back" or "withdrawn", and the per-class exemptions;
- That the eligibility proof reads its tables (`checkMaterialConsumerReferences` is removed);
- Whether a write waits for the other members, and who fetches missing bytes: the writer writes the canonical copy and the replica index row through `memberdata.Materials.Keep` (`Put` for batch files) and then commits the reference; the reader fetches through `memberdata.Materials`, and returns the code when it cannot.

Adding a data-tier file takes only: registering its path and class in the registry (the tier comes with the class), writing through `Keep` or `Put`, reading through the fetch interface, and one line in the wanted-set derivation.

## Trade-offs

- **Degrade, or commit the reference only after a majority holds the bytes.** Waiting for a majority guarantees that no reference precedes durable bytes, but costs one more transfer between members on every upload, which decision 7 already declined; and it only narrows the window, without handling a source lost before the majority. Degrading puts the cost on the requests that use that one file.
- **The member missing bytes fetches them, or the source pushes them.** Pushing needs the source's pass to succeed; when the source is down, lost or stuck at another step, the other members cannot complete each other either (in the all-online import neither peer received the package within 120 s). Fetching by the wanted set converges as long as one holder is online, independent of the source.
- **`agent-override` in the trust-root tier, or a database row that authorizes it.** A row would be a new persisted fact (digest, name, writer) and would need an operator action to write it; today an override is put in place as a file. The trust-root tier keeps today's behaviour and adds no fact.
- **One code, or one per cause.** Not yet arrived and lost for good look the same to the reader, and the user can do the same about both (retry later or upload again), so there is one retryable code; a permanent loss shows as the gap's age.
- **Split the manifest in two, or keep only trust roots.** Once the data tier has no publication semantics, all its manifest would say is "who has what", which the replica index already answers.
- **Whether the trust-root manifest still needs the whole publication machinery.** After this ADR the manifest holds only the master key (compared only), each member's own identity (never installed by receivers), `ssh-host-keys` and `agent-override`. Once ADR 0143 moves host keys into the replicated database, a master-key fingerprint row in the replicated database plus each member's identity checks (its certificate against its admission row) could replace majority receipts, `received_manifest` and `installed_paths`, which are where GWKS-1092, 884, 1076, 941, 966 and 1093 come from. This ADR does not take that step: `agent-override` still needs a basis that is the same on every member, and host keys are still files. A separate ADR weighs it after ADR 0143 is implemented.

## Consequences

- No change to the data tier changes a member's business admission; with every member online a new file reaches every member within one full pass, and service continues meanwhile.
- When a source is lost for good, only the requests that use files only it held fail, with a code; the other members keep serving, and replacing a member does not need those files to be complete.
- A cluster backup first fetches data-tier files this member lacks, within a deadline; what is still missing stays out of the archive and is listed one by one in the command's output (class, key, `MATERIAL_NOT_ON_THIS_MEMBER`), and the backup does not fail because of it; a restore from it does not refuse because of it, and completion fetches the files after the restore.
- The proof checks fewer files and takes less time.
- The trust-root tier behaves as before; the bytes of the master key and member identity no longer leave their member.
- New: the codes `MATERIAL_NOT_ON_THIS_MEMBER`, `MATERIAL_TRANSFER_INTERRUPTED` and `BENCHMARK_TOKENIZER_UNAVAILABLE`, the self-report gap `material_unstable`, the metrics `gpuworks_cluster_material_missing` and `gpuworks_cluster_material_missing_oldest_seconds`, each with en/zh copy; removed: the code `MATERIAL_MANIFEST_REFERENCES_NOT_PORTABLE`.

## Test plan

- Registry: every class declares a tier and there are only two tiers; removing a class's tier fails the test. The fetch guarantee: for every data-tier class in the registry, with the bytes missing locally and no holder, the fetch returns `*memberdata.NotHeldError` and never closes the member.
- Outcome set: in unit tests every finding about the data tier (missing, digest mismatch, not listed by a manifest, reference out of bounds, row of the wrong shape) closes no member; the same findings about the trust-root tier (including `agent-override`) all close.
- Replica endpoint: digests of the master key and member identity answer other members 404 and are not in `material-replicas/`; a revoked member is refused any digest.
- Three members, the real database helper, strict mode (`make test-dqlite-engine`), with the GWKS-1105 reproduction as the scenario:
  - With every member online, import a catalog package and add an offline image: no member closes, and all three hold the files within a bounded number of full passes;
  - The source stops after the reference commits, after the bytes reached B, and before B installs and writes its replica index row: B installs from its own copy, C fetches from B within a bounded number of passes, and no member closes;
  - With one member down, import a catalog package, add and delete offline images, and create a benchmark on an uploaded tokenizer: the online members do not close and converge among themselves; the stopped member completes within a bounded number of passes after it returns;
  - A tokenizer on one member only, that member lost for good: the other members do not close, and a benchmark referencing it fails with `BENCHMARK_TOKENIZER_UNAVAILABLE` after the bounded wait;
  - Trust roots: rewriting a member's identity file, master key or agent override still closes it;
  - Admitting and revoking members rewrites the first member's transport policy and it does not close; tampering with the policy file closes it with `transport_refresh_refused` (GWKS-1092);
  - A follower is ready within one proof interval after its partition heals (GWKS-941).
- Cleanup: nothing is deleted when the derivation fails; a file whose reference commits after its first sighting is not deleted; staging and temporary files are not deleted; the per-pass cap holds.
- Read paths: for every class, with the bytes missing locally and a holder present, fetch and serve; with no holder, 503, `MATERIAL_NOT_ON_THIS_MEMBER`, `Retry-After` and the exact wire JSON; concurrent reads of one digest start one fetch; offline image forwarding to a holder that accepts the connection and does not answer answers 503 within its deadline.
- Mutants (each in a separate scratch worktree, deleted afterwards), each with the test that must catch it:
  - m1 a data-tier finding still closes the member → the outcome-set unit test and the all-online import;
  - m2 completion installs from its own copy without writing the replica index row → the scenario where the source stops before B installs (C does not converge);
  - m3 cleanup takes a failed derivation as an empty set → the cleanup unit test "nothing is deleted when the derivation fails";
  - m4 cleanup without the grace period → the cleanup unit test "a reference committed after the first sighting";
  - m5 the replica endpoint serves a member-identity digest → the replica endpoint test;
  - m6 skipping the derivation also skips the local disk comparison → the completion unit test "a file deleted locally is restored on the next pass".
- Scale: a fleet case with many benchmark details (100,000 rows), offline images and catalog packages (1,000 each), with RSS and CPU budgets; the churn case at `GPUWORKS_FLEET_NODES=200` compares server CPU-seconds with the state before the change; the deriving queries' `EXPLAIN QUERY PLAN` shows no full-table sort.

## Implementation steps

1. Tiers in the registry, the new kind and their tests; the registry rows and the scan rule of GWKS-1092; GWKS-884; the master key and member identity stay out of canonical copies, and the replica endpoint is limited by tier and member state. With ADR 0143's implementation: `ssh-host-keys` registers no paths, `*.imported` is registered as member-local, the `stats.db` row's reason; until then, the rule for this process's own rewrites of `ssh-hostkeys.json`.
2. The manifest lists only the trust-root tier and its version goes up; the proof and the receiver drop the data tier and the consumer reference check; the close causes narrow; GWKS-1076 is reproduced and located on its own with the restore test.
3. The wanted set, completion (including the replica index rows) and cleanup, `Materials.Keep`, `Materials.FetchPackage` and the package archive endpoint, the two interfaces for joining; the reason neither peer receives the package in the all-online import, checked link by link.
4. Read paths and `MATERIAL_NOT_ON_THIS_MEMBER` (after ADR 0147's retryable writer is merged), single flight, the concurrency cap and the short negative cache, the bounded wait and `BENCHMARK_TOKENIZER_UNAVAILABLE` for benchmark tokenizers, the backup's fetch and missing list.
5. Gap information: self-report, cluster observation, `cluster-status`, metrics and log.
6. GWKS-941, GWKS-1094, GWKS-741, GWKS-1070, GWKS-966; GWKS-1093 checked against measurements.
7. Docs: the control-plane cluster explanation, the benchmark and API references; when this ADR is accepted, the status lines of ADR 0095, 0109, 0115, 0120 and 0137 note the decisions it narrows.

<!-- translation-source-sha256: fd55c09040a9cad2bde86ef0f29374efb215216a708277b130383571480956c1 # ADR 0148: Key files come in two tiers: trust roots still close a member, data classes only degrade, and missing bytes fail only the request that uses them, with a retryable code -->

<!-- translation-source-sha256: 81da763041ebf11a72ef20c332797866a57026930d9c3bad6a3bf9b9dfc112aa ## Background -->

<!-- translation-source-sha256: 056ce9182d9f92b7e164d1833c0eaffc23c11f9b86ef8fb2a8eeb39000d19d5a ## Decision -->

<!-- translation-source-sha256: f17030aaa43a0c5caef336ec9de514617464805535b54b054a04d8ee26678a9b ## Where each ticket goes -->

<!-- translation-source-sha256: b79c98f2c3638310a9c5f231495e1d0fe2e3770102a0165b3ab443b0176c0219 ## Earlier decisions reversed or narrowed -->

<!-- translation-source-sha256: 67069345d38b8763d58b0d167d09f3d86fe92d827298df50fe960095411c462b ## What business code no longer needs to know -->

<!-- translation-source-sha256: bcdbc19f94703fa3aedd0886dcbb98006475492d692f2d787b2cb8da3a11df9a ## Trade-offs -->

<!-- translation-source-sha256: 1822f26693ecdfdec3d97535ad88a004519a80609a0ebb9096f057eca105f7cd ## Consequences -->

<!-- translation-source-sha256: 2a76d2c789b30d5f2348fe0794272b353de5953a2d4c9a9dbb13e84efc7141da ## Test plan -->

<!-- translation-source-sha256: 4cbe1abaeb3ae516fe92ae5d01f9ad7b85598e10f6b1aec11166aaff57e9467d ## Implementation steps -->
