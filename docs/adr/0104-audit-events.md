# ADR 0104: 审计事件在核心写入的同一事务里追加：谁、在哪个租户、对什么、做了什么、结果

日期：2026-12-02 · 状态：提议中（依赖 [ADR 0094](0094-tenant-as-ownership-scope.md) 的租户句柄与租户数据规则、[ADR 0101](0101-action-authorization.md) 的动作名；补充 [ADR 0071](0071-installable-extensions.md) 决策 10、11、12 里「审计」的落处；与 [ADR 0103](0103-metering-facts.md) 的计量事实分工；扩展等级的说法见 [ADR 0084](0084-extension-levels-and-table-kind-registry.md)）

## 背景

核心没有审计表。今天能回答「谁做了什么」的只有三样东西：

- 进程日志里带 `"audit", true` 的行：插件管理（`pluginbridge/admin.go`、`upgrade.go`、`upgrade_boot.go`）、限制覆盖（`pluginbridge/overrides.go`）、离线维护（`pluginbridge/maintenance.go`）、extclock 纠正（`app/plugin_hostapi.go`）、插件路由的写入（`api/dynamic_extension_proxy.go` 的 `audit`），以及节点镜像归档的读写（`api/images_preview_path.go` 的 `auditNodeArchive`）；账号改动另有日志行（`api/users.go` 的 `logAccountChange`，连接器经 `host.accounts` 的改动在 `accounts/accounts.go` 的 `changed`）。它们不在库里，没有租户，不能按人或对象查，也不与写入在同一个事务：写入提交了而日志行丢了，或者日志行写了而事务回滚了，都看不出来。
- `TerminalSession`（`store/entities_terminal.go`）：web 终端会话的元数据（谁、哪个节点、起止时间、字节数），不记内容。它只覆盖终端，没有保留期修剪，`TerminalSessions` 只读最新的 100 条。
- `adminName`（`api/plugins.go`）从请求里取出用户名，传给插件管理当作 `by`；别的写入路径不记操作者。

ADR 0071 已经承诺了审计：限制覆盖「持久化、审计」（决策 10），插件管理接口「全部审计」（决策 11），扩展路由由核心先做「审计」再转发（决策 12）。但没有说记在哪里、记什么、能否丢。ADR 0094 引入租户之后，一个租户的管理员要能看到自己租户里谁做了什么，平台管理员要能跨租户看；这只能由核心提供，因为写入发生在核心的 Store 方法里，扩展看不到。

决定形状的代码事实：

- SQLite 只有一个写连接（`store/database_open.go` 的 `SetMaxOpenConns(1)`），dqlite 集群里同样只有主节点写。写入收敛在 `store` 的显式方法里，生产代码里约 195 处 `Transaction(`（含 `membershipWriteTransaction` 这类包装），分布在 105 个文件；事件在提交之后发布。
- 总线（`bus/bus.go`）不带操作者，事件只有主题、键与原因，订阅方缓冲满时按（主题、键）合并，会丢中间值。它是「去重读一次」的提示，不能当记录。
- 操作者只在 api 层知道：`managementAuth`（`api/auth.go`）解析出 `identity{claims, token}` 放进请求上下文；`claims` 有 `UserID`、`Username`、`Role`，`token` 非空表示平台令牌。Store 方法不接收上下文里的身份，多数也不接收 `context.Context`。
- 管理写入的入口：`api/router_inventory_test.go` 的 `fullRouteInventory` 里有 245 条非 GET 路由；另有 `/v1/files` 与 `/v1/batches` 的四条写入（`batch/v1.go` 的 `V1Routes`），用推理 API key 认证。

事后补审计，失败的方式与事后补租户一样：每个写入路径各自补一行，漏掉的写入就是没有记录的写入，而且没人会发现漏了。

## 决策

