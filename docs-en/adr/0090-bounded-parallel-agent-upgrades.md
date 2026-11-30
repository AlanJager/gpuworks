# ADR 0090: Agent Upgrades Run With Bounded Concurrency, and Nodes That Serve the Same Deployment Are Never Upgraded Together

Date: 2026-12-01 · Status: Accepted (supersedes the rule of the GWKS-162 batch upgrade that the platform has a single execution slot and upgrades one node at a time; how success is judged, durable progress, the hold of unknown outcomes and fixed artifacts are unchanged)

## Background

Batch Agent upgrades first ran through one execution slot for the whole platform, one node at a time: a node waited until the previous one's new version had formally reconnected and been confirmed, and single-node upgrades queued behind the same slot. This was simple and verifiable, but slow: on the release environment a batch of 17 nodes took 3–36 seconds per node, one after the other; when one node did not come back, every node after it waited, for at most the transfer timeout plus the confirmation timeout (10 + 7 minutes). A node whose outcome was unknown after the timeout then held the slot for another 5 minutes, during which nothing on the platform was upgraded.

Upgrading one node at a time had another effect: the replicas of one deployment, the ranks of multi-node inference and the role units of PD disaggregation never went down together. That came for free from there being a single slot, and the documentation separately told administrators to "upgrade multi-node and PD nodes one at a time".

## Decision

1. **A bounded number of execution slots.** At most N upgrades are in an in-flight stage (draining, transferring, waiting for registration, observed after a restart) at once, and an upgrade whose outcome is unknown holds its own slot for the hold after its timeout (`UnconfirmedHold`, 5 minutes by default). N is set by the server (`agentupgrade.Config.Slots`, by default `DefaultSlots` = 8) and is not exposed in the console in this change. Single-node upgrades and batches share these slots.
2. **Nodes that serve the same deployment are never upgraded together.** Two nodes conflict as soon as one deployment has an instance on both (single-node replicas spread over nodes, multi-node ranks, PD role units; instance rows in any state). At most one of a slot holder and the nodes it conflicts with is in flight; a node whose own previous upgrade still holds a slot does not start again either. Nodes without deployments never conflict.
3. **The order is kept, and a conflict does not idle the slots.** The queue still hands out slots in item order (the preview's node order at creation); when the node whose turn it is is held back by a conflict, the slot goes to the first node after it that does not conflict.
4. **A claim is one statement in the store.** `ClaimAgentUpgrade` / `ClaimAgentUpgradeDrain` are one conditional UPDATE that judges four conditions together: the item is still queued, its run is not paused, stopped or interrupted, fewer than N slots are held, and neither the node itself nor any conflicting node the caller names holds a slot. Two passes of one server, or two servers that each believe they lead, can neither take more slots than there are nor put two conflicting nodes in flight together. The scheduler derives the conflicting nodes from this pass's instance rows and passes them with the claim.
5. **A scheduling pass reads where deployments run once, and not at all with every slot held.** A pass first looks at the slots: when all are held it reads nothing more. Otherwise one query reads the deployments on the queued and in-flight nodes (`store.DeploymentsOnNodes`, over the instances' node index), and the result is reused by the instance bus generation: for at most 1 minute when no instance changed, and re-read no more often than every 5 seconds when instances change, so a queue held back by conflicts is not re-read on every poll. Before reusing a result, the pass checks it covers the nodes it asks about.
6. **Each upgrade in flight goes on in its own goroutine.** The pass does the eligibility checks, the claim and the registration of the drain preference synchronously, then hands the drain wait and the transfer to the item's own goroutine; a node that drains for 60 seconds or transfers for minutes holds only its own slot. The goroutines write by compare-and-set on the stage, so an outcome the pass settled first wins; `Run` waits for them before it returns.
7. **A new batch is refused only by another batch's queue.** The platform still has one queue at a time (`CreateAgentUpgrade` still refuses a new batch while another batch has queued nodes, except when continuing a paused one), but nodes in flight no longer refuse it: the new batch's nodes wait in the queue for a slot.
8. **The views give the slots and why a node waits, judged by the server.** The run object carries `slots` (`limit`, and `holders` in the order they started) instead of a single `blocked_by_item`; among node outcomes a queued node carries `wait`: `slots_full`, `conflicts_with` or `own_attempt_held`, the latter two with the `run_id`, `node_uuid` and `name` they wait for. They are computed by the same scheduler as the pass, from the same data, and are not stored. `blocked_by_item` on the preview and the run list only names the queue that refuses a new batch (`reason` `active_run`).

## Trade-offs

- **Keep one node at a time and only shorten the timeouts (not adopted).** The timeouts leave room for slow links and rollbacks; shortening them would judge normal slow upgrades as unknown outcomes, and even with every node fast, 17 nodes still take 17 times as long.
- **Bound the concurrency only, ignoring deployments (not adopted).** If two replicas of one deployment happened to sit on two nodes upgraded together, the gateway's drain preference would find no other replica, both Agents would restart at once, and the deployment would go down entirely; multi-node ranks going offline together also fail the whole generation of instances. The conflict rule makes explicit what upgrading one node at a time gave for free.
- **Limit the "share of replicas down at once" per deployment (not adopted).** That needs to know how many replicas each deployment can lose at once, a fact the platform does not have; "at most one" needs no new persisted fact and gives, per deployment, the same result as upgrading one node at a time.
- **Count the slots only in memory (not adopted).** A restart or a high-availability failover loses the count, and two leaders could each believe a slot is free. The slots are persisted as the items' stages and claimed atomically in the database, and a restart goes on from the persisted stages.
- **Store why an item waits (not adopted).** The reason changes with other items and instances and can be computed from existing data; storing it would mean keeping it consistent. The views compute it by the scheduling rule each time.
- **Let the console set N (not in this change).** The server's default is observed first; it can be opened as configuration when needed.

## Consequences

- A batch of 17 nodes takes about 3 rounds, and a node that does not come back holds only its own slot.
- Nodes that serve the same deployment are still upgraded one at a time, so when a deployment's replicas all sit on a few nodes, those nodes still queue; the console says which node they wait for.
- The server-upgrade refusal `SERVER_UPGRADE_WAITS_FOR_AGENT` now names the node whose slot is released last and the longest wait.
- The preview no longer tells administrators to upgrade multi-node and PD nodes one at a time, as the system ensures it; upgrades by hand with the install script or the offline package should still go one node at a time.
- For the workflow, see [Upgrade and Compatibility](../how-to/upgrade-and-compatibility.md#通过控制台升级-1); for the API, see the [API Reference](../reference/api.md#agent-批量升级).

<!-- translation-source-sha256: 9b659ec33a1af2c91c00fefc49e0307cc57a3dc939a130cb6a64581854f31a75 # ADR 0090: Agent Upgrades Run With Bounded Concurrency, and Nodes That Serve the Same Deployment Are Never Upgraded Together -->
<!-- translation-source-sha256: 53ad097ba2ae73663013f41c9132810bd9bbcccf3b4dac07a63342b973f1189f ## Background -->
<!-- translation-source-sha256: 106470cb6bba81c51471ece452d5eef8c4cff3a25bbc7f1a2a8ac57f8b824cea ## Decision -->
<!-- translation-source-sha256: fbfdf3eab924285423e012a7b11e852af814060ea33723a44acf3a1c55663800 ## Trade-offs -->
<!-- translation-source-sha256: 241cef80628dea06388a1bf40dfc816540eb397f9f80067ad7215adbe9040300 ## Consequences -->
