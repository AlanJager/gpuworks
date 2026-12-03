# ADR 0093: 单独构建的 server 可以给 install 加停服步骤；带集群运行时的构建用它把 SQLite 主库转成单成员副本库

日期：2026-12-01 · 状态：已接受（补充 [ADR 0070](0070-extension-tiers-and-edition-boundary.md) 的 `cli.Options` 扩展点，用于 [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md) 的集群运行时；不改变 `InstallHook` 的契约）。2026-12-03 修订提议中：用新包升级 SQLite 单机时自动转换，取代决策 3 与决策 7，见文末「修订（2026-12-03）」

## 背景

单独构建的 server 经 `cli.Options` 给命令行加东西：模块、追加子命令、安装钩子（`selfinstall.InstallHook`）。安装钩子是主机步骤：`install` 在写服务定义、启动服务之前执行它，`upgrade` 在新版本暂存之后、停服之前执行它。两种情况下，原来的服务都可能还在运行。

带集群运行时（`linux && dqlite`）的构建，单机的主库是单成员副本库（`gpuworks.db.dqlite`）。它遇到已有的 SQLite 主库（`gpuworks.db`）时拒绝启动，不会自己转换（`store/runtime_dqlite.go`）。离线转换函数 `store.ImportRuntimeSQLite` 已经实现：就地转换，留一份一致的数据库备份，并把源文件归档。但没有任何命令或安装步骤调用它，所以一台 SQLite 单机换成带集群运行时的构建后，服务起不来。

转换有一组前提，现有的安装钩子一条也满足不了：

- 服务必须停着：转换要独占数据库，而旧二进制不遵守运行时锁。
- 必须以服务运行时的用户执行：副本库目录的属主必须是运行服务的 uid（`runtime_dqlite.go`），而 `install` 以 root 运行。
- 源库必须是当前结构：较旧的库要先用 SQLite 后端迁移。
- 原来的 `master.key` 必须在：转换不会生成新的密钥。
- 数据目录里不能有没做完的恢复或转换。

这一步只能由新构建自己的二进制来做。`upgrade` 跑的是已安装的旧二进制：

- 它只从升级包里取出名为 `gpuworks` 的成员（`stageUpgradeBinary`）；
- 它自己启动新二进制，在 60 秒内探活，不通就恢复快照。

在这条路上，新构建的代码在探活之前只执行了 `serve`。`serve` 旁边没有数据库辅助程序 `gpuworks-dqlite`，因为旧 `upgrade` 不会放它。即使有，一次超过 60 秒的转换也会被快照恢复盖在半途的目录上。

单成员副本库此前只出现在经 `cluster install` 安装的集群成员上，普通命令行还把数据目录当作装着 SQLite 文件来处理：

- `install`、`upgrade` 与回滚交还属主时，对数据目录整体执行 `chmod -R g+rwX`，并给目录加 setgid（`selfinstall/user.go:104-107`）。可副本库目录只能由属主访问（`store/runtime_options.go:146-147`），所以经 `install` 装好的单成员副本库，服务下一次启动就被拒绝。
- `reset-password`、`migrate`、插件命令与追加子命令只认 `gpuworks.db`，并用 SQLite 打开它。
- `upgrade` 与控制台升级的快照只为 SQLite 设计。

## 决策

1. **停服步骤：`selfinstall.ServiceStoppedStep`，经 `cli.Options.ServiceStoppedSteps` 注册。**

   ```go
   type ServiceStoppedStep interface {
       // Check 只读；pending 表示 Apply 有事要做。
       Check(ctx context.Context, run Runner, layout Layout) (pending bool, err error)
       // Apply 在服务停着时执行。
       Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error
   }
   ```

   - `ServiceAccount` 是服务运行时的用户：名字、uid，以及服务单元 `Group=` 的 gid（进程凭据分支用它；sudo 分支见决策 4）（没有时为用户的主组；root 服务为 0；独立运行时是执行 `install` 的用户）。`Check` 不拿账户：全新安装时服务账户在 `Check` 之后才创建。
   - 各步骤按注册顺序执行。
   - 两个方法都必须幂等，因为 `install` 失败后重跑会重复执行它们。
   - 不注册停服步骤的构建，命令行行为与原来相同。