1. **一张表 `audit_events`，带类型的列，没有 JSON 口袋。** 一行是一次已经发生的写入，或一次被拒绝、失败的写入请求：
   - `id`（自增）；`at`（提交时刻，UTC 的 Unix 毫秒，整数列，索引项比时间文本短）；
   - `tenant_id`：动作所在的租户。对象是租户数据时取对象的租户；对象是平台数据（节点、存储、设置等，ADR 0094 决策 9）时取默认租户，所以平台管理员的平台动作在默认租户里；还没有解析到对象就被拒绝时取调用方的租户。
   - `actor_kind`：`session`（控制台登录会话）、`platform_token`（平台令牌，代表它的用户）、`api_key`（`/v1` 数据面上的写入）、`system`（平台自己按封闭的来源动作，见决策 4）、`extension`（扩展自己动作：不为任何请求的后台动作，或经宿主操作做的核心写入，如 `host.accounts`，决策 2）。`actor_user_id` 为操作者的用户 id，`system` 与 `extension` 为空；`actor_name` 是当时的用户名，或扩展、系统来源的名字。
   - `on_behalf_of`：替用户发起这次请求的代理。核心状态的写入上它只会是扩展 id（扩展替调用它的用户写入，决策 5）或空（用户自己）：AI 助手与 MCP 今天只读（`api/ai_reader.go` 只放行 GET 与固定的连接诊断，`mcp` 的工具都标为 `readOnlyHint`）。`assistant` 与 `mcp` 两个值保留，只出现在助手经路由发出的请求的记录上：它的被拒绝的请求，以及连接诊断（决策 4 里审计的效果，不改核心状态）。
   - `action`：ADR 0101 的动作码（`deployments.delete`），或扩展路由声明的 `<扩展>.<动词>`。
   - `object_kind`（lower_snake，`store` 里的封闭集合，如 `deployment`、`api_key`、`node`）、`object_id`（稳定 id 的文本：数字 id、节点 UUID、key 前缀、优先级类名）、`object_name`（当时的名字）。
   - `result`：`ok`、`refused`、`failed`；`code`：结果不是 `ok` 时的 UPPER_SNAKE 产品码（ADR 0067），参数不存。
   - `request_id`：`chi` 的请求 id（`middleware.GetReqID`），与日志及插件主体的 `request_id` 相同；`system` 事件为空。
   - 文本列都有长度上限（用户名与 `users.username` 相同，`request_id` 128 与 `extapi` 主体的上限相同）。
   - 这些事实无法从别处推出：没有一行记着谁改了它，删除之后连名字也没有了（`DeletedDeployment` 只为部署留名字），所以名字按当时的值存，不 join。不存请求体、修改前后的值与拒绝的参数：它们会带进密钥与被拒绝的输入（与 `TerminalSession` 不记内容的理由相同），也会变成按对象类型变形的 JSON 口袋。
   - 表是租户数据：实体写 `// Ownership: tenant.`，加进 ADR 0094 决策 9 的清单；`tenant_id` 按 ADR 0094 决策 6 为 `NOT NULL`、`CHECK (tenant_id > 0)`、没有默认值。行只追加，除保留期修剪（决策 6）外不改不删；删除用户、部署或租户不删除它们的事件。
   - 降级：建 `audit_events` 的迁移在同一个事务里写核心标记 `audit`（版本 1），并把它加进 `compat.CoreMarkers`。从 v26.12.0 起、不认识它的发布以 `PLUGIN_STATE_TOO_NEW` 拒绝启动，而不是照常服务、悄悄不记审计（同 ADR 0094 决策 7.4 的 `tenancy` 标记）。

