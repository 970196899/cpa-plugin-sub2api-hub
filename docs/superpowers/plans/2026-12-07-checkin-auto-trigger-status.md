# 每日自动签到触发状态 Implementation Plan

> **执行要求：** 方案审查 PASS 后用 `superpowers:executing-plans` 内联施工。先 `TaskCreate` 登记全部 Task，逐项标记 `in_progress`、取得红绿实证后标记 `completed`。局部跑测由 `tester` 执行，全量由主视口执行；不在 Task 内提交。

**Goal:** 在「每日签到 → 定时巡检设置」的今日计划时间旁，显示今日自动签到是否触发、触发时间或最近历史触发时间。

**Architecture:** 自动批次认领时，在原自然日记录内原子写入消费标记与 UTC 触发时间。现有状态和设置接口在同一个 SQLite 事务内读取该日期及历史时间；旧库仅用留存的自动日志补缺。页面复用现有刷新链，只按接口布尔值选择四态文案。

**Tech Stack:** Go 1.26、SQLite（`modernc.org/sqlite`）、内嵌 HTML/JavaScript、Node.js 24 `node:test`。

**Spec:** `docs/spec-checkin-auto-trigger-status.md`。源码行号基于 `main @ 6bfeac6`；以下仓库内路径均相对此根目录。

## Global Constraints

- 触发定义：成功认领 ≥1 个可执行站点并提交当日已消费标记；触发时间精确到秒，UTC/RFC3339 存储。后续部分或全部失败、关闭开关均不撤销；手动签到不写入。
- 日期归属：签到 → 清理 → 用量 → 服务器；用生效时区取日期并读取当日消费记录。时区切回已消费日期须保留状态；不以浏览器日期或日志推导「今日是否触发」。
- 旧库：仅增量字段；当日已消费只准借生效时区同一日的自动日志补时间，没有则「时间未知」。历史优先用已持久化的最近精确时间，无则取最近一条自动日志；保持 500 条日志上限。
- 顶部 1 → 2 项，保留计划时间 `HH:MM`；新项时间固定 `YYYY-MM-DD HH:MM:SS`，覆盖 `zh-CN` / `zh-TW` / `en` / `ru`。关开关仍显示状态；轮询仍为空闲 30s / 运行中 1.5s。
- 不改随机时间算法、触发条件、去重/重试或手动签到流程、站点卡片底部布局；不加路由、依赖、配置、导出、通知或额外轮询。不改构建、CI 或发版版本。
- 测试只用 `t.TempDir()` 内的真实 SQLite、固定时钟及本地 fixture，无真实站点、宿主或凭据。异步 Go 测试用 `waitDone`（3s）或有截止的等待，失败也释放 gate / 关闭应用；JS 测试用有界回调与测试超时。不添加生产超时或新上限。

## Review Focus

| 输入或失效点 | 应有行为及归属测试 |
|---|---|
| 合格站点查完后时钟已跨过结束分钟或自然日；旧计划重复认领 | 不新写时间，重复认领不覆盖原值。Task 1 `TestStoreCheckinAutoTriggerClaim`。 |
| 同日自动日志不在状态页最近 50 条，且有更晚入库的他日自动日志或手动日志 | 从留存日志找到同日条目；裁剪后只降级时间，不改布尔值。Task 2 `TestManagementCheckinAutoTriggerStatusLegacy`。 |
| 时区切换导致日期键顺序与真实时间顺序相反，且结果日志的时间更新 | 最近精确时间按 UTC 时间排序，优先于日志。Task 2 `TestManagementCheckinAutoTriggerStatusLegacy/absolute-history`。 |
| 服务器时区没有对外的时区名，或浏览器日历日与生效时区不一致 | 用 API 时间所带本地日期和秒数，布尔值不重算。Task 2 `TestManagementCheckinAutoTriggerStatusLegacy/absolute-history`、Task 3 `checkin auto trigger trusts backend status across browser dates`。 |
| 关闭开关时有旧轮询尚未返回 | 设置保存的状态不被旧响应覆盖，未保存的时间输入不被改写。Task 3 `checkin auto trigger polling and settings writes keep status and drafts`。 |

