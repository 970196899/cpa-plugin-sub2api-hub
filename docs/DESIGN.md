# CPA Sub2API Hub 插件设计

## 1. 目标与边界

本项目实现一个原生 CLIProxyAPI（CPA）插件，在不修改 CPA 源码的前提下提供 Sub2API 余额管理页面。

插件能力包括：

- 用户打开插件页面后输入当前入口的管理密钥：CPA 自带 Manager 使用 CPA Management Key，CPA Manager Plus 使用其 Admin Key。
- 页面通过 CPA 原生管理接口读取包含 Base URL 和 API Key 的静态 AI 供应商。
- 用户选择需要标记为 Sub2API 的供应商。
- 每个已选择供应商可配置独立代理，插件还提供全局代理。
- 支持单个刷新和批量并发刷新。
- 支持配置并发数、请求超时、自动刷新开关和自动刷新周期。
- 默认每 60 分钟自动刷新一次。
- 配置、加密凭据、完整探测响应、刷新批次和历史记录持久化保存。

纯插件无法向 CPA 现有首页仪表盘注入新的卡片。余额在插件自己的 Management Center 页面中展示，并通过插件受保护的 Management API 提供结构化数据。

## 2. 数据来源

### 2.1 CPA 供应商

浏览器页面使用用户输入的 Management Key 调用 CPA 原生管理接口。首版读取以下包含静态 API Key 的配置类型：

| 类型 | CPA Management API |
| --- | --- |
| OpenAI 兼容供应商 | `GET /v0/management/openai-compatibility` |
| Claude API Key | `GET /v0/management/claude-api-key` |
| Codex API Key | `GET /v0/management/codex-api-key` |
| Gemini API Key | `GET /v0/management/gemini-api-key` |
| Interactions API Key | `GET /v0/management/interactions-api-key` |
| xAI API Key | `GET /v0/management/xai-api-key` |
| Vertex 兼容 API Key | `GET /v0/management/vertex-api-key` |

只采集 Base URL、API Key、可显示名称和 CPA 返回的 `auth-index`。OAuth 认证文件不在首版范围内。同时前端会非阻塞并行请求 `GET /v8/management/config`，按「来源类型 + `auth_index`」（缺省时按「来源类型 + `base-url` + `api-key`」）匹配 `api-keys.*` 中的真实供应商分组名称；同组多有效 Key 追加 `#1` / `#2` 后缀，优先级为 `CPA 配置 name` → `prefix` → 默认序号。旧版 CPA 不提供 `/v8/management/config` 时静默降级不阻断；对已保存到插件数据库的旧名称，通过 `POST /sub2api-hub/providers/names` 幂等同步。

Management Key 默认只存在页面 JavaScript 内存中。用户勾选“记住 Management Key”时可选择 3 天、7 天、30 天、90 天或永不过期，默认 7 天；验证成功后，页面把 Key 和绝对到期时间以明文 JSON 写入当前 origin 的 LocalStorage，下次打开时先检查到期时间再自动验证。页面保持打开时也会在请求前检查，到期、鉴权失败、取消记住或执行“退出并忘记 Key”都会清除记录。旧版纯字符串记录不自动迁移，升级后要求用户重新登录并选择期限。该机制只控制浏览器本地保留时间，不改变 CPA/Manager Plus 密钥本身的有效期。Key 只作为 `Authorization` 请求头交给 CPA/Manager Plus 鉴权，不写入插件 SQLite、Cookie 或日志。CPA `8317` 与 Manager Plus `8337` 的 origin 不同，浏览器存储互不共享。

### 2.2 Sub2API 余额

余额查询使用：

```http
GET <provider-base-url>/v1/usage
Authorization: Bearer <provider-api-key>
Accept: application/json
```

如果 Base URL 已以 `/v1` 结尾，则只追加 `/usage`；否则追加 `/v1/usage`。保留部署在子路径下的 Base URL。只有该请求返回 HTTP 404 时，且同源签到站点配置了网页令牌，才请求 `/api/v1/auth/me` 作为网页余额兜底；网页余额使用实际金额语义，`-1` 也按金额展示，原有 `/v1/usage` 不限额哨兵保持不变。

