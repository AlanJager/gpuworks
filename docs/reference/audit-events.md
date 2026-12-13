# 审计事件

审计事件回答「谁、在哪个租户、对什么、做了什么、结果怎样」（[ADR 0104](../adr/0104-audit-events.md)）。本页是它们的参考：表里记什么、什么时候记、怎样读、哈希链的规范编码与导出格式。读取与校验的路由见 [REST API](api.md#audit审计事件)，命令行的校验见 [CLI](cli.md#gpuworks-audit-verify)。

## 记录什么

一行是一次已经发生的管理写入，或一次被拒绝、失败的写入请求：

| 列 | 说明 |
|---|---|
| `id` | 链上的位置：链头的 `id` 加一，由插入时显式写入 |
| `at` | 追加的时刻，UTC 的 Unix 毫秒；队列写入的拒绝记录取请求被拒绝的时刻 |
| `tenant_id` | 动作所在的租户：对象是租户数据时是对象的租户，平台数据（节点、存储、设置等）记在默认租户，还没有对象就被拒绝时是调用方的租户 |
| `actor_kind` | `session`（控制台登录会话）、`platform_token`（平台令牌）、`api_key`（`/v1` 上的写入）、`system`（平台按封闭的来源动作）、`extension`（扩展自己的动作） |
| `actor_user_id`、`actor_name` | 操作者的用户 id（`system` 与 `extension` 为空）与当时的名字，或系统来源、扩展的名字 |
| `on_behalf_of` | 替用户发起请求的代理：扩展 id、`assistant`、`mcp`；用户自己发起时为空 |
| `action` | 路由的动作（如 `deployments.delete`，见 [REST API 的路由的动作](api.md#路由的动作)）、只用于审计的 `auth.sign_in`、`auth.sign_out`、`auth.password`、`auth.display_name`、`audit.trim`，或扩展的 `<扩展>.<动词>` |
| `object_kind`、`object_id`、`object_name` | 对象的类型（`user`、`node`、`deployment`、`audit_event` 等）、稳定 id 的文本与当时的名字；路由级的事件与被拒绝的请求只带路径里给出的 id |
| `result`、`code` | `ok`、`refused` 或 `failed`；不是 `ok` 时为产品码（不存参数） |
| `request_id` | 请求 id，与访问日志的 `request_id` 相同（`r<8 位十六进制>-<序号>`，跨重启与集群成员唯一） |
| `client_addr`、`peer_addr` | 客户端地址，按 `trusted_proxies` 解析，与访问日志和登录限流相同；经可信代理转发时 `peer_addr` 是代理，否则为空 |
| `credential_ref` | 所用凭证的引用：会话为 `s:` 加 12 个十六进制字符（与这次会话的 `auth.sign_in` 事件相同），平台令牌与 API key 为各自的前缀；从不记令牌或令牌的哈希 |
| `hash_version`、`prev_hash`、`hash`、`anchor_hash` | 哈希链（见下文）；`anchor_hash` 只在修剪留下的锚点上有值 |

永远不记：请求体与查询串、请求头与 Cookie、令牌、密钥、密码、登录票据，以及外部身份源的 subject。

## 什么时候记

- **成功的写入**：在写入的同一个事务里追加，与写入一起提交、一起回滚。核心路由的写入发现没有要改的（重复的取消、每一项都被拒绝或已经做过的批量写入）时不记，扩展与插件路由的成功写入总有事件；批量写入的回答里被拒绝的单项不另记。一个对象一条事件；删除连带删掉的、有自己身份的资源也各有一条，记在各自的租户里：随节点或模型删掉的部署、随 Slurm 条目删掉的节点、随存储删掉的模型、随镜像系列删掉的版本，以及随最后一个版本删掉的镜像系列。其余连带删掉的行（部署的实例、节点的卡、存储的模型文件、云账号的实例）不另记。
- **效果不在核心库里的写入**：对 agent 的 RPC、云厂商与集群的接口、节点或存储上的文件、插件宿主、`server.yaml` 与 server 进程本身。效果返回之后、请求结束之前，用自己的事务追加 `ok`（2xx）或 `failed`（5xx，或者开始发出效果之后的 4xx：server 已经开始向 agent 发送这个请求的 RPC 或流，或者效果的一部分已经做完）；效果完成而进程在追加之前退出，这条事件会丢。开始发出效果之前的拒绝，包括只为检查请求而发给 agent 的读取之后的拒绝，按下一条记为 `refused`。对象是路径里给出的那一个（如节点、存储、插件）。核心路由在自己的写入之前先在库外做的效果同样如此：删除节点经 SSH 卸载了 agent 之后答的 4xx（卸载没有确认的 `NODE_UNINSTALL_UNCONFIRMED`，或卸载之后才发现有部署用着节点的 `NODE_IN_USE`）记 `failed`，卸载之前的拒绝（没有保存的 SSH 凭据）仍记 `refused`。
- **被拒绝与失败的写入请求**：写路由回 4xx 记 `refused`、回 5xx 记 `failed`，码取响应的产品码；客户端在 server 答复之前断开的写请求记 `failed`，码为 `REQUEST_ABANDONED`。写入已经提交、之后的一步失败时（例如取消评测之后没能确认停止执行，回 503 `BENCHMARK_CANCEL_UNCONFIRMED`），请求只有写入的那条 `ok` 事件，不另记 `failed`；建节点是例外：节点建好之后保存它的 server 地址失败时，server 删掉这个节点，并在同一个事务里记这次请求的 `failed`（`INTERNAL_ERROR`）。它们放进进程内有上限的队列，每秒至多一次批量写入，按操作者限速（写路由成功后补记的路由级事件另有十倍的额度）；队列满或超过限速时丢弃，计入指标 `gpuworks_audit_dropped_total{reason}`（`queue_full`、`rate_limited`、`write_failed`，缺操作者或动作的事件为 `invalid`）。未认证（401）与跨源拒绝不记。
- **登录与登出**：密码登录与经身份源登录成功记 `auth.sign_in`，登出记 `auth.sign_out`，修改自己的密码记 `auth.password`，修改自己的显示名记 `auth.display_name`（事件只记账号，不记显示名的值；管理员改显示名是路由事件 `users.manage`，连接器改显示名与它的改名一样记为扩展的事件）。密码登录失败只在用户名对应一个账号时记 `refused`（`INVALID_CREDENTIALS`、`USER_DISABLED`、`ACCOUNT_LOCKED`、`LOGIN_THROTTLED`）。
- **系统事件**：启动时建第一个管理员与启动参数 `--model-endpoint` 补上的拉取源规则（`seed`）、`gpuworks reset-password` 与体验环境的改密（`reset_password`）、修剪的锚点（`retention`）。
- **审计的读取**：导出与链的校验在结束之后各记一条（`audit.read`、`audit.verify`）。

不记：GET 等读取、`/v1` 推理与控制台的推理试用、AI 助手的提问与 MCP、部署表单的评估这类只在 server 里计算的请求。

## 读取

- 平台管理员（默认租户的管理员）读全部事件，另可按客户端地址与凭证引用过滤。只有默认租户时，能读审计事件的就是平台管理员，下面关于其他租户的两条不起作用。
- 有默认租户以外的租户时，租户管理员（动作 `audit.read`）读本租户的事件，不带 `tenant_id`、`peer_addr` 与链的列。
- 这样的读者看到的事件，操作者不是本租户的账号时（只会是平台管理员在本租户的资源上动作），不是平台管理员的读者只看到操作者是一位平台管理员：`actor_platform_administrator` 为真，`actor_user_id`、`actor_name`、`client_addr` 与 `credential_ref` 为空；按 `actor_user_id` 过滤时点名本租户以外的账号什么都读不到，与点名不存在的账号一样，所以过滤也认不出是哪位平台管理员；列表、导出与扩展经宿主的读取都一样。表里存的是全部事实：平台管理员的读取与导出、链的校验看到每一列。
- 分页按 (`at`, `id`) 新的在前，游标不透明；每页至多 200 条。
- 每个租户有新事件时，总线主题 `audit_event` 发一个以租户 id 为键的事件（原因 `appended`），只是提示，读者去翻表。

## 保留期

数据保留设置的 `audit_days`（默认 180，30 到 1825）。主节点按 `id` 从最旧的一行删起，每批至多 200 行一个事务，遇到第一行未过期就停；每批在同一个事务里追加一条锚点：动作 `audit.trim`、对象是被删的最后一行（`audit_event`）、`anchor_hash` 是那一行的 `hash`。链头不删。保留状态（`GET /api/v1/data-retention/status` 的 `audit`）报行数与估算大小。

## 哈希链

`hash = SHA-256(prev_hash ‖ enc(行))`。第一行的 `prev_hash` 是 32 个零字节，之后每行的 `prev_hash` 是上一行的 `hash`；修剪之后剩下的第一行接在最新锚点的 `anchor_hash` 上。整台安装只有一条链。

规范编码第 1 版 `enc`，依次：

1. 一个版本字节：该行的 `hash_version`（1）；
2. `id`、`at`、`tenant_id`：各 8 字节大端补码；
3. `actor_kind`：文本；
4. `actor_user_id`：存在字节，有值时再跟 8 字节大端；
5. `actor_name`：文本；
6. `on_behalf_of`：可空文本；
7. `action`：文本；
8. `object_kind`、`object_id`、`object_name`：可空文本；
9. `result`：文本；
10. `code`、`request_id`、`client_addr`、`peer_addr`、`credential_ref`：可空文本；
11. `anchor_hash`：存在字节，有值时再跟 32 个原始字节。

文本是 4 字节大端长度加库里存的 UTF-8 字节（不做规范化；写入前不合法的字节序列与 C0 控制字符（含 NUL）替换为 U+FFFD，所以库里与导出里的文本总是合法的 UTF-8，副本库也不会在 NUL 处截断）；可空的列前加一个存在字节（0 为 NULL，1 为有值），所以空串与 NULL 编码不同。第 1 版一经发布不再改；加列时升版本，同时提高核心标记 `audit` 的版本。

链发现的是不重算链的改动：改动、删除或调换中间的一行，从那一行起对不上。它发现不了删掉最新的几行、整段重算，以及删掉最旧的若干行再伪造锚点；这些要靠存在库外的链头（校验打印的链头、导出，或扩展的签名与外送）与副本。

## 导出格式

`GET /api/v1/audit-events/export` 回 NDJSON，每行一个 JSON 对象。平台管理员的导出按 `id` 升序，是一段连续的 `id`，每行的键：

`id`、`hash_version`、`prev_hash`、`hash`（十六进制）、`at_ms`（库里存的 `at`）、`tenant_id`、`actor_kind`、`actor_user_id`、`actor_name`、`on_behalf_of`、`action`、`object_kind`、`object_id`、`object_name`、`result`、`code`、`request_id`、`client_addr`、`peer_addr`、`credential_ref`、`anchor_hash`（十六进制）；NULL 写成 `null`。

导出先回状态再逐页流出行，所以是否到达终点写在 HTTP 尾部 `Gpuworks-Export-Complete`（`true`/`false`）：读失败，或保留期修剪删掉了导出还没读到的行时，导出提前结束而不留缺口，已导出的部分仍是一段连续、可以校验的 `id`，这次导出的 `audit.read` 事件记为 `failed`。

外部工具按上面的编码重算每行的 `hash`，并检查每行的 `prev_hash` 等于上一行的 `hash`，就能校验一段导出；前一段的 `to` 作后一段的 `from` 时，后一段第一行的 `prev_hash` 是前一段最后一行的 `hash`。租户管理员的导出只含本租户的行，形状同列表的每项，不带链的列，不能校验。
