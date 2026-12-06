# CPA Sub2API Hub

[中文文档](./README_CN.md)

A native [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that reads static AI providers from the CPA Management API and tracks balances, quotas, usage, and billing multipliers for providers selected as Sub2API instances. It does not modify CPA and uses an isolated plugin ID (`sub2api-hub`) so it can coexist alongside upstream `sub2api-balance`.

## Features

- Reads Base URL and API Key entries from seven CPA static provider types.
- Resolves real provider group names via `GET /v8/management/config` (`api-keys.*`) using `sourceType + auth_index` (falling back to `sourceType + base-url + api-key`), appends `#1` / `#2` suffixes when a group contains multiple active keys, silently degrades on older CPA versions without `/v8/management/config`, and automatically syncs updated display names via `POST /v0/management/sub2api-hub/providers/names`.
- Lets the user select only the providers backed by Sub2API.
- Queries `GET <base-url>/v1/usage`, handles wallet, quota-limited, subscription, zero-balance, and unlimited responses, and preserves quota, rate-limit, token, cost, daily-usage, and model statistics. Only an HTTP 404 can fall back to the same site's saved web credentials and `/api/v1/auth/me`; web balances retain signed USD amounts, including `-1`.
- Configures daily-detail days, the model-statistics date range, and the daily-statistics timezone, preserving each probe's query range in history.
- Supplements usage with `GET <base-url>/v1/sub2api/billing` to show token group, user, effective, and peak multipliers plus the peak billing window and timezone; billing unavailability does not fail a balance refresh.
- Refreshes one provider or all selected providers with configurable concurrency and timeout.
- Supports per-provider and global HTTP, HTTPS, SOCKS5, and SOCKS5H proxies.
- Optionally refreshes balances on a fixed delay, defaulting to 60 minutes.
- Saves provider selections immediately and separates monitoring from provider configuration with in-page tabs.
- Can remember the Management Key for 3, 7, 30, or 90 days, or indefinitely, and sign in automatically on the next visit.
- Persists settings, encrypted credentials, batches, complete probe responses, and history in SQLite.
- Stores data beside the plugin by default and supports a custom location through `data-dir`.
- Matches the CPA Management Center light and dark themes.
- Follows the CPA Manager Plus language setting and supports Simplified Chinese, Traditional Chinese, English, and Russian.

CPA cannot place plugin-owned cards on its existing home dashboard. Balances are shown on this plugin's own Management Center page.

## Daily check-in

Select providers in **Provider Configuration**, then open **Daily Check-in**. Providers with the same scheme, host, and effective port share one site and its login and refresh tokens. Enter either a web login Bearer token or an optional refresh token (`refresh_token`); a refresh token alone is sufficient. Both are encrypted with AES-256-GCM, and the page only shows masked hints after saving. To keep your usual web session separate, sign in through a private window, copy the refresh token, then close the window without signing out.

Site switches save immediately. Token fields automatically save on paste, Enter, or blur, then clear their plaintext; leaving a field blank preserves the saved value. Separate clear buttons remove each token. Failed saves restore the latest input for retry. **Check in now** and **Check in all** wait for pending inputs to save before starting. Enable a site to include it in bulk and scheduled runs. Detection tries Xingchi, Qingxiang, Chat, ZZ, then OpenMinds automatically; the backend still accepts `protocol_mode` for older clients.

Enable scheduled check-in to run one batch of eligible sites at a randomly selected minute each day within your configured window (default `08:00` to `11:00`). The page shows today's planned time, which is retained across restarts. A blank check-in timezone inherits the cleanup timezone, then the usage timezone, then server local time. A successful check-in refreshes the balances of the linked providers. The log retains the latest 500 records across all sites.

During check-in or a web balance fallback, an absent login token or an HTTP `401` triggers at most one `POST /api/v1/auth/refresh` when a refresh token is configured. Requests for the same site share in-flight refreshes, and a background rotation cannot overwrite saved manual token edits or clears. Balance refreshes only update credentials and preserve check-in status. The new login token and any rotated refresh token are persisted before retrying the original request, even if check-in later fails. Refresh HTTP `400/401` marks the tokens expired and pauses scheduled attempts until either token is updated; `5xx`, timeouts, and network failures retain the original refresh token for later attempts. There is no background refresh polling or password login.

Starting a scheduled batch consumes the day's automatic run, independently of manual check-ins. If all requested sites have already been run manually in the current minute, a manual request returns `409`; it can be retried the next minute. Without a refresh token, login HTTP `401` keeps the existing expired-token behavior.

## Plugin Store

Add this registry URL in the CLIProxyAPI Plugin Store to install and update **Sub2API Hub** directly:

```text
https://raw.githubusercontent.com/970196899/cpa-plugin-sub2api-hub/main/registry.json
```

Because `sub2api-hub` uses its own routes, data directory, database file, and browser storage key, it runs independently without conflicting with the upstream `sub2api-balance` plugin.

## Manual Install

Download the archive for the CPA host platform from [Releases](https://github.com/970196899/cpa-plugin-sub2api-hub/releases) and place the dynamic library in CPA's plugin discovery directory. Keep the library name unchanged because CPA derives the plugin ID from it:

```text
plugins/windows/amd64/sub2api-hub.dll
plugins/linux/amd64/sub2api-hub.so
plugins/darwin/arm64/sub2api-hub.dylib
```

Enable the plugin in CPA:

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

Open `Sub2API Hub` from the CPA Management Center plugin menu. Use the CPA Management Key in CPA's built-in Manager, or the Manager Plus Admin Key when the page is opened through CPA Manager Plus. When “Remember Management Key” is selected, the key can be retained for 3, 7, 30, or 90 days, or indefinitely; 7 days is the default. After successful validation, the key and expiration time are stored as plaintext JSON in LocalStorage for the current site origin. Expiration, authentication failure, or “Sign out and forget key” removes the record. Ports `8317` and `8337` have different origins and therefore remember keys independently. This expiration only controls browser storage and does not change the underlying CPA or Manager Plus key lifetime.

## Persistence

The plugin exposes a string `data-dir` setting. An empty value resolves its loaded dynamic-library path with the operating-system module API and uses the adjacent `cpa-plugin-sub2api-hub-data` directory. It never uses the CPA working directory or `os.Executable()`.

For this library:

```text
plugins/windows/amd64/sub2api-hub.dll
```

the default data directory is beside it:

```text
plugins/windows/amd64/cpa-plugin-sub2api-hub-data/
├── sub2api-hub.db
├── sub2api-hub.db-wal
├── sub2api-hub.db-shm
└── master.key
```

An absolute `data-dir` is used directly. A relative value is resolved from the plugin library directory. In Docker, specify a container-visible path and mount the corresponding volume; an unmounted Windows host path is not valid inside the container. Changing the setting switches to the independent dataset at the target path. The plugin does not move or delete the old directory. To retain existing data, stop CPA first and copy the database, WAL/SHM files, and `master.key` together.

The default or custom directory must be writable. In Docker, persist the plugin directory or mount the selected data directory as a writable volume. Back up the database and `master.key` together; encrypted credentials cannot be recovered without that key.

API Keys and authenticated proxy URLs are encrypted with AES-256-GCM. The random 32-byte `master.key` is created on first startup. API responses expose only masked key and proxy hints.

## Proxy Rules

The effective proxy is selected in this order:

```text
provider proxy > plugin global proxy > direct connection
```

Supported URL schemes are `http`, `https`, `socks5`, and `socks5h`. The plugin does not inherit environment or CPA global proxy variables.

## Management API

CPA protects these exact routes with its native Management Key middleware:

The browser sends the key as `Authorization: Bearer <management-key>`. These plugin-owned routes work both directly through CPA's built-in Manager and through the CPA Manager Plus proxy.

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

The unauthenticated browser resource only serves the login shell:

```text
GET /v0/resource/plugins/sub2api-hub/open
```

## Build and Test

Go 1.26+, CGO, a C compiler for the target platform, and **Node.js 24+** (for frontend unit tests in `make test`) are required.

```bash
make test
make vet
make build
make package VERSION=0.3.3.6
```

Release archives contain one dynamic library at the zip root and a matching SHA-256 file. Tags matching `v*` trigger GitHub Actions builds for Linux, macOS, Windows, and FreeBSD, followed by a GitHub Release.

## Upstream Attribution

This project is forked from and built upon [wi1shu7/cpa-plugin-sub2api-balance](https://github.com/wi1shu7/cpa-plugin-sub2api-balance) by `wi1shu` (MIT License). Thanks to the upstream author for the original plugin architecture and implementation.

## License

[MIT](./LICENSE)
