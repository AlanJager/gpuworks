# ADR 0139: 访问地址是一条复制的平台设置，核对通过才保存，agent 与控制台收敛到它；入口健康检查按三类回答

日期：2026-12-09 · 状态：提议中（产品决定已于 2026-12-09 定：问题 1–8 全部采纳推荐，见「产品决定」）。修订 [ADR 0025](0025-server-holds-no-external-address.md) 决策 1、2 与「后果」第 2 条，修订 [ADR 0051](0051-agent-launch-configuration-file.md) 决策 2；补充 [ADR 0109](0109-member-serving-state.md) 决策 10、13、14。企业版的入口工具（keepalived 的生成与下发、控制台扩容）见企业版 ADR 0046 的 2026-12-09 修订。

## 背景

控制面集群的客户端（agent、控制台、`/v1` 推理调用方）只应访问一个稳定入口：已有的高可用负载均衡，或落在成员上的 keepalived VIP（[控制面集群的行为与边界](../explanation/control-plane-cluster.md)）。成员地址不是受支持的入口。今天产品里没有「访问地址」这个事实：

- **没有地方存它。** [ADR 0025](0025-server-holds-no-external-address.md) 删掉了设置页的「访问入口」，规定 server 不存储、不推断自己的对外地址，地址由拿到它的一方给出。当时要解决的是四个互相冲突的隐式来源与推断（请求 `Host`、`public_url`、出口网卡兜底）。企业版控制台扩容的「扩容后的访问地址（选填）」只做一次连通性检查：请求该地址的 `/healthz`，任何 200 都算「可访问」，不入库、不改 agent；所以别的服务的 `/healthz` 也会被判为本平台。
- **agent 只认安装时写下的地址。** `gpuworks-agent.conf` 的 `SERVER` 由 `gpuworks-agent configure` 写一次，它是唯一的写入方（[ADR 0051](0051-agent-launch-configuration-file.md) 决策 2）。server 记录的节点 `server_url` 只用于显示、SSH 恢复和重装命令，改它不改节点。agent 在 hello 里报告自己拨的地址，server 只在节点详情里提示管理员采用，不自己采用：任何持有节点令牌的人都能报告任意地址。ADR 0025「后果」第 2 条写明换入口后已装节点不会自动跟着变。
- **控制台用浏览器地址预填。** 添加节点、云实例安装、API 密钥页的网关地址与部署示例都用 `window.location.origin`（ADR 0025 决策 2）。管理员经成员 1 的地址打开控制台，生成的安装命令和网关示例就指向成员 1。
- **单机扩成三成员之后入口仍是成员 1**（企业版 ADR 0044 决策 11）：数据已三副本，但成员 1 停机时 agent 与控制台连不上，扩容前接入的 agent 只能逐台重装或手改配置文件。

另外，带迁移的集群升级里，[ADR 0109](0109-member-serving-state.md) 决策 13 让业务从停止到重新开放这一段在每个成员上都回 503 `CLUSTER_UPGRADE_IN_PROGRESS`，readyz 同样回 503。按参考形态只认 readyz 200 的入口在这段时间把所有成员摘掉：参考 HAProxy 入口实测约 24 s 没有可用后端，客户端拿到不带码的断连（GWKS-987）；只认 200 的 keepalived 检查同样会让 VIP 找不到可去的成员。

用户 2026-12-09 要求把访问地址做成产品闭环：把访问地址设为 VIP 时核对 VIP 确实由一台就绪的成员持有、并且回到本集群，agent 与网关的对外地址收敛到它（含存量 agent）；数据库（9001）、成员会话（9002）、加入（9443）仍走成员地址的双向 TLS，从不经 VIP。keepalived 由企业版生成并下发（企业版 ADR 0046）。

## 决策

