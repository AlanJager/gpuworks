# ADR 0095: A Key File the Database References Becomes a Requirement Once It Is Published; Before That It Is Pending Replication

Date: 2026-12-01 · Status: Accepted; step 1 and the addendum (2026-12-03) implemented; addendum (2026-12-04, ADR 0120) accepted with ADR 0120 on 2026-12-05, not yet implemented

## Background

Each of the three members of a control-plane cluster is a source of key files. A member lists a manifest from the database's references and its own data directory, sends the bytes to the other members, publishes the manifest pointer once a majority of members has acknowledged them, and then has the other members install the files at their consumer paths. Whether a member may open business is decided by its readiness proof, which checks every other source's published manifest in turn: this member holds those bytes, its consumer paths hold those bytes, and a majority of members holds them too. Each member also does two things periodically: a self-check that compares its current manifest with the one it published, and a full pass that lists the manifest again, copies and publishes.

Business is served by the member that holds the database leader. A model logo is written into `model-logos/` by the business handler on the leader, fetched from ModelScope or Hugging Face or uploaded by a user. After that the model row commits to the replicated database, and all three members see the reference at once. The logo's bytes enter the leader's own canonical store `material-replicas/`, and then the other members, only on the leader's next full pass (once every five intervals, five minutes by default).

The earlier rule treated every database reference as a requirement in force at once, so in that window every member reached a negative verdict (GWKS-609):

- A follower listing its manifest did not find the referenced logo (`lstat data/model-logos/<id>.jpg: no such file or directory`). The whole manifest was void, and both the self-check and the full pass closed the member on a verdict (`material_check_rejected`, `material_pass_rejected`).
- The leader's self-check assumed that every file in its current manifest already had a canonical copy and that the current manifest was byte for byte the published one. The new logo was not yet in `material-replicas/`; the self-check reported `model-logo material has no durable canonical bytes`, and the leader closed as well.

All three members closed, and signing in through the entry point returned 503.

The writer had problems of its own. A fetched logo was named after a hash of its URL and written in place with `os.WriteFile`. When the same URL served different content on a refresh, the bytes at an already published path were rewritten, and a scan could read a half-written file.

## Decision

1. **A reference is a requirement only once it is published.** A file the database references is pending replication until some source writes it into a published manifest (publishing needs acknowledgements from a majority of members). While this member has not received the file, listing the manifest leaves it out and records it as pending; that is not a negative verdict. Once the file is in some published manifest, this member missing it or holding other bytes is decided by the readiness proof, which closes the member as before; the proof already checks the consumer paths of every source's manifest. A path already listed in this member's own current published manifest is not pending: a source that lost a file it published gets a negative verdict while listing, and does not publish a manifest without it. While references stay pending, a full pass logs one Warn when that starts and then at most one every 5 minutes, with the count and one path, so a reference no source ever publishes shows in the log.

2. **A source's self-check takes only added or removed entries of a pending class as work for the next pass.** The self-check compares the current manifest with the one this member published. When the only difference is entries of a pending class that were added or removed (a new reference, a deleted reference), the self-check answers "the manifest changed since its publication". That does not close the member; the same round goes on to a full pass, which stores the new bytes in the canonical store, publishes again and installs them on the other members. Every file in the published manifest is still checked for its canonical copy, its index entry and its consumer path.

3. **These remain negative verdicts**: bytes missing or different at a published path; a digest mismatch; a reference that leaves its managed directory or goes through a symbolic link; something other than a regular file at the path; a file that cannot be read (permissions, for example); any difference in another class such as the master secret or member identity; a manifest whose source identity differs. Pending applies only when there is nothing at all at the referenced path; a dangling symbolic link does not count.

4. **The writer writes the bytes first and the reference second, and named bytes never change.** A logo is named after the SHA-256 of its content. It is written to a temporary file in the same directory and fsynced, published under that name with a hard link (which never replaces an existing file), and the directory fsynced, before the reference is committed. When a file of that name already exists with the same content it is neither written again nor replaced; when the file of that name holds other content (a torn earlier write, for example), a rename replaces it as a whole. Once a path is referenced its content never changes; other content is another path.

5. **The pending classes are introduced in steps.**
   - Step 1 (implemented): model logos (`model-logo`).
   - Step 2 (not implemented): offline images, benchmark inputs and details, catalog packages. These are also written by business first and referenced afterwards, and the same rule applies to them. They pass one more check, however: the receiver and the readiness proof require every reference in the database to appear in every source's manifest, so a reference newer than a source's publication gets a negative verdict there too. Step 2 has to change that check as well; until then, added or removed references of these classes are still treated as verdicts.

## Trade-offs

