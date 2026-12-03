# ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database

Date: 2026-12-01 · Status: Accepted (adds a `cli.Options` extension point to [ADR 0070](0070-extension-tiers-and-edition-boundary.md), used by the cluster runtime of [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md); does not change the `InstallHook` contract). Amendment proposed on 2026-12-03: a new binary's `install` and `upgrade` convert a SQLite single node, and upgrades driven by an already-shipped binary are refused with a code, replacing decisions 3 and 7 and the last item of Consequences and amending two points of decision 2; see "Amendment (2026-12-03)" at the end

## Background

A separately built server adds to the command line through `cli.Options`: modules, extra subcommands, and install hooks (`selfinstall.InstallHook`). An install hook is a host step. `install` runs it before writing the service definition and starting the service, and `upgrade` runs it after staging the new release and before stopping the service. Either way, the previous service may still be running.

In a build with the cluster runtime (`linux && dqlite`), a single node's main database is a single-member replicated database (`gpuworks.db.dqlite`). Such a build refuses to start over an existing SQLite main database (`gpuworks.db`) and does not convert it itself (`store/runtime_dqlite.go`). The offline conversion function `store.ImportRuntimeSQLite` exists: it converts in place, keeps a consistent backup of the database and archives the source. But no command or install step calls it, so a SQLite single node switched to a build with the cluster runtime does not start.

The conversion has preconditions that none of the existing install hooks can meet:

- The service must be stopped: the conversion needs the database to itself, and old binaries do not honor the runtime lock.
- It must run as the user the service runs as: the replicated database directory must be owned by the uid running the service (`runtime_dqlite.go`), while `install` runs as root.
- The source must be at the current schema: an older database is first migrated with the SQLite backend.
- The original `master.key` must be there: the conversion never generates a new key.
- The data directory must hold no unfinished restore or conversion.

Only the new build's own binary can do this. `upgrade` runs the installed, older binary:

- it takes only the archive member named `gpuworks` (`stageUpgradeBinary`);
- it starts the new binary itself, probes it for 60 seconds, and restores its snapshot when the probe fails.

On that path the only code of the new build that runs before the probe is `serve`. There is no database helper `gpuworks-dqlite` beside `serve`, because the old `upgrade` does not place one. Even with one, a conversion longer than 60 seconds would have the snapshot restored over a half-converted directory.

A single-member replicated database used to exist only on cluster members installed with `cluster install`, and the ordinary command line still treats the data directory as holding a SQLite file:

- When `install`, `upgrade` and a rollback hand the tree to the service account, they run `chmod -R g+rwX` over the whole data directory and set setgid on its directories (`selfinstall/user.go:104-107`). The replicated database directory must be reachable by its owner only (`store/runtime_options.go:146-147`), so a single-member replicated database installed by `install` is refused at the service's next start.
- `reset-password`, `migrate`, plugin commands and extra subcommands only know `gpuworks.db` and open it with SQLite.
- The snapshots of `upgrade` and the console upgrade were designed for SQLite only.

## Decision

1. **Stopped-service steps: `selfinstall.ServiceStoppedStep`, registered through `cli.Options.ServiceStoppedSteps`.**

   ```go
   type ServiceStoppedStep interface {
       // Check is read-only; pending means Apply has work to do.
       Check(ctx context.Context, run Runner, layout Layout) (pending bool, err error)
       // Apply runs while the service is stopped.
       Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error
   }
   ```

   - `ServiceAccount` is the user the service runs as: its name, its uid, and the gid of the unit's `Group=` (used by the process-credentials branch; for sudo see decision 4) (the user's primary group without one; 0 for a root service; whoever runs `install` for a detached one). `Check` gets no account: on a fresh install the service account is created after `Check`.
   - Steps run in the order registered.
   - Both methods must be idempotent, because running `install` again after a failure repeats them.
   - A build that registers no stopped-service step has the same command-line behaviour as before.

2. **Order inside `install`.** Applies only to builds that register stopped-service steps.

   > Step 4's pending-install record is now also written by `upgrade`; an `install` with stopped-service steps takes the upgrade lock and, in step 4 when it writes the record, removes this installation's console upgrade marker. See R2 and R3 of "Amendment (2026-12-03)" at the end (proposed).

   1. **Cluster members.** In a build with stopped-service steps, `install` always refuses the data directory of a control-plane cluster member (`selfinstall.ClusterMember`), whether or not a step has work, and changes nothing. Members are installed and upgraded by the cluster commands.
   2. **`Check`.** Runs after preflight and before the binary is replaced and `server.yaml` or data is written; a refusal leaves all of them untouched. Migrating a legacy shared root and recording layout changes happen before preflight, as before.
   3. **Stop and confirm.** Only when a step reports `pending` does `install` stop the service. It first confirms the snapshot fits (the sizes of its members within the free space of the filesystem holding `backups/`), then stops the existing installation's service, using the service mode that installation recorded. With no installation on record (a database in the data directory but no `server.yaml`), preflight's address check stands in for the stop; when `--skip-check` skipped it, install refuses. After the stop it confirms that the listen addresses in `server.yaml` are released, as `upgrade`'s `checkAddrsReleased` does. If they are not, it refuses and starts the service that was running again.
   4. **Snapshot.** The same snapshot `upgrade` takes, written to `backups/` and named after the installed release (`unknown` with no installation on record): the old binary, `gpuworks.db` with its `-wal` and `-shm`, `master.key`, and `server.yaml`. Nothing has changed yet, so the snapshot is a complete way back, also from an in-place migration of an older schema later.

      **The way-back record.** The way back follows `.gpuworks-pending-install.json` in the data directory and is never guessed from release ids, because an open-source build and a separately built server of one tag report the same one. The record is not a fact about the installation. It describes one install that has not completed, in four fields:
      - `snapshot`: the snapshot that install took before it changed anything;
      - `replaced_sha256`: the sha256 of the binary inside that snapshot (the one being replaced);
      - `installed_sha256`: the sha256 of the binary that install put in place;
      - `data`: a fingerprint of the database content, that is the sha256 of `gpuworks.db` and of its `-wal` (a missing `-wal` counts as an empty one), and whether the replicated database exists. It is refreshed to what a failure after the stop left. `-shm` and modification times are left out: a step's `Check` that opens the database read-only rewrites `-shm` and, after a clean close, creates an empty `-wal`, and neither is a change of data. `install` reads the whole database for its snapshot anyway, so the hash costs about the same (around 150 MiB/s on a loaded build machine).

      After the stop, `install` follows this table. "The one the recorded install put in place, database unchanged" means the installed binary's sha256 equals `installed_sha256` and the database fingerprint equals `data`.

      | Record | Snapshot | Installed binary and database | Action | Record becomes |
      |---|---|---|---|---|
      | present | present | the one the recorded install put in place, database unchanged | reuse the recorded snapshot, take none | `installed_sha256` set to this binary, `data` to the current one |
      | present | absent | the one the recorded install put in place, database unchanged | the way back is the cold backup; take none (it would hold the failed build) | as above |
      | present | any | `replaced_sha256` (A restored by hand) | fresh snapshot | a new record |
      | present | any | anything else (D upgraded to since, or a changed database) | fresh snapshot | a new record |
      | absent | — | not this binary | fresh snapshot | a new record |
      | any | — | this binary, outside the first two rows | fresh snapshot (keeps the newest data); the way back is the cold backup, since that snapshot holds this release's binary | removed |

      A new record is `{the fresh snapshot, the binary it holds, this binary, the database now}`. After a fresh snapshot every step's `Check` runs again, since writing it may have used up space a step needs. A refusal then removes that snapshot and starts the service that was running again. Refusals around the stop claim only that this run changed nothing; when the record shows an earlier run already replaced the binary, they say so and name the way back.

      The record is removed after any of these events, because no install is pending any more:
      - `install` completes (the service started and passed its health check);
      - an `install` finds no step reporting work and completes with a healthy service (when an `Apply` succeeded but the service did not start, the recorded snapshot is still the way back);
      - a command-line `upgrade` succeeds;
      - a console upgrade is confirmed.

      A record that was not removed cannot make `install` reuse an out-of-date snapshot. This covers an upgrade or install by an older binary that does not know the record, and a service that started but never became healthy:
      - a binary installed since differs from `installed_sha256`;
      - a server that ran on the database changed its fingerprint.

      If either does not match, the table falls through to "anything else" and takes a fresh snapshot.
   5. **Install as usual.** Replace the binary, write `server.yaml`, run the install hooks, write the service definition, hand the tree to the service account.
   6. **`Apply`, then start.** Before the service starts, `Apply` runs with the `ServiceAccount`.

   On any failure after the stop and before the service starts (not only `Apply`'s, but also writing the configuration, the install hooks, the service definition and the hand-over), `install` does not start the service and returns at once; the service stays stopped. The error names three things: the cause, the snapshot path, and how to restore from the snapshot (with the service stopped, put the snapshot's `bin/gpuworks`, `data/*` and `server.yaml` back, then handle a half-done conversion as the `recovery.txt` in its operation directory says). `install` does not switch back to the previous release by itself: when the conversion fails, the service stays stopped and the data is untouched, and the operator decides whether to go back or fix the cause and run it again.

   When no step reports `pending` (for example, repairing an installation that is already replicated), `install` is the same as before: no stop, no snapshot, and a restart at the end.

