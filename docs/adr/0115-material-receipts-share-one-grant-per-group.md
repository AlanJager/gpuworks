# ADR 0115: 材料同步每组文件只做一次成员资格授权，授权与这组收据在同一个事务里提交

日期：2026-12-03 · 状态：提议中。产品负责人 2026-12-03 接受「材料同步按组授权，不再每个文件授权一次」的方向，本 ADR 给出具体做法，待评审后再写代码。企业版安装器按步骤判断进展的设计（企业仓库 ADR 0043）依赖本 ADR 的决策 1 与决策 5。

## 背景

**材料同步在做什么**

控制面集群的每个成员把自己的材料清单（`InspectRequiredMaterials` 列出的数据库之外的文件，见 `CONTEXT.md`「材料证明」）复制到其他成员并逐字节核对，然后发布清单（`internal/server/app/material_replication.go` `replicateRequiredMaterialsObserving`）。对每个其他成员，`replicateMaterialInventoryToPeerWithYield`（`material_replication_batch.go`）按组处理文件：

- 组的边界：最多 32 个文件（`materialBatchLegacyCount`）、最多 8 MiB（`maxMaterialBatchBytes`）。
- 对方还没有的文件逐个上传（`POST` 副本），整组上传完后用一次批量读取（`POST .../batch`）读回全部字节核对（`flush`）。
- 对方已经有的文件（本地有收据或对方登记过副本）按组用一次批量读取核对（`flushMaterialReceiptHintsWithYield`）。
- 核对通过后，把这一组里还没有收据的（文件，持有者）写进 `material_remote_receipts`，一组一个事务（`RecordMaterialRemoteReceipts`）。

**每个文件一次授权**

在上面的两条路径里，字节核对之后、写收据之前，每个文件各调用一次 `requireCurrentMaterialPeer`（`material_replication_batch.go:46` 在 `flush` 里，`:103` 在 `checkPeer` 里）。它是一次完整的 `GrantClusterMembership`（`store/cluster_membership.go`、`store/zz_ha_dqlite_only.go`）：

1. 观察一次数据库的成员名单；
2. 一个复制写事务：读维护阶段与本成员的接纳记录，把本成员的 `material_grant_sequence` 加一，读全部接纳记录；
3. 再观察一次成员名单，两次一致才算成功。

然后检查目标成员的（ID、公钥指纹、注册地址）三元组仍在名单里。已经有收据的文件也照样授权一次，只是之后不写任何行。

**测到的数字**（三成员容器安装，96 个 CPU 忙循环，load 92–131）

- 一个加入的成员在约 10 分钟里完成 822 次成员资格授权。其中 92 次来自候选材料证明（每次证明一次，已经是多来源合并的 `GrantClusterMembershipKeys`），其余约 730 次来自材料同步的逐文件授权。
- 每次授权 0.30 s（p10）、0.49 s（p50）、0.91 s（p90），最长 1.83 s，合计 457 s。
- 数据库主循环最多晚 7.8 s。
- 同一次运行里，有日志的两台成员在接收端为私有材料请求做的授权（`private_material_grant`，每个 HTTP 请求一次）分别只有 0 次和 15 次（同一批的另一次运行是 13 次和 24 次）。
- 企业版安装器的第 5 步在等这一轮同步，因此在负载下超过它的 15 分钟总时限（load 43 时第 5 步 5:24–10:59）。

**这个设计的来历**

逐文件授权来自集群材料同步最初的实现（开发线上的提交，未进入本仓库的公开历史），它们的提交说明写了理由：

- 「完整的字节核对与当前的成员资格先于每一条收据」（读回改用批量协议时）；
- 合并收据的写事务时，「不合并成员资格授权，否则会削弱业务接纳的证据」，保留「每个文件原有的新鲜授权」；
- 为了不让一组里接连的授权饿住资格确认的续期，每个文件的授权之前都让一次（`beforeWarmBatch`，组内共享原来的 2 秒等待额度）。

