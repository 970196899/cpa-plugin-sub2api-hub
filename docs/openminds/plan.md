# OpenMinds 签到与网页余额兜底实施方案

> **执行要求：** 方案审查 PASS 后，主视口用 `superpowers:executing-plans` 内联实施。先 `TaskCreate` 登记全部 Task，再逐项标记 `in_progress`、红绿确证、`completed`。局部红绿及局部回归由 `tester` 执行；全量由主视口执行。Task 内不提交。

**Goal:** 增加第 5 套签到协议 OpenMinds，仅在同源 `/v1/usage` 报 HTTP 404 时使用已有网页凭证查询实际余额。

**Architecture:** OpenMinds 专用状态与领取判定复用现有发现、续期和余额跟进。签到续期与余额兜底共用按站点合并的在途刷新，由 SQLite 按双密文版本条件提交。网页余额以现有快照 `mode` 区分来源，沿用历史、状态、站点聚合和渲染链。

**Tech Stack:** Go 1.26、`net/http` / `httptest`、SQLite (`modernc.org/sqlite`)、AES-256-GCM、内嵌 HTML/JS、Node.js `node:test`。

**Spec:** `docs/spec-checkin-openminds-protocol.md`；施工前完整读取。行号以 `main @ 4ded56c` 为定位基线。

## Global Constraints

- `auto` 未记忆时固定 `xingchi → qingxiang → chat → zz → openminds`；保留已有记忆优先与后端手动模式，不恢复协议下拉框，不改其余 4 套协议。
- OpenMinds `available < 0.01` 跳过，`0.01` 不跳过；仅有限 JSON 数值，金额单位 `USD`。签到成功跟进余额，已领不跟进。
- API Key `/v1/usage` 仍优先；只有 HTTP `404` 且有同源站点网页凭证才尝试 `/api/v1/auth/me`。每站每次余额查询至多触发 `1` 次网页令牌刷新；分 scheme、host、有效端口；不把认证转向非同源。
- 不改正常 `/v1/usage`、billing、额度/用量与无限额；随机区间调度、独立自然日去重、SQLite 表结构、AES-256-GCM、500 条日志不变。不增配置、依赖、验证码、脚本，不发版。
- 沿用当前 `main` 与工作目录。新增实证测试仅用回环 `httptest`、`t.TempDir()` 的真实 SQLite 与本地 fixture；每个 gate、请求、goroutine 等待均有截止，先释放 gate 再关 server/app；不访问实站、不读实际配置凭据、不用 `Sleep` 证明并发顺序。无新的生产超时或配置封顶。

## Review Focus

- 仅有刷新令牌时，手工提交清空原本为空的访问令牌：仍使旧轮换失效，不能复活已清凭证（Task 2、3）。
- 在途刷新失败或应用关闭：等待方不重放同一批的旧令牌；取消解除等待，不丢弃已收成功响应的条件提交（Task 2、3）。
- 正常 usage 重定向到其他源且最终 404，或网页端点重定向到其他源：不升级为网页鉴权，不把网页凭证发给目标（Task 1、3）。
- JSON 对象内含数值溢出字段：只否定无效字段，不能把有效布尔状态或无需奖励的领取误判为非 JSON（Task 1、3）。
- 历史读回 `-1` 与站点代表项重选：网页 `-1` 仍为 `-1 USD`，正常 usage `-1` 仍不限额（Task 3、4）。

## 文件与工序

| Task | 文件（基线定位） | 职责 |
|---|---|---|
| 1 | `models.go:23`；`checkin.go:47,123,137,454,519,569,673`；`checkin_test.go:342,805`、`refresh_test.go:1532`、`plugin_test.go:790` | 手动模式校验、识别/领取、严格 JSON 与同源客户端；真实管理入口、结果和跟进 |
| 2 | `models.go:225`；`checkin.go:24,174,473`；`store.go:1342,1429,1551`；`refresh.go:127,164`；原模块 `*_test.go` | 共有续期、SQLite 版本判断、关闭和手工写入 |
| 3 | `sub2api.go:24,54,134,167,343,502`；`refresh.go:127,344`；`sub2api_test.go:344`、`refresh_test.go:388` | 404 接线、代理/请求/解析、并发与持久化验证 |
| 4 | `web/index.html:573,906,1239,1572,1778,2992,3668,4602,4735,4881,4987,5070,5127`；`web/checkin.test.mjs:12,590`、`web/provider_names.test.mjs:917,1778`；`README.md:12,31`、`README_CN.md:12,31`、`docs/DESIGN.md:40,228` | 四语、实际渲染、行为说明 |

