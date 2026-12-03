# ADR 0110: 会话迁移——一个 `End(reason)`，按原因决定子资源，换主不依赖先后

日期：2026-12-02 · 状态：已接受，尚未实施；2026-12-03 的补充（决策 2 的 `revoked` 一行与等待一列、决策 3.2 末项、决策 2 停止一条的宽限期、「不采用的方案」）由产品负责人 2026-12-03 接受，尚未实施（产品负责人 2026-12-02 逐条决定 T1–T5；修订 [ADR 0024](0024-data-lane-no-ctrl-fallback.md)「数据通道是 ctrl 会话的子资源」的落实方式；修订 [ADR 0096](0096-inference-streams-survive-a-session-move.md) 决策 1 的「四种情形」与决策 6 的原因；依赖 [ADR 0109](0109-member-serving-state.md) 的成员状态快照与边沿）

## 背景

控制面集群里业务只在领导数据库的成员上，agent 会话也只在那里（`internal/server/app/member_forward.go:26-35`）。leader 一换，全部 agent 会话都要从一个进程迁到另一个进程。这次迁移从来没有定成一个协议：旧 leader、入口成员上的中继、agent 各按自己的周期反应，会话的每条结束路径各自决定数据通道怎么处理。ADR 0096 用「退役」保住进行中的推理流，但它是在已有的结束路径上逐条打补丁：#311 三条，GWKS-645（#323）补第四条，GWKS-655 是第五条。

结束路径（代码基线 master `435631884`；`hub/` 指 `internal/server/hub/`）：

| # | 路径 | 位置 | 数据通道今天的结局 |
|---|---|---|---|
| 1 | ctrl 读循环自行结束：agent 断开、ctrl yamux keepalive 失败、中继换成员或整体关闭（leader 上看到的都是这一条） | `hub/session.go:301`（`defer markClosed`）→ `hub/hub.go:479` `cleanup` | `watchData` 见 `closed` 后按能力退役（`endLaneOfEndedSession`，`session_closed`，#323） |
| 2 | 写 ctrl 失败：流已关闭，或 30 s 写超时（`hub/session_write.go:10`） | `hub/session_write.go:35-39` → `Session.Close`（`hub/session.go:519`） | **一律关闭**，不看能力（GWKS-655）。与 1 竞争：谁先到谁定结局 |
| 3 | 握手中 `Registered` 写失败（已登记之后） | `hub/session.go:285-287` → 经 2；`hub/hub.go:457-462` 注销 | 关闭（经 2） |
| 4 | 握手失败（登记之前）：坏令牌、协议不符、被替换的中继身份、鉴权存储暂时不可用（`session.go:221-224`）、smoke 握手（`:240-250`，不算失败，同一出口） | `hub/hub.go:457-462` | 没有通道 |
| 5 | 本成员不再是 leader | `app/member_forward.go:420-423` 每 500 ms 一次 → `DropSessions`（`hub/lane_retire.go:287`）→ `closeRetiringData` | 按能力退役（`leader_changed`）；会话已因 1 自行结束时找不到会话 |
| 6 | 同一节点重新登记 | `hub/hub.go:506` `register`，在 `h.mu` 内调 `closeRetiringData` | 按能力退役（`session_replaced`） |
| 7 | `Kick`：重新生成节点令牌（`api/nodes_core.go:440`）、删除节点（`api/node_delete.go:143`）、删除 Slurm 节点（`api/slurm_delete.go:130`）、Kubernetes 与 Slurm 节点离开集群后的清扫（`app/kube_nodes.go:129`，`app/app.go:275`） | `hub/push.go:357-361` → `Session.Close` | 一律关闭。（2026-12-03 更正：初稿写「没有任何调用方」，是只搜了直接调用、漏了作为函数值传出的五处） |
| 8 | 业务代际停止、进程退出 | `StopSessions`（`hub/session_lifetime.go:80`）取消会话工作的 ctx → 网络连接关闭 → 经 1 | 关闭（退役要 `sessionWork.begin`，此时已失败，`hub/lane_retire.go:233-236`）。资格确认一过期（`proof_expired`）整个代际就停止，同一个成员很快重新当选时也是如此（2026-12-03 补充，见决策 2 停止一条） |
| 9 | 入口成员上的中继端结束：换 leader（`hub/agent_relay.go:383-390`）、读写出错、`AgentRelay.Close`（`:97`，本成员关闭成员通道时）、GWKS-633 分支的 `AgentRelay.DropAll`（到 leader 的成员通道判为不通时） | `relayEnd.close`（`hub/agent_relay.go:230`） | 中继不碰数据通道；leader 上表现为 1，成员通道被分区时要等 keepalive（约 10 s + 30 s，`hub/yamux.go:40-41`）或 2 |
| 10 | `server_dial` 会话结束 | ctrl 经 1；登记之后拨号方 ctx 取消 `hub/hub.go:321-324`；数据通道循环看 `s.closed`（`hub/serverdial_lanes.go:93`） | 关闭（不声明能力） |
| 11 | 数据通道在会话结束之后才挂上 | `serveDataLane` 查到会话、回 ack、建 yamux 后才 `attachData`（`hub/lane.go:277,312`）；`server_dial` 同理（`hub/serverdial_lanes.go:172-175`） | `attachData` 起的 `watchData` 立即看到 `closed`，按 1 处理（#323） |
| — | 通道级：数据通道被替换 | `hub/lane.go:161` `endReplacedLane` | 按能力退役（`lane_replaced`） |
| — | 通道级：确认已死 | `hub/lane.go:202` `detachDataIfCurrent` | 关闭 |

问题不在某一条，而在结构：会话没有一个结束动作，结局取决于哪条路径先到。2 与 1 同时发生时（旧 leader 正在写、中继关了它那一端），先到的是 2 就关闭、是 1 就退役；5 与 9 谁先到决定了 GWKS-645。新加一种子资源或一种结束原因，都要改 N 处。另外，会话结束时 `deregister` 无条件把节点写成离线（`hub/hub.go:559`），在换主时可能盖掉新 leader 刚写的在线（`:525`）。

GWKS-631（入口成员停止）在本 ADR 下的映射：入口停止是 9，leader 上是 1（`session_closed`）；数据通道经同一个入口转发（`proxyTo`），一起断掉，leader 上是 `lane_dead` 或随会话结束；agent 经另一个入口重连，得到新会话。重连时长由入口的重新分发决定（GWKS-632），503 与 409 已由 #271、#305 修掉，零间隔（agent 同时连两个成员，或 leader 跨成员保持会话）属于另一项架构取舍，本 ADR 不改。

## 决策

1. **一个会话只有一个 `End(reason)`。** `hub.Session` 去掉导出的 `Close`，以及 `closeRetiringData`、`endLaneOfEndedSession`；`Hub.Kick` 保留，改为 `End(revoked)`（2026-12-03 更正，见背景第 7 行）。所有结束路径都调 `End`。`End` 幂等，第一个原因生效，后来者什么都不做。
   - **同步部分**，按顺序，只做连接与通道，不做存储读写：
     1. 在 `dataMu` 内记下「已结束」与原因，摘下当前数据通道（`dataLaneRoute` 不再看到它）；
     2. 关闭 `closed`（等在会话上的开流、`server_dial` 的数据通道循环随之醒来）；
     3. 关闭 ctrl 流与 ctrl 的 yamux；
     4. 按决策 2 的表处理摘下的通道（退役是起一个协程，ADR 0096）。
   - **异步部分**留在会话自己的协程里（`serveSession` 的 `cleanup`，`hub/hub.go:467-472`），各会话并行：排空报告队列、从表里移除（只在表里还是自己时）、`fenceReports`、各队列的 `forget`、按表的「写离线」一列写库、`onNodeGone`。所以对 N 个会话调 `End`（决策 3 的边沿）只花 N 次关连接的时间，不串行做 N 个写事务；会话在排空期间仍在表里，上面的开流得到 `errCtrlSessionClosed`，`OpenTunnel` 改等节点的下一个会话（ADR 0024 2026-11-27 补充）。
   - **锁：** `End` 不在 `h.mu` 或任何会话锁内调用；同步部分只取 `dataMu`，不取 `h.mu`。`register` 在 `h.mu` 内把旧会话换下、记下它，`h.mu.Unlock()` 之后才调 `old.End(session_replaced)`；旧会话之后的 `deregister` 发现表里已是新会话，不写任何东西。
   - **晚到的通道：** `attachData` 在 `dataMu` 内看到「已结束」时不挂上，按会话结束的原因对这条新通道执行决策 2 的策略（退役或关闭）。`serveDataLane` 与 `dialServerDialDataLane` 都经 `attachData`，两处都覆盖。`watchData` 只处理「通道自己先关」。