2. **核心的每个管理写入在写入的同一个事务里追加事件，经一个显式的 store 辅助函数。**
   - api 层从请求构造一个值 `store.Audit`：身份取自 `managementAuth` 放进上下文的 `identity`，动作取自 ADR 0101 的动作授权为这条路由解析出的动作，请求 id 与 `on_behalf_of` 同上。每个管理写入的 Store 方法以它为第一个参数，在事务里对每个改动的对象调 `recordAudit(tx, a, object)`；这是 `audit_events` 唯一的插入路径，经租户辅助函数写 `tenant_id`。改动多个对象的写入（例如删除部署连带的实例）只为请求点名的对象各记一条。
   - 一个例外：按模板建部署时登记模板的权重模型（[ADR 0099](0099-resource-ownership-classified.md)），模型虽未被请求点名，也作为第二个对象记下：同一事务里再追加一条，动作同为 `deployments.create`、`request_id` 相同，对象为这个模型。模型是平台数据，但这条事件记在调用方的租户里，与部署那条相同，所以租户的读取看得到自己的建部署往平台目录里加了什么。
   - 经宿主操作做的核心写入同样在这条规则里：`host.accounts` 的连接器登录时自动建号、`upsert`、停用与启用、撤销会话（[ADR 0085](0085-external-identity-connectors.md) 决策 4），以及 [ADR 0100](0100-account-and-tenant-states.md) 的锁定与解锁。这些操作也以 `store.Audit` 为参数，`actor_kind` 为 `extension`，`actor_name` 是编译模块名或插件包 id，租户是账号的租户；由 `internal/testenv/extmodule` 的契约测试 `TestHostAccountOperationsAppendAuditEvents` 断言每个操作恰好一条事件、与写入一起回滚。
   - 写入与事件一起提交、一起回滚：没有事件的写入不会提交，没有写入的 `ok` 事件也不会存在。插入失败时写入随之失败；这是「完整」的代价，见取舍。
   - 内部路径（控制器、对账、调度）共用的事务函数保持不导出、不带 `store.Audit`（今天的 `deleteDeploymentTx` 就是这种形状），只有管理入口的导出方法加上事件。所以内部的写不会被误记成管理写入，管理入口也不会忘掉参数：少一个参数编译不过。
   - 为什么不是别的位置：ORM 钩子按 `CLAUDE.md` 禁止，而且它看不到操作者与动作；中间件不知道事务是否提交、新建对象的 id 是什么；放进 `context.Context` 让 Store 读，忘了放的写入照样编译、照样不记。
   - 写入的效果不在核心库里的路由（对 agent 的 RPC、云厂商接口、节点或存储上的文件、插件包文件、server 升级），在效果返回之后用自己的事务追加 `ok` 或 `failed`；效果完成而进程在追加之前退出，这条事件会丢。这类路由是封闭清单 `auditAfterEffect`，每条在测试里写明效果在哪里。
   - 执行：契约测试 `TestEveryWriteRouteAppendsAuditEvent`（`internal/server/api`）。它遍历 `fullRouteInventory` 与 `V1Routes` 里每一条带动作的非 GET 路由（封闭清单 `auditNoEffect` 里的除外，见决策 4）：每条都要有一个用例，用夹具让写入成功，断言恰好一条 `ok` 事件，动作、对象类型、对象 id、操作者与租户都对；`object_id` 只有事务里的路径才知道，所以不在 `auditAfterEffect` 里的路由的事件必须有它。另有用例在 `recordAudit` 之后注入失败，断言写入与事件都不存在。新路由没有用例，测试失败。落地期间尚未覆盖的路由列在一份只减不增的清单里，条数由预算 `audit_routes_pending` 守护，第 3 步结束时为 0。

