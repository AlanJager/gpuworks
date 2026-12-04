# ADR 0122: Compatibility Code Is Kept for an N-2 Support Window, Each Site Carries a `compat: until` Marker, and a Check Enforces It

Date: 2026-12-04 · Status: Proposed (GWKS-458; on 2026-12-04 the product owner decided an N-2 support window with markers enforced by a check; revises the "lasting boundary" item on older-agent compatibility in the Trade-offs of [ADR 0067](0067-runtime-outcomes-as-codes.md))

## Background

The code keeps a set of compatibility paths for older agents, older servers and older install layouts. On the server, they read lower-case check codes from older agents and recognize failures by message prefix (`internal/proto/check_compat.go`, `internal/server/store/instance_runtime_failure.go`, `internal/server/hub/rpc_remote_error.go`). On the agent, they read old fields sent by older servers (`internal/agent/app/storagepath.go`, `internal/agent/engine/port_identity.go`). The rest handle units written before `server.yaml`, agent installs without a configuration file, the older installer's shared application root, and node tokens registered only as a hash. Their comments say why they exist, but most do not say when they can be removed. A few state a condition ("once servers that predate Path/RelPath are no longer supported"), but the condition maps to no version. [ADR 0067](0067-runtime-outcomes-as-codes.md) made the read compatibility for older agents "the lasting boundary of a mixed-version fleet".