1. **访问地址是一条复制的平台设置，放在开源核心（产品决定 1）。** 新设置键 `access_address`，值是唯一的具名类型 `store.AccessAddress{URL string}`（整体读写的不透明快照，键常量的注释写明类型；不存任何能推导的事实）。没有这一项表示「未设置」，行为与今天相同。
   - 它是集群范围的事实，所有成员必须看到同一个值，按 [ADR 0120](0120-member-local-data-in-a-cluster.md) 的规则不放在成员本地：`server.yaml`、企业版的 `cluster.yaml` 都不是它的存放处（`cluster.yaml` 只是集群工具的输入）。
   - `// Ownership: platform.`（[ADR 0094](0094-tenant-as-ownership-scope.md) 决策 9）：它描述的是控制面本身，不属于任何租户。
   - URL 的格式与节点 `server_url` 相同（`normalizeInstallServerURL`：`http` 或 `https`、有主机、可带反向代理的路径前缀、去掉末尾的 `/`）。
   - 核对结果、持有者、收敛进度都不入库：它们是此刻的观察，读取时算出（带短缓存，见决策 7）。
   - 单机同样可以设置：放在反向代理或四层负载均衡后面的单机、换了地址的单机，同样需要 agent 收敛到新地址。
   - **与 ADR 0025 的关系（修订其决策 1）。** 0025 删掉的是会互相覆盖的隐式来源与推断。这里只有一个来源，由管理员显式给出，并且保存前由 server 核对它确实回到本平台（决策 3）；server 仍不推断地址，没有设置时一切照旧。API 上收 `server_url` 的地方（创建节点、SSH 纳管、云厂商安装）仍然必填、仍以调用方给的为准，server 不拿访问地址替换调用方给的值。

2. **只有管理员能改；核对不通过不保存（产品决定 2）。** 路由 `GET /api/v1/access-address`、`POST /api/v1/access-address/check`（只核对、不保存）、`PUT /api/v1/access-address`（核对通过才保存）、`DELETE /api/v1/access-address`（清除，agent 保留各自当前的地址）。全部 `JWT(admin)`；写操作记审计事件（[ADR 0104](0104-audit-events.md)）；新路由进路由清单。
   - `PUT` 在同一个请求里重新核对，不信任客户端带来的「已核对」；不通过回 409 和逐项结果（决策 3），什么都不保存。
   - 已经保存的地址之后变坏（例如 VIP 没人持有了）时，设置页显示核对失败，地址不自动清除。
   - 企业版集群工具（安装、扩容）在入口建好之后用同一个 `PUT` 写入，用的是它本来就持有的管理员凭据；不另开写入路径。

3. **核对：经这个地址到达的是本平台的一个就绪成员，并且答案稳定。** 由处理请求的进程执行（集群里业务请求本来就转给 leader），总时限 10 s：
   1. **格式**：不合格回 `ACCESS_ADDRESS_INVALID`（`field`、`reason`）。
   2. **解析**：主机名在执行核对的进程上解析，得到一组 IPv4/IPv6 地址；解析失败回 `ACCESS_ADDRESS_LOOKUP_FAILED`（`host`）。
   3. **不是成员自己的地址**：集群里，解析出的任一地址等于成员关系里某个成员的地址时拒绝，`ACCESS_ADDRESS_IS_MEMBER`（`member`）：成员 1 停机正是要避免的情形。单机不做这一项。
   4. **入口证明**：经这个地址请求三次决策 4 的 `GET /api/v1/entry-proof?nonce=<随机 128 位>`，每次新开连接、间隔 0.5 s。TLS 校验与 agent 拨号相同（同一份信任配置）。连不上、超时、TLS 不通过、不是证明格式的回答回 `ACCESS_ADDRESS_UNREACHABLE`（`reason`：`connect`、`timeout`、`tls`、`http`，`http` 时带 `status`）。证明不成立回 `ACCESS_ADDRESS_NOT_THIS_PLATFORM`（`reason`：`not_gpuworks`、`other_platform`、`proof_invalid`、`superseded_generation`）。
   5. **答者就绪**：每个回答里的成员都报告自己就绪，并且在成员关系里是在线的投票成员；否则 `ACCESS_ADDRESS_HOLDER_NOT_READY`（`member`、`refusal`，后者是该成员此刻的拒绝代码）。
   6. **落在成员上的地址恰好一个持有者**：经成员通道问每个成员「这些地址里有没有配在你的网卡上」（决策 5）。有成员持有时就是「VIP 落在成员上」：持有者必须恰好一个（0 个回 `ACCESS_ADDRESS_VIP_NOT_HELD`；多于 1 个回 `ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL`，带 `members`），并且三次证明都来自它（否则 `ACCESS_ADDRESS_HOLDER_UNSTABLE`，带 `members`）。没有成员持有时按外部入口（负载均衡、域名）处理，三次证明可以来自不同的就绪成员。有成员问不到时结论是「未知」（`ACCESS_ADDRESS_CHECK_INCOMPLETE`，带 `members`），不算通过。
   - 结果是逐项的列表（每项 `id`、`status`（只用 `proto.Check*`）、码与参数），由 server 下发，控制台只展示（[ADR 0067](0067-runtime-outcomes-as-codes.md)）。每个码在同一改动里补 en/zh 文案与错误码参考的一行。

