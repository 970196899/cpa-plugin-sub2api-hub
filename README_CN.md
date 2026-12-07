# CPA Sub2API Hub

[English](./README.md)

这是一个 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 原生插件。它通过 CPA Management API 读取静态 AI 供应商，并对用户标记为 Sub2API 的供应商探测和记录余额、额度、用量与计费倍率，不修改 CPA 源码。插件使用独立标识 `sub2api-hub`，可与官方原版 `sub2api-balance` 并存互不冲突。

## 功能

- 从 CPA 七类静态 AI 供应商中读取 Base URL 和 API Key。
- 并行请求 `GET /v8/management/config` 解析 `api-keys.*` 真实供应商分组名称：优先按「来源类型 + `auth_index`」精确匹配，缺省时按「来源类型 + `base-url` + `api-key`」兜底，同组多有效 Key 自动追加 `#1` / `#2` 后缀；旧版 CPA 不支持该接口时静默降级不阻断；对已保存到插件数据库的旧名称，自动通过 `POST /v0/management/sub2api-hub/providers/names` 同步更新。
- 由用户选择哪些供应商属于 Sub2API，只探测已选择项。
- 请求 `GET <base-url>/v1/usage`，支持钱包、限额、订阅、余额为零和不限额响应，并完整保存额度、限速、Token、费用、每日用量和模型统计。仅 HTTP 404 时可用同站已保存的网页凭据兜底查询 `/api/v1/auth/me`；网页余额按实际 USD 金额显示，负数（含 `-1`）不表示不限额。
- 可配置每日明细天数、模型统计日期范围和每日统计时区，并在历史记录中保留当次查询范围。
- 补充请求 `GET <base-url>/v1/sub2api/billing`，展示 Token 组倍率、用户倍率、最终倍率、峰值计费窗口和时区；billing 不可用时不影响余额刷新。
- 支持单项刷新和并发批量刷新，并可配置并发数及超时时间。
- 支持供应商专属代理和插件全局代理，协议包括 HTTP、HTTPS、SOCKS5、SOCKS5H。
- 可启用定时刷新，默认周期为 60 分钟。
- 供应商勾选后立即保存；额度监控与供应商配置使用独立的页内标签。
- 可选择在当前浏览器记住 Management Key，并设置 3 天、7 天、30 天、90 天或永不过期；下次打开时自动登录。
- 使用 SQLite 持久化设置、加密凭据、刷新批次、完整探测结果和历史记录。
- 持久化目录默认位于插件旁，也可通过 `data-dir` 设置为自定义位置。
- 页面跟随 CPA Management Center 的白天、黑夜和自动主题。
- 页面跟随 CPA Manager Plus 的语言配置，支持简体中文、繁体中文、英语和俄语。

CPA 当前不允许插件向原有首页仪表盘注入卡片，因此余额展示在插件自己的 Management Center 页面中。

## 每日签到

1. 在「供应商配置」勾选供应商，然后打开「每日签到」。相同协议、主机和有效端口的供应商共用一个签到站点及其登录令牌、刷新令牌。
2. 在卡片中填入网页登录 Bearer 令牌或「刷新令牌（可选）」（`refresh_token`），仅填刷新令牌也能签到。两类令牌均以 AES-256-GCM 加密存入插件数据库，保存后页面只显示掩码。为与日常网页登录隔离，请在无痕或隐私窗口获取刷新令牌，复制后直接关闭窗口，不要点击退出登录。
3. 开关切换立即保存；两类令牌在粘贴、回车或失焦时自动保存并清空明文，留空不会误清已存值，清除需点对应按钮。保存失败会恢复最新输入供重试。「立即签到」和「一键全部签到」会等待未完成的保存。勾选「参与一键/定时签到」即可加入批量与定时巡检。页面依次自动识别星驰、青象、Chat、ZZ、OpenMinds 五种协议，后端保留 `protocol_mode` 供旧客户端使用。
4. 开启定时签到并保存后，插件每天在设定区间（默认 `08:00`～`11:00`）内随机选取一个分钟，统一对合格站点发起一轮签到。页面显示今日计划和自动签到触发状态：已触发时显示精确时间，旧记录缺少时间时标为未知；今日未触发时显示最近自动触发时间或暂无记录。同日重启不会重抽。签到时区留空时依次沿用数据清理时区、用量统计时区、服务器本地时区，状态日期由该生效时区决定。

在签到或网页余额兜底时，登录令牌为空或请求返回 `401` 且已配置刷新令牌，才向 `POST /api/v1/auth/refresh` 续期，单次查询至多一次。同站请求合并在途续期，后台轮换不得覆盖已成功保存的手工令牌编辑或清除；余额续期仅更新凭据，保留签到状态。成功后先独立保存新登录令牌及可选的新刷新令牌，再重试原请求；后续签到失败也不回滚新令牌。刷新接口返回 `400/401` 判为令牌过期，定时巡检暂停到任一令牌更新；`5xx`、超时或网络错误记为失败并保留原刷新令牌，后续可再试。不做后台预刷新或账号密码登录。

每个自然日最多启动一轮自动签到，批次启动即消耗当日轮次，与手动签到独立。手动请求的站点如果在本分钟全部手动执行过，接口返回 `409`，下一分钟可以再试。未配置刷新令牌时，登录请求 `401` 沿用原有过期处理。签到成功后会刷新该站点关联供应商的余额。最近记录保留全站最新 500 条，可按站点筛选。