## 文件与跑测入口

| Task | 修改文件（基线定位） | 测试归档 |
|---|---|---|
| 1 | `store.go:18`、`:200`、`:214`、`:1611`：增量迁移、原子认领 | `store_test.go:440`、`:710`、`:829`、`:1161` |
| 2 | `models.go:69`；`store.go:384`、`:500`、`:541`、`:1862`；`refresh.go:176`、`:210`：日状态、历史与接口投影 | `plugin_test.go:752`、`refresh_test.go:2117` |
| 3 | `web/index.html:228`、`:555`、`:892`、`:1229`、`:1566`、`:3424`、`:4925`：顶部状态与四语 | `web/checkin.test.mjs:12`、`:197`、`:242` |

Windows PowerShell 中，Node 命令在 `D:\cliproxyapi\cpa-plugin-sub2api-balance-main` 根目录运行；Go 命令通过同一根目录的 WSL 路径执行。已核对本机 Go `1.26.0 linux/amd64`、WSL `/usr/bin/gcc` 和 Node `v24.22.1`；若独立 tester 会话未继承函数，先定义一次：

```powershell
function Invoke-HubGo {
    wsl.exe -d AlmaLinux-8 --cd /mnt/d/cliproxyapi/cpa-plugin-sub2api-balance-main --exec /usr/bin/env CGO_ENABLED=1 GOTOOLCHAIN=local '/root/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.0.linux-amd64/bin/go' @args
}
Invoke-HubGo version
node --version
```

---

### Task 1：原子持久化自动签到触发秒数

**Interfaces:** `(*store).claimAutoCheckinSites(ctx context.Context, now func() time.Time, settings Settings, plan checkinDayPlan) ([]CheckinSiteSecret, error)` 保持不变。向 Task 2 提供 `checkin_daily.auto_triggered_at TEXT`（可空，默认 `NULL`；非空为 UTC、秒精度的 `time.RFC3339`），`local_date` 仍是唯一主键。

- [x] **1. 写失败测试。** `store_test.go` 新增 `TestStoreMigratesCheckinAutoTriggerV9`：用 `openStoreAt` 固定在 `2026-12-05T10:00:00Z` 创建真实库，若新列存在先物理删列，设 `PRAGMA user_version=8`；预置 `2026-12-02` 已消费与 `2026-12-03` 未消费两行（分别为 `fixture-a/08:30/1`、`fixture-b/08:31/0`）。连续重开两次，断言 `user_version == 9`、两行计划键/分钟/消费值原样、时间均为 SQL `NULL`。新增 `TestStoreCheckinAutoTriggerClaim`：固定 `Asia/Shanghai` 的 `08:30` 单分钟窗口，有资格站点在 `2026-12-03T08:30:05.999+08:00` 认领，断言 `len(sites)==1`、`auto_consumed==1`、`auto_triggered_at=="2026-12-03T00:30:05Z"`。用同一旧计划在 `08:30:20` 重试，断言认领 `0` 站、旧时间不变；重开库值不丢。独立 fixture 覆盖无合格站点、今日计划计算完后传给认领的时钟已到 `08:31:00` 或次日 `08:30:05`、`BEFORE UPDATE OF auto_consumed` 触发器 `RAISE(ABORT,'fixture')`、已取消的 context，各断言 `len(sites)==0`、消费 `0`、时间 `NULL`；SQL 拒绝报 `fixture`，取消为 `context.Canceled`，其余无错误。每次认领的时钟桩只准读一次。`TestStoreSchemaV6MigrationAndSiteSync` 与 `TestStoreCheckinRefreshMigration` 的版本期望改为 `9`，同步前者失败提示，不删旧断言。
- [x] **2. 验证红灯。** `Invoke-HubGo test . -count=1 -timeout=90s -run '^TestStore(MigratesCheckinAutoTriggerV9|CheckinAutoTriggerClaim)$'`；预期当前 `user_version=8` 或读列报 `no such column: auto_triggered_at`。构建/工具链错误不算红灯。
- [x] **3. 最小实现。** `store.go:18,200,214`：`currentSchemaVersion=9`；建表和同一迁移事务的 `tableHasColumn` 清单均加列，已有值不重写，`schemaVersion < 8` 的一次性旧引导保持原条件，不为历史数据回填精确时间。`store.go:1611`：复用原资格筛选和事务，`claimAt := now()` 同时用于现有 `plan.canStart` 和 `claimAt.UTC().Format(time.RFC3339)`；同一条有条件的 `UPDATE` 同写两列，原 `local_date`/`plan_key`/`planned_minute`/未消费条件、`RowsAffected()==1` 和成功提交后返回站点均不变。计划重算的 UPSERT 仍只更新计划字段；手动认领、结果写入及失败路径不写触发时间。
- [x] **4. 验证绿灯。** `Invoke-HubGo test . -count=1 -timeout=90s -run '^Test(Store(MigratesCheckinAutoTriggerV9|CheckinAutoTriggerClaim|MigratesCheckinDailyV8Once|CheckinRefreshMigration|SchemaV6MigrationAndSiteSync|CheckinLogsBoundedAt500)|Checkin(DailyClaimAndRestart|PreparationFailureKeepsMinuteAvailable))$'`；退出码 `0`，新认领、迁移及既有失败/取消回归均通过。

