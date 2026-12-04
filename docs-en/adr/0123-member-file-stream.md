# ADR 0123: A Module Streams Large Files to the Other Members over the Member Route; a Rolling Upgrade Shows in the Progress Document

Date: 2026-12-04 · Status: Accepted, implemented (GWKS-479). On 2026-12-04 the product owner decided that the upgrade package of a console cluster upgrade travels to the other members directly over the authenticated member channel, through a new streaming route with hash checks. This changes the 2026-11-22 decision to distribute "through the entry (the VIP)"; this ADR records the change and why.

## Background

**The problem**

A distribution that provides the cluster upgrades a three-member cluster from the console: an administrator uploads an upgrade package (a few hundred MiB) on one member, all three members must hold and check the same package, and the prechecks and the upgrade later use it locally on each member. What the open-source code must provide is "a module gets a large file reliably to the same module on another member"; what an upgrade package is, and what happens once it has arrived, is the module's.

**The 2026-11-22 plan: distribution through the entry**

The plan then was: the upload lands on one member; the other members fetch the package through the entry with `GET /dl/cluster/<sha256>`, carrying a one-time token, in 4 MiB Range requests; a member without the package answers 503 and the fetching member retries. The reason was "no dedicated channel between the members".

The cost of that plan falls on the customer:

- It needs a new public route (with a token), and it requires the customer's entry or external load balancer to pass `Range` and `Authorization` through and to try another backend on a 503, which would have to be written into the installation requirements.
- Until more members hold the package, a request lands on a member that holds it only about one time in three.

**What changed since**

Since ADR 0106 and 0109, the member route (`/_member/`, mutual TLS with member certificates, `member_forward.go`) is a standing channel: business requests reach the leader over it, and `Host.AskMember` asks the same module on another member over it. So "no dedicated channel" no longer holds: the channel is there.

Neither of the two existing transports between members suits a file of a few hundred MiB:

- `Host.AskMember` takes a question and an answer of at most 64 KiB each (`MemberQuestionLimit`), read whole into memory.
- Material replication runs on the material route of the enrollment listener, at most 8 MiB per group (`maxMaterialBatchBytes`) with a bound on one replica too, and is tied to the material inventory and the material proof; it is not for modules.

## Decision

1. **Stream over the member route instead of distributing through the entry.** In `Init` a module states where the files it receives go with `Host.ReceiveMemberFiles(MemberFileReceiver{Dir, MaxBytes, Received})`; while serving it sends a local file to the same module on another member with `Host.SendMemberFile(ctx, member, path, digest, progress)`. The 2026-11-22 plan ("the upload lands on one member, the others fetch it through the entry from `/dl/cluster/<sha256>` with a token in Range requests") is not implemented, and no public route is added; the customer's entry needs no configuration for upgrades.

2. **A file is named by its SHA-256 and sent in pieces, each checked on its own.** The member route gets two paths, answered only for a member's own call (like `ask/`; a forwarded client request always gets 404):
   - `HEAD /_member/file/<module>/<sha256>`: how many bytes this member holds (`X-Gpuworks-File-Held`), and `X-Gpuworks-File-Complete: 1` once it has kept the whole file.
   - `PUT /_member/file/<module>/<sha256>`: one piece, whose headers state its offset, the whole file's size and the piece's own SHA-256. The receiver reads the whole piece into memory first (at most 16 MiB; the sender sends 4 MiB) and checks its SHA-256; a mismatch is answered 422 (`X-Gpuworks-File-Refusal: chunk_digest`) and not one byte is written. An offset other than the length held is answered 409, with how much the member does hold. Only a checked piece is appended to `<sha256>.part` and synced.
   - It is not bound by the 8 MiB groups of material replication; one file is at most `MemberFileLimit` (4 GiB), and a module may bound it further (`MaxBytes`).

3. **The whole file is checked against its name once more before the module gets it.** After the last piece the receiver reads the whole file from disk and computes its SHA-256. If it does not match the name (for example the partial copy on disk was damaged by a power loss), the partial copy is removed and the answer is 422 `file_digest`; the sender sends from the start. If it matches, it is renamed to `<sha256>`, the directory is synced, and the module's `Received(ctx, digest, path)` is called. An error from the module refuses the file: it is removed, the answer is 422 `refused`, and the sender gets `ErrMemberFileRefused` and does not retry.

