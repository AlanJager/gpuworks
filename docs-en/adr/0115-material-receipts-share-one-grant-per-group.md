# ADR 0115: Material Replication Takes One Membership Grant per Group of Files, Committed in the Same Transaction as That Group's Receipts

Date: 2026-12-03 · Status: Proposed. On 2026-12-03 the product owner accepted the direction "material replication grants per group, no longer once per file"; this ADR gives the concrete design, to be reviewed before code is written. The enterprise installer's per-step progress design (ADR 0043 in the enterprise repository) depends on decisions 1 and 5 of this ADR.

## Background

**What material replication does**

Each member of a control-plane cluster copies its material inventory (the files outside the database that `InspectRequiredMaterials` lists; see "Material Proof" in `CONTEXT.md`) to the other members, verifies it byte for byte, then publishes its manifest (`internal/server/app/material_replication.go`, `replicateRequiredMaterialsObserving`). For each other member, `replicateMaterialInventoryToPeerWithYield` (`material_replication_batch.go`) handles files in groups:

- Group bounds: at most 32 files (`materialBatchLegacyCount`) and at most 8 MiB (`maxMaterialBatchBytes`).
- Files the peer does not have are uploaded one by one (`POST` of a replica); once a group is uploaded, one batch read (`POST .../batch`) reads back all its bytes for verification (`flush`).
- Files the peer already has (a local receipt, or a replica the peer registered) are verified a group at a time with one batch read (`flushMaterialReceiptHintsWithYield`).
- Once verified, the (file, holder) pairs of the group that have no receipt yet are written to `material_remote_receipts`, one transaction per group (`RecordMaterialRemoteReceipts`).

**One grant per file**

On both paths above, after the bytes are verified and before receipts are written, `requireCurrentMaterialPeer` is called once per file (`material_replication_batch.go:46` in `flush`, `:103` in `checkPeer`). It is a complete `GrantClusterMembership` (`store/cluster_membership.go`, `store/zz_ha_dqlite_only.go`):

1. observe the database's member list once;
2. one replicated write transaction: read the maintenance phase and this member's admission, increment this member's `material_grant_sequence`, read every admission;
3. observe the member list again; it succeeds only if the two observations agree.

It then checks that the target member's (ID, key fingerprint, enrollment origin) tuple is still in the list. A file that already has a receipt is granted just the same; no row is written afterwards.

**Measured numbers** (three-member container install, 96 CPU busy loops, load 92–131)

- One joining member completed 822 membership grants in about 10 minutes. 92 came from candidate material proofs (one per proof, already the multi-source `GrantClusterMembershipKeys`); the other ~730 were the per-file grants of material replication.
- Each grant took 0.30 s (p10), 0.49 s (p50), 0.91 s (p90), 1.83 s at most; 457 s in total.
- The database main loop was up to 7.8 s late.
- In the same run, the two members with logs made only 0 and 15 receiver-side grants for private material requests (`private_material_grant`, one per HTTP request); another run of the same batch made 13 and 24.
- Step 5 of the enterprise installer waits for this round of replication, so under load it ran past the installer's 15-minute total (step 5 took 5:24–10:59 at load 43).

**Where the design came from**

