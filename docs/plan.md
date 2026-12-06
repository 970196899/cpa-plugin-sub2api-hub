# 每日签到随机区间实施方案

> **执行要求：** 方案审查全票 PASS 后，主视口调用 `superpowers:executing-plans` 内联实施。先 `TaskCreate` 登记全部 Task，逐一标记 `in_progress`，红绿实证齐备后标记 `completed`；不并行改码，不在各 Task 内提交。

**Goal:** 每个生效自然日从真实分钟中抽一个全站签到时刻，原子限制当天仅启动一轮，并给出独立刷新令牌会话指引。

**Architecture:** SQLite v8 用起止设置和以自然日为主键的计划/轮次表保存调度；手动仍使用独立的站点分钟标记。区间与计划同事务更新；自动批次在互斥区内准备、认领、发布。前端只渲染后端计划，刷新拒绝沿用卡片与日志详情翻译路径。

**Tech Stack:** Go 1.26、标准库 `time`/`crypto/rand`、`modernc.org/sqlite`、内嵌 HTML/JS、Node.js 24 `node:test`。

**Spec:** `docs/spec-checkin-random-window.md`，实施前完整阅读。以下行号定位于 `main @ 072df1d`。

## Global Constraints

- 同一自然日 `00:00` ~ `23:59`，严格 24 小时 `HH:MM`，`start <= end`，相等为固定时刻，默认 `08:00` ~ `11:00`；正常签到含结束分钟整分钟，修改配置则 `now >= end` 当日不补。
- 生效时区按签到 > 清理 > 用量 > 本机；按 `YYYY-MM-DD` 全局至多启动 `1` 轮，不以时区名、站点、日志结果替代日期主键。`15` 秒检查周期不变。不加用户参数的硬性上限。
- 不改余额、额度、倍率、高峰查询、4 套签到协议探测、AES-256-GCM/令牌轮换、500 条日志上限；不新增账号密码登录或外置脚本。
- 沿用当前 `main` 和工作目录，不建分支或 worktree。按现有模块归档测试；替换旧规则断言但保留原边界覆盖，时钟/轮询 mock 有界。命令均在插件仓库根目录运行；逐 Task 的红绿及局部回归由 `tester` 只跑不改、不转委派；全量由主视口运行。

## Review Focus

- 慢查询跨过结束分钟或自然日：准备完成后再验时刻，不能用过期快照消耗日期（Task 2）。
- 迁移遭遇非法历史时间或失败回滚：不能留下半迁移版本，也不能在重启时按新增日志二次初始化（Task 2）。
- 时区设置被显式签到时区遮蔽、等值更新：不得丢掉稳定计划或触发重抽（Task 2）。
- 状态轮询晚于任一设置写入、多个设置表单重叠保存或登录态切换：同页 PUT 按提交顺序发送，旧读/旧会话不能覆盖今日计划，保存及普通轮询不改起止草稿（Task 3）。
- 已有日志存旧英文报错，或上游响应回显凭据：旧详情也可翻译，错误内容不入状态或日志（Task 4）。

## 文件边界

| 范围 | 文件 | 职责 |
| --- | --- | --- |
| 本地时间和调度 | `refresh.go`、`refresh_test.go` | 真实分钟、加密抽签、生命周期、互斥启动 |
| 设置和存储 | `models.go`、`store.go`、`plugin.go`、各自既有测试 | API 字段、事务、迁移、自动认领 |
| 令牌响应 | `checkin.go`、`checkin_test.go` | 安全错误码，不改协议或轮换 |
| 页面及说明 | `web/index.html`、`web/checkin.test.mjs`、`README.md`、`README_CN.md` | 设置、今日计划、四语引导和文档同步 |

### Task 1：真实壁钟分钟与无偏抽签

**Files:** `refresh.go:23`、`refresh.go:853`；测试 `refresh_test.go:795` 邻近。

**Produces:** `realCheckinMinutes(day string, loc *time.Location, start, end string) []string`；`pickCheckinMinute(minutes []string, drawIndex func(int) (int, error)) (string, error)`；`cryptoCheckinIndex(n int) (int, error)`。`day` 已是合法 `YYYY-MM-DD`，`start`/`end` 已是合法分钟；反向区间返回空集合。`pickCheckinMinute` 用空字符串表示无真实分钟，不调用抽签；抽签失败原样返回错误。