3. **拒绝与失败的记录是尽力的；成功的写入是完整的。**
   - 审计中间件紧接在 `managementAuth` 之后，在 `sessionOnly`、`readTokensRead` 与 ADR 0101 的动作检查之前，所以这些 403 也被记下；它只处理带动作的非 GET 路由（`auditNoEffect` 除外）。处理函数返回之后，状态码 4xx 记为 `refused`，5xx 与效果失败记为 `failed`，`code` 是响应里的产品码：`writeErrWith`（`api/responses.go`）用 `errors.As` 取出 `*messages.ProductError` 交给中间件包着的响应写入器，没有产品码的 500 记 `INTERNAL_ERROR`；不读、不解析响应体。`object_id` 只在路由有 id 参数时记请求里给的值，不去解析它。
   - 它们发生在任何写入之前或写入回滚之后，没有可以共用的事务。所以放进进程内有上限的队列，每秒至多一次、一个事务批量写入，不在请求路径上做 I/O；按操作者限速。队列满或超过限速时丢弃，计入指标 `gpuworks_audit_dropped_total{reason}`。进程退出时队列里的记录会丢。
   - 每个写入路由用一个 `store.Audit` 带着请求内的记号：事务提交后 Store 把它标为已记录。处理函数返回 2xx 而记号没有被标上（核心路由里这是缺陷，契约测试防住；扩展路由见决策 5），中间件经同一个队列补一条只有路由动作、没有对象的 `ok` 事件。
   - 未认证的请求（401）、跨源拒绝（`MANAGEMENT_ORIGIN_REJECTED`，在身份放进上下文之前）不记：没有操作者，也就没有租户。平台上限的拒绝（ADR 0088、0091）同样不记：`platformGuard` 在 `api/api.go` 里挂在整个路由器上，先于 `managementAuth` 运行，审计中间件看不到这些请求。

4. **审计什么、不审计什么，两边都是封闭的。**
   - 审计：带动作的非 GET 核心路由。不改核心状态、但用平台的凭据或节点访问去做事的请求也在其中（连接诊断 `POST /api/v1/nodes/{uuid}/connection-diagnostics`、凭据与云厂商的测试、节点上归档路径的预览，今天后者已有 `auditNodeArchive` 日志行）：用了哪份凭据、碰了哪个节点，正是审计要回答的；它们归入 `auditAfterEffect`。另外审计 `/v1/batches` 与 `/v1/files` 的写入（`actor_kind` 为 `api_key`，租户是 key 的租户，ADR 0099；动作按 ADR 0101：`/v1` 上建批处理、取消批处理（`POST /v1/batches/{id}/cancel`）与上传、删除文件都是 `batches.submit`；控制台的 `POST /api/v1/batches` 是 `batches.create`，管理员级的取消路由是 `batches.cancel`）；账号事件：登录成功（密码登录与 `GET /api/v1/auth/complete` 的连接器登录）、登出与修改自己的密码，动作码 `auth.sign_in`、`auth.sign_out`、`auth.password` 由 ADR 0101 定义为只用于审计的码，不授予、不拒绝任何东西；密码登录失败只在用户名对应一个账号时记 `refused`（`INVALID_CREDENTIALS`、`USER_DISABLED`、`LOGIN_THROTTLED`，以及 ADR 0100 的 `ACCOUNT_LOCKED`），用户名不对应账号时不记，因为把密码误填进用户名框是常见的事，记下它就把密码存进了表。
   - `system` 事件，来源是封闭集合：`automation`（调度中心按操作者事先下的命令执行的休眠、唤醒与副本变化，`automation/schedule.go` 等）、`reset_password`（`gpuworks reset-password`，`Store.RecoverUserPassword`）、`seed`（启动时建第一个管理员，`EnsureAdmin`）、`plugin_maintenance`（启动时应用的离线维护日志）、`held_actions`（待批操作的到期清扫，见 [ADR 0105](0105-held-actions.md) 决策 7）。`actor_name` 是来源名。
   - 不审计：GET、HEAD、OPTIONS；封闭清单 `auditNoEffect` 里的非 GET 路由，它们只在 server 里计算，不改状态，也不碰节点与外部系统（如部署表单的 `POST /api/v1/evaluate` 与 `POST /api/v1/networks/{id}/tests/estimate`），控制台随表单变化反复调用（`ui/src/pages/deploy/useDeployEvaluation.ts` 每个草稿去抖后调一次），记下来只是噪声；`/v1` 推理网关的请求（计量，ADR 0103）；控制台的推理 `/api/v1/playground/v1/*`（只在设置了 `PlaygroundV1` 时注册，覆盖测试建路由器时设上它，所以这些路由也在清单里），与 `/v1` 同是推理；`POST /api/v1/ai/ask`，它问的是外部模型，不改核心状态，所以也不进 `auditAfterEffect`；`POST /api/v1/mcp`，MCP 只读。这三项与 `/v1` 的量随流量而不是随操作次数增长，逐请求记一行会让决策 8 按管理写入做的估算失效，所以它们写进封闭清单 `auditNoEffect`，各带理由；agent 的连接、状态上报与遥测；控制器的对账、放置与调度保持；保留期修剪（包括本表）；推送表的写入（扩展的答案，不是管理写入，状态由 `GET /api/v1/plugins/{id}/state` 读）；活动心跳 `POST /api/v1/auth/activity` 与通知已读 `POST /api/v1/notices/read`；会话与登录票据的到期清扫。
   - 被暂扣的写入（[ADR 0105](0105-held-actions.md)）不另加列：`held_actions` 的行存下原请求的 `request_id`，挂起、批准与执行的事件都用这个 `request_id`，所以一次查询就能连起谁要的、谁批的、何时执行；批准事件的对象是待批操作（`object_kind` 为 `held_action`），执行时写的事件以请求人为操作者。`result` 仍只取上面三个值。
   - 现有的 `"audit", true` 日志行保留为日志，它们描述的动作各有一条事件。`TerminalSession` 保留为终端会话的明细，打开终端另记一条 `nodes.terminal` 事件，对象是这条会话记录。

