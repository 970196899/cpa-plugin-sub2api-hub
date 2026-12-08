package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPluginRegistration(t *testing.T) {
	raw, err := handlePluginMethod(nil, methodPluginRegister, []byte(`{"schema_version":2}`))
	if err != nil {
		t.Fatalf("handlePluginMethod(register) error = %v", err)
	}
	var registration registrationResult
	decodeEnvelopeResult(t, raw, &registration)
	if registration.SchemaVersion != rpcSchemaVersion || !registration.Capabilities.ManagementAPI {
		t.Fatalf("registration = %+v", registration)
	}
	if registration.Metadata.Name != pluginName || registration.Metadata.Version != pluginVersion || registration.Metadata.GitHubRepository != pluginRepository {
		t.Fatalf("metadata = %+v", registration.Metadata)
	}
	if len(registration.Metadata.ConfigFields) != 1 {
		t.Fatalf("ConfigFields = %#v, want data directory field", registration.Metadata.ConfigFields)
	}
	field := registration.Metadata.ConfigFields[0]
	if field.Name != dataDirConfigKey || field.Type != "string" || field.EnumValues == nil || field.Description == "" {
		t.Fatalf("ConfigFields[0] = %#v", field)
	}
}

func TestDataDirFromLifecycle(t *testing.T) {
	request, err := json.Marshal(lifecycleRequest{SchemaVersion: rpcSchemaVersion, ConfigYAML: []byte("enabled: true\npriority: 1\ndata-dir: ../persistent/sub2api\n")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := dataDirFromLifecycle(request)
	if err != nil {
		t.Fatalf("dataDirFromLifecycle() error = %v", err)
	}
	if got != "../persistent/sub2api" {
		t.Fatalf("dataDirFromLifecycle() = %q", got)
	}
	if got, err = dataDirFromLifecycle([]byte(`{"schema_version":2}`)); err != nil || got != "" {
		t.Fatalf("dataDirFromLifecycle(default) = %q, %v", got, err)
	}
	for _, invalid := range [][]byte{
		[]byte(`{"schema_version":`),
		mustLifecycleRequest(t, "data-dir: [invalid]\n"),
	} {
		if _, errInvalid := dataDirFromLifecycle(invalid); errInvalid == nil {
			t.Fatalf("dataDirFromLifecycle(%q) error = nil", invalid)
		}
	}
}

func TestConfigureRuntimeSwitchesDataDirectory(t *testing.T) {
	shutdownRuntime()
	root := t.TempDir()
	t.Cleanup(shutdownRuntime)
	modulePath := filepath.Join(root, "plugins", "sub2api-hub.so")
	firstRequest := mustLifecycleRequest(t, "data-dir: first-data\n")
	if err := configureRuntimeAt(modulePath, firstRequest); err != nil {
		t.Fatalf("configureRuntimeAt(first) error = %v", err)
	}
	runtimeMu.Lock()
	firstApp, firstDir := runtimeApp, runtimeDir
	runtimeMu.Unlock()
	wantFirst, err := pluginDataDir(modulePath, "first-data")
	if err != nil {
		t.Fatal(err)
	}
	if firstApp == nil || firstDir != wantFirst || firstApp.dataDir != wantFirst {
		t.Fatalf("first runtime = app %p, dir %q", firstApp, firstDir)
	}
	if err = configureRuntimeAt(modulePath, firstRequest); err != nil {
		t.Fatalf("configureRuntimeAt(same) error = %v", err)
	}
	runtimeMu.Lock()
	sameApp := runtimeApp
	runtimeMu.Unlock()
	if sameApp != firstApp {
		t.Fatal("unchanged data-dir replaced the runtime")
	}

	secondDir := filepath.Join(root, "second-data")
	if err = configureRuntimeAt(modulePath, mustLifecycleRequest(t, "data-dir: "+secondDir+"\n")); err != nil {
		t.Fatalf("configureRuntimeAt(second) error = %v", err)
	}
	runtimeMu.Lock()
	secondApp, gotSecondDir := runtimeApp, runtimeDir
	runtimeMu.Unlock()
	if secondApp == nil || secondApp == firstApp || gotSecondDir != filepath.Clean(secondDir) {
		t.Fatalf("second runtime = app %p, dir %q", secondApp, gotSecondDir)
	}
	if errPing := firstApp.store.db.Ping(); errPing == nil {
		t.Fatal("previous runtime database is still open")
	}
}

func mustLifecycleRequest(t *testing.T, configYAML string) []byte {
	t.Helper()
	raw, err := json.Marshal(lifecycleRequest{SchemaVersion: rpcSchemaVersion, ConfigYAML: []byte(configYAML)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestManagementRegistrationUsesExactRoutes(t *testing.T) {
	if apiPathPrefix != "/sub2api-hub" {
		t.Fatalf("apiPathPrefix = %q, want Manager Plus-compatible plugin path", apiPathPrefix)
	}
	raw, err := handlePluginMethod(nil, methodManagementRegister, nil)
	if err != nil {
		t.Fatalf("handlePluginMethod(management.register) error = %v", err)
	}
	var registration managementRegistrationResponse
	decodeEnvelopeResult(t, raw, &registration)
	want := map[string]string{
		http.MethodGet + " " + apiPathPrefix + "/state":             "",
		http.MethodPut + " " + apiPathPrefix + "/settings":          "",
		http.MethodPut + " " + apiPathPrefix + "/providers":         "",
		http.MethodPost + " " + apiPathPrefix + "/providers/names":  "",
		http.MethodPost + " " + apiPathPrefix + "/provider-origins": "",
		http.MethodPost + " " + apiPathPrefix + "/refresh":          "",
		http.MethodGet + " " + apiPathPrefix + "/history":           "",
		http.MethodPost + " " + apiPathPrefix + "/cleanup":          "",
		http.MethodPut + " " + apiPathPrefix + "/checkin/site":      "",
		http.MethodPost + " " + apiPathPrefix + "/checkin/run":      "",
		http.MethodGet + " " + apiPathPrefix + "/checkin/logs":      "",
	}
	if len(registration.Routes) != len(want) {
		t.Fatalf("route count = %d, want %d", len(registration.Routes), len(want))
	}
	for _, route := range registration.Routes {
		key := route.Method + " " + route.Path
		if _, found := want[key]; !found {
			t.Fatalf("unexpected route %q", key)
		}
		delete(want, key)
	}
	if len(registration.Resources) != 1 || registration.Resources[0].Path != resourcePath || registration.Resources[0].Menu != pluginMenu {
		t.Fatalf("resources = %+v", registration.Resources)
	}
}

func TestResourcePageRequiresLoginAndTracksCPATheme(t *testing.T) {
	response := handleManagement(nil, managementRequest{Method: http.MethodGet, Path: resourceFullPath})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resource status = %d", response.StatusCode)
	}
	body := string(response.Body)
	for _, required := range []string{
		"请输入 Management Key",
		"记住 Management Key",
		`id="rememberExpiryField"`,
		`<option value="3" data-i18n="login.days3">3 天</option>`,
		`<option value="7" data-i18n="login.days7" selected>7 天</option>`,
		`<option value="30" data-i18n="login.days30">30 天</option>`,
		`<option value="90" data-i18n="login.days90">90 天</option>`,
		`<option value="never" data-i18n="login.never">永不过期</option>`,
		"localStorage.setItem(KEY_STORAGE, JSON.stringify(stored))",
		"const stored = {version:KEY_STORAGE_VERSION,key,expires_at:expiresAt}",
		"Date.now() >= expiresAt",
		"旧版或无效的已保存 Key 已清除",
		"const remembered = readRememberedKey();",
		"await login(remembered.key,true,remembered.expiresAt)",
		"退出并忘记 Key",
		"额度监控",
		"供应商配置",
		`id="monitorPage"`,
		`id="configPage"`,
		`id="bootView" class="boot-screen"`,
		`id="loginView" class="login hidden"`,
		"showLogin(remembered?.expired ? t('error.rememberedExpiredPrompt') : remembered?.invalid ? t('error.rememberedInvalid') : '')",
		"el('bootView').classList.add('hidden')",
		"min-height:100dvh",
		`id="clearGlobalProxy" class="btn btn-danger" type="button"`,
		`site-proxy-clear`,
		`id="autoRefresh" type="checkbox"`,
		`id="intervalField"`,
		"el('intervalField').classList.toggle('hidden', !el('autoRefresh').checked)",
		`id="usageDays" type="number" min="1" max="90" required`,
		`id="usageStartDate" type="text" inputmode="numeric" maxlength="10" autocomplete="off" spellcheck="false" pattern="[0-9]{4}-[0-9]{2}-[0-9]{2}" placeholder="YYYY-MM-DD"`,
		`id="usageEndDate" type="text" inputmode="numeric" maxlength="10" autocomplete="off" spellcheck="false" pattern="[0-9]{4}-[0-9]{2}-[0-9]{2}" placeholder="YYYY-MM-DD"`,
		`id="usageTimezone" type="text"`,
		`id="retryCount" type="number" min="0" max="5"`,
		"retry_count:retryCount",
		"state?.active_batch ? 1500 : 30000",
		"batch.retrying",
		"account_cost:'field.accountCost'",
		`class="query-groups"`,
		`legend data-i18n="section.dailyUsage"`,
		`legend data-i18n="section.modelStats"`,
		"const isISODate = value => {",
		"error.usageDateFormat",
		"usage_days:usageDays",
		"usage_start_date:usageStartDate",
		"usage_end_date:usageEndDate",
		"usage_timezone:usageTimezone",
		"usageQueryMetadata(snapshot.usage_query,'daily')",
		"usageQueryMetadata(snapshot.usage_query,'model')",
		`class="detail-query-meta"`,
		"billingHTML(snapshot.billing,snapshot.billing_error)",
		"formatMultiplier(billing.effective_rate_multiplier)",
		"setSiteSelection",
		"将删除该供应商的已保存探测历史",
		"state.providers = response.providers || []",
		"daily_usage",
		"model_stats",
		"rate_limits",
		"subscription",
		"cli-proxy-theme",
		"data-theme",
		"MutationObserver",
		"prefers-color-scheme",
		"--shadow:0 1px 2px #2428300a",
		"--bg-secondary:#15171b",
		"--tab-active:transparent",
		"--monitor-card:color-mix(in srgb,var(--app-surface,#1b1e23) 28%,#1b1e23 72%)",
		"--monitor-head:color-mix(in srgb,var(--app-surface-muted,#22262c) 28%,#22262c 72%)",
		"--monitor-border:color-mix(in srgb,var(--app-border,#30363f) 28%,#30363f 72%)",
		"--shadow:0 1px 2px #090b0f66",
		"--radius-md:6px",
		"/v0/management/sub2api-hub",
		"/v8/management/config",
		"// @provider-name-helpers:start",
		"// @provider-name-helpers:end",
		"// @checkin-helpers:start",
		"// @checkin-helpers:end",
		`id="checkinTab"`,
		`id="checkinPage"`,
		`id="checkinRunAll"`,
		`id="checkinAutoEnabled"`,
		`id="checkinScheduleStart" type="time"`,
		`id="checkinScheduleEnd" type="time"`,
		`id="checkinTodayPlan"`,
		`id="checkinTimezone"`,
		"/checkin/site",
		"/checkin/run",
		"/checkin/logs",
		"AbortController",
		"pendingNameOverrides",
		"providerStateVersion",
		"activeNameSyncToken",
		"/providers/names",
		"headers.set('Authorization', 'Bearer ' + managementKey)",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("resource page does not contain %q", required)
		}
	}
	if strings.Contains(body, "sessionStorage") {
		t.Fatal("resource page uses sessionStorage instead of the requested remembered key")
	}
	for _, removed := range []string{"保存标记", `id="saveProviders"`, `id="clearGlobalProxy" type="checkbox"`, `<details class="monitor-card" open`, "section.usageQuery", "usageQueryHTML(", "date-input-placeholder", "date-empty", `type="date"`, "syncDateInputs"} {
		if strings.Contains(body, removed) {
			t.Fatalf("resource page still contains obsolete interaction %q", removed)
		}
	}
	for _, forbidden := range []string{"/v0/management/plugins/sub2api-hub", "/v0/management/sub2api-balance", "X-Management-Key"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("resource page contains incompatible auth contract %q", forbidden)
		}
	}
	for _, obsoleteColor := range []string{"#151412", "#25221f", "#2c2824"} {
		if strings.Contains(body, obsoleteColor) {
			t.Fatalf("resource page still contains obsolete dark theme color %q", obsoleteColor)
		}
	}
	if response.Headers.Get("Content-Security-Policy") == "" {
		t.Fatal("resource page has no Content-Security-Policy")
	}
	for _, request := range []managementRequest{
		{Method: http.MethodPost, Path: resourceFullPath},
		{Method: http.MethodGet, Path: "/v0/resource/plugins/other/open"},
		{Method: http.MethodGet, Path: resourceFullPath + "/extra"},
	} {
		if got := handleManagement(nil, request); got.StatusCode != http.StatusNotFound {
			t.Fatalf("unexpected resource route %s %s returned %d", request.Method, request.Path, got.StatusCode)
		}
	}
}

func TestResourcePageUsesProviderMasterDetailMonitor(t *testing.T) {
	response := handleManagement(nil, managementRequest{Method: http.MethodGet, Path: resourceFullPath})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resource status = %d", response.StatusCode)
	}
	body := string(response.Body)
	for _, required := range []string{
		`id="monitorWorkspace" class="monitor-workspace"`,
		`id="providerRailList" class="provider-rail-list"`,
		`id="providerFilter" class="provider-filter" type="search"`,
		`id="providerSelect"`,
		`id="providerDetail" class="provider-detail"`,
		`id="cleanupTab" class="tab-button"`,
		`id="cleanupPage" class="tab-page hidden"`,
		`'cleanup-manual-provider'`,
		`'cleanup-auto-provider'`,
		`class="toolbar monitor-toolbar"`,
		`class="provider-detail-balance-label"`,
		`class="detail-section billing-section"`,
		"--monitor-border-strong:color-mix(",
		"--monitor-section:color-mix(",
		"--monitor-section-raised:color-mix(",
		"--monitor-section-accent:var(--monitor-section-raised)",
		"border:1px solid var(--monitor-border-strong)",
		"background:var(--monitor-section-accent)",
		".tabs>.tab-button:hover:not(:disabled)",
		".tabs>.tab-button:active:not(:disabled)",
		".tabs>.tab-button:focus-visible",
		".tabs>.tab-button[aria-selected=true]:hover:not(:disabled)",
		".summary-cell{min-width:0;padding:15px 18px",
		".definition-item{min-width:min(180px,100%);flex:1 1 180px;padding:13px 14px",
		"th,td{padding:11px 12px",
		"grid-template-columns:repeat(4,minmax(0,1fr))",
		"overflow:visible;background:var(--monitor-card)",
		"let selectedProviderID = '';",
		"let providerFilter = '';",
		"let monitorDetailMode = 'current';",
		"function selectMonitorSite(siteKey)",
		"function selectMonitorProvider(providerID)",
		"function refreshSite(siteKey)",
		"site-channel-tab",
		"function renderSelectedProvider(provider)",
		"async function loadProviderHistory(provider)",
		"requestID !== historyRequestID || selectedProviderID !== provider.id",
		"const railScrollTop = selectionChanged ? 0 : rail.scrollTop;",
		"visibleSites.length === sites.length",
		"el('providerFilter').addEventListener('input'",
		"container.querySelector('.provider-detail-content').scrollTop = detailScrollTop;",
		"el('providerSelect').addEventListener('change'",
		"@media(max-width:900px){.monitor-workspace{display:block",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("resource page does not contain master-detail monitor contract %q", required)
		}
	}
	for _, obsolete := range []string{
		`<details class="monitor-card"`,
		`data-mode="data"`,
		"const expandedProviderIDs = new Set()",
		"detail.addEventListener('toggle'",
		`id="historySection"`,
		"scrollIntoView({behavior:'smooth'",
		"height:clamp(620px",
		"provider-detail-content{min-width:0;min-height:0;flex:1;overflow:auto",
	} {
		if strings.Contains(body, obsolete) {
			t.Fatalf("resource page still contains obsolete monitor interaction %q", obsolete)
		}
	}
}