下述 Go 命令在 AlmaLinux-8/Go 1.26.2、`CGO_ENABLED=1` 环境执行，无需修改持久 PATH。将 `HUB_GO_BIN` 和 `HUB_GO_CACHE` 分别设为当次已备好的 WSL 工具链 `go/bin` 目录和测试缓存绝对路径；在 Windows Git Bash 仓库根目录执行以下命令，确认输出 `go version go1.26.2 linux/amd64` 后，将 `version` 替换为各步骤的 `test …` 或 `vet …` 参数。此发行版默认 PATH 未配置 Go，不要误用 Go 1.26.0 缓存。

```bash
MSYS_NO_PATHCONV=1 wsl.exe -d AlmaLinux-8 --cd /mnt/d/cliproxyapi/cpa-plugin-sub2api-balance-main --exec /usr/bin/env "PATH=$HUB_GO_BIN:/usr/bin:/bin" CGO_ENABLED=1 GOTOOLCHAIN=local "GOCACHE=$HUB_GO_CACHE" go version
```

Node 命令直接从 Windows 仓库根目录执行（已确认 Node v24.22.1）。若基线红灯来自预期外错误，先诊断，不将构建环境错误记为红灯。

### Task 1：OpenMinds 签到协议与跟进

**Interfaces:** `checkinProtocolOpenMinds = "openminds"`；`parseNumberJSONObject(body []byte) (map[string]any, bool)`、`finiteJSONNumber(value any) (float64, bool)`、`originOnlyWebClient(client *http.Client, origin string) *http.Client` 供 Task 3 使用。`CheckinResult` 不增字段，结构化 `Message` 为 `openminds_claim_paused` 或 `openminds_balance_full`，供 Task 4 翻译。

