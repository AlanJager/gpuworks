# ADR 0113: Uninstall Recognizes the Product's Own Drop-ins: It Removes Them by Declared Name, and Every Other `.conf` Still Refuses

Date: 2026-12-03 · Status: Proposed. Supplements the install hooks of [ADR 0070](0070-extension-tiers-and-edition-boundary.md) decision 2 (passed through `cli.Options`, `selfinstall.InstallHook`) and the rule for drop-ins written by hooks in [ADR 0092](0092-host-identity-root-steps-run-system-tools.md) decision 7; takes effect together with the `kill-mode.conf` of [ADR 0112](0112-server-unit-kill-mode-mixed.md). Fixes GWKS-610.

## Background

Before `gpuworks uninstall` deletes `gpuworks.service`, it establishes that the unit belongs to this installation. The base unit has exactly one line `ExecStart=<dir>/gpuworks serve --config <dir>/server.yaml`, and the service account comes from its `User=` (`validateUninstallUnit` in `selfinstall/uninstall_paths.go`, `unitUser` in `installation.go`). A drop-in can change those settings, so `CheckUninstallServiceOverrides` (`selfinstall/uninstall_service.go:14-58`) refuses as soon as it sees one `.conf` not starting with `.` in any systemd search path or prefix directory: `cannot establish service ownership with systemd overrides in …; inspect them before uninstalling`. It cannot tell who wrote a drop-in.

The product writes drop-ins itself:

| Drop-in | Written by | Beside which unit | Since |
|---|---|---|---|
| `host-identity.conf` | The open-source core install hook `hostIdentityHook` (`internal/server/cli/host_identity.go`), command-line `install` and `upgrade` | `gpuworks.service.d/` | 2026-11-19 (8c73eac04), shipped in v26.12.0; its content changed once in ADR 0092 |
| A drop-in an extension's install hook writes (sample `acme-device.conf`) | A hook a separately built server passes through `cli.Options.InstallHooks` (`install`, `upgrade`); `cluster install` and `cluster upgrade` of a build with the cluster runtime write the same one for each member | Single server `gpuworks.service.d/`; member `gpuworks-cluster-<hash>.service.d/` | Released with extension builds |
| `kill-mode.conf` (`selfinstall.KillModeDropIn`) | `cluster upgrade` of a build with the cluster runtime, before it stops each member (ADR 0112 decision 6) | `gpuworks-cluster-<hash>.service.d/` | In progress; never written for a single server |

No other code in the core or the known extension builds writes a drop-in beside the server's unit (the agent writes `docker.service.d/zz-gpuworks-proxy.conf`, which has nothing to do with the server's unit).

So no server installed under systemd can be uninstalled:

- The ticket names a build with extension hooks, but the community build is affected the same way. The `host-identity.conf` the core hook writes is in `gpuworks.service.d/`, and `CheckUninstallServiceOverrides` refuses it just the same (checked against a temporary directory while drafting this ADR). Every community systemd installation since v26.12.0 is affected.
- The existing tests did not catch it: the uninstall fixture of `hooks_test.go` only records the `tee` and `rm` commands, so the drop-in never actually exists on disk and the check passes. This is exactly the "lenient stub" the development rules warn about.
- The install layout reference says "uninstall removes only `host-identity.conf` and the legacy `host-identity-exec`, and keeps other drop-ins", which is not what happens.

Cluster members have a separate gap: `install` (its stopped-service steps), `upgrade`, `restart` and `stop` all call `refuseClusterMember` (`selfinstall/cluster_member.go`); `uninstall` does not. A member's unit is `gpuworks-cluster-<hash>.service`, not `gpuworks.service`, so when `uninstall` runs against a member's directory, `readInstallation` finds no unit and carries on as if the installation were detached (nohup). The cluster commands have no command that removes a member either.

The root cause is architectural: the core does not know which drop-ins the product wrote. The ticket proposed two remedies: hooks declare the file names, or the names are kept in an install record.

## Decision

