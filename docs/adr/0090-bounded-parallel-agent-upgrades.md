# ADR 0090: Agent 升级改为有上限的并发，承载同一部署的节点不同时升级

日期：2026-12-01 · 状态：提议中（取代 GWKS-162 批量升级「全平台只有一个执行名额、逐台升级」的规则；成功判定、持久化进度、结果未知的占用与固定制品不变）

## 背景

批量升级 Agent 现在按全平台一个执行名额逐台进行。领取（`store/agent_upgrades.go:claimAgentUpgrade`）在任何一条升级占用名额（`upgradeOutstanding`：在途阶段，或结果未知且仍在保留期内）时一律拒绝；调度轮（`agentupgrade/runner.go:reconcile`）在 `AgentUpgradeBlocker` 返回占用者时不派发任何节点，派发后在同一个协程里同步完成排空与传输（`runner.go:execute`）。所以一台节点要等上一台的新版本正式重连并确认后才开始。发布环境上一个 17 台的批次每台 3–36 秒，要一台接一台地等；一台节点迟迟连不上时，后面的节点全部干等，最长是传输超时加确认超时（`agentupgrade/service.go:New` 的默认值 10 + 7 分钟），超时后结果未知的节点还要再占 5 分钟（`UnconfirmedHold`）。

逐台还顺带保证了同一部署的副本、多机推理的各 rank、PD 分离的各角色单元不会同时下线；控制台的预览另外提示管理员「多机推理和 PD 节点逐台升级」。

## 决策

1. **有上限的执行名额。** 全平台占用 = 在途阶段（`draining`、`transferring`、`waiting_registration`、`observing_recovery`）的升级数 + 结果未知（`unconfirmed`、未核实）且 `finished_at` 仍在保留期内的升级数，即现有 `upgradeOutstanding` 的条件。占用最多 N 个。N 是服务端常量 `agentupgrade.DefaultSlots` = 8；`agentupgrade.Config.Slots` 只供测试注入，没有 `server.yaml` 配置项，也不开放到控制台。单节点升级与批量升级共用这组名额。

2. **承载同一部署的节点不同时升级。** 两台节点只要同一个部署「落在」两台上就互相冲突；占用名额的节点与和它冲突的节点之间至多一台占用名额，节点自己上一次升级仍占用名额时它也不会再开始。没有部署的节点之间不冲突。落点来自三处，任何状态都算：
   - 该部署在节点上的实例行（`instances.node_id`），包括分布在多台节点上的单机副本、多机推理的各 rank、PD 的各角色单元；
   - 部署记录的 `node_id`；
   - 部署记录的 `node_ids` 列表。写入它的路径会写下所有落点：创建时为 `[node_id]` 或多机、PD 的全部节点（`deployment/create.go` 的 `NodeIDs`；PD 的节点来自 `deployment/pd.go:preparePDDeployRequest` 读出的 `PDPlacement.NodeUUIDs`，自动放置先由 `deployment/auto_units.go:autoPlacePD` 填好每个单元的节点，`create_nodes.go:resolveNodes` 再以第一个为 `node_id`、其余为 `distNodes`）；PD 按角色扩缩（`planning/replica_scaling.go` 经 `ApplyPDUpdate` 写 `SetDeploymentPlacement`）和节点故障迁移（`controller/node_failover_plan.go:writeUnits`）写新放置的 `NodeUUIDs`；多机副本单元（`planning/replica_units.go:PlanReplicaUnits` → `SetDeploymentReplicaUnits`）写全部单元的节点。所以停止或待调度、还没有实例行的多机或 PD 部署也会让它的节点互相冲突。

   单机部署的 `node_id` 是请求的 `node_uuid`（`create_nodes.go:resolveNodes` → `RequestNode`），自动放置时是预览选中的节点；它的副本之后可能跑在别处，这台节点仍被当作落点，这是有意的保守。

   **不覆盖的情形**，都只会让该部署暂时少一层保护：
   - 调度方读取的窗口内（不超过 5 秒，见决策 5）新放到某节点上的实例；最坏情况是新一代实例在正在升级的节点上启动失败，由控制器重试。
   - 编辑多机部署：编辑接口只对 PD 部署锁定 `placement`（`api/deployments_draft.go:lockedFields`），多机部署的编辑把发来的 `placement` 原样写入（`api/deployments_edit.go`，`store.EditDeployment` 不写 `node_ids`），而 `placement.units` 决定副本的节点（`planning/replica_units.go:ReplicaUnitsOf`）。编辑改了单元节点后，新节点要等控制器在那里建了实例行才计入。
   - 存储的节点列表解码失败（决策 5）。