func TestResourcePageRerendersProviderControlsWhenRefreshStateChanges(t *testing.T) {
	response := handleManagement(nil, managementRequest{Method: http.MethodGet, Path: resourceFullPath})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resource status = %d", response.StatusCode)
	}
	body := string(response.Body)
	for _, required := range []string{
		"const batchWasActive = Boolean(state?.active_batch);",
		"const checkinWasActive = Boolean(state?.active_checkin);",
		"if (renderConfig || batchWasActive !== Boolean(state.active_batch) || checkinWasActive !== Boolean(state.active_checkin)) renderProviderConfig();",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("resource page does not contain refresh-state control update %q", required)
		}
	}
}

func TestResourcePageSupportsManagerLanguages(t *testing.T) {
	response := handleManagement(nil, managementRequest{Method: http.MethodGet, Path: resourceFullPath})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resource status = %d", response.StatusCode)
	}
	body := string(response.Body)
	const startMarker = `<script id="translations" type="application/json">`
	start := strings.Index(body, startMarker)
	if start < 0 {
		t.Fatal("resource page does not contain embedded translations")
	}
	start += len(startMarker)
	end := strings.Index(body[start:], "</script>")
	if end < 0 {
		t.Fatal("resource page translations are not closed")
	}
	var translations map[string]map[string]string
	if err := json.Unmarshal([]byte(body[start:start+end]), &translations); err != nil {
		t.Fatalf("decode translations: %v", err)
	}
	reference := translations["zh-CN"]
	if len(reference) == 0 {
		t.Fatal("Simplified Chinese translations are empty")
	}
	placeholderPattern := regexp.MustCompile(`\{[a-zA-Z0-9_]+\}`)
	expectedAccountCost := map[string]string{
		"zh-CN": "账户费用",
		"zh-TW": "帳戶費用",
		"en":    "Account cost",
		"ru":    "Стоимость аккаунта",
	}
	for _, language := range []string{"zh-CN", "zh-TW", "en", "ru"} {
		messages, ok := translations[language]
		if !ok {
			t.Fatalf("translations do not contain %q", language)
		}
		if len(messages) != len(reference) {
			t.Fatalf("%s translation count = %d, want %d", language, len(messages), len(reference))
		}
		if messages["field.accountCost"] != expectedAccountCost[language] {
			t.Fatalf("%s account cost translation = %q, want %q", language, messages["field.accountCost"], expectedAccountCost[language])
		}
		for key := range reference {
			if strings.TrimSpace(messages[key]) == "" {
				t.Fatalf("%s translation %q is empty", language, key)
			}
			referencePlaceholders := placeholderPattern.FindAllString(reference[key], -1)
			translatedPlaceholders := placeholderPattern.FindAllString(messages[key], -1)
			for _, placeholder := range append(referencePlaceholders, translatedPlaceholders...) {
				if strings.Count(reference[key], placeholder) != strings.Count(messages[key], placeholder) {
					t.Fatalf("%s translation %q has mismatched placeholder %q", language, key, placeholder)
				}
			}
		}
	}
	keyPattern := regexp.MustCompile(`(?:data-i18n(?:-placeholder|-aria)?="|\bt\(')([a-zA-Z0-9_.]+)`)
	for _, match := range keyPattern.FindAllStringSubmatch(body, -1) {
		if _, ok := reference[match[1]]; !ok {
			t.Fatalf("resource page uses unknown translation key %q", match[1])
		}
	}
	for _, required := range []string{
		"const LANGUAGE_STORAGE = 'cli-proxy-language';",
		"window.parent.document.documentElement.lang",
		"window.parent.localStorage.getItem(LANGUAGE_STORAGE)",
		"localStorage.getItem(LANGUAGE_STORAGE)",
		"attributeFilter:['lang']",
		"event.key === LANGUAGE_STORAGE",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("resource page does not contain language integration %q", required)
		}
	}
}

