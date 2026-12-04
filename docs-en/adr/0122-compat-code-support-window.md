# ADR 0122: Compatibility Code Is Kept for an N-2 Support Window, Each Site Carries a `compat: until` Marker, and a Check Enforces It

Date: 2026-12-04 · Status: Proposed (GWKS-458; on 2026-12-04 the product owner decided an N-2 support window with markers enforced by a check; revises the "lasting boundary" item on older-agent compatibility in the Trade-offs of [ADR 0067](0067-runtime-outcomes-as-codes.md))

## Background

The code keeps a set of compatibility paths for older agents, older servers and older install layouts. On the server, they read lower-case check codes from older agents and recognize failures by message prefix (`internal/proto/check_compat.go`, `internal/server/store/instance_runtime_failure.go`, `internal/server/hub/rpc_remote_error.go`). On the agent, they read old fields sent by older servers (`internal/agent/app/storagepath.go`, `internal/agent/engine/port_identity.go`). The rest handle units written before `server.yaml`, agent installs without a configuration file, the older installer's shared application root, and node tokens registered only as a hash. Their comments say why they exist, but most do not say when they can be removed. A few state a condition ("once servers that predate Path/RelPath are no longer supported"), but the condition maps to no version. [ADR 0067](0067-runtime-outcomes-as-codes.md) made the read compatibility for older agents "the lasting boundary of a mixed-version fleet".