3. **`upgrade` and the console upgrade run no stopped-service step.**

   > Replaced by R1 to R3 of "Amendment (2026-12-03)" at the end (proposed); the original text is kept.

   - `upgrade` is run by the installed binary, whose steps belong to the old release. Started from an open-source or older build, it has no steps at all, so a check run by it cannot stop the upgrades that need stopping.
   - Converting inside `upgrade` is not safe either. The snapshot `upgrade` restores when the new release does not start holds only the SQLite files: converting inside `upgrade` and then rolling back leaves a published replicated directory beside the restored `gpuworks.db`, which the next conversion refuses. Nor should a conversion be bound by the 60-second probe.
   - So data changes that need the service stopped happen only in `install`. An upgrade to a build with the cluster runtime over a SQLite main database ends with the new server not starting and `upgrade` rolling back as usual; the refusal in the log (decision 7) names the `install` to run.

4. **Running as the service account: `Command.As`.** `selfinstall.Command` gains `As *ServiceAccount`, and `ExecRunner` then runs the command with that uid and gid:
   - when the effective user is root, by setting the process credentials, with no supplementary groups;
   - when the effective user is that account, as it is;
   - otherwise through `sudo -u '#<uid>' -- env -i <environment> <command>`, with no `-g`: sudo gives the account its own primary group and its supplementary groups from the group database (initgroups). Whatever the account's primary group, a sudoers rule that allows running as that account (the usual `(ALL) ALL` included) allows this; a `-g` other than the primary group is refused by such rules. The native files the conversion writes are owner-only, so their group does not matter, and the hand-over afterwards gives the whole tree to the service group.

   A command with `As` gets a fixed minimal environment (`PATH`, `HOME=/`, `LANG=C`), and its working directory is the one the caller names (the conversion step uses the data directory). Through sudo, `env -i` clears the variables sudo adds, so the child sees the same environment whether root runs it directly or it goes through sudo, and nothing of the caller's, such as `GPUWORKS_DQLITE_BIN` or `GPUWORKS_MASTER_SECRET`, reaches it.

   A stopped-service step that works on the database uses it to run the installed binary again; the database work happens in that child, and new files belong to the service account from the start. The child runs the very binary that is about to serve, so the database is migrated to the schema it will use.

5. **A replicated database directory counts as an existing database.** When the data directory holds only `gpuworks.db.dqlite` and no `gpuworks.db`, `install` treats it as an existing database too: it neither asks for nor records an initial admin password.

6. **When the tree is handed to the service account, the replicated database stays owner-only.**
   - `install`, `upgrade` and a rollback still share the whole data directory with the service group.
   - After that, `gpuworks.db.dqlite` and the conversion operation directories (`.gpuworks-sqlite-import-*`, which hold a copy of `master.key`) get `chmod -R go-rwx`, and setgid is cleared on their directories.
   - Their owner becomes the service account as usual.

   This applies to every build: a data directory without a replicated database is unaffected.

7. **A build with the cluster runtime that refuses a SQLite main database says how to fix it.**

   > Replaced by R4 of "Amendment (2026-12-03)" at the end (proposed); the original text is kept.

   - The refusal is a `*store.SQLiteConversionRequiredError` carrying the database path and the install directory.
   - The English text: unpack this release and run its binary's `install --dir <install directory>`, which converts the database before the service starts; the source was left unchanged.
   - It only reaches the server log and the start failure's output, so it has no product code.

8. **The conversion is decided and done in one place, behind `linux && dqlite`.** `store.InspectRuntimeSQLite(dataDir)` is read-only, for `Check`; `store.ConvertRuntimeSQLite(ctx, dataDir)` is for `Apply`. Both use the same table, and every result is typed, for callers to tell apart with `errors.As`:

   | Data directory | Result |
   |---|---|
   | `gpuworks.db.maintenance` (an unfinished conversion) or the restore marker | `*RuntimeConversionInterruptedError`; nothing changes |
   | both `gpuworks.db` and `gpuworks.db.dqlite` | `*RuntimeConversionConflictError`; nothing changes |
   | only `gpuworks.db.dqlite` | nothing to convert |
   | neither | nothing to convert (fresh install) |
   | only `gpuworks.db` | to convert |

   When there is something to convert, `InspectRuntimeSQLite` first checks what would make the conversion fail. If any of these does not hold, it returns a `*RuntimeConversionPreconditionError` with the reason and its parameters:
   - `master.key` exists and is not empty (an installation that provides its key only through `GPUWORKS_MASTER_SECRET` is not supported: the variable does not reach the conversion process);
   - the source's schema version is not newer than this build's;
   - the filesystem of the data directory has at least three times the size of `gpuworks.db` plus `-wal` free. One copy is the consistent backup `backup.db`; the replicated directory holds up to two, because the imported rows are first written to the Raft log and dqlite then takes a snapshot of them, and the two coexist for a while. The source is archived by rename and takes no extra space. `install`'s snapshot is not counted here; decision 2 step 3 checks it separately. If the space the snapshot took after `Check` makes the recheck inside `Apply` fail, the source is untouched and the snapshot is the way back.

   `ConvertRuntimeSQLite` runs as the service account. It first checks that the data directory is its own (`install` hands the tree to the service account before `Apply`; when the service account is root or the service is detached it does not, and an owner mismatch is refused with `ConversionOwner`). Then, when the source lacks any migration this build knows, it migrates it in place to the current schema with the SQLite backend, and finally hands it to `ImportRuntimeSQLite`. A source with every migration is never opened for writing, so on a failure it is unchanged byte for byte; a migrated source has `install`'s snapshot as its way back. On success it returns the operation directory; on failure a `*RuntimeConversionError` with the database path and the operation directory.

   Failure codes and their text belong to the build that registers the step: the command line has no locale, and the core only provides the typed results with parameters. The values of `RuntimeConversionReason` are internal selectors, never on the wire; the build maps each to its own UPPER_SNAKE product code (ADR 0067).