- [ ] **1. 写失败测试**。`TestRealCheckinMinutes`：UTC `00:00`~`23:59` 共 1440 个有序标签含两端；`08:30`~`08:30` 等于 `["08:30"]`；纽约 `2026-03-08` 的 `01:58`~`03:01` 等于 `["01:58","01:59","03:00","03:01"]`，`02:00`~`02:59` 为空；纽约 `2026-11-01` 的 `00:59`~`02:00` 有 62 个、`01:30` 恰一次；Lord Howe `2026-10-04` 的 `01:59`~`02:30` 等于 `["01:59","02:30"]`；`Africa/Monrovia` `1972-01-07` 的 `00:43`~`00:45` 等于 `["00:44","00:45"]`（切换发生于 `00:44:30`）。`TestPickCheckinMinute`：注入确定索引 `0/len-1` 分别命中两端，传入的 `n == len`；空集合调用数为 0；注入错误 `errors.Is` 命中且不返回时刻；一次函数调用只抽一次，禁止用概率性断言。
- [ ] **2. 验证红灯**。`go test . -count=1 -run '^(TestRealCheckinMinutes|TestPickCheckinMinute)$'`，预期新辅助函数不存在导致编译失败。
- [ ] **3. 最小实现**。用 `ZoneBounds` 遍历 IANA 时区覆盖该民用日的真实时段：以目标日期当作 UTC 民用坐标，检查前一日 `00:00` 至后一日结束的 UTC 范围（覆盖 IANA 偏移，不是调度参数限制），逐段加偏移映射回民用坐标；将与 `[start:00, end 下一分钟:00)` 有正长度交集的分钟标号标记一次，再按 `HH:MM` 排序。无未来转换时用扫描结束终止；边界必须严格前进。不要用 `time.Date` 一次构造当地时间来猜不存在或重复分钟，也不要遍历只落在 UTC 整分钟上的采样点。生产抽签调用 `crypto/rand.Int`，对候选集合均匀取索引，不使用 `%len`、`math/rand` 或时间种子。
- [ ] **4. 验证绿灯**。重复步骤 2 命令，两个测试全部通过、exit 0。

### Task 2：设置 API、SQLite 迁移与一次性自动批次

**Files:** `models.go:40`、`models.go:44`、`models.go:66`、`models.go:90`；`plugin.go:217`、`plugin.go:544`；`store.go:18`、`store.go:30`、`store.go:61`、`store.go:243`、`store.go:275`、`store.go:337`、`store.go:987`、`store.go:1238`、`store.go:1476`、`store.go:1670`、`store.go:1705`；`refresh.go:61`、`refresh.go:109`、`refresh.go:143`、`refresh.go:597`、`refresh.go:853`、`refresh.go:911`。测试 `plugin_test.go:627`、`store_test.go:83`、`store_test.go:440`、`store_test.go:710`、`store_test.go:822`、`store_test.go:914`、`refresh_test.go:388`、`refresh_test.go:795`、`refresh_test.go:847`、`refresh_test.go:1026`、`refresh_test.go:1152`。同步 `README.md:33`、`README_CN.md:32`、`README_CN.md:36` 的调度与手动限制，按现有说明结构更新，不扩范围。

**Consumes:** Task 1 分钟集合和抽签接口。**Produces:** API `checkin_schedule_start`、`checkin_schedule_end`（PUT/读）、`checkin_today_plan_time`（只读 `HH:MM` 或 `""`），保留 `checkin_auto_enabled`、`checkin_timezone`、`checkin_effective_timezone`；移除旧读字段。`Settings`/`SettingsView` 的 `CheckinScheduleStart/End string`、`SettingsUpdate` 中同名 `*string`；`SettingsView.CheckinTodayPlanTime string`。`type checkinDayPlan struct { Date, Key, Minute string; Consumed bool }`；`(*store).checkinSettingsForDay(ctx context.Context, now time.Time) (Settings, checkinDayPlan, error)`；`(*store).updateSettings(ctx context.Context, update SettingsUpdate, now time.Time) (Settings, checkinDayPlan, error)`；`settingsView(value Settings, planMinute string) SettingsView`；`(*store).claimAutoCheckinSites(ctx context.Context, now func() time.Time, settings Settings, plan checkinDayPlan) ([]CheckinSiteSecret, error)`。