2. **结束原因 → 子资源策略只有一张表，`End` 查表执行，调用方不自己处理通道与在线状态。**

   | 原因 | 来自 | 当前数据通道（声明 `datalane.retire`） | 已在退役中的通道 | 写节点离线 | agent 得知什么 | 等这个节点的会话的开流（2026-12-03 补充） |
   |---|---|---|---|---|---|---|
   | `session_closed` | 1、9、10 的 ctrl 结束 | 退役 | 照常跑完 | 决策 3.5 | 退役通道上的 `lane.retire`；直连的 agent 与中继被关闭（`AgentRelay.Close`、`DropAll`）时另看到 ctrl 断开；中继改接时看不到 | 在 5 s 预算内照常等节点的下一个会话（agent 会重连到本成员）；本成员不持有会话时按决策 3.2 末项立即回答 |
   | `ctrl_write_failed` | 2（流已关闭）、3 | 退役 | 照常跑完 | 决策 3.5 | 同上 | 同上 |
   | `ctrl_write_timeout` | 2（30 s 写超时，即流自己的写截止，按 `errors.Is(err, yamux.ErrTimeout)` 判断。会话级的 keepalive 超时与连接写超时（`yamux.ErrKeepAliveTimeout`、`ErrConnectionWriteTimeout`，`Timeout()` 同样为真）说明连接已断，按 `ctrl_write_failed` 处理，与读循环的 `session_closed` 同为退役，结局不依赖先后。2026-12-03 更正：初稿写「按 `net.Error` 的 `Timeout()` 判断」，会把这两种也判成写超时） | **关闭** | 照常跑完 | 决策 3.5 | 连接关闭，agent 照常重连 | 同上 |
   | `leader_changed` | 决策 3.1 的边沿与兜底 | 退役 | 照常跑完 | 否 | `lane.retire`；中继改接 | **立即回可重试的 503**：下一个会话在别的成员上，本成员等不到 |
   | `session_replaced` | 6 | 退役 | 照常跑完 | 否（表里已是新会话） | 旧通道上的 `lane.retire`；新会话照常 | 转到新会话（ADR 0024 的按节点等待） |
   | `handshake_failed` | 4，含决策 3.2 的拒绝登记 | 关闭 | 不会有 | 否（从未登记） | 握手里已写的 `reject`（如有）；拒绝登记不写 | 不涉及（会话从未登记） |
   | `revoked`（2026-12-03 补充） | 7 | 关闭 | **关闭** | 决策 3.5 | 连接关闭；旧令牌或已删除的节点在重连时被拒 | 照常等满预算后 503，与今天相同（令牌重新生成后旧 agent 以旧令牌重连被拒 `bad_token`，除非它被重新接入；节点已删除时同样等不到） |
   | 通道级 `lane_replaced` | 数据通道被替换 | 退役 | 照常跑完 | — | 旧通道上的 `lane.retire` | — |
   | 通道级 `lane_dead` | 确认已死 | 关闭 | — | — | 无（通道已断） | — |

   - 没有声明能力的会话（旧 agent、`--data-lane=false`、`server_dial`）每一行都是关闭，与今天相同。
   - 退役的含义、`tunnel` 白名单、不设时限、agent 侧至多 4 条，全部沿用 ADR 0096。server 侧每个节点的上限是：agent 仍保留的退役通道（至多 4 条），加上半开、等 keepalive 结束的（约 40 s），加上被永不结束的 `tunnel` 流占着的（ADR 0096「不设时限」，不变）。一次换主在旧 leader 上每个声明能力的节点至多多一条，与 0096 的 `leader_changed` 相同。
   - 停止（8）不再有自己的原因，也不在 `StopSessions` 里逐个调 `End`：取消 ctx 后连接关闭，会话经 1 以 `session_closed` 结束，`retireLane` 的 `begin` 失败而关闭当前通道，退役中的通道由 `drainRetiredLane` 的 ctx 关闭（`hub/lane_retire.go:269-273`）。结局就是「全部关闭」，与今天相同；只有日志里的原因不精确，不值得一个串行循环。
     - **资格确认过期而没有否定结论时不停止（2026-12-03 补充，2026-12-03 已接受）。** 停止的条件按 ADR 0109 决策 9 区分拒绝与过期：资格确认过期、最近一次确认没有否定结论时，代际进入 15 s 的宽限期，不调 `StopSessions`，会话一个都不结束、不调 `End`，数据通道与退役中的通道照常；宽限期内新的业务请求与 agent 接入由入口以 `proof_expired` 拒绝，经闸门的写入被拒绝，控制器停下；agent 的上报不经闸门，照常落库（与今天撤下排空时相同，见 0109 决策 9）。宽限期内续期成功，什么都不结束；得到否定结论、出现别的关闭原因或宽限期用完时，与今天一样停止，本条照旧。换主不受宽限期影响：会话照常由领导处理器以 `leader_changed` 结束（决策 3.1）。不变式是 0109 决策 9 的：没有有效资格确认就不接纳新的业务请求、不提交经业务写入闸门的写入。失败场景（soak 第 4 轮）：一次存储卡顿后同一个成员约 2.6 s 后重新当选，资格确认在卡顿中过期、1.1 s 后已恢复，但停止与重新装配用了约 11 s，其间全部会话被结束、agent 重连，安静期内出现一次 12.8 s 的业务中断；按本条，会话不动，中断约 1.1 s。
   - **GWKS-655 在这张表下的结果：** 旧 leader 写 ctrl 时中继关了它那一端，2 以 `ctrl_write_failed` 先到，或 1 以 `session_closed` 先到，或 3.1 以 `leader_changed` 先到，结局都是退役，`tunnel` 流跑完。GWKS-645 同理，包括通道晚于结束才挂上的 11。
   - 退役日志的 `reason` 取自这张表：原有的四个值不变（文档与 soak 判定已按它们检索），新增 `ctrl_write_failed`，让 soak 能单独数这一类（GWKS-655 的要求）；`ctrl_write_timeout` 不退役，记在 `agent disconnected` 这一行新增的 `reason` 上。