5. **扩展追加自己的事件，名字只限自己的，租户只限调用方的。**
   - 扩展路由的写入：核心照决策 3 记录拒绝与失败；扩展在这次请求里没有追加任何事件时，核心在它回答 2xx 之后补一条路由级的 `ok` 事件（对象为空）。所以每次扩展写入至少有一条事件，但它在扩展自己的事务之后追加，崩溃时可能丢，与 `auditAfterEffect` 同类。
   - 编译模块：`Host` 从请求构造 `store.Audit`；写自己的表时用 `ExtensionTables` 上的带审计的写入（`WriteAudited`），事件与模块的写入在核心写连接的同一个事务里，这时模块的写入也是完整的。
   - 插件包（线上格式等第一个要用它的包再冻结，见「扩展等级」）：宿主接口新增追加操作 `POST /host/v1/audit`，事件带一个请求 id，必须是核心转发给这个插件、主体尚未过期的请求；操作者、`on_behalf_of`（插件 id）与租户由核心从它自己记下的那次转发得出，插件不能指定。没有请求的事件（扩展自己的后台动作）以 `actor_kind` `extension` 记在默认租户。
   - 动作必须以扩展自己的前缀 `<id>.` 开头，否则以 `AUDIT_ACTION_NOT_OWNED{extension, action}` 拒绝；请求 id 不是它的有效请求，以 `AUDIT_REQUEST_UNKNOWN{request_id}` 拒绝。扩展不能用核心的动作名或另一个扩展的名字，不能改或删任何事件。
   - 能力用已经保留的 `host.audit`：追加只需要能力，因为它只能写自己的名字；读取还需要清单 schema 1 已有的权限 `read:audit`（风险 `high`，[插件协议](../reference/plugin-protocol.md)）。
   - 这不是表种类，与 ADR 0084 决策 6 不冲突：表种类是扩展当前的答案，整表替换、按规则合并，供核心在判断点上读；审计事件是只追加的事实，没有人据它做判断。编译模块与插件包用同一个操作、同一套校验，不存在决策 6 要避免的「同一概念设计两次」。先例是 ADR 0094 决策 8 的 `host.accounts` 操作。

