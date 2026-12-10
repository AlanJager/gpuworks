# ADR 0137: Membership and Cluster Generation: a Member Is Replaced by Adding Before Removing, Only Through One Membership Change, and a Join Completes with a Member Down and with Four Members; a Restore Writes a New Cluster Generation, and Old Data Directories No Longer Serve

Date: 2026-12-09 · Status: accepted (the GWKS-453 plan and decisions 1–5 were accepted by the product owner on 2026-11-21; for the GWKS-933 cluster generation the product owner chose option A on 2026-12-09). `MembershipChange` of decision 6 and decisions 7–10 are implemented with this ADR; the transport half of decision 6 (GWKS-1009) and the management routes of decision 18 are implemented with this ADR; removed members are retired by option (c) (decision 17, GWKS-997, decided by the product owner on 2026-12-09); the role-rule patch of decision 4, the enterprise commands and the real-host verification are later steps, see "Consequences". The cluster generation (GWKS-933, decisions 11–17, migration 311) is implemented with this ADR, and the narrowing of the ticket's expectation 2 was accepted by the product owner the same day; decision 15 adds one condition to opening business under [ADR 0109](0109-member-serving-state.md); selecting members by cluster ID and generation at the entry is an enterprise follow-up.

## Background

A control-plane cluster ([Control-plane cluster](../explanation/control-plane-cluster.md)) has one member operation: an invitation, with which a new member joins through `cluster-join`. There is no product entry point to remove or replace a member: `RemoveClusterMember`, `ReplaceClusterMember` and `store.RevokeClusterAdmission` have only test callers. When a host breaks and has to be replaced, operators cannot do it today.

Removal and replacement were tried by hand on a local three-member cluster (GWKS-453):

- **Down to two members, one voter remains**. The go-dqlite in the database helper demotes the other voters to spare when there are fewer than three members (`MinVoters=3` is a constant; the helper passes `WithVoters(3)`, `WithStandBys(0)` and adjusts roles every second). After the demotion both members keep serving, but the data exists once; if the only voter then fails, the healthy spare answers 503 for good.
- **Remove, then add**: with a new host at a new address, two of three runs succeeded, with a single-voter window from the removal until the new member joined; in the third the new member became a voter, the old spare was not promoted, and `cluster-join`, waiting for a "set of three voters", timed out and exited, leaving two voters, one of them offline, and no leader. Reusing the old address was refused (403): an unrevoked admission still held that address.
- **Add, then remove (four members)**: the fourth member was accepted as a spare, but `cluster-join` never saw completion with four members and timed out; while it waited, the three original members were not ready for about 2.5 minutes and then flapped for about 2 more.
- **No new member can join while a member is down**: `cluster-join` probes every member in the membership in turn, and the first that does not answer fails the join.

The causes found:

- **The flapping with four members**: a new member that has not received every material file yet answers the other members' material read-back (the batch read) with 404. `materialPeerVote` took that as a negative verdict rather than "this member is unavailable", so the older members' material proof failed for the whole round and took business down (the confirmation of [ADR 0109](0109-member-serving-state.md)).
- **No completion with four members**: completion required this member to be one of three voters. With four members the database keeps three voters, and the fourth stays a spare.
- **No join with a member down**: the probe required every member to answer.
- **A timeout leaves a voting role behind**: when a join fails the process exits, but the database has already promoted it to voter, so the membership gains an offline voter.
- **Revocation must follow removal from the database membership**: each business request's member grant requires every live member to have exactly one active admission (`store/cluster_membership.go`). If revocation comes first, the other members' confirmations fail during the gap, they close business after at most 15 seconds, and forwarding between members gets 403.

## Decision

1. **A member is replaced by adding before removing, never below three voters; no permanent shrink**. There is no operation to shrink to two members, and `--force` is kept only for disaster recovery: when the cluster has lost a member for good and there is no replacement host. The guard before removal already exists in `memberRemovalRefusal` (`internal/server/app/cluster_member_removal.go`): at least three members and at least two answering voters remain after the removal; `force` relaxes only the member count, never "the remaining voters have an answering majority".

2. **Four members for a short time are accepted during a replacement**. With four members the database keeps three voters and the fourth is a spare. That is the normal state, not a fault (decision 9).

3. **A removed member is stopped and its unit disabled; its data directory is kept and marked, not deleted automatically**. A marked directory can no longer start a member or form another cluster: its member identity has been removed and its admission revoked. Old data directories after a `restore` follow the same rule, written in decision 17.

