# ADR 0126: Businesses Answered by the Control Plane Alone Get No Separate High-Availability Guarantee Under Agent Network Events; Routes Among Them That Go Through an Agent Session Are Guaranteed by the Agent-Path Businesses, Guarded by a Route Classification

Date: 2026-12-05 · Status: proposed (the boundary of high-availability verification for the three-member control-plane cluster; awaiting confirmation by the product owner)

## Background

High-availability verification of the three-member control-plane cluster gives an expectation and a check for every "business × cluster event" cell. Two kinds of events act only on the agent side:

- **Network cut between the leader and agents**: members keep reaching each other; agent connections that landed on the leader and connections the server dials out are cut.
- **Agent host network flap**: the host an agent runs on loses its network for 2 s, 10 s or 40 s and then gets it back.

What these events change is agent sessions: a session ends, lands on another member through the entry point, registers again, the node shows offline for a while, and operations sent to that node in the meantime fail. The expectations for agent onboarding, session keeping and relay switching, the data lane, server dial, node online state, deployment and instance operations, model and image distribution, the terminal and log following are all written in these events' cells ([ADR 0024](0024-data-lane-no-ctrl-fallback.md), [ADR 0074](0074-node-connection-state-from-sessions.md), [ADR 0110](0110-session-migration.md)).

Another set of businesses answers using only the replicated database and the member's own memory, without going through any agent session:

- the `/v1/models` model list, and gateway-side authentication of API keys and platform tokens;
- sign-in, sessions, single sign-on and passwords;
- singleton settings writes, and configuration written into the member's local `server.yaml`;
- reads and writes of the resource catalogue (models, images, templates, networks, priorities, pull rules, storage configuration);
- rotation of API keys, platform tokens and SSH keys;
- writes of material replicated between members (model logos, imported datasets and tokenizers, templates, server upgrade packages);
- plugin management, server self-upgrade and restart, the experience environment;
- console reads (dashboard, events, notices, manifest) and diagnostics bundles;
- Kubernetes and Slurm onboarding and reporting;
- the AI assistant, MCP, memory estimation and model fit;
- the enterprise edition's licence checks and lockout, licence request codes, import and node licensing.

The verification table has 38 cells where these businesses meet the two kinds of events above, and all of them are still "unknown". They have no failure mode of their own: the events do not touch their paths, so their behaviour during an event is their behaviour without one, which the "no event" column and the member and storage event cells already cover. Proving that cell by cell would mean adding load for all 19 businesses to every agent network event and spending another round on real hosts, only to reach the single conclusion "same as with no event".

The premise "does not go through an agent session" does not hold for every route. Checking, route by route, these businesses' 195 routes on the management API plus `/v1/models` and gateway authentication (the handler and the helpers and services it calls, at least two levels deep) gave:

- **No session at all**: the model list and gateway authentication, sign-in and passwords, local configuration, key and token rotation, plugins, the experience environment, memory estimation. The enterprise licence code does not call agent sessions.
- **Read session state only for display**: the online-node count on the server upgrade page (`GET /api/v1/updates`, `POST /api/v1/updates/prefetch`), the dashboard (`GET /api/v1/dashboard/summary`, `GET /api/v1/dashboard/attention`), and the node online, capability and copy-progress fields that many resource-catalogue reads and a few writes return. They answer as usual; only the displayed values follow node state.
- **Call a session**:
  - Kubernetes and Slurm: `DELETE /api/v1/slurm/clusters/{uuid}` (kicks the nodes deleted with the entry), `PUT /api/v1/kube/clusters/{uuid}` and `PUT /api/v1/kube/clusters/{uuid}/pools` (push settings to nodes and call nodes);
  - settings: `PUT /api/v1/settings/{key}`, which pushes one sync to every online node, only for `orphan_cleanup`;
  - the resource catalogue: `DELETE /api/v1/images/{id}/nodes/{uuid}`, `DELETE /api/v1/models/{id}` and `POST /api/v1/models/batch-delete` (push to nodes when releasing deployment directories), `DELETE /api/v1/models/{id}/nodes/{uuid}`, `DELETE /api/v1/models/{id}/storages/{storage_id}`, `DELETE /api/v1/nodes/{uuid}`, `POST /api/v1/nodes/{uuid}/token/regenerate`, `PATCH /api/v1/nodes/{uuid}/accelerator`, `PATCH /api/v1/nodes/{uuid}/runtime`, `PUT /api/v1/nodes/{uuid}/labels`, `POST /api/v1/models/local`, `POST /api/v1/models/local/preview`, `POST /api/v1/models/{id}/register-path`;
  - material writes: `POST /api/v1/images/import` when it carries `runtime_image`;
  - diagnostics bundles: `POST /api/v1/diagnostics/bundles`, in the background collection after the response;
  - the AI assistant and MCP: `POST /api/v1/ai/ask`, `POST /api/v1/mcp`; the assistant's tools re-enter the router in process and the model decides which routes to read, including reads that call nodes and connection diagnostics.