Per-file grants come from the first implementation of cluster material replication (commits on a development line that are not in this repository's public history). Their commit messages give the reasons:

- "Full byte verification and current member authority precede every receipt" (when readback moved to the batch protocol);
- when receipt writes were merged into one transaction, "do not coalesce membership grants, that would weaken business admission evidence", keeping "every original per-file fresh grant";
- so that consecutive grants in a group do not starve the renewal of the material proof, each file's grant yields first (`beforeWarmBatch`, sharing the original 2-second wait allowance across the group).

A development line of the same period had another implementation that never reached the mainline (2026-10, `RecordVerifiedMaterialRemoteReceipts`): one grant per group, with the grant, the exact peer check and the receipt writes in one write transaction. It rejected "grant first, then write the receipts in another transaction", because a revocation of the peer could fall between the two. The mainline's cluster material replication was taken from a development line without that change, so it still grants per file. Decision 1 of this ADR is that implementation's design.

**What is already grouped or combined**

- Byte verification is already per group: one batch read covers up to 32 files (up to 128 on the proof side after negotiation).
- Receipt writes are already per group: one transaction per group (`RecordMaterialRemoteReceipts`, at most 32 rows).
- The candidate proof's source grants are already combined: one `GrantClusterMembershipKeys` covers every source.
- The receiver grants once per HTTP request (`authorizeEnrollmentMember` → `GrantClusterMaterials`), and one batch read is one request.
- Only the sender's membership check before writing receipts is still once per file.

## What the per-file grant guarantees

Taken apart, here is what happens to each guarantee with one grant per group:

1. **Receipts are written only for current members.** A (file, holder) receipt is written only while the sender is still admitted, its writes reach a majority, the maintenance phase is `serving`, and the holder's tuple is still in the list. Today: the last grant of a group and the receipt transaction are two transactions, and a holder revoked between them still gets its receipts written; the 31 earlier grants of the group do nothing for this, as they all come after the same byte verification and before the same receipt transaction.
2. **Byte verification precedes receipts.** A group's bytes are read back at once, and only then are the grants taken and receipts written. This does not depend on the number of grants.
3. **When a revoked peer is noticed.** Uploads happen before `flush`, and `flush` runs only once a group is full; so today, when a peer is revoked in the middle of a group, the rest of the group's uploads still go out, and the revocation is noticed at the first grant of `flush`. Per-file grants never narrowed the window for sending private bytes to a revoked member to one file; it has always been one group.
4. **The receiver's gate.** Private bytes are answered only after the receiver has made a fresh majority write for the requester (the comment on `GrantClusterMaterials`: a read-only admission check can succeed while the majority is lost, and a same-value UPDATE can be optimized away by SQLite). This is on the receiver and does not depend on how many grants the sender takes.
5. **The final check before publication.** Publishing a manifest (`PublishMaterialManifest`) takes its own grant and checks that every verified member is still current. This does not depend on the number of grants within a group.

So within one group, the 2nd to 32nd grants add nothing beyond item 1, and item 1 itself has a gap.

## Decision

1. **One grant per group, committed in the same replicated write transaction as the group's receipts.**
   - A new store method `RecordVerifiedMaterialRemoteReceipts(ctx, expected, localKey, peer, receipts)` replaces `requireCurrentMaterialPeer` and the `RecordMaterialRemoteReceipts` that follows it in `material_replication_batch.go`. `peer` is the exact `ClusterTransportMember`. In order:
     1. observe the member list once;
     2. one replicated write transaction:
        - read the maintenance phase, the cluster identity and this member's admission (`readClusterMaterialGrantInput`); refuse if the identity differs;
        - increment this member's `material_grant_sequence` (`grantClusterMaterials`, the same increment and readback as today's grant);
        - read every admission (`readClusterTransportGrantSnapshot`), bind them to the list from step 1 (`bindLiveClusterAdmissions`), and require exactly `peer`'s tuple in the result;
        - write the group's receipt rows that do not exist yet, read back all of the group's receipts, and refuse if a size differs from the one recorded before;
        - read the admissions again; the authorization revision and `peer`'s admission must not have changed;
        - this member's admission and the maintenance phase must still be the values of the grant (`requireClusterMaterialGrantRecordedAndPhase`);
     3. after the commit, observe the member list again; it succeeds only if it agrees with step 1.
   - If any step fails, the whole transaction rolls back: no receipts, and no increment.
   - It is called even when every file of the group already has a receipt, writing no rows: membership is confirmed per group, whether or not there are new receipts.
   - The transaction increments this member's admission, so it is a membership grant and runs in `membershipWriteTransaction` (the comment in `store/cluster_admission.go`: only writes that decide membership may use it, and an inventory test counts its callers). The inventory test's list gains this one caller; this is a rule change, called out separately in the implementing merge request.

2. **Group bounds stay as they are.** Still 32 files and 8 MiB, the same as the batch read and today's receipt transaction. A single file over 8 MiB is a group of its own, as today. The 128 negotiated on the proof side is not used here: how long one transaction writing 128 receipt rows takes on slow storage has not been measured.