3. **顺序不变，冲突不让名额空着。** 队列仍按条目顺序（创建时预览的节点顺序）给名额；轮到的节点被决策 2 或决策 9 挡住时，名额交给后面第一台没有被挡住的节点。

4. **领取在 store 一条语句里完成。** `ClaimAgentUpgrade` / `ClaimAgentUpgradeDrain` 是一条带条件的 UPDATE，以下条件同时成立才把条目从 `queued` 改为 `transferring` 或 `draining`：
   - 条目仍是 `queued`，批次没有暂停、停止或中断；
   - 全平台占用（决策 1）小于 N；
   - 本批次占用 = 本批次在途阶段的升级数（结果未知的不计）小于调度方随领取传入的批次上限：批次已有节点确认到达目标版本时为 N，否则为 1（决策 9）。成功一经记录不会撤销（`succeeded` 是终态，`store.UpdateAgentUpgradeItem` 只从在途阶段比较后写入；`target_registered` 由 `store.VerifyAgentUpgrade` 只对未核实的结果未知条目写一次），所以调度方读到的上限过时只会偏小；
   - 本节点和调度方随领取传入的冲突节点都不占用名额。

   同一 server 的连续两轮、或两个都认为自己是领导者的 server 都不会多占名额，也不会让冲突的两台同时占用名额。冲突节点由调度方按决策 2 算出，所以冲突的判断与调度方最近一次读取（决策 5）一样新，不比它更新；名额、批次占用与本节点以数据库为准。

5. **一轮调度批量读部署分布，名额占满时不读。** 调度轮先看名额：全平台占用已到 N 时不再读任何东西。否则批量读出排队与占用名额的节点上的部署（不按节点逐个查询）：
   - 按 uuid 索引读出这些节点；
   - 按节点索引读出其上的实例与以之为 `node_id` 的部署；
   - 读出 `node_ids NOT IN ('', 'null', '[]') AND node_ids <> '[' || node_id || ']'` 的部署（只取 `id` 与 `node_ids`），在 Go 里用 `Deployment.StoredNodeIDs` 解码。`node_ids` 为 NULL 的旧行不满足条件。这个条件对漏读是精确的，与写入方的编码无关：两台以上的列表不可能与 `'[' || node_id || ']'` 逐字节相等，所以一定被读出；被跳过的只有字面等于 `[node_id]` 的列表，它的唯一节点就是已读过的 `node_id`。写入方都用 `encoding/json` 编码 `[]uint`（`deployment/json.go:jsonStr`、`json.Marshal`），一台的列表正是 `[5]` 这样的字节，所以单机部署全部被跳过，不会每轮读全部部署。条件里没有 SQLite JSON 函数（`store_sql_json_lines`）。
   - 解码失败的列表不提供节点，它的节点因此不互相冲突；服务端为每个这样的部署每进程记一次 Warn 日志，不每轮重复。

   读取结果最多复用 5 秒，只看读取的年龄，不看总线代际：并非每个增删实例行的写入都发布实例事件（`store/node_delete.go` 删除节点时清掉其离开中的实例而不发布 `instance` 事件），总线只在本进程内，经外部数据库连接的写入也不经过总线。复用前还要检查上次读取覆盖了这次要问的全部节点（批次推进时节点减少，新建批次时会加入新节点），没覆盖到就重读。

6. **每个在途升级在自己的协程里推进。** 调度轮同步完成资格检查、领取，以及排空偏好的登记（与串行时相同，偏好只在本进程内存里，见决策 10），然后把排空等待与传输交给该条目自己的协程；一台节点排空 60 秒或传输几分钟只占它自己的名额。协程的写入都是按阶段比较后写入（`UpdateAgentUpgradeItem`），先结算的一方生效。协程与读取缓存由 `agentupgrade` 自己的类型持有，`app` 只负责接线（`app/business_workers.go:startBusinessWorkers` 启动 `Service.Run`），不新增 `Run` 里的协程（ADR 0066 的「状态按所有者与生命周期成组」，`app_run_goroutines` 预算不变）。