- [ ] **1. 写失败测试**。先用管理 API 字面 JSON 扩展 `TestManagementCheckinLifecycleAndValidation`：GET 默认两端、无旧读字段、计划字段存在；单改 start/end 分别保留另一端；两端同值合法；`24:00`、`8:00`、`08:60`、首尾空格、空串、`null`、逆序返回 400 且复读设置未变；旧键单传数组/`null`/错误类型、与新字段同传（含新字段也非法）均 400 且包含 `refresh`；保留原路由的站点、手动、查询与脱敏断言。加入 `TestStoreMigratesCheckinDailyV8Once`：物理 v7 fixture 去掉新列/表而非仅降 `user_version`；用固定时钟和继承清理时区，覆盖当日 auto（即便失败也消耗）、仅手动、无日志、上一自然日 auto（UTC 日期与本地日期分离）及无效旧日志时间；保留开关/时区、站点密文/可解密值和原日志，v8 默认区间。回滚用例加入待同步的额外旧供应商，在 `checkin_sites` 的 `BEFORE INSERT` trigger 中注入故障，使 v8 DDL 与种子写入后、提交前失败；验证版本仍为 7、新列/表均回滚；成功后删除旧 auto 日志再开仍消耗，手动/无记录组补入 auto 日志再开仍未消耗，证明不二次初始化。

  `TestCheckinDailyPlanRecomputeAndDateSwitch`：用 DB 写入拒绝 trigger 确证当日重复 GET、无关/遮蔽/等值更新和同日重启均不重写计划；`08:29:50` 改成 `08:20`~`08:30` 得 `08:30`；`08:30:00` 单改开始为 `08:21`（结束仍 `08:30`）得空计划，重启后仍空、第二天正常；修改清理和用量的继承链即时返回实际新分钟或空值。跨日期例：UTC `2026-12-03 09:40:10`，`Pacific/Honolulu` 为 `12-02 23:40`，`Pacific/Kiritimati` 为 `12-03 23:40`；用 `23:40`~`23:41` 与 fixture 持久计划 `23:40` 消耗 `12-02`，此刻切至 Kiritimati 应重算到唯一候选 `23:41`，并在 `09:41:10Z` 消耗 `12-03`；切回 Honolulu 时同请求把结束改为 `23:42`，本可重算至 `23:42`，但已耗日期返回空计划、`09:42:10Z` 零重启，SQL 断言两日期均保留。新计划写入失败时起止、时区与既有计划一起回滚。

  `TestCheckinDailyWindowAndDST`：计划前不尝试，错过计划但未过结束分钟仍起批；固定 `08:30` 的 `08:30:59.999` 能起批，同配置未消耗的独立用例 `08:31:00` 不能；纽约春跳全空、后续自然日能计划；秋退两次 `01:30` UTC 实际时刻只启动一轮。原 `TestCheckinSchedulerMultiTimesAndSameMinuteDedupeAcrossRestart` 改名 `TestCheckinDailyClaimAndRestart`：全部失败也消耗；阻塞 worker 时日期已消耗且日志为零，禁止结果日志提交后取消关闭再重启仍不重开；另建用例验证没有站点不消耗，窗口内新增/启用站点后能起批，成功消耗后再新增不能起批；手动运行不消耗/覆盖日期，手动自身同分钟第二次仍拒绝。`TestCheckinProxyPriorityAndConcurrencyConflict` 保留代理优先级、占用冲突及无站点分钟误写检查；释放手动后同分钟自动应覆盖两个合格站点，总调用数为 3，不应剔除手动刚完成的站点。`TestCheckinPreparationFailureKeepsMinuteAvailable` 保留代理、登录令牌密文、刷新令牌密文的三类准备失败和修复后重试；务必给刷新密文用例实际设置刷新令牌，避免原值就是 NULL；再测试领取 SQL 中止、上下文取消和预备跨末分钟，均无消耗/网络调用且能在有效窗口重试（过窗用下一自然日重试）。

  将 `TestCheckinSettingsValidationAndTimezoneFallback` 的旧列表断言换成合法全日、上下界、严格格式、继承链含本机与非法时区；`TestCheckinRotationIntegration` 保留真实本地 HTTP 流和 follow-up 断言，固定窗口在开始前配置；`TestStoreCheckinRefreshCandidates` 保留登录/刷新凭据、启用/禁用及手动分支测试，新增/串联 `token_expired` 自动跳过且更新任一非空凭据后在未消耗日期重新入选。`TestStoreCheckinLogsBoundedAt500` 的旧按时隙分批断言用日期认领（同日新增仍 0，次日认领两站）取代；保留原 520 条日志、仅留 500、最新 10 条和站点摘要断言；手动分钟标记独立在手动领取中断言。既有 v1/v2/v6 迁移和加密场景不删除，只更新 API 签名及实际版本断言。
