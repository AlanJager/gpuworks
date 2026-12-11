# ADR 0148: Key files come in two tiers: trust roots still close a member, data classes only degrade, and missing bytes fail only the request that uses them, with a retryable code

Date: 2026-12-10 · Status: Proposed

## Background

Members of a control-plane cluster replicate key files among themselves ([ADR 0095](0095-material-references-bind-through-publication.md), [ADR 0115](0115-material-receipts-share-one-grant-per-group.md), [ADR 0120](0120-member-local-data-in-a-cluster.md)). Today every class takes the same path: each source scans its own files, writes them into a manifest, and publishes it after a majority of members acknowledge it; the eligibility proof checks every source's published manifest, the consumer references and the installed files, and any negative finding about any class closes the whole member's business admission (ADR 0109 decision 17).

The writers of data-class files (catalog packages, offline images, benchmark tokenizers, benchmark detail, model logos, agent overrides, batch files) all commit the reference without waiting for the other members to hold the bytes: uploads and imports do not wait for a majority (ADR 0120 product-owner decision 7), and catalog packages are written straight into the local package store by template clone and edit. So "the file is on only some members for now" is a normal state, and the eligibility proof judges it a negative finding. ADR 0095 added exemptions class by class for it (decisions 1, 2, 12, 13 and 14, and the same patch for benchmark input), once more for every new class and every new edge; the rules grew to 17 and the problem keeps arriving one ticket at a time:

- Importing a catalog package, adding or deleting an offline image, or creating a server-origin benchmark on an uploaded tokenizer stops the eligibility proof of all three members at `consumer_references`; with a member down they stay closed until it returns, and if it is lost for good only manual recovery helps. With every member online they close too: the importer's own periodic check judges it (`unpublished catalog-package material`), the receivers close on "missing material" every pass until the bytes arrive, and over 120–180 s of observation there was no moment when all three members were ready at once (GWKS-1105).
- When a source stops after its pointer commits and before its peers install, a peer holds the bytes only in its canonical copies (`material-replicas/`) and not at the consumer path, and its inventory reports them missing on every pass (11 passes out of 11), never recovering.
- When a tokenizer is only on the member that wrote it and that member is lost before it publishes, the other members close on every pass and never recover (GWKS-1098).
- Deleting a benchmark deletes detail files still in the published manifest, and the member closes on missing published bytes (GWKS-869).
- A manifest published during a partition arrives only with the next full send, and the follower becomes ready again about 167 s after the partition heals (GWKS-941).
- The first member's transport policy is rewritten on every admission and revocation and closes it as a negative finding about member-identity material (GWKS-1092, GWKS-884); a seed member restored from its backup fails to publish a new manifest for the same file (`persist_local_digest_mismatch`, `gpuworks.db.dqlite/.transport/policy.json`) and the other members stop at `received_manifest` (GWKS-1076).

The common design flaw: **"is the data complete" and "is the member trustworthy" are measured with the same rule, and both conclude by closing the whole member.** The first is replication progress that heals by itself; only the second is a security boundary. The product owner decided on 2026-12-10: missing or inconsistent data-class material only degrades and never closes a member; only the business request that uses it fails, with a retryable code; trust roots (the master key, member identity and transport, SSH host keys) still close. Uploads and imports still do not wait for a majority (ADR 0120 decision 7 stands). The cluster has not been released, so there is no compatibility layer.

## Decision

1. **Key files come in two tiers, recorded in the member data registry as part of each class's definition.** Every class in `memberdata` declares its tier, and a new class must declare one; code no longer branches on class names to decide whether something closes.
   - **Trust-root tier**: `master-secret`, `member-identity`, `ssh-host-keys`. These files decide whether a member is the member it claims to be, whether it can decrypt the replicated secrets, and which hosts it trusts; degrading them silently is a security gap (ADR 0120 decision 7.3).
   - **Once SSH host keys move into the replicated database** (ADR 0143, proposed): the `ssh-host-keys` class stays in the append-only class list and in the trust-root tier, but registers no paths; the old `ssh-hostkeys.json` and `compshare-hostkeys.json` are imported once, renamed to `*.imported`, and registered as member-local. This lands in the same change as ADR 0143's implementation.
   - **Data tier**: `catalog-package`, `runtime-asset`, `offline-image`, `benchmark-input`, `benchmark-detail`, `model-logo`, `agent-override`, `batch-file`.