- **Copy to a majority before committing the reference, or this decision.** Copying first guarantees that a reference never precedes durable bytes, but the API request would then run a round of copying between members, taking seconds and depending on whether members are reachable, and the business handler would depend on the cluster engine. A logo is for display only, and a failed fetch already leaves it empty. This decision accepts a window in which the reference precedes durability on a majority: in that window the logo exists only on the member that wrote it. If that member loses its data directory before publishing, the reference stays pending for good and the console's logo returns 404; business is not affected.
- **Decide pending while listing the manifest, or in the readiness proof.** The readiness proof already checks the consumer paths of each source's published manifest, and deciding again while listing would only turn the normal window into a negative verdict. Listing therefore only leaves the file out, and the decision belongs to the readiness proof.

## Consequences

- Registering a model with a logo no longer closes members. Until the leader's next full pass the logo exists only on the leader. Business is served by the leader, so users see no difference; if a failover happens meanwhile, the logo endpoint on the new leader returns 404 until the pass completes.
- A source's self-check no longer closes the member for added or removed logos; other classes are unchanged.
- Existing logos named after a hash of their URL are not renamed. The first refresh after the upgrade writes a new file named by content even when the content did not change, the model row is changed to reference it, and the old file stays where it is; every later change of content adds one more file. These files are not cleaned up yet. Any later cleanup must not delete a file that is still listed in some source's current published manifest, or members close on missing published bytes; and since naming by content lets models with the same image share one file, it must also count references, so that deleting one model never deletes a logo another model still uses. A writer's temporary file left by a crash (`.logo-` followed by digits) is not a logo: the backup skips such files and the server removes them at startup.
- Until step 2 is implemented, running a benchmark, uploading an offline image or installing a catalog package in a cluster can still close members.

## Addendum (2026-12-03): a member skipped during a publication is pending, and the receiver's refusals carry codes

**Background.** A source publishes a new manifest with acknowledgements from a majority of members. A member that is briefly unreachable during a round of publication is skipped and does not receive the new manifest's bytes. When it comes back, the source member's self-checks (the periodic self-check, the first self-check after a restart and the lighter periodic probe) confirm the published manifest with each member in turn, and the skipped member answers "the manifest is not current". That answer is an unlabelled 503; the sender sees only `HTTP 503` and closes the source member on a negative verdict (`material_check_rejected`), although the full pass later in the same round would have delivered the bytes. This is the same kind of problem as decision 1: normal pending replication taken as a negative verdict. Decision 1 covers the per-reference case; this is the per-member case, where a majority already holds the bytes and one member has not received them yet (GWKS-616).

In addition, the receiver labels only three kinds of refusal (not started, not authorized, interrupted); every other reason is written only in the response body, and the sender does not read the body, so on site nobody can tell which check failed on the receiver.

6. **Every refusal from the receiver carries a stable code.** Every 503 from the three manifest confirmation actions (`verify`, `materialize`, `installed`) carries a code in the response header `X-Gpuworks-Material-Manifest-Refusal`; the existing `X-Gpuworks-Material-Refusal` label stays as it is. The codes are defined in `internal/server/messages`, each with en/zh text:
   - `MATERIAL_MANIFEST_NOT_RECEIVED`: this member never received it: the manifest itself has no index row, or a file the manifest lists has no index row and nothing is at its canonical copy's path.
   - `MATERIAL_MANIFEST_NOT_CURRENT`: every other case in which the current manifest cannot be confirmed. An index row whose bytes are missing or different (acknowledged bytes lost, of a kind with decision 3), a different master secret, a manifest pointer or membership that does not match, and an unusable data directory all belong here.
   - `MATERIAL_MANIFEST_INTERRUPTED`, `MATERIAL_MANIFEST_REFERENCES_NOT_PORTABLE`, `MATERIAL_MANIFEST_INSTALL_FAILED`, `MATERIAL_MANIFEST_NOT_INSTALLED`, `MATERIAL_MANIFEST_CHANGED_DURING_CHECK`: for the existing refusal reasons; a change found during installation and one found during the installed check share one code, told apart by the action.

   When a refusal carries a label of the unreachable kind (not started, not authorized or interrupted in `X-Gpuworks-Material-Refusal`), its code is always `MATERIAL_MANIFEST_INTERRUPTED`, and the sender treats it as unreachable without the pending test below, so the two headers never contradict each other.

   The code travels only in the response header; the source, the member, the manifest digest and the action are already known to the sender, which writes them into the error and the log as the code's parameters. The sender does not read the body; the body is only an English fallback for people.