[Upgrade and compatibility](../how-to/upgrade-and-compatibility.md#版本不一致时会怎样) states that there is no enforced minimum release between server and agent. Without a support window, no compatibility path can ever be removed, and they only accumulate.

Since `v26.11.0`, releases use calendar versions: the tag is `vYY.M.PATCH`, `YY.M` is the release line, and patch releases only fix defects ([Release and embedded assets](../dev/release.md#版本号)). Published releases are listed row by row in the version list of `docs/releases/README.md`. The row must be merged before the tag, and `scripts/package_release.sh` checks for it before building.

## Decision

1. **The support window is N-2 release lines.** A release line is the `YY.M` of a `vYY.M.PATCH` tag, and all patch releases of a line count as that line. Code on master ships in the next release line N and must work with peers from lines N, N-1 and N-2. N-1 and N-2 are the two newest release lines in the version list of `docs/releases/README.md`; nightly and local builds from master count as N. A "peer" is any of:
   - the program on the other side: a new server with an older agent, or a new agent with an older server;
   - an install layout or configuration written by some release: unit files, the agent's install directory and configuration, the installer's directory layout;
   - the starting point of an upgrade: an upgrade must start from a release inside the window, and an older install first upgrades to a release inside the window, then to the target.

   Builds older than the first release, `v26.11.0`, are outside every window. Peers outside the window are no longer supported, but the server does not refuse them for that reason. This ADR adds no enforced minimum version check: once the compatibility code they need is removed, features that depended on it may fail for them.

2. **Every compatibility site carries one marker: `compat: until vYY.M`.** The marker is written in a comment (`//` in Go, `#` in shell) in the form `compat: until v<YY>.<M>`. `YY` has two digits and `M` is 1 to 12 without a leading zero, as in the tags. It may be followed by a note saying which peers rely on it, for example `// compat: until v26.12 agents that send lower_snake health codes`.
   - `vYY.M` is **the newest release line that still relies on this code**. Peers on that line or older need it; newer peers already use the current form. It must be a release line that has been published in the version list. A form that only ever existed on master and was never released needs no compatibility.
   - The marker goes in the doc comment directly above the declaration that holds the compatibility code: a function, method, type, variable or constant, or one item of a constant or variable group. Compatibility code inside a function body is either extracted into a named declaration, or the marker goes on the enclosing function with a note naming the branch. The code a marker covers is one unit and is removed as one.
   - There is no "permanent" form. Something that must stay forever is not compatibility code: either it is the current protocol, or it is persisted data, which a migration converts (decision 5).

3. **When the window moves, expired compatibility code is removed.** A marker `until vR` expires when R is older than N-2, the second-newest release line in the version list. The window moves when the release notes of a new release line are merged into master, that is, when the version list gets the first row of a new line. At that point the check fails for every marker that has just expired: that PR, or an earlier one, removes the expired code. Patch rows do not move the window.

4. **The check is `make check-compat-markers`.** The checker lives in `scripts/compatmarkers` and runs in `test-unit-checked` of `make test` and in GitHub's `checks` job. It scans the git-tracked Go and shell files under `cmd/`, `internal/`, `pkg/` and `scripts/`, and checks that:
   - every comment starting with `compat:` follows the format of decision 2. A malformed one (such as `compat: until 26.12`, `compat: until v26.012` or `compat: permanent`) fails rather than being treated as absent;
   - the release line in the marker has been published in the version list;
   - the marker has not expired (decision 3);
   - every item of the known-site list `scripts/compat-sites.txt` (one file path and one declaration name per line) exists and carries a valid marker. A listed declaration that no longer exists also fails: when the compatibility code is removed, its line in the list is removed too. New compatibility code adds a line to the list in the same PR, and review checks this as one of the "constraints not visible in the code".
   - `-preview vYY.M` additionally lists the markers that will expire once that release line is published. It does not change the result, and is used to remove the code ahead of the release.

   A failure states the file, the line, the marker text and the reason (malformed, line not published, or expired, with the current window). The "older-version compatibility" column of the weekly `scripts/codehealth` report keeps listing comments that look like compatibility code, to catch sites missing from the list; it is not a gate.

5. **Persisted old data is handled by migrations, not by open-ended read compatibility.** Code that reads data written by an older release (such as node rows whose `Token` column holds `legacy-<uuid>`) carries a marker as well. When the marker expires, the read path is removed together with a migration that converts the remaining data to the current form. Where it cannot be converted, the migration handles it by a product rule (for example, requiring those nodes to re-join) and states why. The migrations themselves (`internal/server/store/migration_*.go` and the old entities they use) carry no markers and are dealt with by compressing the migration baseline (GWKS-456).

6. **ADR 0067 is revised.** In the Trade-offs of ADR 0067, the item on older agents ("This is the lasting boundary of a mixed-version fleet, not an intermediate state of the migration") becomes: mixed-version fleets are lasting, but the read compatibility for older agents covers only agents inside the support window; it carries markers under this ADR and is removed when it expires. Agents inside the window are still all folded at the server's read boundary, and nothing downstream sees the old forms; that does not change.

## What This ADR Does Not Do

- It adds no enforced minimum agent or server version check and does not refuse peers outside the window. Whether to add one is left to a later decision.
- It does not handle the compatibility for the control-plane cluster's old schema (`internal/server/store/legacy_expanded_compatibility.go`, `legacy_joined_runtime_dqlite.go`, `OpenLegacyExpandedRuntime`). Those are reviewed together with the package boundary of the HA engine, by the HA engine's owner.
- It does not handle the database migrations or the old entities they use (GWKS-456).
- It does not identify compatibility code by scanning for keywords: the gate recognizes only explicit markers and the list.
- The console UI is compiled into the server binary, has no peer across versions, and is out of scope.

## Trade-offs

- **By release line or by date**: users install and upgrade by release line, and peers report their versions by line. With a date ("keep for six months"), a form backported in patch releases appears on several dates and the deadline is unclear. By line, the window moves only when a new line appears.
- **The marker names "the newest line that still relies on it", not "the line that may remove it"**: the latter is a line not yet cut, whose name depends on the month it will be cut in, unknown when the code is written. The former is always a published release, and the check can confirm that it exists.
- **A list plus markers, not a keyword scan**: scanning production code for words like `legacy`, `older agent` or `predates` finds about 300 lines today, many of them migrations or wording unrelated to versions; as a gate it would only push people to reword. Explicit markers make the deadline of every site readable and searchable, and the list prevents a marker from being deleted quietly while the code stays. The cost is one extra line in the list for new compatibility code; a missing one is caught by review and the codehealth report.
- **Expiry fails on the release-notes PR**: expired code can block the preparation of a new release line. That is intended: the moment the window moves is the time to remove it, without recording a separate debt. `-preview` shows what must go before the release.
- **N-2 also covers the permanent items of ADR 0067**: recognizing older agents' failures by message prefix (`legacyPortRefusalPrefix`, `storageFilesLegacyPrefix`) is the most fragile kind of compatibility, and bringing it into the window is better than keeping it forever. The cost: when an agent outside the window reports those failures, the server can no longer recognize them as structured codes, and only the English text remains.

## Verification

The checker's tests come first, each with a fixture directory:

- A listed declaration without a marker fails, naming the path and the declaration.
- An expired marker: with release lines `v26.12.x` and `v27.1.x` in the version list, `until v26.11` fails and `until v26.12` passes. Adding only patch rows does not move the window.
- Malformed markers: `until 26.12`, `until v26.012` and `permanent` all fail.
- An unpublished line: `until v27.2` fails when the version list has no such line.
- Valid markers: both Go `//` and shell `#` pass, and an item in a constant group is located.
- A listed declaration that no longer exists fails.
- `-preview v27.2` lists the `until v26.12` markers without changing the exit status.
- The version list is parsed from the real table in `docs/releases/README.md`: links, dates and the type column do not affect the result, and months have no leading zero.

The check is merged only after it passes on master with every known site marked and none expired.

## Consequences

- Every compatibility site has a definite removal time: when `docs/releases/README.md` gets a new release line, the check lists the expired sites, and they are removed in the same round.
- The implementing PR gives a verdict for every item in sections A, B and C of GWKS-458: add a marker (naming the newest release line that relies on it), or remove the code now when only builds older than `v26.11.0` rely on it. Section D (the control-plane cluster's old schema) is listed for the HA engine's owner, and section E (migrations) belongs to GWKS-456.
- The same PR updates [Upgrade and compatibility](../how-to/upgrade-and-compatibility.md) to state the support window and the stepwise upgrade across it. It adds a step to the release process in [Release and embedded assets](../dev/release.md): before the release notes are merged, use `-preview` to remove the compatibility code that is about to expire. It also adds a line to the code rules in `CLAUDE.md`: compatibility code carries a `compat: until` marker and is listed in `scripts/compat-sites.txt`. That line is a new rule.
- The older-agent item in the Trade-offs of ADR 0067 is revised as in decision 6; this PR adds the revision note to ADR 0067 as well.

<!-- translation-source-sha256: 64c07c1281ca454b8c385559de6b5681ef84c8ccbe2bcd27a1d638b42f8628f0 # ADR 0122: Compatibility Code Is Kept for an N-2 Support Window, Each Site Carries a `compat: until` Marker, and a Check Enforces It -->
<!-- translation-source-sha256: 9719dad6e22e464598af08e5f6ca1dd9d3a7e6395dd19ca1f1965c8e770386a0 ## Background -->
<!-- translation-source-sha256: 02a790294350e51a1b258d31062642619187c28ab96f2dbc8a0e1f044852fed4 ## Decision -->
<!-- translation-source-sha256: 210484511d36f2ea03a07a1b425851e05fffde272dc6a8e9dfd1d5d4d6387187 ## What This ADR Does Not Do -->
<!-- translation-source-sha256: 660ea677dfb761f3bb06fd28c9cc8c392f1378b35e6dd7268178543d403ca994 ## Trade-offs -->
<!-- translation-source-sha256: 270a8ea6c8cec2952912160571d632e8c5824b18274398caf172b5c8ded444fb ## Verification -->
<!-- translation-source-sha256: de7c235bf96734ff83c71023e609ec96f8df949bdc6122c1c4c1e603f289917c ## Consequences -->