2. **The published manifest and the eligibility proof cover the trust-root tier only.** The manifest lists only trust-root files; publication still needs fresh receipts from a majority (decision 15 stands), and the proof's `received_manifest`, `installed_paths`, remote check and recheck read only this manifest. Data-tier files enter neither the manifest nor the proof, so:
   - adding, changing or deleting data-tier files changes no member's published pointer, and the proof never falls behind the latest publication because data changed;
   - `checkMaterialConsumerReferences` (which today knows the tables of four features: benchmark input, benchmark detail, offline images and catalog packages) is removed from the proof and from the receiver's confirmations. The trust-root tier has no database references, so the step has nothing left to check; the reads of those four tables move to one place, the "wanted set" of decision 4.

3. **What still closes a member is a negative finding about the trust-root tier, and membership itself.**
   - Trust-root tier: bytes at a published path missing or different, a digest mismatch, a path that leaves its directory or passes through a link, a file that is not regular or cannot be read; a receiver's coded refusal of a trust-root manifest; a master key that differs from the source's.
   - Membership and transport: `member_absent`, `own_origin_changed`, `origin_registered`, `transport_refresh_refused`, `writer_refused`, and the proof's own expiry and cancellation, unchanged.
   - The close causes `material_probe_rejected`, `material_startup_rejected`, `material_check_rejected` and `material_pass_rejected` keep their names and narrow to "a negative finding about the trust-root tier"; no finding about the data tier produces them.
   - **A file rewritten during a pass is no negative finding (GWKS-884).** Bytes that change between the scan and the persisted copy (`persist_local_digest_mismatch`) mean the file was changed during this pass: the pass is pending and the next one scans again. Only a difference from the published content in a complete, stable scan is a negative finding.
   - **Files this process writes at run time from the replicated database are not member identity (GWKS-1092).** A file's class is the most specific registered path that covers it; the first member's `gpuworks.db.dqlite/.transport/policy.json` and its writer's temporary files `.transport-policy-*` are registered as member-local, as a joined member's `gpuworks.db.join/transport-policy.json` already is. When the published manifest is compared with the current scan, both sides take only the entries the current registry counts as trust-root tier; there is no separate exception for "entries of an older publication". Certificate renewal rewriting `member.pem` stays member identity and is handled in a separate ticket.