7. **A skipped member answering "not received" is pending, handled like an unreachable one.** When a self-check gets a refusal from a member, it is pending when both hold:
   - the refusal code is `MATERIAL_MANIFEST_NOT_RECEIVED`;
   - the cluster database holds no receipt from that member for the published manifest digest, which means the member never acknowledged receiving this manifest.

   A pending member is handled like an unreachable one: it is neither a pass nor a negative verdict. The self-check does not close the source member, and the same round goes on to a full pass that sends the bytes to that member and installs them; the last complete proof still expires after its finite lifetime. Too few confirmed members for a majority does not close either: it only says replication or reachability has not caught up, and the source's own bytes have each been checked. Each pending member is logged as one Warn line naming the member, the source, the manifest digest and the code.

   After an unreachable or pending member, the self-check goes on confirming the remaining members and decides at the end: a negative verdict from any member closes the source; with no negative verdict but some member unreachable or pending, the self-check answers with a non-invalidating error and the full pass in the same round takes over. Previously it returned at the first unreachable member, so a negative verdict from a member after it went unseen.

   These remain negative verdicts: a member with a receipt answering "not received" (it lost bytes it acknowledged); any code other than `MATERIAL_MANIFEST_INTERRUPTED`; a 503 with neither a code nor an unreachable label (an older receiver).

   Receipts are recorded by manifest digest and member ID and never deleted. The database process generates a member ID at every join (from the address and the time): a member that wiped its data directory and rejoined gets a new ID with no old receipts and is treated as pending; a member that kept its database directory keeps its ID, and losing bytes it acknowledged still closes on a negative verdict.

8. **Mixed versions need no protocol version.** The code is a new response header. An older sender ignores it and behaves as before; a newer sender treats a 503 with neither a code nor a label as a negative verdict, as before. A skipped member counts as pending only once both sides are upgraded.

**Trade-offs.**

- **Use receipts to tell who was skipped, or record the publication's majority separately.** Publication already requires receipts from a majority of members (`PublishMaterialManifest` checks each one in the same write transaction), and after reaching a majority the source goes on sending the bytes to the remaining members and recording their receipts. A receipt therefore records "which members acknowledged this manifest", wider than "the majority that carried this publication"; as the pending condition that only makes it stricter, and no second list needs storing.
- **Trust the receiver's "not received" alone, or also check receipts.** Going by the receiver's answer alone, a member that lost bytes it acknowledged would also look pending. With the receipt condition, only a member that never acknowledged this manifest counts. The receiver's "not received" also covers only the cases without an index row, so both sides use the same measure.
- **Treat only "not received" as pending, or the whole "not current" reason.** Bytes that are present but different, a different master secret, or a pointer or membership that does not match are not "not delivered yet" and should still close; so the former single reason is split into two codes, and only the first can count as pending.
- **Close when too few members are confirmed for a majority, or not.** Closing would turn unreachability into a reason to close the source: with one of three members pending and another unreachable, the source closes, the pending member is closed anyway, and all three are closed, the very symptom this addendum addresses. Too few confirmations speaks of replication and reachability, not of the bytes.

**Consequences.**

- When a member skipped during a publication comes back, the source member is no longer closed; the full pass in the same round fills in the bytes.
- The self-check no longer stops at the first unreachable member, so a negative verdict from a later member is no longer missed.
- The skipped member's own readiness proof is unchanged: it does not hold the source's published manifest, so it stays closed until the bytes arrive.
- The sender's log shows the code of every refusal from a receiver, so on site one can tell which check failed.
- Seven new codes, each with en/zh text.

## Addendum (2026-12-04, ADR 0120): batch files and plugin packages are pending classes from the start

[ADR 0120](0120-member-local-data-in-a-cluster.md) adds two material classes: batch inputs, result segments and outputs (`batch-file`), and plugin packages (`plugin-package`). From the day they are added they follow decision 1: when this member lacks a referenced file that is in no published manifest, the listing omits it and records it as pending, which is not a negative verdict; the readiness proof checks only the entries of published manifests. The check decision 5 step 2 reworks (receivers and the readiness proof require every reference to appear in every source's manifest) does not apply to these two classes, which do not wait for the other classes of step 2. How the bytes reach a majority before they are referenced, and how the executor fetches them, is in ADR 0120 decisions 1 and 5.

<!-- translation-source-sha256: 711ea901a6e59ad5773d02c847a3d403c763bc50d458872d0a277219e2a64342 # ADR 0095: A Key File the Database References Becomes a Requirement Once It Is Published; Before That It Is Pending Replication -->
<!-- translation-source-sha256: 38e3b40c6707aa9c78f7ab01ddfd345c33de0eedc172b8c2978f5b873774988c ## Background -->
<!-- translation-source-sha256: 8077c4bfee90d816c9b419d4eef8fd79c005638f2e9c726324a89d5564ae9fe0 ## Decision -->
<!-- translation-source-sha256: a833e52955daccc0ec9e81a28eb970e70af3dff26220759f0ab236e87f2555e3 ## Trade-offs -->
<!-- translation-source-sha256: 966e5aeed41fd6bab727d5645e1f9bb84ff7c4f74bc84da28223b626545b7495 ## Consequences -->
<!-- translation-source-sha256: c54f9d4a5251175d511aff000e17d8819a7fbb90179b1a4643a2a0e2c61b4322 ## Addendum (2026-12-03): a member skipped during a publication is pending, and the receiver's refusals carry codes -->
<!-- translation-source-sha256: b562a3d83542f73b3ca5c5655749486b42460250ba70fc8b7cae9ef744f11d52 ## Addendum (2026-12-04, ADR 0120): batch files and plugin packages are pending classes from the start -->