### Task 2：现有 API 输出触发快照及旧库兜底

**Interfaces:** 消费 Task 1 的 `checkin_daily.auto_triggered_at`。`checkinDayPlan` 新增 `TodayAutoTriggeredAt, LastAutoTriggeredAt *time.Time`（只用于视图，`nil` 未知）。`checkinTriggerTimesTx(ctx context.Context, tx *sql.Tx, settings Settings, plan *checkinDayPlan) error`、`(*store).readCheckinSettingsForDay(ctx context.Context, now time.Time, includeTriggerTimes bool) (Settings, checkinDayPlan, error)`、`settingsView(value Settings, plan checkinDayPlan) SettingsView`。供 Task 3：`GET /v0/management/sub2api-hub/state` 的 `settings` 与同前缀 `PUT /settings` 的顶层 `SettingsView` 一致增加：

| Go 字段 | JSON | 契约 |
|---|---|---|
| `CheckinTodayAutoTriggered bool` | `checkin_today_auto_triggered` | 始终返回布尔值，等于当天 `plan.Consumed`。 |
| `CheckinTodayAutoTriggeredAt *time.Time` | `checkin_today_auto_triggered_at,omitempty` | 已触发且有精确/同日兜底时返回。 |
| `CheckinLastAutoTriggeredAt *time.Time` | `checkin_last_auto_triggered_at,omitempty` | 最近精确触发时间，缺失时为最近自动日志时间，可以与今日时间相同。 |

两个时间按**当前生效时区**序列化为带实际偏移的 RFC3339 秒值（UTC 为 `Z`）；数据库仍是 UTC。服务器时区继承时已有 `checkin_effective_timezone` 仍可省略，时间自身仍带偏移。`SettingsUpdate` 与路由不变。