2. **`install` 中的顺序。** 只适用于注册了停服步骤的构建。
   1. **集群成员。** 注册了停服步骤的构建，`install` 遇到控制面集群成员的数据目录（`selfinstall.ClusterMember`）一律拒绝，不论步骤有没有事要做，什么都不动。成员由集群命令安装和升级。
   2. **`Check`。** 在预检查之后、替换二进制、写 `server.yaml` 或数据之前执行，拒绝时这些都不动。遗留共享根目录的迁移与布局变更记录发生在预检查之前，与原来相同。
   3. **停服并核实。** 只有当某个步骤报告 `pending` 时，`install` 才停服。它先确认快照放得下（快照成员的大小之和不超过 `backups/` 所在文件系统的可用空间），再按已有安装记录的服务方式停掉它的服务。没有安装记录时（数据目录里有库、却没有 `server.yaml`），预检查对监听地址的检查代替停服；带 `--skip-check` 跳过了这项检查时拒绝。停服后核实 `server.yaml` 的监听地址都已释放，与 `upgrade` 的 `checkAddrsReleased` 相同。没有释放时拒绝，并把原来在跑的服务重新启动。
   4. **快照。** 用 `upgrade` 的同一种快照写进 `backups/`，命名为已安装的 release（没有安装记录时为 `unknown`），内容是旧二进制、`gpuworks.db` 及其 `-wal` 与 `-shm`、`master.key`、`server.yaml`。这时还没有任何东西被改动，所以快照就是完整的退路，之后就地迁移旧结构也不怕。

      **退路的记录。** 退路由数据目录里的 `.gpuworks-pending-install.json` 决定，从不按 release 名去猜：开源构建和同一个 tag 的单独构建，报出的 release 名相同。这份记录不是安装的事实，只描述一次还没完成的 install，有四个字段：
      - `snapshot`：那次 install 改动之前拍的快照；
      - `replaced_sha256`：快照里那个二进制（被替换的那个）的 sha256；
      - `installed_sha256`：那次 install 换上的二进制的 sha256；
      - `data`：数据库内容的指纹，即 `gpuworks.db` 与其 `-wal` 的 sha256（没有 `-wal` 等同于空的 `-wal`），以及副本库目录是否存在。停服之后失败时刷新为失败后的样子。不看 `-shm` 和修改时间：步骤的 `Check` 以只读方式打开数据库时会改写 `-shm`、在干净关闭之后新建一个空的 `-wal`，这些都不是数据的变化。`install` 拍快照时本来就要整库读一遍，算 sha256 的代价与之相当（在负载较高的构建机上约 150 MiB/s）。

      停服之后按下表处理。其中「装的是记录里的 install 换上的那个、数据库没变」指：已安装二进制的 sha256 等于 `installed_sha256`，且数据库指纹等于 `data`。

      | 记录 | 快照 | 已安装的二进制与数据库 | 处理 | 记录写成 |
      |---|---|---|---|---|
      | 有 | 在 | 是记录里的 install 换上的那个，数据库没变 | 沿用记录里的快照，不拍 | `installed_sha256` 改为本二进制，`data` 改为现在的 |
      | 有 | 不在 | 是记录里的 install 换上的那个，数据库没变 | 退路是冷备份，不拍（拍下的会是失败的那个构建） | 同上 |
      | 有 | 任意 | 是 `replaced_sha256`（手工恢复过的 A） | 重拍 | 新记录 |
      | 有 | 任意 | 其他（之后又升级换过的 D，或数据库变过） | 重拍 | 新记录 |
      | 没有 | — | 不是本二进制 | 重拍 | 新记录 |
      | 任意 | — | 就是本二进制，且不属于第一行、第二行 | 重拍（保住最新数据），退路是冷备份：这份快照里是本版本的二进制 | 删除记录 |

      新记录是 `{新快照, 快照里的二进制, 本二进制, 现在的数据库}`。重拍之后，把每个步骤的 `Check` 再执行一遍，因为写快照可能用掉了步骤需要的空间。再检查拒绝时，删掉这份快照、把原来在跑的服务重新启动。停服前后的拒绝只说「这次运行什么都没改」；记录表明前一次运行已经换过二进制时，同时说明这一点和退路。

      下面这些事件之后，不再有未完成的 install，删除记录：
      - `install` 完成（服务启动并通过健康检查）；
      - 某次 `install` 的 `Check` 都不再报告有事要做，并且这次 `install` 以健康的服务完成（`Apply` 成功、服务却没起来时，记录里的快照仍是退路）；
      - 命令行 `upgrade` 成功；
      - 控制台升级得到确认。

      没有删掉记录的情况，例如由不认识这份记录的旧二进制执行的升级、安装，或者服务起来了却没通过健康检查，也不会让 `install` 沿用过时的快照：
      - 换过的二进制与 `installed_sha256` 不同；
      - 服务在数据库上运行过，数据库指纹就会变。

      只要有一项对不上，就落到「其他」那一行，照常重拍。
   5. **照常安装。** 替换二进制、写 `server.yaml`、执行安装钩子、写服务定义、交还属主。
   6. **`Apply`，然后启动。** 在服务启动之前，以 `ServiceAccount` 执行 `Apply`。

   停服之后、服务启动之前的任何失败（不只是 `Apply` 的，也包括写配置、安装钩子、服务定义、交还属主），`install` 都不启动服务，立即返回，服务保持停止。错误写明三件事：失败原因、快照路径、用快照恢复的步骤（服务停着，把快照里的 `bin/gpuworks`、`data/*`、`server.yaml` 放回原处，再按转换操作目录里的 `recovery.txt` 处理半途的转换）。`install` 不会自动换回原版本：转换失败时服务停着、数据不动，由操作者决定退回还是改正后重跑。

   没有步骤报告 `pending` 时（例如修复一台已经是副本库的安装），`install` 与原来一样：不停服、不做快照，最后重启服务。

3. **`upgrade` 与控制台升级不执行停服步骤。**

   > 本条由文末「修订（2026-12-03）」的 R1 至 R4 取代（提议中），原文保留。

   - 执行 `upgrade` 的是已安装的二进制，它的步骤属于旧版本。从开源版或旧版发起时它根本没有步骤，所以由它来检查，挡不住需要挡的那些升级。
   - 在 `upgrade` 里转换也不安全。`upgrade` 起不来时恢复的快照只有 SQLite 那一组文件：在 `upgrade` 里转换、随后又回滚，就会在恢复回来的 `gpuworks.db` 旁边留下已经发布的副本库目录，下一次转换拒绝。转换也不该受 60 秒探活时限的约束。
   - 所以需要停服才能做的数据变更只在 `install` 里做。升级到带集群运行时的构建、遇到 SQLite 主库时：新 server 起不来，`upgrade` 照常自动回滚，日志里的拒绝（决策 7）指明要执行的 `install`。

4. **以服务账户执行：`Command.As`。** `selfinstall.Command` 增加 `As *ServiceAccount`，`ExecRunner` 据此以那个 uid 和 gid 运行命令：
   - 当前有效用户是 root：直接设进程凭据，补充组为空；
   - 当前有效用户就是那个账户：原样执行；
   - 否则经 `sudo -u '#<uid>' -- env -i <环境> <命令>` 执行，不带 `-g`：sudo 给账户它自己的主组，并按组数据库设补充组（initgroups）。不论服务账户的主组是不是服务组，允许以该账户运行的 sudoers 规则（包括常见的 `(ALL) ALL`）都允许；带上一个不是主组的 `-g` 会被这类规则拒绝。转换写的副本库文件只有属主可访问，组无关紧要，之后的交还属主会把整棵树交给服务组。

   带 `As` 的命令使用固定的最小环境（`PATH`、`HOME=/`、`LANG=C`），工作目录由调用方给出（转换步骤用数据目录）。经 sudo 时由 `env -i` 清掉 sudo 自己加的变量，所以以 root 直接运行与经 sudo 运行时，子进程看到的环境相同，调用者的 `GPUWORKS_DQLITE_BIN`、`GPUWORKS_MASTER_SECRET` 之类的变量都不会被带进去。

   动数据库的停服步骤用它重新执行已安装的二进制，数据库的工作在那个子进程里完成，新文件生来就属于服务账户。子进程运行的正是马上要提供服务的那个二进制，所以数据库迁移到的结构就是它要用的结构。

5. **副本库目录也算已有数据库。** 数据目录里只有 `gpuworks.db.dqlite`、没有 `gpuworks.db` 时，`install` 同样按已有数据库处理：不询问、也不写初始管理员密码。

6. **交还属主时，副本库只有属主可访问。**
   - `install`、`upgrade` 与回滚交还属主时，仍对数据目录整体做组共享。
   - 之后，对 `gpuworks.db.dqlite` 与转换操作目录（`.gpuworks-sqlite-import-*`，里面有 `master.key` 的副本）执行 `chmod -R go-rwx`，并去掉其中目录的 setgid。
   - 属主照常改为服务账户。

   这一条对所有构建都生效：没有副本库目录的数据目录不受影响。