1. **The product's drop-in names are declared in code, with no separate record.**
   - `selfinstall` gains an optional interface `DropInOwner` with the method `DropIns() []string`, written the same way as `ServiceGroups`. An install hook that implements it lists every drop-in name (without `.conf`) it has ever written for the server's unit.
   - Once a name has been written it stays declared, including a name no longer written, so later releases still recognize files an earlier release left behind.
   - The core declares `kill-mode` itself, through a new constant `selfinstall.KillModeDropInName` placed with `KillModeDropIn`. The content is the core's; only the writing is done by `cluster upgrade` of a build with the cluster runtime.
   - The product's names are the union of: the core hook's `host-identity`, the core's `kill-mode`, and the names this build's install hooks declare (each extension hook's own names).
   - Not an install record: `installation` holds to "an installation is read from the machine and recorded nowhere else" (`selfinstall/installation.go:26-28`), and a single server has no install record a field could be added to. Moreover, the drop-ins `cluster upgrade` writes on members never pass through the single-server install flow.
2. **A drop-in the product writes does not change the settings uninstall uses to establish ownership.**
   - Those settings are: `ExecStart=`, `User=`, `Group=`, `DynamicUser=`, and `Environment=GPUWORKS_DATA_DIR=`, which older units used to name the data directory.
   - `selfinstall.WriteDropIn` returns an error and writes nothing when the content sets any of these keys. Keys are read with systemd's syntax: comment lines are ignored, whitespace may surround `=`, and a trailing backslash continues the line. Key names are compared whole, so `ExecStartPre=` and `ExecStartPost=` are not `ExecStart=`; the product's drop-ins use exactly `ExecStartPre=` for their pre-start steps.
   - The check is exported as `selfinstall.CheckDropInContent`. The cluster commands call it before writing a member's drop-in too.
   - This constraint follows "root steps run only system tools" from ADR 0092 decision 7 as the second rule for drop-ins written by hooks.
3. **How uninstall classifies a `.conf`.** `CheckUninstallServiceOverrides` gains a parameter carrying the product's set of names, and judges each `.conf` as follows (files starting with `.` are ignored as before):
   - **The unit's own drop-in directory**, `<unit dir>/gpuworks.service.d/` beside the unit: a file whose name is in the set of decision 1 and whose content sets none of the keys of decision 2 is a product drop-in, not an override.
   - **A product name whose content sets one of those keys**: refused. The error names the file and says "it changes the unit's start command or account".
   - **Every other `.conf`**: refused as before. That includes names in this directory that are not in the set, and any `.conf` in the other search paths (`/run/systemd/system`, `/usr/lib/systemd/system` and so on) or prefix directories (`service.d`), even under the same name. The product writes only to the one directory beside the unit.
   - The error lists each refused file, instead of naming only the directory.
   - The public entry point unit (`uninstallExposeUnitOwned`) passes an empty set, so its behavior does not change.
4. **The product's drop-ins are removed together with the unit, even when their content was edited.**
   - When: after `RemoveUnit` deletes the unit file and before `daemon-reload`, each product drop-in in the unit's own directory is deleted.
   - Afterwards the directory is removed if it is empty; if other files remain (anything that is not a `.conf`), the directory stays and is listed in the report's `kept`.
   - The preview (`--dry-run`) and the plan before confirmation list each of these paths under `remove:`.
   - Hooks' `Uninstall` still runs as before. Its `RemoveDropIn` for these files becomes a no-op, but needs no change.
   - Content is not compared with "what this binary would write", for three reasons:
     - the content changes between releases (ADR 0092 changed it once);
     - the content depends on host facts (the service group, the primary group of a member's SSH user);
     - a console upgrade does not run hooks, so the file on disk is often the one an earlier release wrote.
   - Comparing would block exactly the existing installations GWKS-610 is about. An edited product drop-in is removed too: command-line `install` and `upgrade` overwrite it in full every time, and the install layout reference already says "put your own changes in a drop-in of your own". Keeping on uninstall an edit that no upgrade keeps would serve no purpose. Edits that do matter for the ownership decision are stopped by the key check of decision 3.
5. **Existing installations need no migration.**
   - The names of decision 1 cover every drop-in the product has written: `host-identity.conf` since v26.12.0 (the older content from before ADR 0092, which ran `host-identity-exec`, has the same name and sets none of the keys of decision 2 either), the drop-ins extension hooks write (declared by the hooks), and the `kill-mode.conf` of ADR 0112.
   - So running `uninstall` with a binary containing this ADR uninstalls an existing system, with no prior upgrade, reinstall or manual file removal.
   - The legacy `host-identity-exec` is not a `.conf`; the core hook still removes it.
6. **Downgrades.**
   - A binary from before this ADR still refuses under the old rule. Remedy: uninstall with a binary containing this ADR, or inspect the files the error names and remove them by hand.
   - A binary that contains this ADR but does not know a name a later release added refuses only that file, and gives its path in the error.
   - Refusing is always the safe direction: an unknown name is treated as an override.
7. **`uninstall` refuses a cluster member.**
   - It calls `refuseClusterMember("uninstall")` before reading the checklist or changing anything, as `upgrade`, `restart` and `stop` do.
   - Removing a member changes the cluster's membership, which a single-server uninstall cannot do; this ADR does not provide it.
   - A later member-removal command uses the same function and the same set of names on `gpuworks-cluster-<hash>.service.d/`, which is how an extension hook's drop-in and `kill-mode.conf` in a member's directory are recognized.
8. **Retrying after an interruption.**
   - Situation: an earlier uninstall deleted `gpuworks.service` but not all of the drop-ins. On retry there is no unit, so the installation is treated as detached.
   - Product drop-ins in `<unit dir>/gpuworks.service.d/` are still deleted then, and the directory too if it is empty.
   - A `.conf` that is not the product's is kept and listed in `kept`, not refused: there is no longer a unit whose ownership needs establishing.
9. **What an extension build does.**
   - Every install hook that writes a drop-in through `WriteDropIn` implements `DropIns()`, returning its own names.
   - The cluster commands write `kill-mode.conf` with `selfinstall.KillModeDropInName` instead of the literal `"kill-mode.conf"`.
   - The cluster commands call `CheckDropInContent` before writing a member's drop-in.
   - A test asserts that every drop-in name the build writes for a server unit is in the set of product names.

## What This ADR Does Not Do

- It does not change the protection of operator overrides: any `.conf` the product did not write still refuses uninstall, even one that only sets something unrelated to ownership such as `LimitNOFILE=`. Whether to relax this to "refuse only overrides that change ownership settings" is a separate discussion.
- It adds no signature or hash marker to drop-ins and writes no install record (see Trade-offs).
- It provides no command that removes a cluster member (decision 7).
- It does not change the same kind of check agent uninstall makes on `gpuworks-agent.service.d/`: the agent writes no drop-in beside its own unit, so every `.conf` there is the operator's.
- It does not delete the copies under `/run/gpuworks*/host-identity.*`; they stay until reboot as before (ADR 0092 Consequences).
- It does not change launchd or the detached mode: neither has a unit directory, so hooks never write a drop-in there.

## Trade-offs

- **Declared in code vs an install record.** A record is one more piece of data, plus handling "record and disk disagree". The drop-ins `cluster upgrade` writes on members over SSH would need the record written on every member as well, and existing installations have no record, so a migration rule recognizing files by name would still be needed. Declaring in code needs no migration: the names are already in the binary. The cost is that a downgrade to a binary that does not know some name refuses (decision 6), which is the safe direction.
- **A self-describing marker (a first comment line with the name and the sha256 of the content) vs recognition by name.** A marker can tell whether the content was edited, but the existing unmarked files would still need a by-name migration rule. A command-line upgrade runs the old binary's hooks and a console upgrade runs none, so unmarked files would remain for a long time. And detecting edits buys nothing, since upgrades overwrite edits anyway (decision 4).
- **Verbatim comparison with expected content vs the key check.** Comparison blocks exactly the existing installations that went through a console upgrade and carry content from an earlier release (decision 4). The key check looks only at the few settings uninstall actually relies on.
- **An edited product drop-in: remove vs refuse.** Refusing leaves the operator facing a file the product wrote, with no clear course of action, and the next upgrade would overwrite it anyway. Before removal, the plan lists each of these paths, and an interactive uninstall asks for confirmation first.
- **Only the directory beside the unit vs every search path.** The product writes only to `<unit dir>/<unit>.service.d/`. A file of the same name in `/run/systemd/system` or similar was not written by the product; it may be a copy of a product file made in order to change it, and is treated as an override.

## Verification

- **Open-source unit tests** (default build, `selfinstall`):
  - The fixture has to write to disk: the uninstall tests' runner really executes `mkdir`, `tee`, `rm` and `rmdir` on a temporary unit directory, so the drop-ins exist on disk. Run it once against the code before the change and confirm it reproduces `cannot establish service ownership`.
  - A systemd installation with the core `host-identity.conf` (both the current content and the pre-ADR 0092 content that ran `host-identity-exec`) can be uninstalled; the unit, the drop-in and the empty directory are removed and each is listed in `removed`.
  - A fake extension hook declaring its own name (`acme-device`): its file is removed; without the declaration uninstall refuses, and the error contains the file's path.
  - `kill-mode.conf` is recognized.
  - An `override.conf` in the same directory: refused, nothing removed, the unit still in place.
  - A product-named file containing `ExecStart=`, `User =` with spaces, or `Group=` written across a continuation: refused.
  - A file of the same name in another search path such as `/run/systemd/system/gpuworks.service.d/`: refused.
  - A product drop-in with an added line `Environment=FOO=1`: removed, and listed in the plan.
  - A file that is not a `.conf` left in the directory: the directory is kept and listed in `kept`.
  - Interrupted retry (unit already deleted, drop-ins still present): product drop-ins are removed; a foreign `.conf` stays and is listed in `kept`.
  - `--dry-run` changes nothing and its report lists the drop-ins to be removed.
  - `uninstall` against a cluster member's data directory returns `ErrClusterMember` and changes nothing.
  - `WriteDropIn` returns an error for content containing `ExecStart=` and runs no command.
- **Open-source root test**: in the root CI shard where `TestHostIdentityDropInAsRoot` runs, add an "install → uninstall" round trip that really writes to a temporary unit directory outside `/etc/systemd/system`.
- **Contract test** (`internal/testenv/extmodule`): an extension hook writes a drop-in through `WriteDropIn` and declares it, and a real `Installer.Uninstall` succeeds and removes the file; undeclared, uninstall refuses and changes nothing.
- **Extension builds**: assert that each hook declares the names it writes; the cluster commands assert that every drop-in name they write is in the set of product names, and that `CheckDropInContent` runs before the write.
- **Real host**: on gpu3, install a single server under systemd once with the community build and once with a build that has extension hooks, then run `uninstall --purge --yes`. Both succeed, `systemctl cat gpuworks` reports no such unit, and `/etc/systemd/system/gpuworks.service.d` does not exist. Case name `l4-gpu3-uninstall-product-drop-ins-one-server`.

## Consequences

- Single servers installed under systemd, community and extension builds alike, can be uninstalled, existing installations included, with no manual step.
- The install hook contract gains a rule: any hook or command that writes a drop-in for the server's unit declares its name, and the content may not set the keys of decision 2. The interface comment in `hooks.go` and [Extension points](../dev/extensions.md#组合方式) state this.
- An operator's own overrides still block uninstall. The error now lists each file, which makes them easier to inspect.
- Manual edits inside a product drop-in are removed on uninstall, consistent with their being overwritten on upgrade.
- `uninstall` no longer proceeds on a cluster member. A member can be uninstalled only once a member-removal command exists.
- Documents to update alongside: the uninstall notes in [Install layout](../reference/install-layout.md#systemd-单元), the [CLI reference](../reference/cli.md#gpuworks-uninstall) (member refusal, handling of drop-ins), and the extension builds' own install documentation.

<!-- translation-source-sha256: 5c8d0e50b6452f8338d120016032228c06060cfe682fecc1232bdd2471aa3033 # ADR 0113: Uninstall Recognizes the Product's Own Drop-ins: It Removes Them by Declared Name, and Every Other `.conf` Still Refuses -->
<!-- translation-source-sha256: ef99cc84957a3c2d7e80b97f770b4bc730fdecf3cb69f67ffb95e6fda7450917 ## Background -->
<!-- translation-source-sha256: aaf327f8199c7986605e26791fd69e78ba5a1666bdcdb186cfae6b88e5d0021a ## Decision -->
<!-- translation-source-sha256: 4d51fafed045dec7c2737a5b62ea9a2cc425f929bbeba24b919182da7f42f556 ## What This ADR Does Not Do -->
<!-- translation-source-sha256: 9eeae7d9a1b493175da4bfa2659015efc5407a65d61e4f0f821a57b56ca662f0 ## Trade-offs -->
<!-- translation-source-sha256: 202643d394d88a2a7e6b640a349f9898992c38e1228e18ec1ed8437209056a8b ## Verification -->
<!-- translation-source-sha256: 8bf088b063b3b7b750177184e0ef097e7c8bf0cb124588b20cec033c31ad86dc ## Consequences -->