插件把持久化的查询设置追加到 `/v1/usage`：`days`（1–90，默认 30）和 `timezone` 控制 `daily_usage`，`start_date` 和 `end_date` 控制 `model_stats`。上游的 `usage.today`、`usage.total`、余额、额度、限速和订阅数据不受这些参数影响；模型统计日期仍按 Sub2API 服务端时区解析。每条历史记录保存本次查询设置，避免设置变化后无法解释旧结果。

余额响应成功后，插件使用相同 API Key、代理和请求安全策略补充请求：

```http
GET <provider-base-url>/v1/sub2api/billing
Authorization: Bearer <provider-api-key>
Accept: application/json
```

该接口提供 Token 计费的组倍率、用户覆盖倍率、最终倍率、峰值窗口和峰值计费时区。计费信息不参与余额成功判定；旧版本、Simple Mode、未分组 Key、超时或其他 billing 失败只保存脱敏错误代码，`/v1/usage` 成功时本次探测仍计为成功。

解析以下响应模式：

- `quota_limited`：依次读取顶层 `remaining`、`balance` 或 `quota.remaining`；仅配置速率限制、没有余额字段的响应也是合法结果。
- `unrestricted` 钱包：读取 `remaining` 或 `balance`。
- `unrestricted` 订阅：读取 `remaining`；`-1` 表示未配置周期限额，而不是负余额。
- `remaining = 0` 是合法的余额耗尽状态，不能当成缺失值。
- 若没有可解析余额但响应声明了受支持模式，保存为“余额未知”，继续展示限速或订阅规则。
- 除用于摘要的字段外，把经过 JSON 压缩的完整响应保存在 `details_json`；页面结构化展示 `quota`、`rate_limits`、`subscription`、`usage`、`daily_usage` 和 `model_stats`，未知顶层字段也保留并展示。

响应体限制为 1 MiB；非 2xx、无效 JSON、无效字段和超限响应均作为本次探测失败记录。

## 3. 插件 ABI 与 HTTP 路由

插件使用 CPA 原生 ABI v1、RPC schema v2，并仅声明 `management_api` 能力。动态库导出：

- `cliproxy_plugin_init`
- `cliproxyPluginCall`
- `cliproxyPluginFree`
- `cliproxyPluginShutdown`