## Extension level

- Today: the only install-time extension is the install hook, which runs while the service is still up. Hooks are compiled into the same binary and registered through `cli.Options`, one seam: L1 ([ADR 0084](0084-extension-levels-and-table-kind-registry.md) decision 1).
- Target: stopped-service steps are L1 too. The core decides:
  - when they run;
  - what state the service is in and whether there is a snapshot;
  - which user they run as.

  The build only decides what to do. Nothing is opened to L2 or L3, so the criteria need no point-by-point answer. A build that registers no stopped-service step behaves as before.

## Trade-offs

- **Converting in `install` vs at `serve` start.** Converting at start would cover an `upgrade` started by an old binary, but that path has no database helper, and a conversion longer than the 60-second probe would have the snapshot restored over a half-converted directory, which is not safe. Converting in `install` asks the operator to run `install` with the new package's binary: one command more, in exchange for no time limit, a stopped service on failure, and a snapshot to go back to.
- **A new extension point vs letting an install hook stop the service.** A hook knows neither the service mode (systemd, nohup, launchd) nor the service account; stopping the service from a hook would copy the core's service management. The core stops, confirms, snapshots and drops privileges; the build only writes the data step.
- **Running as the service account vs running as root and changing owners afterwards.** Changing owners after a root conversion needs to know every file of the replicated database. The helper decides its file layout itself, and the core should not enumerate it on its behalf. Run as the service account, the files are right from the start.
- **Process credentials or `sudo -u` vs `setpriv`.** `setpriv` may be missing on minimal systems, and run as root it carries the caller's whole environment into the child. `install` already relies on root or sudo, so no dependency is added.
- **Switching back automatically vs stopping.** Switching back would be easiest for the operator, but the behaviour on a failed conversion is decided: the service stays stopped, the data is untouched, and the output names the cause and the recovery steps. With the snapshot, going back is a few documented commands rather than only the cold backup taken before.

## Consequences

- In a build with stopped-service steps, `install` stops the service when it has work. The downtime includes the snapshot and the conversion and grows with the database. Without work, nothing changes.
- The confirmation after the stop only looks at the listen addresses. An old server process started by hand on other addresses, which does not honor the runtime lock, is not seen; the install manual asks operators to stop every server process first.
- **A single-member replicated database still has three gaps on the ordinary command line, split into four tickets (GWKS-603 to GWKS-606), each with its own ADR.** Until they are closed, the ordinary single-node release build cannot be switched to a build with the cluster runtime. The first release that makes single nodes use the replica by default must also contain [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) and [ADR 0112](0112-server-unit-kill-mode-mixed.md) (the unit moves to `KillMode=mixed`; otherwise every graceful stop of a single node on the replica ends in `exit 1`).
  1. **Maintenance commands open the database with SQLite only** (`reset-password` is GWKS-603, the rest GWKS-604; for both, the proposed fix is that `store` gives the backend the build serves with).
     - `reset-password` only knows `gpuworks.db`, so the admin password cannot be reset on a replicated database (`cli/main.go:455-476`).
     - `migrate`, plugin commands, extra subcommands (`cli.Env.OpenMaintenanceStore`) and the resource inventory of `uninstall` open `gpuworks.db` with SQLite (`cli/maintenance_store.go:15-16`, `cli/plugin.go:137`, `cli/uninstall.go:104`). This creates an empty SQLite file beside the replicated database, and the next start is refused for it.
  2. **The console upgrade's snapshot was not designed for a replicated database** (GWKS-605). It runs `VACUUM INTO` on the live connection (`store/snapshot.go:30`) and restores into `data/gpuworks.db` (`selfinstall/inservice.go:135-146`). This path was never validated on a replicated database, and a restore leaves a SQLite file beside it.
  3. **The members of `upgrade`'s snapshot are only the SQLite files** (GWKS-606; `selfinstall/backup.go:31-39`). With a replicated main database, the automatic rollback after a failed upgrade does not bring the database back.
- `upgrade` does not replace the database helper. That has no effect while the helper's protocol version (`cluster.HelperProtocolVersion`) stays the same.
- (Replaced by R2 of "Amendment (2026-12-03)" at the end, proposed; the original text is kept.) An `upgrade` started by a binary that knows no stopped-service step, to a build with the cluster runtime, has no early check and fails only after the 60-second probe. Asking the staged binary whether it can open this data directory, as `upgrade` already asks it for its edition line and console upgrade protocol, would be another way; this ADR does not do it.

## Implementation status

Implemented: `ServiceStoppedStep`, `cli.Options.ServiceStoppedSteps`, the points where `install` runs them (refusing cluster members, `Check`, the stop and its confirmation, the snapshot, `Apply`), `Command.As`, counting the replicated database directory as an existing database, keeping it owner-only when the tree is handed over, `SQLiteConversionRequiredError`, and `store.InspectRuntimeSQLite` and `ConvertRuntimeSQLite`. The four tickets under Consequences are outside this ADR's implementation.

## Amendment (2026-12-03): Upgrading a SQLite Single Node With the New Package Converts It; Upgrades Driven by an Already-Shipped Binary Are Refused With a Code

Status: Proposed. This section replaces decisions 3 and 7 and the last item of Consequences, and amends two points of decision 2: the pending-install record is now also written by `upgrade` (R2), and an `install` with stopped-service steps takes the upgrade lock and removes this installation's console upgrade marker when it writes the record (R3).

### The product owner's decisions

1. **Option A (2026-12-03; GWKS-583, enterprise ADR 0039).**
   - The enterprise edition ships one package, shared by single nodes and three-member clusters, whose main database is only the single-member replicated one.
   - Upgrading a SQLite single node with that package converts it. The conversion is the one `install --dir` does: a snapshot first, then the conversion as the service account; on failure the service stays stopped and `recovery.txt` is left.
2. **An upgrade driven by an already-shipped binary does not need to convert (2026-12-03, after 1).**
   - Such upgrades are an `upgrade` run by the installed old binary, and a console upload on an already-shipped server.
   - They are refused with a code that points to the new package's `install --dir`.

The mechanism below is this amendment's proposal, not the product owner's decision. It covers which paths convert, at which step, and what each path does on failure.

### Background

Under decision 3, only `install --dir` run by the new package's binary converts. The enterprise review walked every path by which an existing SQLite single node reaches the new package:

- `upgrade --archive` and console upload end the same way:
  - the new server does not start;
  - an automatic rollback leaves SQLite in place;
  - the reason is only in the server log (decision 7), so the operator mostly does not see that `install` is what to run.
- When the new package's binary runs `upgrade --archive`, `reapplyInstallHooks` places `gpuworks-dqlite` first. The server still does not start and is rolled back, and an unusable helper is left behind.