3. **换主的迁移顺序：各方独立，结果不依赖先后。**
   1. **旧 leader 在自己的状态边沿上结束会话，另有电平兜底。**
      - 快路径：会话的结束不单独订阅。app 的**领导处理器**是 `memberstate.Owner.Watch` 上唯一同时管控制器与会话结束的订阅方（ADR 0109 决策 2）。每一次回调按同一条规则、依次：
        1. `memberstate.CrossedLoss(prev, cur)`（`prev` 按领导者行事，而 `cur` 不再如此或 `RoleEpoch` 前进了；`RoleEpoch` 在 `DatabaseRole` 每次由真变假时加一，所以合并掉的「新鲜 → 过期 → 新鲜」也算一次失去，控制器会重启）时取消正在运行的控制器，等它退出最多 5 s（随档位放大），然后在同一个有上限的 context 里照今天一样 `NoteSchedulingLeadership(false)`（0109 决策 2）；
        2. `memberstate.LostSessions(prev, cur)`（仍按 `LeaderEpoch`）时调 `Hub.EndSessions(leader_changed)`；
        3. `memberstate.GainedLeadership(prev, cur)`（按 `RoleEpoch`）时等上一任期的控制器退出（不设上限；第 1 步已经取消了它，所以这一步会结束）、开始调度领导、启动控制器、重置 `server_dial` 退避（决策 3.6）。
        4. 处理完把 `cur` 记为「已处理到的快照」（一次原子写），供兜底读。处理器的 `Watch` 按业务代际订阅，并且要等上一代的控制器退出之后才订阅：第一次回调 `prev` 为空，「已处理到的快照」随这一代的 hub 一起重置（为空）。

        合并的「失去又重新当选」（`prev` 是自己@e、`cur` 是自己@e+2）因此先取消上一任期的控制器、再结束会话、再开始新的领导，不会挂住。`LostSessions` 可能晚于失去角色才成立（少数派的旧 leader 在持有期 `HoldWindow` 之后才放开会话，0109 决策 2 与其 T3），那时第 2 步在那一次回调里结束会话。`EndSessions` 在 `h.mu.RLock` 内取一份会话列表，放锁后逐个调 `End`（只关连接，决策 1）。hub 不知道 0109。
      - 第一次回调 `prev` 为空，`LostSessions` 等于「此刻不持有会话」，晚订阅（新代际的 hub 在已不领导时才建好）也会结束遗留的会话；`LostSessions(prev, cur)` 是 `(!Holds(cur) && (prev == nil || Holds(prev) || prev.LeaderEpoch != cur.LeaderEpoch)) || (Holds(prev) && Holds(cur) && prev.LeaderEpoch != cur.LeaderEpoch)`（`Holds` 即 `HoldsSessions`，0109 决策 2），`LeaderEpoch` 在 `Leader` 于两个非零 id 之间变化、`LeaderHeld` 由真变假时都加一；所以中间的快照被合并时，丢失又夺回（自己 → 别人 → 自己）与别人 → 自己 → 别人都触发，这时结束的会话由中继以同一会话 id 重新登记回来，等同 `leader_changed` 加一次重登记。
      - 先停控制器再结束会话是尽力而为，不是栅栏：旧控制器的非调度写入（普通连接池上的约 40 个 `Set*`）照样能提交，卡过上限的控制器也照样能写，与今天相同（0109 决策 2）。经中继的会话不受这段等待影响（中继自己改接，旧 leader 上是 `session_closed`，结局相同）；`server_dial` 会话最晚在这个上限之后结束。
      - 兜底：`hub/session_end.go` 里一个 500 ms 的循环，在 `!holdsSessions()`、还有未结束的会话、并且下面两条之一成立时，调 `EndSessions(leader_changed)`（0109 决策 2）：
        - `handledThrough() != nil && handledThrough().SessionsVersion == Load().SessionsVersion`：处理器已按顺序处理过当前这一版与会话有关的状态，兜底只补它漏掉的竞态；`handledThrough()` 为空算没处理过。`SessionsVersion` 只在 `Leader`、`LeaderFresh`、`LeaderHeld`、`LeaderEpoch`、`RoleEpoch`、`DatabaseRole` 变化时前进（0109 决策 1）：按快照指针比几乎永远不等（内容不变的重新发布每秒约两次），按全部内容的版本比也不行（资格确认续期约每 4 s、余量采样每 10 s 都让它前进，「卡住」那一条永远等不到）。用「已处理到哪一版」而不用「正在处理」的标志，是因为所有者替换快照之后、处理器标记自己开始处理之前有一个窗口，只看标志的兜底会在那里抢在控制器停下之前结束会话。
        - `now - Load().SessionsSince > 5 s × 档位`（`SessionsSince` 是这一版第一次发布的单调时间，0109 决策 1）：处理器卡住时兜底照样动作，会话不会被永远留住。hub 不自己记时间。

      这是 0109 的棘轮唯一放行的电平式兜底（0109 决策 2）。「未结束的会话」是 hub 的一个原子计数：`register` 在 `h.mu` 内、与插入表同时加一，并在插入之前置会话的原子标志 `registered`；`End` 第一次生效时只在 `registered` 为真时减一（登记之前就失败的握手不减）；生命周期表每一行断言它回到 0。往上漂只多一次空的 `EndSessions`，往下漂会悄悄关掉兜底，所以要断言。所以已结束、还在排空的会话不会让它每 500 ms 复制一次会话表；代价是三次原子读。循环由 `StartSessions` 经 `sessionWork.begin` 启动、计在会话工作里，ctx 取消时退出；`holdsSessions` 为空（单机）时不启动。它只防边沿被漏掉（订阅时机、实现缺陷），是 `server_dial` 会话不会卡在旧 leader 上的保证：那种会话没有中继，agent 也不让第二条控制连接顶替当前那条（`agent/conn/serverdial_lanes.go:93-94`）。
   2. **不持有会话的成员不登记会话。** `Hub` 构造时拿到三个只读函数（决策 7）：`holdsSessions func() bool`，app 传 `memberstate.HoldsSessions(owner.Load())`（一次原子读）；`handledThrough func() *memberstate.Snapshot`，app 传领导处理器「已处理到的快照」（一次原子读），只给兜底用；`observationsStarted`，给决策 3.5 的离线写用。单机 server 都不传，`holdsSessions` 恒为真。三处检查，最后一处是栅栏：
      - **升级之前**：`Hub.ServeWS`（直连的 agent，以及别的成员经成员通道转来的中继连接）对 ctrl 连接先查，不持有就回 HTTP 503，不做 WebSocket 升级与握手。中继的 `attach` 因此失败，按 `relayAttachRetry` 250 ms 重试，首次接入与已接上的一样（`hub/agent_relay.go:304-309`），不把 agent 的连接拆掉。进程内管道由 `memberAgentRelay.attach` 按同一份快照的 `RelayTarget` 选择（`app/member_agent_relay.go:55-62`），不持有时不会选它。数据通道同样先查，不持有就回 503，不进 3 秒 hello 等待（`hub/lane.go:289`）；agent 按 ADR 0096 决策 3 的快速重试处理 503。
      - **握手里、写库之前**：`recordHandshakeFacts`（`hub/session.go:277`）之前再查一次，不持有就按握手失败结束，不写握手事实。
      - **`register` 内**：在 `h.mu` 内、插入表之前查。ADR 0109 先原子替换快照、再关闭旧快照的各个通道，`EndSessions` 的列表也在 `h.mu` 内取，所以每一次登记要么被拒，要么出现在边沿之后那次 `EndSessions` 的列表里。被拒的登记经握手失败结束，不回 `reject`（`reject` 会让 agent 进入 5 分钟退避）；中继已接上过的 250 ms 后重试，首次接入的经 `relayRefused`（`hub/agent_relay.go:337-338`）结束连接、agent 按通常的退避重连（1 s，再被拒时 2 s、4 s）。前两处检查让这种情形只剩检查与登记之间的几毫秒。
      - **不持有会话的成员不让开流等会话（2026-12-03 补充，2026-12-03 已接受）。** ADR 0024 的按节点等待（`hub/session_wait.go:190,263-290`，5 s 预算）在本成员不持有会话时没有意义：节点的下一个会话会登记到别的成员。规则：进入等待时 `!holdsSessions()`，立即以 `ErrDataLaneUnavailable` 回答（代理映射为带 `Retry-After` 的可重试 503，`message` 为 `agent session moved to another member`）；已经在等的，`EndSessions` 每次运行都唤醒 `h.waits` 里所有节点的等待者（不只是这次结束的会话所在的节点），醒来后再查一次，不持有就同样立即回答。只唤醒这次结束的节点不够：中继先改接时，旧 leader 上的会话在 `holdsSessions()` 仍为真时以 `session_closed` 结束（0109 决策 1 末段的立即让位也不改变 `HoldsSessions`），开流随即等「这个节点的下一个会话」；之后的 `EndSessions` 只遍历表里还在的会话，这些节点不会被单独通知。等待者先登记等待、再查 `holdsSessions`，查与登记之间的边沿不会漏掉。唤醒全部等待者每次边沿一次，数量就是此刻在等的开流数。本成员仍持有会话时（agent 断开后会重连到这里）照旧等满预算。这是决策 2 表最后一列的规则，只读 `holdsSessions`，不新增状态。失败场景（soak 第 4 轮）：leader 让位后它在约 3 s 里接纳的 23 个推理请求，在本成员上等一个已经被中继移到新 leader 的会话，8–10 s 后才得到 503；按本条（加上 0109 决策 1 末段的立即让位），它们立即得到可重试的 503。把这类从未开出的请求转给新 leader（不回 503）不采用，见「不采用的方案」。
      - `HoldsSessions(s)` 是 `s.Leader == 0 || (s.Leader == s.Self && s.LeaderHeld)`（0109 决策 2），`Snapshot.Leader` 只随**成功**的观察改变。一次成功的观察说 leader 是别人时为假，与今天关闭会话的条件相同（`member_forward.go:420`）；新增的一种是少数派的旧 leader：观察一直失败、超过持有期（10 s × 档位，0109 的 T3，产品负责人 2026-12-02 确认）后也为假，会话随之以 `leader_changed` 结束、登记被拒。它不是 0109 的业务就绪：观察过了新鲜期（`LeaderFresh` 为假）时 0109 以 `no_known_leader` 拒绝新的 agent 控制连接，`HoldsSessions` 在持有期内仍为真，已有的会话保留——持有期内留着旧的、不收新的，与本决策一致。
   3. **中继独立改接。** 入口成员的中继读同一个所有者的 `memberstate.RelayTarget(Load())`（`LeaderFresh` 时为 `Leader`，否则为 0、等待，与今天的 `observedLeader` 相同），在 `LeaderChanged()` 上等变化（只在 `SessionsVersion` 前进时关闭，资格确认续期与余量采样不会唤醒 1000 条中继），取代 250 ms 的复查（ADR 0109 决策 2）；只有一个非零、且不同于当前这一端的 `RelayTarget` 才算换了成员，才关旧端、接新端（`hub/agent_relay.go:364-398`）。它先于还是晚于 3.1 都可以：先关旧端，旧 leader 上是 `session_closed`；晚关，是 `leader_changed`；结局相同。中继与 hub 读同一个所有者，所以中继不会按新快照接到旧 leader 的进程内管道上、而旧 leader 的 hub 按旧快照放行（`app/member_agent_relay.go:55-62`）。
   4. **数据通道随会话结束，在任何成员上都一样。** 数据通道只在 leader 的 hub 上终结，非 leader 成员只是逐字节转发这条 WebSocket（`member_forward.go:proxyTo`）。旧 leader 的 `End` 退役它并在上面发 `lane.retire`，或者它晚于结束才挂上、由 `attachData` 按同一策略处理（决策 1）；agent 经入口重拨，按 ADR 0096 决策 3 与 ADR 0024 的 3 秒 hello 等待接到新 leader 上中继重放出来的会话。
   5. **只有持有会话的成员写节点离线；离线写与重新登记互斥。** 表中「写节点离线」为「决策 3.5」的几行，在会话自己的协程里、`fenceReports` 之后执行。这里有两个竞争：
      - **跨成员**：中继先于旧 leader 观察到换主，旧 leader 上的会话以 `session_closed` 结束，此刻 `holdsSessions()` 仍为真；它的离线写可能落在新 leader 的 `register` 写在线（`hub/hub.go:525`）之后。
      - **同一 leader**：agent 断开后 0–250 ms 内重连回同一个 leader（网络抖动；持有其中继的入口成员停止，GWKS-631，这时每个经中继的节点同时发生），新会话的在线写先落，旧会话的离线写后落。今天离线写紧跟出表，通常先于重连；但 `fenceReports` 在慢存储上要等在途的报告写完，同样可能晚到。

      决定（产品负责人 2026-12-02，T4 方案 1）：按节点的待写离线记录让离线写与重新登记互斥，写之前再等一次「结束之后开始的观察」。`holdsSessions()` 为假时不写；单机 server 的结果与今天相同；不写离线时 `onNodeGone` 与各队列的 `forget` 照做（只动本进程内存）。

      - hub 在 `h.mu` 下持有 `pendingOffline map[string]*pendingOffline`（按节点 UUID），一条记录是 `{owner *Session, writing bool, cancel, done chan struct{}}`。会话出表时（只在表里还是自己时）在同一次 `h.mu` 内放入自己的记录。会话出表的两处都走这个协议：`serveSession` 的 `cleanup`，以及握手里已经登记、`Registered` 写失败的那条出错路径（`hub/hub.go:457-462`），后者不再直接写离线。
      - `register` 在 `h.mu` 内取出这个节点的记录：还没开始写的，删掉并关闭它的 `cancel`（取消，等待中的所有者立即醒来，不用等满上限）；已经在写的，记下它的 `done`，放锁后、写在线之前等它（一次写事务）。同一节点的两个握手（重复的 agent）可以等同一个 `done`。
      - 结束的会话在集群里先等观察：在 `Superseded()` 上循环，直到某份快照来自会话结束之后才**开始**的那次观察，或等满随档位放大的 3 s，`cancel` 关闭或会话工作的 ctx 取消时不等。「之后开始」按观察序号比，不按时钟比：会话结束时记下 `n = Owner.ObservationsStarted()`（app 以只读函数传入，一次原子读，存进 `sessionEnd.observedBefore`），等到一份 `ObservationSeq > n` 的快照（R13；失败的尝试也占号，所以「之后开始」的成功观察一定带更大的号；`ObservationSeq` 单调，比当前快照旧的结果被所有者丢弃，定时器发布的快照沿用上一个号，都不会误满足 `> n`）。不比时钟：那要求结束时刻与 `ObservedAt` 出自同一个单调时钟，一经 `.UTC()`/`.In()` 就失去单调读数，测试注入的 `h.now` 又与所有者的时钟无关。单机 server 不等。
      - 然后在 `h.mu` 内认领：记录还是自己的、且 `holdsSessions()` 为真，才置 `writing`、放锁写离线；写完（或决定不写）在 `h.mu` 内删掉自己的记录、关闭 `done`。`done` 只由所有者关闭、只关一次；记录已被取消的所有者什么都不做，`done` 不关也无妨，没有人会等一条没被认领的记录。
      - 两个竞争都消掉：同一 leader 上的重连取消或等待离线写，在线写总在后面；跨成员的情形由「结束之后开始的观察」告诉旧 leader 它已不持有会话。只用一次「下一份快照」不够：旧 leader 在换主之前发出、很慢才返回的那次观察（超时 2 s，慢档位更长）会在会话结束之后发布「仍是自己」。
      - 记录只在内存里，不新增持久化事实；寿命从出表到写完或下一次登记，至多等待上限加一次写；`StopSessions` 等会话工作结束，所以停止之后不剩记录。节点在等待中被删除时，离线写更新 0 行，无害。
      - 剩下的窗口：观察在等待上限内一直失败（旧 leader 不知道换主），仍会写，由新 leader 上的首次状态上报纠正，与今天相同。
      - 代价：集群里 agent 真的掉线时，离线标记最多晚约 3 s（慢档位按倍数）写入；调度的失联宽限（`StaleAfter` 90 s、控制器的 watching 规则）远长于它。

   6. **`server_dial` 跟随持有者重拨。** `RunServerDialReconnect` 是不分 leader 的业务后台循环（`app/business_workers.go:39`），followers 也在拨，失败一直累积到 5 分钟一档（`hub/hub.go:381-383`），换主后新 leader 可能要等 5 分钟才拨它的 `server_dial` 节点；决策 3.2 之后 followers 的成功拨号也会变成失败。改为：
      - 每一轮读一次 `owner.Load().DatabaseRole`（`Leader == Self && LeaderFresh`，0109 决策 2），为假就跳过这一轮，不拨、不计失败；少数派的旧 leader 因此不再拨。单机 server 不传，照常拨。
      - 领导处理器在第 3 步（`GainedLeadership`，按 `DatabaseRole`，0109 决策 2）启动新控制器之后，调一次新的 `Hub.ResetServerDialBackoffAll()`，下一轮立即拨全部节点（每个节点的拨号本来就各自限并发与超时）。
      - 到达的上限：新 leader 在选举后约 2–6 s 就开始拨，但少数派的旧 leader 要到持有期满才放开这些节点，agent 又不接受第二条控制连接，所以一个 `server_dial` 节点换到新 leader 要等旧 leader 的持有期满，再等新 leader 的下一次重拨：标准档与慢存储档约为持有期加 10 s（约 20 s），@200ms 档要 2–3 个退避步，约 40–90 s（0109 决策 2 的 `server_dial` 一行；持有期 10 s × 档位）。

   不变式（L2 与 soak 断言，见验证）：每个成员上打开的数据通道数等于表中会话挂着的加上退役中的（决策 8 的计数）；一次换主之后，每个声明能力的 agent 在有限时间内在新 leader 上恰有一条当前数据通道；以 `leader_changed` 结束、或结束时本成员已不持有会话的会话，不把节点写成离线。

