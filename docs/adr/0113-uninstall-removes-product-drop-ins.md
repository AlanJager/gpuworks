# ADR 0113: 卸载认得产品自己写的 drop-in：按声明的文件名删掉，其余 `.conf` 照旧拒绝

日期：2026-12-03 · 状态：提议中。补充 [ADR 0070](0070-extension-tiers-and-edition-boundary.md) 决策 2 的安装钩子（`cli.Options` 传入、`selfinstall.InstallHook`）与 [ADR 0092](0092-host-identity-root-steps-run-system-tools.md) 决策 7 的钩子写 drop-in 规则；与 [ADR 0112](0112-server-unit-kill-mode-mixed.md) 的 `kill-mode.conf` 一起生效。修复 GWKS-610。

## 背景

`gpuworks uninstall` 要先确认 `gpuworks.service` 属于本安装才删它：基础单元只有一行 `ExecStart=<dir>/gpuworks serve --config <dir>/server.yaml`，服务账户取自它的 `User=`（`selfinstall/uninstall_paths.go` 的 `validateUninstallUnit`，`installation.go` 的 `unitUser`）。drop-in 能改掉这些设置，所以 `CheckUninstallServiceOverrides`（`selfinstall/uninstall_service.go:14-58`）在 systemd 的所有搜索路径与前缀目录里只要见到一个不以 `.` 开头的 `.conf` 就拒绝：`cannot establish service ownership with systemd overrides in …; inspect them before uninstalling`。它分不出 drop-in 是谁写的。

产品自己就写 drop-in：

| drop-in | 谁写 | 写在哪个单元旁 | 从哪个版本起 |
|---|---|---|---|
| `host-identity.conf` | 开源核心安装钩子 `hostIdentityHook`（`internal/server/cli/host_identity.go`），命令行 `install`、`upgrade` | `gpuworks.service.d/` | 2026-11-19（8c73eac04），v26.12.0 已带；内容在 ADR 0092 改过一次 |
| `license-host-identity.conf` | 企业版 `license.HostIdentityHook`（`install`、`upgrade`）；`cluster install`、`cluster upgrade` 给每个成员写同一份 | 单机 `gpuworks.service.d/`；成员 `gpuworks-cluster-<hash>.service.d/` | 企业版已发布 |
| `kill-mode.conf`（`selfinstall.KillModeDropIn`） | 企业版 `cluster upgrade`，每台成员停服之前（ADR 0112 决策 6） | `gpuworks-cluster-<hash>.service.d/` | 企业版进行中，单机不写 |

两个仓库里再没有别的代码往 server 单元旁写 drop-in（agent 写的是 `docker.service.d/zz-gpuworks-proxy.conf`，与 server 单元无关）。

于是 systemd 方式安装的 server 都卸载不掉：

- 工单写的是企业版，但开源版同样如此。核心钩子写的 `host-identity.conf` 就在 `gpuworks.service.d/` 里，`CheckUninstallServiceOverrides` 照样拒绝（本 ADR 起草时用临时目录核对过）。v26.12.0 以来，systemd 方式的开源安装都受影响。
- 现有用例没发现它：`hooks_test.go` 的卸载夹具只记录 `tee`、`rm` 命令，drop-in 从未真正出现在磁盘上，检查自然通过。这正是开发规约里「宽松的 stub」。
- 安装布局文档写着「卸载只删除 `host-identity.conf` 与旧版的 `host-identity-exec`，保留其他 drop-in」，与实际行为不符。

集群成员另有一个缺口：`install`（停服步骤）、`upgrade`、`restart`、`stop` 都调用 `refuseClusterMember`（`selfinstall/cluster_member.go`），`uninstall` 不调用。成员的单元是 `gpuworks-cluster-<hash>.service`，不是 `gpuworks.service`，所以对成员目录执行 `uninstall` 时，`readInstallation` 找不到单元，把它当作独立运行（nohup）的安装往下走。企业版也没有移除成员的命令。

根因是架构上的：核心不知道哪些 drop-in 是产品写的。工单提议两种办法，钩子声明文件名，或者把文件名记进安装记录。

## 决策

