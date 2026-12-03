# ADR 0093: 单独构建的 server 可以给 install 加停服步骤；带集群运行时的构建用它把 SQLite 主库转成单成员副本库

日期：2026-12-01 · 状态：已接受（补充 [ADR 0070](0070-extension-tiers-and-edition-boundary.md) 的 `cli.Options` 扩展点，用于 [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md) 的集群运行时；不改变 `InstallHook` 的契约）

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