4. **"Do not demote voters when there are fewer than three members" goes into the enterprise go-dqlite patch set and is released on its own**. It is the database helper's behaviour, which the server in the open-source repository cannot change. The helper is replaced through the cluster upgrade procedure (GWKS-452), never by overwriting the file. After the patch two voters still tolerate no failure, so it does not change decision 1: it only keeps a disaster-recovery shrink to two members from reducing the data to one copy.

5. **Until the replacement operation ships, the guidance to operators is: when a member's host fails, do not remove it; leave it in the membership**. Two of three voters can still commit writes and are not demoted. [Control-plane cluster](../explanation/control-plane-cluster.md) already says so.

6. **The membership changes only through one membership change, `MembershipChange`; there is one "remove member" operation and no separate revocation**. Production code that changes the database membership, a member's role or a member's admission calls only the methods of `MembershipChange` (`Remove`, `Replace`, `GiveUpVotingRole`), which fixes the order: the member first leaves the database membership, then it is retired under decision 17 (`MembershipChange.MemberRetirement`), then its admission is revoked and the transport policy refreshed, and finally the old member is stopped (decision 3); a removal or replacement without a retirement step is refused (`ErrRemovalWithoutRetirement`, before the membership is read), so every removal entry point must say how it handles the member it removes (the management routes use decision 17's `RetiredByVoteRule`); a replacement votes before the member it replaces leaves; an unfinished join hands its leadership over before it gives up its voting role (decision 10). Every step reads the membership first and does only what is still to do, so a change that failed half-way completes when it is run again: a member already gone from the membership is not judged by the removal rules again, and only its revocation is left. The order cannot be reversed: while a member is still in the database membership without a valid admission, the other members' membership grants leave it out of the list and go on (GWKS-460, `bindLiveClusterAdmissions`). Revoking before removing would not cost the others their grants, but the revoked member would still vote until it leaves, so the order stays remove, then revoke. The budget `cluster_membership_mutations_outside_change` (`scripts/arch-constraints.md`) counts such calls outside `MembershipChange`, and is 0. The steps per scenario:

   | Scenario | Steps | Voters |
   | --- | --- | --- |
   | Member down, new host at a new address | New member joins as the fourth → is promoted → offline member demoted → removed → revoked → new member moves to `serve` | 2 online → 3 |
   | Member down, reinstalled at the same address | Remove → revoke → new member joins → moves to `serve` | 2 for a while |
   | Planned retirement of a live member | New member joins → new member promoted → retiring member demoted → removed → revoked → old member stopped | 3 throughout |
   | Permanent shrink | Refused by default (decision 1) | — |
   | Rerun after an interruption | Every step writes a receipt; a rerun continues from the actual membership and admission state; every step can be repeated; a rerun runs the retirement again, so the retirement must be idempotent | — |

   **The transport half: a revocation takes effect while members run (GWKS-1009).** Every member refreshes its transport policy from the committed admissions once a second. A running policy accepts added keys and new revocations. It refuses to lift a revocation, to drop an allowed key without revoking it, and to revoke this member's own key. Once the revocation is in this member's policy file, which the database helper rereads on every handshake, new handshakes with the revoked key are refused. After revoking, the removal and replacement routes wait for every member to confirm: each member answers on its enrollment listener, bound to its key, whether its policy is the committed admissions snapshot. An answer counts only when its source revision is at least the one read after the revocation. The routes wait at most 10 seconds; members that did not confirm are listed by id in the answer's `revocation_undelivered`, and a member is never counted as confirmed without its answer. A stopped member catches up from the committed admissions when it starts, and sending the same request again asks again. **Limit**: connections already established are not cut. This is acceptable because the removed member first leaves the database membership (its connections no longer take part in votes or replication), is then revoked, and is then stopped (decision 3).

7. **A peer's 404 is "unanswered" (Unanswered): it does not vote, which is not a negative verdict**. When the material proof reads another member's material files, an authenticated peer's 404 is one of two kinds, both the same typed result, "unanswered", told apart by a sub-reason that is logged:
   - `holds_no_copy`: the peer's material receiver answers that it holds no copy (the body is the receiver's own `material unavailable` or `material batch source unavailable`), as a member that has just joined and not received every file yet;
   - `serves_no_route`: the peer does not serve the route (any other 404), as a member of another release while releases are mixed during an upgrade.

   Its vote is not counted and the reads from the other members are not cancelled, the same as for a member that cannot be reached or answers 503. When the others supply enough copies the proof passes as usual; when they do not, the result is "no majority", which is no verdict rather than a negative one, and the member keeps serving on the confirmation it holds until that expires. Bytes that do not match the digest, and metadata that does not match, still fail the round.

