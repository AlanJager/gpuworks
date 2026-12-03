# ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database

Date: 2026-12-01 · Status: Accepted (adds a `cli.Options` extension point to [ADR 0070](0070-extension-tiers-and-edition-boundary.md), used by the cluster runtime of [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md); does not change the `InstallHook` contract). Amendment proposed on 2026-12-03: upgrading a SQLite single node with the new package converts it, replacing decisions 3 and 7; see "Amendment (2026-12-03)" at the end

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

   > Replaced by R1 to R4 of "Amendment (2026-12-03)" at the end (proposed); the original text is kept.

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
- An `upgrade` started by a binary that knows no stopped-service step, to a build with the cluster runtime, has no early check and fails only after the 60-second probe. Asking the staged binary whether it can open this data directory, as `upgrade` already asks it for its edition line and console upgrade protocol, would be another way; this ADR does not do it.

## Implementation status

Implemented: `ServiceStoppedStep`, `cli.Options.ServiceStoppedSteps`, the points where `install` runs them (refusing cluster members, `Check`, the stop and its confirmation, the snapshot, `Apply`), `Command.As`, counting the replicated database directory as an existing database, keeping it owner-only when the tree is handed over, `SQLiteConversionRequiredError`, and `store.InspectRuntimeSQLite` and `ConvertRuntimeSQLite`. The four tickets under Consequences are outside this ADR's implementation.

## Amendment (2026-12-03): Upgrading a SQLite Single Node With the New Package Converts It

Status: Proposed. This section replaces decisions 3 and 7, and amends one point each of decisions 2 and 8 (see each item).

The product owner chose option A on 2026-12-03 (GWKS-583, enterprise ADR 0039):
- the enterprise edition ships one package, shared by single nodes and three-member clusters, whose main database is only the single-member replicated one;
- upgrading a SQLite single node with that package converts it automatically, through `upgrade --archive` and console upload alike;
- the conversion is the one `install --dir` does: a snapshot first, then the conversion as the service account; on failure the service stays stopped and `recovery.txt` is left.

The mechanism below (what triggers the conversion, at which step, and what each path does on failure) is this amendment's proposal, not the product owner's decision.

### Background

Under decision 3, only `install --dir` run by the new package's binary converts. The enterprise review walked every path by which an existing SQLite single node reaches the new package:
- `upgrade --archive` and console upload both end with the new server not starting, an automatic rollback, and SQLite still in place;
- in most cases the operator sees no hint that `install` is what to run; the reason is only in the server log (decision 7);
- when the new package's binary runs `upgrade --archive`, `reapplyInstallHooks` places `gpuworks-dqlite` first, the server still does not start and is rolled back, and an unusable helper is left behind.

The hard part is which release's code runs on each path:

| Path | Program that runs the upgrade and owns the way back | When the new release's code runs |
|---|---|---|
| The installed binary runs `upgrade` (`--archive`, `--base-url`, the online channel) | The installed old binary: it takes `gpuworks` out, stops, snapshots, swaps the binary and starts; if the probe does not answer within 60 seconds it restores the snapshot | Only the new server's `serve`, inside the old `upgrade`'s 60 seconds |
| The new package's binary runs `upgrade` | The new binary | Throughout |
| Console upload | The old server stages, snapshots, swaps the binary and exits; the `GuardStart` that runs at every later start (counting, going back) is the new binary's | Every start of the new binary, before the database is opened |
| Binary replaced by hand, then `systemctl restart` | None, and there is no snapshot | Only `serve` |

Old code cannot be changed. So "have the old `upgrade` run the new package's `install`" cannot be done, and neither can "have the old program refuse early": after the old program, the only new code that runs is the new server itself.

### Decision

**R1. The conversion happens only on paths where the new release owns the way back.**

| Path | What happens | See |
|---|---|---|
| `install` and `upgrade` run by a new binary | Convert with the service stopped | Decision 2, R2 |
| Console upload | Convert at the new release's first start, before the database is opened | R3 |
| `upgrade` run by an old binary, and a binary replaced by hand | The new server does not convert; it refuses with a code before changing anything | R4 |