7. **带集群运行时的构建拒绝 SQLite 主库时，指明解决办法。**

   > 本条由文末「修订（2026-12-03）」的 R4 取代（提议中），原文保留。

   - 拒绝的错误是 `*store.SQLiteConversionRequiredError`，带数据库路径与安装目录。
   - 英文原文：解开这个版本的发布包，用包里的二进制执行 `install --dir <安装目录>`，它会在服务启动前转换数据库；源文件未被改动。
   - 这个错误只进 server 日志与启动失败的输出，所以没有产品码。

8. **转换的判定与执行只有一处，在 `linux && dqlite` 后。** `store.InspectRuntimeSQLite(dataDir)` 只读，给 `Check` 用；`store.ConvertRuntimeSQLite(ctx, dataDir)` 给 `Apply` 用。两者共用同一张判定表，结果都带类型，调用方用 `errors.As` 区分：

   | 数据目录 | 结果 |
   |---|---|
   | 有 `gpuworks.db.maintenance`（上一次转换没做完）或恢复标记 | `*RuntimeConversionInterruptedError`，什么都不动 |
   | `gpuworks.db` 与 `gpuworks.db.dqlite` 都在 | `*RuntimeConversionConflictError`，什么都不动 |
   | 只有 `gpuworks.db.dqlite` | 不需要转换 |
   | 都没有 | 不需要转换（全新安装） |
   | 只有 `gpuworks.db` | 需要转换 |

   需要转换时，`InspectRuntimeSQLite` 先核对会让转换失败的条件。任何一条不满足，就返回 `*RuntimeConversionPreconditionError`，带原因与参数：
   - `master.key` 存在且非空（只靠 `GPUWORKS_MASTER_SECRET` 提供密钥的安装不支持：环境变量传不到转换进程）；
   - 源库的结构版本不高于本构建；
   - 数据目录所在文件系统的空闲空间，至少是 `gpuworks.db` 加 `-wal` 大小的 3 倍。一份是一致备份 `backup.db`；副本库目录最多两份，因为导入的行先写进 Raft 日志，dqlite 之后再为它们做一次快照，两者会同时存在一段时间。源文件靠改名归档，不占额外空间。`install` 的快照不在其内，由决策 2 第 3 步单独核对；`Check` 之后快照占掉的空间若使 `Apply` 里的复核失败，源库没有动过，快照就是退路。

   `ConvertRuntimeSQLite` 以服务账户运行。它先核对数据目录的属主就是自己（`install` 在 `Apply` 之前已把属主交给服务账户；服务账户是 root 或独立运行时不交还，属主不符就以 `ConversionOwner` 拒绝），再在源库缺少本构建认识的任何一个迁移时用 SQLite 后端把它就地迁移到当前结构，最后交给 `ImportRuntimeSQLite`。源库已有全部迁移时不打开它写入，失败时源文件逐字节不变；迁移过的源库以 `install` 的快照为退路。成功时返回操作目录；失败时返回 `*RuntimeConversionError`，带数据库路径与操作目录。

   失败码与文案归注册步骤的构建：命令行没有 locale，核心只给带参数的类型。`RuntimeConversionReason` 的取值是选码用的内部值，不上线；构建把每个取值映射成自己的 UPPER_SNAKE 产品码（ADR 0067）。

## 扩展等级

- 现状：安装期的扩展只有安装钩子，在服务仍在运行时执行。它们编译进同一个二进制、经 `cli.Options` 注册，是单一接缝，即 L1（[ADR 0084](0084-extension-levels-and-table-kind-registry.md) 决策 1）。
- 目标：停服步骤同样是 L1。由核心决定：
  - 它在什么时刻执行；
  - 执行时服务处于什么状态，有没有快照；
  - 以谁的身份运行。

  构建只决定做什么。不开放到 L2、L3，所以不需要逐条回答准则。没有注册停服步骤的构建，行为不变。

## 取舍

- **在 `install` 里转换 vs 在 `serve` 启动时转换。** 启动时转换能覆盖由旧二进制发起的 `upgrade`，但那条路上没有数据库辅助程序；而且一次超过 60 秒探活时限的转换，会被快照恢复盖在半途的目录上，不安全。在 `install` 里转换，要求操作者用新包里的二进制执行 `install`：多一条命令，换来没有时限、失败时服务停着、有快照可退。
- **新扩展点 vs 让安装钩子自己停服。** 钩子不知道服务方式（systemd、nohup、launchd），也不知道服务账户。让它停服，就得把核心的服务管理复制一份。由核心停服、核实、做快照、降权，构建只写数据步骤。
- **以服务账户执行 vs 以 root 执行再改属主。** 以 root 转换后再改属主，要知道副本库的全部文件。辅助程序自己决定文件布局，核心不该替它枚举。以服务账户运行，文件生来就对。
- **进程凭据或 `sudo -u` vs `setpriv`。** `setpriv` 在精简系统上可能没有；以 root 运行时，它还会把调用者的整个环境带进子进程。`install` 本来就依赖 root 或 sudo，不另加依赖。
- **自动换回原版本 vs 停住。** 自动换回最省事，但转换失败时的做法已经定为：服务停着、数据不动，输出写明原因与恢复步骤。有了快照，「换回」就是几条有据可查的命令，不必只靠操作前的冷备份。

## 后果

- 注册了停服步骤的构建，`install` 在有事要做时停服。停服时间包括快照与转换，长短取决于数据库的大小。没有事要做时与原来一样。
- 停服后的核实只看监听地址。手工启动在别的地址上、又不遵守运行时锁的旧 server 进程看不到；安装手册要求操作者先停掉所有 server 进程。
- **单成员副本库在普通命令行上还有三处缺口，分成四张工单（GWKS-603 到 GWKS-606），各写一份 ADR。** 在它们解决之前，不能把普通单机的发行构建换成带集群运行时的构建。第一个让单机默认使用副本库的发行版本还必须包含 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 与 [ADR 0112](0112-server-unit-kill-mode-mixed.md)（单元改用 `KillMode=mixed`，否则副本库单机每次正常停止都以 `exit 1` 结束）。
  1. **维护命令只按 SQLite 打开数据库**（`reset-password` 是 GWKS-603，其余是 GWKS-604；两张单的修法都建议由 `store` 按构建给出服务后端）。
     - `reset-password` 只认 `gpuworks.db`，所以副本库上无法重置管理员密码（`cli/main.go:455-476`）。
     - `migrate`、插件命令、追加子命令（`cli.Env.OpenMaintenanceStore`）与 `uninstall` 的资源清单都用 SQLite 打开 `gpuworks.db`（`cli/maintenance_store.go:15-16`、`cli/plugin.go:137`、`cli/uninstall.go:104`）。这会在副本库旁边新建一个空的 SQLite 文件，下一次启动因此被拒绝。
  2. **控制台升级的快照没有为副本库设计**（GWKS-605）。它对当前连接执行 `VACUUM INTO`（`store/snapshot.go:30`），恢复时写回 `data/gpuworks.db`（`selfinstall/inservice.go:135-146`）。这条路径从未在副本库上验证过，恢复后还会在副本库旁边多出一个 SQLite 文件。
  3. **`upgrade` 的快照成员只有 SQLite 那一组文件**（GWKS-606；`selfinstall/backup.go:31-39`）。主库是副本库时，升级起不来后的自动回滚不会换回数据库。