8. **A join probes the members; a member that does not answer does not stop the join, provided a majority of the voters answer**. The transport probe of `cluster-join` makes one authenticated database request to each member:
   - a member that answers but refuses this member (certificate, admission, a key that differs from the membership, the wrong protocol) ends the join at once;
   - a member that does not answer (its connection refused, reset, cut or timed out) is logged with a warning `a cluster member did not answer the join's transport probe; the join goes on without it` and skipped;
   - if the voters that answered are not a majority of all voters, the join fails, and the error lists the members that did not answer. An answering spare does not count in a voter's place. A retried join skips its own entry in the membership, which counts towards the total of voters but not towards those that answered.

   A majority is what the database needs anyway to admit a new member, so this relaxes nothing: with fewer than a majority the join would fail at a later step just the same; it now fails earlier and says why.

9. **When a join is complete**: this member is in the membership and one of these holds:
   - there are fewer than three members (as before: it answers with its current role and claims no fault tolerance);
   - this member is a voter and there are at least three voters (as before);
   - this member is a spare, and for 10 seconds in a row it has been seen as a spare beside at least three voters whose database ports all accept a connection: it has then been accepted as a spare. If meanwhile it is not in the membership, there are fewer than three voters, or a voter's port does not accept a connection, the 10 seconds start over. While a voter does not answer, the leader is promoting this spare to replace it: the promotion first catches up the log, and installs a snapshot when the spare is far behind, which takes tens of seconds or more under load or on slow storage (in the tests the leader's role adjustment was answered "a configuration change is already in progress" again and again meanwhile), so the join does not complete as a spare then; it waits until it votes, or until the join times out.

   On completing as a spare, `cluster-join` prints `role` `spare` and `fault_tolerant` `false`: `fault_tolerant` says whether this member is in the set of three voters. It then runs under `serve` as a spare as usual; when a voter later leaves or goes offline, the leader promotes it.

10. **A join that exits without completing first gives up its voting role**. When a join fails at any step, times out or is cancelled, and the database has already promoted this member to voter, before it stops it hands the leadership to another voter if it leads, then makes itself a spare. While the leader is carrying out another membership change (such as promoting a spare whose log is still catching up) it refuses the role change with "a configuration change is already in progress"; the refusal changes nothing, and raft abandons that promotion after at most ten catch-up rounds or one round longer than five seconds, so the role change is asked again with a backoff, and no other error is retried. All of this takes at most 60 seconds, longer than it takes a promotion to be abandoned (about 50 seconds), and does not depend on the join's own timeout. When it is the only voter in the membership it keeps the role. When the membership cannot be read, the leadership cannot be handed over or the role cannot be changed, the error is returned together with the join's error and the member is left as it is. The member stays in the membership, so a retried join or a start with the same identity continues as usual. An unfinished join therefore does not leave an offline voter in the majority: the voters that remain are online, and the leader promotes online spares as needed. After it has become a spare and before its process stops it is still online, and while fewer than three voters are online the leader's role adjustment every second may promote it again; the outcome is then the same as not giving up the role, never worse, so nothing more is done about it.

## Cluster generation

**Background (GWKS-933).** `cluster restore --offline` (`internal/server/app/cluster_restore_linux.go`) rebuilds, on the host of the member the backup was taken from, a cluster of one member from the archive. It keeps the original cluster ID, the cluster CA, and this member's key and address. It revokes the other members' admissions in the new database and writes the revoked keys into the first transport policy. The other members have to clear their data directories and join again with new invitations, getting new keys. The restore changes only the new database and the restored member. The other members' data directories from before the restore are untouched, and cannot be touched: all of them were stopped during the restore and may be on other hosts.

Reproduction: three members L, A and B; L takes a backup; all stop, L is restored, and A and B clear their directories and join again, so the cluster is complete. Then A and B are stopped, their data directories are swapped back for the ones from before the restore, and they are started. About 3 s later A and B elect a leader on the old data. From 27 s on they answer readyz 200 and open business, and they keep doing so. L stays at term 1, loses its majority and refuses business with `forward_peer_undecided`.