资源路由不经过 Management 鉴权，因此只用于返回登录壳页面：

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/v0/resource/plugins/<plugin-id>/open` | 嵌入式管理页面 |

所有数据接口声明为精确的 ManagementRoute，并由 CPA 原生中间件校验 Management Key：

路由使用插件 ID 作为一级路径，避开 CPA 内置的 `/plugins` 管理命名空间，因此既可由 CPA 自带 Manager 直接访问，也可由 CPA Manager Plus 按第三方插件路由代理。

| 方法 | 插件声明路径 | 用途 |
| --- | --- | --- |
| GET | `/sub2api-hub/state` | 设置、供应商、最新结果和活动批次 |
| PUT | `/sub2api-hub/settings` | 保存全局设置 |
| PUT | `/sub2api-hub/providers` | 新增、更新或移除已选择供应商 |
| POST | `/sub2api-hub/providers/names` | 幂等同步已保存供应商的真实显示名称 |
| POST | `/sub2api-hub/refresh` | 启动全部或指定供应商刷新 |
| GET | `/sub2api-hub/history` | 按供应商查询历史 |
| POST | `/sub2api-hub/cleanup` | 按条件清理历史探测记录 |

CPA 插件路由不支持 `:id` 或通配符，因此供应商 ID 和分页参数放在查询字符串或 JSON 请求体中。

## 4. 页面认证与交互

1. 打开资源页；若当前 origin 没有未过期的已记住 Key，则显示 Management Key 登录表单。
2. 页面使用 `Authorization: Bearer <management-key>` 请求插件 `state` 接口验证 Key，验证成功后才按用户选择的期限写入 LocalStorage。
3. 验证成功后并行读取 CPA 供应商接口，统一成候选供应商列表。
4. “供应商配置”标签中勾选供应商后立即提交完整选择集合，不再要求额外保存标记；取消勾选会先确认历史级联删除。
5. 供应商专属代理保留独立保存按钮；全局代理和专属代理使用明确的清除按钮。
6. “额度监控”标签只展示已选择供应商，支持单项或批量刷新，并显示完整探测信息和历史详情。
7. 页面轮询 `state` 显示刷新进度和自动刷新产生的新结果。

页面不会展示完整 API Key；候选列表仅显示末四位掩码。插件返回的数据中不包含解密后的 API Key 或带认证信息的代理 URL。

页面沿用当前 CPA Management Center 的紧凑表格、8px 按钮圆角和主题变量。首屏绘制前读取父页面根节点的 `data-theme`，并在运行期间监听该属性、`cli-proxy-theme` LocalStorage 项和系统色彩偏好；CPA 在 `white`、`dark` 或自动主题之间切换时，插件 iframe 同步更新，避免刷新页面后才生效。

页面语言优先读取父页面根节点的 `lang`，其次读取 CPA Manager Plus 的 `cli-proxy-language` LocalStorage 配置，再回退到浏览器语言；其他浏览器语言按 Manager Plus 的规则归入英语，缺失翻译回退到简体中文。支持 `zh-CN`、`zh-TW`、`en`、`ru`，并监听父页面 `lang` 与 LocalStorage 变化，使插件 iframe 随宿主切换语言。同源限制导致父页面不可读时，使用当前 origin 的同名配置或浏览器语言。

## 5. 持久化位置

插件声明字符串配置字段 `data-dir`。空值保持原有行为，定位自身动态库并使用其同级固定目录；插件不使用当前工作目录，也不使用 `os.Executable()`：

- Linux、macOS、FreeBSD：使用 `dladdr()` 定位本插件内的 C 辅助符号。
- Windows：使用 `GetModuleHandleExW(...FROM_ADDRESS...)` 获取 DLL 模块，再调用 `GetModuleFileNameW()`。

假设插件位于：

```text
/plugins/linux/amd64/sub2api-hub.so
```

则默认数据写入同级目录：

```text
/plugins/linux/amd64/cpa-plugin-sub2api-hub-data/
├── sub2api-hub.db
├── sub2api-hub.db-wal
├── sub2api-hub.db-shm
└── master.key
```

非空 `data-dir` 为绝对路径时直接使用，为相对路径时以动态库目录为基准解析。数据目录名称不包含插件版本号，升级动态库时不迁移位置。若运行在容器中，配置必须使用容器内路径，且插件父目录或自定义数据目录必须映射到宿主机卷，才能跨容器重建保留。

插件在 `plugin.register` 和 `plugin.reconfigure` 中读取宿主传入的标准 YAML。路径变化时先初始化目标目录，成功后切换应用实例并关闭旧实例。目标目录是独立数据集，插件不自动移动或删除旧目录；人工迁移必须在 CPA 停止后连同数据库、WAL/SHM 和 `master.key` 一起复制。

最终选择的数据目录必须可写。默认目录以只读方式挂载时，部署方可以配置并挂载其他可写路径。

如果无法定位动态库、创建目录、读取主密钥或打开数据库，插件初始化失败，不回退到不确定的工作目录。

## 6. 数据保护

- 首次启动生成 32 字节随机 `master.key`，在支持权限位的平台使用 `0600`。
- API Key 和可能含用户名密码的代理 URL 使用 AES-256-GCM 加密后写入 SQLite。
- 每种密文使用包含记录 ID 和字段名的 AAD，防止密文跨字段替换。
- API Key 指纹使用主密钥派生的 HMAC-SHA256，用于识别同一凭据，不保存明文哈希。
- 日志、错误响应、最新状态和历史记录不得包含 API Key、Management Key 或完整认证代理。
- HTTP 错误正文只保存经过长度限制和敏感字段清理后的摘要。

## 7. SQLite 模型

数据库启用 WAL、外键和 busy timeout。首版表结构：

### `settings`

单行配置：全局代理密文、并发数、超时秒数、自动刷新开关、刷新周期分钟数、usage 查询范围和更新时间。

默认值：

- 并发数：`4`
- 超时：`15` 秒
- 自动刷新：关闭
- 自动刷新周期：`60` 分钟
- 每日用量天数：`30`
- 模型统计开始/结束日期：空，使用 Sub2API 默认范围
- 每日用量时区：空，使用 Sub2API 服务端时区

### `providers`

保存插件生成的 UUID、CPA 来源类型、来源引用、显示名称、规范化 Base URL、API Key 密文及指纹、专属代理密文、创建和更新时间。

只保存用户已标记为 Sub2API 的供应商。取消标记会删除供应商及其最新结果；历史记录通过外键级联删除，避免遗留无法解释的凭据关联数据。

### `refresh_batches`

保存批次 UUID、触发类型（`manual` 或 `auto`）、开始和结束时间、总数、成功数、失败数及状态。

### `balance_history`

每次供应商探测保存一条记录：批次、供应商、时间、是否成功、响应模式、有效状态、套餐名、余额、余额是否无限、币种、状态、用量摘要、完整 usage 响应 JSON、查询范围、类型化 billing 信息及脱敏错误。schema v2 新增 `details_json`；schema v3 新增 usage 查询设置、billing 数据及 billing 错误。打开旧数据库时原位补列，旧记录继续可读但无法补回当时未保存的信息。

最新余额由每个供应商最近一条历史记录查询得到，避免维护重复状态表。

## 8. 代理与 HTTP 客户端

代理选择优先级固定为：

```text
供应商专属代理 > 插件全局代理 > 直连
```

空值表示继续查找下一层。支持 `http`、`https`、`socks5` 和 `socks5h` URL；拒绝缺失 scheme/host 或不支持的 scheme。不会读取 `HTTP_PROXY`、`HTTPS_PROXY` 或 CPA 全局代理，因为用户已明确要求由插件页面单独配置。

每次刷新使用本轮设置快照创建隔离的 HTTP Client。禁止自动携带系统 Cookie；重定向最多 5 次，跨主机重定向时不转发 Authorization。

## 9. 刷新状态机

同一时刻最多存在一个刷新批次：

```text
idle -> running -> completed
                -> completed_with_errors