- `upgrade` 不替换数据库辅助程序。辅助程序的协议版本（`cluster.HelperProtocolVersion`）不变时没有影响。
- 由不认识停服步骤的二进制发起、目标是带集群运行时的构建的 `upgrade`，没有提前检查，失败要等 60 秒探活。另一种做法是在 `upgrade` 里询问暂存的新二进制能否打开这个数据目录，与询问它的版本线、控制台升级协议同一种做法。本 ADR 不做。

## 实施状态

已实施：`ServiceStoppedStep`、`cli.Options.ServiceStoppedSteps`、`install` 中的执行时刻（集群成员拒绝、`Check`、停服核实、快照、`Apply`）、`Command.As`、副本库目录算已有数据库、交还属主时副本库保持只有属主可访问、`SQLiteConversionRequiredError`，以及 `store.InspectRuntimeSQLite` 与 `ConvertRuntimeSQLite`。「后果」里的四张工单不在本 ADR 的实施范围内。

## 修订（2026-12-03）：用新包升级 SQLite 单机时自动转换

状态：提议中。本节取代决策 3 与决策 7，并修订决策 2、决策 8 各一处（见各条）。

产品负责人 2026-12-03 选定方案 A（GWKS-583，企业版 ADR 0039）：
- 企业版只发一个包，单机与三成员集群共用，主库只用单成员副本库；
- 用这个包升级一台 SQLite 单机时自动转换，`upgrade --archive` 与控制台上传都是；
- 转换与 `install --dir` 相同：先快照，再以服务账户执行转换；失败时服务停着，留下 `recovery.txt`。

下面的机制（谁触发转换、在哪一步、各条路径失败时怎样）是本修订的提议，不是产品负责人的决定。

### 背景

按决策 3，只有新包里的二进制执行 `install --dir` 才转换。企业版评审逐条检查了存量 SQLite 单机到达新包的路径：
- `upgrade --archive` 与控制台上传，结果都是新 server 起不来、自动回滚、仍是 SQLite；
- 多数情况下，操作者看不到应该执行 `install` 的提示，原因只写在 server 日志里（决策 7）；
- 新包里的二进制执行 `upgrade --archive` 时，`reapplyInstallHooks` 先放下 `gpuworks-dqlite`，之后照样起不来、回滚，留下一个用不上的辅助程序。

难点在于，每条路径上运行的是哪个版本的代码：

| 路径 | 执行升级、掌握退路的程序 | 新版本的代码在什么时候运行 |
|---|---|---|
| 已安装二进制执行 `upgrade`（`--archive`、`--base-url`、在线渠道） | 已安装的旧二进制：取出 `gpuworks`，停服、快照、换二进制、启动；60 秒内探活不通，就恢复快照 | 只有新 server 的 `serve`，在旧 `upgrade` 的 60 秒之内 |
| 新包里的二进制执行 `upgrade` | 新二进制 | 全程 |
| 控制台上传 | 旧 server 暂存、快照、换二进制，然后退出；之后每次启动时执行的 `GuardStart`（计数、退回）是新二进制的 | 新二进制的每次启动，在打开数据库之前 |
| 手工换二进制，再 `systemctl restart` | 没有，也没有快照 | 只有 `serve` |

旧代码改不了。所以「让旧 `upgrade` 去执行新包的 `install`」做不到，「由旧程序提前拒绝」也做不到：旧程序之后，唯一会运行的新代码是新 server 自己。

### 决策

**R1. 转换只在退路归新版本管的路径上做。**

| 路径 | 做法 | 见 |
|---|---|---|
| 新二进制执行的 `install` 与 `upgrade` | 停服后转换 | 决策 2、R2 |
| 控制台上传 | 新版本第一次启动时、打开数据库之前转换 | R3 |
| 旧二进制执行的 `upgrade`，以及手工换二进制 | 新 server 不转换，在改动任何东西之前以码拒绝 | R4 |

在旧 `upgrade` 的 60 秒探活里转换不安全，原因与原取舍相同：
- 转换的时长随库的大小与磁盘速度变化；
- 超过 60 秒，旧 `upgrade` 就停掉进行中的转换，再把只有 SQLite 文件的快照恢复到半途的目录上。

**R2. `upgrade` 执行目标版本的停服步骤（取代决策 3）。**

步骤属于暂存的新版本，不属于执行 `upgrade` 的二进制。`upgrade` 向暂存的二进制询问，与它已经在问的 `edition`、`console-upgrade-protocol` 是同一种做法。

核心新增隐藏子命令 `service-stopped-steps`，对本构建注册的步骤（`cli.Options.ServiceStoppedSteps`）执行：
- `check --dir <安装目录> --data-dir <数据目录>`：执行各步骤的 `Check`，输出一行 JSON：
  - 可以继续：`{"pending":true}` 或 `{"pending":false}`；
  - 拒绝：`{"code":"…","params":{…},"message":"…"}`，以 1 退出。
- `apply --dir … --data-dir … --user <名字> --uid <uid> --gid <gid>`：由 `upgrade` 以 root 运行，用参数给出的账户执行各步骤的 `Apply`。成功时输出 `{"done":true}`，失败时输出与上面相同的一行码。

两种情况按没有步骤处理，与今天相同，所以社区版的升级不变：
- 不注册步骤的构建，回答 `{"pending":false}`；
- 不认识这个子命令的旧版本：退出非零，没有这一行 JSON。