同一时期的开发线上还有一个没有进入主线的实现（2026-10，`RecordVerifiedMaterialRemoteReceipts`）：一组只授权一次，授权、精确的对方检查与收据写入在同一个写事务里；它拒绝了「先授权、再在另一个事务里写收据」，理由是对方的撤销可能落在两者之间。主线的集群材料同步取自没有这项改动的开发线，所以仍是逐文件授权。本 ADR 的决策 1 就是那个实现的做法。

**已有的按组或合并**

- 字节核对已经按组：一次批量读取最多 32 个文件（证明侧协商后最多 128 个）。
- 收据写入已经按组：一组一个事务（`RecordMaterialRemoteReceipts`，最多 32 行）。
- 候选证明的来源授权已经合并：一次 `GrantClusterMembershipKeys` 覆盖全部来源。
- 接收端每个 HTTP 请求一次授权（`authorizeEnrollmentMember` → `GrantClusterMaterials`），一次批量读取只算一个请求。
- 只有发送端在写收据之前的成员资格检查仍是每个文件一次。

## 逐文件授权保证了什么

把它拆开看，每一项在按组之后怎样：

1. **收据只为当前成员写。** 一条（文件，持有者）收据只在发送方自己仍被接纳、它的写入能到达多数、维护阶段是 `serving`、持有者的三元组仍在名单里时写入。今天：一组的最后一次授权与收据事务是两个事务，持有者在两者之间被撤销，收据照样写入；组里前面 31 次授权对这一点没有任何帮助，它们都在同一次字节核对之后、同一个收据事务之前。
2. **字节核对先于收据。** 一组的字节一次读回，读回之后才授权、才写收据。与授权次数无关。
3. **发现对方被撤销的时机。** 上传在 `flush` 之前进行，`flush` 在攒满一组时才做；所以今天对方在组中途被撤销时，这一组剩下的上传照样发出，要到 `flush` 的第一次授权才发现。逐文件授权并没有把向被撤销成员发送私有字节的窗口缩到一个文件；它本来就是一组。
4. **接收端的门。** 私有字节只在接收端为请求方做过一次新鲜的多数写入之后才回答（`GrantClusterMaterials` 的注释：只读的接纳检查在失去多数时也可能成功，同值 UPDATE 可能被 SQLite 省掉）。这在接收端，与发送端的授权次数无关。
5. **发布前的最后检查。** 发布清单（`PublishMaterialManifest`）自己做一次授权，并核对每个已核对成员仍是当前成员。与组内授权次数无关。

所以在同一组里，第 2 到第 32 次授权不提供任何第 1 项之外的保证，而第 1 项本身有一个空档。

## 决策

1. **每组一次授权，与这组的收据在同一个复制写事务里提交。**
   - 新的 store 方法 `RecordVerifiedMaterialRemoteReceipts(ctx, expected, localKey, peer, receipts)` 取代 `material_replication_batch.go` 里的 `requireCurrentMaterialPeer` 与随后的 `RecordMaterialRemoteReceipts`。`peer` 是精确的 `ClusterTransportMember`。顺序：
     1. 观察一次成员名单；
     2. 一个复制写事务：
        - 读维护阶段、集群身份与本成员的接纳记录（`readClusterMaterialGrantInput`），身份不符即拒绝；
        - 本成员的 `material_grant_sequence` 加一（`grantClusterMaterials`，与今天的授权是同一个递增与回读）；
        - 读全部接纳记录（`readClusterTransportGrantSnapshot`），用第 1 步的名单绑定接纳（`bindLiveClusterAdmissions`），要求结果里有与 `peer` 完全相同的三元组；
        - 写这一组里还没有的收据行，读回这一组的全部收据，大小与之前记下的不一致即拒绝；
        - 再读一次接纳记录，授权修订号与 `peer` 的接纳记录都不变；
        - 本成员的接纳记录与维护阶段仍是授权时的值（`requireClusterMaterialGrantRecordedAndPhase`）；
     3. 提交后再观察一次成员名单，与第 1 步一致才算成功。
   - 任何一步失败，整个事务回滚：没有收据，序号也不加。
   - 这一组的文件都已有收据时照样调用，只是不写行：成员资格的确认按组进行，与有没有新收据无关。
   - 这个事务递增本成员的接纳记录，所以它是一次成员资格授权，在 `membershipWriteTransaction` 里运行（`store/cluster_admission.go` 的注释：只有决定成员资格的写入可以用它，盘点测试数它的调用方）。盘点测试的名单加上这一个调用方；这是规则的改动，在实现的合并请求里单独写明。