1. **产品的 drop-in 名在代码里声明，不另做记录。**
   - `selfinstall` 新增可选接口 `DropInOwner`，方法是 `DropIns() []string`，与 `ServiceGroups` 同一种写法。实现它的安装钩子列出自己为 server 单元写过的每一个 drop-in 名（不带 `.conf`）。
   - 名字一旦写过就一直声明，包括以后不再写的名字，这样后来的版本仍然认得前面版本留下的文件。
   - 核心自己声明 `kill-mode`，新增常量 `selfinstall.KillModeDropInName`，与 `KillModeDropIn` 放在一起。这份内容是核心定义的，只是由企业版的 `cluster upgrade` 写入。
   - 产品的名字是这几项的并集：核心钩子 `host-identity`、核心的 `kill-mode`、本构建各安装钩子声明的名字（企业版 `license-host-identity`）。
   - 不写进安装记录：`installation` 的约定是「安装状态从机器上读，不重复记录」（`selfinstall/installation.go:26-28`），而且单机没有可以加字段的安装记录。另外，`cluster upgrade` 在成员上写的 drop-in 并不经过单机的安装流程。
2. **产品写的 drop-in 不改变卸载据以认定归属的设置。**
   - 卸载据以认定归属的设置是：`ExecStart=`、`User=`、`Group=`、`DynamicUser=`，以及旧版单元用来指明数据目录的 `Environment=GPUWORKS_DATA_DIR=`。
   - `selfinstall.WriteDropIn` 遇到内容里有这些键时报错，不写文件。键按 systemd 的语法取：忽略注释行，等号两侧可以有空白，行尾反斜杠表示续行。键名整个比较，`ExecStartPre=`、`ExecStartPost=` 不算 `ExecStart=`；产品的 drop-in 正是用 `ExecStartPre=` 做启动前步骤。
   - 这条检查导出为 `selfinstall.CheckDropInContent`。企业版 `clusterWriteDropIn` 写入前也调用它。
   - 这条约束加在 ADR 0092 决策 7「root 步骤只运行系统工具」之后，是钩子写 drop-in 的第二条规则。
3. **卸载怎样认 `.conf`。** `CheckUninstallServiceOverrides` 增加参数，传入产品的名字集合，按下面的规则逐个判断 `.conf`（以 `.` 开头的文件照旧忽略）：
   - **单元自己的 drop-in 目录**，即单元旁边的 `<单元目录>/gpuworks.service.d/`：文件名属于决策 1 的集合，并且内容里没有决策 2 的任何键，就是产品的 drop-in，不算覆盖。
   - **名字是产品的、内容里却有这些键**：拒绝。错误写明文件名，并说明「它改了单元的启动命令或运行账户」。
   - **其余每个 `.conf`**：照旧拒绝。包括这个目录里不在集合中的文件名，也包括其他搜索路径（`/run/systemd/system`、`/usr/lib/systemd/system` 等）和前缀目录（`service.d`）里的任何 `.conf`，即使文件名相同。产品只往单元旁边的那个目录写。
   - 错误逐个列出被拒的文件，不再只给目录。
   - 公网入口单元（`uninstallExposeUnitOwned`）传入空集合，行为不变。
4. **产品的 drop-in 在删除单元时一起删掉，内容被改过也删。**
   - 删除时机：`RemoveUnit` 删除单元文件之后、`daemon-reload` 之前，逐个删掉单元自己目录里属于产品的 drop-in。
   - 删完后目录空了就删除目录；里面还有别的文件（不是 `.conf` 的东西）时保留目录，写进报告的 `kept`。
   - 预览（`--dry-run`）与确认前的计划逐个列出这些路径，归在 `remove:` 下。
   - 钩子的 `Uninstall` 仍按原样执行。它对这些文件的 `RemoveDropIn` 变成空操作，但不必改动。
   - 内容不和「本二进制会写成什么」比对。原因有三：
     - 内容随版本变（ADR 0092 改过一次）；
     - 内容随主机事实变（服务组、成员 SSH 用户的主组）；
     - 控制台升级不执行钩子，磁盘上常常还是更早版本写的那份。
   - 比对会正好把 GWKS-610 涉及的存量安装挡住。被改过的产品 drop-in 也删：命令行 `install` 与 `upgrade` 每次都会整份覆盖它，安装布局文档本来就要求「自己的改动请另写 drop-in」。卸载时保留一份升级都不保留的改动，没有意义。真正影响归属判断的改动由决策 3 的键检查拦下。