func TestManagementStateDoesNotExposeSecrets(t *testing.T) {
	checkinToken := "eyJ-super-secret-checkin-jwt-9999"
	var proxyServerURL string
	echoUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/user/checkin" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"checked_in":false}`))
		case r.URL.Path == "/api/v1/user/checkin" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"reward":2.5,"unit":"USD-` + checkinToken + `-proxy-password","status":"ok proxy-password","streak":"3 ` + checkinToken + `","message":"signed Bearer ` + checkinToken + ` via ` + proxyServerURL + ` and global-password"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer echoUpstream.Close()

	app := newTestApplication(t, &testProber{})
	providerProxy := "http://user:proxy-password@" + strings.TrimPrefix(echoUpstream.URL, "http://")
	proxyServerURL = providerProxy
	if _, err := app.replaceProviders(context.Background(), []ProviderInput{{
		SourceType: "openai-compatibility", SourceRef: "auth-1", Name: "provider",
		BaseURL: "http://sub2api.example.com", APIKey: "sk-super-secret", ProxyURL: &providerProxy,
	}}); err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	globalProxy := "http://global-user:global-password@127.0.0.1:7891"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{GlobalProxy: &globalProxy}); err != nil {
		t.Fatalf("updateSettings() error = %v", err)
	}

	stResp := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/state"})
	if stResp.StatusCode != http.StatusOK || !json.Valid(stResp.Body) {
		t.Fatalf("state response = %d %s", stResp.StatusCode, stResp.Body)
	}
	var st StateResponse
	if err := json.Unmarshal(stResp.Body, &st); err != nil || len(st.CheckinSites) != 1 {
		t.Fatalf("state decode = %+v, %v", st.CheckinSites, err)
	}
	siteID := st.CheckinSites[0].ID

	putBody, _ := json.Marshal(map[string]any{"site_id": siteID, "enabled": true, "token": checkinToken})
	putResp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/checkin/site", Body: putBody})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT checkin/site = %d %s", putResp.StatusCode, putResp.Body)
	}

	runBody, _ := json.Marshal(map[string]any{"site_ids": []string{siteID}})
	runResp := handleManagement(app, managementRequest{Method: http.MethodPost, Path: "/v0/management" + apiPathPrefix + "/checkin/run", Body: runBody})
	if runResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST checkin/run = %d %s", runResp.StatusCode, runResp.Body)
	}
	deadline := time.Now().Add(3 * time.Second)
	for app.activeCheckinStatus() != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	stResp2 := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/state"})
	logsResp := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/checkin/logs", Query: url.Values{"site_id": []string{siteID}}})
	if stResp2.StatusCode != http.StatusOK || logsResp.StatusCode != http.StatusOK {
		t.Fatalf("state/logs status = %d / %d", stResp2.StatusCode, logsResp.StatusCode)
	}

	secrets := []string{"sk-super-secret", "proxy-password", "global-password", checkinToken}
	for name, body := range map[string][]byte{
		"GET /state (before)": stResp.Body,
		"PUT /checkin/site":   putResp.Body,
		"POST /checkin/run":   runResp.Body,
		"GET /state (after)":  stResp2.Body,
		"GET /checkin/logs":   logsResp.Body,
	} {
		for _, secret := range secrets {
			if bytes.Contains(body, []byte(secret)) {
				t.Fatalf("%s exposes secret %q: %s", name, secret, body)
			}
		}
	}
	if !bytes.Contains(stResp2.Body, []byte(`"data_dir"`)) {
		t.Fatalf("state response does not expose data directory: %s", stResp2.Body)
	}
	assertFilesDoNotContain(t, app.dataDir, secrets)
}

func TestManagementCheckinRefreshTokenLifecycleAndRedaction(t *testing.T) {
	oldAccess, oldRefresh, newAccess, newRefresh := "management-old-access", "management-old-refresh", "management-new-access", "management-new-refresh"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/refresh" {
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"access_token": newAccess, "refresh_token": newRefresh}})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+newAccess {
			w.WriteHeader(401)
			return
		}
		if r.Method == "GET" {
			w.Write([]byte(`{"code":0,"data":{"checked_in":false}}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": strings.Join([]string{oldAccess, oldRefresh, newAccess, newRefresh}, " ")})
	}))
	defer server.Close()
	app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
	ctx := context.Background()
	if _, err := app.replaceProviders(ctx, []ProviderInput{{SourceType: "codex-api-key", SourceRef: "r", Name: "Site", BaseURL: server.URL, APIKey: "fixture-key"}}); err != nil {
		t.Fatal(err)
	}
	sites, err := app.store.checkinSiteViews(ctx)
	if err != nil || len(sites) != 1 {
		t.Fatal("missing site")
	}
	id := sites[0].ID
	put := func(patch map[string]any) managementResponse {
		patch["site_id"] = id
		body, _ := json.Marshal(patch)
		return handleManagement(app, managementRequest{Method: "PUT", Path: "/v0/management" + apiPathPrefix + "/checkin/site", Body: body})
	}
	// 旧客户端仍能设置协议，普通更新不得覆盖该选择。
	if resp := put(map[string]any{"protocol_mode": "zz"}); resp.StatusCode != 200 {
		t.Fatal("zz no longer accepted")
	}
	longRefresh := strings.Repeat("refresh-long-", 750)
	resp := put(map[string]any{"enabled": true, "refresh_token": longRefresh})
	if resp.StatusCode != 200 || bytes.Contains(resp.Body, []byte(longRefresh)) {
		t.Fatal("long refresh rejected or exposed")
	}
	var payload struct {
		Site CheckinSiteView `json:"site"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Site.RefreshTokenConfigured || payload.Site.ProtocolMode != "zz" || payload.Site.TokenConfigured {
		t.Fatalf("refresh-only view=%+v", payload.Site)
	}
	if resp := put(map[string]any{"protocol_mode": "invalid"}); resp.StatusCode != 400 {
		t.Fatal("invalid protocol accepted")
	}
	if resp := put(map[string]any{"protocol_mode": "auto", "token": oldAccess, "refresh_token": oldRefresh}); resp.StatusCode != 200 {
		t.Fatal("credentials rejected")
	}
	_, done, err := app.startCheckinWithDone(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	state, err := app.state(ctx)
	if err != nil || state.CheckinSites[0].LastStatus != "success" || state.CheckinSites[0].TokenHint != "****cess" || state.CheckinSites[0].RefreshTokenHint != "****resh" {
		t.Fatalf("rotation not applied: %+v %v", state.CheckinSites, err)
	}
	for _, path := range []string{"/state", "/checkin/logs"} {
		resp := handleManagement(app, managementRequest{Method: "GET", Path: "/v0/management" + apiPathPrefix + path})
		if resp.StatusCode != 200 {
			t.Fatal("read failed")
		}
		for _, secret := range []string{oldAccess, oldRefresh, newAccess, newRefresh, longRefresh} {
			if bytes.Contains(resp.Body, []byte(secret)) {
				t.Fatal("management response leaked credential")
			}
		}
	}
	resp = put(map[string]any{"refresh_token": ""})
	if resp.StatusCode != 200 {
		t.Fatal("clear failed")
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Site.RefreshTokenConfigured || !payload.Site.TokenConfigured {
		t.Fatal("refresh clear affected wrong token")
	}
	assertFilesDoNotContain(t, app.dataDir, []string{oldAccess, oldRefresh, newAccess, newRefresh, longRefresh})

	for _, status := range []int{0, http.StatusBadRequest, http.StatusUnauthorized} {
		name, expected := "login only", "check-in token expired (HTTP 401)"
		if status != 0 {
			name, expected = http.StatusText(status), "checkin_refresh_token_rejected"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" && status != 0 {
					w.WriteHeader(status)
				} else {
					w.WriteHeader(http.StatusUnauthorized)
				}
				_, _ = w.Write([]byte(oldAccess + " " + oldRefresh))
			}))
			defer server.Close()
			app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
			if _, err := app.replaceProviders(ctx, []ProviderInput{{SourceType: "codex-api-key", SourceRef: "rejection", Name: "Fixture", BaseURL: server.URL, APIKey: "fixture-key"}}); err != nil {
				t.Fatal(err)
			}
			sites, err := app.store.checkinSiteViews(ctx)
			if err != nil || len(sites) != 1 {
				t.Fatalf("fixture sites=%d err=%v", len(sites), err)
			}
			update := CheckinSiteUpdate{SiteID: sites[0].ID, ProtocolMode: ptrString("xingchi"), Token: &oldAccess}
			if status != 0 {
				update.RefreshToken = &oldRefresh
			}
			if _, err := app.updateCheckinSite(ctx, update); err != nil {
				t.Fatal(err)
			}
			_, done, err := app.startCheckinWithDone(ctx, []string{sites[0].ID})
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, done)
			for path, key := range map[string]string{"/state": "last_message", "/checkin/logs": "error"} {
				resp := handleManagement(app, managementRequest{Method: "GET", Path: apiPathPrefix + path})
				if resp.StatusCode != 200 || !bytes.Contains(resp.Body, []byte(`"`+key+`":"`+expected+`"`)) {
					t.Fatalf("%s: %d %s", path, resp.StatusCode, resp.Body)
				}
				if bytes.Contains(resp.Body, []byte(oldAccess)) || bytes.Contains(resp.Body, []byte(oldRefresh)) {
					t.Fatal("rejection leaked a credential")
				}
			}
			assertFilesDoNotContain(t, app.dataDir, []string{oldAccess, oldRefresh})
		})
	}
}