- [ ] **1. 写失败测试。** `checkin_test.go`：`TestCheckinOpenMindsDetection` 断言 4 个老探测 404 后 GET→POST、记忆直接 GET、后端手动只请求 OpenMinds；记忆收到 404/2xx HTML/异构对象（含 `{"claimed_amount":1}`、`{"available":"0.001"}`、`{"enabled":"true"}`、`{"available":1e309}`）时，继而成功识别老协议，或全失配时 `DetectedProtocol==""`；手动无后续探测、404 为 `unsupported`、不可识别 2xx 为 `failed`；HTTP 500 不发 POST，原错误脱敏。`TestCheckinOpenMindsStatusAndClaim` 逐格记录 HTTP 路径/方法和结果：`enabled:false` 压过已领与余额满；`claimed_today:true` 压过余额满，有限 `claimed_amount`（覆盖 `0`、`-1`）为 USD，字符串/溢出奖励空；仅 `available` 为 `-1` / `0.009` 时已领不上送 POST，`0.01` / `0.010` 正常 POST；同对象内有有效布尔加溢出字段仍继续。POST 表断言最终 `401` 压过已领文案、`409` 空/HTML/失败对象仍已领、`200 {"error":"already claimed"}` 与明确已领纯文案优先、非 2xx/非对象/`success:false` 或 `ok:false` 或错误 `code`/非空 `error` 失败；`{}`、正/零 `amount`、无/字符串/溢出 `amount` 成功但不为无效奖励造值，`reward` 不能替代 `amount`；测试可回显假令牌/代理口令，结果不得含明文。`TestCheckinOpenMindsRefreshAndRedirect` 断言 GET 或 POST 401 各自只做 1 次真实刷新并只重试原请求；非同源重定向的目标无请求。`refresh_test.go`：`TestCheckinOpenMindsFollowup` 用真实执行器、真实 SQLite 及已有 `testProber`，断言正/零/缺 `amount` 均在批次完工后触发关联供应商探测，日志与站点状态保持 `success`；HTTP 409、已领文案/状态、暂停、余额已满均不排入余额批次。`plugin_test.go:790` 同类校验旁新增 `TestManagementCheckinOpenMindsManualProtocol`：用真实默认应用、临时 SQLite 和回环服务，实际管理 `PUT /checkin/site` 提交 `protocol_mode:"openminds"` 并断言 200、响应 `site.protocol_mode=="openminds"`；再 `GET /state` 并读 SQLite `checkin_sites.protocol_mode`，均为 `openminds`；实际 `POST /checkin/run` 断言 202，有界等结果，签到端点调用严格为 `GET /claim/api/status`、`POST /claim/api/daily`，无旧协议探测。沿用已有余额测试 prober 隔离跟进；不删未知协议返回 400 和旧协议通过的用例。
- [ ] **2. 验证红灯。** `go test . -count=1 -timeout=60s -run '^Test(CheckinOpenMinds.*|ManagementCheckinOpenMindsManualProtocol)$'`，预期真实管理 PUT 返回 400 而非 200，且候选缺 `/claim/api/status` 或结果/跟进不符。
- [ ] **3. 最小实现。** 注册 `/claim/api/status`、`/claim/api/daily` 并追加顺序；沿用 `buildCheckinCandidates` 与 `isConcreteCheckinProtocol`，后者也负责 `refresh.go:763` 的结果协议筛选。单独把 `checkinProtocolOpenMinds` 加入 `checkin.go:123` 的 `isValidCheckinProtocolMode`，使 `refresh.go:632` 应用校验与 `store.go:1434` 持久化校验都放行；只加协议注册不够。未知模式和旧协议校验不变。在 `Execute` 探测中把 OpenMinds 状态分支放在旧的 GET `409`/通用已领识别前：续期后的 `401` 仍过期；`404` 及 2xx 非对象/无有效识别字段清对应旧记忆再探测，手动 `404` 不支持、其余结构失配失败；其他非 2xx 是请求失败，不当成协议缺失。按 `enabled == false`、`claimed_today == true`、`available < 0.01` 短路；识别字段只收真实 `bool`、有限数值，复用 `unwrapCheckinObjects` 顶层优先、只读一个 `data` 层。OpenMinds 不走旧状态/结果字段猜测。新 JSON helper 用 `UseNumber` 且只接受一个完整对象；取数用 `json.Number.Float64` + 有限性检查，不收数字字符串；不改变老 `parseJSONObject`。OpenMinds POST 按 `401 → 409/已领文案 → 非 2xx/非对象/业务失败/非空 error → success` 分类；401/409 有头即判，不被体读取错误抢先。文案复用已有字段和 `containsAlreadyClaimedText`，兼容 JSON 字符串及非 HTML 纯文本，不扫描 HTML 或异构对象所有内容；失败语义沿用 `success`/`ok`/`code` 约定，确保新 `json.Number` 与非空 `error` 字符串、对象、数组及非零/true 值被识别，null/空/false/0 不触发。奖励仅取 `claimed_amount` 或 `amount`，有数字即指针（含 0），否则 nil；远端提示仅从允许的文本字段脱敏，不把生响应或网络错误写入结果。新网页请求客户端在现有代理/超时上对不同规范化 origin 的重定向返回 `http.ErrUseLastResponse`；同源沿用原策略，旧四协议请求不改，刷新接口维持禁止所有重定向。`refresh.go:793` 已只对 `success` 排队，不改。
- [ ] **4. 验证绿灯。** 重跑步骤 2（含 `TestManagementCheckinOpenMindsManualProtocol`），再执行 `go test . -count=1 -timeout=90s -run '^Test(Checkin(Auto|Manual|OldProtocols|ZZ|Refresh|SuccessTriggersFollowup)|ManagementCheckinLifecycleAndValidation$)'`，两条均 exit 0。

### Task 2：按站点合并续期，按双密文条件提交