7. **新建批次与单节点升级只被另一个批次的队列拒绝。** `CreateAgentUpgrade` 照旧在另一个批次还有排队节点时拒绝（包括已暂停的批次；继续暂停或中断的批次除外），单节点升级同样返回 `AGENT_UPGRADE_ACTIVE`。正在占用名额的升级不再拒绝新建：新批次的节点排队等名额。停止批次（`store.StopAgentUpgrade`）照旧取消它排队与仍在排空的节点（这两种都还没有下发任何东西），已下发的至多 N 台继续观察到结束。排队时节点被删除的，轮到时按串行时的规则跳过（`runner.go:execute` 的 `node_deleted`）；已下发的节点被删除的，照旧过了确认截止时间才判定（`runner.go:settleRemovedNodes`），在那之前占着名额。

8. **视图给出名额与等待原因，由服务端判断。**
   - 批次对象去掉 `blocked_by_item`，改为 `slots: {limit, in_use}`：`limit` 是 N，`in_use` 是全平台占用（决策 1）。批次列表与预览顶层的 `blocked_by_item` 保留，只表示阻止新建批次的另一个批次的队列（`reason` 为 `active_run`）。
   - 只有运行中（未暂停、停止或中断）批次的排队节点带 `wait`，每个节点只给一个原因，优先级为：`own_attempt_held`（本节点上一次升级仍占用名额，带那次的 `run_id`）> `first_node_pending`（批次还在先行阶段，带在途的那台）> `conflicts_with`（带与它冲突、正占用名额的那台）> `slots_full`。下一轮就会开始的排队节点没有 `wait`。
   - 视图从不自己读部署分布：用调度方最近一次读取（不超过 5 秒）；没有读取时不给 `conflicts_with`。
   - `wait` 是调度轮的近似：调度轮会跳过离线或已变化的节点并把名额交给下一台，视图不预判这些。

9. **每个批次先升级一台（慢启动）。** 批次里还没有节点确认到达目标版本（`succeeded`，或结果未知后又以目标版本正式重连、核实为 `target_registered`）时，批次上限为 1；有了之后为 N，且不再回到 1。
   - 先行的这台失败时，或到截止时间（传输超时加确认超时，默认约 17 分钟）仍未确认、记为结果未知时，它不再计入批次占用，下一台立即作为先行节点开始，不等保留期；结果未知的那台在保留期内仍计入全平台占用并占着自己的节点（决策 1、4），所以它不会被再次升级，与它冲突的节点也照旧等待。
   - 轮到时已不符合条件的节点（离线、已删除、已是目标版本、平台或能力变化）照串行时跳过，不占名额，也不算先行节点，下一台排队节点接着成为先行节点。
   - 排空期间回到队列的条目（节点在排空期间重连，`drain.go:requeueDrain`）不再计入占用。
   - 上限按批次计。单节点升级是只有一台的批次。继续暂停的批次会新建批次（`service.go:Create` 带 `SourceRunID`），新批次重新从先行节点开始。一个批次的成功不放开另一个批次，因为另一个批次可能固定了不同的制品，或是在目标变化后才创建。
   - 批次的熔断改为按结算顺序：批次里最近结算的 2 台（已开始且不在在途阶段，按 `finished_at` 排序）都是结果未知（`unconfirmed` 且未核实为 `target_registered`）时暂停，原因 `repeated_unknown_outcome`；在途的节点不计。N = 1 时结算顺序就是开始顺序，与原来的规则（`runner.go:pauseOnRepeatedUnknownOutcome` 按 `started_at` 取最后两台）相同。

10. **重启、领导者变化与取消。** 每个条目的协程使用 `Run` 的上下文。`Run` 退出时取消全部协程，并等每个协程最后一次按阶段比较的写入，但不等传输完成：传输随上下文取消而结束（`hub/agent_upgrade.go:pushAgentUpgrade` 在上下文结束时关闭流，`hub/agent_upgrade_transport.go:RequestAgentUpgrade` 经 `Session.Call(ctx, …)`）。此后每个条目按持久化的阶段处理，与串行时完全相同：
    - `transferring` 中被取消的写为 `observing_recovery`，原因 `server_stopped`（串行时 `runner.go:execute` 的同一分支）；
    - `draining` 中被取消的，协程放弃偏好后留在 `draining`，由下一轮的 `drain.go:requeueAbandonedDrains` 放回队列；server 重启时由 `store.RecoverAgentUpgrades` 放回队列；
    - 等待注册与观察中的条目按存储的截止时间判定（`runner.go:reconcile`）。server 重启时 `RecoverAgentUpgrades`（`service.go:New` 调用）把 `transferring`、`waiting_registration` 改为 `observing_recovery`；成员不重启而成为领导者时不运行它，它的调度轮按找到的阶段与截止时间判定，与串行时相同。

    新的领导者不接管任何协程。名额由阶段计数，所以领导者变化前后的占用相同。调度轮先结算某个条目时（截止时间到记为结果未知、观察到成功或 Agent 报告失败、批次停止），同时取消该条目的协程。排空偏好只在取得它的进程内存里（`drain.go` 的说明）：重启或领导者变化后不重新登记，网关照常路由，与串行时相同。

