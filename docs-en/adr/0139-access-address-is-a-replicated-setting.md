# ADR 0139: The Access Address Is a Replicated Platform Setting, Saved Only After It Passes a Check; Agents and the Console Converge on It; Entry Health Checks Read Three Kinds of readyz Answer

Date: 2026-12-09 · Status: Proposed (product decisions made 2026-12-09: all eight questions taken as recommended, see "Product decisions"). Amends [ADR 0025](0025-server-holds-no-external-address.md) decisions 1 and 2 and the second item of its "Consequences", and [ADR 0051](0051-agent-launch-configuration-file.md) decision 2; adds to [ADR 0109](0109-member-serving-state.md) decisions 10, 13 and 14. The cluster distribution's entry tooling (rendering and installing keepalived, the console expansion) is in the 2026-12-09 amendment of ADR 0046 of the cluster distribution.

## Background

The clients of a control-plane cluster (agents, the console, `/v1` inference callers) should reach it through one stable entry only: an existing highly available load balancer, or a keepalived VIP on the members ([Control-plane cluster behaviour and limits](../explanation/control-plane-cluster.md)). A member address is not a supported entry. Today the product has no "access address" fact:

- **Nothing stores it.** [ADR 0025](0025-server-holds-no-external-address.md) removed the settings page's "Access entry" and ruled that the server neither stores nor infers its own external address; whoever obtains the address supplies it. What it removed were four implicit sources and inferences that overrode one another (request `Host`, `public_url`, the outbound interface fallback). The cluster distribution's console expansion has an optional "Access address after expansion" that only checks reachability: it requests the address's `/healthz` and counts any 200 as "reachable", stores nothing and changes no agent, so another service's `/healthz` is also taken for this platform.
- **An agent knows only the address written at install.** `SERVER` in `gpuworks-agent.conf` is written once by `gpuworks-agent configure`, the only writer ([ADR 0051](0051-agent-launch-configuration-file.md) decision 2). The node `server_url` the server records serves display, SSH recovery and the reinstall command; changing it changes nothing on the node. The agent reports the address it dialed in its hello, and the server only offers it in the node details for an administrator to adopt, never adopting it itself: anyone holding the node's token could report any address. The second item of ADR 0025's "Consequences" says installed nodes do not follow a changed entry.
- **The console prefills with the browser address.** Adding a node, cloud-instance install, the gateway address on the API keys page and deployment examples all use `window.location.origin` (ADR 0025 decision 2). An administrator who opens the console through member 1's address gets install commands and gateway examples that point at member 1.
- **After a single server grows to three members the entry is still member 1** (ADR 0044 decision 11 of the cluster distribution): the data has three copies, but agents and the console cannot connect while member 1 is down, and agents enrolled before the expansion can only be reinstalled one by one or have their configuration file edited by hand.

Also, in a cluster upgrade with migrations, [ADR 0109](0109-member-serving-state.md) decision 13 has every member answer 503 `CLUSTER_UPGRADE_IN_PROGRESS` from the moment business stops until it reopens, and readyz answers 503 too. An entry built like the reference, which accepts only a readyz 200, drops every member during that time: the reference HAProxy entry was measured at about 24 s with no usable backend, and clients got an uncoded disconnect (GWKS-987); a keepalived check that accepts only 200 likewise leaves the VIP with no member to go to.

On 2026-12-09 the user asked to make the access address a closed product loop: when the access address is set to a VIP, check that the VIP is really held by a ready member and leads back to this cluster; converge the external address of agents and the gateway on it (including existing agents); the database (9001), member sessions (9002) and join (9443) keep using member-address mutual TLS and never go through the VIP. The cluster tooling renders and installs keepalived (ADR 0046 of the cluster distribution).

## Decision