6. **保留期默认 180 天，在数据保留设置里改，按时间分批修剪。**
   - `DataRetention`（`store/data_retention.go`）加 `audit_days`，默认 180，范围 30 到 1825。它是 `PUT /api/v1/data-retention` 里唯一可选的字段：不带时保留当前值（新安装为 180）。其余字段今天都必填（`api/analytics.go`），但把新字段也设为必填，会让每个现有客户端的整体写入以 `FIELD_INVALID` 失败，没有安装任何扩展的 server 也一样（ADR 0084 准则 3.6）。
   - 应用保留期的循环（`app/opsstats.go`）按 `at` 修剪，照 `deleteEventsOlderThan`（`store/event_retention.go`）的做法：每条语句删一批（200 行），批与批之间让等待的写入先走，决定删什么的读走读连接池，上下文结束即停，下一轮接着删。从不一个事务删一行，也不一条语句删全部。修剪是整台安装的维护流程，经跨租户句柄（ADR 0094 决策 5 的第 3 种），调用点记进 `scripts/arch-constraints.md` 的清单。
   - `GET /api/v1/data-retention/status` 加上本表的行数与估算大小。
   - 要保存更久的站点，由扩展经决策 7 的读取面导出；核心不提供更长的保留期，也不另存一份。租户删除时它的事件怎样处理，与租户的删除一起在 ADR 0094 第 3 步定。

7. **读取面按调用方限定范围；提交后发总线事件。**
   - Store：租户句柄上的 `AuditEvents(filter, cursor, limit)`，过滤条件为时间范围、操作者、动作、对象（类型与 id）、结果；跨租户视图 `AuditEventsAcrossTenants`（ADR 0094 决策 9.3）。按（`at`、`id`）倒序分页，游标不透明，每页至多 200 条。
   - API：`GET /api/v1/audit-events`，动作 `audit.read`（由 ADR 0101 定义，租户范围、管理员级别；租户管理员与平台管理员有，成员没有，默认租户的成员今天也没有这项读取，所以兼容不受影响）。平台管理员可以带 `tenant_id`，不带时读全部租户，每条带 `tenant_id`；别人带这个参数以 `FIELD_INVALID` 拒绝。DTO 与行分开。
   - 租户的读取里，平台管理员在这个租户里做的动作照样显示其用户名：平台管理员本来就管理每个租户，隐去名字就失去了问责；ADR 0094 要保护的是普通账号在别的租户是否存在。
   - Host：`Host.AuditEvents` 与 `GET /host/v1/audit`，范围以调用方的请求为界（ADR 0094 决策 9.4）：租户管理员的请求读它的租户，平台管理员的请求可以跨租户；没有请求时不读。
   - 总线：新主题 `audit_event`（常量 `store.AuditEventTopic`；与现有主题一样是一个 snake_case 词，`bus.Event` 只有主题、键与原因），键是租户 id，原因 `appended`，在提交之后发布；键只由带类型的读取函数 `store.AuditEventChangeOf` 解析（同 `store.NodeFleetChangeOf`），别处不解析键与原因。合并没有关系：事件只提示「这个租户有新的记录」，读者去翻表。插件的事件订阅要等一个加入 `events:audit_event` 的清单 schema（schema 1 的 `events:` 只有 `node_fleet`）。