There are now two clusters under one cluster ID, and the one serving is the old data. The old A and B trust each other: their transport policies, voter configuration and admissions are all from before the restore, and nothing in them says this data has been superseded by a restore. L refuses their database connections, but that only costs L its own majority.

The ticket's original expectation 2, "the restored member should not lose its majority because the old members come back", cannot be met. The old members use the hosts and ports of the two that rejoined, and L lost its majority because the operator stopped the rejoined members, not because the old ones came back. On 2026-12-09 the product owner accepted narrowing it to: **old data refuses service with a code; the restored cluster recovers once its rejoined members come back.**

11. **The cluster generation is a non-negative integer under the cluster ID; for now only a restore writes it.**
    - A cluster never restored is at 0. A restore writes the largest of three values:
      - the generation recorded in the image, plus 1;
      - the generation recorded in the identity of the member the backup was taken from, plus 1;
      - the restoring host's wall clock now, in Unix milliseconds.
    - The wall clock gives a later restore a higher generation than an earlier one. That covers restoring the same archive twice (the rejoin after the first restore went wrong and the operator restores again), and restoring from a newer backup and later from an older one. With only "image plus 1", the two restores would get the same value, and the members of the earlier restore would not be recognised. The order is wrong only if the restoring host's clock goes back between the two restores by more than the time between them. Even then, "plus 1" keeps the new generation above the data it restores.
    - Nothing but a restore changes the generation. Running members never write it, and join, certificate renewal, upgrade and storage tier rewrites keep it. Removing and replacing members (`MembershipChange`, decision 6) does not change it for now; see "Known limits" and decision 17.

12. **The generation is stored in two places: the replicated database and the member identity.**
    - The replicated database stores it in `cluster_identities.generation`, a typed column (`INTEGER NOT NULL DEFAULT 0`, `CHECK (generation >= 0)`, added by migration 311 `cluster_generation`).
      - It records which generation this data belongs to, and goes into the image with a backup.
      - It is not mapped into `store.ClusterIdentity`. The program has to open databases on earlier schemas (an image restored as it is, a cluster before its upgrade window), and a mapped column would make every read of the cluster identity on them fail.
      - It is read only through `Store.ClusterGeneration`, which reads 0 where the column does not exist.
      - Only a restore writes it, in the same transaction that revokes the other admissions (`Store.TakeRestoredImage`).
    - The member identity stores it as `generation` in `cluster-enrollment/config.json` (`EnrollmentInfo.Generation`, omitted at 0).
      - A restore writes it into the restored member's identity.
      - A joining member reads the generation from the replicated database when it installs its identity, and writes it into its own.
      - With the copy in its identity, a member knows its generation when the database cannot answer (no majority, waiting for the database at start), and can answer the question of decision 13.
    - A member's generation is the larger of the value in its identity and the value this process read from the replicated database. The process reads the replicated database once, at its first eligibility proof, and not again, because nothing changes it while running (decision 11).
    - Only a restore writes both places. If the restored image's schema has no such column (a backup from an earlier release), neither place is written and the generation stays 0; see "Known limits".

13. **Members exchange the generation through a member question that does only this.**
    - The enrollment listener gains `POST /_cluster/generation`. The question and the answer are both `{"cluster_id": …, "generation": …}`, with the generation encoded as a decimal string. The answer reads only memory, not the database. It is answered as usual while business is closed: like `storage-stalls`, it does not switch with the business wiring.
    - The handler checks only that the peer's member certificate was issued by this cluster's CA for this cluster ID (`identity.Trust.VerifyMember`). **It does not check admission**, because the members that old data has to reach are exactly the revoked ones. The answer reveals one integer, with no addresses and no member list.
    - Both ends compare. The answering side compares with the question, and the asking side with the answer. If either sees a higher generation under the same cluster ID, it takes itself for superseded (decision 15).
    - A different cluster ID, or an equal or lower generation, is ignored. A 404 from an older program that does not know the question, no connection and a timeout all count as no answer and affect neither side.

14. **The question is asked in the eligibility proof before business opens.**
    - Each eligibility proof reads the member list (`proveJoinedStoreMaterial`) and then asks every other member on it, concurrently, at its enrollment address. The peer's certificate is checked against the key recorded on the list, with the same kind of connection as the proof's file checks. Each question has 2 seconds, not scaled by storage tier, because the question does not touch storage.
    - Until this process has finished one round of questions, the proof waits for the round to end before going on. So before business first opens, every reachable member has answered.
    - Later proofs do not wait. A round runs in the background, at most one at a time. Answers that arrive late are judged the same way and take effect at the next proof. The first opening therefore waits at most 2 seconds longer (when a member does not answer), and later proofs are not slower.
    - A member on old data asks the members on the list in its own old database. The restored member is on that list with its original address and key, so the question reaches it.
    - The restored member asks the members on the new database's list. An old member presents its old key, so the connection fails at the certificate check, and the old member is never taken for a peer.