1. **The access address is a replicated platform setting, in the open-source core (product decision 1).** New setting key `access_address`; its value is a single named type `store.AccessAddress{URL string}` (an opaque snapshot read and written as a whole, its type named in the key constant's comment; it stores nothing derivable). Without the key the address is "not set" and behaviour is as today.
   - It is a cluster-wide fact that every member must see the same, so under the rule of [ADR 0120](0120-member-local-data-in-a-cluster.md) it is not member-local: neither `server.yaml` nor the cluster distribution's `cluster.yaml` stores it (`cluster.yaml` is only an input of the cluster tooling).
   - `// Ownership: platform.` ([ADR 0094](0094-tenant-as-ownership-scope.md) decision 9): it describes the control plane itself and belongs to no tenant.
   - The URL format is that of a node `server_url` (`normalizeInstallServerURL`: `http` or `https`, a host, an optional reverse-proxy path prefix, no trailing `/`).
   - Check results, the holder and convergence progress are not stored: they are observations of now, computed on read (with a short cache, decision 7).
   - A single server can set it too: a single server behind a reverse proxy or a layer-4 load balancer, or one that moved to a new address, needs its agents to converge on the new address as well.
   - **Relation to ADR 0025 (amends its decision 1).** What 0025 removed were implicit sources and inferences overriding one another. Here there is one source, given explicitly by an administrator and checked by the server before saving to really lead back to this platform (decision 3); the server still infers no address, and without the setting nothing changes. Where the API takes a `server_url` (creating a node, SSH enrolment, cloud install) it remains required and the caller's value wins; the server never replaces a caller's value with the access address.

2. **Only administrators change it; an address that fails the check is not saved (product decision 2).** Routes `GET /api/v1/access-address`, `POST /api/v1/access-address/check` (check only, save nothing), `PUT /api/v1/access-address` (save only after the check passes), `DELETE /api/v1/access-address` (clear; agents keep their current address). All `JWT(admin)`; writes record audit events ([ADR 0104](0104-audit-events.md)); the new routes join the route inventory.
   - `PUT` checks again in the same request and does not trust a client's "already checked"; on failure it answers 409 with the per-item results (decision 3) and saves nothing.
   - When a saved address later goes bad (for example nobody holds the VIP any more), the settings page shows the failed check; the address is not cleared automatically.
   - The cluster tooling (install, expansion) writes it with the same `PUT` after building the entry, with the administrator credentials it already holds; there is no other write path.

3. **The check: the address reaches a ready member of this platform, and the answer is stable.** Run by the process handling the request (in a cluster, business requests are forwarded to the leader anyway), within 10 s in total:
   1. **Format**: invalid gives `ACCESS_ADDRESS_INVALID` (`field`, `reason`).
   2. **Resolution**: the host name is resolved on the checking process, giving a set of IPv4/IPv6 addresses; failure gives `ACCESS_ADDRESS_LOOKUP_FAILED` (`host`).
   3. **Not a member's own address**: in a cluster, if any resolved address equals a member's address in the membership, refuse with `ACCESS_ADDRESS_IS_MEMBER` (`member`): member 1 being down is exactly the case to avoid. A single server skips this item.
   4. **Entry proof**: request decision 4's `GET /api/v1/entry-proof?nonce=<random 128 bits>` three times through the address, each on a new connection, 0.5 s apart. TLS is verified as an agent's dial is (the same trust configuration). Refused, timed out, failed TLS, or an answer that is not a proof gives `ACCESS_ADDRESS_UNREACHABLE` (`reason`: `connect`, `timeout`, `tls`, `http`, with `status` for `http`). A proof that does not hold gives `ACCESS_ADDRESS_NOT_THIS_PLATFORM` (`reason`: `not_gpuworks`, `other_platform`, `proof_invalid`, `superseded_generation`).
   5. **The answering member is ready**: every answer's member reports itself ready and is an online voter in the membership; otherwise `ACCESS_ADDRESS_HOLDER_NOT_READY` (`member`, `refusal`, the latter being that member's current refusal code).
   6. **An address on the members has exactly one holder**: ask every member over the member channel "which of these addresses are configured on your interfaces" (decision 5). If any member holds one, it is a "VIP on the members": there must be exactly one holder (none gives `ACCESS_ADDRESS_VIP_NOT_HELD`; more than one gives `ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL` with `members`), and all three proofs must come from it (otherwise `ACCESS_ADDRESS_HOLDER_UNSTABLE` with `members`). If no member holds one, it is treated as an external entry (load balancer, domain name), and the three proofs may come from different ready members. If some member cannot be asked, the conclusion is "unknown" (`ACCESS_ADDRESS_CHECK_INCOMPLETE` with `members`), which is not a pass.
   - The result is a per-item list (each with `id`, `status` (only `proto.Check*`), code and parameters) sent by the server; the console only displays it ([ADR 0067](0067-runtime-outcomes-as-codes.md)). Every code gets its en/zh text and an error-code reference row in the same change.