8. **量与索引按 1000 节点、3000 实例估算。** 只有管理写入进表，逐请求的推理不进，所以行数与人和自动化的操作次数成正比，而不是与流量成正比：
   - 一个繁忙的站点：几十个操作者每天几千次写入，调度中心按计划与自动休眠对上千个部署每天几千次动作，脚本经平台令牌或 API key 的批处理每天几千次，加上限速之后的拒绝。量级为每天 1 万条，180 天约 180 万行，连索引约几百 MB，与 `store/event_retention.go` 实测过的实例事件表（约 100 万行、600 MB）同一量级；平均每秒不到一行，峰值每秒几十行，对单写连接的额外开销是每次写入多一条插入。
   - 自动化每天写 10 万次的站点，180 天是 1800 万行，这时调短保留期；所以下限是 30 天，大小在保留状态里看得到。
   - 索引：`(tenant_id, at)` 服务租户的列表与时间范围；`(at)` 服务跨租户视图与修剪；`(tenant_id, actor_user_id, at)`、`(tenant_id, action, at)`、`(tenant_id, object_kind, object_id, at)` 服务三种过滤。`id` 是 rowid，二级索引自带，所以（`at`、`id`）的排序不需要额外的列。每种查询与修剪的 `EXPLAIN QUERY PLAN` 由测试钉住：用索引，没有 `USE TEMP B-TREE`，没有全表扫描。

## 扩展等级

- 现在：L0。「审计」散在十来处日志行与一张只管终端的表里，每处自己决定记什么。
- 目标：记录本身 L1：一张表、一个插入辅助函数、一个中间件，什么写入必须有事件由契约测试与 `audit_routes_pending` 预算守住。扩展的追加与读取 L2，先只对编译模块开放（`WriteAudited`、`Host.AuditEvents`）；插件包的线上格式（`POST /host/v1/audit`、`GET /host/v1/audit`）等第一个要用它的包有需求时再冻结，同 ADR 0081 的实施顺序。扩展不能改变核心记录什么，也不能拒绝一次写入。
- 准则（ADR 0084 决策 3）：
  1. 现在不是 L1，第 2、3 步收敛到一个辅助函数与一份路由覆盖；
  2. 核心审计什么不随站点变化，停在 L1；保留期随站点变化，是设置，不是扩展；扩展自己的动作随包变化，所以开放追加操作；
  3. `recordAudit` 在写事务里，但只在核心里执行一条插入，不调扩展，也不读任何东西；拒绝的记录不在请求路径上做 I/O；扩展的追加不在任何核心热路径上；
  4. 不在 GPU 容器或宿主上执行代码，不授予设备；
  5. 不需要真机验证；
  6. 没有安装任何扩展时它同样有用：管理员得到每个写入的记录；不带 `audit_days` 的数据保留写入照常成功。行为因此有三处变化，与是否安装扩展无关：每个管理写入在写连接上多一条插入；审计插入失败时写入随之失败（同一事务）；`audit` 标记让 server 拒绝降级到不认识它的发布。写入的响应在其他方面不变；
  7. 契约成本：宿主接口多追加与读取两个操作，数据保留多一个可选字段，一条新路由与一个新主题，都只增不改。核心自己是使用方，但扩展这边还没有第二个使用方，所以先只给编译模块（进程内的接口可以随核心改），插件包的线上格式不提前冻结。

## 取舍

- **同一事务，而不是提交后异步写（发件箱、日志、总线）**：异步写在提交与追加之间崩溃就丢，总线还会合并；同一事务让「写了却没记」不可能。代价是每次管理写入在单写连接上多一条插入，以及插入失败（如磁盘满）时写入也失败；磁盘满时写入本来也会失败。
- **主库，而不是像 `ux.db` 那样的独立库**：同一事务要求同一个库，dqlite 也不提供跨库事务。代价是表进入快照与复制，所以有保留期、量的估算与下限。
- **显式参数，而不是上下文里的值**：参数让漏记变成编译错误；代价是管理写入的 Store 方法与中间的服务包（如 `deployment`）的签名都要改一遍。
- **拒绝尽力记录，而不是也做到完整**：要完整就得每个被拒绝的请求一个写事务，一个反复撞 403 的脚本就能占住唯一的写连接。拒绝说明有人试过；成功的写入才改变了状态，完整性留给它。
- **不存参数与前后值，而不是存一份变更明细**：明细会带进密钥并变成 JSON 口袋；对象的状态历史有各自的事件（如实例事件），审计回答的是谁、何时、对什么做了什么。
- **契约测试，而不是数「写入却没调 `recordAudit` 的 Store 方法」的预算**：静态计数看不出一个处理函数在某个分支上调了不带事件的方法，也看不出对象 id 记错；按路由让写入成功再查表，证明的是行为。代价是每条写路由一个用例，`audit_routes_pending` 让这件事可以分批做完。