Converting inside the old `upgrade`'s 60-second probe is unsafe for the reason the original trade-offs give:
- how long a conversion takes depends on the size of the database and the speed of the disk;
- past 60 seconds, the old `upgrade` stops the conversion in progress and restores a snapshot holding only the SQLite files onto the half-done directory.

**R2. `upgrade` runs the target release's stopped-service steps (replaces decision 3).**

The steps belong to the staged new release, not to the binary running `upgrade`. `upgrade` asks the staged binary, the way it already asks for `edition` and `console-upgrade-protocol`.

The core adds a hidden subcommand `service-stopped-steps` that runs this build's registered steps (`cli.Options.ServiceStoppedSteps`):
- `check --dir <install directory> --data-dir <data directory>` runs every step's `Check` and writes one JSON line:
  - to go on: `{"pending":true}` or `{"pending":false}`;
  - to refuse: `{"code":"…","params":{…},"message":"…"}`, exiting 1.
- `apply --dir … --data-dir … --user <name> --uid <uid> --gid <gid>` is run by `upgrade` as root and runs every step's `Apply` with the account the flags give. On success it writes `{"done":true}`; on failure, the same one-line code as above.

Two cases count as having no steps, exactly as today, so community upgrades do not change:
- a build that registers no steps answers `{"pending":false}`;
- an older release that does not know the subcommand exits non-zero without that JSON line.

Only when the staged release answers `pending` does the order change:
1. A cluster member is refused as before (`refuseClusterMember`); nothing is touched.
2. After staging and the edition check, the staged binary's `check` runs. A refusal changes nothing: the code and text are printed and the service is left alone.
3. Hooks, the ownership handover, the stop, the listen-address check and the snapshot are as today; the snapshot's members follow [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md). After the snapshot, `check` runs again, because writing the snapshot may have used up space the conversion needs. A refusal then removes the snapshot and starts the previous service (as in decision 2, step 4).
4. The pending-install record `.gpuworks-pending-install.json` is written (decision 2, step 4: the snapshot, the replaced binary, the installed binary, the database fingerprint), and this installation's console upgrade marker is removed: its snapshot is no longer the way back.
5. The binary is replaced, the tree handed over, and the installed binary's `apply` runs as root.
6. The service starts and is probed for 60 seconds. The conversion is finished before the start, so the probe's time limit covers only the start.

Failures follow the same rule as `install`: a failure before the steps change data leaves the previous release running; a failure after they do is not undone automatically.
- **Refusal at step 2 or 3**: nothing changed, and the previous service keeps running.
- **`apply` fails**: the service stays stopped and the snapshot is not restored. The output names the code, the snapshot path, the operation directory holding `recovery.txt`, and "fix the cause, then run this package's `install --dir`". It does not suggest running `upgrade` again: the binary is already in place, so `upgrade` would report that the release is already installed. The install history records a failed upgrade that was not rolled back.
- **The conversion succeeds but the probe fails**: no automatic rollback. The snapshot holds no replicated database; restoring it would put `gpuworks.db` back beside the replicated one, which the next conversion refuses with `CONFLICT`, and the writes made after the conversion would be lost. The output is `SERVER_UPGRADE_HELD_AFTER_CONVERSION` with the way back.

Two more changes:
- `upgrade --check` reports that the upgrade converts the database, that the service will be stopped, and how much space the conversion needs.
- So `upgrade --archive` run by the new package's binary converts. The leftover helper goes away too: the refusal comes before the hooks. Open-source releases that carry this core will convert as well, when their installed binary runs `upgrade --archive <enterprise package> --allow-edition-change`.

**R3. Console upload: convert at the new release's first start.**

The old server stages as before: it takes only `gpuworks` out, takes a live snapshot, swaps the binary and exits. While staging it already checked the new release's `edition` and console upgrade protocol: the new release answers protocol 2, and a SQLite main database requires only 1.

The new release's `serve` runs a "first-start conversion" between two points: after `GuardStart` has counted this start, and before the database is opened. It does so when all three hold:
- this build registers stopped-service steps;
- there is a console upgrade marker for this release;
- the data directory is not a cluster member (`ClusterMember`).

The first-start conversion runs in the server process, as the service account, which is the process's own identity. Its steps:
1. **`Check`.** On a refusal the database has not been touched: this build cannot open SQLite and never opened it. So it goes back at once, without waiting for three starts:
   - only `master.key`, `server.yaml` and the binary are restored from the snapshot;
   - the database stays where it is; it is newer than the copy the snapshot took at staging;
   - the install history records a failed upgrade, with the code as its reason;
   - the process exits, and the service manager starts the previous release.