**Interfaces:** 内部 `webCredentials{siteID, origin, token, refreshToken string; tokenCipher, refreshCipher []byte}`；`webRefreshUse` 枚举 `webRefreshCheckin`、`webRefreshBalance`；`newWebCredentialCoordinator(storage *store) *webCredentialCoordinator`；`(*store).webCredentialsByOrigin(ctx context.Context, origin string) (webCredentials, bool, error)`、`(*store).persistCheckinTokens(ctx context.Context, before webCredentials, token, refreshToken string, use webRefreshUse) (bool, error)`；`(*webCredentialCoordinator).refresh(ctx context.Context, client *http.Client, before webCredentials, use webRefreshUse) (webCredentials, error)`。`bool=false, err=nil` 表示站点无记录或条件未命中，按各自接口区分；错误复用 `*checkinRefreshFailure`（仅安全文本/是否过期）。`sub2APICheckinExecutor` 改注入 `credentials *webCredentialCoordinator`；Task 3 将同一实例注入默认余额 prober。

- [ ] **1. 写失败测试。** `store_test.go` 在 `TestStoreCheckinRefreshRotationAtomic` 保留触发器回滚、重开库及指纹/无明文等断言；加 `TestStoreCheckinCredentialRotationCAS` 覆盖同明文重新编辑（新 nonce）、访问/刷新分别换值或清除、仅有刷新时显式清空原本为空的访问令牌、非凭证字段写入：旧快照的 UPDATE 逐一断言 `false` 或只在非凭证编辑时为 `true`；重读/重开验证手工值、两种指纹。另预置 `detected_protocol`、`last_status=token_expired`、提示/奖励/时间、`last_scheduled_slot`、当日计划/消耗标记及日志，余额用途 CAS 成功除令牌、指纹与更新时间均不变；签到用途保留清除旧 `token_expired` 的行为。`refresh_test.go` 加 `TestCheckinCredentialRotationInFlight`：由真实默认执行器在回环 HTTP 刷新 gate 挂起，以直接 store 更新制造底层并发（实际 PUT 409 的既有测试保留），先落手工编辑/清除再放行，断言没有用未提交的返回令牌重试及没有写回已清凭证。`TestCheckinCredentialRotationClose` 在刷新请求 gate 后取消 app，断言请求 context 取消、`close()` 释放 worker、未得到成功响应不写回。用受控 HTTP/提交测试保留成功响应后即使已取消也先提交、失败保留原密文的断言。`TestCheckinCredentialRotationWaiters` 直接调用真实 SQLite 协调器与回环 HTTP；第二次调用以有界的测试 context `Done()` 观察已进入 flight 等待后才放行首个响应，覆盖失败同轮不重放、下一独立调用可重试，以及等待方取消不取消发起方；把原 `persistTokens` 内部单测注入桥迁到真实临时 store / 既有触发器，不删原断言。
- [ ] **2. 验证红灯。** `go test . -count=1 -timeout=60s -run '^Test(StoreCheckinCredentialRotationCAS|CheckinCredentialRotation(InFlight|Close|Waiters))$'`；预期旧轮换覆盖手工值/无对应条件提交接口，或余额用途错误清状态。
- [ ] **3. 最小实现。** `webCredentialsByOrigin` 用 `origin = ?` 查唯一站点，只读取 ID、origin、两密文并按既有 `siteAAD` 解密，不依赖 `enabled`/`last_status`。每次实际刷新前必须在共有协调器重新读取当前版本：按 `origin` 的 map 存在途 `done` 和结果；map mutex 仅登记/发布/删除，不跨 SQL、网络或等待。每站一位发起方可发 HTTP；等待方 `select` 等 `done` 或取消，完成后重读 SQLite，复用同站已提交的新访问令牌（须非空且访问密文相对本次已尝试版本改变），不从内存取未提交令牌。发起方进入后也先重读：发现凭证版本不同，复用已提交且变更的访问令牌，否则安全停止本次续期；不可拿旧 refresh 或借清除竞态再刷新。相同版本且有 refresh 才允许发 POST；失败保留原值，并发等待同一失败时返回脱敏的失败/过期，不并发或立即重放。下一次独立请求可重试。成功后以 `context.WithoutCancel(ctx)` 做已有独立 SQLite 提交（仅 DB、无网络）；单条 UPDATE `WHERE id=? AND origin=? AND token_cipher IS ? AND refresh_token_cipher IS ?`，空值用 `nullableBytes`，判 `RowsAffected==1`，不拿指纹/更新时间当版本。没有跨网络的 SQLite 事务或 `application.mu`；结束总是发布并清理 flight。同源未提交的轮换不得使用；CAS 落空时重读，只能复用已提交且改变的非空访问令牌，其他返回脱敏“凭证已变更”或“已过期”。成功提交后也重读已提交版本，取消不触发后续网络请求。`store.go:1486` 对显式 `token:""` 的空→空且保存着 refresh 的情况，在同一手工事务重加密保留的 refresh（AAD、明文、指纹不变），避免出现成功清除却没变化的版本。其余手工成功修改/清除本来就会改变至少一份相关密文；未指定令牌的设置不改版本。两用途共用一个 CAS，只有实际签到发起方可沿用原 CASE 清 `token_expired`/提示；余额用途只写令牌、指纹、更新时间。默认 `Execute` 在首次网页请求前用同源最新凭证替代批次快照并验证站点 ID，在缺访问或 401 时合并续期，保留一次限制和脱敏；纯协议测试可以用无续期执行器，但不留下未走协调器的生产刷新入口。`refresh.go:640` 及 `plugin.go:339` 活动签到期间 PUT 409 不变；余额活动不拦手工 PUT。应用关闭仍取消批次、等待 worker 后关闭 DB。
- [ ] **4. 验证绿灯。** 重跑步骤 2，再执行 `go test . -count=1 -timeout=90s -run '^Test(Checkin(Refresh|RotationIntegration|ProxyPriorityAndConcurrencyConflict|OpenMinds)|StoreCheckinRefresh|ManagementCheckinRefreshToken)'`，均 exit 0；原取消、重启、网关 409、失败触发器测试不删。

