# Spec：Sub2API Hub 新增 OpenMinds 签到协议与 404 网页令牌余额兜底

## 目标与实证
- 为 Sub2API Hub 每日签到新增第 5 套内置协议 `openminds`（适配 `https://openminds.one` 及同架构站点），并新增「`/v1/usage` 返回 HTTP 404 时使用同域名网页令牌兜底查询 `/api/v1/auth/me` 余额」能力。
- 实证（2026-12-06 192 线上状态与 `https://openminds.one` 公开接口取证）：192 上 OpenMinds 签到报 `unsupported`、余额报 `upstream returned HTTP 404`；实测 `/v1/usage` 与 `/v1/sub2api/billing` 返回 404，而 `/claim/api/status`、`/claim/api/daily` 及 Sub2API 标准接口 `/api/v1/auth/me` 均开放且复用网页 `Authorization: Bearer <token>` 鉴权（无令牌返回 401，无验证码）。

## 流程与兜底
- **OpenMinds 协议注册与状态查询**：新增协议标识 `openminds`，`auto` 模式下追加在既有 4 套（`xingchi`、`qingxiang`、`chat`、`zz`）末尾，不改老站点顺序；后端支持手动指定与已识别协议记忆，前端保持现有纯自动识别交互（不新增/恢复协议下拉框，仅补充已识别协议与日志标签及四语翻译）。状态检查发 `GET /claim/api/status`（复用 401 刷新令牌续期重试），响应须为 2xx JSON 对象且至少含 `enabled`（布尔）、`claimed_today`（布尔）或 `available`（有限 JSON 数值）之一；`auto` 模式下 404/非 JSON/结构不匹配清除旧记忆并继续探测，手动指定模式返回不支持或失败。
- **OpenMinds 状态分支（均不发 POST）**：按顺序判定——① 显式 `enabled == false` → `failed`（结构化提示「每日领取已暂停」）；② 显式 `claimed_today == true` → `already_checked_in`（含有限 JSON 数值 `claimed_amount` 时记录为奖励，单位 `USD`）；③ 显式有限 JSON 数值 `available < 0.01` → `already_checked_in`（结构化提示「余额已满，暂无需领取」，避免误报红灯）。
- **OpenMinds 领取执行与优先级**：通过状态检查后发 `POST /claim/api/daily`（复用 401 刷新续期与脱敏）。判定严格按序：① HTTP 401 → `token_expired`；② HTTP 409 或命中已领文案 → `already_checked_in`；③ 非 2xx、非 JSON 对象、或命中业务失败/非空 `error` → `failed`；④ 其余 2xx JSON → `success`（优先取有限 JSON 数值 `amount` 为奖励、单位 `USD`，`amount == 0` 记奖励 `0`，缺 `amount` 奖励置空；`success` 照常触发签到后余额刷新，`already_checked_in` 不触发）。
- **余额查询 404 网页令牌兜底**：查余额仍优先走原有 API Key `GET /v1/usage`。仅当 `/v1/usage` 返回 **HTTP 404** 时，按规范化 `site_origin` 查找同域名签到站点的网页 `token` / `refresh_token`：均未配置则保持原 404；已配置则按代理配置发 `GET <origin>/api/v1/auth/me`（无访问令牌或 HTTP 401 时用 `refresh_token` 走 `/api/v1/auth/refresh` 刷新并持久化新令牌后重试一次）。**站点级并发与写入不变量**：同域名余额兜底、签到续期与手工凭证编辑/清除纳入同一站点级协调或条件提交，确保不并发重放同一 `refresh_token`、等待方续读最新凭证、**后台轮换绝不覆盖已成功提交的手工凭证修改或清除**；余额兜底续期仅更新加密令牌，隔离签到状态清除副作用，不篡改签到站点状态与日去重。
- **网页余额展示语义**：解析 2xx JSON 中有限 JSON 数值 `balance`（支持顶层或 `data.balance`，若存在 `code` 须为 `0`），直接构造网页余额快照（`Success=true`、`Unlimited=false`、`Remaining=balance`、`Unit="USD"`，不因 `/v1/sub2api/billing` 404 阻断成功）。网页余额为实际金额，负值（含 `-1`）原样按金额展示，**不套用旧 `/v1/usage` 的 `-1` 无限额哨兵**；既有 `/v1/usage` 来源的无限额展示保持不变。网页令牌过期或解析失败返回清晰脱敏错误（不泄露令牌/代理密码）。

## 硬数值（旧 → 新）
- 内置签到协议数：`4` 套 → `5` 套（末尾追加 `openminds`）；OpenMinds 余额已满跳过阈值：`available < 0.01`。
- 余额查询方式：仅 API Key `/v1/usage` → 优先 `/v1/usage`，仅 `HTTP 404` 且同站有网页令牌时兜底 `GET /api/v1/auth/me`（每站每次查询至多触发 `1` 次令牌刷新）。
- 随机区间调度、独立自然日去重、刷新令牌 AES-256-GCM 加密存储、500 条日志上限均不变。

## 不改啥与验收
- 不改其余 4 套既有签到协议的行为与顺序、不改正常可用 `/v1/usage` 站点的余额/计费/无限额展示、不改随机区间调度与 SQLite 表结构、不恢复界面协议下拉框、不新增验证码破解或外置脚本。
- 验收（OpenMinds 协议）：`auto` 与后端手动 `openminds` 覆盖 GET→POST 成功（正 `amount`、`amount=0`、无 `amount` 均 `success` 且触发余额刷新）、401 刷新重试成功、`enabled=false` 判失败不发 POST、`claimed_today=true` 判已签到并提 `claimed_amount`、`available<0.01`（含负数）判已满足不发 POST 且 `0.01` 正常领取、字符串/非数值不通过数值校验、POST `200 {"error":"already claimed"}` 优先归 `already_checked_in` 且不触发余额刷新、POST 非空业务错误/非 JSON 判失败、`auto` 模式 404/异构 JSON 继续回退。
- 验收（404 余额兜底与界面）：`/v1/usage` 404 且同站无令牌仍报 404；非 404（401/500）不误走兜底；有令牌兜底 `/api/v1/auth/me` 成功（含仅配 `refresh_token`、401 刷新落盘重试）；同域名多供应商并发刷新及余额与签到同时续期不重复轮换 `refresh_token`；刷新进行中用户修改或清除凭证，最终不被旧轮换任务覆盖；余额续期不清除或篡改签到站点状态（含 `token_expired`）；网页余额 `0`、`-1` 及其他负值按金额原样展示且原有无限额展示不回归；四语种协议标签与状态提示完整；Go 全量单测、`go vet` 与前端单测全过。