4. **入口证明端点 `GET /api/v1/entry-proof`。** 由收到请求的进程自己回答，不转发、不读库、不鉴权，与 readyz 同一路径类（ADR 0109 决策 4 的路径表加一行，契约测试由同一张表驱动），成员业务关闭时照样回答。
   - 请求带 `nonce`（16–64 个十六进制字符，否则 400）。回答 200，`Cache-Control: no-store`，正文：
     - 集群成员：`{"kind":"member","member":<成员密钥指纹>,"generation":<集群代际>,"ready":<bool>,"refusal":<此刻的拒绝代码或空>,"certificate":<成员证书 PEM>,"signature":<成员私钥对 "gpuworks-entry-proof\n" 与 nonce、member、generation、ready、refusal 的签名>}`。核对方用本集群的 CA 校验证书链与签名，证书里的集群身份不是本集群就是 `other_platform`。`ready` 与 `refusal` 取自与 readyz 相同的判断（`memberstate.Ready`），不另做判断。
     - `generation` 是集群代际（ADR 0138，尚未合入；以它合入时的字段为准）：低于执行核对的进程所知的代际时回 `superseded_generation`。恢复之后用旧数据目录起来的成员同属一个集群 ID、证书也有效，只看证书分不出它。0138 合入之前没有这个字段，核对跳过这一项。
     - 单机：`{"kind":"single","ready":true,"proof":<HMAC>}`，HMAC 的键是本进程启动时随机生成、只在内存里的 32 字节；核对方就是同一个进程，用同一个键验证。经地址回到的若是别的进程，验证不过，回 `other_platform`。
   - 回答里没有可读的配置与名字，集群身份只在证书里（成员之间的 TLS 今天已经出示同一张证书）。每个来源地址限速（每秒 5 次）。
   - readyz 不带身份：它的约定是「响应不含任何配置、身份或计数」，并且外部探针每 2 秒调用一次；证明只在核对时调用。

5. **成员报告自己持有哪些入口地址。** 成员通道加一条成员自己的调用 `/_member/entry-addresses`（ADR 0109 决策 5：只有被接纳的成员能调用），请求是一组 IP，回答是其中配在本机网卡上的那些（读 `net.InterfaceAddrs()`，不执行外部命令）。只在核对与状态读取时按需调用（决策 7 的缓存），不做周期性上报。
   - 同一个事实给企业版的「管理服务」页签显示 VIP 持有者，也给 GWKS-980、GWKS-855 的修复一个可靠的输入：本成员何时失去入口地址。