4. **数据通道不改走中继。**

   分析留下的问题是让中继也改接数据通道，由同一个执行者同时搬两条通道。好处是真的：agent 在换主时不用重拨数据通道，`stale_session`、`no_known_leader` 与 ADR 0096 决策 3 的 3 秒快速重试都用不上；新 leader 上的会话不再有一段 `none` 态，数据面的流不会在这几秒里挤上 ctrl（ADR 0024 要防的正是这个，0096 把它当作接受的代价）。

   不采纳，理由：
   - **入口成员的开销按字节算。** 今天非 leader 成员把数据通道当一条升级后的连接逐字节拷贝，每条通道两个协程，不解析 yamux。改走中继，入口成员要终结 agent 的数据 yamux、在到 leader 的另一条 yamux 上逐流拼接：每个推理请求多三个协程（`relaySplice`）、一次开流，两侧各一份最大 16 MiB 的自适应接收窗口。每个推理请求、每个模型与镜像传输的字节都多过两层 yamux，正是规模规约里「逐请求触发的路径」，而控制面集群「不增加容量」（`control-plane-cluster.md`），这份开销没有收益来抵。
   - **退役要在中继里再实现一遍。** 中继要在换主时保留旧 leader 那一端直到上面没有 `tunnel` 流、新流走新端，还要吃掉旧 leader 发来的 `lane.retire`。hub 上的退役仍要为直连与 `server_dial` 保留，于是有两份退役实现。
   - **要动成员通道的协议。** 中继要把 `DataHello` 带到 leader，滚动升级期间成员版本不同，要在成员通道上协商能力；本 ADR 不需要任何协议改动。
   - **它修的不是这批缺陷。** 645、655 与 0096 那一类都是「结局取决于先后」，决策 1–3 不搬数据通道就消掉了它们。
   - 0096 已以明确的理由拒绝把会话预先标为双通道（「取舍」最后一条），本 ADR 不重开。

   剩下的 `none` 窗口：agent 收到退役通知后快速重试约 3 s（`agent/conn/datalane_retire.go:37-39`），之后回到数据通道的通常退避（至多 30 s）；慢档位上观察新鲜期放大到 6–12 s，窗口可能这么长。这期间新开的数据面流（`logtail`、模型、镜像、遥测，不只 `tunnel`）走 ctrl（`hub/lane.go:77-82`），只有已经等在 `OpenTunnel` 里的等通道。为让重新考虑的条件可以量，新会话第一次挂上数据通道时，`data lane attached` 一行记 `since_registered_ms` 与此前在 ctrl 上开过的数据面流数（`ctrlDataPlaneStreams`）。重新考虑的条件：L2 或三成员 soak 里这个窗口的 p99 超过 5 s（ADR 0024 的等待预算），或窗口内 ctrl 上的数据面流造成心跳或 RPC 超时。