3. **Failures and retries.**
   - When one attempt is interrupted at the database leader (`GrantInterrupted.Unanswered`), steps 1–3 are redone as a whole within `ClusterMembershipGrantTimeout` (5 s), as `GrantClusterMembership` does. This is safe because the sequence only increases, so one extra increment is harmless, and a receipt insert does nothing on a primary-key conflict, with sizes checked on readback.
   - An unknown commit outcome, or a list that changed after the commit: return an error; this round of replication fails and the manifest is not published. The group's receipts may remain. Receipts are only planning hints (the comment in `store/material_receipt.go`); the next round still verifies byte for byte, and the check in item 5 of "What the per-file grant guarantees" still runs before publication.
   - The peer or this member has been revoked, or the maintenance phase is not `serving`: the same error classes as today's per-file grant (`ErrClusterAdmissionRejected`, `ErrMaintenanceNotServing`); handling above is unchanged.

4. **Yielding to renewal.** `beforeWarmBatch` is called twice per group: before the batch read (as today) and before the group's grant; no longer once per file within the group. The two calls share the original wait allowance (`materialReproofInterval`).

5. **The cluster-wide receipt count can be read remotely.**
   - A new exported function `ReadRemoteMaterialProgress(ctx, expected, provider, providerKey, requesterKey, databaseName, dial)` runs in the same remote read-only snapshot as `ReadRemoteClusterMaterials`, with the same admission check (`readClosedClusterDiscovery`), and returns the published manifests (`[]MaterialManifestRecord`) and the total number of rows in `material_remote_receipts`.
   - The signature of `ReadRemoteClusterMaterials` does not change: the enterprise repository compiles against a pinned open-source version, and changing the signature would force both sides to change at once.
   - It is a count over an existing table; no table, column or persisted value is added. The enterprise installer uses it to tell whether material replication is moving (ADR 0043 in the enterprise repository).

6. **Grant diagnostics label this kind separately.** The purpose label in `clusterBeginDiagnosticTimings` gains `material_receipt_grant`, alongside `transport_admissions` and `private_material_grant`, so this kind of grant can be counted on its own in the `cluster grant diagnostic` log.

## Out of scope

- **The receiver granting once per connection**: HTTP connections between members use keep-alive and can outlive a revocation; the receiver's fresh majority write per request is the gate for private bytes (item 4 of "What the per-file grant guarantees"). Receiver-side grants measured only 0–24 per member and are not the bottleneck.
- **Grants of candidate proofs and of manifest publication**: already one per proof and one per publication.
- **Changing what a receipt means**: a receipt is still a planning hint, not proof that the holder has the bytes, and it authorizes nothing later.

## Trade-offs

- **Grant once, then write the receipts in another transaction**: keeps today's gap (item 1 of "What the per-file grant guarantees"); a revocation of the peer can fall between the two transactions.
- **Cache a grant's result briefly and reuse it across groups** (as the member channel does with `ConfirmedClusterMembership`): when the majority is lost, the cached result would still let receipts be written, and writing them is itself a replicated write that would then fail; reuse saves only this one observation, which is not worth a second "how old is acceptable" rule.
- **One grant per peer** (one grant per other member per round): a peer revoked midway is noticed only at the end of the round, and one grant could cover thousands of receipt rows, with no bound on the transaction's size or duration.
- **Raise the group to 128**: see decision 2. Decide separately if, once implemented, a group's transaction is measured fast enough.

## Consequences

- The number of grants in one round falls from "number of files" to "number of groups". Estimated from the run above, about 730 becomes about 25 (an estimate, not measured).
- Receipts get one more guarantee than today: they are committed in the same transaction as the check that the peer is still a current member.
- A peer revoked in the middle of a group is noticed at the end of that group, as today (item 3 of "What the per-file grant guarantees"); after that, none of its receipts are written and nothing is published.
- Each group's transaction is larger than one grant today: up to 32 more receipt rows written, two more reads of the admissions and one of the receipts. It is still bound by the 5-second cap on every write transaction.
- Tests that rely on per-file grant counts change their expectations: `material_warm_hint_before_proof_test.go` ("seed+proof+hint+2 per-file grants"), `material_warm_batch_yield_test.go` (`TestMaterialWarmBatchYieldChecksBeforeEveryFreshGrant` and the other per-file yield cases), `material_receipt_hints_dqlite_test.go`. These are rule changes; the implementing merge request states, one by one, what changed and why.

## Tests