4. **The data tier is completed in the background from a "wanted set", and the member missing bytes fetches them itself.**
   - **The wanted set**: the data-tier files this member's current references imply at one read point of the replicated database, each one (class, digest, consumer path): catalog packages and offline images take the digest on the row, batch files the digest of `batch_file`, managed tokenizers resolve the digest prefix in their name through the holders, model logos are named by content, and benchmark detail resolves the row's path through the holders' replica index; agent overrides have no database row, so their wanted set is the entries under `dl/` in the members' replica index. Rows of the wrong shape still only warn (ADR 0095 decisions 10 and 12). There is one deriving function, shared by completion, the join baseline, status and backup.
   - **Holders**: a writer puts the bytes in its own canonical copy (`material-replicas/`) and writes the replica index row before it commits the reference; the replica index and the receipts in the replicated database are hints of "who may have it" (ADR 0120 decision 1.3), and a reader counts on them only after checking the digest.
   - **Completion**: at every full pass each member compares the wanted set with the files installed locally. What is missing it first installs by digest from its own canonical copies: when a source stops before its peers install, the bytes are already in the peer's `material-replicas/`, just not at the consumer path (this case of GWKS-1105 reports them missing on every pass today); what it does not have locally either it fetches by digest from the holders (`fetchMaterialFromHolders`), checks the digest, writes it atomically at the consumer path, and writes its own replica index row. As long as any holder is online and reachable, the member missing the bytes receives them within its next full pass, whether or not the source's pass succeeded or published. Sources no longer push data-tier files in their publication pass; a failed fetch is only logged and counted, and the next pass retries. In the all-online catalog import the third member did not receive the package within the observation window, and why it did not under the push model has not been established; convergence no longer depends on the source's push, step 3 of the implementation finds the cause in the same scenario and records it in its commit message, and the regression test asserts that every member holds the package within a bounded number of passes.
   - **Files no longer referenced**: once a reference has been gone for more than one full pass interval, completion deletes local data-tier files that are no longer in the wanted set (batch files keep their own retention under ADR 0120 decision 1.6). A writer deleting its own file (such as detail files when a benchmark is deleted) is no negative finding on any member (GWKS-869).
   - **Scale**: the wanted set is derived once per full pass and skipped when the replicated data version has not changed; the status endpoint reads the last result and never derives it in a request.