- [ ] **2. 验证红灯**。先跑 `go test . -count=1 -run '^TestManagementCheckinLifecycleAndValidation$'`，预期旧读只含时间数组或新写返回 400，旧写未被带刷新提示拒绝。随后补上依赖新内部接口的其余红灯（未定义符号是可接受的预实现失败）；不得把语法错误当红灯。
- [ ] **3. 最小实现**。
  - **输入与并发：** `decodeSettingsUpdate(body []byte) (SettingsUpdate, error)` 仅用于 `/settings`；用原有 `decodeJSONBody` 对 `map[string]json.RawMessage` 读一次，保留大小/单 JSON 对象约束，先按 `encoding/json` 同样的键名大小写折叠规则拒绝存在的 `checkin_schedule_times`（值不问，固定错误 `checkin_schedule_times is no longer supported; refresh the page`），再拒绝显式 null 的起/止，最后执行原严格结构体解码。格式校验复用 `checkinTimePattern`，不对起止做 trim。事务读旧值、合并补丁后校验 `start <= end`；仅在规范化后窗口或实际选中的时区名称改变时重算（共用现有 `resolveCheckinLocation` 与 `resolveEffectiveCheckinTimezoneName` 的优先级/有效性判断；保持本机读字段为空的既有语义）。`scanSettings` 的字段查询可共用 `QueryRowContext` 能力接口，事务内不调用拥有另一连接的 `s.db` 方法（单连接）。应用层更新设置、站点、供应商与自动启动共用 `a.mu`；事务提交后通知原调度器，失败不通知。
  - **SQLite：** `currentSchemaVersion=8`；新增 `settings.checkin_schedule_start/end` TEXT NOT NULL，分别默认 `08:00`/`11:00`，旧数据里的列表列不删、不读写。`checkin_daily(local_date TEXT PRIMARY KEY, plan_key TEXT NOT NULL DEFAULT '', planned_minute TEXT NOT NULL DEFAULT '', auto_consumed INTEGER NOT NULL DEFAULT 0)`；`plan_key` 是选中时区 `loc.String()` + 起止的无歧义组合；空 key 表示仅迁移了消耗状态，非空 key 配空分钟表示已决定今日无计划。日期记录不随日志剪枝或站点删除。`openStoreAt(dataDir string, now time.Time) (*store, error)`/`initialize(now time.Time) error` 注入迁移时钟，原 `openStore` 委托 `time.Now()`；`newApplicationWithDeps` 先补齐 `nowFunc` 再开库。既有 v1~v7 增量逻辑保留；v8 DDL、日志日期初始化、版本号原子提交。首次 `<8` 时先读时区并关闭日志迭代游标，再执行写入；只考虑 `trigger_type='auto'` 且 RFC3339Nano 解析后 `In(loc)` 日期等于当日的行，无效历史时间不当作当日。历史种子在站点同步可能级联清日志之前；同步复用 `syncCheckinSitesTx`，不改同步规则。迁移不更新已有站点密文、总开关、时区、日志内容。
  - **计划：** GET state、PUT settings 和检查 tick 统一通过 SQLite 快照读/生成；不在普通 `store.settings` 的余额调用链产生写操作。常规日期缺计划时从完整闭区间取样（计算不依赖开关，关闭只阻止启动）；同日期同 key、包括空分钟结果，读旧计划不重抽；不返回其他日期计划。窗口/有效时区变化时在同一事务强制刷新新自然日的新 key：若已消耗，不抽签，保留当天消耗、清掉失效展示；若未消耗且当前 `HH:MM >= end`，持久化新 key 空分钟；否则下界取 `max(start, 当前壁钟下一分钟)`，用 Task 1 真分钟集合。过日后用新日期正常取样，消费日期不被覆盖。抽签/SQLite 失败回滚，读/写错误沿用管理路由错误出口。
  - **启动：** 将 `startCheckin(ctx context.Context, siteIDs []string) (CheckinBatchStatus, error)`、`startCheckinWithDone(ctx context.Context, siteIDs []string) (CheckinBatchStatus, <-chan struct{}, error)` 和 `store.claimCheckinSites(ctx context.Context, slot string, ids []string) ([]CheckinSiteSecret, error)` 收拢为手动入口，按 `nowFunc().UTC()` 维护已有 `last_scheduled_slot`、显式手动站点及 409。`runCheckinTick() (<-chan struct{}, bool)` 在 `a.mu` 下检查取消/占用，取 `nowFunc()` 和今日计划；仅开关开、非空计划、未消耗且 `plan.Minute <= HH:MM <= end` 才准备。代理映射、UUID、配置读取等失败不能认领；共用已有批次发布流程。自动领取事务按现有 `checkinSiteSecrets(..., nil, "auto")` 读取及解密全体合格站点，空集合或任一准备失败不写消耗；不读写手动的站点分钟标记。写入前再从 `now` 取一次时间，核对有效日、计划分钟和结束分钟；`UPDATE checkin_daily SET auto_consumed=1 WHERE local_date=? AND plan_key=? AND planned_minute=? AND auto_consumed=0` 恰受影响 1 行才返回站点，失败/取消/跨窗回滚。提交成功后在同锁内立即发布批次并启 worker，不穿插可失败操作；应用关闭也持该锁，因此不允许成功领取后被正常关闭跳过发布。崩溃发生在持久认领后、worker 结果前仍视为已消耗。保持 `runCheckinScheduler` 的 `15 * time.Second` 及原通知唤醒，不改成功后余额刷新机制。
  - **测试接线：** 把现有 `startCheckinWithDone`/`startCheckin` 和 store 测试调用迁到上述签名；直接测试 tick 用不启动定时协程的 test-only 应用组装（真 SQLite、既有 `testClock`、`testCheckinExecutor`），或以启动前钟值+同步事件设定固定窗口；不要让真实 ticker/notify 与手动 tick 竞争断言。跨截止的 clock 序列只有明确的前后两值，多一次访问即报错；所有阻塞 worker 使用 `waitDone` 或超时 `select` 加取消清理。组内复用既有文件与 fixture，不加入生产调度上限。