只有暂存版本回答 `pending` 时，顺序才改变：
1. 集群成员照常拒绝（`refuseClusterMember`），什么都不动。
2. 暂存、核对版本类型之后，执行暂存二进制的 `check`。拒绝时什么都没改：输出码与原文，服务不动。
3. 钩子、交还属主、停服、核实监听地址、写快照，都与今天相同；快照的成员按 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md)。快照之后再执行一次 `check`：写快照可能用掉了转换要的空间。这时拒绝，就删掉快照、启动原服务（同决策 2 第 4 步）。
4. 写未完成安装的记录 `.gpuworks-pending-install.json`（决策 2 第 4 步：快照、被替换的二进制、换上的二进制、数据库指纹），并删掉本安装的控制台升级标记：标记里的快照不再是退路。
5. 换上二进制，交还属主，以 root 执行已安装二进制的 `apply`。
6. 启动服务，在 60 秒内探活。转换在启动之前做完，所以探活时限只覆盖启动。

失败时，与 `install` 遵守同一条规则：步骤改动数据之前失败，原版本照常运行；改动之后失败，不自动退回。
- **第 2、3 步拒绝**：什么都没改，原服务照常运行。
- **`apply` 失败**：服务停着，不恢复快照。输出码、快照路径、`recovery.txt` 所在的操作目录，并写明「改正原因后，执行这个包的 `install --dir`」。不提示重跑 `upgrade`：二进制已经换上，`upgrade` 会报「已是该版本」。安装历史记一条失败、未回滚的升级。
- **转换成功，但探活不通**：不自动回滚。快照里没有副本库，恢复它会把 `gpuworks.db` 放回副本库旁边，下一次转换就以 `CONFLICT` 拒绝；转换之后写入的数据也会丢。输出 `SERVER_UPGRADE_HELD_AFTER_CONVERSION` 与退路。

另外两处变化：
- `upgrade --check` 报告这次升级会转换数据库、要停服，以及转换需要的空间。
- 新包里的二进制执行 `upgrade --archive` 时因此会转换。留下辅助程序的问题也随之消失：拒绝发生在钩子之前。以后带这套核心代码的开源版，用已安装的二进制执行 `upgrade --archive <企业版包> --allow-edition-change`，同样会转换。

**R3. 控制台上传：新版本第一次启动时转换。**

旧 server 照原样暂存：只取出 `gpuworks`，拍在线快照，换二进制，退出。暂存时它已经用 `edition` 与控制台升级协议检查过新版本：新版本回答协议 2，SQLite 主库只要求 1。

新版本的 `serve` 在两个时刻之间执行「首启转换」：`GuardStart` 计入这次启动之后，打开数据库之前。条件是三项都满足：
- 本构建注册了停服步骤；
- 有本版本的控制台升级标记；
- 数据目录不是集群成员（`ClusterMember`）。

首启转换在 server 进程里运行，以服务账户的身份，也就是这个进程本身的身份。步骤：
1. **`Check`。** 拒绝时，数据库没有被动过：这个构建打不开 SQLite，从来没有打开它。于是立即退回，不等三次启动：
   - 只恢复快照里的 `master.key`、`server.yaml` 与二进制；
   - 数据库留在原处，它比快照里暂存时的那份更新；
   - 安装历史记一条失败的升级，原因带码；
   - 进程退出，由服务管理器启动旧版本。