All deterministic, with no wall clock; dqlite cases carry the `linux && dqlite` tag and use the in-process real-cluster fixtures (`newCandidateRemoteSetFixture` and others), with no stand-in for the replicated writes.

- **Grant counts**: 33 cold files (two groups) → the sender's `material_grant_sequence` rises by exactly 2 and there are 33 receipts; 32 warm files that all have receipts → rises by 1, no rows written; 32 warm files, half without receipts → rises by 1, 16 rows written. Assertions are on the final values of the admission and the receipt table, not on call counts.
- **Revocation within a group**: revoke the peer after the batch readback and before the group grant (the fixture commits a real revocation) → no receipts for the group, the sequence is unchanged, replication returns "peer changed", nothing is published.
- **Sender revoked**, **maintenance phase not `serving`** → as above, with the same error classes as today's per-file grant.
- **List changed across the commit** (the fixture changes a member's role after the commit) → error, nothing published, receipts may remain; the next round verifies again.
- **Interrupted commit**: with the existing commit fault injection (as in `material_manifest_commit_fault_dqlite_test.go`), assert one complete redo, no duplicate receipt rows, and at most one extra increment.
- **Size contradiction**: an existing receipt whose size differs from the group's → the whole transaction rolls back.
- **Yielding**: a proof renewal that starts after a group's batch read → the group grant yields to it first; the two yields share one allowance and do not add up to two.
- **Remote count**: read the total receipt count and the published manifests back through a real remote read-only snapshot; a requester that is not admitted → refused, as with `ReadRemoteClusterMaterials`.
- **Diagnostic label**: with debug logging on, the group grant's transaction carries `purpose=material_receipt_grant`.
- **Regression**: a three-member install under load (with the enterprise installer), comparing per-purpose counts in `cluster grant diagnostic` and the duration of one round of replication, before and after.

## Doc changes

- `docs/adr/README.md` and `docs-en/adr/README.md`: one row for this ADR.
- `docs-en/adr/0115-material-receipts-share-one-grant-per-group.md`: this page's translation, with the source hash recorded.
- [Control-plane cluster](../explanation/control-plane-cluster.md) needs no change: it describes how members behave when replication fails and does not state grant counts; the behaviour is unchanged. If the implementation changes any behaviour stated there, that page and its translation change in the same merge request.

## Implementation status

Not implemented. The implementation and its tests are one merge request; the enterprise installer (ADR 0043 in the enterprise repository) is implemented only after the enterprise repository follows the pinned open-source version.

<!-- translation-source-sha256: 74ba276369cf57531af363a1d105af8258b7129e2a6c9144f8ea2cb31ce1d76c # ADR 0115: Material Replication Takes One Membership Grant per Group of Files, Committed in the Same Transaction as That Group's Receipts -->
<!-- translation-source-sha256: ce7324b42adc16de45f97228537d3f36104a7faa793d25043e54990474b0ffb9 ## Background -->
<!-- translation-source-sha256: e2075f324cc9ccd0183e60b49c4579275d6ca83e19375eebcbb158dad258a913 ## What the per-file grant guarantees -->
<!-- translation-source-sha256: 69498f3ab8d2635d8fddb8577238d08982e9c2542042ecbc7cdf0e1567b1dad8 ## Decision -->
<!-- translation-source-sha256: 6923441d0bf81a1c50e3264f9cc9afabf689f2892f74544f66a144ddb29cddd4 ## Out of scope -->
<!-- translation-source-sha256: 6bea404169cadfd86af51e268f0d2da5ed64a9ecd58abca1c9e62cec15b236c3 ## Trade-offs -->
<!-- translation-source-sha256: 387d061882abe15a1146b285190f6a47309886d4e0c9040e2ea96a556073a6d7 ## Consequences -->
<!-- translation-source-sha256: 6346318780397256b3125b4869b76925f6d9977568fc95af80d021811e845c01 ## Tests -->
<!-- translation-source-sha256: 172def2c9677ff093533e2afa99dc23a0fd8f83e6153bb4bdf640b606d59f41a ## Doc changes -->
<!-- translation-source-sha256: 82ef7b4c73776ce395a5ae7e23b61dc32e6faa2fa693b4274864992b7dff2991 ## Implementation status -->