4. **A transfer resumes from what the member holds.** Each round the sender first asks with `HEAD` how much the member holds, and sends from there. A broken connection, a member that restarted and a route that moved (`SetMemberRoute`) are each one failure: after a back-off the sender asks again and goes on. It gives up after 8 failures in a row (`ErrMemberUnreachable`); every piece the member keeps resets the count. A member that holds every byte but stopped before it kept the file is sent the last piece again, and the receiver completes the check and the hand-over on it. A member without room (less free space than the remaining bytes plus 64 MiB) answers 507 `no_space`, which, like a module's refusal, is not retried.

5. **The files sit in the module's own directory, and the module manages them.** `Dir` must be an absolute path inside the data directory; the names `<sha256>` and `<sha256>.part` belong to this mechanism. After the hand-over the file stays where it is, and the same SHA-256 sent again is answered "held"; once the module removes it, the next send starts from the beginning. The open-source side records no state: which member holds which file is told by the files themselves.

6. **A rolling upgrade shows in the public progress document.** An upgrade that leaves the schema alone replaces the members one after the other while business stays open, and nothing marks it in the database, so `GET /api/v1/cluster/upgrade-progress` used to answer `idle` throughout. Now, while the maintenance phase is `serving` and no migration is pending, the answering member asks the other members over the member route which build each runs (`GET /_member/build`, answered with the release and the commit, one second per member): when a member runs another build the state is the new `rolling`, and `members.on_target` is the number of members running the answering member's build (itself included). The document still holds only a state code and counts, no release, address or text.
   - "Target" is relative to the answering member: polled through the entry, a new and an old member each count their own build.
   - A member that does not answer is not counted. While only one member has been replaced and is restarting, the other two run the same build and the document briefly answers `idle`. This stretch is covered once the upgrade executor writes its current step into the replicated store (a later stage of the console cluster upgrade).

## Not done

- No public download route, token or Range; the entry is not asked to pass any header through.
- No state of files, transfers or rolling upgrades in the database.
- No compression and no parallel pieces: the upgrade package is already compressed, the members share one site's network, and sequential pieces with a check each are enough.

## Verification

- `internal/server/app/member_files_test.go`: over the real mutual-TLS member route, a file arrives whole and is handed to the module once; a damaged piece is refused and the length the member holds stays; a piece damaged in transit is sent again; a transfer resumes from what the member holds and sends only the rest; a copy held whole but not kept is completed; a copy that does not match its name as a whole is discarded and sent again from the start; a module's refusal, a file over the bound and a member without room are not retried; only a member's own call is answered.
- `internal/server/app/member_files_dqlite_test.go`: three members' Apps on a replicated store run by the real database helper, whose member route `memberHandler` builds, with a module that registered its receiver through its `Host`; a 600 MiB file is sent to the two other members and checks there; one piece to member 2 is damaged in transit, refused and sent again; member 3 restarts after it holds 128 MiB (its route closes and comes back on a new address), and the transfer resumes from what it held.
- `internal/testenv/extmodule/contract_platform_test.go` `TestASingleServerHasNoMemberToStreamTo`: on a single server `SendMemberFile` answers `ErrNotClusterMember`; registration checks that the directory is inside the data directory, the bound, the function, once per module and only in `Init`.
- `internal/server/app/cluster_upgrade_progress_test.go`: the literal wire JSON of `rolling`; the members report their builds over the member route, and a member that is down is not counted.

<!-- translation-source-sha256: 69196fe3700bb3acbb6177e18cd50199ca15e961d94f71e081a95056010ee071 # ADR 0123: A Module Streams Large Files to the Other Members over the Member Route; a Rolling Upgrade Shows in the Progress Document -->
<!-- translation-source-sha256: 27b7e03a516cae484b1c0682ace059b1a30d18fe36e82b53d2054e5c011afa63 ## Background -->
<!-- translation-source-sha256: 68d11fe75dbbe09b10134dadbddd6f5aff8c52e5d7b29e7e5cbf4770fcc06751 ## Decision -->
<!-- translation-source-sha256: 5b922bac6f1529ff3ff0aeb4d25e4fffe9857ba93ece863e71fddb3433f779f1 ## Not done -->
<!-- translation-source-sha256: 88bd195c6bd4ac8f627f44c4ea56d9fd7711a86ae3fc79d4208a2799abb5e117 ## Verification -->