15. **A superseded member closes business until the process exits. This adds a condition to opening business under [ADR 0109](0109-member-serving-state.md).**
    - The judgement is latched in the process and not stored. It is not lifted when a member of a higher generation can no longer be reached.
    - The eligibility proof fails with the conclusion "this member is refused". Business closes at once, as when the member is revoked, without waiting out the proof window, and every later proof fails with the same conclusion.
    - `/api/v1/readyz`, business requests and agent connections answer 503 with:
      - refusal code `cluster_data_superseded`;
      - product code `CLUSTER_DATA_SUPERSEDED`;
      - params `generation` (this member's generation), `superseding_generation` (the higher generation seen) and `peer` (the host of the member that told it, from its enrollment address or its certificate).
    - The state ends only by operator action. There is no `Retry-After`, `proto.RefusalPersists` counts the code, and agents do not retry fast by `Retry-After`.
    - When it judges itself superseded, the member logs an Error line `this member's data is superseded by a restore of the cluster; it refuses business` with the three params above. The business column of `gpuworks cluster status` shows "closed: data superseded by a restore of the cluster", judged by the refusal code of readyz.
    - The database helper is not affected: members on old data may still elect a leader, they just do not open business. A superseded member does not change its own data directory.

16. **The restored cluster is not affected by old members.** Questions and answers from members of a lower generation are ignored. A restored member closes only for a higher generation, that is, a later restore.

17. **There is one rule for old data directories, the same one as decision 3.** After a restore, the members' data directories from before it must not be used to start a member or form another cluster, and neither may a removed member's data directory. Old directories should be deleted; where one must be kept, move it out of the path the server unit uses. The operator documentation says so.
    - After a restore, this ADR enforces the rule with the generation. A member started on an old directory refuses business with a code as long as it can reach any member of a higher generation of the same cluster (decision 15).
    - Removed members: a removed member's data directory, started again as the member left it, does not elect a leader, and neither do several removed members started together (GWKS-997, option (c), decided by the product owner on 2026-12-09). The Raft vote rules refuse them: the members that committed the removal (and the replacement's join and promotion) hold committed entries they lack, and by Leader Completeness a candidate lacking a committed entry never gets a majority. This rests on three preconditions:
      - each committed configuration differs from the one before by at most one voter;
      - every membership change goes through the Raft log;
      - no member's persistent state (term, vote, log) ever goes back.

      The retirement is therefore `RetiredByVoteRule`, a named, documented `MemberRetirement` that does nothing; the management routes' `MembershipChange` uses it. (a), a generation bump, and (b), a retirement marker, are not adopted; see "Rejected alternatives". A revocation applies to new handshakes through the transport half of decision 6; old directories still accept each other's old keys, so the protection comes from the vote rules, not from the transport.
    - Starting any member, replaced or not, from a copied directory or a VM snapshot takes its persistent state back. The third precondition fails and Raft guarantees nothing: the rolled-back member may elect a leader with others, lose committed writes, or form a second cluster with the old data. This is a forbidden operator action, the operator docs say so, and the way back to an earlier state is the cluster backup and restore. Refusing such copies is tracked by GWKS-1010.
    - The first precondition also leans on the database helper not accepting a configuration change before the leader has committed an entry of its own term. dqlite does not enforce this (the known single-server-change anomaly, which needs an even number of voters and two leaders); GWKS-1011 tracks it.
    - Guard (decision 6): without a retirement step (`MemberRetirement`), `MembershipChange`'s `Remove` and `Replace` return `ErrRemovalWithoutRetirement` without reading the membership or revoking anything; with one, it runs after the removal and before the revocation, and a failure leaves the admission unrevoked. So every removal entry point has to choose its retirement explicitly, and none does nothing by default. `TestEveryRemovedMemberIsRetiredBeforeItsAdmissionIsRevoked` pins this (its comment cites GWKS-997).

