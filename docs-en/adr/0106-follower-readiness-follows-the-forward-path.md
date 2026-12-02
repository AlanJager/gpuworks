# ADR 0106: A Member That Does Not Lead Is Ready Only While It Can Hand Business to the Leader

Date: 2026-12-02 · Status: Accepted; implemented

## Background

The business of a control-plane cluster is handled by the member that leads the database. Any other member that receives a business request hands it over unchanged to the leader on the member route (mutual TLS) ([Control-Plane Cluster: Behaviour and Limits](../explanation/control-plane-cluster.md#故障时的行为)). The entry picks members by `GET /api/v1/readyz` and sends requests only to members that answer 200.

Until now readyz answered only whether the member itself could take business: the business handler is installed, the material proof is valid, sessions are routable. Routable sessions looked only at the local listen configuration. readyz was always answered locally by the member that received it and never crossed the member route. When QA dropped only the packets from a follower to the leader's member route (GWKS-633):

- the follower's readyz was still 200, and business through it timed out within the client's 2.1-second budget;
- the leader was fine.

readyz said "send to me", yet business sent there was bound to fail or hang, and an entry that picks backends by readyz kept that follower. The forward `http.Transport` reuses idle connections and cannot have a response-header timeout, because an inference request may take minutes before its response headers. When the link silently drops packets, a request on an old connection hangs until the client gives up, and a new connection waits out the 5-second dial timeout.

## Decision

1. **A member that does not lead, observes a leader, and has its member route to that leader judged down answers `/api/v1/readyz` with 503 and the refusal code `leader_unreachable`.** The leader's answer is unchanged. The refusal code table already has this code, meaning the forward to the leader failed; no new code is added. `/healthz` says only that the process is alive and is not affected.

2. **Without an observed leader readyz is unchanged and stays 200.** During an election every member is a non-leader and none observes a leader. If readyz answered 503 then, all three members would be not ready together. With HAProxy at `inter 2s fall 2 rise 2`, for example, the whole backend pool would be marked DOWN and come back only about 4 seconds after the new leader is elected: every election would become an outage of the whole entry, with an extra recovery delay. Business sent in that time already gets an immediate 503 `no_known_leader`, so readyz dropping as well would add nothing. GWKS-633 is a different case: the other members reach the leader and one member does not, and only that member should be taken out.

3. **The forward path is judged by a background probe whose verdict is cached; no request makes a network call for it.**
   - The member route gets a new path, `GET /_member/reach`. Like a forwarded request it first checks the member certificate and admission; the member it reaches answers 204 when it leads, and 503 with `not_the_leader` when it does not. The probe is not counted as a refusal.
   - Paths under `/_member/` are answered only by the member route. A member's public listener answers every such path with 404 and does not forward it. Before, the public listener forwarded `/_member/ask/...` to the leader, whose member route then answered it on the forwarding member's behalf; that is closed as well.
   - A member that does not lead probes the leader it observes every 2 seconds with a 2-second timeout; both are stretched in proportion to the storage tier. The probe uses the same `Transport` as forwarded business, so it tests the connections business would use.
   - Two failures in a row to the same leader judge the route down; one success judges it up. Only a probe that got no answer, or a server error, is a failure: a failed dial, a failed TLS handshake, a broken exchange, a timeout, a 5xx. Any other answer came back over the route, so the route carries: 204 is the leader's yes; 403 is the leader's verdict on this member's admission, which the material proof acts on, and says nothing about the route. A `not_the_leader` answer means the leader observation is behind, which the next observation corrects, and is not a failure.
   - **Mixed versions**: when a rolling upgrade replaces the followers first, a leader whose executable predates the probe does not know the path and answers it, as any request it cannot place, with 400 (or 404). That too means the route carries: the follower stays ready and keeps the agent sessions it relays. Until the leader is upgraded as well, its verdict on the route rests on dials and timeouts alone.
   - When the leader changes the count starts over: a new leader counts as reachable and is probed at once.
   - A failed probe calls `CloseIdleConnections` on that leader's `Transport`, so later business does not land on idle connections the link no longer carries. It closes idle connections only; requests and streams in progress are not affected.
   - readyz and business requests read only this verdict (one atomic value). Each member sends at most one probe every 2 seconds: there is no network round trip per request and no thundering herd.

4. **While the route is judged down, business requests get 503 `leader_unreachable` at once**, the same answer as a forward that fails on the way, and are not forwarded. Requests already sent before the verdict are not affected.

5. **When the route is judged down, the member ends the agent sessions it relays.** An agent's control connection stays on the member that accepted it, which attaches it to the leader; while the route to the leader is down, these sessions cannot reach the leader either. An entry that marks the member DOWN does not end existing connections for it (the enterprise edition's entry setup does not configure HAProxy's `on-marked-down shutdown-sessions`). So the member itself ends all relayed sessions on the transition from up to down, once, not on every probe; the agents then reconnect through the entry to a member that can reach the leader. While the route stays down, a new agent control connection gets 503 `leader_unreachable` and is not held on this member. While the route carries, the probes leave relayed sessions alone.

## Trade-offs

- The verdict comes from probing the member route, not from the outcome of recent forwarded business: without business traffic the latter has no information, and once the entry takes the member out the traffic stops, so it could never recover.
- Ending the relayed sessions makes those nodes reconnect once, briefly showing as connecting; it happens only on the transition to down, and those sessions could not reach the leader anyway.
- The verdict lags: 2 failures in a row take about 4 to 6 seconds. In return, one lost packet or one pause does not drop the member out of readiness.
- When the leader's own member route listener is broken, all followers become not ready together and the entry is left with the leader. That is the intended result, since only the leader can handle business.
- The probe keeps one connection to the leader active. A connection between members checks admission only when it is established ([Control-Plane Cluster: Behaviour and Limits](../explanation/control-plane-cluster.md#故障时的行为)), so after a member is revoked this connection, as with continuous business traffic, is not closed early for being idle. Revocation happens only when restoring from a backup, with all members stopped.

## Consequences

- The standalone probe here is expected to be folded later into a single owner of the member's serving state, which derives in one place whether the member can take business and hands that to readiness, refusals and relaying.
- Docs: [Control-Plane Cluster: Behaviour and Limits](../explanation/control-plane-cluster.md#故障时的行为) states what readyz means on a follower; the refusal code table notes that `leader_unreachable` also appears on `/api/v1/readyz`; the readyz line of the [API reference](../reference/api.md) is updated with it.
- Tests: on a real in-process member route, a TCP relay that can be cut simulates dropped packets. They assert that a cut follower's readyz becomes 503 `leader_unreachable` within a bounded time and that business through it gets 503 at once instead of hanging, both back to 200 after recovery; the leader and the other follower stay 200 throughout; readyz is unchanged without an observed leader; a failed probe does not end a stream in progress; relayed agent sessions are ended once when the route is judged down, new agent connections are then refused, and sessions are untouched while the route carries; `/_member/` paths are unreachable on the public listener and answer only admitted members on the member route.

<!-- translation-source-sha256: 76a90c2eca1b42d3dbd232999bc6b2aee41e4198dd53650f6daf027bb6916029 # ADR 0106: A Member That Does Not Lead Is Ready Only While It Can Hand Business to the Leader -->
<!-- translation-source-sha256: c0bf2312bb985c6ac0a016c436ea6cef6f58d4d17848a1aef21dc3f0f56f1dc8 ## Background -->
<!-- translation-source-sha256: 0a854cd935d5446baf4ae7e422a42daaf33c95f05dcc1559125efcaf74d751b7 ## Decision -->
<!-- translation-source-sha256: e178ffb38f4cff1aed925986148fc851a5454d9c71e814775ff0900c637de732 ## Trade-offs -->
<!-- translation-source-sha256: 8a3c57db467e3cbe73f25aa12c9b0432d24e04986b21405e557ffbf7cacdfaea ## Consequences -->