6. **入口健康检查按 readyz 的回答分三类；参考入口据此配置（GWKS-987）。** readyz 本身不变。`docs/explanation/control-plane-cluster.md`「入口的健康检查」一节增加这张表，参考入口与企业版生成的 keepalived 都按它配置：

   | 类 | readyz 的回答 | 入口应当 |
   |---|---|---|
   | 就绪 | 200，正文 `{"status":"ready"}` | 正常转发 |
   | 应答 | 503 且带 `X-Gpuworks-Refusal`（成员自己的闸门给出的拒绝，包括升级窗口的 `cluster_upgrade`），并且代码不是要运维处理的持久拒绝（`proto.RefusalPersists` 为真的那些，如 `member_revoked`、`identity_conflict`，以及 ADR 0138 的 `cluster_data_superseded`） | 没有就绪成员时仍转给它，让客户端拿到带码、带 `Retry-After` 的 503 |
   | 无应答 | 连接被拒绝、超时（检查超时 2 s）、其他任何状态，503 不带该头，或带的是持久拒绝 | 不转发 |

   - 今天每个 readyz 的 503 都带这个头（`businessRefusals.mark` 总是写它，不认识的代码写成 `other`），持久拒绝不带 `Retry-After`（`answerNotReady`），所以三类只凭状态码与头就能区分。
   - 「应答」类不区分其余的拒绝代码：没有就绪成员时，一个回 `no_known_leader` 的少数派成员也比一个连不上的成员好，客户端拿到可重试的回答而不是复位。只有没有就绪成员时才轮到它，不会把流量从就绪成员引走。
   - 参考 HAProxy：三个成员各写两行，主服务器检查只认 200，`backup` 服务器检查「200，或 503 并带 `X-Gpuworks-Refusal` 头且不是持久拒绝」。主服务器全部 DOWN 时 HAProxy 才用 backup，升级窗口里客户端拿到成员的 `CLUSTER_UPGRADE_IN_PROGRESS`，而不是 `<NOSRV>` 断连。`http-check expect` 的具体写法在实施时用参考版本的 HAProxy 在 L3 核对；参考版本不支持按头判断时，文档写明退化为今天的行为。GWKS-987 按这一条修文档与验收。
   - keepalived：企业版用两个检查脚本给出三档优先级（企业版 ADR 0046 的 2026-12-09 修订）。
   - 检查的间隔、`fall`、`rise`、超时仍是 ADR 0109 决策 10、14 给出的值（`standard`：`interval 2`、`fall 2`、`rise 2`、`timeout 2`；`slow-storage` 含带延迟的写法：`fall 3`，其余相同）。

7. **读取面与控制台的预填（修订 ADR 0025 决策 2）。**
   - `GET /api/v1/access-address` 返回 `{url, check, holder?, convergence}`：`check` 是决策 3 的逐项结果（同一进程上缓存 5 s，页面打开期间每 10 s 读一次）；`holder` 是持有者成员（VIP 落在成员上时）；`convergence` 是决策 8 的各状态计数，每个状态最多带 20 个节点样例。计数由收敛工作者增量维护（节点状态变化时加减），读取不扫全部节点。
   - 设置了访问地址时，server 随字典接口下发 `default_server_url`；控制台凡是用 `window.location.origin` 预填 server 地址的地方（添加节点、云实例安装、API 密钥页的网关地址、部署示例、MCP、Kubernetes 与 Slurm 条目表单）改用它预填，用户仍可以改。没有设置时下发空值，控制台保持今天的行为。API 照旧以调用方传入的地址为准（决策 1）。
   - 控制台「设置」里新增「访问地址」卡片：当前地址、逐项核对结果、持有者、agent 收敛进度（按状态计数，可展开节点与码）、「检查」「保存」「清除」。文案写问题、修法与操作，不堆灰色说明。