### Task 3：404 网页余额兜底与全链并发实证

**Interfaces:** 在 `sub2APIProber` 加同一 `credentials *webCredentialCoordinator`，无注入的零值只走旧路线；`const balanceModeWeb = "web_balance"`，`parseWebBalance(body []byte) (float64, error)`，`(*webCredentialCoordinator).refresh` 采用 `webRefreshBalance`。复用 `BalanceSnapshot.Mode`，无 schema 或公开字段变更。内部 `requestWithRetries` 的返回值增加最终请求 URL（或最终规范化 origin），只给现有 usage/billing 调用者，billing 忽略此值；不改发送、重试或解析。

- [ ] **1. 写失败测试。** `sub2api_test.go`：`TestProbeWebBalancePayload` 以本地 fixture 验证顶层和 `data.balance`、有无 `code`、正/`0`/`-1`/`-2.5`/可表示大数，以及非法字符串、null、NaN/Inf/溢出、非对象、非零或非数字 `code`、尾随第二对象。`refresh_test.go`：`TestBalanceWebFallbackFlow` 起真实默认 app，用回环 usage 校验 API Key、路径和原 query；覆盖 404 无同站凭证、scheme/端口不匹配、正常 401/500、有效 usage（断言保留 billing/usage/query 及不限额）、billing 自己 404 不触发、直接网页成功（签到未启用也可）、仅 refresh 和 auth/me 401 续期各只刷新 1 次且重试前 SQLite 已提交、新访问再 401 不二刷。`TestBalanceWebFallbackRedirectAndProxy` 用回环假代理报告收到的 host/path/Authorization/Proxy-Authorization，不转发外网：供应商专属优先全局（含同站另一供应商配置不得串用）；直连、全局回落；网页请求不携 API Key，跨源 usage 最终 404 和 auth/me 跨端口/跨 scheme 重定向均不使用对端凭证。断开/超时/403/刷新 400/401、超大体、JSON 失败断言错误明确且 state/history 无假令牌、代理口令及响应个人字段。`TestBalanceWebFallbackCoordinates` 用 barrier 放行初始 401：同源两 Key 与签到（余额领先和签到领先）、刷新响应不一定发新 refresh、甚至返回相同访问明文但新密文；均只有 1 次实际 POST，等待方重读提交后的版本，另一个 origin 在第一站 refresh 挂起时先完成。并发失败时本轮等待方不重放，独立后续请求可再次尝试。`TestBalanceWebFallbackConcurrentManualWrite` 在余额-only 刷新 gate 内通过 `handleManagement` 真实 PUT 分别替换/清除 access、refresh、两者及仅 refresh 下显式清 access；要求 PUT 在释放 HTTP 前 200，旧轮换结果不得用于后续请求或覆盖新值，清除后不第二次发送旧 refresh，重开 SQL 仍一致；前后签到状态/日志/日去重不受余额轮换影响。`TestBalanceWebFallbackStoredAmount` 断言 `latestSnapshot`、`providerViews/state`、`history` 及重开库后保留 `mode=="web_balance"`、`Success=true`、`Unit="USD"`、`Unlimited=false`、`Remaining` 指针分别为 `0/-1/-2.5`；旧 usage `-1` 的 `Unlimited=true` 同时成立。
- [ ] **2. 验证红灯。** `go test . -count=1 -timeout=90s -run '^(TestProbeWebBalancePayload|TestBalanceWebFallback.*)$'`，预期原行为返回 usage 404、无网页快照/调用，并发 gate 未到时在有界等待内失败。
- [ ] **3. 最小实现。** `newApplicationWithDeps` 只为默认 prober/exec 共享同一协调器，保留测试依赖注入。`ProbeWithProgress` 在 usage 请求完成且 HTTP 404 时、通用非 2xx 返回之前，使用 `normalizeSiteOrigin(provider.BaseURL)`（与 `store.go:1135,835` 分组一致）校验最终响应同源，不能使用重定向目标的数据找站点。拒绝无效源及 userinfo；路径不参与匹配，默认端口按现有规范归一，不改旧站点身份。无凭证仍是原 `upstream returned HTTP 404`；有凭证用原余额客户端（专属代理 > 全局 > 直连、原超时）的同源副本请求 `GET <origin>/api/v1/auth/me`，禁止将 bearer 交给其他源；仅未配访问令牌或首个 401 调共有续期，无 refresh 则安全报过期，成功或复用最新凭证后只请求/重试一次（不沿用 usage 的 API Key 重试循环）。初次 401 已无可用令牌、请求超时/取消、非 2xx 及解析错误分别返回固定安全文案，错误不含 HTTP body、URL、代理认证或原始 `err`。解析严格 JSON 对象，若有顶层 `code` 必须是真正的 JSON 零（不是字符串/null/布尔或舍入成零的极小非零值）；取顶层有效 `balance`，否则尝试 `data.balance`，仅收有限 JSON 数值。构造 `Mode=balanceModeWeb`、`Success=true`、`Remaining=&balance`、`Unlimited=false`、`Unit="USD"`，保留 provider/observed 信息；不调 billing，不保存 auth/me 原响应或合成额度/用量/查询范围。`store.go:867,951,963,1047` 已按原值保存和读取 `mode`、`remaining`、`unlimited`，无需改动；默认普通 `/v1/usage` 的 billing 与快照保持原样。
- [ ] **4. 验证绿灯。** 重跑步骤 2，再跑 `go test . -count=1 -timeout=90s -run '^Test(Probe|ParseUsage|CheckinRotationIntegration|Store.*Snapshot)'`，均 exit 0。并发用例再跑 `go test . -count=10 -timeout=120s -run '^TestBalanceWebFallback(Coordinates|ConcurrentManualWrite)$'`，exit 0，不依赖固定调度顺序。