2. **组的边界不变。** 仍是 32 个文件、8 MiB，与批量读取和今天的收据事务相同。大于 8 MiB 的单个文件自成一组，与今天一样。证明侧协商的 128 个不用于这里：一个事务写 128 行收据，在慢存储上的耗时还没有测过。

3. **失败与重试。**
   - 一次尝试在数据库 leader 上被打断（`GrantInterrupted.Unanswered`）时，与 `GrantClusterMembership` 一样，在 `ClusterMembershipGrantTimeout`（5 秒）之内把第 1–3 步完整地重做一次。可以这样做的原因：序号只增不减，多加一次无害；收据插入在主键冲突时什么也不做，读回时核对大小。
   - 提交结果未知、或提交后名单变了：返回错误，这一轮同步失败，不发布清单。可能留下这一组的收据。收据只是计划用的提示（`store/material_receipt.go` 的注释），下一轮仍会逐字节核对，发布前仍有「逐文件授权保证了什么」一节第 5 项的检查。
   - 对方或本成员已被撤销、维护阶段不是 `serving`：与今天的逐文件授权返回相同的错误类别（`ErrClusterAdmissionRejected`、`ErrMaintenanceNotServing`），上层的处理不变。

4. **让出续期。** `beforeWarmBatch` 改为每组调用两次：批量读取之前（今天已有）与这一组的授权之前；组内不再逐文件调用。两次共享原来的等待额度（`materialReproofInterval`）。

5. **集群范围的收据数可以远程读取。**
   - 新的导出函数 `ReadRemoteMaterialProgress(ctx, expected, provider, providerKey, requesterKey, databaseName, dial)`，在与 `ReadRemoteClusterMaterials` 相同的远程只读快照里，用相同的接纳检查（`readClosedClusterDiscovery`），返回已发布的清单（`[]MaterialManifestRecord`）与 `material_remote_receipts` 的总行数。
   - 不改 `ReadRemoteClusterMaterials` 的签名：企业仓库按固定的开源版本编译，改签名会让两边必须同时改。
   - 这是对已有表的一次计数，不新增表、列或持久化的值。企业版安装器用它判断材料同步是否在推进（企业仓库 ADR 0043）。

6. **授权诊断单独标出这一种。** `clusterBeginDiagnosticTimings` 的用途标签加上 `material_receipt_grant`，与 `transport_admissions`、`private_material_grant` 并列；`cluster grant diagnostic` 日志里因此能分开数这一种授权。

## 不做的事

- **接收端改为每个连接授权一次**：成员之间的 HTTP 连接带 keep-alive，可以比一次撤销活得更久；接收端每个请求的新鲜多数写入是私有字节的门（「逐文件授权保证了什么」第 4 项）。测到的接收端授权每台只有 0–24 次，不是瓶颈。
- **候选证明与发布清单的授权**：已经是每次证明、每次发布各一次。
- **改变收据的含义**：收据仍是计划用的提示，不是持有者有字节的证明，也不授权任何后来的操作。

## 取舍