## 取舍

- **保持逐台、只缩短超时（未采纳）。** 超时是给慢链路和回滚留的，缩短会把正常的慢升级判为结果未知；即使每台都快，17 台仍是 17 倍的时间。
- **只按名额并发、不看部署（未采纳）。** 一个部署的两个副本若恰好落在同时升级的两台节点上，网关的排空偏好找不到别的副本，两台的 Agent 同时重启，部署整体中断；多机推理的 rank 同时离线还会让整代实例失败。冲突规则把逐台顺带得到的保证显式化。
- **按部署限制「同时下线的副本比例」（未采纳）。** 需要知道每个部署能容忍多少副本同时离线，平台没有这个事实；「至多一台」不需要新的持久化事实，在部署层面的结果与逐台相同。
- **只在内存里计数名额（未采纳）。** 进程重启或高可用切换后计数丢失，两个领导者可能各自认为有空位。名额由条目阶段推出，领取在数据库里原子判断。
- **把等待原因存进条目（未采纳）。** 原因随其他条目与实例变化，可以从现有数据算出，存下来就要维护一致性。
- **在 store 写入方强制「一台的列表就是 `node_id`」（未采纳）。** 这两个写入方是故障迁移与扩缩的路径，在这里加拒绝超出本变更的范围；决策 5 的读取条件不依赖这一点，漏读为零。
- **实例与部署都没变化时把读取复用到 60 秒（未采纳）。** 只有每个增删实例行、改部署节点的写入都推进本进程的总线代际时才安全，决策 5 列出了不满足的路径。5 秒一次的批量读取只在有空闲名额且有排队节点时发生。
- **全平台第一台成功后放开所有批次（未采纳）。** 各批次固定各自的制品与目标，一个批次的成功不证明另一个批次的构建可用。
- **先行节点结果未知时等保留期结束再放下一台（未采纳，用户 2026-12-01 决定）。** 一台连不上的先行节点会把整批拖到传输加确认再加保留期（约 22 分钟）；结果未知的节点在保留期内仍占着自己的节点与全平台计数，提前放下一台不会让它被重复升级。
- **控制台可调 N（不做）。** N 是服务端常量。

## 后果

- 17 台的批次先升级一台，成功后大约再 2 轮完成。先行节点一直连不上时，批次最多被它挡住传输超时加确认超时（默认约 17 分钟），之后下一台作为先行节点开始；批次放开之后，一台连不上的节点只占它自己的名额。
- 坏构建的影响面：先行阶段一个批次最多同时影响 1 台，最近结算的两台先行节点都结果未知时暂停（默认约 34 分钟后）；批次放开之后，坏构建（例如只在部分机型上失败）在熔断暂停前最多同时影响 N 台节点。
- N 台的传输共用 server 的出口带宽，传输超时不变，所以慢链路上可能出现更多结果未知。
- **不兼容的接口变化**：批次对象（`GET /api/v1/agent-upgrades/{id}`、批次列表的每一项、创建与停止的返回）不再有 `blocked_by_item`，改为 `slots: {limit, in_use}`；逐节点结果的排队项多出 `wait`。读取 `blocked_by_item` 的 API 令牌与 MCP 客户端需要改读批次列表或预览顶层的 `blocked_by_item`（它们保留）。发布说明写明这一点。`SERVER_UPGRADE_WAITS_FOR_AGENT` 的参数加上 `count`（全平台占用数），`node` 改为名额最晚释放的那台，en/zh 文案同时更新。
- 新建批次只被队列拒绝，所以两个批次同时钉住旧式 `/dl` 下载路径（`agentupgrade/artifacts.go:DownloadBinary`，较早的 agent 以下载方式升级时使用）的时间窗口比逐台时宽：两批的制品不同时下载返回冲突错误，与原来窗口内的行为相同，只是更可能遇到。
- 预览不再提示「多机推理和 PD 节点逐台升级」，系统自己保证（覆盖范围见决策 2）；用安装脚本或离线包手工升级时仍应逐台进行。
- Agent 不需要任何改动。
- 不新增持久化事实：名额、先行状态和等待原因都由条目阶段、条目结果和既有的批次字段（`source_run_id`、暂停、停止、中断）推出。