- [ ] **4. 验证绿灯**。`go test . -count=1 -run 'Test(ManagementCheckin|Checkin(Daily|Settings|RotationIntegration|ProxyPriority|PreparationFailure|SuccessTriggers)|Store)'`，exit 0；确认 `TestUsageSettingsValidation` 的继承、单端点事务和既有用量字段也通过：`go test . -count=1 -run '^Test(UsageSettingsValidation|RefreshUsesPersistedUsageQuerySettings)$'`。

### Task 3：区间表单与今日计划展示

**Files:** `web/index.html:222`、`web/index.html:545`（另三套 `873`/`1201`/`1529`）、`web/index.html:3384`、`web/index.html:3682`、`web/index.html:3822`、`web/index.html:3868`、`web/index.html:4518`、`web/index.html:4721`、`web/index.html:4753`、`web/index.html:4779`、`web/index.html:4802`、`web/index.html:4826`、`web/index.html:4871`、`web/index.html:5012`；测试 `web/checkin.test.mjs:12`、`web/checkin.test.mjs:35`、`web/checkin.test.mjs:107`。

**Consumes:** Task 2 的设置字段与读响应；既有 `nameCoordinator.captureStateVersion/bumpStateVersion` 和 `sessionLoginRunner.currentGeneration/isCurrent`。**Produces:** `parseCheckinScheduleRange(start, end)` 返回 `{ start, end }`；`createSettingsWriter({ currentGeneration, isCurrent, bumpStateVersion, put, commit })` 返回 `{ save(payload), isBusy() }`，`save` 兑现为设置对象（已应用）或 `undefined`（会话已失效），当前会话请求失败则拒绝；`createCheckinCoordinator.saveSettings({ enabled, scheduleStart, scheduleEnd, timezone })` 通过注入的 `writeSettings(payload)` 委托它；`renderCheckinScheduleMeta()` 仅更新今日计划和生效时区。