- [x] **1. 写失败测试。**
  - `plugin_test.go` 新增 `TestManagementCheckinAutoTriggerStatusLifecycle`。用 `newCheckinTickTestApplication`、`testClock` 固定 `2026-12-03T08:29:00Z`，用 `handleManagement` 断言管理响应状态码和 `json.RawMessage`。全新库、配置 `UTC` 固定 `08:30` 后用 `startCheckinWithDone` 完成一次手动签到（结果 `already_checked_in`）后，均断言 GET `200`、布尔字段显式 `false`、两时间键不存在。手动完成后注入带 gate 的失败执行器，`ObservedAt=2026-12-03T08:30:28Z`，在 `2026-12-03T08:30:05Z` 显式 tick；尚无自动结果日志时即断言 GET 布尔 `true`、两时间均为 `"2026-12-03T08:30:05Z"`。释放并等待全部失败，断言有 `trigger=auto,status=failed` 日志而触发字段不变；同日用 `PUT /settings` 关闭开关，断言 `checkin_auto_enabled==false`、触发字段仍相同，关闭并重开同目录再次 GET。时钟移至 `2026-12-04T00:00:00Z`，断言今日 `false`、无今日时间、历史仍为 `"2026-12-03T08:30:05Z"`。向 PUT 提交 `{"checkin_today_auto_triggered":true}` 仍返回 `400`。
  - `plugin_test.go` 新增 `TestManagementCheckinAutoTriggerStatusLegacy`。`retained-and-pruned`：用 `Asia/Tokyo`、`now=2026-12-03T01:00:00Z`，SQL 放入已消费但时间为 `NULL` 的 `2026-12-03`（Task 1 已验证真实 v8 迁移）。空日志断言今日 `true`、两时间均缺。依次记录自动日志 `2026-12-02T23:30:34.789Z`、自动日志 `2026-12-02T14:59:59Z`、498 条同日手动日志；断言状态页的 50 条无自动日志，而今日时间仍为 `"2026-12-03T08:30:34+09:00"`、历史为最新入库的自动日志 `"2026-12-02T23:59:59+09:00"`。再用 `recordCheckinResult` 添一条手动日志，断言留存 500 条、今日仍 `true` 但时间键省略、只剩他日历史；再添一条，断言历史也省略。`unconsumed`：沿用 Tokyo 时钟和 `2026-12-02T23:30:34.789Z` 自动日志，留当日未消费，断言 `false`、无今日时间、历史 `"2026-12-03T08:30:34+09:00"`。`absolute-history`：时钟为服务器本地 `2026-12-05 10:00:00`，三项时区都空；置已消费的日期 `2026-12-04` / `2026-12-03`，精确 UTC 依次为 `2026-12-03T10:15:00Z` / `2026-12-03T11:00:00Z`，另写 `2026-12-04T12:00:00Z` 自动日志。断言时区名省略、今日 `false`、无今日时间、历史取 `2026-12-03T11:00:00Z` 转为 `In(time.Local).Format(time.RFC3339)` 的值，不取日期键较大的行或日志。
  - `refresh_test.go` 扩展 `TestCheckinDailyPlanRecomputeAndDateSwitch/completed date survives timezone switch back`：第一次 Honolulu 认领后，今日为 `true`、精确到 `2026-12-02T23:40:10-10:00`；切到 Kiritimati 时，今日为 `false` 且时间 `nil`，历史虽转为当地同日 `2026-12-03T23:40:10+14:00` 也不能变成今日触发；第二次认领后切回 Honolulu，首次日期为 `true` 且今日时间不变，历史为 `2026-12-02T23:41:10-10:00`，保留既有不重复认领断言。该子测试把 `SettingsView` 用 `json.Marshal` 编码后按 JSON 键做断言，不依赖尚未实现的 Go 字段。