5. **线格式不变。** agent 协议不改：`lane.retire`、`datalane.retire`、`DataHello`、`stale_session` 原样使用；成员通道不改：拒绝登记用 HTTP 503 或关闭连接表达，中继已有的重试处理它。混合版本与 ADR 0096 决策 7 相同；新 server 只是在更多路径上退役，对不认识能力的 agent 仍然关闭。新版之前的 leader 保留它电平式的 `DropSessions`，单独也能工作。soak 判定要认识新原因 `ctrl_write_failed`。

6. **本 ADR 对 ADR 0109 的要求。** 逐条对照 ADR 0109（未注明的都在其决策 2）：

   | # | 要求 | 0109 |
   |---|---|---|
   | R1 | `HoldsSessions(s) = s.Leader == 0 \|\| (s.Leader == s.Self && s.LeaderHeld)`；`Leader` 只随成功观察改变，第一次成功观察之前为 0 | 决策 1 的字段表、决策 2：有 |
   | R2 | 先原子替换快照，再关闭旧快照的通道 | 有 |
   | R3 | `Watch` 第一次回调 `prev` 为空（订阅时按电平），之后按发布顺序；允许合并；`LostSessions` 对合并安全（`LeaderEpoch` 在 `Leader` 换人与 `LeaderHeld` 由真变假时加一），覆盖别人 → 自己 → 别人；`CrossedLoss`、`GainedLeadership` 按 `RoleEpoch`（`DatabaseRole` 每次由真变假加一） | 有，带性质测试 |
   | R4 | 同一订阅方的回调串行、不重叠，在它自己的协程里运行；慢回调不挡所有者，也不挡别的订阅方 | 有，带测试 |
   | R5 | 每次成功观察都发布新快照；`Superseded()` 每次发布都关闭（决策 3.5 等它），`Changed()` 只在 `ObservedAt`、`ObservationSeq` 以外的字段变化时关闭（`Watch` 等它），`LeaderChanged()` 只在 `SessionsVersion` 前进时关闭（中继等它）；`LeaderFresh`、`LeaderHeld` 的到期由所有者的定时器发布 | 有 |
   | R6 | 中继、转发、hub、控制器读同一个所有者；中继读 `RelayTarget`，等 `LeaderChanged()` | 有 |
   | R7 | 所有者在成员进程启动时建好，早于第一个业务代际与它的 hub；`holdsSessions` 在 hub 构造时给定 | 有 |
   | R8 | 一个领导处理器，按业务代际订阅、等上一代的控制器退出后才订阅，每次回调同一条规则：`CrossedLoss` → 取消控制器、`NoteSchedulingLeadership(false)`（至多等 5 s × 档位）；`LostSessions` → `EndSessions`；`GainedLeadership` → 等旧控制器退出（不设上限）→ 启动 → 重置 `server_dial` 退避；处理完记下「已处理到的快照」；顺序是尽力而为 | 有 |
   | R9 | 决策 3.1 的兜底是「`hub/` 里不再有观察服务状态的定时器」棘轮唯一放行的一处（`hub/session_end.go`），放行条件是 `handledThrough()` 非空且 `SessionsVersion` 与 `Load()` 相同，或 `now - Load().SessionsSince > 5 s × 档位` | 有 |
   | R10 | `GainedLeadership` 与 `server_dial` 按 `DatabaseRole` | 有 |
   | R11 | （撤回：原为「`ObservedAt` 是观察开始的单调时间」，决策 3.5 改按 R13 的序号比，不再比时钟） | — |
   | R12 | 快照带 `SessionsVersion`（只在 `Leader`、`LeaderFresh`、`LeaderHeld`、`LeaderEpoch`、`RoleEpoch`、`DatabaseRole` 变化时前进）与 `SessionsSince`（这一版第一次发布的单调时间）；处理器处理完每次回调后原子地记下「已处理到的快照」，以只读函数（`handledThrough`）给 hub | 决策 1 的字段表、决策 2：有 |
   | R13 | 快照的 `ObservationSeq`（尝试开始时取号，失败的尝试也占号，单调：比当前快照旧的结果被丢弃，定时器发布的快照沿用上一个号）与 `Owner.ObservationsStarted()`；决策 3.5 据此判断「结束之后开始的观察」 | 决策 1 的字段表、决策 2 的接口：有 |

   0109 改动这些条目时须同时修订本 ADR。