Which release's code runs on each path:

| Path | Program that runs the upgrade and owns the way back | When the new release's code runs |
|---|---|---|
| The installed binary runs `upgrade` (`--archive`, `--base-url`, the online channel) | The installed binary: it takes `gpuworks` out, stops, snapshots, swaps the binary and starts; if the probe does not answer within 60 seconds it restores the snapshot | Only the new server's `serve` |
| The new package's binary runs `upgrade` | The new binary | Throughout |
| Console upload | The running server stages, snapshots, swaps the binary and exits; the `GuardStart` that runs at every later start is the new binary's | Every start of the new binary, before the database is opened |
| Binary replaced by hand, then `systemctl restart` | None, and there is no snapshot | Only `serve` |

Already-shipped code cannot be changed. So it can neither run the new package's `install` nor refuse early: the only new code that runs after it is the new server itself.

### Decision

**R1. The conversion happens only on paths where a new binary owns the way back.**

| Path | What happens | See |
|---|---|---|
| `install` and `upgrade` run by a new binary | Convert with the service stopped | Decision 2, R2 |
| `upgrade` run by the installed binary (an already-shipped release) | The new server refuses with a code before changing anything, and the old `upgrade` rolls back as usual | R4 |
| Console upload on an already-shipped server | The new server refuses with a code at its first start and goes back at once | R3 |
| Console upload on a server with this amendment's core | Refused with 409 before the binary is swapped; nothing changes | R3 |
| Binary replaced by hand | Every start refuses with a code | R4 |

Converting inside the old `upgrade`'s 60-second probe is unsafe for the reason the original trade-offs give:
- how long a conversion takes depends on the size of the database and the speed of the disk;
- past 60 seconds, the old `upgrade` stops the conversion in progress and restores a snapshot holding only the SQLite files onto the half-done directory.

**R2. `upgrade` runs the target release's stopped-service steps (replaces decision 3).**

The steps belong to the staged new release, not to the binary running `upgrade`. `upgrade` asks the staged binary, the way it already asks for `edition`.

- **Protocol.**
  - The console upgrade protocol `ConsoleUpgradeProtocol` goes from 2 to 3, meaning "answers `service-stopped-steps`".
  - `upgrade` first asks the staged binary's `console-upgrade-protocol`:
    - a target speaking 3 or higher must answer. A crash, incomplete output or an unknown subcommand all count as not answering: `upgrade` refuses with `SERVER_UPGRADE_TARGET_CHECK_FAILED` (`release`, `detail`) and changes nothing.
    - a target below 3 has no steps, as today.
  - Only `ConsoleUpgradeProtocol` is raised. The two gates on console upload do not change: a SQLite main database requires 1 or higher (`consoleProtocolSQLite`), a replicated one 2 or higher (`consoleProtocolReplica`). So a replicated server speaking protocol 3 can still upload a protocol-2 target.
- **The hidden subcommand `service-stopped-steps`.** It runs this build's registered steps (`cli.Options.ServiceStoppedSteps`).
  - Layout: the full `Layout` is read from `server.yaml` under `--dir`, as `readInstallation` does. Only `--dir` is passed on the command line, and the steps get the same layout `install` gives them.
  - `check --dir <install directory>` runs every step's `Check`.
  - `apply --dir … --user <name> --uid <uid> --gid <gid>` runs as whoever runs it; each step's `Apply` drops to the service account the flags give through `Command.As` (decision 4's three branches).
  - It writes one JSON line:
    - to go on: `{"pending":true}`, `{"pending":false}` or `{"done":true}`;
    - to refuse: `{"code":"…","params":{…},"message":"…"}`.
  - Exit codes: 0 for an answer, 1 for a refusal, 2 for unknown usage.
  - A build that registers no steps answers `{"pending":false}`.