## 插件商店安装

在 CLIProxyAPI 插件商店中添加以下商店源 URL，即可一键安装与升级 **Sub2API Hub**：

```text
https://raw.githubusercontent.com/970196899/cpa-plugin-sub2api-hub/main/registry.json
```

`sub2api-hub` 使用独立的管理路由、数据目录、数据库文件名及浏览器本地存储键，与原版 `sub2api-balance` 插件完全隔离，可同时安装共存。

## 手动安装

从 [Releases](https://github.com/970196899/cpa-plugin-sub2api-hub/releases) 下载与 CPA 主机平台对应的压缩包，把动态库放到 CPA 插件发现目录。不要修改动态库文件名，因为 CPA 会从文件名推导插件 ID：

```text
plugins/windows/amd64/sub2api-hub.dll
plugins/linux/amd64/sub2api-hub.so
plugins/darwin/arm64/sub2api-hub.dylib
```

在 CPA 中启用插件：

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    sub2api-hub:
      enabled: true
      priority: 1
      data-dir: ""
```

然后从 CPA Management Center 的插件菜单打开 `Sub2API Hub`。从 CPA 自带 Manager 打开时使用 CPA Management Key，从 CPA Manager Plus 打开时使用 Manager Plus Admin Key。勾选“记住 Management Key”后可选择 3 天、7 天、30 天、90 天或永不过期，默认 7 天；验证成功后，Key 和到期时间会以明文 JSON 保存在当前站点 origin 的浏览器 LocalStorage 中。到期、鉴权失败或执行“退出并忘记 Key”都会清除记录。`8317` 与 `8337` 属于不同 origin，因此分别记忆。此过期机制只控制浏览器本地保留时间，不改变 CPA 或 Manager Plus 密钥本身的有效期。

## 持久化位置

插件提供 `data-dir` 字符串配置项。空值通过操作系统模块 API 定位当前已加载的动态库，并使用它旁边的 `cpa-plugin-sub2api-hub-data` 目录，不使用 CPA 工作目录，也不使用 `os.Executable()`。

例如动态库位于：

```text
plugins/windows/amd64/sub2api-hub.dll
```

默认数据写入它旁边：

```text
plugins/windows/amd64/cpa-plugin-sub2api-hub-data/
├── sub2api-hub.db
├── sub2api-hub.db-wal
├── sub2api-hub.db-shm
└── master.key
```

`data-dir` 设置为绝对路径时直接使用该路径；设置为相对路径时，以插件动态库所在目录为基准解析。Docker 中必须填写容器内可见的路径并映射对应卷，不能填写未挂载的 Windows 宿主机路径。修改路径会切换到目标目录中的独立数据集，插件不会自动移动或删除原目录；需要保留现有数据时，应先停止 CPA，再把数据库、WAL/SHM 文件和 `master.key` 一起复制到目标目录。

默认目录或自定义目录必须可写。Docker 部署时，应持久化整个插件目录，或把选定的数据目录单独挂载为可写卷。备份时必须同时备份数据库和 `master.key`，丢失主密钥后无法恢复加密凭据。

API Key 和包含认证信息的代理 URL 使用 AES-256-GCM 加密；首次启动时生成随机 32 字节 `master.key`。插件 API 只返回脱敏后的 Key 和代理提示。

## 代理规则

代理优先级固定为：

```text
供应商专属代理 > 插件全局代理 > 直连
```

支持 `http`、`https`、`socks5` 和 `socks5h` URL。插件不会继承环境变量或 CPA 的全局代理配置。

## Management API

以下精确路由由 CPA 原生 Management Key 中间件保护：

浏览器通过 `Authorization: Bearer <management-key>` 发送密钥。以下插件专属路由既可由 CPA 自带 Manager 直接访问，也可经 CPA Manager Plus 代理访问。

```text
GET  /v0/management/sub2api-hub/state
PUT  /v0/management/sub2api-hub/settings
PUT  /v0/management/sub2api-hub/providers
POST /v0/management/sub2api-hub/providers/names
POST /v0/management/sub2api-hub/refresh
GET  /v0/management/sub2api-hub/history
POST /v0/management/sub2api-hub/cleanup
PUT  /v0/management/sub2api-hub/checkin/site
POST /v0/management/sub2api-hub/checkin/run
GET  /v0/management/sub2api-hub/checkin/logs
```

未认证的资源路由只返回要求输入 Management Key 的页面外壳：

```text
GET /v0/resource/plugins/sub2api-hub/open
```

## 构建与测试

需要 Go 1.26+、CGO、目标平台对应的 C 编译器以及 **Node.js 24+**（用于运行 `make test` 中的前端单元测试）。

```bash
make test
make vet
make build
make package VERSION=0.3.3.7
```

每个发布压缩包的根目录只包含一个动态库，并生成对应 SHA-256 文件。推送 `v*` 标签后，GitHub Actions 会为 Linux、macOS、Windows 和 FreeBSD 构建并创建 GitHub Release。

## 致谢

本项目基于 `wi1shu` 开发的上游项目 [wi1shu7/cpa-plugin-sub2api-balance](https://github.com/wi1shu7/cpa-plugin-sub2api-balance)（MIT 许可证）进行独立分支与二次开发，特此致谢原作者的架构设计与基础实现。

## 许可证

[MIT](./LICENSE)