7. **状态的所有者（ADR 0066 的写法用在 server 上）。**
   - **会话的结束状态归 `hub.Session`。** `closed`、`closeOnce` 与新的结束原因同一时刻失效，收成一条记录 `sessionEnd{once, reason, observedBefore, done}`（`observedBefore` 是决策 3.5 在结束时记下的 `ObservationsStarted()`），另加原子标志 `registered`（兜底计数用）；结束原因 `revoked` 在同一张表里，额外关闭这个节点所有退役中的通道：不论是哪个会话退役的，也不论表里此刻有没有这个节点的会话（删除节点时常常没有）。会话自己的 `lanes` 只记它自己退役的通道，到不了先前会话留下的，所以由 `Hub` 按节点记录退役中的通道（见下一条）；`Kick` 先 `End(revoked)`，再关闭这个节点的全部退役通道（2026-12-03 更正：初稿写「遍历 `lanes`」，范围比本条要求的窄）。与 `Kick` 并发开始的退役不在这次关闭里：另一种结束先拿到第一原因（ctrl 断开、`DropSessions`）、并发的 `register`、晚到通道的退役、`retireLane` 在 `begin` 与登记之间的一小段。为这个窗口划界的是退役通道不接新流（server 不再在上面开流，agent 开的流在接受时就被重置），所以漏掉的通道上只有撤销那一刻已经开着的 `tunnel` 跑到结束，暴露面与 `Kick` 前一刻开出的请求相同；关掉它要按节点记撤销标记，是新增状态，不做。这比今天的 `Kick` 更强（今天只关当前通道）：凭证被收回或节点被删除后，这个节点的任何通道都不该再承载流量，退役中通道上的推理流也一样；「已结束」与原因要在 `dataMu` 内可读（决策 1 的晚到通道），所以记录由 `dataMu` 保护，`done` 通道照旧供不取锁的一方等待。当前通道与各通道记录（`data`、`lanes`）已在 `Session` 上。退役中的通道仍由它们自己的等待协程持有、计在会话工作里（ADR 0096），计数见决策 8。
   - **表的成员关系归 `Hub`**：注销照旧在会话自己的协程里；`Hub` 加三个只读依赖 `holdsSessions`、`handledThrough` 与 `observationsStarted`，构造时给定、不再改（ADR 0066 决策 5、8）；加一个原子计数「未结束的会话」（决策 3.1 的兜底）；加按节点的 `pendingOffline`（决策 3.5），与 `sessions` 同在 `h.mu` 下、同一个键，由写离线的会话、`register` 与 `StopSessions` 清理；加按节点的退役通道索引 `retiring`（只在内存，用自己的锁，不在 `h.mu` 下）：`retireLane` 把退役计入会话工作之后登记，退役返回时（自行结束、被 `revoked` 关闭或 `StopSessions`）注销，节点的最后一条退役通道离开时连同键一起删掉；`revoked` 在锁外关闭其中这个节点的全部通道（2026-12-03 补充，随决策 7 上一条的更正）。`hub` 今天没有字段分类测试，本 ADR 的实现加上 `TestEveryHubFieldIsClassified`。`server_dial` 的「本成员是 leader」由 app 以同一种只读函数传给重拨循环。
   - **服务状态归 ADR 0109 的所有者**；订阅与接线在 app。`memberForward` 去掉 `sessions`、`drop` 两个依赖。
   - **agent 侧不变**：退役中的通道集合 `conn.RetiringLanes` 仍归 agent 进程（ADR 0096）。
   - 不给 `Controller`、`NodeRuntime` 加字段，不碰 controller，`controller_struct_*` 预算不受影响。`hub.Session` 没有字段分类测试（不像 `Engine`、`Controller`），本 ADR 不新增，只保证字段数不增。新代码放 `hub/session_end.go`：`session.go`（594 行）、`hub.go`（576 行）只删不加。新代码取时间用 `h.now`（`bare_time_now_ctrl_hub` 预算）。

8. **可观察。**
   - 每个 hub 维护两个计数（原子量，不进库）：`dataLanesOpen`（数据通道的 yamux 在 `serveDataLane`、`dialServerDialDataLane` 建好时加一，`CloseChan` 触发时减一）与 `dataLanesRetiring`（`drainRetiredLane` 开始时加一、返回时减一；与决策 7 的按节点退役索引是同一个生命周期，可以直接由它求和）；挂着的数由表算出。`Hub.DataLaneCounts() (open, attached, retiring int)` 读它们，读时遍历一次表，只在被问时发生。
   - 成员观察已经答 `agent_connections`（`app/cluster_upgrade_route.go:67-71`），在它旁边加 `data_lanes{open, attached, retiring}`，L2 与 soak 逐成员轮询，断言安静时 `open == attached + retiring`（建立与关闭的瞬间允许差一）。DTO 按 API 契约规约补字面 JSON 与 round-trip 测试。
   - 日志：`agent disconnected` 加 `reason`；退役日志的原因见决策 2；`data lane attached` 的首次挂上字段见决策 4。

## 不做的事

- ADR 0096 列出的都不变：成员进程停止、VIP 漂移时旧 TCP 上的流、控制面那一端的流、跨进程在途计数。
- 入口成员丢失时的零间隔（GWKS-631 留下的架构取舍）。
- 新 leader 上 `none` 窗口不在本 ADR 缩短（决策 4）。
- 按会话身份做条件写的离线标记（需要新的持久化事实；决策 3.5 用内存记录代替）。

## 不采用的方案

