# ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database

Date: 2026-12-01 · Status: Accepted (adds a `cli.Options` extension point to [ADR 0070](0070-extension-tiers-and-edition-boundary.md), used by the cluster runtime of [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md); does not change the `InstallHook` contract)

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

<!-- translation-source-sha256: 2214ded44cd5496dbf0dd0d4991926ec8744f409e5670876281e8a3dce4222e0 # ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database -->
<!-- translation-source-sha256: 2aa6fa56bd0e9b0c7b9a88fff813838be32334521e96f05ff064697b8c6e5761 ## Background -->
<!-- translation-source-sha256: 4fb9838f94c863075d0a8429b04787968f9b8299b335ea54e55b145f4da41a74 ## Decision -->
<!-- translation-source-sha256: 4541b6e4d966f7922ef47681a2549af118ae35bcc4ddcd8030971acc26945951 ## Extension level -->
<!-- translation-source-sha256: 56f80d2b4813c5297353e9a46f1f12367e22708c9392b22fa4e02bbdd4d97c74 ## Trade-offs -->
<!-- translation-source-sha256: 175c54c79575c99d648bb6f4b9c41eccb1091c93c8d9cfc0bfbab22355095375 ## Consequences -->
<!-- translation-source-sha256: bf5a170b5913979ba8cd1c1027d529b60c57a876bfbd8b0c37b4e090164deba4 ## Implementation status -->
<!-- translation-localized-code-block: ea7aad9da95c6dd3712757f30a8e3aa14c562b98ea6147f87f6486f6e726e84b 77f8b7d1aa7b6a2ced2a58afe2217b85c42909587c787343223dc19450dd7f80 -->