2. **刷新快照里的数据库。** 把停着的 `gpuworks.db` 与 `-wal` 写进快照，替换暂存时的在线拷贝。做法与 [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 决策 5 重写副本库快照相同：先写临时归档再改名，其余成员照抄。这之后，快照与 `install` 停服后拍的那份相同。必须刷新：源库较旧时，转换会先把它就地迁移到新结构，迁移后的源库旧版本打不开，暂存时的在线拷贝又缺少暂存之后的写入。空间不够或写入失败时，按第 1 步退回。
3. **写未完成安装的记录**，快照就是控制台升级的那份。
4. **放下辅助程序，执行 `Apply`**（这是步骤自己的事，见「企业版要改的」）。成功后照常打开副本库、确认升级；`ConfirmStart` 本来就会删掉这份记录。

`GuardStart` 增加一条规则。记录指向本标记的快照，说明步骤已经开始：这时 `GuardStart` 不再自动恢复快照，除非数据目录看得出没被改过。

| 数据目录 | `GuardStart` 怎样做 |
|---|---|
| 只有 `gpuworks.db`，没有 `gpuworks.db.maintenance`，也没有副本库 | 步骤在第一次写之前被打断：照常计数，再做一次首启转换；次数用完时恢复快照（已刷新，与磁盘上的库相同） |
| 有 `gpuworks.db.maintenance` | 停住：不计数，不恢复，以 `DATABASE_CONVERSION_INTERRUPTED` 拒绝后退出 |
| 只有副本库 | 转换已经完成：照常计数；次数用完时停住，不恢复，以 `SERVER_UPGRADE_HELD_AFTER_CONVERSION` 退出。`WaitConfirmed` 超时也算用完 |
| 其他，例如两种库都在 | 停住 |

这张表只看三个文件在不在，每次启动的代价很小。升级标记不必加字段：记录已经说明步骤开始了，判定也不需要每次启动解压快照。

**「停住」是什么。** 服务管理器每 3 秒拉起一次 server。每次启动只读标记与记录，不打开数据库，写一条带码的日志后退出，直到操作者处理。在 `Restart=always` 之下，这就是「服务停着」。处理办法与 `install` 失败时相同，二选一：
- **退回**：停服，把快照里的文件放回，再按 `recovery.txt` 移开半途的副本库与操作目录；
- **继续**：改正原因后，执行包里的 `install --dir`。

`install` 与 `upgrade` 执行停服步骤时，会删掉控制台升级标记，所以停住的标记不再计数。

**时限。**
- 转换在打开数据库之前进行，不计入 `WaitConfirmed` 的 15 分钟。
- `GuardStart` 的三次启动，只在转换之前和转换完成之后计数。
- 浏览器里的旧控制台 5 分钟后显示「结果未知」，之后每 15 秒探测一次；新版本起来后，显示升级完成。

**R4. 其他启动不转换，而是以码拒绝（取代决策 7）。**
- 没有本版本的控制台升级标记时，`serve` 遇到 SQLite 主库，仍在打开数据库处拒绝，什么都不改。这包括两类：
  - 旧二进制执行的 `upgrade`（`--archive`、`--base-url`、在线渠道）：退路在旧 `upgrade` 手里，60 秒后由它恢复快照；
  - 手工换二进制：没有快照，也没有人掌握退路。
- `SQLiteConversionRequiredError` 改为带码 `DATABASE_CONVERSION_REQUIRED`（参数 `database`、`install_dir`），server 日志与命令行输出都带上这个码。
- 文案改为给出两条出路，并说明源库未被改动：
  - 用这个版本的包升级：解开包，执行包里的 `gpuworks upgrade --archive <包> --dir <安装目录>`，或者 `install --dir <安装目录>`；
  - 从控制台上传这个包。
- 维护命令遇到它时同样带码。[ADR 0107](0107-maintenance-commands-open-the-served-backend.md) 引用决策 7 所说的「没有码」随之不再成立。
- 旧 `upgrade` 自己只输出「升级失败并已回滚」，并提示查看 server 日志；日志里的这个码就是出路。

**R5. 转换在第一次写源库之前就留下标记（修订决策 8）。**
- `ConvertRuntimeSQLite` 先建操作目录与 `gpuworks.db.maintenance`，再就地迁移源库，然后导入。
- 今天迁移在建标记之前：迁移之后、导入之前失败，源库已经变了，却没有标记。
- 改了之后，「没有 `gpuworks.db.maintenance`、只有 `gpuworks.db`」就表示源库没被写过。R3 的表依赖这一点。
- `recovery.txt` 增加迁移阶段的说明：源库已迁移到新版本的结构，退路是快照。

**R6. 回到转换之前的 SQLite 版本。**
- **退路只有快照或冷备份。** 停服；把 `backups/` 里转换前的那份快照放回（其中有旧二进制、`gpuworks.db`、`master.key`、`server.yaml`）；把 `gpuworks.db.dqlite` 与操作目录移开；再启动。转换之后写入的数据不在快照里，退回后就没有了。
- **副本库上的 `upgrade`，要求目标版本的控制台升级协议至少为 2。** 这与控制台的要求相同（[ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) 决策 5）。它挡住的是这种情况：
  - 开源 `42fdb6e73`（2026-11-21）之前的构建不拒绝副本库，会新建一个空库，并通过探活；
  - 结果是「升级成功」，面对的却是一个空平台；
  - 这些构建都早于 ADR 0108，协议不到 2，所以都被这条挡住。

  拒绝的码是 `SERVER_UPGRADE_REPLICA_PROTOCOL_TOO_OLD`（`release`、`required`），什么都没改，文案指向快照退路。协议为 2 的 SQLite 构建遇到副本库时拒绝启动；回滚时有 0108 的副本库快照，所以是安全的。
- **控制台已经有同样的要求**（`SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`）。它的文案指向主机上的 `upgrade --archive`，而那条命令现在也会被上一条拒绝，不再通向空库。
- **新代码挡不住两种做法**：执行旧包自己的 `install --dir`，或手工换回旧二进制。在这两种情况下，42fdb6e73 之前的构建会新建空库。
  - 安装手册写明：只用快照退回。
  - 手册同时写明撞上之后怎样恢复：停服，删掉新建的 `gpuworks.db`、`-wal`、`-shm`，副本库原样还在。
  - 要不要再加一道磁盘上的标记，让这类旧二进制起不来，留给产品负责人决定（见「待产品负责人决定」）。

**R7. 社区版不变；集群成员照常拒绝。**
- 所有新行为都以两种前提之一为条件：构建注册了停服步骤，或者主库是副本库。开源构建两者都没有。`service-stopped-steps` 在开源构建里回答 `{"pending":false}`。
- 集群成员：`upgrade` 照常以 `ErrClusterMember` 拒绝，控制台照常以 `cluster_member` 拒绝。首启转换先查 `ClusterMember`，是成员就不做；成员的主库也不会是 SQLite。

### 每条路径的结果

| 路径 | 结果 | 操作者看到什么 |
|---|---|---|
| 有版本类型检查的开源版，用已安装二进制执行 `upgrade --archive`，不带参数 | 拒绝，什么都不改（不变） | 命令行原文，要求 `--allow-edition-change` |
| 开源版加 `--allow-edition-change`，或早于版本类型检查的开源版，用已安装二进制执行 `upgrade --archive` | 不转换。新 server 在改动任何东西之前拒绝，旧 `upgrade` 60 秒后自动回滚，仍是 SQLite（R4） | 旧 `upgrade` 显示「升级失败并已回滚」；server 日志里有 `DATABASE_CONVERSION_REQUIRED`，写明用包里的 `upgrade`、`install` 或控制台上传 |
| 用旧企业版 SQLite 包装好的单机，用已安装二进制执行 `upgrade --archive` | 同上一行 | 同上一行 |
| 新包里的二进制执行 `upgrade --archive <包> --dir <安装目录>` | **转换**（R2）：检查，停服，快照，换二进制与辅助程序，以服务账户转换，启动 | 拒绝时是步骤的码（`DATABASE_HELPER_*`、`DATABASE_CONVERSION_*`），服务不动；转换失败时是 `DATABASE_CONVERSION_FAILED`，服务停着，并给出快照、`recovery.txt` 与「执行 `install --dir`」；转换后起不来时是 `SERVER_UPGRADE_HELD_AFTER_CONVERSION` |
| 以后的开源版（带本修订的核心）执行 `upgrade --archive <企业版包> --allow-edition-change` | **转换**，同上一行 | 同上一行 |
| 控制台上传，有版本类型检查的开源版 | 拒绝，什么都不改（不变） | 409 `SERVER_EDITION_MISMATCH` |
| 控制台上传，早于版本类型检查的开源版，或旧企业版 SQLite | **转换**（R3），在新版本第一次启动时 | 成功：转换较久时，控制台 5 分钟后显示「结果未知」，新版本起来后显示完成。拒绝：立即退回，旧控制台显示「已回滚」，码在 server 日志与安装历史里。转换失败或被打断：停住，控制台一直是「结果未知」，码在日志里 |
| 在线渠道 `gpuworks upgrade` | 企业版渠道开放之前拒绝（GWKS-612，不变）；开放之后，由执行它的二进制决定，同 `--archive` 的对应行 | — |
| `--base-url` | 同 `--archive`：旧二进制执行时拒绝并回滚，新二进制执行时转换 | 同对应行 |
| 新包里的二进制执行 `install --dir` | 转换（不变） | 同 `upgrade` 那一行 |
| 只拷出 `gpuworks`，再执行 `install` | 转换：辅助程序已嵌在 server 里 | 同上 |
| 新二进制在未转换的库上执行 `migrate`、`reset-password` 或插件命令 | 拒绝，什么都不改 | `DATABASE_CONVERSION_REQUIRED` |
| 手工换二进制，再 `systemctl restart` | 不转换，每次启动都拒绝，库没被动过；`Restart=always` 每 3 秒重启一次 | journal 里有 `DATABASE_CONVERSION_REQUIRED`；执行包里的 `upgrade` 或 `install` 即可恢复，同样会转换 |
| 转换后，放回了转换前的备份，却没有移开副本库 | 拒绝（不变） | `DATABASE_CONVERSION_CONFLICT` |
| 集群成员的数据目录 | 拒绝（不变） | — |
| 转换后，新二进制执行 `upgrade --archive <42fdb6e73 之前的旧包>` | 拒绝，什么都不改（R6） | `SERVER_UPGRADE_REPLICA_PROTOCOL_TOO_OLD`，文案指向快照退路 |
| 转换后，新二进制执行 `upgrade --archive <协议为 2 的 SQLite 包>` | 旧版本拒绝副本库，自动回滚到新版本与副本库（0108） | 「升级失败并已回滚」 |
| 转换后，从控制台上传旧 SQLite 包 | 协议不到 2 时拒绝（不变）；协议为 2 时同上一行，由 `GuardStart` 退回 | `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`，或「已回滚」 |
| 转换后，执行旧包自己的 `install`，或手工换回旧二进制 | 新代码管不到。42fdb6e73 之后的旧构建拒绝启动；之前的构建新建空库（R6） | 手册写明不要这样做，以及怎样恢复 |

### 产品码

核心新增三个码（`internal/server/messages`），在 `ui/src/i18n/locales` 里各有 en、zh 文案：

| 码 | 参数 | 什么时候 | 在哪里出现 |
|---|---|---|---|
| `DATABASE_CONVERSION_REQUIRED` | `database`、`install_dir` | 不在可以转换的路径上（R4）遇到 SQLite 主库 | server 日志、维护命令的输出 |
| `SERVER_UPGRADE_REPLICA_PROTOCOL_TOO_OLD` | `release`、`required` | 主库是副本库，`upgrade` 的目标版本控制台升级协议不到 2（R6） | 命令行 `upgrade` 的输出 |
| `SERVER_UPGRADE_HELD_AFTER_CONVERSION` | `release`、`backup`、`operation_dir` | 转换已完成，新版本没起来，不自动回滚（R2、R3） | 命令行 `upgrade` 的输出、server 日志、安装历史 |

另有两处已有的码：
- **企业版的码。** `DATABASE_HELPER_MISSING`、`DATABASE_HELPER_PROTOCOL_MISMATCH`、`DATABASE_CONVERSION_INTERRUPTED`、`DATABASE_CONVERSION_CONFLICT`、`DATABASE_CONVERSION_NO_MASTER_KEY`、`DATABASE_CONVERSION_SCHEMA_NEWER`、`DATABASE_CONVERSION_DISK_SPACE`、`DATABASE_CONVERSION_OWNER`、`DATABASE_CONVERSION_CHECK_FAILED`、`DATABASE_CONVERSION_FAILED` 的定义不变。现在它们也出现在 `upgrade` 与首启转换上：核心经 `service-stopped-steps` 的那一行 JSON 原样转交（`messages.WrapProductError`），不识别文字。
- **决策 8 不变**：码与文案仍归注册步骤的构建，核心只转交。

命令行在输出错误时带上码，与 `plugin` 命令的做法相同。

**控制台文案。** 新码的 en、zh 文案随码一起加，企业版已有的 `DATABASE_*` 文案不变。在本修订的路径上，控制台显示不了这些码：
- 控制台上传之后，退回时回答问询的是旧 server。它的代码只知道「已回滚」，不知道原因。
- 停住时，没有任何 server 在服务。
- 转换成功时，新控制台照常显示「升级完成」，没有要另外说明的事。

所以，原因靠 server 日志与安装手册的排错表传达。是否在停住期间提供一个页面，留给产品负责人决定。

### 企业版要改的

- **把同一架构的 `gpuworks-dqlite` 嵌进企业版 server（`go:embed`），大约多 8 MiB。**
  - 原因：控制台路径上，旧 server 只取出 `gpuworks`；R2 询问的暂存二进制在暂存目录里，旁边也没有辅助程序。只有新二进制自己带着辅助程序，首启转换与 `service-stopped-steps` 才有它可用。
  - 包里仍放 `gpuworks-dqlite` 一份，集群命令与 `cluster-package.json` 用它。发布检查核对嵌入的那份与包里的那份 sha256 相同。
- **`server/singlenode`。**
  - `sourceHelper` 依次取 `GPUWORKS_DQLITE_BIN` 与嵌入的那份；单机步骤以嵌入的那份为准。
  - `ConversionStep.Check` 核对嵌入的辅助程序，仍然只读。
  - `ConversionStep.Apply` 先放下辅助程序（幂等：先写临时文件再改名，模式 0755），再执行 `convert-sqlite`。`Apply` 由三处调用，都能放：`install`、`upgrade` 经 `apply` 调用时是 root；首启转换时是服务账户，安装目录这时是它的（控制台以 `not_writable` 拒绝它写不了的布局）。
  - `HelperHook` 改为放嵌入的那份。注释「On an upgrade the running binary is the installed one」不再成立，要改。
- **码。** 不加新码。`DATABASE_HELPER_MISSING` 的含义改为：嵌入的辅助程序缺失或读不出，这是构建缺陷。
- **打包。**
  - `package_upgrade.sh` 的检查加上「嵌入的辅助程序等于包里的那份」。
  - `INSTALL.txt` 把升级命令写成包里二进制的 `upgrade --archive`，`install --dir` 是另一种写法。
- **ADR 0039。** 修订决策 3（换版本的命令）、决策 4 末条（`upgrade` 与控制台不执行停服步骤）与决策 7（回滚）；在 R2、R3 实施之前，发布说明不写「升级即切换」。

### 文档

随实施一起改；`docs/` 只写现状，这里只列要改的地方：
- 开源 `docs/reference/cli.md`：`upgrade` 会执行目标版本的停服步骤，以及 `--check` 的报告。`service-stopped-steps` 是隐藏的探测命令，与 `console-upgrade-protocol` 写在一起。
- 开源 `docs/reference/install-layout.md`「探活与备份」：
  - 有停服步骤时 `upgrade` 的顺序；
  - 控制台首启转换与 `GuardStart` 的新规则；
  - 未完成安装的记录现在也由 `upgrade` 与控制台写。
- 开源 `docs/how-to/troubleshooting.md`：三个新码各一行。
- 企业版 `install-upgrade-rollback`（中英文）：
  - 升级用包里的二进制，或从控制台上传，两者都会转换；
  - 已安装的旧二进制执行 `upgrade` 时会被拒绝并回滚，日志里是 `DATABASE_CONVERSION_REQUIRED`；
  - 停服时长与空间要求；
  - 排错表：控制台显示「已回滚」或一直「结果未知」时，去看日志里的码；
  - 回滚一节：只用快照或冷备份退回，先移开副本库，转换之后的写入会丢；不要用旧包的 `install` 或 `upgrade`；42fdb6e73 之前的构建新建了空库时怎样恢复。
- 企业版 `docs/reference/cli.md` 与 `error-codes.md`：`convert-sqlite`、嵌入的辅助程序、各码出现的新位置。

### 测试

- **不带标签的 `selfinstall` 与 `cli` 测试。**
  - 暂存二进制用假程序，按真实格式回答 `service-stopped-steps`：`pending` 真与假、拒绝码、不认识子命令、退出非零却没有 JSON、JSON 不完整。断言 `upgrade` 的顺序，以及每一步失败后的服务状态、快照、记录与输出。社区版的组合（没有步骤）与今天逐字节相同。
  - `GuardStart` 表的每一行，以及首启转换各步注入的失败：`Check` 拒绝时只恢复三个成员，数据库字节不变；刷新快照失败；`Apply` 失败；第一次写之前被杀。
  - R6：副本库上，协议 1 的目标被拒绝，什么都没改。
  - 新码经路由清单与字面 wire JSON 检查（如果有接口带出它们），并检查 en、zh 文案。
- **带标签、真实辅助程序、`GPUWORKS_TEST_STRICT=1`。** R5 的标记先于迁移：在迁移之后注入失败，断言标记在、源库已迁移、`recovery.txt` 写了迁移阶段。
- **真机或 L4，在 systemd 上，结果写进 PR。**
  - 从旧企业版 SQLite 包经控制台上传新包：成功一次；转换中途 `systemctl stop` 一次，停住后按手册退回。
  - 旧二进制执行 `upgrade --archive`：拒绝并回滚。
  - 新包的 `upgrade --archive`，用一个转换超过 60 秒的大库。
  - 转换后退回到上一个 SQLite 企业版包。

### 取舍

- **新 server 在旧 `upgrade` 的 60 秒里转换 vs 拒绝。**
  - 有一种折中：按库的大小估计，能在时限内做完才转换。不选它，因为同一个库会因磁盘快慢而有时转换、有时不转换；而且在发布副本库前后被停掉，会在旧 `upgrade` 恢复的 SQLite 旁边留下半途的目录。
  - 另一种做法是让新 server 在转换期间提前回答 `/healthz`。这等于在数据还没有安全之前，就告诉旧 `upgrade` 升级成功了，所以也不选。
  - 拒绝是确定的：什么都没动，码指明出路，出路（包里的 `upgrade`、控制台上传）都会转换。
- **询问暂存的二进制 vs 只用执行 `upgrade` 那个二进制自己的步骤。**
  - 只用自己的步骤，只覆盖「用包里的二进制升级到同一个包」这一种情况。
  - 询问暂存的二进制，以后由任何带这套核心的二进制发起的升级都执行目标版本的步骤，开源版换企业版也包括在内。决策 3 原来的反对理由（「步骤属于旧版本」）由此解决。代价是多一个隐藏子命令，和一行 JSON 的协议。
- **嵌入辅助程序 vs 让暂存时也取出 `gpuworks-dqlite`。** 取出它只能改新代码，而控制台路径上暂存的是旧 server。嵌入是旧 server 之后、新版本手里唯一有辅助程序的办法。代价是企业版 server 约多 8 MiB。
- **首启转换失败时停住 vs 自动撤销转换并退回。** 产品负责人要求与 `install` 相同。自动撤销半途的导入是一条新的、没有验证过的恢复路径；`recovery.txt` 已经写明人工的做法。
- **停住时退出、由服务管理器重拉 vs 让进程留着空转。** 空转时，`systemctl status` 显示服务在运行，看不出它没有在服务。退出时，状态显示在反复重启，与手工换二进制那条路今天的表现一致。每次启动只看几个文件，代价很小。
- **刷新控制台快照 vs 用操作目录里的 `original.db` 作退路。** 源库较旧时，`original.db` 是就地迁移之后的文件，旧二进制打不开。
- **复用未完成安装的记录 vs 给升级标记加字段。** 记录已经说明「停服步骤开始了、退路是哪份快照」，它的生命周期也已有定义（`install` 完成、`upgrade` 成功、控制台确认时删除）。新加字段就要再定义一遍。

### 后果

- **停服时长。** 命令行升级需要转换时，服务停着的时间包括快照与转换，长短取决于库的大小。控制台升级在转换期间平台不可用，控制台显示「结果未知」。
- **空间。** 转换时同时存在快照、操作目录（`backup.db` 与 `original.db`）与副本库（最多两份）。`Check` 与快照检查分别核对。
- **控制台上传的操作者。** 他们若没有主机权限，停住之后无法在浏览器里处理。
- **旧二进制的 `upgrade` 仍会失败**，只是现在有码。发布说明写「用包里的二进制升级，或从控制台上传」，不写「执行 `gpuworks upgrade` 即切换」。
- **未完成安装的记录**现在由 `install`、`upgrade` 与控制台首启转换三处写。删除它的时刻不变。

### 实施状态

未实施。核心部分是 R2 到 R7；企业版部分见「企业版要改的」。R3 依赖嵌入的辅助程序。

### 待产品负责人决定

1. 旧二进制执行的 `upgrade --archive` 以码拒绝并回滚（R4）。这是现场最常用的命令，接受的话，发布说明要写「用包里的二进制升级」。另一种做法是在 60 秒里有限时地试，「取舍」里写了不选它的原因。
2. 控制台上传在转换失败或被打断后停住时，浏览器只能显示「结果未知」。要不要在停住期间提供一个不需要登录的维护页，显示码与原因？它会让能访问端口的人看到原因和路径。
3. 要不要加一道磁盘上的标记，让 42fdb6e73 之前的旧企业版二进制在转换后的数据目录上起不来？这样，执行旧包的 `install` 或手工换回旧二进制时，也不会新建空库；代价是每条打开数据库的路径都要认识这个标记。
4. 转换成功后，操作目录（`backup.db` 与 `original.db`，大约两份库的大小）一直保留，`recovery.txt` 写的是「不要删」。要不要规定一个可以删除的时刻，例如下一次升级确认之后，并在控制台提示？