[Upgrade and compatibility](../how-to/upgrade-and-compatibility.md#版本不一致时会怎样) states that there is no enforced minimum release between server and agent. Without a support window, no compatibility path can ever be removed, and they only accumulate.

Since `v26.11.0`, releases use calendar versions ([Release and embedded assets](../dev/release.md#版本号)). The tag is `vYY.M.PATCH` and `YY.M` is the release line. Each line gets a branch `release/YY.M`, cut from a chosen master commit. Patch releases only fix defects; fixes land on master first and are then backported to the release branch. Release notes are likewise merged into master first and then backported to the release branch. Tags are made on the release branch, and builds of both the release branch and the tags run the gates. Nothing in the repository records "this line has been cut" at cut time. The version list in `docs/releases/README.md` only gets the line's row when the release notes are merged, which can be days after the cut (`release/26.12` was cut on 11-24, and its notes reached master on 11-26). CI checkouts do not necessarily include branches and tags.

## Decision

1. **Release lines are registered in `scripts/release-lines.txt`, at cut time.** The file holds one release line `vYY.M` per line (`YY` has two digits, `M` is 1 to 12 without a leading zero, as in the tags), and is append-only. Before `release/YY.M` is cut, a PR on master adds `vYY.M` to this file. The release branch is cut from a commit that contains that line. If the chosen commit is older, that commit is cherry-picked onto the release branch as its first commit. When a new release is built, `scripts/package_release.sh` checks before building that the tag's release line is registered, the same way it checks the release notes. "Newest" is decided by version, not by line order in the file.

2. **The support window is N-2 release lines, with the newest registered line as N.** Let L be the newest release line in the file. The window is L and the two lines older than it; the oldest of them is called W (with fewer than three registered lines, W is the oldest one). Master and release branches use the same rule:
   - On `release/L` and its tags, the code is L itself, and it supports L-1 and L-2: exactly N-2.
   - On master, the newest registered L has already been cut, and master's code ships in the line after L. The window is still computed from L, so between two cuts master supports one extra line. When the next cut registers a new line, the window moves and the extra line expires (decision 4), so the line being cut supports exactly N-2.
   - No newer line is ever registered on a release branch, so the window there never moves, and patch releases never fail because of progress on master.

   A "peer" is any of:
   - the program on the other side: a new server with an older agent, or a new agent with an older server;
   - an install layout or configuration written by some release: unit files, the agent's install directory and configuration, the installer's directory layout;
   - the starting point of an upgrade: an upgrade must start from a release inside the window, and an older install first upgrades to a release inside the window, then to the target.

   Builds older than the first release, `v26.11.0`, are outside every window. Peers outside the window are no longer supported, but the server does not refuse them for that reason: this ADR adds no enforced minimum version check.

3. **Every compatibility site carries one marker: `compat: until vYY.M`.** The marker is written in a comment (`//` or `#`) in the form `compat: until v<YY>.<M>`. It may be followed by a note saying which peers rely on it, for example `// compat: until v26.12 agents that send lower_snake health codes`.
   - `vYY.M` is **the newest release line that still relies on this code**, and it must be registered (decision 1). Peers on that line or older need the code; newer peers already use the current form. A PR on master that changes a form names the newest registered line: that line has been cut and uses the old form. When the change is backported to the release branch, it carries the same marker. Earlier patch releases of that line still use the old form, so by line, the newest line relying on it is still that line. A form that only ever existed on master and was never cut needs no compatibility.
   - The marker goes in the doc comment directly above the declaration that holds the compatibility code: a function, method, type, variable or constant, or one item of a constant or variable group. Compatibility code inside a function body is either extracted into a named declaration, or the marker goes on the enclosing function with a note naming the branch. The code a marker covers is one unit and is removed as one.
   - There is no "permanent" form. Something that must stay forever is not compatibility code: either it is the current protocol, or it is persisted data, which a migration converts (decision 6).

4. **A marker `until vR` expires when R is older than W, and expired code is removed in the PR that registers a new line.** The window moves only when a line is added to `scripts/release-lines.txt`, which happens only in the PR on master just before a cut. At that point the check fails for every marker that has just expired. That PR, or an earlier one, removes the expired code, so the branch being cut no longer contains it. Release-notes PRs and patch releases do not move the window.

5. **The check is `make check-compat-markers`.** The checker lives in `scripts/compatmarkers`. It runs in `test-unit-checked` of `make test` and in GitHub's `checks` job, and so also in the builds of release branches and tags. It scans every git-tracked Go and shell file in the repository, except fixtures under `testdata/`. That includes the install script `scripts/get.sh` and shell scripts in other directories. A unit template embedded in Go code is marked on the Go declaration that holds it. The checker verifies that:
   - every comment starting with `compat:` follows the format of decision 3. A malformed one (such as `compat: until 26.12`, `compat: until v26.012` or `compat: permanent`) fails rather than being treated as absent;
   - the release line in the marker is registered;
   - the marker has not expired (decision 4);
   - every line of `scripts/release-lines.txt` is well formed, with no duplicates;
   - every item of the known-site list `scripts/compat-sites.txt` (one file path and one declaration name per line) exists and carries a valid marker. A listed declaration that no longer exists also fails: when the compatibility code is removed, its line in the list is removed too. New compatibility code adds a line to the list in the same PR, and review checks this as one of the "constraints not visible in the code".
   - compared with the merge base against `origin/master`, the same way `scripts/check_architecture.sh` compares `scripts/arch-constraints.txt`: a line removed from `scripts/compat-sites.txt` must correspond to a declaration that no longer exists, and `scripts/release-lines.txt` may only grow. Without a base (a shallow clone, or no `origin/master`) this item is skipped and says so. Removing a list line for a declaration that still exists is treated like loosening `arch-constraints.txt` and reviewed separately as a change to a check.
   - `-preview vYY.M` additionally lists the markers that will expire once that line is registered. It does not change the result, and is used before the registering PR to remove the code ahead of time.

   A failure states the file, the line, the marker text and the reason: malformed, line not registered, expired (with the current window), or a list line removed while its declaration remains. The "older-version compatibility" column of the weekly `scripts/codehealth` report keeps listing comments that look like compatibility code, to catch sites missing from the list; it is not a gate.

6. **Persisted old data is handled by migrations, not by open-ended read compatibility.** Code that reads data written by an older release (such as node rows whose `Token` column holds `legacy-<uuid>`) carries a marker as well. When the marker expires, the read path is removed together with a migration that converts the remaining data to the current form. Where it cannot be converted, the migration handles it by a product rule (for example, requiring those nodes to re-join) and states why. The migrations themselves (`internal/server/store/migration_*.go` and the old entities they use) carry no markers and are dealt with by compressing the migration baseline (GWKS-456).

7. **ADR 0067 is revised.** In the Trade-offs of ADR 0067, the item on older agents ("This is the lasting boundary of a mixed-version fleet, not an intermediate state of the migration") becomes: mixed-version fleets are lasting, but the read compatibility for older agents covers only agents inside the support window; it carries markers under this ADR and is removed when it expires. Agents inside the window are still all folded at the server's read boundary, and nothing downstream sees the old forms; that does not change.

## What This ADR Does Not Do

- It adds no enforced minimum agent or server version check and does not refuse peers outside the window. Whether to add one is left to a later decision.
- It does not handle the compatibility for the control-plane cluster's old schema (`internal/server/store/legacy_expanded_compatibility.go`, `legacy_joined_runtime_dqlite.go`, `OpenLegacyExpandedRuntime`). Those are reviewed together with the package boundary of the HA engine, by the HA engine's owner.
- It does not handle the database migrations or the old entities they use (GWKS-456).
- It does not identify compatibility code by scanning for keywords: the gate recognizes only explicit markers and the list.
- The console UI is compiled into the server binary, has no peer across versions, and is out of scope.

## Trade-offs

- **By release line or by date**: users install and upgrade by release line, and peers report their versions by line. With a date ("keep for six months"), a form backported in patch releases appears on several dates and the deadline is unclear. By line, the window moves only when a new line is cut.
- **Registering at cut time, rather than reading the version list of the release notes or git branches and tags**: the version list only gets a new line when its notes are merged. For those few days, a PR on master that changes a form cannot write its marker. Once the notes are backported, the window computed on the release branch is one line short of what it must support. Git branches and tags are not always present in CI's shallow checkouts, and the same code would compute different results on master and on a release branch. The registry travels with the code, so master and release branches apply one rule and each gets its correct window, without knowing which branch it is on. It is a new recorded fact, but it records "which lines have been cut", which the repository otherwise has no reliable source for.
- **Master supports one extra line between cuts**: with the newest registered line as N, code on master keeps compatibility for one extra line until the next cut. In exchange, the window moves only at one predictable moment, and the line being cut supports exactly N-2. The extra code is removed at the next registration and never enters a new release line.
- **The marker names "the newest line that still relies on it", not "the line that may remove it"**: the latter is a line not yet cut, whose name depends on the month it will be cut in, unknown when the code is written. The former is always a registered line, and the check can confirm that it exists.
- **A list plus markers, not a keyword scan**: scanning production code for words like `legacy`, `older agent` or `predates` finds about 300 lines today, many of them migrations or wording unrelated to versions; as a gate it would only push people to reword. Explicit markers make the deadline of every site readable and searchable. The list and its comparison with the base prevent a marker or a list line from being deleted quietly while the code stays. The cost is one extra line in the list for new compatibility code; a missing one is caught by review and the codehealth report.
- **Expiry fails the registering PR**: expired code can block a cut. That is intended: the moment the window moves is the time to remove it, without recording a separate debt. `-preview` shows what must go before the cut.
- **N-2 also covers the permanent items of ADR 0067**: recognizing older agents' failures by message prefix (`legacyPortRefusalPrefix`, `storageFilesLegacyPrefix`) is the most fragile kind of compatibility, and bringing it into the window is better than keeping it forever. The cost: when an agent outside the window reports those failures, the server can no longer recognize them as structured codes, and only the English text remains.

## Verification

The checker's tests come first, each with a fixture directory:

- A listed declaration without a marker fails, naming the path and the declaration.
- Expiry: with `v26.11`, `v26.12` and `v27.1` registered, `until v26.11` passes; after `v27.2` is registered, `until v26.11` fails and `until v26.12` passes.
- Release branch: in the tree of `release/27.1` the newest registered line is `v27.1` (while master has registered `v27.2`), and `until v26.11` still passes.
- Between cut and notes: with `v27.1` registered but not yet in the version list, `until v27.1` passes.
- "Newest" by version: with `v26.12` written after `v27.1` in the file, the result is the same.
- Malformed markers: `until 26.12`, `until v26.012` and `permanent` all fail; duplicate or malformed lines in `release-lines.txt` fail too.
- An unregistered line: `until v27.2` fails when that line is not registered.
- Valid markers: both Go `//` and shell `#` pass, an item in a constant group is located, and shell scripts outside `scripts/` are scanned.
- A listed declaration that no longer exists fails.
- Base comparison: in a fixture with a temporary git repository, removing a list line while its declaration remains fails, and removing both the declaration and the list line passes. Removing or changing a line of `release-lines.txt` fails. Without a base, the comparison is skipped and says so.
- `-preview v27.2` lists the markers that would expire, without changing the exit status.
- Release build: `scripts/package_release.sh` fails before building when the tag's release line is not registered.

The check is merged only after it passes on master with every known site marked and none expired.

## Consequences

- Every compatibility site has a definite removal time: a new release line is registered before it is cut, the check lists the expired sites, and they are removed in the same round, never entering the new line.
- The implementing PR adds `scripts/release-lines.txt` with the lines already cut, `v26.11` and `v26.12`. It gives a verdict for every item in sections A, B and C of GWKS-458: add a marker (naming the newest release line that relies on it), or remove the code now when only builds older than `v26.11.0` rely on it. Section D (the control-plane cluster's old schema) is listed for the HA engine's owner, and section E (migrations) belongs to GWKS-456.
- The same PR updates three documents:
  - [Upgrade and compatibility](../how-to/upgrade-and-compatibility.md): the support window, the stepwise upgrade across it, and what a peer outside the window sees once compatibility is removed (for example, failures shown only as English text without a structured code, or an operation refused).
  - [Release and embedded assets](../dev/release.md): a new step in the release process. Before a cut, use `-preview` to remove the compatibility code that is about to expire, then merge the PR that registers the new line, and cut the branch from a commit that contains it.
  - `CLAUDE.md`: a new code rule. Compatibility code carries a `compat: until` marker and is listed in `scripts/compat-sites.txt`, and removing a list line is treated like loosening a budget.

  That rule and the registry check in `package_release.sh` are both new rules.
- The older-agent item in the Trade-offs of ADR 0067 is revised as in decision 7; this PR adds the revision note to ADR 0067 as well.

<!-- translation-source-sha256: 64c07c1281ca454b8c385559de6b5681ef84c8ccbe2bcd27a1d638b42f8628f0 # ADR 0122: Compatibility Code Is Kept for an N-2 Support Window, Each Site Carries a `compat: until` Marker, and a Check Enforces It -->
<!-- translation-source-sha256: fcf8a9e2260dcb59e819dfea052bf2606d5e9dc5db2e994d092d983b8257c4cf ## Background -->
<!-- translation-source-sha256: 3a5b3624cfbaae05dbd2994d3978159c220adba55a0e6a57ec6609af6865594c ## Decision -->
<!-- translation-source-sha256: 210484511d36f2ea03a07a1b425851e05fffde272dc6a8e9dfd1d5d4d6387187 ## What This ADR Does Not Do -->
<!-- translation-source-sha256: b6e6e4f300937037038bb0db5b4cf8446c2b6100c716097f0feab89bce3295c9 ## Trade-offs -->
<!-- translation-source-sha256: f2f518d1fdb65842e572eda2961d9f3b0eb3e69f31337892b35ed7b418eef5b0 ## Verification -->
<!-- translation-source-sha256: 83585759242f4753b762b4c00a528cac143c6dc6e3a6f3a35eb28874428af149 ## Consequences -->