5. **存量安装不需要迁移。**
   - 决策 1 的名字覆盖了产品写过的全部 drop-in：v26.12.0 起的 `host-identity.conf`（ADR 0092 之前的旧内容同名，执行 `host-identity-exec`，也没有决策 2 的键），企业版的 `license-host-identity.conf`，以及 ADR 0112 的 `kill-mode.conf`。
   - 所以已安装的系统换用含本 ADR 的二进制执行 `uninstall` 就能卸载，不需要先升级、重装或手工删除文件。
   - 旧的 `host-identity-exec` 不是 `.conf`，仍由核心钩子删除。
6. **降级。**
   - 早于本 ADR 的二进制仍按旧规则拒绝。补救办法：用含本 ADR 的二进制卸载，或者按错误提示自己检查后手工删掉那几个文件。
   - 含本 ADR、但不认识更新版本所加名字的二进制，只拒绝那个文件，并在错误里写明它的路径。
   - 拒绝始终是安全的方向：不认识的名字一律当作覆盖。
7. **`uninstall` 拒绝集群成员。**
   - 在读取清单、做任何改动之前调用 `refuseClusterMember("uninstall")`，与 `upgrade`、`restart`、`stop` 一样。
   - 移除成员是改变集群成员关系的操作，不是单机卸载能做的事，本 ADR 不提供它。
   - 以后的移除成员命令对 `gpuworks-cluster-<hash>.service.d/` 用同一个函数、同一个名字集合，成员目录里的 `license-host-identity.conf` 与 `kill-mode.conf` 由此认定。
8. **中断后重试。**
   - 情形：上一次卸载已经删了 `gpuworks.service`，但没删完 drop-in。重试时没有单元，安装被当作独立运行。
   - 这时 `<单元目录>/gpuworks.service.d/` 里属于产品的 drop-in 照样删掉，目录空了也删除。
   - 不属于产品的 `.conf` 只保留并写进 `kept`，不拒绝：此时已经没有单元的归属需要认定。
9. **企业版改动。**
   - `license.HostIdentityHook` 实现 `DropIns()`，返回 `license-host-identity`。
   - `cluster_upgrade_drop_ins.go` 的路径改用 `selfinstall.KillModeDropInName`，不再写字面量 `"kill-mode.conf"`。
   - `clusterWriteDropIn` 写入前调用 `CheckDropInContent`。
   - 加一个用例，断言企业版给 server 单元写的每个 drop-in 名都在本构建的产品名字集合里。

## 不做的事

- 不改操作者覆盖的保护：任何不是产品写的 `.conf` 仍然拒绝卸载，即使它只设了 `LimitNOFILE=` 这类与归属无关的项。是否放宽到「只拒绝改变归属设置的覆盖」另议。
- 不在 drop-in 里加签名或哈希标记，也不写安装记录（见取舍）。
- 不提供移除集群成员的命令（决策 7）。
- 不改 agent 卸载对 `gpuworks-agent.service.d/` 的同类检查：agent 不往自己的单元旁写 drop-in，那里的 `.conf` 都是操作者的。
- 不删 `/run/gpuworks*/host-identity.*` 里的副本，照旧留到重启（ADR 0092 后果）。
- 不改 launchd 与独立运行模式：这两种模式没有单元目录，钩子本来就不写 drop-in。

## 取舍

- **代码声明与安装记录。** 写进记录要多一份数据，还要处理「记录与磁盘不一致」。成员上的 drop-in 由 `cluster upgrade` 经 SSH 写，记录得跟着写到每台成员；存量安装也没有记录，仍然要一条按名字认定的迁移规则。代码声明不需要迁移：二进制里本来就有这些名字。代价是降级到不认识某个名字的二进制时会拒绝（决策 6），而这是安全方向。
- **文件自带标记（首行注释写名字与内容的 sha256）与按名字认定。** 标记能识别内容是否被改过，但对存量的无标记文件仍需要按名字认定的迁移规则。命令行升级执行的是旧二进制的钩子，控制台升级不执行钩子，所以无标记文件会长期存在。识别改动本身也没有用处：升级本来就覆盖改动（决策 4）。
- **与预期内容逐字比对与键检查。** 比对挡住的恰好是控制台升级过、内容来自更早版本的存量安装（决策 4）。键检查只看卸载真正依赖的那几项设置。
- **被改过的产品 drop-in：删除与拒绝。** 拒绝会让操作者面对一个产品自己写的文件，却不知道该怎么处理；而下一次升级照样会覆盖它。删除之前，计划里逐个列出这些路径，交互卸载要确认后才执行。
- **只认单元旁边的目录与认所有搜索路径。** 产品只写 `<单元目录>/<单元>.service.d/`。出现在 `/run/systemd/system` 等处的同名文件不是产品写的，可能是从产品文件复制来、准备修改的，按覆盖处理。

