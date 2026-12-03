# ADR 0112: server 的 systemd 单元改用 `KillMode=mixed`，子进程由 server 自己按顺序停

日期：2026-12-03 · 状态：提议中（产品负责人 2026-12-03 同意改用 `KillMode=mixed`；存量安装的做法（决策 5）与停止时限不变（决策 4）待确认。改变 `selfinstall/unit.go` 注释与 [安装布局](../reference/install-layout.md#systemd-单元) 中「`KillMode` 保持默认」的规定）

## 背景

soak 第 4 轮（构建 85191693f，代码仍在 master 上）的日志里，控制面集群成员每次正常停止都以失败结束：`systemctl stop`、`systemctl restart`，以及 `cluster upgrade` 逐台替换成员时的停止，都一样。一次停止的日志在约 65 ms 内依次是：

1. `Stopping gpuworks control plane...`
2. `msg="shutting down"`
3. 数据库角色记录 FOLLOWER → UNAVAILABLE
4. `dqlite helper exited unexpectedly: <nil>`
5. `Main process exited, code=exited, status=1/FAILURE`

**机制。**
- server 的单元没有写 `KillMode`，用的是默认值 control-group。这是有意的：`selfinstall/unit.go:33-35` 的注释说「server 不拥有容器，子进程应随它一起退出」，`unit_test.go:40-44` 断言单元里没有 `KillMode` 这一行。
- 停止时，systemd 把 SIGTERM 同时发给单元 cgroup 里的每个进程，其中包括 server 和它的数据库辅助程序 `gpuworks-dqlite`。
- 辅助程序收到 SIGTERM 就干净退出（企业仓库 `dqlite/cmd/gpuworks-dqlite/main.go:504`，SIGTERM 与 SIGINT 都处理）。
- server 的收尸协程（`cluster/database_supervisor_linux.go:110-124`）只在 `stopping` 已置位时，才把辅助程序的退出当作预期。置位发生在 `helperProcess.stop`（`:332-351`）里，而 `stop` 是 server 关闭时的最后一步：`database_process_linux.go:125-127`，经 `App.Close` → `release` → `afterClose` 到达（`app/lifetime.go:107-146`、`app/member_runtime_dqlite.go:200-205`）。
- 所以辅助程序先退出时，`helperDied`（`:59-67`）判定它意外死亡，在停止开始后约 50 ms 执行 `os.Exit(1)`。

**后果。**
- 优雅关闭被跳过：不排空请求，成员也不撤出（`withdrawMember`，`member_runtime_dqlite.go:207-232`）。每次停止都是这样，每次升级换台也是。
- 单元停在 `failed`，触发告警。`Restart=always` 不会拉起一次显式停止的单元，所以 `systemctl stop` 之后它就停在失败状态。

**这个设计从来假定是 server 自己停辅助程序。**
- `helperStopWait` 的注释（`database_supervisor_linux.go:39-49`）把单元的 30 s 分成两段：辅助程序之前的步骤（请求排空、成员撤出）15 s，辅助程序关闭 raft 目录 15 s。这个分法只在没有别人先给辅助程序发信号时才成立。
- 进程级测试只给 server 一个进程发信号（例如 `test/l2/selfinstall_process_test.go:569`），这正是 mixed 的语义。所以 control-group 下辅助程序先被 systemd 终止的情形，测试从来没有覆盖到。

**受影响的安装。** 只要单元下跑着辅助程序就受影响：
- 集群成员：单元由企业仓库 `server/clustercli/cluster_install_node_wait.go:152` 调用同一个 `selfinstall.RenderUnit` 写出；
- 单成员副本库的单机：[ADR 0093](0093-install-steps-with-the-service-stopped.md)，`store/runtime_dqlite.go:119` 同样启动辅助程序。

普通 SQLite 单机没有辅助程序，没有这个症状。

## 决策

1. **`RenderUnit` 写 `KillMode=mixed`。**
   - 位置：`unit.go:62-67` 中 `TimeoutStopSec=30` 之后、`Delegate=yes` 之前。
   - 语义（systemd.kill(5)）：
     - `systemctl stop` 只给主进程（server）发 SIGTERM；
     - 主进程退出后，或 `TimeoutStopSec` 到期时，systemd 给单元 cgroup 里剩下的进程发 SIGKILL，范围包括 `Delegate=yes` 交给 server 的整棵子树。
   - 「子进程随 server 一起走」仍然成立，只是改由 server 先按自己的顺序停它们，systemd 只负责清理剩下的进程。
   - `unit.go:33-35` 的注释改写为这条规则及其理由。
   - systemd 209 起支持 `KillMode=mixed`，受支持的发行版都满足。

2. **子进程的停止顺序由 server 负责，本 ADR 不改关闭代码。** 下表列出 serve 进程的子进程。时限与行号见 master 9a1f95b95。

   | 子进程 | 在哪里 | server 关闭时怎么停（今天的代码） | 今天（control-group） | 改后（mixed） | 要不要紧 |
   |---|---|---|---|---|---|
   | 数据库辅助程序 `gpuworks-dqlite`（集群成员、单成员副本库；`linux && dqlite`） | server 所在的 cgroup；`Pdeathsig=SIGKILL`（`database_supervisor_linux.go:184-185`） | 在 `Close` 的最后一步执行 `stop(15 s)`：先置 `stopping`，再发 SIGINT，等 15 s，超时则 SIGKILL（`:332-351`） | 停止时刻 t=0 就收到 systemd 的 SIGTERM，几毫秒内退出，server 随即 `exit 1` | systemd 不再给它发信号；它在排空与撤出之后由 server 停下。server 没走到这一步就退出时（`Close` 失败，或卡到 30 s），它被 `Pdeathsig` 或 systemd 以 SIGKILL 结束 | **这就是本 ADR 要修的问题**。SIGKILL 的情形等于 `kill -9` 辅助程序：raft 日志在磁盘上是一致的，[ADR 0109](0109-member-serving-state.md) 的 L2 已覆盖它的恢复 |
   | 插件（[ADR 0071](0071-installable-extensions.md)），以及插件自己起的进程 | `Delegate=yes` 下每个插件一个子 cgroup（`app/plugins.go:126-143`）；`Setpgid` 加 `Pdeathsig=SIGKILL`（`pluginhost/spawn_linux.go:12`） | 在 `stopRun` → `workers.stop` 里，插件桥的 `Run` 返回前执行 `stopAll`（`pluginbridge/bridge.go:286-315`），在 `Close` 之前；所有插件并行停，每个插件依次：`POST /shutdown` → 10 s → 对进程组发 SIGTERM → 5 s → SIGKILL（`pluginhost/run.go:314-334`、`spec.go:147-148`），每个最多等 20 s（`pluginbridge/packages.go:23`） | t=0 时 systemd 的 SIGTERM 与 server 的 `/shutdown` 同时到，插件可能来不及收到 `/shutdown` 就退出 | 只走 server 的有序停止；进程组以外、server 退出时还在的进程被 SIGKILL | 有序停止反而更符合插件的生命周期约定。有一处要测：成员上的业务代际只有 5 s 停止时间（`member_runtime_dqlite.go:210-215`），停得比这慢的插件在 server 退出时被 SIGKILL（今天它在 t=0 就收到 SIGTERM）。见「后果」 |
   | 体验环境 `gpuworks experience`，以及它起的模拟节点 agent | 控制台开启后由 server 启动（`experiencelaunch/launcher.go:153-187`），在单元 cgroup 里；它每 2 s 检查一次父进程（`cli/experience.go:40-43`、`parentwatch/parentwatch.go:14`） | `Close` 不停它；只有关闭开关或重置时才停（`launcher.go:88,108,229-245`） | t=0 收到 SIGTERM，优雅退出 | server 退出后连同模拟 agent 一起被 SIGKILL | 不要紧：数据目录是演示用的、可以丢弃；SQLite 能承受进程被杀；模拟运行时不起容器；端口由内核释放 |
   | 按请求执行的短命令（如 `provider/zstack/cloud/endpoint_diagnostics.go:92` 的 `ping`） | 单元 cgroup | 随请求的 context 结束 | 如果停止时正在跑，收到 SIGTERM | 如果停止时正在跑，server 退出后被 SIGKILL | 不要紧 |

   下面这些不是 serve 的子进程，不受本 ADR 影响：
   - 公网入口的连接器：它是自己的单元 `gpuworks-expose.service`，或由命令行 `expose up` 以 `Setsid` 启动的守护进程（`expose/daemon.go:96-103`；[ADR 0045](0045-expose-connector-service.md)）；
   - 独立运行模式的 `serve --supervise`（`selfinstall/detach_unix.go:31`），这个模式没有 systemd；
   - agent 自己的单元，仍是 `KillMode=process`（`installscript/script.go:374`）。

3. **今后 server 启动的长期子进程，要么在 server 自己的关闭路径里停掉，要么能承受 SIGKILL。** 体验环境属于后者，所以本 ADR 不给 `Close` 加停止它的步骤。

4. **`TimeoutStopSec` 保持 30 s，launchd 的 `ExitTimeout` 同样不变。**

   **成员一次停止中各步的时限**（从代码中写下的值取）：

   | 步骤 | 时限 | 位置 |
   |---|---|---|
   | 外层 HTTP `Shutdown` | 5 s | `joined_material_lifecycle.go:81` |
   | 每个接入监听的关闭 | 各 5 s | `:110,131,143,165` |
   | `withdrawMember`：业务代际、资格请求、资格确认 | 各 5 s | `member_runtime_dqlite.go:211,218,229` |
   | 辅助程序 | 15 s | `database_supervisor_linux.go:49` |

   - 这些上限串行相加超过 30 s。但每一步做完就返回，空闲的成员在一秒内就能走完辅助程序之前的步骤。
   - 普通单机：HTTP 5 s，插件最多 15 s，计费 2 s，指标 2 s（`shutdown.go:15,61,77`），在 30 s 以内。
   - 走到 30 s 时，mixed 给主进程和剩下的整个 cgroup 发 SIGKILL，与 control-group 的最后一步相同。差别只在于：辅助程序之前的步骤若拖过约 15 s，辅助程序关闭 raft 目录的时间会被这次 SIGKILL 截断。今天它在 t=0 就开始关闭。
   - 实测停止时长是「验证」的一项。超过预算时，在另一项改动中一并调整 `TimeoutStopSec`、安装程序的等待时间和无单元升级的 20 s。

5. **存量安装（提议，待产品负责人确认）。** 单元只在安装时写出，已有安装保留旧单元。
   - **集群成员：选 (b)。** 企业仓库 `cluster upgrade` 在替换每个成员时，多写一个 drop-in：`/etc/systemd/system/<成员单元>.d/kill-mode.conf`，内容是 `[Service]\nKillMode=mixed\n`。
     - **写的时机**：与主机身份 drop-in 同一步写，紧挨在它之后（`cluster_host_identity.go:83-113` 的 `clusterUpgradeRefreshHostIdentity`，在 `cluster_upgrade_node_swap.go:97-101` 被调用）。要求是写完后执行 `daemon-reload`，并且早于 `:150` 的停止。这样**本次**换台的停止就已经按 mixed 进行。
     - **为什么本次就生效**：成员侧的动作由新版本的 server 以 `cluster-upgrade-node` 执行（`cluster_upgrade_node.go:28-31`），所以引入这一步的那次升级就能用上。旧 server 不需要任何改动：只收到 SIGTERM 时，它本来就会先排空、再撤出，最后停辅助程序。
     - **其他细节**：
       - drop-in 的内容由开源仓库 `selfinstall` 导出一个常量给出，企业仓库照写，不自己拼。
       - 单元里已经写了 `KillMode=mixed` 时照样写这个 drop-in：这样无条件、幂等，也省得去读单元。
       - 回滚时保留这个 drop-in，与主机身份 drop-in 一样，它对旧二进制也是对的。
       - `cluster install` 新装的成员经 `RenderUnit` 直接得到 mixed。
   - **单成员副本库的单机**：普通 SQLite 单机要变成副本库，只能用新包执行 `install`（ADR 0093 决策 3），而 `install` 用 `RenderUnit` 重写单元。所以含本改动的版本转换出来的副本库，单元里已经是 mixed。用更早的版本转换的安装，有两条路：在[安装布局](../reference/install-layout.md#systemd-单元)里写明手工步骤 (c)，即同一个 drop-in 加 `systemctl daemon-reload`；或者用新包重新执行 `install --dir`。
   - **普通 SQLite 单机**：没有症状，下一次 `install` 时得到 mixed，不另外处理。
   - **不选 (a)「开源 `upgrade` 写 drop-in」**：
     - `upgrade` 拒绝集群成员（`selfinstall/upgrade.go:96`），最需要它的安装用不上；
     - 执行 `upgrade` 的是已安装的旧二进制（ADR 0093 决策 3），新加的写入要到再下一次升级才生效，也就是只对已经在新版本上的安装起作用；
     - 控制台升级以服务账户运行，写不了 `/etc/systemd`。

6. **测试规则的改变：不再钉「没有 `KillMode`」，改为钉 `KillMode=mixed`。**
   - `unit_test.go:40-44` 原来钉的是「server 不拥有容器，子进程随它一起死」，手段是禁止出现 `KillMode` 这一行。
   - 这条规则本身被本 ADR 改掉，所以换成一个断言：单元里恰好有一行 `KillMode=mixed`，同时保留 `Delegate=yes` 的断言。
   - 测试的注释写明理由：只给 server 发 SIGTERM，server 先排空、撤出，最后停辅助程序；剩下的进程由 systemd 在 server 退出后以 SIGKILL 清理。
   - 这是一处规则改变，不是放宽：「子进程不比 server 活得久」仍然成立，测试改为钉它现在的实现。

7. **文档。** 同一改动中同步修改对应的 `docs-en` 页面，并更新哈希标记：
   - [安装布局](../reference/install-layout.md#systemd-单元)中 `KillMode` 那一条，改为 mixed 及其理由，并写上决策 5 的手工 drop-in；
   - [控制面集群的行为与边界](../explanation/control-plane-cluster.md)写明：成员停止时先排空、撤出，再停辅助程序，单元以 `inactive` 结束；
   - 企业仓库的集群操作文档写明 `cluster upgrade` 会写这个 drop-in。

## 不做的事

- **不改「辅助程序意外退出 → server `exit 1`」的规则。** server 正在服务时辅助程序死掉，连接池无法就地修复，server 必须退出，交给 systemd 的 `Restart=always` 把两个进程一起拉起来（`database_supervisor_linux.go:56-67`，以及 ADR 0109 验证中的 kill -9 用例）。本 ADR 改的是谁先给辅助程序发信号，不改真正崩溃时的判定。
- **不让收尸协程把「server 收到 SIGTERM 之后辅助程序的退出」当作预期。** 两个进程同时收到 SIGTERM 时，辅助程序在几毫秒内就关掉了。这样改，退出码会变成 0，但排空与撤出仍然是在没有数据库的情况下进行的，优雅关闭照样失效。
- 不改 `TimeoutStopSec`、`helperStopWait` 与各步的时限（决策 4）。
- 不给单元加 `ExecStop=`。
- 不让开源 `upgrade` 或控制台升级写这个 drop-in（决策 5）。
- 不给 `Close` 加停止体验环境的步骤（决策 3）。
- 不动 agent 的单元、launchd 的 plist（`unit.go:77-93`；launchd 没有 KillMode，辅助程序只在 Linux 上运行）、独立运行模式和连接器的单元。

## 取舍

- **mixed vs 修收尸协程。** 理由见「不做的事」第二条：问题在于顺序，不在于退出码。
- **mixed vs `KillMode=process`。** 用 process，server 退出后子进程不会被 systemd 清理：
  - 辅助程序只能靠 `Pdeathsig`；
  - 插件自己起的、不在进程组里的进程会成为孤儿，占着端口与锁；
  - 下一次启动只能靠 `helperStartAttempts` 的 25 × 100 ms 重试去等（`database_supervisor_linux.go:33-37`）。

  mixed 保留了 control-group 的清理保证。
- **mixed vs `ExecStop=` 只给主进程发信号。** 效果相同，但多一条命令，也多一个出错点。
- **改后的代价。**
  - 一次停止的时间等于 server 优雅关闭所用的时间：空闲时一秒内，最长 30 s。今天的 65 ms 是因为关闭根本没有进行。逐台升级每台会多出这段时间。
  - server 自己不停的子进程，以前得到 SIGTERM，现在得到 SIGKILL（决策 2 的表），目前只有体验环境和偶发的短命令。
  - server 在 `Close` 里卡住时，辅助程序要到 30 s 才被 SIGKILL，不再在 t=0 就自己关闭。
- **存量安装选 (b) 加手工 (c)，而不是 (a)。** 理由见决策 5。代价是：还没执行过含本改动的 `cluster upgrade` 的成员，以及用更早版本转换的单成员副本库，在这之前每次停止仍然以失败结束，除非手工加上这个 drop-in。

## 验证

- **单元测试**（开源，默认构建）：
  - `RenderUnit` 恰好含一行 `KillMode=mixed`，`Delegate=yes`、`TimeoutStopSec=30` 不变；
  - 导出的 drop-in 常量能被 systemd 解析：一个 `[Service]` 段，只有 `KillMode=mixed` 一行。
- **企业仓库 `clustercli`**：用记录调用顺序的假执行器断言：
  - kill-mode drop-in 在 `daemon-reload` 之前写入，`daemon-reload` 在停止之前；
  - 第二次执行幂等；
  - 回滚之后 drop-in 仍在；
  - 写入失败时成员没有被停止，与主机身份 drop-in 的失败处理相同。
- **进程级**（企业仓库流水线，`linux && dqlite`，`GPUWORKS_TEST_STRICT=1`）：
  - 只给三成员中的一个 server 发 SIGTERM：它以 0 退出；日志里按顺序出现成员撤出和辅助程序被 server 停下的记录，没有 `exited unexpectedly`；辅助程序先于 server 退出。
  - 对照组：同时给 server 和辅助程序发 SIGTERM（模拟 control-group），在 master 上复现 `exit 1`。这证明用例能分辨两种 KillMode。
- **真实 systemd**（soak 主机，三成员）：
  - 对每个成员执行 `systemctl stop`、`systemctl restart`，执行一次 `cluster upgrade` 逐台换台；
  - 每次都满足：`systemctl show -p Result -p ExecMainStatus` 为 `success`、`0`，journal 里没有 `exited unexpectedly`，日志里有撤出记录；
  - 记录从 `Stopping` 到 `Stopped` 的时长，分别在 `standard` 与 `slow-storage` 档位上测（决策 4）；
  - 先在没有 drop-in 的旧单元上跑一次，确认复现失败，再由 `cluster upgrade` 写入 drop-in，确认换台的那次停止已经是 `success`。
- **普通单机**（真实 systemd，SQLite，装一个插件并开启体验环境）：
  - `systemctl stop` 结果为 `success`；
  - 插件日志里收到了 `/shutdown`；
  - 停止后单元 cgroup 为空，体验环境的端口已释放，没有遗留进程。

## 后果

- 集群成员与单成员副本库的正常停止、重启、换台都会先排空、再撤出、最后停辅助程序，单元以 `inactive` 结束，不再触发失败告警。
- 单元的停止时间从几十毫秒变为 server 优雅关闭实际所用的时间。
- **遗留路径。** `withdrawMember` 在时限内没完成时（例如业务代际里的插件停得比 5 s 慢），`Close` 返回错误、不释放资源（`lifetime.go:64-68`）。serve 以非零退出，辅助程序被 SIGKILL，单元仍以 `failed` 结束。这条路径今天就存在，被 65 ms 的退出掩盖了。它如实反映了这次停止并不优雅。验证中测到它时另开工单，不在本 ADR 内放宽。
- 决策 3 成为一条约定：server 新增长期子进程时，在评审中说明它属于哪一类（在关闭路径里停，还是能承受 SIGKILL）。
- `helperStopWait` 注释里的时间分配从此与实际一致。
