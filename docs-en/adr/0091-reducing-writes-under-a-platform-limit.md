# ADR 0091: While the Whole Server Is Limited, Writes That Only Reduce Usage Are Served: a Closed List of Routes, Judged From the Body Where the Effect Depends on It

Date: 2026-12-01 · Status: Accepted (adds to the route classification of the whole server's availability in [Extension Points](../dev/extensions.md#整台-server-的可用性); read with [ADR 0071](0071-installable-extensions.md) decision 13, "running work is never interrupted")

## Background

A module can set the whole server to read-only or locked with `Host.LimitPlatform`. While limited, the core classifies requests by route pattern: reads are served, the recovery surface (signing in, health checks, the console shell, the connection of machines that already joined, plugin package management, the server's upgrade, diagnostics bundles and so on) is served under any limit, and every other non-GET request under `/api/v1` is refused as a change (`403 PLATFORM_READ_ONLY` / `PLATFORM_LOCKED`). Among the changes there was already one small exception: the account operations that only take access away (disabling an account, removing one of its external identity links), because a limit should not stop an administrator from tightening.

As a result an operator of a limited server cannot bring usage down: they cannot stop a deployment, delete one, scale one down, delete a node, or take a node or a card out of scheduling. A limit exists to keep new things from coming in; yet the operator cannot even free hardware or replace it, and has to wait for whoever set the limit to lift it, although none of these operations makes the platform use anything more.

The availability authority that sets the limit (outside this repository) has decided: writes that only reduce usage are served in every availability state; writes that add or grow (creating, scaling up, starting, enrolling) stay refused.

## Decision

1. **Reducing writes are a closed category.** A write that only lowers what the server runs, or what it offers to new work, is served while read-only and while locked. The category is decided only by routes named one by one, never inferred from a method or a route name; the list is in `internal/server/api/platform_limit_reducing.go` (`platformReducingWrites`) and today holds these six:

   | Route | What it reduces | How it is judged |
   |---|---|---|
   | `POST /api/v1/deployments/{id}/stop` | Stops a deployment: the record stays, nothing runs | Unconditionally |
   | `DELETE /api/v1/deployments/{id}` | Deletes a deployment and its instances (including `force=true`) | Unconditionally |
   | `PUT /api/v1/deployments/{id}/replicas` | Fewer replicas for a single-node deployment | From the body, see decision 3 |
   | `DELETE /api/v1/nodes/{uuid}` | The node leaves the platform; the handler still refuses while instances remain | Unconditionally |
   | `PUT /api/v1/nodes/{uuid}/scheduling` | Cordons or drains a node | From the body: `cordoned` or `draining` |
   | `PUT /api/v1/nodes/{uuid}/gpus/scheduling` | Stops one card's scheduling | From the body: `stopped` |

   The writes that add or grow on the same resources are still changes and stay refused: creating and starting a deployment, scaling up or to the same count, writing replicas with `units` or `place_on`, adding and installing a node, making a node or a card schedulable again. A write not on the list is a change; adding one is a new decision and changes this list, its tests and this page.

2. **The caller is authenticated, then the guard reads the body and fails closed.** A route on the list whose effect depends on its body carries a judge. The guard first authenticates the caller as management routes do: a request that has not signed in, or whose session is not valid, gets 401 at once and not one byte of its body is read. Then, before any handler, the guard reads the body (at most 256 KiB), decodes it by the handler's own rule (one JSON value; unknown fields and keys stated twice refused), serves the request only when the judge confirms it asks only for a reduction, and hands the bytes it read back to the handler unchanged. A body that cannot be read, is too long, does not decode or asks for anything else (an empty body included) is refused as a change, with the limit's code. A judge accepts only the fields it names: `replicas` and `remove` of a replicas request, `scheduling` of a node's scheduling, `pcie_bdf`, `uuid` and `scheduling` of a card's scheduling; every other field must be zero (an empty list counts as none). A field added to these requests later is therefore refused while limited until it is classified as reducing, neutral or growing (`TestEveryReducingJudgedFieldIsClassified` fails while a field is unclassified). Without a limit the guard reads no body, and behaviour is byte-for-byte as before.

3. **A replica count is compared with the stored one, at the write.** The body can only show that it is a count (`replicas`, without `units` and `place_on`; it may carry `remove` to name which replicas go, which names no more than the count drops and only picks the instances that leave, so it is still a reduction); whether it is below the count wanted now needs the stored value. Once the guard serves the request it hands the limit's refusal to the handler; after reading the deployment, the handler goes on only when the new count is at least 1 and below the count it read, and otherwise answers the same 403 with the limit's code. The write is already a compare-and-set (`ScaleDeploymentReplicas` writes only while the stored count is still the one read), so two interleaved requests cannot turn a scale-down into a scale-up. A multi-node deployment writes its replicas as a list of units without comparing the count, so while limited none of its scaling counts as a reduction and it stays refused; it can still be stopped and deleted.

4. **Authentication and permissions are unchanged.** A reducing write is only not refused by the limit; it then goes through management authentication, action permissions and the handler's own checks as usual: a caller who has not signed in gets the 401 an unlimited server gives, and the handler's 400, 404 and 409 stay as they were (a replicas request on a PD deployment still gets 400 `REPLICAS_BODY_SHAPE`, not 403).

5. **Contract test.** `TestReducingWritesAreServedUnderAnyPlatformLimit` in `internal/testenv/extmodule/contract_reducing_test.go` calls every route on the list while read-only and while locked and checks that it is served and changed the store; the growth writes on the same resources (scaling up, the same count, with `place_on` or `units`, an unknown field, a truncated or empty body, scaling a multi-node deployment, starting, creating a deployment, making a node and a card schedulable again, adding a node) get 403 with the limit's code, and the replica count, the deployment state and the scheduling of the node and the card stay as the reduction left them; a caller who has not signed in gets 401. An extension that limits the server relies on the behaviour this test pins. On the core side there are also `platform_limit_reducing_test.go` (the list route by route, the judges, refusal of repeated keys and of a trailing second JSON value, the case of keys, a body that cannot be read or is too long, the classification of every field of each judged request type), `platform_limit_reducing_api_test.go` (the wire answers under a limit for an administrator, a member and an anonymous caller, with validation, 404 and 405, and an anonymous body never read) and the full list of routes served under a limit in `platform_limit_routes_test.go` (class `reducing`).

## Extension level

- Now: which writes a limited server serves is one table in the core (`platform_limit.go`): the recovery surface and the two account operations that only take access away.
- Target: unchanged. Reducing writes are a table in the same place (L1, a single seam); the extension that limits the server decides only the availability, not which routes reduce.
- Criteria ([ADR 0084](0084-extension-levels-and-table-kind-registry.md) decision 3): 1 yes, classification is only in `classifyPlatformRoute` and `platformGuard`; 2 no, a route's effect is a fact of the core and does not vary by site or publisher, so it stays at L1; 3 the judgement is on the per-request path, and costs one more map lookup only while limited and only for routes on the list, with one bounded read of the body only for those that carry a judge; 4 and 5 do not apply; 6 a server without a limiting module behaves as before; 7 the contract cost is one core table and one contract test, with no new wire field.

## Trade-offs

- **A closed list vs inferring from the method (every DELETE, say)**: a DELETE does not always reduce (deleting a deployment's schedule means it no longer sleeps on time and keeps its cards), and inferring from the method would let a new route bypass the limit as soon as it is added. The cost of naming routes one by one is that every new reducing route has to be added explicitly.
- **The guard reads the body vs leaving all of it to the handlers**: leaving it to the handlers means writing the rule under a limit once in each handler, and missing one is a bypass; the guard reads in one place and fails closed in one place, and a handler adds one check only where it must compare with the store (the replica count). The cost is that, while limited, these three routes decode their body once more in the guard, up to 256 KiB.
- **Comparing the replica count in the guard vs at the write**: comparing in the guard needs a database read, and the guard runs on every request; comparing at the write sits with the compare-and-set and cannot be turned into a scale-up by a concurrent request.
- **Not serving the scaling of a multi-node deployment vs comparing the list of units**: the list of units is written without comparing the count, and deciding that it only reduces means comparing the whole placement; that is not done now, so while limited a multi-node deployment can only be stopped or deleted.
- **Eviction (`POST /api/v1/nodes/{uuid}/evict`) is not on the list**: it takes replicas off at once and rebuilds them elsewhere, a start the operator orders now; the availability authority listed taking nodes out of scheduling and draining them (`draining`), which is enough to empty a node and then delete it. Serving forced eviction would be a new decision for this list.
- **This is a loosening, and when it is taken back**: six more writes are served under a limit. Should any route on the list be found to raise, under a limit, what the platform uses or offers to new work (including a judge and its handler reading a request differently), it leaves the list until that is fixed and pinned by a test; and when no limiting extension needs operators to bring usage down while limited any more, the whole list is withdrawn.

## Consequences

- On a limited server an operator can stop and delete deployments, give a single-node deployment fewer replicas, delete nodes, and take a node or a card out of scheduling, so as to lower usage and free and replace hardware; scaling up, starting, creating and enrolling stay refused.
- The replicas on a draining node (`draining`) are first replaced on other nodes and then retired; the controller does this from the desired state it already has, and like node replacement it is not affected by the limit (ADR 0071 decision 13); the desired replica count does not grow.
- The handlers' own refusals are unchanged: deleting a node that still has instances gets 409, a deployment being deleted gets 409, and a node or card that an extension holds can be taken out of scheduling but not made schedulable again (409 with the extension's code).
- The console needs no change: it renders the server's answers, and a refused growth write shows the limit's code.

## Implementation status

Implemented: `platformReducingWrites` and its three judges, the reducing class and the body read in `platformGuard`, the comparison with the store in `scaleReplicas` while limited, the contract test `TestReducingWritesAreServedUnderAnyPlatformLimit` and the core-side tests, and the descriptions in [Extension Points](../dev/extensions.md#整台-server-的可用性) and the [API reference](../reference/api.md).

<!-- translation-source-sha256: 0eb344f7e7df03101a83c1618ddf1296c2f586d06ee0a0061c530111620f1946 # ADR 0091: While the Whole Server Is Limited, Writes That Only Reduce Usage Are Served: a Closed List of Routes, Judged From the Body Where the Effect Depends on It -->
<!-- translation-source-sha256: acf87c06212c1ba7b9138ca013c4209273c6322df96a6cac4c31535e5b823b43 ## Background -->
<!-- translation-source-sha256: 0493acfbfbe1fd7c8548ac457e3154cfdd54c252b87bf88c60d55bbf1198f156 ## Decision -->
<!-- translation-source-sha256: 6ac93a13297a02d6fe1e48663f23f30ba9ffcf32b941b28403cea8158980835a ## Extension level -->
<!-- translation-source-sha256: 38afa0bee317c90bdbc7b0b63879ad4ed1a2e691b893a35675fc52196e7dc450 ## Trade-offs -->
<!-- translation-source-sha256: a96cd2170675df7f9f878459915f2ea75805724e47293c91856d8c78e6c1f35a ## Consequences -->
<!-- translation-source-sha256: 9ff881ca8c346c36ad9a5f30371716ff3cbf69a391d0ed08c4375d354c47582d ## Implementation status -->