- [ ] **1. 写失败测试**。以 `checkin range form validates endpoints and keeps boundary minutes` 替换旧数组解析用例：`00:00/23:59`、`08:30/08:30` 合法，空串、空格、`8:30`、`24:00`、`12:60` 及逆序断言抛出绑定对应翻译键的错误。原 coordinator 用例断言仅发送新写字段（不含旧列表/今日计划字段），并保留原站点保存、冲突、错误转发和日志覆盖。`checkin plan display updates without rewriting schedule drafts` 断言两个 `type=time` 输入、计划节点和四语标签/验证文案存在，普通轮询跨日更新 `08:47`/`—` 时两端草稿不变。

  `checkin settings saves reject stale state and serialize PUTs`：用现有 `vm` 方式加载页面的实际保存、读状态、版本判定和计划渲染函数；只 stub DOM 周边渲染及 HTTP transport；`deferred` 手动释放，每场景有测试超时，不用睡眠或重复轮询。
  - 分别真实调用 `saveCleanupSettings`、通用 `saveSettings`：用无显式签到时区的两个 fixture（清理继承、清理为空时用量继承），先发旧 `reloadState(false)` GET，再让 PUT 返回 `08:47` 与新生效时区，断言响应一到即更新状态/计划/时区，草稿不变；最后释放旧 GET，断言不会回退。另覆盖刷新全页的 `reloadEverything` 旧 GET 也不能回写设置。
  - 重叠调用通用保存与 `clearGlobalProxy`：A 响应未释放时，实际 transport 只发 A；A 返回后才发 B，B 用调用时的 `global_proxy:''`；B 返回后最终设置、代理状态及计划为 B，A 无晚到写入。A 返回 400 的子例断言报错保留且 B 仍可发送、提交。签到保存继续经同一写入器，确认不在 coordinator 二次赋值。
  - A 正在请求、B 在旧会话排队时切换实际会话代数，再在新会话提交 C；A 延迟完成前 C 不发送，A 的结果和 B 都不改变新会话状态/DOM、不触发成功提示，B 从未发出，随后 C 才发并提交。A 回旧 401 的子例也不得登出新会话。
- [ ] **2. 验证红灯**。`node --test ./web/checkin.test.mjs`，预期旧控件/发送字段不符，且旧 GET 能回退设置，两个请求能在第一笔未返回时并发发出，或旧会话响应仍写入。
- [ ] **3. 最小实现**。两个有对应 label 的分钟输入（`checkinScheduleStart/End`，`type="time"`、`step="60"`），`checkinTodayPlan` 显示只读计划；使用既有布局、显式保存及 `zh-CN/zh-TW/en/ru` 字典。后端无计划显示 `—`，不从浏览器时间抽签或换算；配置表单保留 `08:00`~`11:00` 兜底。
  - 单一页面级设置写入器收口四个 PUT：签到 coordinator、`saveCleanupSettings`、通用 `saveSettings`、`clearGlobalProxy`。页面只在一个 `commit` 回调赋值 `state.settings` 并立即调用 `renderCheckinScheduleMeta`；各入口仅在有效成功时保留原局部渲染/提示，签到保存完成不重灌起止输入。保留各表单验证、原 payload、清理/余额业务及站点令牌保存队列。
  - 入队即捕获 payload 和登录代数、计入排队数并提升状态版本；用同一 Promise 尾串行，等前一笔完整 HTTP 响应与处理结束才发送下一笔。HTTP 成功响应由后端设置事务提交后产生，因此同页后一笔不会先于前一笔应用，不以丢响应替代顺序控制。发送前和收到响应后都检查会话代数；旧会话的未发请求直接跳过，在途请求继续等待、不主动 abort、不重置队尾，新会话保存仍接同一尾部；旧请求成功或失败均不回写、不提示，也不登出新会话。`finally` 计数减一并再提升版本，单笔失败不能毒化队尾。网络失败保留原错误、不重试、不宣称提交结果，随后读取以服务器实际状态为准；不做跨标签页协调。
  - `reloadState` 和 `reloadEverything` 在请求前与应用响应前同时核对写入器忙态、既有签到忙态和状态版本，保存前已发的旧读因版本变化失效，排队期间也不发读；捕获登录代数，旧会话响应及错误不得传到当前会话。保留登录初读的 `createSessionLoginRunner` 代数保护；供应商保存后的 `/state` 局部刷新只读签到站点/进度，不回写 `settings`，不接入队列。`renderCheckinScheduleMeta` 用于设置写入、签到配置初始化与普通轮询；不因计划刷新调用重灌输入的 `renderCheckinSettings`。