8. **agent 收敛到访问地址：期望状态，保存即自动迁移，先试拨再切换，只在确认期内退回（产品决定 4、5、6；修订 ADR 0051 决策 2 与 ADR 0025「后果」第 2 条）。**
   - **下发。** `Registered` 增加 `access_url`（可省略）；访问地址变化时，server 经控制通道发一条新的控制消息 `access.address`（`{url}`）。这是期望状态：每次接入都随 `Registered` 再给一次，离线的节点下次接入时收到，重复下发无副作用。
   - **谁处理。** agent 侧由连接的所有者（`internal/agent/conn`）处理，`internal/agent/app/owners_test.go` 的所有者表加一行；不往 `NodeRuntime` 加字段、方法或 `OnRPC` 的 case（[ADR 0066](0066-agent-state-by-owner-and-lifetime.md) 决策 8）。
   - **能力协商。** agent 的 hello 在 `Caps` 里宣告 `access_address`。不宣告的旧 agent 不下发，状态记为「需要升级 agent」，升级后自动收敛。
   - **配置文件的第二个写入方（修订 ADR 0051 决策 2）。** 切换由 agent 自己改写 `gpuworks-agent.conf`，与 `configure` 一样经 `agentconf.Write` 整份写临时文件再改名；`agentconf` 仍是字段与读写的唯一定义处。新增键 `FALLBACK_SERVER`，只在确认期内存在；旧版本的 agent 按 0051 决策 1 忽略不认识的键。地址实际来自命令行 flag 或环境变量（0051 决策 4、5：没有配置文件的旧安装，或临时覆盖）时，改文件不会生效，agent 不切换，报告 `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE`（`reason`：`no_config_file`、`flag_override`、`env_override`），状态显示为「需要重装 agent」。
   - **步骤**（agent 的当前地址已等于 `access_url` 时什么都不做）：
     1. **试拨**：以 `Hello.Smoke` 经新地址做一次完整的握手（WebSocket、yamux、hello，用本节点的令牌），不登记会话，与 `gpuworks-agent smoke` 同一路径。令牌只在本平台的库里，握手成功同时证明新地址回到的是本平台。失败时不切换，报告 `AGENT_ACCESS_ADDRESS_PROBE_FAILED`（`reason`：`dns`、`connect`、`timeout`、`tls`、`rejected`、`other`），按 1、2、4……至多 30 分钟退避重试，期望状态变了立即重试。
     2. **写配置**：`SERVER` 换成新地址，`FALLBACK_SERVER` 记旧地址。
     3. **改拨**：随机等待 0–5 s（打散同时收到消息的节点）后结束当前控制连接、拨新地址。这是一次普通重连：数据通道退役，上面的推理流跑到结束（[ADR 0096](0096-inference-streams-survive-a-session-move.md)），新会话替换旧会话（[ADR 0110](0110-session-migration.md)）。
     4. **确认或退回**：经新地址收到 `Registered` 即确认，删除 `FALLBACK_SERVER`。切换后 10 分钟内一次也没有经新地址登记成功，并且旧地址试拨成功，才改回旧地址，下次接入时报告 `AGENT_ACCESS_ADDRESS_REVERTED`（`reason` 是最后一次失败的类别）。确认之后不再退回：那之后新地址不通是入口故障，退回成员地址会把故障藏起来，也违反「成员地址不是受支持的入口」。
   - **server 侧。** 节点经新地址登记、hello 报告的 `server_url` 等于访问地址时，把节点的 `server_url` 写成访问地址，并入登记本来就有的那次写入，不另开事务。这是 server 自己下发的值经 agent 用令牌确认，不违反「server 不采用 agent 报告的任意地址」。
   - **节流。** 访问地址保存后，收敛工作者按节点分页遍历一次，对在线节点每秒至多下发 20 个（1000 节点约 50 s，加上 agent 的随机等待）；不按事件全量扫描，进度计数增量维护。
   - **状态**（每个节点一个，由 server 推出，不入库）：`converged`、`switching`、`probe_failed`（带码）、`reverted`（带码）、`not_persistable`（带码）、`offline`（下次接入时收敛）、`agent_upgrade_needed`、`not_applicable`（`server_dial` 节点：server 拨它，没有 server 地址，[ADR 0051](0051-agent-launch-configuration-file.md) 决策 6）。
   - **Kubernetes 与 Slurm 接入的节点一起迁。** 访问地址保存时，同时把这些集群条目记录的 `server_url` 改成访问地址，之后生成的清单与 setup 脚本用它；节点上的 agent 照样按期望状态收敛。Pod 重建或节点重新接入时 agent 的配置回到清单里原来的地址，下次接入时再收敛一次（旧地址仍要可达）。条目在它的节点还有没收敛的时提示重新应用，这个提示由节点的收敛状态推出，不新增持久化事实。
   - **回滚**：把访问地址改回旧值或清除就是回滚，走同一条路径。agent 只在试拨成功后才切换，填错的地址带不走 agent。