## 验证

- **开源单元用例**（默认构建，`selfinstall`）：
  - 夹具要真的落盘：卸载用例的执行器对临时单元目录真正执行 `mkdir`、`tee`、`rm`、`rmdir`，drop-in 出现在磁盘上。先用改动前的代码跑一次，确认它复现 `cannot establish service ownership`。
  - 带核心 `host-identity.conf`（现行内容与 ADR 0092 之前执行 `host-identity-exec` 的旧内容各一份）的 systemd 安装能卸载；单元、drop-in、空目录都被删除，`removed` 里逐个列出。
  - 声明了 `license-host-identity` 的假钩子：它的文件被删除；未声明时拒绝，错误里有这个文件的路径。
  - `kill-mode.conf` 被认定。
  - 同目录里另有 `override.conf`：拒绝，什么都没删，单元还在。
  - 产品名字的文件里出现 `ExecStart=`、带空白的 `User =` 或续行写法的 `Group=`：拒绝。
  - 同名文件放在 `/run/systemd/system/gpuworks.service.d/` 一类的其他搜索路径：拒绝。
  - 产品 drop-in 被追加了一行 `Environment=FOO=1`：删除，计划里列出。
  - 目录里留有不是 `.conf` 的文件：目录保留并写进 `kept`。
  - 中断重试（单元已删，drop-in 还在）：产品 drop-in 删除；外来 `.conf` 留下，写进 `kept`。
  - `--dry-run` 不改动任何东西，报告里列出将要删除的 drop-in。
  - 对集群成员的数据目录执行 `uninstall` 返回 `ErrClusterMember`，什么都没改。
  - `WriteDropIn` 遇到含 `ExecStart=` 的内容时报错，不执行任何命令。
- **开源 root 用例**：在 `TestHostIdentityDropInAsRoot` 所在的 root CI 分片里，加一个真实写入 `/etc/systemd/system` 之外临时单元目录的「安装 → 卸载」往返。
- **企业仓库**：
  - `license` 包断言 `HostIdentityHook` 声明了 `license-host-identity`。
  - `clustercli` 断言写入的 drop-in 名都属于产品名字集合，`CheckDropInContent` 在写入前执行。
  - GWKS-583 的真机场景脚本去掉「先手工删 drop-in」那一步。
- **真机**：gpu3 上各跑一次开源版与企业版的 systemd 单机安装，再执行 `uninstall --purge --yes`。两次都应成功，`systemctl cat gpuworks` 报告单元不存在，`/etc/systemd/system/gpuworks.service.d` 不存在。用例名 `l4-gpu3-uninstall-product-drop-ins-one-server`。

## 后果

- systemd 方式安装的开源版与企业版单机都能卸载，存量安装也一样，不需要手工步骤。
- 安装钩子多一条契约：凡是给 server 单元写 drop-in 的钩子或命令，都要声明这个名字；内容不得设置决策 2 的键。`hooks.go` 的接口注释与[扩展点](../dev/extensions.md#组合方式)写明这一点。
- 操作者自己的覆盖仍会挡住卸载。错误改为逐个列出文件，便于检查。
- 产品 drop-in 里的手工改动在卸载时被删除，与升级时被覆盖一致。
- `uninstall` 不再对集群成员往下执行。成员要等有了移除成员的命令才能卸载。
- 需要同步修改的文档：[安装布局](../reference/install-layout.md#systemd-单元)的卸载说明、[命令行参考](../reference/cli.md#gpuworks-uninstall)（成员拒绝、drop-in 的处理），以及企业版 `install-upgrade-rollback.md`「卸载」一节。