### Task 4：前端真实渲染、四语与说明

**Interfaces:** `mode === 'web_balance'` 仅用于网页金额；后端 `openminds_claim_paused` / `openminds_balance_full`。实际 `checkinProtocolLabel(protocol, translate = t)`、`checkinMessageKey(message)`、`formatCheckinDetail(message,error,translate)` 在现有 VM helper 测试中调用，不在测试重写。`formatAmount(value, unit = 'USD', allowUnlimited = true)` 默认保持原语义。

- [ ] **1. 写失败测试。** `web/checkin.test.mjs` 增加 `OpenMinds protocol labels and claim messages`：运行页面实际 helper 及翻译表，核对四语 OpenMinds 协议标签、暂停/余额已满提示、`failed` 与 `already_checked_in` 展示类别；新旧未知消息透传，页面无协议下拉框；OpenMinds `-1` 奖励为 `-1 USD`、`0` 为 `0 USD`。`web/provider_names.test.mjs` 增加 `web balance renders signed amounts in monitor and history`：VM 加载实际 `siteBalanceSummary`、`formatAmount`、`balanceView`、`snapshotDetailsHTML`、`historyPanelHTML`（最小浏览器依赖 fixture）。同站失败快照先于可用网页快照仍选可用项；成员、站点摘要、当前/历史详情与历史列表均按金额显示 `0/-1/-2.5 USD`，`legacy` 或 `unrestricted` 的不限额仍保持；网页详情不冒出用量/倍率，不改成员取舍规则。
- [ ] **2. 验证红灯。** `node --test --test-name-pattern='OpenMinds protocol labels|web balance renders signed' ./web/checkin.test.mjs ./web/provider_names.test.mjs`，预期翻译/标签缺失、网页 `-1` 仍“不限额”或详情无实际金额。
- [ ] **3. 最小实现。** 仅当网页来源，`balanceView` 及 `snapshotDetailsHTML` 用 `snapshot.remaining` 和金额格式（关闭 `-1` 哨兵）；`siteBalanceSummary` 原本接受任一有限数值，保留代表项/时间选择不变（`web/index.html:2992`、`:4281`/`:4370`/`:5133` 共用 `balanceView`）。`modeLabel` 增本地化网页余额标签。签到卡片及日志沿用原渲染，增协议与两结构化消息键；OpenMinds 带数值的奖励同样关闭哨兵，旧协议奖励格式不变。四语表（简中/繁中/英语/俄语）分别为：协议 `OpenMinds 协议` / `OpenMinds 協定` / `OpenMinds protocol` / `Протокол OpenMinds`；暂停 `每日领取已暂停` / `每日領取已暫停` / `Daily claims are paused` / `Ежедневное получение приостановлено`；余额满 `余额已满，暂无需领取` / `餘額已滿，暫無需領取` / `Balance is full; no claim needed` / `Баланс заполнен, получение не требуется`；来源 `网页余额` / `網頁餘額` / `Web balance` / `Баланс веб-аккаунта`。只同步 `README.md`、`README_CN.md` 现有协议数量、「仅签到」续期段和 `/v1/usage` 功能行；`docs/DESIGN.md:40,228` 更新 404、网页金额语义、五协议与凭证并发/保状态；不顺带修无关旧调度说明。
- [ ] **4. 验证绿灯。** 重跑步骤 2，再跑 `node --test ./web/checkin.test.mjs ./web/provider_names.test.mjs`，均 exit 0，保留旧 ZZ、站点代表余额、用量、现有 UI 用例。

## 完工门禁

主视口在同一已验证 Linux 环境跑 `go test ./...`、`go test ./.github/scripts`、`go vet ./...`、`go vet ./.github/scripts`；在本地跑 `node --test ./web/checkin.test.mjs ./web/provider_names.test.mjs`、`git diff --check`。全部拿到新 exit 0，再携本工单实际 diff 与测试文件派最终 reviewer；所有问题整改后重跑、原审查员复核。全票 PASS 后只做一次本地提交，不发版、不推送。

`git check-ignore -v` 已证实仅 Spec 命中 `.gitignore:11` 的 `docs/spec-*.md`，且 `git ls-files --error-unmatch` 证实它未被追踪。为使 Plan 的引用可在提交中解析，结单时只对该规格执行 `git add -f -- docs/spec-checkin-openminds-protocol.md`，不对目录使用 `-f`；方案和本工单源码/测试/说明按明确路径普通 `git add -- …`。核对 `git diff --cached --name-only`、`git diff --cached --check` 后提交；共享文件若有外单片段只暂存本工单部分。旧 `docs/plan.md` 不覆盖、不暂存。