- **Companion files are staged with the binary.** When the archive holds `gpuworks-dqlite`, `upgrade` takes it out with `gpuworks` at staging and puts it beside the staged binary, checked the same way as the binary.
  - So `check` can find it, and it is put in place with the binary before `apply` (step 5).
  - The steps' contract: `Check` and `Apply` may assume only these two staged files beside the binary.
  - The core already knows the helper's name (the cluster runtime is in the core behind the `dqlite` tag).
  - **The helper is put in place only when there are steps, on purpose.** When the staged release does not answer `pending`, the helper taken out is deleted with the staging directory and the installed helper stays, as today (upgrades between enterprise releases do not replace the helper). Always putting it in place would need an amendment to [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 2 adding the helper to the snapshot members, or a rollback would leave the old binary with the new helper; this amendment does not do that. 0108 leaves it out because "`upgrade` does not replace it", and R2 step 5 replaces it when there are steps, so that reason now holds only for upgrades without steps. On the path with steps the previous release is a SQLite build that does not use the helper: after going back with the snapshot by R6, the new helper stays beside the old binary and is never started. A release that raises the helper protocol (`cluster.HelperProtocolVersion`) is still installed with the new package's `install`.

Only when the staged release answers `pending` does the order change:
1. A cluster member is refused as before (`refuseClusterMember`); nothing is touched.
2. After staging and the edition check, the staged binary's `check` runs. A refusal changes nothing: the step's code and text are printed and the service is left alone.
3. Hooks, the ownership handover, the stop, the listen-address check and the snapshot are as today; the snapshot's members follow [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md). After the snapshot, `check` runs again, because writing the snapshot may have used up space the conversion needs. A refusal then removes the snapshot and starts the previous service (as in decision 2, step 4).
4. The pending-install record `.gpuworks-pending-install.json` is written as in decision 2, step 4: the snapshot, the replaced binary, the installed binary, the database fingerprint. This installation's console upgrade marker is removed at the same time: its snapshot is no longer the way back. The marker is removed only at this step, never on a refusal before it: the re-check after the snapshot restarts the previous service when it refuses, and that service may be the new release of a console upgrade not yet confirmed, which needs its marker to count starts and roll back.
     Before removing the marker it looks at it: a marker whose `to` is the installed release is a console upgrade not yet confirmed, and its `backup` is the snapshot of the last release that worked. The install history then records a failed upgrade, "superseded by `install`" (or "by `upgrade`"), with that `backup`, and the output says "an older way back: <backup>". No new data structure is added.
5. The binary and the helper are put in place, with the same ownership rules as `installStagedBinary`. Then the tree is handed over and the installed binary's `apply` runs.
6. The service starts and is probed for 60 seconds. The conversion is finished before the start, so the probe's time limit covers only the start.

**Failures.** The rule is the same as for `install`: a failure before the steps change data leaves the previous release running; a failure after they do is not undone automatically.
- **Refusal at step 2 or 3**: nothing changed, and the previous service keeps running.
- **Any failure after step 4** (`apply` fails, or the start or the probe fails):
  - First the database fingerprint in the record is refreshed, as `install` does after a failure with the service stopped (`refreshRecordData`, the `leftStopped` branch of `install.go`). So a later `install --dir` by the operator reuses this snapshot, instead of taking a new one and leaving the cold backup as the only way back.
  - The snapshot is not restored: it holds no replicated database, so restoring it would put `gpuworks.db` back beside the replicated one, which the next conversion refuses with `CONFLICT`, and the writes made after the conversion would be lost.
  - The service stays stopped (when the probe fails, the service manager keeps restarting the service that does not come up).
  - The output is `SERVER_UPGRADE_HELD` (`release`, `backup`). When the step gave a code (for example the enterprise `DATABASE_CONVERSION_FAILED`), it is attached as it is through `messages.WrapProductError`; the core does not read its text.
  - The text names the snapshot path and "fix the cause, then run this package's `install --dir`". It does not suggest running `upgrade` again: the binary is already in place, so `upgrade` would report that the release is already installed.
  - The install history records a failed upgrade that was not rolled back.
- **Interruptions during `apply`.** A conversion can take a long time; the aim is that a terminal disconnect does not interrupt it:
  - the `apply` child runs in its own process group, so the terminal's SIGINT and SIGHUP do not reach it;
  - `upgrade` ignores SIGINT, SIGTERM and SIGHUP until `apply` returns, then reports the result as usual;
  - the step command's standard error goes to a separate log file `logs/service-stopped-steps-<time>.log`, apart from the service log. When the core opens it as root, it makes the file the service account's at creation (as [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 7 does for restore files), so no root-owned file is left in `logs/`. The middle layer writes no file of its own. Standard output carries only the final JSON line, written after the conversion is done: with the parent gone and the pipe broken, no log line during the conversion hits the broken pipe. The step command should still ignore SIGPIPE; the core does not rely on it;
  - `install`'s `Apply` does the same;
  - none of this survives the whole cgroup being ended: host shutdown, `loginctl terminate-session`, distributions with `KillUserProcesses=yes`, and running `upgrade` through `systemd-run` or another unit all send SIGTERM and then SIGKILL to the whole scope or unit. The guide suggests running it in tmux or nohup.
  - **Aborting a conversion**: send SIGTERM to `apply`'s process group (`kill -TERM -<pgid>`).
    - Every process in the group gets it directly: the conversion child, started directly with process credentials, inherits the group, and so does the `gpuworks-dqlite` it starts; the helper also has `Pdeathsig` and ends when its parent dies.
    - Only on the sudo branch with sudo's `use_pty` does the command run in another session and depend on `service-stopped-steps apply` to forward it: its cancellation sends SIGTERM through `cmd.Cancel`, not the SIGKILL that `exec.CommandContext` sends by default.
    - No `WaitDelay` is set: after forwarding SIGTERM the middle layer waits until the child exits. Closing the database and syncing directories take time that grows with the database, so no single limit fits every database; an operator who does not want to wait sends SIGKILL.
    - Both end the same way: the conversion stops at a cancellation point or where it was killed, keeps `.maintenance`, and is handled with `recovery.txt`. The guide and `cli.md` describe this.
  - **`systemctl stop gpuworks` has no effect during the conversion**: the service was stopped before `apply`, and the conversion runs in the session that runs `upgrade`, not in the service unit's cgroup. If someone runs `systemctl start` during the conversion, the new binary cannot take the runtime lock the import holds, exits, and is restarted every 3 seconds, harmlessly.
  - The three outcomes after an interruption:
    - converted: as usual;
    - stopped during the import: `.maintenance` is left, to be handled with `recovery.txt`;
    - stopped during the SQLite migration before the import: no marker, and a partly migrated source; the next `install --dir` counts the missing migrations again, continues the migration where it stopped, and imports.
- **`upgrade --check` does not change.** It returns before staging and neither downloads nor unpacks the archive, so it does not report whether a conversion would happen. On the real run the conversion check is step 2, and a refusal there has changed nothing.

So `upgrade --archive` run by the new package's binary converts. The leftover helper goes away too: the refusal comes before the hooks. Open-source releases that carry this core will convert as well, when their installed binary runs `upgrade --archive <enterprise package> --allow-edition-change`.

**R3. A console upload does not convert.**

- **Upload on an already-shipped server** (today's open-source and enterprise SQLite single nodes). The old server stages as before: a live snapshot, the binary swapped, exit. What happens next is up to the new binary:
  - The new binary's `GuardStart` decides after it has counted the start and before the database is opened. It acts when all four hold:
    - there is an upgrade marker for this release;
    - this build cannot open a SQLite main database (the serving backend that app hands to `selfinstall` is the replicated one, as in [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 1);
    - the configured main database path (`cfg.DBPath`, the same file `store` checks when it opens) holds a SQLite database;
    - it is not a cluster member.
  - It then goes back at once, without waiting for three starts:
    - only `master.key` and `server.yaml` are restored from the snapshot, then the install history is written, and the binary comes last;
    - **the database is not touched at all**: the main database and its `-wal` and `-shm` stay where they are. The step-back does not go through `restoreFiles` and does not call `discardDatabaseLog`, which deletes `-wal` and `-shm`: when the service manager stops the old server it may SIGKILL it after `TimeoutStopSec` without a checkpoint, so committed transactions may exist only in `-wal`. This build never opened the database, which is newer than the live copy the snapshot took at staging; restoring that copy would lose the writes made after staging;
    - the install history is written before the binary and records a failed upgrade that was rolled back. Its `Error` is the coded refusal text: `DATABASE_CONVERSION_REQUIRED`, the install directory, and `install --dir`. If the step-back is interrupted between the history and the binary, the next start goes back again, and the history may hold a duplicate entry;
    - the log gets the same line, with the code;
    - the marker is removed and the process exits, and the service manager starts the previous release.
  - If the step-back itself fails (the snapshot is gone, or cannot be written): the marker is kept, the log says so, and the process exits without opening the database. The next start by the service manager tries again.
  - An operator who then runs the new package's `install --dir` does not run into the old rollback rule: an `install` with stopped-service steps removes this installation's console upgrade marker in decision 2's step 4, when it writes the record, as R2 step 4 does, and records a superseded unconfirmed upgrade the same way (amending decision 2). Such an `install` also takes the upgrade lock `lockUpgrade`, as `upgrade`, console staging and `uninstall` do, so it does not interleave with them. Otherwise, after a successful conversion the main database is no longer SQLite, the step-back condition no longer holds, and `GuardStart` falls back to the old rule: with the starts already past the limit, it would restore the SQLite snapshot and the old binary beside the replicated database.
  - **The old console can show only "rolled back"**, not `install --dir`:
    - the server answering is the old one; its `RollbackResult` returns only the phase, and no endpoint reads the history's `Error`;
    - the reason and the way out are only in the server log and the install history;
    - so the enterprise guide's troubleshooting table gains a row: after a console upload, "rolled back" with a main database that is still SQLite means running the new package's `install --dir`.
- **Upload on a server with this amendment's core.** Before it writes the snapshot or swaps the binary, `StageSelectedInService` asks the staged binary:
  - The helper is taken out at staging too, as in R2.
  - With protocol 3 or higher, it runs `service-stopped-steps check`:
    - `pending`: refused with 409 `DATABASE_CONVERSION_REQUIRED` (`database`, `install_dir`), nothing changed; the console shows `install --dir` from the code;
    - a step refusal: the step's code is passed through as it is, with 409; `install --dir` would refuse with the same code;
    - no answer: refused with `SERVER_UPGRADE_TARGET_CHECK_FAILED`.
  - Below protocol 3, as today.

**R4. Starts that do not convert refuse with a code (replaces decision 7).**

- Where no path can convert, `serve` still refuses a SQLite main database where it opens the database, and changes nothing. That covers:
  - an `upgrade` run by an already-shipped binary: the way back is in its hands, and it restores the snapshot after 60 seconds;
  - a binary replaced by hand: there is no snapshot, and nobody owns a way back.
- **The code.** `SQLiteConversionRequiredError` carries the code `DATABASE_CONVERSION_REQUIRED` (params `database`, `install_dir`), in both the server log and the command-line output.
  - The core defines this code (`internal/server/messages`); it belongs to an existing type in the core's `store`.
  - It shares the `DATABASE_CONVERSION_*` prefix with the enterprise codes but no name: the enterprise codes are `INTERRUPTED`, `CONFLICT`, `NO_MASTER_KEY`, `SCHEMA_NEWER`, `DISK_SPACE`, `OWNER`, `CHECK_FAILED` and `FAILED`, checked.
- **The text.** It first names the way out that holds in every state: unpack this release's package and run its `gpuworks install --dir <install directory>`. `upgrade --archive <package> --dir <install directory>` follows as an equivalent. It ends by saying the source was left unchanged. It does not say "upload it from the console": on an already-shipped server that path does not convert.
- **Maintenance commands** carry the code too. [ADR 0107](0107-maintenance-commands-open-the-served-backend.md)'s reference to decision 7's "no code" no longer holds.
- **The old `upgrade`** itself prints only "upgrade failed and was rolled back" and points to the log file; the code in the log is the way out.

**R5. When the operation directory may be deleted.**

Once a conversion has succeeded and the new release is confirmed running, `original.db` and `backup.db` in the operation directory give the same way back as the pre-conversion snapshot in `backups/`: going back either way loses the writes made after the conversion.

- The `recovery.txt` that `ImportRuntimeSQLite` writes depends on the phase:
  - before activation: as today, do not delete;
  - after activation: it may be deleted once the new release is confirmed running; the pre-conversion snapshot is in `backups/`; the directory takes about two copies of the database.
- Nothing deletes it automatically and the console shows no notice; the guide's space section says this.

**R6. Going back to the SQLite release from before the conversion.**

- **The way back is only the snapshot or the cold backup.** The steps are:
  1. stop the service;
  2. put back the pre-conversion snapshot from `backups/` (the old binary, `gpuworks.db`, `master.key`, `server.yaml`);
  3. move `gpuworks.db.dqlite` and the operation directory away;
  4. start.

  Data written after the conversion is not in the snapshot and is gone after going back.
- **`upgrade` over a replicated database requires the target release to speak console upgrade protocol 2 or higher.** The console already has this requirement ([ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 5).
  - Protocol 2 started at `7ebc88b3b` (ADR 0108, 2026-12-02) and means the release's upgrade snapshot and restore carry the replicated database. A target below 2 cannot bring the replicated database back when `upgrade` rolls back.
  - The gate also stops something worse: builds before `42fdb6e73` (2026-11-21) do not refuse a replicated database; they create an empty one and pass the probe, so the result is an "upgrade succeeded" facing an empty platform. Those builds all answer protocol below 2, or do not know the subcommand.
  - Two other kinds of target are stopped too, both harmless or rare:
    - SQLite builds between `42fdb6e73` and `7ebc88b3b`: they refuse the replicated database anyway;
    - older enterprise builds with the cluster runtime speaking protocol 1: legitimate targets, rare on a single node; their own `install` installs them.
  - The refusal's code is `SERVER_UPGRADE_TARGET_LACKS_REPLICA_SNAPSHOT` (`release`, `protocol`, `required`); nothing changed. The text states the real condition: the target's upgrade snapshot does not carry the replicated database, a rollback could not keep it, and earlier builds would start on an empty database. Then it points to the snapshot.
  - A SQLite build speaking protocol 2 refuses to start on a replicated database, and the rollback has 0108's replicated snapshot, so that case is safe.
- **New code cannot stop three things**; builds before `42fdb6e73` create an empty database in each:
  - running the old package's own `install --dir`;
  - running `upgrade --archive` with the old package's binary: its snapshot does not carry the replicated database (before ADR 0108, GWKS-606);
  - putting the old binary back by hand.

  The installation guide says to go back only with the snapshot, and how to recover if it happens: stop the service and delete the new `gpuworks.db`, `-wal` and `-shm`; the replicated database is still there unchanged.
- **No on-disk marker** is added to stop these old binaries. A marker that old binaries do not know can only stop them by putting a placeholder at `gpuworks.db`, such as a directory of that name. Every new path that opens, snapshots, restores or uninstalls the database would then have to know it, while the three remaining cases are all misuse and recoverable without loss.

**R7. The community edition does not change; cluster members are refused as before; build tags.**

- Every new behavior depends on one of two conditions: the build registers stopped-service steps, or the main database is the replicated one. An open-source build has neither.
  - `service-stopped-steps` answers `{"pending":false}` in an open-source build;
  - R3's condition requires "this build cannot open SQLite", which an open-source build does not meet.
- `service-stopped-steps`, protocol 3 and the core parts of R3 and R4 carry no build tag. Deciding and performing the conversion stays behind `linux && dqlite` (decision 8). Nothing is embedded, so untagged builds and tests need no helper.
- Cluster members: `upgrade` still refuses with `ErrClusterMember`, the console with `cluster_member`, and R3's condition excludes members.

### Outcome of each path

| Path | Outcome | What the operator sees |
|---|---|---|
| Open source with the edition check, the installed binary runs `upgrade --archive` without the flag | Refused, nothing changed (unchanged) | Command-line text asking for `--allow-edition-change` |
| Already-shipped open source with `--allow-edition-change`, or open source from before the edition check, the installed binary runs `upgrade --archive` | No conversion. The new server refuses before changing anything; the old `upgrade` rolls back after 60 seconds; still SQLite (R4) | The old `upgrade` prints "upgrade failed and was rolled back" and points to the log; the log has `DATABASE_CONVERSION_REQUIRED` with `install --dir` |
| A single node installed from an old SQLite enterprise package, the installed binary runs `upgrade --archive` | As the row above | As the row above |
| The new package's binary runs `install --dir` | Converts (unchanged) | A refusal is the step's code and the service is left alone; a failure leaves the service stopped and names the snapshot and `recovery.txt` |
| The new package's binary runs `upgrade --archive <package> --dir <install directory>` | **Converts** (R2) | A refusal is the step's code and the service is left alone; a failure, or not starting after the conversion, is `SERVER_UPGRADE_HELD` with the step's code attached; the service stays stopped, and the output names the snapshot and "run `install --dir`" |
| A later open-source release with this amendment's core runs `upgrade --archive <enterprise package> --allow-edition-change` | **Converts**, as the row above | As the row above |
| A server with this amendment's core runs `upgrade` to a cluster-runtime package below protocol 3 | No steps; the new server refuses and is rolled back (as today) | As the second row |
| Console upload, open source with the edition check | Refused, nothing changed (unchanged) | 409 `SERVER_EDITION_MISMATCH` |
| Console upload on an already-shipped release (open source from before the edition check, or enterprise SQLite) | No conversion. The new binary goes back at its first start; the database is untouched (R3) | The console shows "rolled back" without a reason; the log and the install history have `DATABASE_CONVERSION_REQUIRED` with `install --dir`; the enterprise guide's troubleshooting table has this row |
| Console upload on a SQLite server with this amendment's core, of a package that needs a conversion | Refused, nothing changed (R3) | 409 `DATABASE_CONVERSION_REQUIRED`; the console shows `install --dir` |
| Online channel, `gpuworks upgrade` | Refused until the enterprise channel opens (GWKS-612, unchanged); afterwards it depends on which binary runs it, as the matching `--archive` row | — |
| `--base-url` | As `--archive`: refused and rolled back when an already-shipped binary runs it, converts when a new one does | As the matching row |
| The new binary runs `migrate`, `reset-password` or a plugin command on an unconverted database | Refused, nothing changed | `DATABASE_CONVERSION_REQUIRED` |
| Binary replaced by hand, then `systemctl restart` | No conversion; every start refuses and the database is untouched; `Restart=always` restarts every 3 seconds | `DATABASE_CONVERSION_REQUIRED` in the journal; running the package's `install --dir` recovers, and converts |
| After the conversion, a pre-conversion backup was put back without moving the replicated database away | Refused (unchanged) | `DATABASE_CONVERSION_CONFLICT` (an enterprise code) |
| A cluster member's data directory | Refused (unchanged) | — |
| After the conversion, the new binary runs `upgrade --archive` to a target below protocol 2 | Refused, nothing changed (R6) | `SERVER_UPGRADE_TARGET_LACKS_REPLICA_SNAPSHOT`, pointing to the snapshot |
| After the conversion, the new binary runs `upgrade --archive` to a SQLite package speaking protocol 2 or higher | The old release refuses the replicated database; automatic rollback to the new release and its replicated database (0108) | "upgrade failed and was rolled back" |
| After the conversion, an old SQLite package is uploaded from the console | Refused below protocol 2 (unchanged); from protocol 2, as the row above, with `GuardStart` going back | `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`, or "rolled back" |
| After the conversion, the old package's `install` runs, or the old package's binary runs `upgrade`, or the old binary is put back by hand | Out of new code's reach. Builds after `42fdb6e73` refuse to start; builds before it create an empty database (R6) | The guide says not to, and how to recover |

### Product codes

The core adds four codes (`internal/server/messages`), each with en and zh text in `ui/src/i18n/locales`. None of them is tied to a step, and the core emits no enterprise code:

| Code | Params | When | Where it appears |
|---|---|---|---|
| `DATABASE_CONVERSION_REQUIRED` | `database`, `install_dir` | A SQLite main database met outside a path that converts (R3, R4) | Server log, install history, maintenance command and `upgrade` output, 409 on console upload |
| `SERVER_UPGRADE_HELD` | `release`, `backup` | `upgrade` failed after running the steps; the service stays stopped and nothing is rolled back automatically (R2); a code from the step is attached as it is | Command-line `upgrade` output, install history |
| `SERVER_UPGRADE_TARGET_CHECK_FAILED` | `release`, `detail` | A target speaking protocol 3 or higher did not answer `service-stopped-steps` (R2, R3) | Command-line `upgrade` output, 409 on console upload |
| `SERVER_UPGRADE_TARGET_LACKS_REPLICA_SNAPSHOT` | `release`, `protocol`, `required` | The main database is replicated and the `upgrade` target speaks protocol below 2 (R6) | Command-line `upgrade` output |

Decision 8 stands: a step's codes and text belong to the build that registers it. On `upgrade` and console upload the core passes the code in `service-stopped-steps`'s one JSON line on as it is, without reading its text. The command line prints the code with an error, as the `plugin` command does.

The new 409 codes on console upload go into `docs/reference/api.md`. The route does not change, so the route inventory does not either.

### The contract between builds and steps

The open-source ADR fixes only what the core depends on:
- a step's `Check` and `Apply` may assume only the `gpuworks` and `gpuworks-dqlite` that `upgrade` staged beside the binary;
- both answer through `service-stopped-steps` with one JSON line.

The enterprise implementation changes are recorded in the amendment to enterprise ADR 0039, not here.

### Documentation

These change with the implementation; `docs/` describes only what exists, so this lists only what changes:
- `docs/reference/cli.md`:
  - `upgrade` runs the target release's stopped-service steps and does not respond to interruption during `apply`;
  - `service-stopped-steps` is a hidden probe, documented beside `console-upgrade-protocol`, with protocol 3.
- `docs/reference/install-layout.md`, "probe and backup":
  - the order of `upgrade` when there are stopped-service steps;
  - staging takes the helper out too;
  - `GuardStart`'s immediate step-back;
  - `upgrade` writes the pending-install record too.
- `docs/reference/api.md`: the 409 `DATABASE_CONVERSION_REQUIRED` and `SERVER_UPGRADE_TARGET_CHECK_FAILED` on console upload.
- `docs/how-to/troubleshooting.md`: a row for each of the four new codes.
- The enterprise guide changes with the amendment to enterprise ADR 0039.

### Tests

- **Untagged `selfinstall` and `cli` tests.**
  - The staged binary is a fake program answering `console-upgrade-protocol` and `service-stopped-steps` in the real format.
  - The answers covered: protocols 2 and 3; `pending` true and false; a refusal code; exit 2; a crash, no JSON, incomplete JSON.
  - Assert `upgrade`'s order, and the service state, snapshot, record and output after a failure at each step. The community combination (no steps) is byte-for-byte as today.
  - Record refresh: `apply` fails after the migration, the record's `data` is refreshed, and a following `install --dir` reuses the original snapshot. The same when the start or the probe fails.
  - Signals: SIGINT and SIGHUP during `apply`; `upgrade` reports after `apply` returns, and the child is not interrupted.
  - The helper is taken out at staging, and a failed check refuses.
  - `GuardStart`'s step-back:
    - only the two configuration members and the binary are restored. The data directory first gets a non-empty `-wal` holding an uncheckpointed transaction (written, then the writer ended without a checkpoint); after the step-back, `gpuworks.db`, `-wal` and `-shm` are byte-for-byte unchanged;
    - the history is written before the binary; with a crash injected between them, the next start goes back again with the same result;
    - the history entry's `Error` carries the code and the install directory, and an old release's `ConfirmedRollback` recognises it;
    - when the step-back fails, the marker is kept and the database is not opened;
    - the same decision when the main database path is outside the data directory (`cfg.DBPath`);
    - nothing happens for an open-source build, a cluster member, or no SQLite database at the main database path.
  - `install` and `upgrade` remove the console upgrade marker only in step 4: on a refusal before the stop, at the address check, or at the re-check after the snapshot, the marker is byte-for-byte unchanged; with a marker past its start limit, `install --dir` converts and the following start does not restore the snapshot; with a marker whose `to` is the installed release, the history gains a "superseded" failed upgrade carrying its `backup`, and the output names that older way back; `install` refuses, changing nothing, while another process holds the upgrade lock.
  - Console staging: `pending`, a step refusal and no answer are each refused with 409 and nothing changed. The new codes go through the real handler and are checked with the route inventory and literal wire JSON, and for en and zh text.
  - R6: over a replicated database, a protocol-1 target is refused and nothing changed.
  - Protocol gates: a replicated server speaking protocol 3 can upload a protocol-2 target; a SQLite server speaking protocol 3 can upload a protocol-1 target (no steps).
  - Aborting: SIGTERM to `apply`'s process group reaches the conversion child as SIGTERM, not SIGKILL, and `.maintenance` is kept; after the parent is killed and the pipe is broken, the child still finishes.
- **Tagged, with the real helper, under `GPUWORKS_TEST_STRICT=1`.** The content of `recovery.txt` after activation.
- **On real hosts or L4, under systemd, with results in the PR.**
  - Console upload of the new package from an old SQLite enterprise package: the step-back, with the code in the log and the history.
  - An already-shipped binary runs `upgrade --archive`: refused and rolled back.
  - The new package's `upgrade --archive`, with a database large enough that the conversion takes more than 60 seconds; the SSH session drops during the conversion, and the conversion still finishes.
  - Going back to the previous SQLite enterprise package after the conversion.

### Trade-offs

- **Upgrades driven by an already-shipped binary: refuse vs convert in the new release.**
  - Converting inside the old `upgrade`'s 60 seconds, or at the new release's first start after a console upload, would both try to cover these paths.
  - The latter was in an earlier draft of this amendment. It needed:
    - a refreshed console snapshot;
    - a file-based table in `GuardStart`, and a "held" state that only an operator could clear;
    - an enterprise server with the helper embedded (about 8 MiB).
  - The product owner decided these paths need not convert, so none of it is done.
  - A refusal is deterministic: nothing was touched, and the code names the way out.
- **Console: go back at the first start vs wait for three starts.** This build cannot open SQLite and the database was never opened, so waiting for three starts only adds 12 seconds and three identical log lines. Going back at once, without restoring the database, keeps the writes made after staging.
- **Ask the staged binary vs use only the steps of the binary running `upgrade`.**
  - Its own steps cover only one case: upgrading to the same package with that package's binary.
  - Asking the staged binary means every later upgrade started by a binary with this core runs the target release's steps, switching from the open-source edition included. Decision 3's original objection ("the steps belong to the old release") is answered this way.
  - The cost is one hidden subcommand, one JSON line, and protocol 3.
- **Protocol 3 vs treating a failed probe as no steps.** Treating it as no steps lets a crash in the new release's `check` fall through to a 60-second probe failure. The outcome is still safe, but the operator does not see `check`'s error. With the protocol raised, no answer means a refusal before anything changes.
- **Take the helper out at staging vs embed it in the server.** `upgrade` already holds the archive, so taking it out is a few lines. Embedding would need the helper before every tagged compile, embedded per architecture, and about 8 MiB more.
- **No response to terminal interruption during `apply` vs stopping on cancellation.** Stopping on Ctrl-C or a terminal disconnect turns a conversion that could have finished into a half-done state to repair by hand from `recovery.txt`. The cost of not responding to the terminal is that Ctrl-C waits for the conversion; to really abort, send SIGTERM to the process group, with the same result as stopping on cancellation.
- **No on-disk marker**: see R6.

### Consequences

- **Downtime.** When a command-line upgrade converts, the service is stopped for the snapshot and the conversion, for as long as the size of the database dictates.
- **Space.** During the conversion, the snapshot, the operation directory (`backup.db` and `original.db`) and the replicated database (up to two copies) exist together. `Check` and the snapshot check each check their share.
- **An already-shipped binary's `upgrade` and console upload still fail and roll back.** On an already-shipped server the console cannot show why. Release notes say "unpack the new package and run its binary's `install --dir` (or `upgrade --archive`)", not "running `gpuworks upgrade` switches", nor "uploading from the console switches".
- **The pending-install record** is now written in two places, `install` and `upgrade`. When it is removed does not change. Both remove this installation's console upgrade marker when they write the record, and leave a history entry with its `backup` when they supersede an unconfirmed console upgrade.
- **The console upgrade protocol goes to 3.** On a SQLite build speaking protocol 3, a console upload of an enterprise package is refused up front, instead of swapping the binary and going back.

### Implementation status

Not implemented. The core part is R2 through R7; the enterprise part is in the amendment to enterprise ADR 0039.

<!-- translation-source-sha256: b8f9f07be1f94843d93f81bb2cc5f4cb748c8fbc6a1ca7efdc55e1cff0bd08b3 # ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database -->
<!-- translation-source-sha256: 2aa6fa56bd0e9b0c7b9a88fff813838be32334521e96f05ff064697b8c6e5761 ## Background -->
<!-- translation-source-sha256: ddd30f29ff3ef1e32d53427e91650b7d247be7b020389af39e821d78534019c5 ## Decision -->
<!-- translation-source-sha256: 4541b6e4d966f7922ef47681a2549af118ae35bcc4ddcd8030971acc26945951 ## Extension level -->
<!-- translation-source-sha256: 56f80d2b4813c5297353e9a46f1f12367e22708c9392b22fa4e02bbdd4d97c74 ## Trade-offs -->
<!-- translation-source-sha256: 1a0b2d8ec2995c131ab416ca926bb76783693e736fb869a6d3f4f13e2311daf4 ## Consequences -->
<!-- translation-source-sha256: b56ce429ec27dd32df4a95d90ee1b878fb9e0177f830bb7d306dadf76bc923fd ## Implementation status -->
<!-- translation-source-sha256: 458e19c9efa850b7c25ddd1581637ef4c5215fa237d3ae082a638b8bbaf9ef7d ## Amendment (2026-12-03): Upgrading a SQLite Single Node With the New Package Converts It; Upgrades Driven by an Already-Shipped Binary Are Refused With a Code -->
<!-- translation-source-sha256: abfc850074439a0516fed5a7d6486303f505e75890ee60bb768e3a15c7a21edb ### The product owner's decisions -->
<!-- translation-source-sha256: 5d10c8e42e26da778d54945776a781bfb828182cb92b5184d6ab466b5115ae16 ### Background -->
<!-- translation-source-sha256: 24fee21ecdc26180a70bc78d46fa0d26df73da66baa62d1143c200f10f83c943 ### Decision -->
<!-- translation-source-sha256: 5f0cf7ada847decda048db326a8cad3f11bdb0160853c563b25305af17a72f17 ### Outcome of each path -->
<!-- translation-source-sha256: 3cdc2c234fd0855a7232f67768c4e26be30027c0cba122d50c4dfa160d618b26 ### Product codes -->
<!-- translation-source-sha256: 0b2de5650c88a8bd24ed2fb8e0ce21ff537e5e8180548344fb7279d61fbe82a6 ### The contract between builds and steps -->
<!-- translation-source-sha256: 70ad955c8bb212f59e183382f6d6f6e911e78120eef7acfa641b02879e06a962 ### Documentation -->
<!-- translation-source-sha256: 4de36db1a2b28fd824263e6c545899c9107060e126023f49030ecdf3323b0323 ### Tests -->
<!-- translation-source-sha256: bb249fbc920f36e002665fadfb06d832023c82674bfc021685a52d73b1fc8cd6 ### Trade-offs -->
<!-- translation-source-sha256: f637b7a069b4c223e8970c7ff5b005e17d12a6b636d429ff081a121a4c8eaebf ### Consequences -->
<!-- translation-source-sha256: d11a844d0fdd55ce0b997b24d6b3a12a5e8877ec6c2f3a1908b8ffb883995d4c ### Implementation status -->
<!-- translation-localized-code-block: ea7aad9da95c6dd3712757f30a8e3aa14c562b98ea6147f87f6486f6e726e84b 77f8b7d1aa7b6a2ced2a58afe2217b85c42909587c787343223dc19450dd7f80 -->