```

- 手动批量刷新和自动刷新共用同一批次锁，防止重叠。
- 批次对不同供应商并发，工作协程数量为配置的并发数。
- 每个请求使用独立超时上下文；一个供应商失败不取消其他供应商。
- `POST refresh` 创建后台批次并立即返回 `202` 和批次 ID。
- 页面通过 `GET state` 轮询活动批次。
- 自动刷新采用“上一轮结束后等待配置周期”的固定延迟策略，避免慢批次逐渐重叠。
- 修改自动刷新设置后唤醒调度器并重新计算下一次执行时间。
- 插件 shutdown 时取消调度器和活动请求，等待有限时间后关闭数据库。

### 每日签到

SQLite schema v9 在 `checkin_sites` 中按站点源地址保存签到配置、登录令牌与刷新令牌（`refresh_token`）的独立 AES-256-GCM 密文/指纹、已识别协议和最近状态；`checkin_daily` 按生效时区的自然日保存计划、已消费标记及可空的自动触发时间（UTC/RFC3339 秒精度）。自动认领在同一事务写入消费标记和触发时间，旧日记录升级后保留空时间。旧表按列增量补齐；接口只返回配置布尔值与掩码。任一令牌存在即可成为签到候选。最后一个关联供应商移出时，一并清除对应的令牌和签到记录。`checkin_logs` 按写入顺序保留全局最近 500 条；旧日消费记录缺少精确触发时间时，仅可用留存的生效时区同日自动日志补时间，不能改变已消费状态。

管理页面通过 `PUT /sub2api-hub/checkin/site` 自动保存站点开关与双令牌；密码框粘贴、回车、失焦时提交并清空明文，失败仅恢复最新未被替换的草稿。独立清除按钮显式提交空值，空输入不清除。保存全局串行，`POST /sub2api-hub/checkin/run` 启动前冲刷未提交草稿和在途请求，失败则阻止启动。页面不再展示协议下拉与站点保存按钮，后端 `protocol_mode` 兼容保留。`GET /sub2api-hub/checkin/logs` 筛选记录，`GET /sub2api-hub/state` 返回脱敏状态，`PUT /sub2api-hub/settings` 保存全局签到开关、每日时间区间与时区。两个接口均返回后端生效时区判定的今日自动触发布尔状态及可用的今日、历史触发时间；顶部状态沿用现有轮询，以四语展示已触发及时间、已触发但时间未知、未触发但有历史、未触发且暂无记录四态，关闭开关仍显示。

续期仅在签到或同源网页余额兜底的登录令牌为空、或请求 HTTP 401 且已配刷新令牌时触发，单次至多一次；同一站点的在途刷新合并，后台轮换不得覆盖已提交的手工编辑或清除，余额用途不改变签到状态。刷新接口禁止重定向，沿用站点代理与请求超时；新双令牌在原请求重试前独立原子提交，后续失败、取消或日志写入失败不回滚。刷新 HTTP 400/401 判 token_expired，5xx/超时/网络故障判 failed 且保留原凭证。续期持久化绕过应用手工更新门禁，其余手工更新、单站、批量和定时启动保持同一活动互斥。无后台预刷新、密码登录或验证码逻辑。

定时器默认关闭，开启后每天从生效时区的时间区间（默认 `08:00`～`11:00`）中统一随机选取一个分钟发起巡检；自然日计划持久化，重启不重抽。自动认领成功即消耗当日轮次，失败或关闭开关不撤销；手动签到独立，不写入自动触发状态。五种签到协议（星驰、青象、Chat、ZZ、OpenMinds）共用站点代理和请求超时设置；OpenMinds 领取成功后照常刷新关联余额，已领、暂停和余额已满不刷新。签到成功后将关联供应商提交给余额刷新队列，当前余额批次结束后继续执行。插件关闭时取消活动请求、调度及等待中的续刷。

## 10. 测试与发布

单元测试至少覆盖：

- Sub2API 三种模式、`0`、`-1`、仅速率限制、缺失余额、完整响应保留、无效 JSON 和超限响应。
- Base URL 到 `/v1/usage` 和 `/v1/sub2api/billing` 的拼接、usage 参数编码及 billing 降级行为。
- 代理优先级和代理 URL 校验。
- AES-GCM 加解密、AAD 隔离和密钥文件权限。
- SQLite 初始化、v1 到 v2 迁移、设置持久化、供应商 CRUD、批次与完整历史。
- 并发上限、单供应商失败隔离、重复批次拒绝和自动刷新调度。
- ABI 注册元数据、精确路由、资源页面登录要求和响应 Base64 编码。
- 发布 zip 根目录只包含一个平台动态库，并生成 SHA-256 文件。

本地及 GitHub Actions 执行 `go test ./...` 和 `go vet ./...`。参考 `cpa-plugin-usage-keeper` 使用 `-buildmode=c-shared`，构建并打包：

- Linux：amd64、arm64
- macOS：amd64、arm64
- Windows：amd64、arm64
- FreeBSD：amd64

推送版本标签 `v*` 时自动创建 GitHub Release，上传各平台 zip 和统一 `checksums.txt`。

## 11. 完成标准

- 无需修改 CPA 源码即可安装和加载插件。
- 未输入正确 Management Key 时无法读取供应商或插件业务数据。
- 供应商勾选立即持久化；可单个/批量刷新并显示完整额度、用量和历史详情。
- 可选按 3 天、7 天、30 天、90 天或永不过期记住 Management Key，同一浏览器和 origin 再次打开时自动登录。
- 专属代理优先于全局代理，配置重启后仍存在。
- 自动刷新默认周期为 60 分钟，开启后跨页面关闭继续运行。
- 页面可跟随 CPA Manager Plus 在简体中文、繁体中文、英语和俄语之间切换。
- 插件数据默认写入动态库同级固定目录，也可通过 `data-dir` 切换到明确的自定义目录。
- 所有测试、静态检查和受支持平台构建通过。