## 实施状态

未实施。本 ADR 不新增表种类，所以不等 ADR 0084 的第 1、2 步；它依赖 ADR 0094 第 1 步的租户句柄（已实施），以及 ADR 0101 为每条核心路由定下的动作。顺序：

1. 表与迁移：`audit_events` 与五个索引，同一事务写核心标记 `audit`（版本 1）并加进 `compat.CoreMarkers`；迁移测试覆盖结果 schema、重复打开幂等、中途注入失败时步骤与标记一起回滚，另测不认识标记的构建拒绝启动；实体加进 ADR 0094 决策 9 的清单与 `store_entities_without_ownership` 的代码清单；每种列表查询与修剪的 `EXPLAIN QUERY PLAN` 测试。
2. `store.Audit`、`recordAudit` 与请求内的记号；api 从 `identity`、路由动作与请求 id 构造它的辅助函数；`writeErrWith` 把产品码交给中间件；`on_behalf_of` 的取值。
3. 逐路由覆盖：按路由组给管理写入的 Store 方法与服务包加上 `store.Audit`；契约测试 `TestEveryWriteRouteAppendsAuditEvent` 与封闭清单 `auditAfterEffect`、`auditNoEffect`（每条写明理由）；预算 `audit_routes_pending` 登记进 `scripts/arch-constraints.txt`，只减不增，到 0 为止；`host.accounts` 各操作（含 ADR 0100 的锁定与解锁）带上 `store.Audit`，契约测试 `TestHostAccountOperationsAppendAuditEvents`；按 `CLAUDE.md` 的规模规则加一个机群 churn 用例（`GPUWORKS_FLEET_NODES=200`，调度中心的自动化作用于大量部署），对比带审计与不带审计时 server 的 CPU 秒数。
4. 拒绝与失败：中间件、有上限的队列、按操作者限速、指标 `gpuworks_audit_dropped_total`；账号事件与 `system` 事件；补记路由级事件的测试。
5. 保留期：`audit_days`、修剪（分批、上下文结束即停、读走读连接池的测试）、保留状态里的行数与大小。
6. 读取面：租户句柄与 `AuditEventsAcrossTenants`；`GET /api/v1/audit-events`，路由清单黄金文件，字面 wire JSON 的 DTO 测试，覆盖平台管理员、租户管理员、成员（403）、匿名（401）、参数校验、405；控制台的审计页（只展示 server 下发的字段与可用的过滤）；总线主题 `audit_event` 与 `AuditEventChangeOf`；`Host.AuditEvents` 与 `WriteAudited`，`internal/testenv/extmodule` 的契约测试（不是自己的前缀、跨租户读取都被拒绝）。插件包的 `POST /host/v1/audit` 与 `GET /host/v1/audit` 等第一个要用它的包，届时加对假插件进程的契约测试（另含过期的请求 id）。
7. 文档：`docs/reference/api.md`（新路由；`PUT /api/v1/data-retention` 多一个可选字段 `audit_days`，不带时保留当前值）、`docs/how-to/upgrade-and-compatibility.md` 的升级说明写明三处行为变化（每个管理写入多一条插入、审计插入失败时写入失败、`audit` 标记拒绝降级到不认识它的发布），CLI 参考里的 `audit` 标记、`configuration.md`（数据保留）、`plugin-protocol.md`、`docs/dev/extensions.md`；新码 `AUDIT_ACTION_NOT_OWNED`、`AUDIT_REQUEST_UNKNOWN` 的 en/zh 文案；`CONTEXT.md` 的术语。