So the boundary can be drawn neither by whole business rows nor by file or package: most session reads sit in shared helpers (the node connection view, list row reading, presence summaries, node sync); several dependencies that wrap the hub are not on the list of session fields (diagnostics, the AI assistant, the agent upgrade fleet view, the list snapshot, monitoring); the AI assistant and MCP re-enter the whole router; and some files hold routes of both kinds.

## Decision

1. **These "business × event" combinations are outside the high-availability guarantee and are marked not applicable in the verification table.** The scope is the 38 cells where the businesses listed above meet the two kinds of events "network cut between the leader and agents" and "agent host network flap". The reason: the events change nothing these businesses answer from (the replicated database, member memory, external services), so they behave during an event as without one; that is guarded by the classification in decision 3, not proved by load during every event. This does not mean these businesses may fail during such events: their expectations in the "no event" column and under member, storage and upgrade events are unchanged and apply during these events too.
2. **Routes among them that go through an agent session are guaranteed by the agent-path businesses.** How a "call a session" route from the background behaves during these two kinds of events is set by the row of the node or resource it acts on: the same as the cells for calls to and operations on a node that is not online, model and image distribution, and diagnostics (a call to an offline node fails with a code and works again once the node is back; pushes are made up from desired state when the node registers again). The AI assistant's and MCP's tool calls follow the row of the route they call. "Read session state only for display" routes answer as usual; the displayed online, capability and progress values change as the node online-state row expects (that row holds the bound on declaring a node offline), with no separate expectation.
3. **Every route is classified, and a static reachability check guards the class.**
   - Next to the full route inventory in `internal/server/api`, add a classification table that puts each route in one of three classes: `control_plane` (neither reads nor calls an agent session), `session_display` (reads session state only for display), `session` (calls a session). Every new route must be classified, and the test fails when the table and the route inventory disagree.
   - Session dependencies are given in two groups, maintained next to the `Deps` fields; the unit is a field, or one method on a field (for example the fleet view `AgentUpgrades.Service.Fleet` on the agent upgrade service, whose other methods read no session):
     - the read group: `Online`, `NodeCaps`, `NodeRuntime`, `Preparation`, `WakeHeld`, `RecentRejects`, `Lists`, `Monitor`, `AgentUpgrades.Service.Fleet`;
     - the call group: `KickNode`, `NodeSync`, `CallNode`, `ModelTransfers`, `PeerSync`, `ImageFetch`, `InspectImage`, `ImageExists`, `ServerDialAgent`, `NodeStreams`, `OpenTerminal`, `Terminal`, `ProxyV1`, `PlaygroundV1`, `Recovery`, `NodeDoctor`, `NodePrecheck`, `NodeInstaller`, `Diagnostics`, `AI`.
     When a field's methods both read and call (for example `Preparation`, `NodeRuntime`), its methods are split between the two groups. Every new dependency that wraps the hub must join one of the groups.
   - The check starts from each route's handler method and follows the call graph (including same-package helpers, method values and closures) looking for references to a field or method on the lists: a `control_plane` route may reach none of them; a `session_display` route may reach only the read group. Reaching one fails and prints the path. The check counts references, not calls: a constructor that puts a session field into a service counts as reaching it; a handler that uses only the service's other methods gets a constructor split out without the session field, or is reclassified as `session` with the reason written down. There is no exception list.
   - `/v1/models` and gateway authentication live in `internal/server/proxy`, not in `internal/server/api`: the same check also starts from `ModelsHandler` and the key authentication function; there is no `Deps` there, so reaching any function or method of `internal/server/hub` fails (the route table stores the hub's tunnel objects, but listing names does not use them).
   - The enterprise licence routes are not in this repository and are registered through the extension. Their classification and check are done by the enterprise repository under the same rule; until then, the 4 cells of the licence check and licence request rows rest only on this audit.
   - The check loads these two packages and builds the call graph with `golang.org/x/tools` (already in `go.mod`), lives in `scripts/` and runs from `make check-architecture`, not in the default `go test ./...`; whether the classification table and the route inventory match one to one is checked by an ordinary test in `internal/server/api`.
4. **The scope follows the classification, not a list of businesses.** When a `control_plane` route later starts to use a session, it is either reclassified as `session` and guaranteed by the agent-path businesses under decision 2, or its session dependency is removed; it cannot silently break the premise of decision 1. When a business row has so many `session` routes that decision 1 no longer holds (for example batches, which run per node), that row's cells for these two kinds of events return to verification. Batches are exactly such a row, which is why they are not among the 38 cells.

## Alternatives Not Adopted

- **Add load for these businesses to every agent network event and verify each cell on real hosts.** Every event gains 19 kinds of load, for nothing more than "same as with no event". More importantly it does not guard later changes: a real-host scenario will not notice when a route starts to call a session.
- **Draw the boundary by package or file (for example "these files do not reference session fields").** The audit already showed that most session reads sit in shared helpers, so a handler whose file references no session field still reaches one; several dependencies that wrap the hub are not on the list of session fields; and one file holds routes of both kinds. Such a rule both misses real reaches and flags false ones.
- **A router test whose session dependencies panic when called.** It covers only the branches the test requests take. Conditional branches (pushing only for `orphan_cleanup`, calling a node only with `runtime_image`, the background collection after the response, the tools the assistant chooses through the model) each need their own input, and every one missed is a path missed. Static reachability counts every path and errs on the side of reporting.
- **Mark whole business rows as "not through agents" without listing the exception routes.** That contradicts the audit, and readers would take it that deleting a node or labelling a node also succeeds as usual while agents are cut off.

## Trade-offs

- Static reachability over-reports: calls through interfaces or function values count every possible implementation. When it over-reports, the code is changed to make the path clear (a constructor split out without the session field) or the route is reclassified as `session`; nothing is let through by a list. The cost is refactoring a few handlers.
- `session_display` accepts that displayed values such as online state, capabilities and progress change during an event; that is the node-state expectation and is not counted as a failure of these businesses.
- Requests from a client host itself (for example the reporting script on a Slurm host) cannot reach the server while that host's network is down. That is the client's network, outside the guarantee of every row; the client handles it with its own retries.
- Decision 1 excludes only the two kinds of agent-side events. Expectations for these businesses under member stops, network cuts between members, storage stalls, loss of majority, upgrade windows and other events are unchanged and still need verification.

## Cost (at 1000 Nodes / 3000 Instances)

No new runtime path, state or persisted fact. The check runs only in builds and CI; its cost depends on the number of routes and the size of the call graph, not on the number of nodes and instances. High-availability verification sheds the real-host load of 38 cells.

## Verification

- The classification table covers every entry of the full route inventory, with only the three class values; adding a route without classifying it fails the test.
- The initial classification of existing routes follows the audit in the background: routes that call a session are `session`, routes that read session state only for display are `session_display`, the rest are `control_plane`; routes outside the background's businesses are classified one by one the same way.
- Running the check on the current code agrees with the audit in the background: every `control_plane` and `session_display` route passes; reclassifying a `session` route (for example `PUT /api/v1/nodes/{uuid}/labels`) as `control_plane` fails the check and prints the path through the node-sync helper; making a `control_plane` handler call `Online` through a helper, or call a newly added dependency that wraps the hub, fails the check.
- Tests of the check itself: a fixture package with four ways to reach a session field (through a same-package helper, a method value, a closure and a service constructor), each asserted to be found; handlers that reach none are not reported.

## Consequences

- The verification table marks these 38 cells not applicable, each noting "see ADR 0126"; real-host scenarios for agent network events add load only for the agent-path businesses.
- Every new route takes one more step: classification; every new dependency that wraps the hub joins the session dependency list.
- The expectations for the background's "call a session" routes during these two kinds of events belong to the node, deployment, model and image, and diagnostics rows; those rows' cells remain in verification.

<!-- translation-source-sha256: 921c22de4faf437b0ab3880324f4021910f38fb416229f5de71d2bed5ba036ca # ADR 0126: Businesses Answered by the Control Plane Alone Get No Separate High-Availability Guarantee Under Agent Network Events; Routes Among Them That Go Through an Agent Session Are Guaranteed by the Agent-Path Businesses, Guarded by a Route Classification -->
<!-- translation-source-sha256: f17460dec6b9cd9f4a1f12f026d2d2ac53b1b02c18be967ce85a7ceac66721e1 ## Background -->
<!-- translation-source-sha256: 0f209e97c90b0da200fa75c8947528ab8a92b8a9d3bac19f232dcfe3f3409951 ## Decision -->
<!-- translation-source-sha256: 5811bc9213ec17bfe590268535a40724e303460178178a9bbdf45bb0f8229b42 ## Alternatives Not Adopted -->
<!-- translation-source-sha256: 5d6e244cd19c6a9a6541968f13aab2eed646c1039def2d7996f210ad04c7d7bd ## Trade-offs -->
<!-- translation-source-sha256: f026190af48059e190685580b43f67256a6a533544cb64901c3c9cd64f75b7a1 ## Cost (at 1000 Nodes / 3000 Instances) -->
<!-- translation-source-sha256: a931631ebf15f74b080db91d035078f33a07395a50b430464ef1b487956a764d ## Verification -->
<!-- translation-source-sha256: 137d5645f4bd9552d291dc5d485dbda981c331efc076fce5e331117338c9ef60 ## Consequences -->