9. **成员之间的连接永不经访问地址。** 数据库（9001）、成员会话（9002）、加入与证书（9443）只用成员关系里的成员地址与双向 TLS：成员通道、数据库连接、加入令牌里的地址都来自成员关系，不读访问地址。VIP 以 `/32` 加在网卡上，不是网段路由的首选源地址，所以成员发往对等方的连接的源地址仍是成员地址（对等方按成员地址核对接纳）。这一点由测试守住（「验证」）。

10. **不做的事。**
    - 生成、下发 keepalived 或任何负载均衡的配置（企业版 ADR 0046）。
    - 给 agent 下发多个地址，或在入口不通时退回成员地址。
    - VIP 漂移时在途连接的处理（GWKS-855、980、915）：VIP 离开一台仍在运行的成员时，终止在它上面的连接既收不到字节也收不到复位，内核已不能以 VIP 为源地址发包。决策 5 给这些单的修复提供输入，修复本身不在本 ADR。

## 不采用的方案

- **访问地址放在 `server.yaml` 或 `cluster.yaml`。** 成员本地，三台可能不一致，改了要重启；违反「必须复制的事实不放在成员本地」（ADR 0120）。`cluster.yaml` 是集群工具的输入，server 不读它。
- **放在企业版。** 单机放在反向代理后面、单机换地址时同样需要；agent 与协议在开源，企业版不能单独改，最后两边都要改。
- **恢复 ADR 0025 之前的推断（请求 `Host`、出口网卡）。** 0025 的理由仍然成立；这里只接受管理员显式给出、核对过的一个地址。
- **readyz 带上集群身份。** readyz 被外部探针高频调用，约定是不含身份；身份校验只在核对时需要。
- **只比对一个不签名的集群 ID。** 任何服务都能照抄一个字符串；签名由成员证书背书，伪造不了。
- **server 采用 agent 报告的地址。** 持有令牌就能报告任意地址；今天的规则保留，server 只确认自己下发的值。
- **试拨用 `/healthz` 或普通 HTTP。** 证明不了地址回到本平台；令牌握手能证明。
- **核对不通过也允许保存（带确认）。** agent 本来就不会切到试拨不通的地址，保存它只会让每个节点都试拨失败。
- **永不自动退回，或永远保留旧地址作后备。** 前者让入口刚坏的那几分钟里节点等管理员；后者等于给 agent 两个入口，与「只访问一个入口」的约定冲突。
- **存量 agent 由管理员按批选中后迁移。** 这正是要消除的手工步骤；1000 个节点要分多页操作。
- **入口健康检查只认 200（今天的参考形态）。** 升级窗口与全体不就绪时入口把所有成员摘掉，客户端拿到断连而不是带码 503（GWKS-987）。
- **让 readyz 在升级窗口回 200。** 入口会在真实不可用时继续送流量，而且分不出「升级」与「就绪」；三类回答保留了 503 的语义。

## 代价（按 1000 节点 / 3000 实例）

- 保存一次访问地址：一次分页遍历、每秒至多 20 条控制消息，之后每个节点一次重连。与一次滚动升级里 agent 的重连量相当，被节流打散。
- 每个节点确认时多更新一列，并入登记写入。
- 核对时三次 HTTP 请求与每个成员一次成员通道调用；页面读取有 5 s 缓存。
- agent 配置文件多一个只在确认期存在的键。

## 验证

