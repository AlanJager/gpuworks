# ADR 0125: A Member Compares the Stalls of Its Own Log Writes and Database Main Loop with What Its Tier Allows and Warns with a Code; the Tier Recommendation Rule Lives in `storagetier`

Date: 2026-12-05 · Status: proposed (GWKS-754; the second half of GWKS-751; the threshold, the signals and how the suggestion is put were decided by the product owner on 2026-12-05, see "Decision Record" and "The Three Elections, Reconciled")

## Background

Every commit of a control-plane cluster waits for a majority of members to write the Raft log to disk. A follower answers the leader only once its write is done, and a leader that gets no majority answer within one election timeout steps down. With three members, one follower's stall costs only one answer and the leader keeps its majority. When the three share one kind of storage (shared network storage, for example) they often stall together, and then the leader gets no majority and steps down. The tier (`storagetier`) sets the election timeout: 15 × the database latency, 150 ms for `standard`, 750 ms for `slow-storage`, and 15 × N for `slow-storage@<N>ms`, where N is 10 to 200.

The three members of the soak cluster run `slow-storage`. In one hour:

- Of the `health` records the helper wrote, about 90% had a `log_write_max_ms` over 1 s. The longest first reported was 1.9 s; the records around the three elections hold 2543 ms ("The Three Elections, Reconciled"; the maximum over the whole hour was not counted). The helper writes such a record only when some measure passes a share of the election timeout, so this is a share of written records, not of minutes.
- Each member's `slow_log_write` showed about 70 writes of 500–1000 ms and about 110 over 1 s.
- With no fault injected, there were 3 elections (a follower's `election_timeout`, `since_leader_contact_ms` 839–1382). The reconciliation is in "The Three Elections, Reconciled": two came from the leader's database main loop running late past the election timeout, and one most likely from two followers' log writes stalling together.

All an operator can see is `event=health … log_write_max_ms=…` in the role records. `roleTracker` (`internal/server/cluster/role_events.go`) parses every record, follows the changes of leader and writes `health` to the log at warn level, but does not read the measured values out of it; neither `cluster-status`, healthz nor the console shows them. What the operator sees is repeated leader changes with no stated cause.

GWKS-751 (enterprise repository !111) fixed the recommendation of install and preflight: storage slower than assumed gets `slow-storage@<N>ms`, with N stepping up by 10 ms from 50 ms to the first value whose election timeout is at least 1.25 times the longest measured synchronous write; a longest write above 2.4 s counts as too slow. That rule now lives in the enterprise repository's `server/clustercli`, and a running cluster makes no such judgement. Root cause class: definition. Nothing relates the stalls measured at run time to the tier's election timeout.

## Decision

1. **The tier recommendation rule moves to the open-source `storagetier`, shared by both repositories.**
   - New: `storagetier.ForLongestStall(longest time.Duration) (Tier, bool)`. From `SlowStorage`'s latency (50 ms), stepping up by `LatencyStep` (10 ms), it returns the first tier whose `ElectionTimeoutFor(N)` is at least `longest × StallMargin`. `StallMargin` is 1.25, computed as the integer ratio 125/100. The tier is spelled as `WithLatency` spells it: 50 ms is `slow-storage`. When even `MaxLatency` does not cover it, it returns `false`.
   - `LongestCoveredStall()` is `ElectionTimeoutFor(MaxLatency) / StallMargin`, which is 2.4 s.
   - After the open-source pin is bumped, the enterprise repository calls it and deletes its own copy in `clustercli` (`clusterStorageLatency`, `clusterStorageMarginPercent`, `clusterStorageLatencyStep`). The boundary table (600 / 600.1 ms, 2400 / 2400.1 ms, 1.9 s → `@160ms`, 2.25 s → `@190ms`) moves with the rule into `storagetier`'s tests. The enterprise repository keeps the tests of its install decision.
   - The 1.25 margin is used both to choose a latency (a 30-second measurement misses the rarer, longer stalls) and as the run-time warning's threshold (decision 2): a tier the install check would not recommend also warns at run time; the two are one rule.
   - New: `storagetier.RollingSteps(from, to Tier) []Tier`, the tiers of each step when going from `from` to `to` by restarting one member at a time. Each step takes the slowest latency, in 10 ms steps, that `RollsWith` allows, until `to`. From `slow-storage` to `@190ms` it is `@160ms`, `@190ms`.

2. **The input is the existing `health` role record; the database helper only lowers one write threshold.**
   - The helper takes its statistics once a minute. It writes a `trigger=interval` `health` record only when some measure passes a share of the election timeout. Today the share for log writes is the whole election timeout (`log_write_max_ms ≥ election_timeout_ms`); the other measures have lower ones (a quarter for the main loop running late, half for the two answer gaps). After a role change it writes one more, `trigger=role_change`. So a `health` record does not always mean a log write passed, and a quiet minute has no record.
   - **The helper change**: the write threshold for log writes drops from the election timeout to the election timeout × 4/5 (`logWrite` in `limitsFor`, enterprise repository `dqlite/cmd/gpuworks-dqlite/rolelog.go`), which is decision 1's ÷ 1.25; the 749/750 pair in its test table becomes 599/600. Without it, a minute whose longest log write falls between the election timeout ÷ 1.25 and the election timeout has no record, and the warning cannot see it. The main loop's write threshold is already a quarter of the election timeout, below ÷ 1.25, and does not change.
     - **Shipped together**: the helper and the server ship in the same enterprise release. The enterprise edition is not released yet and makes no compatibility promise, so there is no compatibility path. One fact only: an older helper makes the warning under-report and never raise a false one.
     - **Record volume**: `health` stays at most one record a minute per member (the statistics are taken once a minute), so the role records grow at the same bounded rate; the record is now also written in minutes whose log writes fall between 4/5 and 1 times the election timeout.
     - **Build**: this is a change to the cgo helper, so the helper's sha changes and its native build has to run; whoever bumps the enterprise edition's open-source pin has to rebuild the helper with it. The helper protocol version (`cluster.HelperProtocolVersion`) does not change, because the record format is the same.
   - Every record carries `election_timeout_ms` (what this member's database runs now), `log_write_max_ms` and `loop_late_max_ms`.
   - **Two measures count, both the member's own**: log writes (`log_write_max_ms`) and the database main loop running late (`loop_late_max_ms`). The grounds are in "The Three Elections, Reconciled": of the three, two came from the leader's main loop running late and one most likely from log writes. While the main loop is late past the election timeout, this member neither sends heartbeats nor answers, and that causes an election just as a log-write stall does. `ack_gap` and `leader_gap` do not count: they measure other members' stalls (a follower slow to write, or a leader not sending), so counting them would make one member warn about another member's storage, which that member's own window already counts.
   - A record's stall `stall_ms = max(log_write_max_ms, loop_late_max_ms)` makes its minute an **over** minute when `stall_ms × 1.25 > election_timeout_ms`: by decision 1 the tier does not cover that stall. The comparison is in integers (`stall_ms × 125 > election_timeout_ms × 100`).
   - The window reads every record, whether or not the record is written to the log: like `follow`, it is handled before `admit`'s budget of 240 records a minute.
   - A known blind spot: the helper reads and resets a period's statistics first, and only then does its own repeat limit decide whether a `role_change` `health` is written. When that record is held back, its evidence is lost.
   - `slow_log_write` is not used: it is written from 500 ms and merged every 10 seconds, so its count is neither the number of stalls nor the number of minutes, and `health` already carries each minute's maximum.
   - The role record format is no versioned contract with the helper (`role_events.go` says so at the top). A record with a missing or unparsable field is not counted and is no error.

3. **Window, firing, clearing and hysteresis.**
   - **Window**: a ring of 15 one-minute slots, slotted by the server's monotonic clock. Each slot holds three things: whether the minute was over, the minute's largest `log_write_max_ms`, and its largest `loop_late_max_ms`. The window also holds one election timeout: the one the helper runs changes only when the server restarts, and a server restart clears the window. The tier name comes from `cluster.ProcessStorageTier()`.
   - **Evaluated by the clock**: a quiet minute has no record, so records do not advance the window. Every read (healthz, a member's question, a record arriving) first lets expired slots leave the window by the current monotonic clock and then evaluates. A change of state takes effect, and is logged, at that evaluation. With no records and no reads, a change is seen and logged only at the next read; that changes no verdict anyone sees.
   - **Firing**: the warning stands once the window holds 3 over minutes.
   - **Clearing**: once standing, the warning clears only when the window holds no over minute (15 minutes in a row without one). With 1–2 over minutes the state stays as it is and does not flip back and forth at the threshold.
   - **Why 3 in 15**: one stall may be incidental (a snapshot, a backup). Three in 15 minutes is about one chance of a step-down every 5 minutes, the same order as what was seen on the same storage: on `standard`, an idle cluster changed leader by itself about every 5–6 minutes. With an over record every minute the warning stands after 3 minutes; on the soak cluster each member had 59–68 records with `log_write_max_ms ≥ 600` in the hour ("The Three Elections, Reconciled"), nearly one a minute.
   - **No record, no evidence**: when the helper writes no `health` (storage is fine, or the helper does not write such records) there is no warning. The warning rests on positive evidence only.
   - **Suggested tier**: `ForLongestStall` of the largest stall (the larger of the two measures) among the window's over slots. When there is none (the longest is over 2.4 s), the third code is given (decision 4). The suggestion names the final tier and each step from the tier this member runs to it (`RollingSteps`).
   - **Owner and lifetime (ADR 0066)**: today `cappedStderr` creates a new `roleTracker` each time the helper starts. The window is a named type with its own lock in `internal/server/cluster`, `storageStalls`. `DatabaseConfig` hands it per database node to `startHelperAs`, which gives it to the `cappedStderr` and `roleTracker` built at each start, and they write to it. When `DatabaseConfig` names no window (`nil`), the server process's window `processStorageStalls` is used, held per process like the process's tier (`ProcessStorageTier`). The database nodes a server starts name none, so a server process has this one window, and a helper restarted in place writes to the same window; only the `cluster` package's own tests name a window (the field is unexported), to keep the records of the database processes they start out of the process window other tests read. healthz and the enrollment-listener question read a snapshot of the process window through the read-only accessor `cluster.StorageStalls`. When the helper exits unexpectedly the server exits with it (`helperDied`), so in practice the window lives as long as the server process. A tier change restarts the members, and the evidence gathered under the old tier goes with it. Nothing is stored; no new persisted fact.
   - **Log**: one line only on a change of state (`warn` when it fires, `info` when it clears), with all the parameters below; not one per record.

4. **Codes, parameters and copy (ADR 0067).** Defined in `internal/server/messages`, because they pass only between servers, as a typed `code` field, and never through readyz. They carry the `CLUSTER_` prefix, like the cluster's other codes. The threshold parameter `threshold_ms` is the election timeout ÷ 1.25; `steps` is the list of tiers `RollingSteps` gives, joined with "→" by the client for its language.
   - `CLUSTER_STALLS_EXCEED_TIER`, parameters `tier`, `election_timeout_ms`, `threshold_ms`, `log_write_max_ms`, `loop_late_max_ms`, `over_minutes`, `window_minutes`, `suggested_tier`, `steps`:
     - en: "In {over_minutes} of the last {window_minutes} minutes this member stalled longer than storage tier {tier} allows ({threshold_ms} ms): log writes up to {log_write_max_ms} ms, main loop up to {loop_late_max_ms} ms late. On each member in turn, change the storage tier and restart, going through {steps}."
     - zh: "近 {window_minutes} 分钟有 {over_minutes} 分钟停顿超过档位 {tier} 能容忍的 {threshold_ms} 毫秒（写盘最长 {log_write_max_ms}、主循环晚到 {loop_late_max_ms} 毫秒）。请逐个成员更换存储档位并重启，依次换到 {steps}。"
   - `CLUSTER_STALLS_TIER_RECORDED`, parameters `tier`, `election_timeout_ms`, `threshold_ms`, `log_write_max_ms`, `loop_late_max_ms`, `over_minutes`, `window_minutes`, `recorded_tier`: the tier this member records is already no faster than the suggested one; it just has not been restarted.
     - en: "In {over_minutes} of the last {window_minutes} minutes this member stalled longer than storage tier {tier} allows ({threshold_ms} ms): log writes up to {log_write_max_ms} ms, main loop up to {loop_late_max_ms} ms late. It already records {recorded_tier}, which covers that: restart this member."
     - zh: "近 {window_minutes} 分钟有 {over_minutes} 分钟停顿超过档位 {tier} 能容忍的 {threshold_ms} 毫秒（写盘最长 {log_write_max_ms}、主循环晚到 {loop_late_max_ms} 毫秒）。已记录的 {recorded_tier} 能容忍，请重启本成员。"
   - `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER`, parameters `tier`, `election_timeout_ms`, `threshold_ms`, `log_write_max_ms`, `loop_late_max_ms`, `over_minutes`, `window_minutes`, `limit_ms` (2400):
     - en: "In {over_minutes} of the last {window_minutes} minutes this member stalled past {threshold_ms} ms, the longest more than any tier allows ({limit_ms} ms): log writes up to {log_write_max_ms} ms, main loop up to {loop_late_max_ms} ms late. Move its data directory to faster storage or a less loaded host."
     - zh: "近 {window_minutes} 分钟有 {over_minutes} 分钟停顿超过 {threshold_ms} 毫秒，最长超过所有档位的上限 {limit_ms} 毫秒（写盘最长 {log_write_max_ms}、主循环晚到 {loop_late_max_ms} 毫秒）。请换更快的存储或负载更低的主机。"
   - The copy goes into the en/zh files of `ui/src/i18n/locales` and follows the page copy rules (`scripts/ui_copy_audit.mjs`: in Chinese a message is at most 80 characters, a placeholder counting as two, with at most two sentences and one "；"; in English at most 240 characters). It states only the measured stalls and the next step (the last of `steps` is the final tier). The command that changes the tier, `cluster-storage-tier --set`, and stopping every member to change it in one go with `--offline`, do not fit in that length; they come from the cluster-wide suggestion line of `cluster-status` and from the enterprise how-to "Adjusting the election timing", and the console's cluster notice has its own copy in the enterprise repository (decision 6). This changes how decision record item 6 is put; see the note there. The English text is also the fallback in `messages`, and `cluster-status` uses it as is.

5. **A notice only; service does not change.**
   - The warning takes no part in ADR 0109's liveness, readiness, business admission or entry candidacy. The public `/healthz` and `/api/v1/readyz` do not change.
   - Reason: stalls are a property of the host and its storage. Taking one member out does not make the other two faster, and when all three share one kind of storage, taking members out on the warning would take out all of them.
   - The tier is not changed automatically: a change restarts the members one at a time and changes the recovery target (a slower tier recovers more slowly after the leader really fails), which is the operator's decision.

6. **Where it shows.**
   - **The authenticated `/api/v1/healthz`**: `MemberAnswers` gains `storage_stalls`, present only while the warning stands, with `code`, `tier`, `recorded_tier`, `election_timeout_ms`, `threshold_ms`, `log_write_max_ms`, `loop_late_max_ms`, `over_minutes`, `window_minutes`, `suggested_tier` and `steps` (only with the first code) and `since` (when it fired). It reads this member's own window and sends no request.
   - **`cluster-status` and the console share one channel: a new question on the enrollment listener, `cluster-storage-stalls`.** Today `cluster-status` asks no other member about timing (it connects to the database ports and probes readyz). The `ClusterObservation` the console reads is the same `cluster-status` observation run in process (`observeClusterStatus`).
     - A member asks the new question with this installation's member identity, through the same kind of client as `ClusterMemberTimings`. The answering member reads only its window snapshot and the file in which its installation records its tier (for the second code), not the database. An old member does not know the question; its answer is shown as unknown, apart from "no warning".
     - An observation asks each member once, its own server included. `ClusterObservedMember` carries each member's result. A member whose database port was not found open, or whose enrollment listener address is not known, is not asked and counts as unknown. `ClusterObservation` also carries a cluster-wide suggestion: the tier that covers the longest stall any warned member measured, with each step from the fastest tier a warned member runs (`storagetier.ForMembers`), because all three members must run one tier. When a warned member has the second code (it already records a slower tier and only waits for a restart), that tier is the suggestion, so it is not undone. When no tier covers the stall, the cluster-wide line only says the storage is too slow. The server works out the cluster-wide suggestion; the console does not combine anything itself. A member's own `steps` follow only that member's measured stalls; when the members' storage differs, the cluster-wide suggestion is the one to follow.
     - While any member warns or cannot say, `cluster-status` writes a line for every member: the English fallback copy for a warning, `unknown` with the reason for a member that cannot say, `none` for a member without a warning; when a member warns it ends with the cluster-wide suggestion. When every member answers and none warns it writes one `none` line.
   - **Console**: the enterprise repository's cluster module shows each member's result as one of the member's checks (`MemberDTO.Checks`, name `storage_stalls`, severity warning) and the cluster-wide suggestion as `StatusDTO.Notice`. The check is localised by code with the copy of decision 4; the cluster notice uses the enterprise repository's own `notice.storage_stalls` (parameters `suggested_tier` and `steps`: the tier every member needs and each step of restarting the members one by one) and `notice.storage_too_slow` (parameter `limit_ms`), because decision 4's copy describes one member's measured stalls. This step follows in the enterprise repository.
   - **Docs**: the role record section of `docs/explanation/control-plane-cluster.md` explains how this warning relates to `health`; the healthz fields in the API reference are updated, and `aihelper/apidocs_gen.go` is regenerated; `CONTEXT.md` gains a "storage stall warning" entry.

7. **What the operator does.** Go through the warning's `steps` with `gpuworks cluster-storage-tier --set <tier>`, restarting one member at a time at each step (the steps in the enterprise how-to "Adjusting the election timing"), or stop every member and use `--offline` to go to `suggested_tier` at once.
   - Two timings can run side by side when `RollsWith` holds: three times the slower side's heartbeat interval is no longer than the faster side's election timeout. From `slow-storage` (election timeout 750 ms) one step goes at most to `@166ms` (heartbeat 249 ms × 3 = 747 ms), which is `@160ms` in 10 ms steps.
   - A further suggestion (for example `@190ms`) takes two steps, A member's warning reads "going through `@160ms` → `@190ms`", the last step being the end point; the cluster-wide suggestion line of `cluster-status` reads "every member needs storage tier `@190ms` … going through `@160ms` → `@190ms`; or stop every member and use `--offline` to go to `@190ms` at once", so the operator sees the end point and both ways at once. The command still checks and refuses a step that is too large.
   - After the change and restart the window is empty, and only new evidence under the new tier warns again.
   - The third code has no tier to change to; the only remedy is to move the storage or the host.

## Options Not Taken

- **The leader gathers every member's records**: that needs a new push between members, and each member only has to judge its own storage. The gathering is on the reading side (`ClusterObservation`).
- **Reusing the upgrade status question** (`enrollment.ClusterUpgradeResponse`, the one `ClusterMemberTimings` uses): the answering member reads the upgrade markers from the database every time, and an upgrade-protocol answer would carry a fact unrelated to upgrades.
- **The member route** (`/_member/…`, modules via `AskMember`): the in-process server could use it, but `cluster-status` is another process and has no member-route transport. The enrollment listener serves both.
- **Storing it in the database or in a member file**: that is a new persisted fact, and the server works it out again within minutes of a restart.
- **Closing readiness or removing the member from the entry on the warning**: see decision 5.
- **Changing the tier automatically**: see decision 5.
- **A new record or field from the helper**: `health` already carries the two values needed; only one write threshold drops (decision 2). A new record or field would also touch the helper's protocol version with the server.
- **Counting `slow_log_write`**: see decision 2.
- **A threshold equal to the election timeout** (warn only on stalls that really pass it): a tier the install check would not recommend (for example `@150ms` for a measured 1.9 s) would not warn at run time, and the two rules would differ. The product owner chose ÷ 1.25 on 2026-12-05.

## Trade-offs

- The window counts minutes: it fires after 3 minutes at the earliest and clears after 15. That is slower than judging record by record, but one stall does not warn and the state does not flip at the threshold.
- The judgement rests on the helper's `health`. If the helper changes how it writes, the warning goes silent (no warning on failure) rather than raising false ones. The parsing tests of `role_events` and the soak acceptance catch that.
- The warning is per member. When the three members' storage differs, their suggestions differ; the cluster-wide suggestion is the tier that covers the longest stall, which costs the faster members recovery time they would not need.
- When only one follower stalls, the warning still stands, although that one stall alone does not make the leader step down. It says this host is slower than the tier assumes, and once it becomes leader after a change, it will step down.

## Cost (at 1000 Nodes / 3000 Instances)

- One fixed 15-slot array per member. Each `health` record costs one parse and one O(1) update: normally at most 1 a minute, a few more around a role change.
- No database read or write, and nothing per node or per instance: 1000 nodes add no operation.
- On reads:
  - Each healthz call evaluates by the clock once and copies one small object.
  - Each cluster observation sends one more mTLS request on the enrollment listener to each member, and the answering member reads no database. With three members that is three requests. The observation's probes run one after the other, so a member that does not answer makes the observation wait one more probe timeout (2 s in the enterprise cluster module).
  - Operators run `cluster-status` by hand. The enterprise cluster module caches the console's observation for 3 seconds, so while the page is open each member gets at most one request every 3 seconds, and none while it is closed.

## Verification

- `storagetier`: the `ForLongestStall` boundary table (see decision 1), and `LongestCoveredStall() == 2400ms`.
- The window (injected monotonic clock, no database):
  - It fires on the 3rd over minute, not the 2nd.
  - With 1–2 over minutes the state stays as it is.
  - With no records at all, a read at the 15th quiet minute clears it, and one at the 14th does not.
  - A `health` where only `ack_gap` or `leader_gap` passed does not count as over; one where only `loop_late` passed does.
  - Records with missing or unparsable fields are not counted; records not written to the log are counted.
  - It survives another start of the helper in the same server process.
  - A longest stall above 2.4 s gives the third code; a recorded tier already no faster than the suggestion gives the second.
  - The state is logged once, only when it changes.
- Wire format:
  - The literal JSON of healthz's `storage_stalls` and of the new question. Left out while no warning stands; `suggested_tier` left out for the third code.
  - When an old member does not know the new question, it shows as unknown.
- Golden output of `cluster-status`'s member lines and cluster-wide suggestion; the cluster-wide suggestion of `ClusterObservation`. The en/zh copy and the i18n check.
- Soak acceptance: on `slow-storage` the warning stands within minutes. With the stalls measured in "The Three Elections, Reconciled" (log writes up to 2543 ms) the suggestion is that the storage is too slow (the third code); if the window's longest were only 2.25 s, it would be "the tier needed is `@190ms`: going through `@160ms` → `@190ms`". The soak cluster now runs `@160ms` (election timeout 2.4 s, threshold 1.92 s) and with the same stalls would still warn.
- The helper: `limitsFor`'s test table says a log write of 599 is not written and 600 is (election timeout 750 ms).
- `RollingSteps`: `slow-storage` → `@190ms` is `@160ms`, `@190ms`; `slow-storage` → `@160ms` is one step; every adjacent pair satisfies `RollsWith`.
- Threshold: a stall of 600 at 750 is not over, 601 is; the integer comparison has no floating-point error.

## Decision Record (2026-12-05)

1. **Where it goes**: a new ADR 0125, not an amendment of ADR 0109 (0109 is about member serving state, and this warning does not change serving state).
2. **The threshold** (product owner): the longest stall past the election timeout ÷ 1.25, the same rule as GWKS-751's install recommendation; for it the helper lowers its write threshold for log writes (decision 2).
3. **The signals** (product owner: reconcile first, then decide): the reconciliation is in the next section. The member's own log writes and main loop lateness count; `ack_gap` and `leader_gap` do not (decision 2).
4. **Window and hysteresis**: fire on 3 over minutes in 15, clear only after 15 minutes in a row without one.
5. **The channel**: a new question on the enrollment listener, `cluster-storage-stalls`.
6. **How the suggestion is put** (product owner): the final tier with its steps, for example "the tier needed is `@190ms`: first `@160ms`, then `@190ms` (or `--offline` at once)". As implemented, this wording stays whole in the cluster-wide suggestion line of `cluster-status`; a member's warning copy, bound by the 80-character rule, gives only the tiers in turn (the end point is the last one) and no `--offline` (decision 4). This change awaits the product owner's confirmation.
7. **Where it shows**: not on the public `/healthz` or readyz. readyz decides the entry's backends, and a warning must never take a member out.

## The Three Elections, Reconciled

Material: the role records of the soak cluster's three members (`slow-storage`, election timeout 750 ms, no fault injected; a restart of the members one at a time at 10:00–10:04, after which all three still ran 750 ms) from 70 s before to 5 s after each election, read only; the members are called m31, m30 and m26. Times are host time. Each log-write value in the table names the period of the `health` record it comes from.

| Election | Leader at the time | Leader side | Follower side | Cause |
|---|---|---|---|---|
| 09:34:33 (m26 won) | m30 | `loop_late late_ms=1580`, then stepped down on `higher_term`; log writes up to 1670 ms in 09:34:04–09:34:34 (at 09:34:09), the last `slow_log_write` 597 ms at 09:34:27 | m26 `election_timeout`, `since_leader_contact_ms=1158`; m31 `839` | The leader's main loop ran 1.58 s late, past the election timeout, with no heartbeat meanwhile. 40 s before (09:33:55) all three members had log writes of about 2 s at nearly the same moment |
| 09:44:03 (m30 won) | m26 | Main loop normal (`loop_late_max_ms=4`); `step_down reason=no_majority_contact`, both followers' answers missing for 1275–1279 ms | In the records covering the election, m30 log writes up to 2252 ms (no matching `slow_log_write`, time unknown), m31 1546 ms (09:43:47, 13 s before contact was lost); both `election_timeout` (m30 1382 ms, m31 1033 ms and 877 ms, twice) | Most likely both followers' log writes stalled together and the leader got no majority answer, but the records cannot place the stalls at that moment. The leader's `peer_io` shows it kept sending (`send=75`), yet m31 received nothing for 1033 ms with a normal main loop; log writes do not explain that, and it may have been the network. The writes of about 2 s on all three members at 09:33:55 caused no election |
| 10:08:26 (m30 won) | m31 | `loop_late late_ms=1853`, `step_down reason=no_majority_contact` (`since_check_ms=1928`); its own log writes up to 254 ms in the 26 s before the election (1610 ms in the minute before that) | m30 log writes up to 2543 ms, m26 1576 ms; both `election_timeout` (1371, 1130 ms) | The leader's main loop ran 1.85 s late, past the election timeout |

- Of the three, two came from the leader's main loop running late, and one most likely from log writes, possibly from the network. Neither late main loop came with a `slow_step`, so the loop was not busy in one step but did not get its turn (the process was not scheduled, or was blocked in a system call, writing to disk included); the role records cannot tell which. At 10:08:26 the leader's own log writes in the 26 s before were at most 254 ms, so it was not a disk write; at 09:34:33 that cannot be ruled out. Both measures count, so the warning's verdict is the same either way.
- `health` records: 63–71 per member in 09:12–10:12 (53–59 `interval`, 5–12 `role_change`, the latter including those from the 10:00–10:04 restart), of which 59–68 had `log_write_max_ms ≥ 600` and 59–67 `≥ 750` (log writes only; main loop lateness was not counted). Nearly every minute is over, so the warning stands within minutes. Only 0–1 records fall between 600 and 750 ms, so lowering the helper's threshold does not change this cluster's verdict, though it would on storage that is less slow.
- The longest log write in the records around the three elections is 2543 ms, longer than the 1.9 s cited in the background (the maximum over the whole hour was not counted). By decision 1 it is over 2.4 s and no tier covers it; on the window's maximum this cluster gets the third code, not a tier. The main loop's longest lateness is 1853 ms, which needs `@160ms` (2.4 s ≥ 1853 × 1.25 = 2316).
- So the measures that count are the member's own log writes and main loop lateness (decision 2). In these three elections, `ack_gap` and `leader_gap` were the result of other members' stalls and do not count. If the 09:44:03 election was in fact the network, neither counted measure sees it; the network is no matter of the storage tier, and this warning does not cover it.

## Consequences

- A running cluster whose log-write or main-loop stalls often pass what its tier allows gives a coded warning, the final tier and each step; the operator no longer has to work it out from the role records.
- The install recommendation and the run-time recommendation come from one function and cannot give two answers.
- The enterprise repository needs three follow-up changes: the helper lowers its write threshold for log writes, `clustercli` calls `storagetier.ForLongestStall`, and the console shows the check and the cluster-wide suggestion. The last two come after the open-source pin is bumped.

<!-- translation-source-sha256: 894d05c5f36e26dece667fbb67517b4a81636a36118bfc68f73cf139a4cd3081 # ADR 0125: A Member Compares the Stalls of Its Own Log Writes and Database Main Loop with What Its Tier Allows and Warns with a Code; the Tier Recommendation Rule Lives in `storagetier` -->
<!-- translation-source-sha256: 996e37beb61994f26b56aff6eacaacfa690272a2b536b5fd3468b620ee5ac37f ## Background -->
<!-- translation-source-sha256: e11411d72a357b2e9546992aa7588880fccd7b245263daf6d0065aed9fc95fdb ## Decision -->
<!-- translation-source-sha256: b646a662e9541bc183d364ad22609568dafd0f866abeddd256ebec8bbe496b98 ## Options Not Taken -->
<!-- translation-source-sha256: df506b842e7dd86fc891060d0a9a1baff2bc263504e5d58adc067dad0a170eb7 ## Trade-offs -->
<!-- translation-source-sha256: 49a832665246f6696d6f0267f20455379645e5c58d7e384731f28dee09a0cb6b ## Cost (at 1000 Nodes / 3000 Instances) -->
<!-- translation-source-sha256: f1a6ce648428fde2813dcafcee86dd44acf7ae05ae35ffd44a3f9da1a2b3221d ## Verification -->
<!-- translation-source-sha256: 5d726d122ea46f95be77f3dae79578b7797631e511c261e63805d9616046492a ## Decision Record (2026-12-05) -->
<!-- translation-source-sha256: 94e12b303bc4712a9e972de95f0aa43ebddbc46e52927ce32bc6c3adb5be1b16 ## The Three Elections, Reconciled -->
<!-- translation-source-sha256: f0ebdae0e2bf5b455f92df79a3ce233a51c908346399c6f03d28f3eb7cd048fa ## Consequences -->