- **先授权一次、再在另一个事务里写收据**：保留了今天的空档（「逐文件授权保证了什么」第 1 项），对方的撤销可以落在两个事务之间。
- **把授权结果缓存一小段时间，组之间复用**（像成员通道用 `ConfirmedClusterMembership` 那样）：在失去多数时，缓存的结果仍会让收据写进去，而写收据本身是复制写入，到时候会失败；复用省下的只是这一次观察，不值得引入第二套「多旧可以接受」的规则。
- **整个对方一次授权**（一轮同步对每个其他成员只授权一次）：对方中途被撤销时，要到这一轮结束才发现；而且一次授权覆盖的收据可能多达上千行，事务的大小与耗时没有上界。
- **把组扩大到 128**：见决策 2。实现之后若测到每组的事务足够快，另行决定。

## 后果

- 一轮同步的授权次数从「文件数」降到「组数」。按上面那次运行估算，约 730 次降到约 25 次（估算，未测）。
- 收据比今天多一层保证：它与对方仍是当前成员的检查在同一个事务里提交。
- 对方在一组中途被撤销时，与今天一样在这一组结束时发现（「逐文件授权保证了什么」第 3 项），之后不会再写它的收据，也不发布。
- 每组的事务比今天的单次授权大：多写最多 32 行收据、多读两次接纳记录与一次收据。它仍然受每个写事务 5 秒的上限约束。
- 依赖逐文件授权次数的测试要改期望：`material_warm_hint_before_proof_test.go`（「seed+proof+hint+2 per-file grants」）、`material_warm_batch_yield_test.go`（`TestMaterialWarmBatchYieldChecksBeforeEveryFreshGrant` 等逐文件让出的用例）、`material_receipt_hints_dqlite_test.go`。这些是规则的改动，实现的合并请求里逐个写明改了什么、为什么。

## 测试

全部确定性，不依赖墙钟；dqlite 相关的用例带 `linux && dqlite` 标签，用进程内的真实集群夹具（`newCandidateRemoteSetFixture` 等），不用替身代替复制写入。

- **授权次数**：冷的 33 个文件（两组）→ 发送方的 `material_grant_sequence` 恰好加 2，收据 33 行；暖的 32 个文件、都已有收据 → 加 1，不写行；暖的 32 个、一半没有收据 → 加 1，写 16 行。断言写到接纳记录与收据表的最终值，不是调用次数。
- **组内撤销**：批量读回之后、组授权之前撤销对方（夹具提交真实的撤销）→ 这一组没有收据，序号不变，同步返回「对方已变」，不发布。
- **发送方被撤销**、**维护阶段不是 `serving`** → 同上，错误类别与今天的逐文件授权相同。
- **名单在提交前后变化**（夹具在提交之后改变成员角色）→ 返回错误、不发布，收据可能留下；下一轮重新核对。
- **被打断的提交**：用已有的提交故障注入（`material_manifest_commit_fault_dqlite_test.go` 的做法），断言完整重做一次、收据行不重复、序号最多多加一次。
- **大小矛盾**：已有收据的大小与这一组不同 → 整个事务回滚。
- **让出**：资格确认的续期在一组的批量读取之后开始 → 组授权之前让给它；两次让出共享额度，不会叠加成两份。
- **远程计数**：经真实的远程只读快照读回收据总数与已发布清单；请求方未被接纳 → 拒绝，与 `ReadRemoteClusterMaterials` 相同。
- **诊断标签**：打开 debug 日志时，组授权的事务带 `purpose=material_receipt_grant`。
- **回归**：负载下的三成员安装（企业版安装器）比较前后 `cluster grant diagnostic` 里各用途的次数与材料同步一轮的用时。

## 文档改动

- `docs/adr/README.md` 与 `docs-en/adr/README.md`：加本 ADR 一行。
- `docs-en/adr/0115-material-receipts-share-one-grant-per-group.md`：本页译文，记录源文件哈希。
- [控制面集群](../explanation/control-plane-cluster.md)不需要改：它描述的是同步失败时成员怎样表现，没有写授权次数；行为不变。实现若改变了任何一条已写明的表现，再在同一个合并请求里改它和它的译文。

## 实施状态

未实施。实现与它的测试是一个合并请求；企业仓库跟进固定的开源版本之后，企业版安装器（企业仓库 ADR 0043）才实施。