- **store**：设置键的读写、没有该键的旧数据、类型变更的读时兼容；所有权注释与实体清单的检查。
- **核对**（不开库的部分先写）：每个码各一例，忠实的夹具：解析失败、连接被拒绝、超时、TLS 不受信任、对方回 200 但不是证明（今天扩容检查会误判为「可访问」的情形）、另一个集群的成员签发的证明、代际更低的成员签发的证明、证明里成员未就绪、三次证明来自不同成员（VIP 来回切换）、两个成员都持有地址、没有成员持有（外部入口，三次来自不同成员也通过）、一个成员问不到（结论未知）、地址是成员地址。
- **入口证明端点**：路径表契约测试（不转发、不鉴权、不读库，成员业务关闭时照样回答）；签名的字面 wire JSON；随机数格式的 400；限速。
- **API 契约**：四条路由进路由清单，覆盖鉴权、成功、校验、409 的逐项结果、404/405；DTO 用字面 JSON 比对，字典接口的 `default_server_url` 有与无两种。
- **agent（`internal/agent/conn`）**：试拨成功后切换并改写配置；试拨失败不切换、退避、期望状态变化时立即重试；切换后 10 分钟没有登记且旧地址可用时退回，旧地址也不可用时不退回；确认后删除 `FALLBACK_SERVER`、不再退回；重复的期望状态不产生动作；地址来自 flag 或环境变量、没有配置文件时报 `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE`；旧 agent 不宣告能力时 server 不下发。配置写入的失败、部分写入与原子替换。夹具经生产的拨号路径，不绕开 `Hello.Smoke`。
- **hub 与收敛工作者**：节流上限、分页遍历、增量计数在节点上下线与状态变化时正确；确认写入并入登记事务；Kubernetes 与 Slurm 条目地址随保存更新。
- **成员之间的源地址**（`-tags=multiproc` 或 L3）：在持有 VIP 的成员上，到对等方 9001、9002、9443 的连接的本端地址是成员地址；这三个监听器都不在 VIP 上。
- **控制台（RTL）**：访问地址卡片的加载、空、错误、成功与各核对项；安装抽屉与 API 密钥页在有无 `default_server_url` 时的预填。
- **规模**：`GPUWORKS_FLEET_NODES=200` 的 churn 用例下保存一次访问地址，server CPU 秒数与改动前对比；增加一个 1000 节点的收敛用例（全部收敛的时长、server RSS 与 CPU 预算）。
- **真机**：企业版 ADR 0046 的 2026-12-09 修订列出的真机验证计划。

## 实施

1. （GWKS-993）设置键、核对、入口证明端点、成员持有地址的成员调用、读写路由；文档：`docs/reference/api.md`、`docs/explanation/control-plane-cluster.md` 的三类回答与参考 HAProxy、错误码与 en/zh 文案、`CONTEXT.md` 的「访问地址」，`docs-en` 同步。
2. （GWKS-994）agent 的期望状态、试拨、切换与退回；收敛工作者与状态；Kubernetes 与 Slurm 条目地址的联动。
3. （GWKS-993；收敛进度的展示随 GWKS-994）控制台：访问地址卡片、`default_server_url` 预填。
4. （GWKS-993）ADR 0138 合入后：证明带 `generation`，核对比较代际。

## 后果

- 扩容后的集群第一次有了「agent 不再指向成员 1」的产品路径（企业版 ADR 0044 决策 11 的缺口由此关闭）。
- ADR 0025 的「server 不存自己的对外地址」改为「server 至多存一个由管理员给出并核对过的访问地址，只用于预填与 agent 收敛，不推断、不替换调用方给的地址」；「已装节点不会自动跟着变」不再成立。
- ADR 0051 的「只有一个写入方」改为两个：`configure` 与访问地址的切换，都经 `agentconf.Write`。
- 节点的 `server_url` 由 server 在 agent 确认后改写；管理员手工改节点地址的路由保留。
- 参考 HAProxy 配置变长（主、备各三行）；文档写明旧形态在升级窗口里的表现（GWKS-987）。

## 产品决定（2026-12-09）

产品负责人 2026-12-09 对八个问题全部采纳推荐，已写进上面的决策：

1. 访问地址的设置、核对、agent 收敛、控制台预填放在开源核心（决策 1）。
2. 核对不通过的地址不能保存；保存后变坏时只显示，不自动清除（决策 2）。
3. 入口健康检查三类、keepalived 三档（决策 6；企业版 ADR 0046 修订 2026-12-04 的第 1 个决定）。
4. 保存即自动迁移存量 agent，在线节点每秒至多 20 个（决策 8）。
5. 只在切换后 10 分钟的确认期内、且旧地址可用时自动退回（决策 8）。
6. 经 Kubernetes、Slurm 接入的节点一起迁移（决策 8）。
7. 控制台扩容抽屉的访问地址三选一（企业版 ADR 0046 修订）。
8. 本次不随产品打包 keepalived，离线交付另建跟踪单 GWKS-996，等现场需要（企业版 ADR 0046 修订）。