- [x] **2. 验证红灯。** `Invoke-HubGo test . -count=1 -timeout=90s -run '^Test(ManagementCheckinAutoTriggerStatus(Lifecycle|Legacy)|CheckinDailyPlanRecomputeAndDateSwitch)$'`；预期 `checkin_today_auto_triggered` 未返回，不是编译、调度或 SQL 读写错误。
- [x] **3. 最小实现。** `store.go:500,541` 保留 `checkinPlanTx` 及调度入口 `checkinSettingsForDay(ctx, now)` 的行为；后者委托 `readCheckinSettingsForDay(ctx, now, false)`，只有 `refresh.go:176` 的状态读传 `true`。在状态事务内取日计划后、提交前调用 `checkinTriggerTimesTx`；`store.go:490` 的设置更新在新生效时区算出计划后、提交前调用同一函数。这样并发认领不会让同一视图读到认领前的今日布尔与认领后的历史。该函数用 `plan.Date` 查询 `auto_consumed=1` 的当日可空时间，并使用 `MAX(auto_triggered_at)` 取已消费记录中的全局最近时间（新值均为定宽 UTC，非日期键排序）；`NULL` / 空串表示缺失，非空以 `time.RFC3339` 解析，DB 读错或非空精确字段不合法时按原事务错误路径返回。只有当天已消费且无精确时间，或没有历史精确时间时，才扫 `trigger_type='auto' ORDER BY id DESC LIMIT maxCheckinLogs`，解析 `observed_at` 为 `time.RFC3339Nano`；只用第一条可解析记录补历史，只用第一条 `observed.In(resolveCheckinLocation(settings)).Format(time.DateOnly)==plan.Date` 的可解析记录补今日。继续扫描至两个所需值都满足或行耗尽，不拿前端/状态页 50 条列表凑数，不将兜底值写回；合法但未消费的日不从日志改为已触发。SQL/迭代错误走原事务错误路径，`rows.Close()`、`rows.Err()` 与事务释放均保留，不改日志接口的独立解析行为。返回的非空时间统一 `.In(loc).Truncate(time.Second)`；已消费行有精确时间时不受投影后日期变化影响。`settingsView` 用 `plan.Minute` 保持旧字段，传出 `plan.Consumed` 和两个时间；`refresh.go:200,219` 两处都传完整计划，`plugin.go:210,217` 无需改路由。
- [x] **4. 验证绿灯。** `Invoke-HubGo test . -count=1 -timeout=90s -run '^Test(ManagementCheckin(AutoTriggerStatus(Lifecycle|Legacy)|LifecycleAndValidation)|Checkin(DailyPlanRecomputeAndDateSwitch|DailyWindowAndDST|SettingsValidationAndTimezoneFallback))$'`；退出码 `0`，旧 API 验证、日期和设置事务回归通过。

### Task 3：每日签到页顶部四态、四语及轮询回归

**Interfaces:** 消费 Task 2 的 3 个 `settings` 字段。`checkinAutoTriggerStatusText(settings, translate) -> string` 放在 `@checkin-helpers` 内；`translate(key, values)` 接受 `{time}`。新增 `#checkinAutoTriggerStatus` 输出节点。四个翻译值（同时作为测试 oracle）：

| 键 | zh-CN | zh-TW | en | ru |
|---|---|---|---|---|
| `checkin.autoTriggerTodayAt` | 今日自动签到：已触发（{time}） | 今日自動簽到：已觸發（{time}） | Today's automatic check-in: Triggered ({time}) | Автоматическая отметка сегодня: запущена ({time}) |
| `checkin.autoTriggerTodayUnknown` | 今日自动签到：已触发（时间未知） | 今日自動簽到：已觸發（時間未知） | Today's automatic check-in: Triggered (time unknown) | Автоматическая отметка сегодня: запущена (время неизвестно) |
| `checkin.autoTriggerNotTodayWithLast` | 今日自动签到：未触发 · 上次触发：{time} | 今日自動簽到：未觸發 · 上次觸發：{time} | Today's automatic check-in: Not triggered · Last trigger: {time} | Автоматическая отметка сегодня: не запущена · Последний запуск: {time} |
| `checkin.autoTriggerNotTodayNoHistory` | 今日自动签到：未触发（暂无自动触发记录） | 今日自動簽到：未觸發（暫無自動觸發記錄） | Today's automatic check-in: Not triggered (no automatic trigger records) | Автоматическая отметка сегодня: не запущена (записей об автоматических запусках нет) |