2. **Refresh the database in the snapshot.** The stopped `gpuworks.db` and its `-wal` are written into the snapshot in place of the live copy from staging. This is done the way [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 5 rewrites the replicated snapshot: a temporary archive first, then a rename, with the other members copied over. After this, the snapshot is the same as the one `install` takes with the service stopped. The refresh is needed: when the source is older, the conversion first migrates it in place to the new schema, which the old binary cannot open, and the live copy from staging lacks the writes made after staging. When the space is short or the write fails, it goes back as in step 1.
3. **Write the pending-install record**, whose snapshot is the console upgrade's.
4. **Place the helper and run `Apply`** (the step's own work; see "What the enterprise edition changes"). On success the replicated database is opened and the upgrade confirmed as usual; `ConfirmStart` already removes the record.

`GuardStart` gains one rule. A record that names this marker's snapshot means the steps have started: from then on `GuardStart` no longer restores the snapshot automatically, unless the data directory shows it was not changed.

| Data directory | What `GuardStart` does |
|---|---|
| Only `gpuworks.db`, with no `gpuworks.db.maintenance` and no replicated database | The steps were interrupted before their first write: count as usual and run the first-start conversion again; when the starts run out, restore the snapshot (refreshed, so the same as the database on disk) |
| `gpuworks.db.maintenance` exists | Hold: do not count, do not restore; refuse with `DATABASE_CONVERSION_INTERRUPTED` and exit |
| Only the replicated database | The conversion completed: count as usual; when the starts run out, hold without restoring and exit with `SERVER_UPGRADE_HELD_AFTER_CONVERSION`. A `WaitConfirmed` timeout counts as running out |
| Anything else, such as both databases | Hold |

The table looks only at whether three files exist, so each start costs little. The marker needs no new field: the record already says the steps have started, and nothing has to unpack the snapshot at every start.

**What "hold" means.** The service manager starts the server every 3 seconds. Each start reads only the marker and the record, does not open the database, writes one log line with the code and exits, until an operator acts. Under `Restart=always`, this is "the service stays stopped". The way out is the same as after a failed `install`, one of:
- **go back**: stop the service, put the snapshot's files back, then follow `recovery.txt` to move the half-done replicated database and the operation directory away;
- **go on**: fix the cause, then run the package's `install --dir`.

`install` and `upgrade` remove the console upgrade marker when they run stopped-service steps, so a held marker stops counting.

**Time limits.**
- The conversion runs before the database is opened, so it does not count against `WaitConfirmed`'s 15 minutes.
- `GuardStart`'s three starts are counted only before the conversion and after it completes.
- The old console in the browser shows "result unknown" after 5 minutes and then probes every 15 seconds; once the new release is up, it shows the upgrade as done.

**R4. Every other start refuses with a code instead of converting (replaces decision 7).**
- Without a console upgrade marker for this release, `serve` still refuses a SQLite main database where it opens the database, and changes nothing. That covers two kinds of start:
  - an `upgrade` run by an old binary (`--archive`, `--base-url`, the online channel): the way back is the old `upgrade`'s, which restores the snapshot after 60 seconds;
  - a binary replaced by hand: there is no snapshot, and nobody owns a way back.
- `SQLiteConversionRequiredError` gains the code `DATABASE_CONVERSION_REQUIRED` (params `database`, `install_dir`), carried in both the server log and the command-line output.
- The text names two ways out and says the source was left unchanged:
  - upgrade with this release's package: unpack it and run its `gpuworks upgrade --archive <package> --dir <install directory>`, or `install --dir <install directory>`;
  - upload the package from the console.
- Maintenance commands carry the code too. [ADR 0107](0107-maintenance-commands-open-the-served-backend.md)'s reference to decision 7's "no code" no longer holds.
- The old `upgrade` itself prints only "upgrade failed and was rolled back" and points to the server log; the code in the log is the way out.

**R5. The conversion leaves its marker before its first write to the source (amends decision 8).**
- `ConvertRuntimeSQLite` creates the operation directory and `gpuworks.db.maintenance` first, then migrates the source in place, then imports.
- Today the migration comes before the marker: a failure after the migration and before the import leaves a changed source with no marker.
- After the change, "no `gpuworks.db.maintenance`, only `gpuworks.db`" means the source was never written. R3's table relies on this.
- `recovery.txt` gains the migration phase: the source was migrated to the new release's schema, and the way back is the snapshot.

**R6. Going back to the SQLite release from before the conversion.**
- **The way back is only the snapshot or the cold backup.** Stop the service; put back the snapshot from before the conversion in `backups/` (it holds the old binary, `gpuworks.db`, `master.key` and `server.yaml`); move `gpuworks.db.dqlite` and the operation directory away; start. Data written after the conversion is not in the snapshot and is gone after going back.
- **`upgrade` over a replicated database requires the target release to speak console upgrade protocol 2 or higher.** That is the console's existing requirement ([ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 5). It stops this case:
  - open-source builds before `42fdb6e73` (2026-11-21) do not refuse a replicated database; they create an empty one and pass the probe;
  - the result is an "upgrade succeeded" facing an empty platform;
  - those builds all predate ADR 0108 and speak protocol below 2, so this requirement stops all of them.

  The refusal's code is `SERVER_UPGRADE_REPLICA_PROTOCOL_TOO_OLD` (`release`, `required`); nothing changed, and the text points to the snapshot. A SQLite build speaking protocol 2 refuses to start on a replicated database, and the rollback has 0108's replicated snapshot, so that case is safe.
- **The console already has the same requirement** (`SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`). Its text points to `upgrade --archive` on the host, which the requirement above now also refuses, so it no longer leads to an empty database.
- **New code cannot stop two things**: running the old package's own `install --dir`, or putting the old binary back by hand. Builds before 42fdb6e73 create an empty database in either case.
  - The installation guide says to go back only with the snapshot.
  - It also says how to recover if it happens: stop the service and delete the new `gpuworks.db`, `-wal` and `-shm`; the replicated database is still there unchanged.
  - Whether to add an on-disk marker that keeps such old binaries from starting is left to the product owner (see "For the product owner to decide").

**R7. The community edition does not change; cluster members are refused as before.**
- Every new behavior depends on one of two conditions: the build registers stopped-service steps, or the main database is the replicated one. An open-source build has neither. `service-stopped-steps` answers `{"pending":false}` in an open-source build.
- Cluster members: `upgrade` still refuses with `ErrClusterMember`, and the console with `cluster_member`. The first-start conversion checks `ClusterMember` first and does nothing for a member; a member's main database is never SQLite anyway.

### Outcome of each path

| Path | Outcome | What the operator sees |
|---|---|---|
| Open source with the edition check, the installed binary runs `upgrade --archive` without the flag | Refused, nothing changed (unchanged) | Command-line text asking for `--allow-edition-change` |
| Open source with `--allow-edition-change`, or open source from before the edition check, the installed binary runs `upgrade --archive` | No conversion. The new server refuses before changing anything; the old `upgrade` rolls back after 60 seconds; still SQLite (R4) | The old `upgrade` prints "upgrade failed and was rolled back"; the server log has `DATABASE_CONVERSION_REQUIRED`, naming the package's `upgrade`, `install` or console upload |
| A single node installed from an old SQLite enterprise package, the installed binary runs `upgrade --archive` | As the row above | As the row above |
| The new package's binary runs `upgrade --archive <package> --dir <install directory>` | **Converts** (R2): check, stop, snapshot, replace the binary and the helper, convert as the service account, start | A refusal is the step's code (`DATABASE_HELPER_*`, `DATABASE_CONVERSION_*`) and the service is left alone; a failed conversion is `DATABASE_CONVERSION_FAILED`, the service stays stopped, and the output names the snapshot, `recovery.txt` and "run `install --dir`"; not starting after the conversion is `SERVER_UPGRADE_HELD_AFTER_CONVERSION` |
| A later open-source release (with this amendment's core) runs `upgrade --archive <enterprise package> --allow-edition-change` | **Converts**, as the row above | As the row above |
| Console upload, open source with the edition check | Refused, nothing changed (unchanged) | 409 `SERVER_EDITION_MISMATCH` |
| Console upload, open source from before the edition check, or an old SQLite enterprise node | **Converts** (R3), at the new release's first start | Success: when the conversion is long, the console shows "result unknown" after 5 minutes and "done" once the new release is up. Refusal: an immediate rollback; the old console shows "rolled back", and the code is in the server log and the install history. A failed or interrupted conversion: held; the console stays at "result unknown"; the code is in the log |
| Online channel, `gpuworks upgrade` | Refused until the enterprise channel opens (GWKS-612, unchanged); afterwards it depends on the binary running it, as the matching `--archive` row | — |
| `--base-url` | As `--archive`: refused and rolled back when an old binary runs it, converts when a new one does | As the matching row |
| The new package's binary runs `install --dir` | Converts (unchanged) | As the `upgrade` row |
| Only `gpuworks` is copied out, then `install` | Converts: the helper is embedded in the server | As above |
| The new binary runs `migrate`, `reset-password` or a plugin command on an unconverted database | Refused, nothing changed | `DATABASE_CONVERSION_REQUIRED` |
| Binary replaced by hand, then `systemctl restart` | No conversion; every start refuses and the database is untouched; `Restart=always` restarts every 3 seconds | `DATABASE_CONVERSION_REQUIRED` in the journal; running the package's `upgrade` or `install` recovers, and converts |
| After the conversion, a pre-conversion backup was put back without moving the replicated database away | Refused (unchanged) | `DATABASE_CONVERSION_CONFLICT` |
| A cluster member's data directory | Refused (unchanged) | — |
| After the conversion, the new binary runs `upgrade --archive <an old package from before 42fdb6e73>` | Refused, nothing changed (R6) | `SERVER_UPGRADE_REPLICA_PROTOCOL_TOO_OLD`, pointing to the snapshot |
| After the conversion, the new binary runs `upgrade --archive <a SQLite package speaking protocol 2>` | The old release refuses the replicated database; automatic rollback to the new release and its replicated database (0108) | "upgrade failed and was rolled back" |
| After the conversion, an old SQLite package is uploaded from the console | Refused when its protocol is below 2 (unchanged); with protocol 2, as the row above, with `GuardStart` going back | `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`, or "rolled back" |
| After the conversion, the old package's own `install` runs, or the old binary is put back by hand | Out of new code's reach. Old builds after 42fdb6e73 refuse to start; builds before it create an empty database (R6) | The guide says not to, and how to recover |

### Product codes

The core adds three codes (`internal/server/messages`), each with en and zh text in `ui/src/i18n/locales`:

| Code | Params | When | Where it appears |
|---|---|---|---|
| `DATABASE_CONVERSION_REQUIRED` | `database`, `install_dir` | A SQLite main database met outside a path that converts (R4) | Server log, maintenance command output |
| `SERVER_UPGRADE_REPLICA_PROTOCOL_TOO_OLD` | `release`, `required` | The main database is replicated and the `upgrade` target speaks console upgrade protocol below 2 (R6) | Command-line `upgrade` output |
| `SERVER_UPGRADE_HELD_AFTER_CONVERSION` | `release`, `backup`, `operation_dir` | The conversion completed, the new release did not come up, and nothing is rolled back automatically (R2, R3) | Command-line `upgrade` output, server log, install history |

Two kinds of existing code are involved too:
- **The enterprise edition's codes.** The definitions of `DATABASE_HELPER_MISSING`, `DATABASE_HELPER_PROTOCOL_MISMATCH`, `DATABASE_CONVERSION_INTERRUPTED`, `DATABASE_CONVERSION_CONFLICT`, `DATABASE_CONVERSION_NO_MASTER_KEY`, `DATABASE_CONVERSION_SCHEMA_NEWER`, `DATABASE_CONVERSION_DISK_SPACE`, `DATABASE_CONVERSION_OWNER`, `DATABASE_CONVERSION_CHECK_FAILED` and `DATABASE_CONVERSION_FAILED` do not change. They now also appear on `upgrade` and the first-start conversion: the core passes the one JSON line from `service-stopped-steps` on as it is (`messages.WrapProductError`) and does not read its text.
- **Decision 8 stands**: codes and text still belong to the build that registers the step; the core only passes them on.

The command line prints the code with an error, as the `plugin` command does.

**Console text.** The new codes get their en and zh text with the codes; the enterprise edition's existing `DATABASE_*` text does not change. On this amendment's paths the console cannot show these codes:
- after a console upload goes back, the server answering is the old one; its code knows only "rolled back", not why;
- while held, no server is serving at all;
- on a successful conversion, the new console shows "upgrade done" as usual, and there is nothing more to say.

So the reason reaches the operator through the server log and the guide's troubleshooting table. Whether to serve a page while held is left to the product owner.

### What the enterprise edition changes

- **Embed the same-architecture `gpuworks-dqlite` into the enterprise server (`go:embed`), about 8 MiB more.**
  - Why: on the console path the old server takes only `gpuworks` out, and the staged binary R2 asks sits in the staging directory with no helper beside it. Only a new binary carrying its own helper gives the first-start conversion and `service-stopped-steps` one to use.
  - The package still carries a separate `gpuworks-dqlite` for the cluster commands and `cluster-package.json`. The release check confirms that the embedded copy and the packaged one have the same sha256.
- **`server/singlenode`.**
  - `sourceHelper` takes `GPUWORKS_DQLITE_BIN`, then the embedded copy; the single-node steps go by the embedded one.
  - `ConversionStep.Check` checks the embedded helper and stays read-only.
  - `ConversionStep.Apply` first places the helper (idempotently: a temporary file then a rename, mode 0755), then runs `convert-sqlite`. `Apply` is called from three places, and each can place it: `install`, and `upgrade` through `apply`, run as root; the first-start conversion runs as the service account, which owns the install directory then (the console refuses, with `not_writable`, a layout it cannot write).
  - `HelperHook` places the embedded copy. Its comment "On an upgrade the running binary is the installed one" no longer holds and has to change.
- **Codes.** No new code. `DATABASE_HELPER_MISSING` now means the embedded helper is missing or unreadable, which is a build defect.
- **Packaging.**
  - `package_upgrade.sh` also checks that the embedded helper equals the packaged one.
  - `INSTALL.txt` gives the package binary's `upgrade --archive` as the upgrade command, with `install --dir` as the alternative.
- **ADR 0039.** Amend decision 3 (the command for switching editions), the last item of decision 4 (`upgrade` and the console run no stopped-service step) and decision 7 (rollback). Until R2 and R3 are implemented, release notes do not say "upgrading switches".

### Documentation

These change with the implementation; `docs/` describes only what exists, so this lists only what changes:
- Open-source `docs/reference/cli.md`: `upgrade` runs the target release's stopped-service steps, and what `--check` reports. `service-stopped-steps` is a hidden probe, documented beside `console-upgrade-protocol`.
- Open-source `docs/reference/install-layout.md`, "probe and backup":
  - the order of `upgrade` when there are stopped-service steps;
  - the console first-start conversion and `GuardStart`'s new rule;
  - that `upgrade` and the console now write the pending-install record too.
- Open-source `docs/how-to/troubleshooting.md`: a row for each of the three new codes.
- Enterprise `install-upgrade-rollback` (Chinese and English):
  - upgrade with the package's binary, or upload from the console; both convert;
  - the installed old binary's `upgrade` is refused and rolled back, with `DATABASE_CONVERSION_REQUIRED` in the log;
  - how long the service is down, and the space needed;
  - troubleshooting: when the console shows "rolled back", or stays at "result unknown", look for the code in the log;
  - the rollback section: go back only with the snapshot or the cold backup, move the replicated database away first, and lose the writes made after the conversion; do not use the old package's `install` or `upgrade`; how to recover when a build before 42fdb6e73 has created an empty database.
- Enterprise `docs/reference/cli.md` and `error-codes.md`: `convert-sqlite`, the embedded helper, and where each code now appears.

### Tests

- **Untagged `selfinstall` and `cli` tests.**
  - The staged binary is a fake program answering `service-stopped-steps` in the real format: `pending` true and false, a refusal code, an unknown subcommand, a non-zero exit with no JSON, incomplete JSON. Assert `upgrade`'s order, and the service state, snapshot, record and output after a failure at each step. The community combination (no steps) is byte-for-byte as today.
  - Every row of the `GuardStart` table, and failures injected at each step of the first-start conversion: a `Check` refusal restores only the three members and leaves the database bytes unchanged; the snapshot refresh fails; `Apply` fails; the process is killed before the first write.
  - R6: over a replicated database, a protocol-1 target is refused and nothing changed.
  - New codes are checked through the route inventory and literal wire JSON (if an endpoint carries them), and for en and zh text.
- **Tagged, with the real helper, under `GPUWORKS_TEST_STRICT=1`.** R5's marker before the migration: inject a failure after the migration and assert that the marker exists, the source is migrated, and `recovery.txt` describes the migration phase.
- **On real hosts or L4, under systemd, with results in the PR.**
  - Console upload of the new package from an old SQLite enterprise package: one success; one `systemctl stop` during the conversion, then going back by the guide after the hold.
  - The old binary runs `upgrade --archive`: refused and rolled back.
  - The new package's `upgrade --archive`, with a database large enough that the conversion takes more than 60 seconds.
  - Going back to the previous SQLite enterprise package after the conversion.

### Trade-offs

- **The new server converts within the old `upgrade`'s 60 seconds vs refuses.**
  - One middle way converts only when an estimate from the database size says it fits the time limit. Not chosen: the same database would convert or not depending on the disk, and being stopped around the moment the replicated database is published leaves a half-done directory beside the SQLite files the old `upgrade` restores.
  - Another is to have the new server answer `/healthz` early during the conversion. That tells the old `upgrade` the upgrade succeeded before the data is safe, so it is not chosen either.
  - A refusal is deterministic: nothing was touched, the code names the way out, and every way out (the package's `upgrade`, console upload) converts.
- **Ask the staged binary vs use only the steps of the binary running `upgrade`.**
  - Its own steps cover only one case: upgrading to the same package with that package's binary.
  - Asking the staged binary means that every later upgrade started by a binary with this core runs the target release's steps, switching from the open-source edition included. Decision 3's original objection ("the steps belong to the old release") is answered this way. The cost is one hidden subcommand and a one-line JSON protocol.
- **Embed the helper vs also extract `gpuworks-dqlite` when staging.** Extracting it needs new code, and on the console path the stager is the old server. Embedding is the only way the new release has a helper after an old server staged it. The cost is about 8 MiB in the enterprise server.
- **Hold after a failed first-start conversion vs undo the conversion automatically and go back.** The product owner asked for the same behavior as `install`. Automatically undoing a half-done import is a new recovery path nobody has verified; `recovery.txt` already describes the manual one.
- **Exit while held and let the service manager restart it vs leave the process idling.** While idling, `systemctl status` shows the service running, with no sign that it is not serving. Exiting shows it restarting over and over, which is how the hand-replaced path behaves today. Each start looks at a few files only, so it costs little.
- **Refresh the console snapshot vs use `original.db` in the operation directory as the way back.** When the source is older, `original.db` is the file after the in-place migration, which the old binary cannot open.
- **Reuse the pending-install record vs add a field to the upgrade marker.** The record already says "stopped-service steps have started, and this snapshot is the way back", and its lifetime is already defined (removed when `install` completes, when `upgrade` succeeds, and when the console confirms). A new field would need all of that defined again.

### Consequences

- **Downtime.** When a command-line upgrade converts, the service is stopped for the snapshot and the conversion, for as long as the size of the database dictates. During a console upgrade's conversion the platform is unavailable, and the console shows "result unknown".
- **Space.** During the conversion, the snapshot, the operation directory (`backup.db` and `original.db`) and the replicated database (up to two copies) exist together. `Check` and the snapshot check each check their share.
- **Console uploaders.** An operator without host access cannot resolve a hold from the browser.
- **An old binary's `upgrade` still fails**, now with a code. Release notes say "upgrade with the package's binary, or upload from the console", not "running `gpuworks upgrade` switches".
- **The pending-install record** is now written in three places: `install`, `upgrade`, and the console first-start conversion. When it is removed does not change.

### Implementation status

Not implemented. The core part is R2 through R7; the enterprise part is under "What the enterprise edition changes". R3 depends on the embedded helper.

### For the product owner to decide

1. An `upgrade --archive` run by an old binary is refused with a code and rolled back (R4). It is the command sites use most; accepting this means release notes must say "upgrade with the package's binary". The alternative is a time-bounded attempt within the 60 seconds; "Trade-offs" gives the reasons it was not chosen.
2. When a console upload is held after a failed or interrupted conversion, the browser can show only "result unknown". Should there be a maintenance page that needs no login while held, showing the code and the reason? It would show the reason and paths to anyone who can reach the port.
3. Should an on-disk marker keep enterprise binaries from before 42fdb6e73 from starting on a converted data directory? Then running the old package's `install`, or putting the old binary back by hand, would not create an empty database either; the cost is that every path that opens the database has to know the marker.
4. After a successful conversion the operation directory (`backup.db` and `original.db`, about two copies of the database) stays, and `recovery.txt` says not to delete it. Should there be a point after which it may be deleted, such as after the next upgrade is confirmed, with a notice in the console?

<!-- translation-source-sha256: cfd66e2f6d76dd1d304c203c5dbe173b64364f72d46bb23ee7fc804dbc198e62 # ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database -->
<!-- translation-source-sha256: 2aa6fa56bd0e9b0c7b9a88fff813838be32334521e96f05ff064697b8c6e5761 ## Background -->
<!-- translation-source-sha256: 97bb6892ce60e09b6890c0beedb34c940df2e18d710699c212c62d3831429ede ## Decision -->
<!-- translation-source-sha256: 4541b6e4d966f7922ef47681a2549af118ae35bcc4ddcd8030971acc26945951 ## Extension level -->
<!-- translation-source-sha256: 56f80d2b4813c5297353e9a46f1f12367e22708c9392b22fa4e02bbdd4d97c74 ## Trade-offs -->
<!-- translation-source-sha256: 175c54c79575c99d648bb6f4b9c41eccb1091c93c8d9cfc0bfbab22355095375 ## Consequences -->
<!-- translation-source-sha256: b56ce429ec27dd32df4a95d90ee1b878fb9e0177f830bb7d306dadf76bc923fd ## Implementation status -->
<!-- translation-source-sha256: b11c216e6bd6a61cdba9b40b49b1097d3cbeab17a8b88180d265f7865761ab5d ## Amendment (2026-12-03): Upgrading a SQLite Single Node With the New Package Converts It -->
<!-- translation-source-sha256: 8e3d7d2bc5b3c57c9ed4033c5b6c02cdee9c4f7b2637ce473d11b451d7bbb2a1 ### Background -->
<!-- translation-source-sha256: 0a8415a79ac31b7534aa08ca34b5020553f52260b1eb1b616290ddccc352d339 ### Decision -->
<!-- translation-source-sha256: bf27b991a44f4fd428e774a2112f38ed156b4830322718d6a35271237ecc76b0 ### Outcome of each path -->
<!-- translation-source-sha256: cae5465fe61ce9c82d9c921fd49c931ec3ab8ce6205747694cfe3ffb5509a1db ### Product codes -->
<!-- translation-source-sha256: e63988686523806deb7d38f5199d060f9451770c4f5095e8481808d90799d127 ### What the enterprise edition changes -->
<!-- translation-source-sha256: 7b60817106ac287818b006e186b6d0a1b4a1a515d758df84e260656b1082706d ### Documentation -->
<!-- translation-source-sha256: cfdcd4a92f62fc381f498535e1bac41bc3dd17938de34ef13298f8ae5d9f2e39 ### Tests -->
<!-- translation-source-sha256: 70b764f5417241f32b34f87a6cf8871bc553dacef5fe9fd974d0a317375a89d8 ### Trade-offs -->
<!-- translation-source-sha256: 248df27116b16ee96d4878aa5b16fe9bcfb8822d43ff7f32107cd32f233df307 ### Consequences -->
<!-- translation-source-sha256: da0cc5e7ba768b071d5f044476f6cf2f730a2886942cb7a3ec400cd85fe63ef3 ### Implementation status -->
<!-- translation-source-sha256: 052b99aac1f2a17e057b66537760eeb81d618d8a14d6fcbaf8575d717b6a2ebd ### For the product owner to decide -->
<!-- translation-localized-code-block: ea7aad9da95c6dd3712757f30a8e3aa14c562b98ea6147f87f6486f6e726e84b 77f8b7d1aa7b6a2ced2a58afe2217b85c42909587c787343223dc19450dd7f80 -->