- **把从未开出的请求转给新 leader，而不是回 503（2026-12-03 补充，2026-12-03 已接受：不采用）。** 让位的成员已经接纳、但还没在任何地方开出的推理请求，可以经成员通道再转一次给新 leader，客户端看到的是一次慢一些的成功而不是 503。要做到它需要：
  - 证明这个请求「从未开出」：没有开出隧道流，也没有一个字节送到引擎；在流头写出之后可能失败的每一条路径上（流被 reset、流头已写但没有回答）都要成立。分错一次就会让一次推理完成两次，按两次计费，或者一次工具调用执行两次。
  - 在隧道开出之前把请求体留在内存里；带图片或长提示的请求体在最忙的路径上逐请求占内存，不在上限内的就不能转。
  - 两跳：从 follower 转到旧 leader 的请求会再从旧 leader 转到新 leader，经过两次成员通道、两次准入，计量只能算一次。
  - 改动 ADR 0024（数据通道失败时不在同一条路上重发）、ADR 0109 决策 3（既不是 leader、也不是有通道的 follower 的成员要「转发」）与 `control-plane-cluster.md` 的「边界」，要单独的 ADR。

  决策 3.2 末项与 0109 决策 1 末段已经去掉了 8–10 s 的悬挂，代价只是一次可重试的 503，不改任何已有的规则。重新考虑的条件：本补充落地后，在 `slow-storage@100ms` 的选举超时下重跑三成员 soak，「杀掉一个 follower」这一类故障仍超出预算，并且产品负责人要求推理请求不经客户端重发就挺过一次 leader 变化。

## 取舍

T1–T5 都由产品负责人在 2026-12-02 逐条决定，结果写在每一条里。

- **T1 写 ctrl 失败时退役还是关闭：** 产品负责人 2026-12-02 决定，流已关闭（`ctrl_write_failed`）退役，30 s 写超时（`ctrl_write_timeout`）关闭。流已关闭是 655 那一类：agent 在中继后面好好的，只是这一端被拆了，退役让推理流跑完。写超时说明 agent 30 秒没读 ctrl，处于不明状态；退役会让它上面的 `tunnel` 流一直留到 keepalive（约 40 s）或自然结束、没有时限，关闭则立即 reset，还没拿到响应头的请求由网关的连接级重试换副本（ADR 0023）。代价：ctrl 被大块期望状态卡住、数据通道其实健康的 agent，上面的流会被切断。两种情况在本地就能区分，不改线格式。
- **T2 按 `HoldsSessions` 拒绝登记与结束会话。** 真实代价有两处。
  - 新 leader 在第一次成功观察到自己当选之前拒绝登记：一次观察最长 2 s（`memberLeaderObserveTimeout`），正常时窗口约 0.5–2 s；观察失败不改 `Leader`，观察一直失败时拒绝一直持续到第一次成功观察，而这段时间里它的业务本来也在新鲜期过后回 503 `no_known_leader`。今天成员通道在这段时间里本来就以 `not_the_leader` 拒绝（`member_forward.go:255-261`），新增的只是检查与登记之间的缝，以及旧 leader 进程内管道那一条。产品负责人 2026-12-02 决定采用决策 3.2 的升级前检查，让拒绝以 503 出现、中继 250 ms 重试，agent 的连接不被拆掉；`register` 只作栅栏，被它拒绝的首次接入要多一次 1 s 起的重连。
  - 随 0109 的持有期而来：一个真正的 leader 在慢存储上观察一直失败、超过持有期（10 s × 档位）时，`LeaderHeld` 变假，它会以 `leader_changed` 结束全部会话（数据通道照常退役）、拒绝新的登记，直到下一次成功观察；agent 经中继改接，等 `RelayTarget` 重新有值。今天这种 leader 不赶走会话。持有期由 0109 的 T3 决定（产品负责人 2026-12-02 接受 10 s × 档位），本 ADR 不另作决定。
- **T3 数据通道不走中继：** 产品负责人 2026-12-02 决定接受 `none` 窗口（快速重试约 3 s，慢档位上之后按通常退避至多 30 s，期间新开的数据面流走 ctrl），同时按决策 4 记录首次挂上的时延与 ctrl 上的数据面流数，超过决策 4 的条件再议。
- **T4 会话结束时的离线标记：** 产品负责人 2026-12-02 决定选方案 1（决策 3.5）。跨成员与同一 leader 两个竞争都消掉，不新增持久化事实。代价是 hub 多一张按节点的表（有寿命上限、有清理测试）、集群里真掉线的离线标记晚约 3 s。
  - 未采用的方案 2：不等，出表后立即按 `holdsSessions()` 判断写或不写。没有新状态，同一 leader 的重连与今天一样通常不受影响（离线写紧跟出表）；中继先于旧 leader 观察到换主的那一种仍可能把节点短暂写成离线，由新 leader 上的首次状态上报纠正（今天的行为）。
  - 也不能只加「等一次观察」而不加记录：它把同一 leader 的重连变成必然的竞争，GWKS-631 那种事件里每个经中继的节点都会中。
- **不让开流等会话**（2026-12-03 补充，2026-12-03 已接受）：本成员不持有会话时，等待中的开流立即得到 503，而不是等满 5 s 再得到同一个 503；没有代价，等待在这种情形下不会成功。客户端仍要重发（server 不转给新 leader，见「不采用的方案」）。
- **宽限期中保留会话**（2026-12-03 补充，2026-12-03 已接受）：取舍见 ADR 0109 决策 9。对会话的代价是：宽限期内 agent 连着一个不接纳业务的成员，最多 15 s。
- **T5 纯边沿还是边沿加兜底：** 产品负责人 2026-12-02 决定边沿加兜底（决策 3.1）：兜底每 500 ms 一次原子读加 `RLock` 与 `len`，让漏掉的边沿无害，`server_dial` 也不会卡住；纯边沿要求 0109 的订阅与发布永远正确，一次缺陷就会让 `server_dial` 节点无法换到新 leader。

## 验证

- **会话生命周期表驱动测试** `TestEverySessionEndLeavesItsLanesOnce`（`hub/session_end_table_test.go`，不带标签，真实 WebSocket 与 go-yamux、真实 agent 连接，不用假会话；行名用决策 2 的原因）：每条结束路径（1–4、6、8、10、11、通道替换、通道已死、`EndSessions`、兜底）× 是否声明能力 × 通道状态（`none`、`attached`、`attached` 且另有一条退役中通道上开着 `tunnel` 流、`detached`）。每行断言：当前通道退役还是关闭、agent 是否收到 `lane.retire`、`tunnel` 流是否读写完成、非 `tunnel` 流被 reset、退役中的通道是否保留、会话出表、离线标记按表写或不写、日志原因、`DataLaneCounts` 回到 `open == attached + retiring`。通道「恰好结束一次」由 agent 侧的关闭钩子计数。由测试先行的工作提供，沿用 #323 的 `lane_session_end_test.go` 的夹具；`server_dial` 那一行若 hub 的夹具驱动不了，放到 app 或 L2，并在表里写明在哪里。master 上已知错误的格子（GWKS-655 等）随本 ADR 的实现 PR 加入，先在 master 上跑出失败再修，不用 `t.Skip` 占位（`t.Skip` 只用于缺少外部能力）。会话出表发生在排空之后（决策 1），所以「出表、`Online` 为假」按最终状态断言。
- **先后排列**，每对两种先后，用测试接缝固定先后：2 与 1、3.1 与 1、3.1 与 2、6 与 1、**`attachData` 与 `End`**（`serveDataLane` 与 `server_dial` 两条路径）、3.1 与 `register`。断言结局相同；2 先于 1 的一行在 master 上失败（GWKS-655 的回归）。
- **锁：** `register` 替换一个开着通道的会话不死锁（`-race` 下跑，带超时）。
- **规模：** `EndSessions` 对 N=1000 个会话、存储写入全部阻塞时，每个会话的 ctrl 与当前通道在一个上限内（例如 1 s）结束或退役；随后放开存储，离线写按表完成。
- **兜底计数：** 生命周期表每一行结束后「未结束的会话」回到 0；登记之前就失败的握手不改变它。
- **漏掉的边沿：** 不持有时才订阅（第一次回调即结束遗留会话）；丢失又夺回被合并成一步；从未观察到 leader 到第一次观察到别人；少数派的旧 leader 过了持有期才放开会话；关掉订阅只留兜底时，`server_dial` 会话在 500 ms 内结束；所有者发布新一版与会话有关的状态之后、处理器处理它之前兜底不动作（按 `SessionsVersion` 比；`handledThrough()` 为空算没处理过），处理器停控制器期间也不动作、处理完才结束会话；处理器卡住超过 5 s × 档位时兜底照样结束会话；合并的「自己@e → 自己@e+2」不挂住；合并掉的「新鲜 → 过期 → 新鲜」按 `RoleEpoch` 重启控制器；内容不变的重新发布（每秒约两次）、资格确认续期（约每 4 s）与余量采样（每 10 s）都不让兜底失效，也不重置「超过 5 s × 档位」的计时：处理器卡住、资格确认照常每 4 s 续期时，兜底仍在 5 s × 档位之后结束会话；这些发布也不唤醒中继。
- **拒绝登记：** 升级前检查回 503，已接上与首次接入的中继都在 250 ms 后重试、agent 的连接不断；`register` 栅栏被拒时首次接入的 agent 的实际重连时延；边沿之后经进程内管道与成员通道到达的登记都被拒、中继重试后落到新 leader；不持有时握手不写握手事实、数据通道不进 hello 等待。
- **在线状态：**
  - 跨成员：新 leader 先登记、旧 leader 后以 `leader_changed` 或 `session_closed` 结束时，库里节点仍是 `online`（在 master 上失败）；旧 leader 换主前发出的慢观察在会话结束后才返回「仍是自己」时同样不写（R13）。
  - 同一 leader，两种先后：重连的 `register` 先于离线写认领（记录被取消、不写离线），与离线写已在写时 `register` 到达（等它写完再写在线）；两种都以 `online` 结束。用接缝固定先后。
  - 被取消的所有者在 `cancel` 上立即醒来、不写；`Registered` 写失败的出错路径同样经记录，不直接写离线；「之后开始的观察」按序号比（R13）：换主前发出、结束后才返回的慢观察带的是更小的号，不能让离线写通过。
  - 清理：每条 `pendingOffline` 记录在写完、被取消或 `StopSessions` 之后不剩（「结束一个会话后 hub 里没有它节点的记录」，与 `TestForgetDeploymentLeavesNoMemory` 同一写法）；`hub` 新增 `TestEveryHubFieldIsClassified`，按节点的字段写明清理点。
  - 单机 server 断开照常立即写离线；集群里真掉线约 3 s 内写离线。