5. **A consumer that reads a data-tier file this member lacks first fetches it from a holder within the request's deadline, and when it cannot, fails with a retryable code; the member keeps serving.**
   - A new code `MATERIAL_NOT_ON_THIS_MEMBER`, params `class` and `digest`, returned through `messages.Retryable` and written as 503 with `Retry-After` (in the same place as the shared retryable-error writer, ADR 0147, proposed), with en/zh copy. The read paths:
     | Class | Read path | When the bytes are missing |
     |---|---|---|
     | `catalog-package`, `runtime-asset` | Deployment creation, template rendering and asset delivery | Fetch; when that fails, this one deployment creation or delivery answers 503 `MATERIAL_NOT_ON_THIS_MEMBER` |
     | `offline-image` | Offline image download, node import | Forward to a holder, with deadlines on the connection and the first byte (GWKS-1070); when no holder answers, 503 `MATERIAL_NOT_ON_THIS_MEMBER` |
     | `benchmark-input` | Fetching the tokenizer before a server-origin benchmark starts | Fetch; when that fails, this one benchmark fails before sending any request with the persisted failure code `BENCHMARK_TOKENIZER_UNAVAILABLE` (`params.tokenizer_ref`); the run row's reference is not rewritten (ADR 0120 decision 2.4) |
     | `benchmark-detail` | Reading per-request detail | Fetch; when that fails, 503 `MATERIAL_NOT_ON_THIS_MEMBER` |
     | `model-logo` | Reading a logo | Same |
     | `agent-override` | Serving agent binaries | Same |
     | `batch-file` | Reading and executing batch files | Unchanged: fetch, and `BATCH_FILE_MEMBER_UNAVAILABLE` when that fails (ADR 0120 decision 1.3) |
   - A file whose source is lost for good and that no member holds any more keeps answering this code to the requests that use it; uploading or importing the same content again (named by content, so the reference is the same) recovers it.
   - **The fetch guarantee holds for every data-tier class, including classes added later** (such as ADR 0143's batch result segments): when `memberdata.Materials.Fetch` finds nothing locally it fetches from its own canonical copies first, then by digest from a holder, and checks the bytes; when no reachable member holds them it returns `*memberdata.NotHeldError`, which the consumer maps to its own code, by default `MATERIAL_NOT_ON_THIS_MEMBER` (`BATCH_FILE_MEMBER_UNAVAILABLE` for batch files). A failed fetch never closes the member. A test that walks the data-tier classes of the registry holds this.
   - Business code reads data-tier files only through the fetch interface of `memberdata.Materials`, and never decides on the cluster, the tier or the publication state.

6. **Degraded is a visible state, not a close.** Each member reports the files of its wanted set that it lacks: a count per class and how long the oldest has been missing.
   - `cluster-status`: the member's self-report carries it; with a gap the verdict is `degraded` with gap code `materials_pending`, this member's business is open and the exit status is 0 (consistent with the verdict rules of ADR 0144 (proposed); until 0144 is merged it goes into the existing cluster observation).
   - `readyz` is not affected by the data tier; the metric is `gpuworks_cluster_material_missing{class}`; a gap appearing and clearing each log one line.

7. **Two internal interfaces for joining and replacing members.** Before a joining member enters the control plane it imports a verified baseline of the wanted set at one read point:
   - `materialWantedAt(read point)`: answers the wanted set (decision 4);
   - `fetchVerifiedMaterial(digest)`: fetches from any holder and checks the digest.
   - A file of the wanted set that no reachable member holds right now is already degraded for the whole cluster; it does not block the join and becomes a gap of the new member after it joins. Otherwise a file lost for good would forever prevent replacing the lost member (GWKS-1087).

8. **When the proof lacks a source's published manifest, it fetches it by the digest in the pointer on the spot (GWKS-941).** A manifest file is itself stored by digest in the canonical copies of its source and of the members that received it; when the proof finds at `received_manifest` that this member does not have the manifest, it fetches it from a holder, checks the digest and continues, instead of waiting for the source's next full send. When the fetch fails this proof is not ready (no negative finding).

9. **A receiver that stops or withdraws a request itself answers a coded "stopping", which the sender treats as unreachable (GWKS-1094).** A single-file transfer or manifest confirmation in progress when the receiver stops or withdraws no longer answers 422, an empty 200 or an uncoded 503; the receiver answers 503 with a new code, and the sender classifies it as `pending_unreachable`. A receiver refusing an `installed` confirmation logs why (GWKS-741).

## Where each ticket goes

| Ticket | Outcome |
|---|---|
| GWKS-1105 | Dissolved by decisions 2 and 4: the data tier is in neither the manifest nor the proof; bytes held only in canonical copies are installed locally first by completion |
| GWKS-1098 | Dissolved by decisions 2, 4 and 5; `BENCHMARK_TOKENIZER_UNAVAILABLE` at execution stays |
| GWKS-869 | Dissolved by decisions 2 and 4 |
| GWKS-1055 | The test changes to: no member closes, and every member holds the tokenizer within a bounded number of full passes (decision 4); it no longer asserts that every member received it after one source pass |
| GWKS-1092 | Decision 3: two registry rows, comparison on the current trust-root tier only; keeps the registry and scan part of the existing fix and drops the "older publication entries" exception |
| GWKS-884 | Decision 3: a rewrite during a pass is pending |
| GWKS-1076 | The logs show that after the restore the seed member's pass ends on `persist_local_digest_mismatch` because the policy file was rewritten, it publishes no new manifest, and the other members stop at `received_manifest`; expected to be dissolved by the GWKS-1092 and GWKS-884 fixes, confirmed with the same test during implementation and located separately if it is not |
| GWKS-941 | Decision 2 makes pointers change less, decision 8 removes the wait |
| GWKS-1094, GWKS-741 | Decision 9, a small change each |
| GWKS-1070 | The offline image row of decision 5: forwarding deadlines and the 503 |
| GWKS-1093 | Without the data tier the proof has fewer steps; after implementation the standard tier's renewal assumption is re-checked against measurements, and the timing constants change only if it is still exceeded |
| GWKS-966 | Not about material tiers: a proof canceled by a leader change is an interruption, not a failure, and is fixed separately under the proof's own cancellation rules |

## Earlier decisions reversed or narrowed

- **ADR 0095**: decision 3 (negative findings) holds for the trust-root tier only; decisions 1, 2, 13 and 14, the class-by-class "pending" exemptions of the 2026-12-05 and 2026-12-07 addenda, and step 2 of decision 5 (offline images, benchmark files and catalog packages entering the manifest with the reference coverage check) are withdrawn for the data tier, which no longer has publication or pending states; the "findings from the replicated row alone" of decision 12 become the warnings of decision 4; the 2026-12-05 addendum's "managed tokenizers keep every check" is withdrawn; decisions 15, 16 and 17 apply to the trust-root manifest only.
- **ADR 0109 decision 17**: "for key files only a negative finding closes business admission" narrows to negative findings about the trust-root tier.
- **ADR 0120**: decision 2.3 gains what happens when the fetch fails (the benchmark input row of decision 5's table); decision 1's batch file holding rule and decision 7 are unchanged.
- **ADR 0115**: canonical copies and the replica index are unchanged and gain one use: holder hints for the data tier.

## What business code no longer needs to know

- Whether its files are "published", "pending", "read back" or "withdrawn", and the per-class exemptions;
- That the eligibility proof reads its tables (`checkMaterialConsumerReferences` is removed);
- Whether a write waits for the other members, and who fetches missing bytes: the writer writes the canonical copy and the replica index row and then commits the reference; the reader fetches through `memberdata.Materials`, and returns the code when it cannot.

Adding a data-tier file takes only: registering its path and class in the registry (the tier comes with the class), storing the canonical copy when writing, reading through the fetch interface, and one line in the wanted-set derivation.

## Trade-offs

- **Degrade, or commit the reference only after a majority holds the bytes.** Waiting for a majority guarantees that no reference precedes durable bytes, but costs one more transfer between members on every upload, which decision 7 already declined; and it only narrows the window, without handling a source lost before the majority. Degrading puts the cost on the requests that use that one file.
- **The member missing bytes fetches them, or the source pushes them.** Pushing needs the source's pass to succeed; when the source is down, lost or stuck at another step, the other members cannot complete each other either (in the all-online import the third member did not receive the package within 120 s). Fetching by the wanted set converges as long as one holder is online, independent of the source.
- **One code, or one per cause.** Not yet arrived and lost for good look the same to the reader, and the user can do the same about both (retry later or upload again), so there is one retryable code; a permanent loss shows as the gap's age in `cluster-status`.
- **Split the manifest in two, or keep only trust roots.** Once the data tier has no publication semantics, all its manifest would say is "who has what", which the replica index already answers; there is no need for a second manifest.

## Consequences

- No change to the data tier changes a member's business admission; with every member online a new file reaches every member within one full pass, and service continues meanwhile.
- When a source is lost for good, only the requests that use files only it held fail, with a code; the other members keep serving, and replacing a member does not need those files to be complete.
- A cluster backup on a member missing data-tier files leaves them out of the archive, and neither the backup nor a restore from it refuses because of that; after the restore, completion fetches them, and what it cannot fetch is recorded as a gap.
- The proof checks fewer files and takes less time.
- The trust-root tier behaves as before: any negative finding about the master key, member identity and transport, or SSH host keys still closes the member.
- New: the code `MATERIAL_NOT_ON_THIS_MEMBER`, the metric `gpuworks_cluster_material_missing`, the `cluster-status` gap code `materials_pending`, each with en/zh copy.

## Test plan

- Registry: every class declares a tier and there are only two tiers; removing a class's tier fails the test.
- Outcome set: in unit tests every finding about the data tier (missing, digest mismatch, not listed by a manifest, reference out of bounds, row of the wrong shape) closes no member; the same findings about the trust-root tier all close.
- Three members, the real database helper, strict mode (`make test-dqlite-engine`):
  - With every member online, import a catalog package and add an offline image: no member closes, and all three hold the files within a bounded number of full passes;
  - A source stops after its pointer commits and before its peers install: the peers install from their own canonical copies, report nothing missing and do not close;
  - With one member down, import a catalog package, add and delete offline images, and create a benchmark on an uploaded tokenizer: the online members do not close and converge among themselves; the stopped member completes within a bounded number of passes after it returns;
  - A tokenizer on one member only, that member lost for good: the other members do not close, and a benchmark referencing it fails with `BENCHMARK_TOKENIZER_UNAVAILABLE`;
  - Trust roots: rewriting a member's identity file or master key still closes that member;
  - Admitting and revoking members rewrites the first member's transport policy and it does not close (GWKS-1092); a seed member restored from its backup becomes ready again (GWKS-1076);
  - A follower is ready within one proof interval after its partition heals (GWKS-941).
- Read paths: for every class, with the bytes missing locally and a holder present, fetch and serve; with no holder, 503, `MATERIAL_NOT_ON_THIS_MEMBER`, `Retry-After` and the exact wire JSON; offline image forwarding to a holder that accepts the connection and does not answer answers 503 within its deadline (GWKS-1070).
- At least one mutant for each behavioural fix (in a separate scratch worktree, deleted afterwards).
- Scale: deriving the wanted set is skipped by data version, and the churn test at `GPUWORKS_FLEET_NODES=200` compares server CPU-seconds with the state before the change.

## Implementation steps

1. Tiers in the registry with their test; the two registry rows and the scan rule of GWKS-1092; GWKS-884. With ADR 0143's implementation: `ssh-host-keys` registers no paths, `*.imported` is registered as member-local, and the `stats.db` row's reason says the rollups moved into the replicated database (card time and capacity stay on the member).
2. The manifest lists only the trust-root tier; the proof and the receiver drop the data tier and the consumer reference check; the close causes narrow; GWKS-1076 confirmed with the restore test.
3. The wanted set and completion, the two interfaces for joining; cleanup of files no longer referenced.
4. Read paths and `MATERIAL_NOT_ON_THIS_MEMBER`, and `BENCHMARK_TOKENIZER_UNAVAILABLE` for benchmark tokenizers; GWKS-1070.
5. Degraded status: self-report, `cluster-status`, metric and log.
6. GWKS-941, GWKS-1094, GWKS-741; GWKS-1093 checked against measurements.
7. Docs: the control-plane cluster explanation, the benchmark and API references; when this ADR is accepted, the status lines of ADR 0095, 0109, 0115 and 0120 note the decisions it narrows.

<!-- translation-source-sha256: fd55c09040a9cad2bde86ef0f29374efb215216a708277b130383571480956c1 # ADR 0148: Key files come in two tiers: trust roots still close a member, data classes only degrade, and missing bytes fail only the request that uses them, with a retryable code -->

<!-- translation-source-sha256: 7c1003f51437b0f7f865b220e05cfc32566c124f28b6ccd5d1155489b8fb6381 ## Background -->

<!-- translation-source-sha256: 580dfe11e637c77f45e28933da5a9d7281483414c12bca9b547d588cc5612657 ## Decision -->

<!-- translation-source-sha256: 9a57aafd257a5e98687c815e7e82efebf90eee51fd835e0d10d1e8ac502319b7 ## Where each ticket goes -->

<!-- translation-source-sha256: baa0dd3821ced3bb3bb5212cdd416838cd6d5a64cf4ea00048151529763aeea5 ## Earlier decisions reversed or narrowed -->

<!-- translation-source-sha256: 46969ef6b1a6156c1f12ee5a67079926374fee3c3a3b0a3e5fd27bc65e659461 ## What business code no longer needs to know -->

<!-- translation-source-sha256: 1d125947cafb9bea3fca14d602b7fbc48c913db0136f72be64b4b997c63affc7 ## Trade-offs -->

<!-- translation-source-sha256: 42b225d79b35836d755ae9ab1e431d391d46f1865c6a4470924fdb2514e8e40b ## Consequences -->

<!-- translation-source-sha256: 0353f3d44548aba7b9fac5f994f4df7cc03d3e32b68e96e01f45d573d435e90e ## Test plan -->

<!-- translation-source-sha256: 68bd3d643f005a98605ffb548fe9fc759514e4db287b6bb8e465d5dcb4131207 ## Implementation steps -->