func TestManagementCheckinOpenMindsManualProtocol(t *testing.T) {
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		if r.URL.Path == "/claim/api/status" {
			w.Write([]byte(`{"enabled":true}`))
			return
		}
		if r.URL.Path == "/claim/api/daily" {
			w.Write([]byte(`{"amount":0}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
	if _, err := app.replaceProviders(t.Context(), []ProviderInput{{SourceType: "codex-api-key", SourceRef: "manual-openminds", Name: "Fixture", BaseURL: server.URL, APIKey: "fixture"}}); err != nil {
		t.Fatal(err)
	}
	sites, err := app.store.checkinSiteViews(t.Context())
	if err != nil || len(sites) != 1 {
		t.Fatalf("sites=%d err=%v", len(sites), err)
	}
	id := sites[0].ID
	body, _ := json.Marshal(map[string]any{"site_id": id, "protocol_mode": "openminds", "token": "web-fixture"})
	resp := handleManagement(app, managementRequest{Method: "PUT", Path: apiPathPrefix + "/checkin/site", Body: body})
	if resp.StatusCode != 200 {
		t.Fatalf("PUT openminds=%d %s", resp.StatusCode, resp.Body)
	}
	var saved struct {
		Site CheckinSiteView `json:"site"`
	}
	if err := json.Unmarshal(resp.Body, &saved); err != nil || saved.Site.ProtocolMode != "openminds" {
		t.Fatalf("saved=%+v err=%v", saved, err)
	}
	resp = handleManagement(app, managementRequest{Method: "GET", Path: apiPathPrefix + "/state"})
	var state StateResponse
	if err := json.Unmarshal(resp.Body, &state); err != nil || state.CheckinSites[0].ProtocolMode != "openminds" {
		t.Fatalf("readback=%s err=%v", resp.Body, err)
	}
	var mode string
	if err := app.store.db.QueryRow(`SELECT protocol_mode FROM checkin_sites WHERE id=?`, id).Scan(&mode); err != nil || mode != "openminds" {
		t.Fatalf("mode=%q err=%v", mode, err)
	}
	runBody, _ := json.Marshal(map[string]any{"site_ids": []string{id}})
	resp = handleManagement(app, managementRequest{Method: "POST", Path: apiPathPrefix + "/checkin/run", Body: runBody})
	if resp.StatusCode != 202 {
		t.Fatalf("run=%d %s", resp.StatusCode, resp.Body)
	}
	app.mu.RLock()
	var done <-chan struct{}
	if app.checkinActive != nil {
		done = app.checkinActive.done
	}
	app.mu.RUnlock()
	if done != nil {
		waitDone(t, done)
	}
	for _, want := range []string{"GET /claim/api/status", "POST /claim/api/daily"} {
		select {
		case got := <-requests:
			if got != want {
				t.Fatalf("request=%q want=%q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("request missing")
		}
	}
	select {
	case extra := <-requests:
		t.Fatalf("unexpected request %q", extra)
	default:
	}
}

func assertCheckinTriggerFields(t *testing.T, fields map[string]json.RawMessage, triggered bool, today, last string) {
	t.Helper()
	wantTriggered := "false"
	if triggered {
		wantTriggered = "true"
	}
	if string(fields["checkin_today_auto_triggered"]) != wantTriggered {
		t.Fatalf("today trigger=%s; want %s", fields["checkin_today_auto_triggered"], wantTriggered)
	}
	for key, want := range map[string]string{"checkin_today_auto_triggered_at": today, "checkin_last_auto_triggered_at": last} {
		raw, exists := fields[key]
		if want == "" {
			if exists {
				t.Fatalf("%s=%s; want absent", key, raw)
			}
		} else if string(raw) != `"`+want+`"` {
			t.Fatalf("%s=%s; want %q", key, raw, want)
		}
	}
}

func managementCheckinTriggerFields(t *testing.T, app *application) map[string]json.RawMessage {
	t.Helper()
	resp := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/state"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET state=%d %s", resp.StatusCode, resp.Body)
	}
	var state struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(resp.Body, &state); err != nil {
		t.Fatal(err)
	}
	return state.Settings
}

func TestManagementCheckinAutoTriggerStatusLifecycle(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 3, 8, 29, 0, 0, time.UTC)}
	manualExec := &testCheckinExecutor{resultFn: func(site CheckinSiteSecret, _ string) CheckinResult {
		return CheckinResult{SiteID: site.ID, Status: checkinStatusAlreadyCheckedIn, ObservedAt: clock.Now()}
	}}
	dir := t.TempDir()
	app := newCheckinTickTestApplication(t, dir, manualExec, clock)
	assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), false, "", "")
	id := addDailyCheckinSite(t, app)
	configureDailyCheckin(t, app, "08:30", "08:30", "UTC")
	_, manualDone, err := app.startCheckinWithDone(t.Context(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, manualDone)
	assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), false, "", "")

	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	autoExec := &testCheckinExecutor{release: release, started: make(chan CheckinSiteSecret, 1), resultFn: func(site CheckinSiteSecret, _ string) CheckinResult {
		return CheckinResult{SiteID: site.ID, Status: checkinStatusFailed, ObservedAt: time.Date(2026, 12, 3, 8, 30, 28, 0, time.UTC)}
	}}
	app.checkinExec = autoExec
	clock.Set(time.Date(2026, 12, 3, 8, 30, 5, 0, time.UTC))
	done, ran := app.runCheckinTick()
	if !ran {
		t.Fatal("automatic batch omitted")
	}
	select {
	case <-autoExec.started:
	case <-time.After(3 * time.Second):
		t.Fatal("automatic executor did not start")
	}
	logs, err := app.store.checkinLogs(t.Context(), "", 50, 0)
	if err != nil || len(logs) != 1 || logs[0].Trigger != "manual" {
		t.Fatalf("pre-result logs=%+v err=%v", logs, err)
	}
	const triggerTime = "2026-12-03T08:30:05Z"
	assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, triggerTime, triggerTime)
	close(release)
	waitDone(t, done)
	logs, err = app.store.checkinLogs(t.Context(), "", 50, 0)
	if err != nil || len(logs) != 2 || logs[0].Trigger != "auto" || logs[0].Status != checkinStatusFailed {
		t.Fatalf("failed automatic logs=%+v err=%v", logs, err)
	}
	assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, triggerTime, triggerTime)
	resp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: apiPathPrefix + "/settings", Body: []byte(`{"checkin_auto_enabled":false}`)})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable=%d %s", resp.StatusCode, resp.Body)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(resp.Body, &settings); err != nil {
		t.Fatal(err)
	}
	if string(settings["checkin_auto_enabled"]) != "false" {
		t.Fatalf("auto enabled=%s", settings["checkin_auto_enabled"])
	}
	assertCheckinTriggerFields(t, settings, true, triggerTime, triggerTime)
	if err := app.close(); err != nil {
		t.Fatal(err)
	}
	app = newCheckinTickTestApplication(t, dir, manualExec, clock)
	assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, triggerTime, triggerTime)
	clock.Set(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), false, "", triggerTime)
	resp = handleManagement(app, managementRequest{Method: http.MethodPut, Path: apiPathPrefix + "/settings", Body: []byte(`{"checkin_today_auto_triggered":true}`)})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("read-only trigger accepted=%d %s", resp.StatusCode, resp.Body)
	}
}

func TestManagementCheckinAutoTriggerStatusLegacy(t *testing.T) {
	for _, scenario := range []string{"retained-and-pruned", "unconsumed", "absolute-history"} {
		t.Run(scenario, func(t *testing.T) {
			clock := &testClock{now: time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)}
			app := newCheckinTickTestApplication(t, t.TempDir(), &testCheckinExecutor{}, clock)
			id := addDailyCheckinSite(t, app)
			if scenario == "absolute-history" {
				clock.Set(time.Date(2026, 12, 5, 10, 0, 0, 0, time.Local))
				if _, err := app.store.db.Exec(`INSERT INTO checkin_daily(local_date,auto_consumed,auto_triggered_at) VALUES
('2026-12-04',1,'2026-12-03T10:15:00Z'),('2026-12-03',1,'2026-12-03T11:00:00Z')
ON CONFLICT(local_date) DO UPDATE SET auto_consumed=excluded.auto_consumed,auto_triggered_at=excluded.auto_triggered_at`); err != nil {
					t.Fatal(err)
				}
				observed := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
				if err := app.store.recordCheckinResult(t.Context(), "legacy", "auto", CheckinResult{SiteID: id, Status: checkinStatusFailed, ObservedAt: observed}); err != nil {
					t.Fatal(err)
				}
				fields := managementCheckinTriggerFields(t, app)
				if _, exists := fields["checkin_effective_timezone"]; exists {
					t.Fatalf("server timezone name must remain absent: %s", fields["checkin_effective_timezone"])
				}
				wantLast := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC).In(time.Local).Format(time.RFC3339)
				assertCheckinTriggerFields(t, fields, false, "", wantLast)
				return
			}
			configureDailyCheckin(t, app, "08:30", "08:30", "Asia/Tokyo")
			if scenario == "retained-and-pruned" {
				if _, err := app.store.db.Exec(`UPDATE checkin_daily SET auto_consumed=1,auto_triggered_at=NULL WHERE local_date='2026-12-03'`); err != nil {
					t.Fatal(err)
				}
				assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, "", "")
			}
			record := func(trigger string, observed time.Time) {
				t.Helper()
				if err := app.store.recordCheckinResult(t.Context(), "legacy", trigger, CheckinResult{SiteID: id, Status: checkinStatusFailed, ObservedAt: observed}); err != nil {
					t.Fatal(err)
				}
			}
			record("auto", time.Date(2026, 12, 2, 23, 30, 34, 789_000_000, time.UTC))
			if scenario == "unconsumed" {
				assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), false, "", "2026-12-03T08:30:34+09:00")
				return
			}
			record("auto", time.Date(2026, 12, 2, 14, 59, 59, 0, time.UTC))
			for i := 0; i < 498; i++ {
				record("manual", clock.Now())
			}
			logs, err := app.store.checkinLogs(t.Context(), "", 50, 0)
			if err != nil || len(logs) != 50 {
				t.Fatalf("recent logs=%d err=%v", len(logs), err)
			}
			for _, log := range logs {
				if log.Trigger != "manual" {
					t.Fatalf("recent page has automatic log: %+v", log)
				}
			}
			assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, "2026-12-03T08:30:34+09:00", "2026-12-02T23:59:59+09:00")
			record("manual", clock.Now())
			var count int
			if err := app.store.db.QueryRow(`SELECT count(*) FROM checkin_logs`).Scan(&count); err != nil || count != 500 {
				t.Fatalf("retained logs=%d err=%v", count, err)
			}
			assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, "", "2026-12-02T23:59:59+09:00")
			record("manual", clock.Now())
			assertCheckinTriggerFields(t, managementCheckinTriggerFields(t, app), true, "", "")
		})
	}
}

func TestManagementCheckinLifecycleAndValidation(t *testing.T) {
	release := make(chan struct{})
	exec := &testCheckinExecutor{release: release, started: make(chan CheckinSiteSecret, 4)}
	clock := &testClock{now: time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC)}
	app := newTestApplicationWithDeps(t, &testProber{}, exec, clock.Now)

	// 1. PUT /providers deduplicates sites by origin and reflects in GET /state
	provBody, _ := json.Marshal(map[string]any{
		"providers": []ProviderInput{
			{SourceType: "codex-api-key", SourceRef: "ref-1", Name: "SiteA-1", BaseURL: "https://sitea.example.com/v1", APIKey: "sk-a1"},
			{SourceType: "codex-api-key", SourceRef: "ref-2", Name: "SiteA-2", BaseURL: "https://SITEA.EXAMPLE.COM:443/v2", APIKey: "sk-a2"},
			{SourceType: "codex-api-key", SourceRef: "ref-3", Name: "SiteB", BaseURL: "https://siteb.example.com/v1", APIKey: "sk-b1"},
		},
	})
	provResp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/providers", Body: provBody})
	if provResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT providers = %d %s", provResp.StatusCode, provResp.Body)
	}
	stateResp := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/state"})
	if stateResp.StatusCode != http.StatusOK {
		t.Fatalf("GET state = %d", stateResp.StatusCode)
	}
	var st StateResponse
	if err := json.Unmarshal(stateResp.Body, &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if len(st.CheckinSites) != 2 || st.Settings.CheckinAutoEnabled {
		t.Fatalf("initial state checkin = sites:%+v settings:%+v", st.CheckinSites, st.Settings)
	}
	var initial struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(stateResp.Body, &initial); err != nil {
		t.Fatal(err)
	}
	if string(initial.Settings["checkin_schedule_start"]) != `"08:00"` || string(initial.Settings["checkin_schedule_end"]) != `"11:00"` {
		t.Fatalf("default window = %s", stateResp.Body)
	}
	if _, exists := initial.Settings["checkin_schedule_times"]; exists {
		t.Fatal("legacy read field remains")
	}
	if _, exists := initial.Settings["checkin_today_plan_time"]; !exists {
		t.Fatal("today plan field missing")
	}
	putSettings := func(body string, want int) managementResponse {
		t.Helper()
		resp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: apiPathPrefix + "/settings", Body: []byte(body)})
		if resp.StatusCode != want {
			t.Fatalf("PUT %s = %d %s, want %d", body, resp.StatusCode, resp.Body, want)
		}
		return resp
	}
	for _, body := range []string{
		`{"checkin_schedule_start":"24:00"}`, `{"checkin_schedule_start":"8:00"}`,
		`{"checkin_schedule_end":"08:60"}`, `{"checkin_schedule_start":" 08:00"}`,
		`{"checkin_schedule_end":"11:00 "}`, `{"checkin_schedule_start":""}`,
		`{"checkin_schedule_end":null}`, `{"checkin_schedule_start":null}`,
		`{"checkin_schedule_start":"12:00"}`, `{"checkin_schedule_end":"07:59"}`,
	} {
		putSettings(body, http.StatusBadRequest)
		current := handleManagement(app, managementRequest{Method: http.MethodGet, Path: apiPathPrefix + "/state"})
		var after struct {
			Settings map[string]json.RawMessage `json:"settings"`
		}
		if err := json.Unmarshal(current.Body, &after); err != nil {
			t.Fatal(err)
		}
		if string(after.Settings["checkin_schedule_start"]) != `"08:00"` || string(after.Settings["checkin_schedule_end"]) != `"11:00"` {
			t.Fatalf("invalid update mutated settings: %s", current.Body)
		}
	}
	for _, body := range []string{
		`{"checkin_schedule_times":["08:30"]}`, `{"checkin_schedule_times":null}`,
		`{"checkin_schedule_times":42}`, `{"CHECKIN_SCHEDULE_TIMES":[]}`,
		`{"checkin_schedule_times":[],"checkin_schedule_start":"08:00"}`,
		`{"checkin_schedule_times":null,"checkin_schedule_start":"bad"}`,
	} {
		if resp := putSettings(body, http.StatusBadRequest); !bytes.Contains(resp.Body, []byte("refresh")) {
			t.Fatalf("missing refresh guidance: %s", resp.Body)
		}
	}
	for _, tc := range []struct{ body, start, end string }{
		{`{"checkin_schedule_start":"08:10"}`, `"08:10"`, `"11:00"`},
		{`{"checkin_schedule_end":"10:00"}`, `"08:10"`, `"10:00"`},
		{`{"checkin_schedule_start":"08:30","checkin_schedule_end":"08:30"}`, `"08:30"`, `"08:30"`},
	} {
		resp := putSettings(tc.body, http.StatusOK)
		var got map[string]json.RawMessage
		if err := json.Unmarshal(resp.Body, &got); err != nil {
			t.Fatal(err)
		}
		if string(got["checkin_schedule_start"]) != tc.start || string(got["checkin_schedule_end"]) != tc.end {
			t.Fatalf("merged window: %s", resp.Body)
		}
	}
	siteAID := st.CheckinSites[0].ID

	// 2. PUT /settings validation & update
	for _, bad := range []string{
		`{"checkin_schedule_times":["25:00"]}`,
		`{"checkin_auto_enabled":true,"unknown_field":1}`,
	} {
		resp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/settings", Body: []byte(bad)})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT settings %s = %d, want 400", bad, resp.StatusCode)
		}
	}
	goodSettings := `{"checkin_auto_enabled":true,"checkin_schedule_start":"08:00","checkin_schedule_end":"11:00","checkin_timezone":"Asia/Shanghai"}`
	setResp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/settings", Body: []byte(goodSettings)})
	if setResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings = %d %s", setResp.StatusCode, setResp.Body)
	}

	// 3. PUT /checkin/site validation & persistence
	badSite := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/checkin/site", Body: []byte(`{"site_id":"` + siteAID + `","protocol_mode":"invalid"}`)})
	if badSite.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid protocol_mode status = %d, want 400", badSite.StatusCode)
	}
	zzSiteResp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/checkin/site", Body: []byte(`{"site_id":"` + siteAID + `","protocol_mode":"zz"}`)})
	if zzSiteResp.StatusCode != http.StatusOK {
		t.Fatalf("zz protocol_mode status = %d %s, want 200", zzSiteResp.StatusCode, zzSiteResp.Body)
	}
	var zzSitePayload struct {
		Site CheckinSiteView `json:"site"`
	}
	if err := json.Unmarshal(zzSiteResp.Body, &zzSitePayload); err != nil {
		t.Fatal(err)
	}
	if zzSitePayload.Site.ProtocolMode != checkinProtocolZZ {
		t.Fatalf("zzSitePayload.Site.ProtocolMode = %q, want %q", zzSitePayload.Site.ProtocolMode, checkinProtocolZZ)
	}
	siteUpdateBody := `{"site_id":"` + siteAID + `","enabled":true,"protocol_mode":"auto","token":"` + strings.Repeat("x", 8192) + `4321"}`
	siteResp := handleManagement(app, managementRequest{Method: http.MethodPut, Path: "/v0/management" + apiPathPrefix + "/checkin/site", Body: []byte(siteUpdateBody)})
	if siteResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT checkin/site = %d %s", siteResp.StatusCode, siteResp.Body)
	}
	var sitePayload struct {
		Site CheckinSiteView `json:"site"`
	}
	if err := json.Unmarshal(siteResp.Body, &sitePayload); err != nil {
		t.Fatal(err)
	}
	if !sitePayload.Site.TokenConfigured || sitePayload.Site.TokenHint != "****4321" || !sitePayload.Site.Enabled {
		t.Fatalf("sitePayload = %+v", sitePayload.Site)
	}

	// 4. POST /checkin/run returns 202 and rejects concurrent conflict with 409
	runResp := handleManagement(app, managementRequest{Method: http.MethodPost, Path: "/v0/management" + apiPathPrefix + "/checkin/run", Body: []byte(`{"site_ids":["` + siteAID + `"]}`)})
	if runResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST checkin/run = %d %s", runResp.StatusCode, runResp.Body)
	}
	select {
	case <-exec.started:
	case <-time.After(2 * time.Second):
		t.Fatal("checkin did not start")
	}
	conflictResp := handleManagement(app, managementRequest{Method: http.MethodPost, Path: "/v0/management" + apiPathPrefix + "/checkin/run"})
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent POST checkin/run = %d, want 409", conflictResp.StatusCode)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for app.activeCheckinStatus() != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	requestAll := managementRequest{Method: http.MethodPost, Path: apiPathPrefix + "/checkin/run", Body: []byte(`{}`)}
	if duplicate := handleManagement(app, requestAll); duplicate.StatusCode != http.StatusConflict {
		t.Fatalf("same-minute repeat returned %d", duplicate.StatusCode)
	}
	clock.Set(clock.Now().Add(time.Minute))
	allRunResp := handleManagement(app, managementRequest{Method: http.MethodPost, Path: "/v0/management" + apiPathPrefix + "/checkin/run", Body: []byte(`{}`)})
	if allRunResp.StatusCode != http.StatusAccepted {
		t.Fatalf("all-sites POST checkin/run = %d %s", allRunResp.StatusCode, allRunResp.Body)
	}
	deadline = time.Now().Add(2 * time.Second)
	for app.activeCheckinStatus() != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// 5. GET /checkin/logs query & validation
	badLogs := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/checkin/logs", Query: url.Values{"limit": []string{"abc"}}})
	if badLogs.StatusCode != http.StatusBadRequest {
		t.Fatalf("GET checkin/logs invalid limit = %d, want 400", badLogs.StatusCode)
	}
	logsResp := handleManagement(app, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/checkin/logs", Query: url.Values{"site_id": []string{siteAID}, "limit": []string{"10"}}})
	if logsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET checkin/logs = %d %s", logsResp.StatusCode, logsResp.Body)
	}
	var logsPayload struct {
		Logs []CheckinLogEntry `json:"logs"`
	}
	if err := json.Unmarshal(logsResp.Body, &logsPayload); err != nil {
		t.Fatal(err)
	}
	if len(logsPayload.Logs) != 2 {
		t.Fatalf("logs count = %d, want 2", len(logsPayload.Logs))
	}
}

func TestManagementHandleEnvelopeBase64EncodesBody(t *testing.T) {
	request, err := json.Marshal(managementRequest{Method: http.MethodGet, Path: resourceFullPath})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	raw, err := handlePluginMethod(nil, methodManagementHandle, request)
	if err != nil {
		t.Fatalf("handlePluginMethod(management.handle) error = %v", err)
	}
	var envelope rpcEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	var encoded struct {
		StatusCode int    `json:"StatusCode"`
		Body       string `json:"Body"`
	}
	if err := json.Unmarshal(envelope.Result, &encoded); err != nil {
		t.Fatalf("unmarshal management result: %v", err)
	}
	body, err := base64.StdEncoding.DecodeString(encoded.Body)
	if err != nil {
		t.Fatalf("decode Body: %v", err)
	}
	if encoded.StatusCode != http.StatusOK || !bytes.HasPrefix(body, []byte("<!doctype html>")) {
		t.Fatalf("management result = %d %q", encoded.StatusCode, body)
	}
}

func TestUnknownManagementPathReturnsNotFound(t *testing.T) {
	response := handleManagement(nil, managementRequest{Method: http.MethodGet, Path: "/v0/management" + apiPathPrefix + "/state/extra"})
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.StatusCode)
	}
}

func TestIdentityMigrationAndRegistryConsistency(t *testing.T) {
	if pluginName != "Sub2API Hub" || pluginMenu != "Sub2API Hub" {
		t.Fatalf("pluginName/pluginMenu = %q / %q", pluginName, pluginMenu)
	}
	if pluginAuthor != "970196899" {
		t.Fatalf("pluginAuthor = %q, want 970196899", pluginAuthor)
	}
	if pluginRepository != "https://github.com/970196899/cpa-plugin-sub2api-hub" {
		t.Fatalf("pluginRepository = %q", pluginRepository)
	}
	if dataDirectory != "cpa-plugin-sub2api-hub-data" {
		t.Fatalf("dataDirectory = %q", dataDirectory)
	}
	if databaseFileName != "sub2api-hub.db" {
		t.Fatalf("databaseFileName = %q", databaseFileName)
	}
	if apiPathPrefix != "/sub2api-hub" {
		t.Fatalf("apiPathPrefix = %q", apiPathPrefix)
	}
	if resourceFullPath != "/v0/resource/plugins/sub2api-hub/open" {
		t.Fatalf("resourceFullPath = %q", resourceFullPath)
	}
	if pluginVersion != "0.3.3.8-dev" && pluginVersion != "0.3.3.8" {
		t.Fatalf("pluginVersion = %q, want 0.3.3.8-dev or 0.3.3.8", pluginVersion)
	}
	for _, check := range []struct{ path, want string }{
		{"Makefile", "VERSION ?= 0.3.3.8"},
		{"README.md", "make package VERSION=0.3.3.8"},
		{"README_CN.md", "make package VERSION=0.3.3.8"},
	} {
		content, err := os.ReadFile(check.path)
		if err != nil {
			t.Fatalf("read %s: %v", check.path, err)
		}
		found := false
		for _, line := range strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n") {
			if line == check.want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s missing exact line %q", check.path, check.want)
		}
	}

	rawRegistry, err := os.ReadFile("registry.json")
	if err != nil {
		t.Fatalf("read registry.json: %v", err)
	}
	var registry struct {
		SchemaVersion int `json:"schema_version"`
		Plugins       []struct {
			ID          string   `json:"id"`
			Name        string   `json:"name"`
			Description string   `json:"description"`
			Author      string   `json:"author"`
			Repository  string   `json:"repository"`
			Homepage    string   `json:"homepage"`
			License     string   `json:"license"`
			Tags        []string `json:"tags"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(rawRegistry, &registry); err != nil {
		t.Fatalf("unmarshal registry.json: %v", err)
	}
	if registry.SchemaVersion != 1 || len(registry.Plugins) != 1 {
		t.Fatalf("registry = %+v", registry)
	}
	entry := registry.Plugins[0]
	idPattern := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	repoPattern := regexp.MustCompile(`^https://github\.com/[^/]+/[^/]+$`)
	if entry.ID != "sub2api-hub" || !idPattern.MatchString(entry.ID) {
		t.Fatalf("registry id = %q", entry.ID)
	}
	if entry.Name != pluginName || strings.TrimSpace(entry.Description) == "" || !strings.Contains(entry.Description, "支持查看每日自动签到的触发状态与时间。") {
		t.Fatalf("registry name/description = %q / %q", entry.Name, entry.Description)
	}
	if entry.Author != pluginAuthor || entry.Repository != pluginRepository || !repoPattern.MatchString(entry.Repository) || entry.Homepage != pluginRepository || entry.License != "MIT" {
		t.Fatalf("registry entry = %+v", entry)
	}

	rawHTML, err := webAssets.ReadFile("web/index.html")
	if err != nil {
		t.Fatalf("read embedded web/index.html: %v", err)
	}
	html := string(rawHTML)
	for _, want := range []string{"Sub2API Hub", "KEY_STORAGE = 'sub2api-hub.management-key'", "API = '/v0/management/sub2api-hub'"} {
		if !strings.Contains(html, want) {
			t.Fatalf("web/index.html missing %q", want)
		}
	}
	if strings.Contains(html, "sub2api-balance") || strings.Contains(html, "Sub2API Balance") {
		t.Fatal("web/index.html still contains old sub2api-balance identity")
	}

	rawSub2API, err := os.ReadFile("sub2api.go")
	if err != nil {
		t.Fatalf("read sub2api.go: %v", err)
	}
	if !strings.Contains(string(rawSub2API), `"cpa-plugin-sub2api-hub/"+pluginVersion`) {
		t.Fatal("sub2api.go User-Agent not migrated to cpa-plugin-sub2api-hub")
	}
}

func TestManagementSyncProviderNames(t *testing.T) {
	app := newTestApplication(t, &testProber{})
	providers, err := app.replaceProviders(context.Background(), []ProviderInput{{
		SourceType: "codex-api-key", SourceRef: "auth-1", Name: "Codex 1",
		BaseURL: "https://sub2api.example.com", APIKey: "sk-test-name-sync",
	}})
	if err != nil || len(providers) != 1 {
		t.Fatalf("replaceProviders() = %+v, %v", providers, err)
	}
	providerID := providers[0].ID

	// Normal name update
	body, err := json.Marshal(map[string]any{
		"updates": []map[string]string{
			{"id": providerID, "name": "MockProvider-A #1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := handleManagement(app, managementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management" + apiPathPrefix + "/providers/names",
		Body:   body,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sync names status = %d, body = %s", resp.StatusCode, resp.Body)
	}
	var payload struct {
		Providers []ProviderView `json:"providers"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(payload.Providers) != 1 || payload.Providers[0].Name != "MockProvider-A #1" {
		t.Fatalf("providers = %+v", payload.Providers)
	}

	// Reject invalid payloads: empty name, oversized name, oversized expected_name, duplicate id, empty id, unknown field
	longName := strings.Repeat("a", 201)
	for _, invalidBody := range []string{
		`{"updates":[{"id":"` + providerID + `","name":"   "}]}`,
		`{"updates":[{"id":"` + providerID + `","name":"` + longName + `"}]}`,
		`{"updates":[{"id":"` + providerID + `","name":"Valid","expected_name":"` + longName + `"}]}`,
		`{"updates":[{"id":"` + providerID + `","name":"A"},{"id":"` + providerID + `","name":"B"}]}`,
		`{"updates":[{"id":"  ","name":"Valid"}]}`,
		`{"updates":[],"extra":true}`,
	} {
		invalidResp := handleManagement(app, managementRequest{
			Method: http.MethodPost,
			Path:   "/v0/management" + apiPathPrefix + "/providers/names",
			Body:   []byte(invalidBody),
		})
		if invalidResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid body %s returned status %d, want 400", invalidBody, invalidResp.StatusCode)
		}
	}

	// Stale expected_name does not overwrite newer persisted name
	staleBody, _ := json.Marshal(map[string]any{
		"updates": []map[string]string{
			{"id": providerID, "name": "Stale-Session-Name", "expected_name": "Codex 1"},
		},
	})
	staleResp := handleManagement(app, managementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management" + apiPathPrefix + "/providers/names",
		Body:   staleBody,
	})
	if staleResp.StatusCode != http.StatusOK {
		t.Fatalf("stale sync status = %d, want 200", staleResp.StatusCode)
	}
	var stalePayload struct {
		Providers []ProviderView `json:"providers"`
	}
	if err := json.Unmarshal(staleResp.Body, &stalePayload); err != nil {
		t.Fatalf("unmarshal stale response: %v", err)
	}
	if len(stalePayload.Providers) != 1 || stalePayload.Providers[0].Name != "MockProvider-A #1" {
		t.Fatalf("stale update overwrote name: %+v", stalePayload.Providers)
	}

	// Concurrent safety: succeeds with 200 OK even while a refresh batch is active
	app.mu.Lock()
	app.active = &activeBatch{status: BatchStatus{ID: "running-batch", Status: "running"}, done: make(chan struct{})}
	app.mu.Unlock()
	t.Cleanup(func() {
		app.mu.Lock()
		app.active = nil
		app.mu.Unlock()
	})

	concurrentBody, _ := json.Marshal(map[string]any{
		"updates": []map[string]string{
			{"id": providerID, "name": "MockProvider-A #2"},
		},
	})
	concurrentResp := handleManagement(app, managementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management" + apiPathPrefix + "/providers/names",
		Body:   concurrentBody,
	})
	if concurrentResp.StatusCode != http.StatusOK {
		t.Fatalf("sync names during active refresh status = %d, want 200, body = %s", concurrentResp.StatusCode, concurrentResp.Body)
	}
	var concurrentPayload struct {
		Providers []ProviderView `json:"providers"`
	}
	if err := json.Unmarshal(concurrentResp.Body, &concurrentPayload); err != nil {
		t.Fatalf("unmarshal concurrent response: %v", err)
	}
	if len(concurrentPayload.Providers) != 1 || concurrentPayload.Providers[0].Name != "MockProvider-A #2" {
		t.Fatalf("concurrent providers = %+v", concurrentPayload.Providers)
	}
}

func TestManagementProviderOriginsReuseCheckinNormalization(t *testing.T) {
	oversizedURL := "https://relay.test/" + strings.Repeat("a", 2049-len("https://relay.test/"))
	if len(oversizedURL) != 2049 {
		t.Fatalf("oversizedURL byte len = %d, want 2049", len(oversizedURL))
	}
	inputs := []string{
		"HTTPS://Relay.Test:443/v1?q=1#x",
		"https://relay.test/chat",
		"http://relay.test:80/v1",
		"https://relay.test:8443/v1",
		"https://[2001:db8::1]:443/v1",
		"https://中转.test/v1",
		"https://relay.test/v1?only=1",
		"https://relay.test/v1#frag",
		"https://user:pass@relay.test/v1",
		"/v1/chat",
		"",
		"http://[::1",
		"ftp://relay.test/v1",
		oversizedURL,
	}
	body, err := json.Marshal(map[string]any{"base_urls": inputs})
	if err != nil {
		t.Fatal(err)
	}
	resp := handleManagement(nil, managementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management" + apiPathPrefix + "/provider-origins",
		Body:   body,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /provider-origins status = %d, want 200, body = %s", resp.StatusCode, resp.Body)
	}
	var payload struct {
		Origins    []string `json:"origins"`
		SaveErrors []string `json:"save_errors"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(payload.Origins) != len(inputs) || len(payload.SaveErrors) != len(inputs) {
		t.Fatalf("lengths = (%d, %d), want %d", len(payload.Origins), len(payload.SaveErrors), len(inputs))
	}
	wantOrigins := []string{
		"https://relay.test",
		"https://relay.test",
		"http://relay.test",
		"https://relay.test:8443",
		"https://[2001:db8::1]",
		"https://中转.test",
		"https://relay.test",
		"https://relay.test",
		"",
		"",
		"",
		"",
		"",
		"",
	}
	for i, want := range wantOrigins {
		if payload.Origins[i] != want {
			t.Fatalf("origins[%d] (%q) = %q, want %q", i, inputs[i], payload.Origins[i], want)
		}
	}
	if payload.SaveErrors[0] != "Base URL must not contain a query or fragment" {
		t.Fatalf("save_errors[0] = %q, want query/fragment error", payload.SaveErrors[0])
	}
	for _, idx := range []int{1, 2, 3, 4, 5} {
		if payload.SaveErrors[idx] != "" {
			t.Fatalf("save_errors[%d] (%q) = %q, want empty", idx, inputs[idx], payload.SaveErrors[idx])
		}
	}
	for _, idx := range []int{6, 7} {
		if payload.SaveErrors[idx] != "Base URL must not contain a query or fragment" {
			t.Fatalf("save_errors[%d] (%q) = %q, want query/fragment error", idx, inputs[idx], payload.SaveErrors[idx])
		}
	}
	for _, idx := range []int{8, 9, 10, 11, 12, 13} {
		if payload.SaveErrors[idx] == "" {
			t.Fatalf("save_errors[%d] (%q) is empty, want non-empty error", idx, inputs[idx])
		}
	}
	if payload.SaveErrors[13] != "Base URL is too long" {
		t.Fatalf("save_errors[13] = %q, want Base URL is too long", payload.SaveErrors[13])
	}
	// Do not echo raw userinfo secret
	if bytes.Contains(resp.Body, []byte("user:pass")) {
		t.Fatalf("provider-origins response must not echo raw URL credentials: %s", resp.Body)
	}

	// Empty list returns empty arrays []
	emptyResp := handleManagement(nil, managementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management" + apiPathPrefix + "/provider-origins",
		Body:   []byte(`{"base_urls":[]}`),
	})
	if emptyResp.StatusCode != http.StatusOK {
		t.Fatalf("empty base_urls status = %d, want 200, body = %s", emptyResp.StatusCode, emptyResp.Body)
	}
	if string(emptyResp.Body) != `{"origins":[],"save_errors":[]}` {
		t.Fatalf("empty response = %s, want empty JSON arrays", emptyResp.Body)
	}

	// Invalid shapes / extra fields return 400
	for _, bad := range []string{
		`{}`,
		`{"base_urls":null}`,
		`{"base_urls":"https://relay.test"}`,
		`{"base_urls":[123]}`,
		`{"base_urls":[null]}`,
		`{"base_urls":[],"extra":1}`,
	} {
		badResp := handleManagement(nil, managementRequest{
			Method: http.MethodPost,
			Path:   "/v0/management" + apiPathPrefix + "/provider-origins",
			Body:   []byte(bad),
		})
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad body %s status = %d, want 400", bad, badResp.StatusCode)
		}
	}
}

func TestManagementProviderViewsExposeSiteOrigin(t *testing.T) {
	app := newTestApplication(t, &testProber{})
	proxyA := "http://alice:proxy-secret-a@127.0.0.1:7890"
	proxyB := "http://bob:proxy-secret-b@127.0.0.1:7891"
	putBody, err := json.Marshal(map[string]any{
		"providers": []ProviderInput{
			{
				SourceType: "claude-api-key",
				SourceRef:  "ref-claude",
				Name:       "星驰API-Claude",
				BaseURL:    "HTTPS://Relay.Test:443/v1",
				APIKey:     "sk-secret-claude-1111",
				ProxyURL:   &proxyA,
			},
			{
				SourceType: "codex-api-key",
				SourceRef:  "ref-gpt",
				Name:       "星驰API-gpt",
				BaseURL:    "https://relay.test/chat",
				APIKey:     "sk-secret-gpt-2222",
				ProxyURL:   &proxyB,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	putResp := handleManagement(app, managementRequest{
		Method: http.MethodPut,
		Path:   "/v0/management" + apiPathPrefix + "/providers",
		Body:   putBody,
	})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /providers status = %d, body = %s", putResp.StatusCode, putResp.Body)
	}
	var putPayload struct {
		Providers []ProviderView `json:"providers"`
	}
	if err := json.Unmarshal(putResp.Body, &putPayload); err != nil {
		t.Fatalf("unmarshal PUT response: %v", err)
	}
	if len(putPayload.Providers) != 2 {
		t.Fatalf("PUT providers len = %d, want 2", len(putPayload.Providers))
	}
	if putPayload.Providers[0].ID == "" || putPayload.Providers[1].ID == "" || putPayload.Providers[0].ID == putPayload.Providers[1].ID {
		t.Fatalf("same-site channels must keep two distinct IDs: %+v", putPayload.Providers)
	}
	for _, p := range putPayload.Providers {
		if p.SiteOrigin != "https://relay.test" {
			t.Fatalf("PUT provider %s site_origin = %q, want https://relay.test", p.Name, p.SiteOrigin)
		}
	}

	stateResp := handleManagement(app, managementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management" + apiPathPrefix + "/state",
	})
	if stateResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /state status = %d, body = %s", stateResp.StatusCode, stateResp.Body)
	}
	var st StateResponse
	if err := json.Unmarshal(stateResp.Body, &st); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if len(st.Providers) != 2 {
		t.Fatalf("state providers len = %d, want 2", len(st.Providers))
	}
	for _, p := range st.Providers {
		if p.SiteOrigin != "https://relay.test" {
			t.Fatalf("GET /state provider %s site_origin = %q, want https://relay.test", p.Name, p.SiteOrigin)
		}
	}
	for label, raw := range map[string][]byte{"PUT /providers": putResp.Body, "GET /state": stateResp.Body} {
		for _, secret := range []string{"sk-secret-claude-1111", "sk-secret-gpt-2222", "proxy-secret-a", "proxy-secret-b"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("%s leaked secret %q", label, secret)
			}
		}
	}
}

func TestManagementReplaceSiteProviderProxiesPreservesChannelData(t *testing.T) {
	ctx := context.Background()
	app := newTestApplication(t, &testProber{})
	proxyC := "http://userc:passc@127.0.0.1:7899"

	putProviders := func(inputs []ProviderInput) (managementResponse, []ProviderView) {
		body, err := json.Marshal(map[string]any{"providers": inputs})
		if err != nil {
			t.Fatal(err)
		}
		resp := handleManagement(app, managementRequest{
			Method: http.MethodPut,
			Path:   "/v0/management" + apiPathPrefix + "/providers",
			Body:   body,
		})
		var payload struct {
			Providers []ProviderView `json:"providers"`
		}
		if resp.StatusCode == http.StatusOK {
			if err := json.Unmarshal(resp.Body, &payload); err != nil {
				t.Fatalf("unmarshal PUT providers: %v", err)
			}
		}
		return resp, payload.Providers
	}

	// 1. Seed A, B (same site) and C (different site with dedicated proxy)
	resp, initial := putProviders([]ProviderInput{
		{SourceType: "claude-api-key", SourceRef: "ref-a", Name: "星驰API-Claude", BaseURL: "https://xc.test/v1", APIKey: "sk-key-aaa"},
		{SourceType: "codex-api-key", SourceRef: "ref-b", Name: "星驰API-gpt", BaseURL: "https://xc.test/chat", APIKey: "sk-key-bbb"},
		{SourceType: "codex-api-key", SourceRef: "ref-c", Name: "OtherSite", BaseURL: "https://other.test/v1", APIKey: "sk-key-ccc", ProxyURL: &proxyC},
	})
	if resp.StatusCode != http.StatusOK || len(initial) != 3 {
		t.Fatalf("initial PUT = %d len=%d body=%s", resp.StatusCode, len(initial), resp.Body)
	}
	byRef := map[string]ProviderView{}
	for _, p := range initial {
		byRef[p.SourceRef] = p
	}
	idA, idB, idC := byRef["ref-a"].ID, byRef["ref-b"].ID, byRef["ref-c"].ID

	// Record one balance_history snapshot per provider
	batch := BatchStatus{ID: "batch-seed", Trigger: "manual", Status: "completed", StartedAt: time.Now().UTC(), Total: 3}
	if err := app.store.createBatch(ctx, batch); err != nil {
		t.Fatalf("createBatch: %v", err)
	}
	for idx, pid := range []string{idA, idB, idC} {
		rem := float64(10 + idx)
		if err := app.store.saveSnapshot(ctx, BalanceSnapshot{
			BatchID: batch.ID, ProviderID: pid, ObservedAt: time.Now().UTC(),
			Success: true, Remaining: &rem, Unit: "USD",
		}); err != nil {
			t.Fatalf("saveSnapshot(%s): %v", pid, err)
		}
	}

	// 2. Set site proxy for A and B only; omit ProxyURL for C
	siteProxy := "http://siteuser:sitepass@127.0.0.1:8888"
	resp, afterSet := putProviders([]ProviderInput{
		{ID: idA, SourceType: "claude-api-key", SourceRef: "ref-a", Name: "星驰API-Claude", BaseURL: "https://xc.test/v1", ProxyURL: &siteProxy},
		{ID: idB, SourceType: "codex-api-key", SourceRef: "ref-b", Name: "星驰API-gpt", BaseURL: "https://xc.test/chat", ProxyURL: &siteProxy},
		{ID: idC, SourceType: "codex-api-key", SourceRef: "ref-c", Name: "OtherSite", BaseURL: "https://other.test/v1"},
	})
	if resp.StatusCode != http.StatusOK || len(afterSet) != 3 {
		t.Fatalf("set site proxy PUT = %d body=%s", resp.StatusCode, resp.Body)
	}
	secrets, err := app.store.providerSecrets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	secretByRef := map[string]ProviderSecret{}
	for _, s := range secrets {
		secretByRef[s.SourceRef] = s
	}
	if secretByRef["ref-a"].ID != idA || secretByRef["ref-b"].ID != idB || secretByRef["ref-c"].ID != idC {
		t.Fatalf("provider IDs changed after proxy update")
	}
	if secretByRef["ref-a"].APIKey != "sk-key-aaa" || secretByRef["ref-b"].APIKey != "sk-key-bbb" || secretByRef["ref-c"].APIKey != "sk-key-ccc" {
		t.Fatalf("API keys altered after proxy update")
	}
	if secretByRef["ref-a"].ProxyURL != siteProxy || secretByRef["ref-b"].ProxyURL != siteProxy || secretByRef["ref-c"].ProxyURL != proxyC {
		t.Fatalf("unexpected proxies after site set: a=%q b=%q c=%q", secretByRef["ref-a"].ProxyURL, secretByRef["ref-b"].ProxyURL, secretByRef["ref-c"].ProxyURL)
	}
	for _, pid := range []string{idA, idB, idC} {
		hist, errHist := app.history(ctx, pid, 10, 0)
		if errHist != nil || len(hist) != 1 {
			t.Fatalf("history(%s) = %+v, %v, want 1 snapshot preserved", pid, hist, errHist)
		}
	}

	// 3. Invalid proxy rejects whole transaction without altering existing proxies
	badProxy := "ftp://bad-proxy.test:1234"
	badResp, _ := putProviders([]ProviderInput{
		{ID: idA, SourceType: "claude-api-key", SourceRef: "ref-a", Name: "星驰API-Claude", BaseURL: "https://xc.test/v1", ProxyURL: &badProxy},
		{ID: idB, SourceType: "codex-api-key", SourceRef: "ref-b", Name: "星驰API-gpt", BaseURL: "https://xc.test/chat", ProxyURL: &badProxy},
		{ID: idC, SourceType: "codex-api-key", SourceRef: "ref-c", Name: "OtherSite", BaseURL: "https://other.test/v1"},
	})
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid proxy status = %d, want 400", badResp.StatusCode)
	}
	secretsAfterBad, err := app.store.providerSecrets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secretsAfterBad {
		if (s.SourceRef == "ref-a" || s.SourceRef == "ref-b") && s.ProxyURL != siteProxy {
			t.Fatalf("failed transaction mutated proxy for %s: %q", s.SourceRef, s.ProxyURL)
		}
	}

	// 4. Clear site proxy for A and B; C proxy & all snapshots remain intact
	emptyProxy := ""
	resp, _ = putProviders([]ProviderInput{
		{ID: idA, SourceType: "claude-api-key", SourceRef: "ref-a", Name: "星驰API-Claude", BaseURL: "https://xc.test/v1", ProxyURL: &emptyProxy},
		{ID: idB, SourceType: "codex-api-key", SourceRef: "ref-b", Name: "星驰API-gpt", BaseURL: "https://xc.test/chat", ProxyURL: &emptyProxy},
		{ID: idC, SourceType: "codex-api-key", SourceRef: "ref-c", Name: "OtherSite", BaseURL: "https://other.test/v1"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear site proxy PUT = %d body=%s", resp.StatusCode, resp.Body)
	}
	secretsAfterClear, err := app.store.providerSecrets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secretsAfterClear {
		if (s.SourceRef == "ref-a" || s.SourceRef == "ref-b") && s.ProxyURL != "" {
			t.Fatalf("expected cleared proxy for %s, got %q", s.SourceRef, s.ProxyURL)
		}
		if s.SourceRef == "ref-c" && s.ProxyURL != proxyC {
			t.Fatalf("expected preserved proxy for C, got %q", s.ProxyURL)
		}
	}

	// 5. Remove B then re-add B -> gets new ID, no old snapshot or proxy; A & C untouched
	resp, _ = putProviders([]ProviderInput{
		{ID: idA, SourceType: "claude-api-key", SourceRef: "ref-a", Name: "星驰API-Claude", BaseURL: "https://xc.test/v1"},
		{ID: idC, SourceType: "codex-api-key", SourceRef: "ref-c", Name: "OtherSite", BaseURL: "https://other.test/v1"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remove B PUT = %d body=%s", resp.StatusCode, resp.Body)
	}
	resp, afterReadd := putProviders([]ProviderInput{
		{ID: idA, SourceType: "claude-api-key", SourceRef: "ref-a", Name: "星驰API-Claude", BaseURL: "https://xc.test/v1"},
		{SourceType: "codex-api-key", SourceRef: "ref-b", Name: "星驰API-gpt", BaseURL: "https://xc.test/chat", APIKey: "sk-key-bbb-new"},
		{ID: idC, SourceType: "codex-api-key", SourceRef: "ref-c", Name: "OtherSite", BaseURL: "https://other.test/v1"},
	})
	if resp.StatusCode != http.StatusOK || len(afterReadd) != 3 {
		t.Fatalf("re-add B PUT = %d body=%s", resp.StatusCode, resp.Body)
	}
	var newIDB string
	for _, p := range afterReadd {
		if p.SourceRef == "ref-b" {
			newIDB = p.ID
			if p.ProxyConfigured {
				t.Fatalf("re-added B must not inherit old dedicated proxy")
			}
		}
	}
	if newIDB == "" || newIDB == idB {
		t.Fatalf("re-added B ID = %q, want new ID distinct from %q", newIDB, idB)
	}
	if histB, errHist := app.history(ctx, newIDB, 10, 0); errHist != nil || len(histB) != 0 {
		t.Fatalf("re-added B history = %+v, %v, want 0", histB, errHist)
	}
	for _, pid := range []string{idA, idC} {
		if hist, errHist := app.history(ctx, pid, 10, 0); errHist != nil || len(hist) != 1 {
			t.Fatalf("preserved provider %s history = %+v, %v, want 1", pid, hist, errHist)
		}
	}
}

func TestDocsUpdatedForSub2APIHubAndCleanOfSecrets(t *testing.T) {
	licenseRaw, err := os.ReadFile("LICENSE")
	if err != nil {
		t.Fatalf("read LICENSE: %v", err)
	}
	licenseText := string(licenseRaw)
	for _, want := range []string{"Copyright (c) 2026 wi1shu", "Copyright (c) 2026 970196899"} {
		if !strings.Contains(licenseText, want) {
			t.Fatalf("LICENSE missing %q", want)
		}
	}

	forbiddenOldPaths := []string{
		"/sub2api-balance",
		"/v0/resource/plugins/sub2api-balance",
		"sub2api-balance.db",
		"cpa-plugin-sub2api-balance-data",
		"sub2api-balance.dll",
		"sub2api-balance.so",
		"sub2api-balance.dylib",
		"192.168.",
	}
	for _, docPath := range []string{"README.md", "README_CN.md", filepath.Join("docs", "DESIGN.md")} {
		raw, errRead := os.ReadFile(docPath)
		if errRead != nil {
			t.Fatalf("read %s: %v", docPath, errRead)
		}
		text := string(raw)
		for _, forbidden := range forbiddenOldPaths {
			if strings.Contains(text, forbidden) {
				t.Fatalf("%s still contains forbidden pattern %q", docPath, forbidden)
			}
		}
		if docPath != filepath.Join("docs", "DESIGN.md") {
			for _, required := range []string{
				"https://raw.githubusercontent.com/970196899/cpa-plugin-sub2api-hub/main/registry.json",
				"https://github.com/wi1shu7/cpa-plugin-sub2api-balance",
				"Node.js 24+",
				"/v8/management/config",
				"/providers/names",
				"/checkin/run",
			} {
				if !strings.Contains(text, required) {
					t.Fatalf("%s missing required content %q", docPath, required)
				}
			}
		}
	}
}

func decodeEnvelopeResult(t *testing.T, raw []byte, target any) {
	t.Helper()
	var envelope rpcEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if !envelope.OK || envelope.Error != nil {
		t.Fatalf("envelope = %+v", envelope)
	}
	if err := json.Unmarshal(envelope.Result, target); err != nil {
		t.Fatalf("unmarshal envelope result: %v", err)
	}
}