- **`revoked`**（第 1 步）：`Kick` 关闭当前通道与这个节点退役中的通道（其上的 `tunnel` 流随之中断），包括先前会话留下的退役通道，以及表里没有会话时（删除节点）的退役通道；写离线；生命周期表加 `revoked` 一行，取代 `kick` 一行。
- **不让开流等会话**（第 3 步，先在 master 上失败）：本成员不持有会话时，进入等待的开流立即得到可重试的 503 与 `agent session moved to another member`；已经在等的在 `EndSessions(leader_changed)` 时立即得到同样的回答（用 `parkedHook` 确认它们在等，测量从结束到回答的时间远小于 5 s 预算），**包括先以 `session_closed` 结束、开流已在等同一节点的下一个会话、之后才 `EndSessions` 的先后**；持有会话的成员上，`session_closed` 之后的等待照旧等到同一节点的下一个会话。
- **宽限期中的会话**（0109 第 2b 步）：资格确认过期而没有否定结论时，生命周期表的「停止」行不发生：会话、当前与退役中的通道都不结束、不收到 `lane.retire`；宽限期内到达的评测状态与实例状态照常落库；宽限期以停止结束时与「停止」行相同。
- **`server_dial`：** 旧 leader 上的 `server_dial` 会话在边沿上结束，新 leader 不等退避立即重拨；followers 不拨、不累积失败。
- **结构：** 导出面去掉 `Close`（`Kick` 保留，只调 `End(revoked)`）；`hub` 包里一个只看语法树的测试：除 `session_end.go` 外，没有代码对 `Session` 的 `ysess`、`ctrl`、`data` 字段或从 `lanes` 取出的值调 `Close`（`detachDataIfCurrent` 与 `drainRetiredLane` 在被列出的通道级函数里，按函数名而不是文件放行；误报改模式，不加豁免）。
- **L2 三成员故障注入**（需要数据库辅助程序，带 `GPUWORKS_TEST_STRICT=1`，跳过算失败；在开源 CI 跑带标签测试之前，PR 写明在哪里跑过）：kill -9 leader、SIGSTOP leader 2 s（制造写到一半被断开）、只断成员通道、只断入口、`server_dial` 节点在场；全程按决策 8 的计数断言决策 3 的不变式，换主前开出的慢 `tunnel` 流完整结束。
- **三成员 soak：** 沿用 0096 的验收：故障窗口外被切断的流里 leader 切换一类为 0，`ctrl_write_failed` 单独计数；记录决策 4 的首次挂上时延分布。
- 规模（进程级）：边沿上一次遍历会话表、兜底每 500 ms 一次原子读与 `len`，取代每 500 ms 一次的电平关闭；登记多三次原子读；不新增库读写，离线写不增反减。`GPUWORKS_FLEET_NODES=200` 跑 churn 用例对比 server CPU-seconds（单进程到不了 `EndSessions`，上面的规模测试补这一段）。
- 实现 PR 写明本地跑了什么；`linux && dqlite` 的组件链测试注明在哪里跑。

## 实施

本 ADR 合入后按步骤实施，每一步一个 PR，先写在 master 上失败的测试：

1. `End(reason)` 与原因表（决策 1、2），去掉 `Close`，`Kick` 改为 `End(revoked)`，`register` 放锁后结束旧会话，晚到的通道；GWKS-655 在这一步修复。
2. 兜底计数与可观察（决策 3.1 的「未结束的会话」、决策 8 的通道计数与成员观察字段）。
3. 与 ADR 0109 的领导处理器同步落地：`EndSessions` 接到处理器、兜底、取代 `observeLeaderOnce` 的电平关闭（决策 3.1）；不持有不登记的三处检查与不让开流等会话（3.2）；中继读 `RelayTarget`（3.3）；`server_dial` 按 `DatabaseRole` 重拨与重置退避（3.6）。
4. 离线写（决策 3.5）：`pendingOffline` 与「结束之后开始的观察」，`TestEveryHubFieldIsClassified`。
5. 文档（「后果」中随实现的部分）与三成员 L2、soak 的不变式断言。

资格确认过期的宽限期（决策 2 停止一条）不在这几步里：它由 ADR 0109 的第 2b 步落地，不依赖本 ADR 的其余步骤。

## 后果

- ADR 0024 的子资源约束由 `End` 一处落实；0024 正文末尾加了一段指向本 ADR。
- ADR 0096 决策 1 的「四种情形」改由决策 2 的表决定；决策 6 的原因加 `ctrl_write_failed`；`DropSessions` 由 `EndSessions` 取代。0096「后果」加了一条指向本 ADR。
- 随实现（`docs/` 只描述当前行为）：`docs/explanation/control-plane-cluster.md` 角色记录一节，`agent_sessions_closed` 改为边沿上结束的会话数、退役原因加 `ctrl_write_failed`、`agent disconnected` 的 `reason`、成员观察的 `data_lanes`，`docs-en` 同步；`CONTEXT.md` 加「退役」与「会话结束原因」两个词条。
- GWKS-655 按决策 2 修复。
- 旧 leader 失去持有后仍排空报告队列、把过时的报告写进复制库，是早于本 ADR 的问题，另立 GWKS-661 跟踪，本 ADR 不改：一律丢弃会永久丢掉评测数据点（评测状态也经 `applyCurrent` 写入，经中继的迁移不是新连接，agent 不重放），违反[评测信息与报告规范](../dev/benchmark-reporting-standard.md)。