- [ ] **4. 验证绿灯**。`node --test ./web/checkin.test.mjs`，当前文件全部通过、exit 0；局部相邻回归 `node --test ./web/provider_names.test.mjs`，既有状态版本、会话和清理用例通过、exit 0。

### Task 4：刷新拒绝的安全翻译与独立会话指引

**Files:** `checkin.go:174`、`checkin.go:473`（后者只核实，不改刷新分类）；`web/index.html:567`（另三套 `895`/`1223`/`1551`）、`web/index.html:3628`、`web/index.html:4944`；测试 `checkin_test.go:156`、`web/checkin.test.mjs:411`、`plugin_test.go:537`；更新 `README.md:29`、`README_CN.md:30` 独立会话提示。

**Produces:** 持久错误码 `checkin_refresh_token_rejected` 对应 `checkin.refreshTokenRejected`；字段旁提示 `checkin.refreshTokenPrivateHint`。原 `checkinStatusTokenExpired` 以及相关凭据清理/恢复逻辑不变。

- [ ] **1. 写失败测试**。扩展 `TestCheckinRefreshFailures`：刷新 HTTP 400/401 各只请求一次，返回 `token_expired`，`Error` 精确为 `checkin_refresh_token_rejected`，回显 fixture Bearer、刷新令牌和 URL 用户名密码均不出现在错误/消息；非 400/401 仍为 `failed`、不同错误，不触发持久化；保留其他状态、超时、取消和重定向用例。扩展 `TestManagementCheckinRefreshTokenLifecycleAndRedaction`：走真实本地 `httptest` 刷新拒绝，断言卡片 `last_message` 和日志 `error` 为安全码，状态、日志和数据库文件无 fixture 秘密。不配置刷新令牌的普通登录 401 继续走原提示。`checkin refresh guidance translates four locales without exposing credentials` 断言密码输入旁引用提示键，四语无痕/隐私登录、复制后关窗、不要退出语义；现码和旧 `check-in refresh token expired (HTTP 400/401)` 在四语经 `formatCheckinDetail` 解析为各自字典值，卡片的 message 和日志的 error 两个调用均覆盖；未知详情及既有 ZZ 错误仍走原规则。
- [ ] **2. 验证红灯**。`go test . -count=1 -run '^Test(ManagementCheckinRefreshTokenLifecycleAndRedaction|CheckinRefreshFailures)$'` 和 `node --test ./web/checkin.test.mjs`，分别预期返回旧英文而非安全码、无新翻译/提示。
- [ ] **3. 最小实现**。只把刷新专用的 `expired` 分支改成固定码，不含上游 body、URL 或凭据；不触碰 `refreshCheckinTokens` 的分类、重试、重定向或持久轮换。前端 `checkinMessageKey` 对固定码及历史旧句映射同一键，保持详情调用与逃逸路径；提示位于既有刷新令牌输入旁。简中用「请在无痕/隐私窗口登录站点获取刷新令牌，复制后直接关闭窗口，不要点击退出登录。」和「刷新令牌可能因网页重新登录而失效，或已过期；请在无痕/隐私窗口重新获取。」繁中、英文、俄文保留同义与直接关窗要求；不要作刷新成功或自动重新登录承诺。
- [ ] **4. 验证绿灯**。重复步骤 2 两条命令，exit 0；局部回归 `go test . -count=1 -run 'Test(Checkin(Refresh|Rotation|Sanitizes)|ManagementCheckin)'` 与 `node --test ./web/checkin.test.mjs`，exit 0。

## 项目收尾

- 全部 Task 完成后，主视口运行 `go test ./...`、`go test ./.github/scripts`、`node --test ./web/provider_names.test.mjs ./web/checkin.test.mjs`；按 CI 再跑 `go vet ./...`、`go vet ./.github/scripts`。只有新 exit 0 证据齐备后，带实际 `git diff` 派最终 reviewer；整改重测后由同一审查员复核。
- 全票 PASS 后检查 README/API/UI 说明同步及实际暂存范围。`git check-ignore -v -- docs/spec-checkin-random-window.md` 已确认命中 `.gitignore:11`，`git ls-files --stage` 当前无记录；按正式工单只对这一个 Spec 执行 `git add -f -- docs/spec-checkin-random-window.md`，不改 `.gitignore`。仅暂存本工单的方案、规格、源码、对应测试与 README；核对 `git diff --cached --name-only`、`git diff --cached --check`，最终一次本地提交，不推送。