4. **Entry proof endpoint `GET /api/v1/entry-proof`.** Answered by the process that receives it, not forwarded, no database read, no authentication, in the same path class as readyz (one more row in ADR 0109 decision 4's path table, the contract test driven by the same table), and answered while member business is closed.
   - The request carries `nonce` (16–64 hex characters, otherwise 400). The answer is 200, `Cache-Control: no-store`, with the body:
     - Cluster member: `{"kind":"member","member":<member key fingerprint>,"generation":<cluster generation>,"ready":<bool>,"refusal":<current refusal code or empty>,"certificate":<member certificate PEM>,"signature":<member private key's signature over "gpuworks-entry-proof\n" and nonce, member, generation, ready, refusal>}`. The checker verifies the chain and signature against this cluster's CA; a cluster identity in the certificate other than this cluster's is `other_platform`. `ready` and `refusal` come from the same judgement as readyz (`memberstate.Ready`), not a separate one.
     - `generation` is the cluster generation (ADR 0138, not merged yet; this ADR follows its field as merged): lower than the generation the checking process knows gives `superseded_generation`. A member started from an old data directory after a restore has the same cluster ID and a valid certificate, so the certificate alone cannot tell it apart. Until 0138 merges the field is absent and the check skips this item.
     - Single server: `{"kind":"single","ready":true,"proof":<HMAC>}`, keyed by 32 bytes generated at process start and held only in memory; the checker is the same process and verifies with the same key. If the address leads to another process the proof fails, giving `other_platform`.
   - The answer contains no readable configuration or names; the cluster identity is only in the certificate (member-to-member TLS already presents the same certificate). Rate-limited per source address (5 per second).
   - readyz carries no identity: its contract is "the response contains no configuration, identity or counts", and external probes call it every 2 seconds; the proof is called only when checking.

5. **Members report which entry addresses they hold.** One more member-to-member call on the member channel, `/_member/entry-addresses` (ADR 0109 decision 5: only admitted members may call it): the request is a set of IPs, the answer is those configured on the local interfaces (read with `net.InterfaceAddrs()`, no external command). Called on demand by the check and the status read only (decision 7's cache), never reported periodically.
   - The same fact lets the cluster distribution's "Management service" tab show the VIP holder, and gives the fixes of GWKS-980 and GWKS-855 a reliable input: when this member lost the entry address.

6. **Entry health checks read three kinds of readyz answer; the reference entries are configured from them (GWKS-987).** readyz itself does not change. The "Entry health check" section of `docs/explanation/control-plane-cluster.md` gains this table; the reference entries and the keepalived configuration the cluster tooling renders both follow it:

   | Kind | readyz answer | The entry should |
   |---|---|---|
   | Ready | 200, body `{"status":"ready"}` | Forward normally |
   | Answering | 503 with `X-Gpuworks-Refusal` (a refusal from the member's own gate, including `cluster_upgrade` in the upgrade window), and the code is not a persistent refusal that needs an operator (those for which `proto.RefusalPersists` is true, such as `member_revoked`, `identity_conflict`, and ADR 0138's `cluster_data_superseded`) | Still forward to it when no member is ready, so clients get a coded 503 with `Retry-After` |
   | Not answering | Connection refused, timeout (check timeout 2 s), any other status, a 503 without that header, or one carrying a persistent refusal | Do not forward |

   - Today every readyz 503 carries the header (`businessRefusals.mark` always writes it, an unknown code as `other`), and persistent refusals carry no `Retry-After` (`answerNotReady`), so the status code and header alone tell the three kinds apart.
   - "Answering" does not distinguish the other refusal codes: with no ready member, a minority member answering `no_known_leader` is better than one that cannot be reached, as the client gets a retryable answer instead of a reset. It comes into play only when no member is ready, so it never draws traffic away from ready members.
   - Reference HAProxy: two lines per member; the primary servers' check accepts only 200, the `backup` servers' check accepts "200, or a 503 with an `X-Gpuworks-Refusal` header that is not a persistent refusal". HAProxy uses the backups only when every primary is DOWN, so in the upgrade window clients get the member's `CLUSTER_UPGRADE_IN_PROGRESS` instead of a `<NOSRV>` disconnect. The exact `http-check expect` form is checked in L3 against the reference HAProxy version at implementation; if the reference version cannot match on a header, the documentation says it falls back to today's behaviour. GWKS-987 fixes its documentation and acceptance by this rule.
   - keepalived: the cluster tooling uses two check scripts giving three priority levels (the 2026-12-09 amendment of ADR 0046 of the cluster distribution).
   - The check interval, `fall`, `rise` and timeout remain those of ADR 0109 decisions 10 and 14 (`standard`: `interval 2`, `fall 2`, `rise 2`, `timeout 2`; `slow-storage` including its latency forms: `fall 3`, the rest the same).

7. **Read side and console prefill (amends ADR 0025 decision 2).**
   - `GET /api/v1/access-address` returns `{url, check, holder?, convergence}`: `check` is decision 3's per-item result (cached 5 s on the same process; read every 10 s while the page is open); `holder` is the holding member (for a VIP on the members); `convergence` is decision 8's count per state with up to 20 sample nodes per state. The convergence worker maintains the counts incrementally (adding and subtracting as node states change); reads never scan all nodes.
   - When the access address is set, the server sends `default_server_url` with the dictionary endpoint; every place the console prefills a server address with `window.location.origin` (adding a node, cloud install, the API keys page's gateway address, deployment examples, MCP, the Kubernetes and Slurm entry forms) prefills it instead, and the user can still change it. When it is not set the value is empty and the console behaves as today. The API still takes the address the caller passes (decision 1).
   - A new "Access address" card in console settings: the current address, the per-item check result, the holder, agent convergence (counts per state, expandable to nodes and codes), "Check", "Save", "Clear". The text states the problem, the fix and the action, without stacked grey notes.

8. **Agents converge on the access address: desired state, migrated automatically on save, probe before switching, fall back only within the confirmation period (product decisions 4, 5, 6; amends ADR 0051 decision 2 and the second item of ADR 0025's "Consequences").**
   - **Delivery.** `Registered` gains `access_url` (optional); when the access address changes, the server sends a new control message `access.address` (`{url}`) over the control channel. It is desired state: given again with `Registered` on every connect, received by offline nodes when they next connect; repeating it has no side effect.
   - **Owner.** On the agent the connection's owner (`internal/agent/conn`) handles it, with a row added to the owners table in `internal/agent/app/owners_test.go`; no field, method or `OnRPC` case is added to `NodeRuntime` ([ADR 0066](0066-agent-state-by-owner-and-lifetime.md) decision 8).
   - **Capability negotiation.** The agent's hello advertises `access_address` in `Caps`. Old agents that do not advertise it get nothing, shown as "agent upgrade needed", and converge after upgrading.
   - **A second writer of the configuration file (amends ADR 0051 decision 2).** The switch has the agent rewrite `gpuworks-agent.conf` itself, through `agentconf.Write` like `configure`: a temporary file renamed over the whole; `agentconf` remains the single definition of fields and reading and writing. New key `FALLBACK_SERVER`, present only during the confirmation period; older agents ignore unknown keys under 0051 decision 1. When the address actually comes from a command-line flag or environment variable (0051 decisions 4 and 5: an old install without a configuration file, or a temporary override), changing the file would not take effect, so the agent does not switch and reports `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE` (`reason`: `no_config_file`, `flag_override`, `env_override`), shown as "agent reinstall needed".
   - **Steps** (nothing happens when the agent's current address already equals `access_url`):
     1. **Probe**: a full handshake through the new address (WebSocket, yamux, hello with this node's token) with `Hello.Smoke`, registering no session, the same path as `gpuworks-agent smoke`. The token exists only in this platform's database, so a successful handshake also proves the new address leads to this platform. On failure it does not switch, reports `AGENT_ACCESS_ADDRESS_PROBE_FAILED` (`reason`: `dns`, `connect`, `timeout`, `tls`, `rejected`, `other`), and retries with backoff of 1, 2, 4… up to 30 minutes, immediately when the desired state changes.
     2. **Write the configuration**: `SERVER` becomes the new address, `FALLBACK_SERVER` records the old one.
     3. **Redial**: after a random 0–5 s wait (spreading nodes that got the message together), end the current control connection and dial the new address. This is an ordinary reconnect: the data lane retires and the inference streams on it run to their end ([ADR 0096](0096-inference-streams-survive-a-session-move.md)), and the new session replaces the old one ([ADR 0110](0110-session-migration.md)).
     4. **Confirm or fall back**: receiving `Registered` through the new address confirms it, and `FALLBACK_SERVER` is removed. Only if there has been no successful registration through the new address within 10 minutes of switching, and a probe of the old address succeeds, does it switch back to the old address and report `AGENT_ACCESS_ADDRESS_REVERTED` on its next connect (`reason` being the class of the last failure). After confirmation it never falls back: from then on an unreachable new address is an entry failure, and falling back to a member address would hide it and break "a member address is not a supported entry".
   - **Server side.** When a node registers through the new address and its hello reports a `server_url` equal to the access address, the server writes the access address into the node's `server_url`, as part of the write registration already makes, with no extra transaction. This is the server's own value confirmed by the agent with its token, so it does not break "the server never adopts an address an agent reports".
   - **Throttling.** After the access address is saved, the convergence worker walks the nodes once page by page and sends to online nodes at most 20 per second (about 50 s for 1000 nodes, plus the agents' random wait); it never scans all nodes per event, and progress counts are maintained incrementally.
   - **States** (one per node, derived by the server, not stored): `converged`, `switching`, `probe_failed` (with code), `reverted` (with code), `not_persistable` (with code), `offline` (converges on next connect), `agent_upgrade_needed`, `not_applicable` (`server_dial` nodes: the server dials them and they have no server address, [ADR 0051](0051-agent-launch-configuration-file.md) decision 6).
   - **Nodes enrolled through Kubernetes and Slurm migrate too.** When the access address is saved, the `server_url` recorded on those cluster entries is changed to it, and manifests and setup scripts generated afterwards use it; the agents on the nodes converge by desired state as usual. When a Pod is recreated or a node re-enrols, the agent's configuration returns to the address in the original manifest, and it converges again on its next connect (the old address must still be reachable). An entry whose nodes have not all converged shows a prompt to re-apply; the prompt is derived from the nodes' convergence states, adding no persisted fact.
   - **Rollback**: changing the access address back or clearing it is the rollback and takes the same path. An agent switches only after a successful probe, so a wrong address cannot carry agents away.

9. **Member-to-member connections never use the access address.** The database (9001), member sessions (9002), and join and certificates (9443) use only the member addresses in the membership with mutual TLS: the member channel, database connections and the addresses in join tokens all come from the membership and never read the access address. The VIP is added to the interface as a `/32` and is not the preferred source address of the subnet route, so connections a member opens to its peers keep the member address as their source (peers check admission against member addresses). Tests guard this ("Verification").

10. **Out of scope.**
    - Rendering or installing keepalived or any load balancer configuration (ADR 0046 of the cluster distribution).
    - Giving agents several addresses, or falling back to a member address when the entry fails.
    - What happens to connections in flight when the VIP moves (GWKS-855, 980, 915): when the VIP leaves a member that is still running, connections terminated on it get neither bytes nor a reset, as the kernel can no longer send from the VIP. Decision 5 gives those fixes an input; the fixes are not in this ADR.

## Rejected alternatives

- **Keep the access address in `server.yaml` or `cluster.yaml`.** Member-local, possibly different on the three members, and a change needs a restart; it breaks "facts that must be replicated are not member-local" (ADR 0120). `cluster.yaml` is an input of the cluster tooling that the server never reads.
- **Put it in the cluster distribution.** A single server behind a reverse proxy, or one that moved, needs it as well; the agent and the protocol are open source, the cluster distribution cannot change them alone, and both sides would end up changing.
- **Bring back the inference ADR 0025 removed (request `Host`, outbound interface).** 0025's reasons still hold; only one address given explicitly by an administrator and checked is accepted here.
- **readyz carrying the cluster identity.** External probes call readyz often and its contract carries no identity; identity is needed only when checking.
- **Comparing an unsigned cluster ID.** Any service can copy a string; a signature backed by the member certificate cannot be forged.
- **The server adopting the address an agent reports.** Holding a token is enough to report any address; today's rule stays, and the server only confirms a value it sent.
- **Probing with `/healthz` or plain HTTP.** It cannot prove the address leads to this platform; a token handshake can.
- **Allowing a failed address to be saved (with a confirmation).** Agents would not switch to an address their probe cannot reach anyway, so saving it only makes every node's probe fail.
- **Never falling back automatically, or always keeping the old address as a backup.** The former leaves nodes waiting for an administrator in the minutes after the entry breaks; the latter gives agents two entries, against "reach only one entry".
- **Migrating existing agents by an administrator's batch selection.** That is the manual step to remove; 1000 nodes would take many pages.
- **An entry health check that accepts only 200 (today's reference form).** In the upgrade window and whenever no member is ready the entry drops every member, and clients get a disconnect instead of a coded 503 (GWKS-987).
- **readyz answering 200 in the upgrade window.** The entry would keep sending traffic when the cluster really cannot serve, and could not tell "upgrading" from "ready"; the three kinds keep the meaning of 503.

## Cost (at 1000 nodes / 3000 instances)

- Saving an access address: one paged walk, at most 20 control messages per second, then one reconnect per node. Comparable to the agent reconnects of a rolling upgrade, spread by the throttle.
- One more column updated per node at confirmation, folded into the registration write.
- A check makes three HTTP requests and one member-channel call per member; page reads are cached 5 s.
- One more key in the agent configuration file, present only during the confirmation period.

## Verification

- **store**: reading and writing the setting key, old data without it, read-time compatibility for a change of type; the ownership comment and entity list checks.
- **Check** (parts that open no database written first): one case per code with faithful fixtures: resolution failure, connection refused, timeout, untrusted TLS, a 200 that is not a proof (the case today's expansion check wrongly shows as "reachable"), a proof signed by a member of another cluster, a proof signed by a member of a lower generation, a proof whose member is not ready, three proofs from different members (the VIP flapping), two members holding the address, no member holding it (an external entry, passing with proofs from different members), a member that cannot be asked (conclusion unknown), the address being a member address.
- **Entry proof endpoint**: the path-table contract test (not forwarded, unauthenticated, no database read, answered while member business is closed); the signature's literal wire JSON; 400 for a malformed nonce; rate limiting.
- **API contract**: the four routes in the route inventory, covering authentication, success, validation, the per-item 409 and 404/405; DTOs compared as literal JSON, with and without `default_server_url` on the dictionary endpoint.
- **Agent (`internal/agent/conn`)**: switches and rewrites the configuration after a successful probe; does not switch after a failed probe, backs off, retries at once when the desired state changes; falls back when there has been no registration 10 minutes after switching and the old address works, and does not when the old address does not work either; removes `FALLBACK_SERVER` and never falls back after confirmation; a repeated desired state causes no action; reports `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE` when the address comes from a flag or environment variable or there is no configuration file; the server sends nothing to an old agent that does not advertise the capability. Failure, partial writes and atomic replacement of the configuration file. Fixtures go through the production dial path, not around `Hello.Smoke`.
- **hub and convergence worker**: the throttle limit, the paged walk, and incremental counts staying right as nodes connect, disconnect and change state; the confirmation write folded into the registration transaction; Kubernetes and Slurm entry addresses updated on save.
- **Source addresses between members** (`-tags=multiproc` or L3): on the member holding the VIP, connections to peers' 9001, 9002 and 9443 have the member address as their local address; none of these three listeners is on the VIP.
- **Console (RTL)**: the access address card's loading, empty, error and success states and each check item; the install drawer and API keys page prefill with and without `default_server_url`.
- **Scale**: under the `GPUWORKS_FLEET_NODES=200` churn case, save an access address once and compare server CPU-seconds with before the change; add a 1000-node convergence case (time to full convergence, server RSS and CPU budget).
- **Real hosts**: the real-host verification plan listed in the 2026-12-09 amendment of ADR 0046 of the cluster distribution.

## Implementation

1. (GWKS-993) Setting key, check, entry proof endpoint, the member call for held addresses, read and write routes; documentation: `docs/reference/api.md`, the three kinds and the reference HAProxy in `docs/explanation/control-plane-cluster.md`, error codes with en/zh text, "access address" in `CONTEXT.md`, with `docs-en` in step.
2. (GWKS-994) Agent desired state, probe, switch and fallback; the convergence worker and states; Kubernetes and Slurm entry addresses following the setting.
3. (GWKS-993; showing convergence progress goes with GWKS-994) Console: the access address card, `default_server_url` prefill.
4. (GWKS-993) After ADR 0138 merges: the proof carries `generation` and the check compares generations.

## Consequences

- An expanded cluster gets, for the first time, a product path for "agents no longer point at member 1" (closing the gap left by ADR 0044 of the cluster distribution decision 11).
- ADR 0025's "the server does not store its own external address" becomes "the server stores at most one access address, given by an administrator and checked, used only for prefill and agent convergence; it infers nothing and never replaces an address a caller gives"; "installed nodes do not follow" no longer holds.
- ADR 0051's "only one writer" becomes two: `configure` and the access-address switch, both through `agentconf.Write`.
- The server rewrites a node's `server_url` after the agent confirms; the route for an administrator to change a node's address by hand stays.
- The reference HAProxy configuration grows (three primary and three backup lines); the documentation says how the old form behaves in the upgrade window (GWKS-987).

## Product decisions (2026-12-09)

On 2026-12-09 the product owner took all eight questions as recommended; they are written into the decisions above:

1. Setting, check, agent convergence and console prefill for the access address are in the open-source core (decision 1).
2. An address that fails the check cannot be saved; one that goes bad after saving is shown, not cleared automatically (decision 2).
3. Three kinds of entry health check, three keepalived levels (decision 6; ADR 0046 of the cluster distribution amends the first decision of 2026-12-04).
4. Saving migrates existing agents automatically, at most 20 online nodes per second (decision 8).
5. Automatic fallback only within the 10-minute confirmation period after switching, and only if the old address works (decision 8).
6. Nodes enrolled through Kubernetes and Slurm migrate too (decision 8).
7. The console expansion drawer offers three choices for the access address (ADR 0046 of the cluster distribution amendment).
8. keepalived is not bundled this time; offline delivery gets a separate tracking ticket, GWKS-996, waiting for a site that needs it (ADR 0046 of the cluster distribution amendment).

<!-- translation-source-sha256: 64f0676d6b44ef9b6ba7bd42dc0526c696045da24214ef63fb350ae8a70c044c # ADR 0139: The Access Address Is a Replicated Platform Setting, Saved Only After It Passes a Check; Agents and the Console Converge on It; Entry Health Checks Read Three Kinds of readyz Answer -->

<!-- translation-source-sha256: c030223515bce2e92c99a9578fab3035dbf616148ba0f5a85917f63e545730bf ## Background -->

<!-- translation-source-sha256: 556f3405ea048ac41a69c1a70b8cb9d96f3ac65905eaee702600ab5a2afdd551 ## Decision -->

<!-- translation-source-sha256: d72c878483ac37b68fa8d0a32e2d87e0562b341d2d8ccb3daef358121a6a71e4 ## Rejected alternatives -->

<!-- translation-source-sha256: 81aa659de5cc8db664b80a8d780c0e026bec6f526727bd796817661403ba82b4 ## Cost (at 1000 nodes / 3000 instances) -->

<!-- translation-source-sha256: ead25c8e30cd44a78a34b8861b42cbc9f3356d1c3bba2b9ddc2cdb459edfa129 ## Verification -->

<!-- translation-source-sha256: 136b82751b965407d4cb452ef548cdf52c4a189a94483b41fcadb4ab04817b73 ## Implementation -->

<!-- translation-source-sha256: df574aaff258bb90d74dd0af3996f37287d56b2fe5e031358a09d9ce95b5f651 ## Consequences -->

<!-- translation-source-sha256: 04df1aca3e8944a2bc6efd95a8af669152210eeacf5d82c692bb3215b2e61759 ## Product decisions (2026-12-09) -->