- [x] **1. 写失败测试。** 均在 `web/checkin.test.mjs`。
  - `checkin auto trigger renders four states in every locale`：解析实际翻译 JSON 并编译页面 helper。四语各用 `assert.equal` 校验表内 4 个键及 4 种实文（`{time}` 替换为 `2026-12-03 08:30:05`）；四组均设开关为 `false`。未知今日时间有历史也只能显示「时间未知」；空/不合法时间不显示原值（用 `"not-a-time"`）；缺布尔字段返回 `—`，不猜测未触发。
  - `checkin auto trigger trusts backend status across browser dates`：用临时 `process.env.TZ='America/Los_Angeles'`（`finally` 恢复），`t.mock.timers.enable({apis:['Date'], now:Date.parse('2026-12-03T10:00:00Z')})`，断言浏览器当日为 3，`2026-12-03T08:30:05+09:00` 在浏览器为 2；后端 `true` 时仍输出 `今日自动签到：已触发（2026-12-03 08:30:05）`，不依赖时区名。后端 `false`、历史 `2026-12-03T23:59:40+14:00` 在浏览器与现在同日，仍输出 `今日自动签到：未触发 · 上次触发：2026-12-03 23:59:40`。
  - `checkin auto trigger polling and settings writes keep status and drafts`（`timeout: 2000`）：扩展 `settingsPageFixture`，编译实际新 helper、保留真实 `reloadState` 与 `settingsWriter`，测试专用返回 `saveSettingsPatch: settingsWriter.save`。断言 HTML 的新输出紧跟 `checkinTodayPlan` 且仍在设置块内；两次成功 `reloadState(false)`（各一次 `/state` GET）从未触发更新到精确的已触发文案，计划 `08:47` 正常显示且输入草稿仍 `07:31/09:31`。第三次 GET 延后返回未触发快照；期间提交 `{checkin_auto_enabled:false}` 的 `/settings` PUT 并解析仍已触发的响应，断言 PUT 后和迟到 GET 后均保持精确文案、计划及输入草稿，请求共 `3 GET + 1 PUT`，不新增获取状态的请求。现有其他 fixture 断言保留。
- [x] **2. 验证红灯。** `node --test --test-name-pattern '^checkin auto trigger ' .\web\checkin.test.mjs`；预期缺翻译键、helper 或输出节点，而不是 VM fixture 语法错误。
- [x] **3. 最小实现。** 在 `web/index.html:234` 后加 `<p class="muted small"><output id="checkinAutoTriggerStatus">—</output></p>`；四处词典加上表。`checkinAutoTriggerStatusText` 只检查 `checkin_today_auto_triggered` 的布尔类型和值：`true` 仅使用今日时间，`false` 仅使用历史时间；未取到布尔值用 `—`。时间从带 `Z` 或 `±HH:MM` 的 RFC3339 字符串提取日期和 `HH:MM:SS`（可略去秒小数），以一个空格拼合；非字符串或形状不符视为无时间。不读浏览器日期/时区或开关决定展示，不改共享 `formatTime`。`renderCheckinScheduleMeta` 用 `textContent` 写结果，沿用 `settingsWriter.commit`、`reloadState(false) → renderCheckinPage` 和语言切换的 `renderAll`，不刷新设置输入、不动站点卡片或 `schedulePoll`。测试 fixture 加入新 helper 的抽取及四语翻译替换，既有时区和计划测试继续用原 oracle。
- [x] **4. 验证绿灯。** 重跑步骤 2，3 条新增测试通过；再跑 `node --test .\web\checkin.test.mjs`，退出码 `0`，旧草稿、时区设置和竞态测试通过。

## 全量验收

所有 Task 绿灯后，主视口逐条运行 `Invoke-HubGo test ./... -count=1`、`Invoke-HubGo test ./.github/scripts -count=1`、`node --test .\web\checkin.test.mjs .\web\provider_names.test.mjs`（等价覆盖 `Makefile:27`），全部退出码 `0` 才进入代码终审。检查实际 diff：仅增量存储、现有状态/设置 API 投影、顶部一行与对应测试；旧用例、轮询、手动流和站点卡片均保留。