18. **Listing, removing and replacing members are three management routes on the enrollment listener that decode, call and map codes to statuses**: `GET /api/v1/cluster/members`, `POST /api/v1/cluster/members/remove` and `POST /api/v1/cluster/members/replace`. They require the platform administrator's `server.configure` and are registered only on a member with a database node of its own. Members are named by key fingerprint. The rules live in `internal/server/clustermembers`; changes go only through `MembershipChange` (decision 6), with `RetiredByVoteRule` as the retirement (decision 17). The answer carries the steps taken (`replacement_promoted`, `left_membership`, `admission_revoked`) and the members that did not confirm the revocation (the transport half of decision 6); the same request sent again answers with no steps. A member does not remove itself (`CLUSTER_MEMBER_REMOVAL_SELF`). A removal that left but did not revoke answers `CLUSTER_MEMBER_REVOCATION_PENDING`, and sending it again finishes it. Before a replacement, the leaving voter's weight is raised so that the leader's role adjustment demotes it rather than a healthy voter. There is no route that sets weights.

## Known limits

- **With no member of a higher generation reachable, old members cannot tell.** When all restored members are stopped, or have no network path to the old ones, the old members form a cluster and open business as usual. Then only the entry can keep traffic from them; selecting members by cluster ID plus generation at the entry is an enterprise follow-up.
- **The judgement is not stored.** A superseded member asks again after a restart. If it cannot reach a member of a higher generation then, it opens business again.
- **Restoring a backup from an earlier release has no protection.** When the image's schema has no `generation` column, the restore writes no generation. After its upgrade the restored cluster is at 0, and so is the old data, so neither recognises the other. Take a new backup after upgrading, and the next restore has a generation.
- **Old data directories are protected by the vote rules, not by revocation (GWKS-997).** The earlier counterexample does not hold. Take {1,2,3}, replace 3 with 4, then 2 with 5, and bring the old directories of 2 and 3 back together. 2's log is newer than 3's (committing 4's join needed both 1 and 2), so 2 refuses 3 its vote. In its own configuration, {1,2,4} or {1,2,3,4}, 2 cannot gather a majority. `TestTwoReplacedMembersOldDataDoesNotServe` checks this on real helpers. The old directories do accept each other's old keys (their policy files are old too), so the protection comes from the vote rules, not from the transport. The preconditions are in decision 17; copies and snapshots are outside them (GWKS-1010).
- **Members started from a copy or a snapshot are outside Raft's guarantees (GWKS-1010).** For example, snapshots of 2 and 3 are taken while {1,2,3} is current; later they are replaced by 4 and 5, and the two snapshots are started. Both have the configuration {1,2,3} and consistent logs, two votes of three, so they can elect a leader and serve the old history; one earlier copy plus one genuine old directory can also form a majority, and the generation is written only by a restore for now, so there is no higher generation for them to find. Decision 17 makes this a forbidden operator action; the product refusing such copies is the GWKS-1010 follow-up.
- **A raft-level gap in configuration changes (GWKS-1011).** The database helper lets a leader change the configuration before it has committed an entry in its own term; with an even number of voters (four during a replacement) this is the known theoretical anomaly of single-server changes. It is unrelated to old data directories and is tracked separately.
- **This is not a mechanism against a malicious member.** Every member holds the cluster CA's private key, and whoever holds any member's key can already do far worse than forge a generation. The generation guards against an operator reusing an old data directory by mistake.
- The ticket's expectation 2 is narrowed as above: the loss of majority comes from stopping the rejoined members and is outside this ADR.

## Rejected alternatives

- **Remove, then add as the default way to replace**: for a while there are only two voters, which the helper before decision 4 reduces to one, and reusing the old address requires revocation first. Used only for a reinstall at the same address (the table of decision 6).
- **Let `cluster-join` keep waiting for a voting role with four members**: the database does not promote a fourth member while three voters are healthy, so waiting can only time out.
- **Skip every member that does not answer the probe, without requiring a majority**: without a majority the database cannot admit the new member, the join would hang at a later step, and its error would be harder to read.
- **Remove itself from the membership when a join fails**: removal is a membership change, heavier than a role change, and a retry would need a new admission. Becoming a spare already takes it out of the majority.
- **Keep treating 404 as a negative verdict, and keep a new member out of the membership until it has every material file**: the membership comes from the database, and a new member joins the database before it receives materials; changing that order means changing the whole join.
- **A generation bump on removal (decision 17 (a))**: genuine old directories are already refused by the vote rules, so the generation would add only copies. A copy carries an old generation too, so the bump does not stop the genuine directory that comes back with the copy. It would also make running members reread the generation at every confirmation.
- **A retirement marker (decision 17 (b))**: it can only be written into a reachable member's directory, yet an unreachable member is the main replacement case, and a copy carries no marker.
- **Documentation only, requiring old directories to be cleared after a restore.** The hazard stays as it is. A mistake would leave two clusters under one cluster ID with the old data serving, and with the entry picking members by readyz, all traffic would go to the old data.
- **Putting the generation into member certificates (reissuing them).** This changes the certificate format and `VerifyMember`. A revoked old member still holds its old certificate, which has no new generation to look at, so an exchange is still needed.
- **Exchanging it in the database connection (Raft transport) handshake.** The transport lives in the database helper, which belongs to the enterprise patch set and the helper protocol version. The restored member's connection to an old member is already refused by the revocation list, so the old member sees only a failed handshake and gets no generation.
- **Generation as "image plus 1" only.** Restoring the same archive twice gives the same generation, and the members of the first restore do not recognise that they are superseded (decision 11).
- **Storing it only in the member identity, not the replicated database.** A joining member would have to get the generation separately from the issuing member, which changes the join protocol. The copy in the replicated database goes into the image with a backup, and the next restore reads it directly.
- **Storing the superseded judgement.** It would be a new persisted fact, and one that can be derived again from peers' answers. Once stored, it needs an operation to clear it, and a wrong judgement (for example, an operator editing the identity file by hand) is harder to recover from.

## Trade-offs and Cost (at 1000 Nodes / 3000 Instances)

- The first opening of business has one more round of questions, waiting at most 2 seconds longer when a member does not answer. Later proofs ask in the background and are not slower.
- In each proof a member sends every other member one small request: two every 5 seconds with three members, two every 10 seconds on `slow-storage`. Each needs a TLS handshake. None touches storage or reads the database.
- The question does not check admission, so any holder of a member certificate of this cluster gets this member's generation. That is on purpose: the revoked old members are exactly who it has to answer.
- At 1000 nodes / 3000 instances: the cost is independent of the number of nodes and instances. The questions are only between control plane members, and their count follows the number of members and the proof cadence. Each process reads one more row from the replicated database, once.

## Verification

- `internal/server/clustergeneration`:
  - The latch takes only a higher generation under the same cluster ID; equal, lower, another cluster ID and no answer leave the judgement unchanged.
  - A round asks concurrently, ends by the timeout, and runs at most one at a time.
  - A lower answer after the judgement does not lift it.
- `internal/server/enrollment`:
  - The literal wire JSON of the question and answer, with the generation encoded as a string.
  - Missing fields, extra fields, negatives and non-decimal values are refused.
  - 404 means "question unknown".
- `internal/server/store`:
  - Migration 311: the schema, negatives refused, the marker, idempotent reruns, rollback on a mid-way failure, and a database without the identity table left alone.
  - A restore writes the larger of image plus 1 and the floor.
  - A refused restore leaves the generation unchanged, and revocation alone writes no generation.
  - An image without the column gets no generation and no error, and its cluster identity is still readable.
- `internal/server/app`:
  - The question handler's authentication: a certificate not issued by this cluster's CA is refused, and a revoked member with a valid certificate is answered.
  - The handler latches when the question shows a higher generation.
  - When superseded, the proof fails with "this member is refused", the refusal code is `cluster_data_superseded`, and the answer carries the product code and params and no `Retry-After`.
  - A restore writes the generation into the identity, and a joining member writes the replicated database's generation into its identity.
  - The `cluster status` business column.
- A case with the `dqlite` tag and the real helper (`internal/server/cli` `TestMembersOnDataFromBeforeARestoreRefuseBusiness`):
  1. Backup, restore, and two members join again.
  2. They are stopped and the old data directories are started.
  3. The old members answer readyz 503 `cluster_data_superseded` with product code `CLUSTER_DATA_SUPERSEDED`, and keep doing so. The restored member does not take itself for superseded.
  4. Once the old members are stopped and the rejoined ones come back, the restored cluster is ready again.

## Consequences

- Code in this change (open source, `linux && dqlite`):
  - `internal/server/app/cluster_membership_change_linux.go`: `MembershipChange` (decisions 6 and 10), into which `RemoveClusterMember` and `ReplaceClusterMember` are folded; the new budget `cluster_membership_mutations_outside_change` (initial value 3, lowered to 0).
  - `peer_unanswered.go`: `materialPeerUnanswered` and its sub-reasons; the batch and single material reads return it on a 404, and `materialPeerVote` does not count it (decision 7).
  - `cluster_join_transport_linux.go`: `probeJoinMembers` (decision 8).
  - `cluster_join_command_linux.go`: the completion rule of `observeJoinedRole` (decision 9); a failed join gives up its voting role through `MembershipChange.GiveUpVotingRole` (decision 10).
  - The routes that remove, replace and list members (decision 18), through `MembershipChange`, retiring with `RetiredByVoteRule`; running transport policies accept revocations (GWKS-1009); there is no route that sets weights.
- Later steps, each delivered on its own:
  - Enterprise: the go-dqlite role-rule patch and a new database helper (decision 4), replaced through the cluster upgrade procedure.
  - Refuse members started from a copy or a snapshot (GWKS-1010, P2); require the leader to have committed an entry of its term before a configuration change (GWKS-1011, P2).
  - Enterprise: the `cluster replace-member`, `cluster remove-member` and `cluster members` commands, with receipts and resumption (the table of decision 6).
  - Verification on real hosts and the operating documentation; until then [Control-plane cluster](../explanation/control-plane-cluster.md) keeps the guidance of decision 5.
- Migration 311 (`cluster_identities.generation`, decision 12); `cluster.HelperProtocolVersion` does not change.
- Code in this change (open source):
  - migration 311 and `Store.ClusterGeneration`;
  - the restore computes and writes the new generation (replicated database and identity) and returns it in `ClusterRestoreResult.Generation`;
  - a join writes the replicated database's generation into the identity;
  - the `clustergeneration` package, the `enrollment` question and the handler on the enrollment listener;
  - the round of questions and the latched judgement in the proof;
  - the refusal code `cluster_data_superseded` and product code `CLUSTER_DATA_SUPERSEDED`, with en and zh copy;
  - the restore section and the refusal code table in the control plane cluster explanation.
- After a restore, a member started on an old data directory refuses business with a code as long as it can reach any member of the restored cluster. It refuses before business first opens, or at the next proof if business is already open. The entry drops it by readyz.
- After a restore the member identity file has one more field, `generation`. Earlier programs refuse unknown fields when reading the identity, so after a restore a member cannot be downgraded to a release that does not know this field.
- Follow-ups:
  - the enterprise `cluster restore` command prints `ClusterRestoreResult.Generation`;
  - selecting members by cluster ID and generation at the entry (enterprise), covering "no member of a higher generation reachable";
  - the follow-ups for removed members and copies (GWKS-1010, GWKS-1011) are under "Later steps, each delivered on its own" above.

<!-- translation-source-sha256: 44cd9f980cfad1956d78e6b47f540d8629e1775b54a9783fc7212f2f1f8f5639 # ADR 0137: Membership and Cluster Generation: a Member Is Replaced by Adding Before Removing, Only Through One Membership Change, and a Join Completes with a Member Down and with Four Members; a Restore Writes a New Cluster Generation, and Old Data Directories No Longer Serve -->

<!-- translation-source-sha256: 5942b460863ffd79afcc4a9b6fce0dbfe0c03bfba9de2832b2ddb0859cbb3362 ## Background -->

<!-- translation-source-sha256: 413395cee6e02e09c6df18d430da6bd862ce6b0190a57d12a80c113d4ee4b628 ## Decision -->

<!-- translation-source-sha256: a320c31c348bd1e45832a38ee42a02abba7a0001e038af4f6d588dac64b03eb7 ## Cluster generation -->

<!-- translation-source-sha256: e3eaf3d9bd6db849d4f75252dbfea4ef111175900fb2dc24db423a7a085bd5bb ## Known limits -->

<!-- translation-source-sha256: 97420bcc8225704f6fa29794d1e02efbe9998209a675f069746c91aa2d82ea7d ## Rejected alternatives -->

<!-- translation-source-sha256: 7a883199f8499b8d88b32a13ee632e21bf0110077db15d2af0d037a1107f3992 ## Trade-offs and Cost (at 1000 Nodes / 3000 Instances) -->

<!-- translation-source-sha256: d21751e85b028dc9ffa50a4ab1462839a153229a277f1093746cb1f816a5c6bd ## Verification -->

<!-- translation-source-sha256: e81a8b2d24353c9179c9859f7d4a966ad12800333600f2959b4438466a377aad ## Consequences -->
