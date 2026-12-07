package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPluginDataDirUsesDefaultAndConfiguredLocations(t *testing.T) {
	modulePath := filepath.Join(t.TempDir(), "platform", "sub2api-hub.dll")
	got, err := pluginDataDir(modulePath, "")
	if err != nil {
		t.Fatalf("pluginDataDir() error = %v", err)
	}
	want := filepath.Join(filepath.Dir(modulePath), dataDirectory)
	if got != want {
		t.Fatalf("pluginDataDir() = %q, want %q", got, want)
	}
	relative, err := pluginDataDir(modulePath, filepath.Join("..", "persistent", "sub2api"))
	if err != nil {
		t.Fatalf("pluginDataDir(relative) error = %v", err)
	}
	wantRelative := filepath.Clean(filepath.Join(filepath.Dir(modulePath), "..", "persistent", "sub2api"))
	if relative != wantRelative {
		t.Fatalf("pluginDataDir(relative) = %q, want %q", relative, wantRelative)
	}
	absoluteInput := filepath.Join(t.TempDir(), "custom-data")
	absolute, err := pluginDataDir(modulePath, absoluteInput)
	if err != nil || absolute != filepath.Clean(absoluteInput) {
		t.Fatalf("pluginDataDir(absolute) = %q, %v", absolute, err)
	}
	if _, err := pluginDataDir("   ", ""); err == nil {
		t.Fatal("pluginDataDir(empty) error = nil")
	}
}

func TestCurrentModulePathIsAbsolute(t *testing.T) {
	path, err := currentModulePath()
	if err != nil {
		t.Fatalf("currentModulePath() error = %v", err)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("currentModulePath() = %q, want absolute path", path)
	}
}

func TestSecretCipherUsesRandomNonceAndAAD(t *testing.T) {
	cipher, err := loadOrCreateSecretCipher(t.TempDir())
	if err != nil {
		t.Fatalf("loadOrCreateSecretCipher() error = %v", err)
	}
	first, err := cipher.encrypt("secret", "field-a")
	if err != nil {
		t.Fatalf("encrypt() error = %v", err)
	}
	second, err := cipher.encrypt("secret", "field-a")
	if err != nil {
		t.Fatalf("encrypt() second error = %v", err)
	}
	if bytes.Equal(first, second) {
		t.Fatal("encrypt() reused a nonce")
	}
	plain, err := cipher.decrypt(first, "field-a")
	if err != nil || plain != "secret" {
		t.Fatalf("decrypt() = %q, %v", plain, err)
	}
	if _, err := cipher.decrypt(first, "field-b"); err == nil {
		t.Fatal("decrypt() with wrong AAD error = nil")
	}
	if cipher.fingerprint("secret") != cipher.fingerprint("secret") || cipher.fingerprint("secret") == cipher.fingerprint("other") {
		t.Fatal("fingerprint is not stable and keyed")
	}
}

func TestStorePersistsEncryptedConfigurationAndHistory(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() error = %v", err)
	}

	defaults, err := storage.settings(ctx)
	if err != nil {
		t.Fatalf("settings() error = %v", err)
	}
	if defaults.Concurrency != defaultConcurrency || defaults.TimeoutSeconds != defaultTimeoutSeconds || defaults.RetryCount != defaultRetryCount || defaults.RefreshIntervalMinutes != defaultRefreshIntervalMinutes || defaults.AutoRefresh || defaults.UsageDays != defaultUsageDays {
		t.Fatalf("default settings = %+v", defaults)
	}

	proxy := "http://proxy-user:proxy-pass@127.0.0.1:7890"
	concurrency, timeout, retryCount, interval, auto := 7, 23, 3, 90, true
	usageDays, usageStartDate, usageEndDate, usageTimezone := 14, "2026-07-01", "2026-07-31", "Asia/Shanghai"
	updated, _, err := storage.updateSettings(ctx, SettingsUpdate{
		GlobalProxy: &proxy, Concurrency: &concurrency, TimeoutSeconds: &timeout, RetryCount: &retryCount,
		RefreshIntervalMinutes: &interval, AutoRefresh: &auto,
		UsageDays: &usageDays, UsageStartDate: &usageStartDate, UsageEndDate: &usageEndDate,
		UsageTimezone: &usageTimezone,
	}, time.Now())
	if err != nil {
		t.Fatalf("updateSettings() error = %v", err)
	}
	if updated.GlobalProxy != proxy || updated.RetryCount != retryCount || !updated.AutoRefresh || updated.UsageDays != usageDays || updated.UsageTimezone != usageTimezone {
		t.Fatalf("updated settings = %+v", updated)
	}

	providerProxy := "socks5h://provider-user:provider-pass@127.0.0.1:1080"
	views, err := storage.replaceProviders(ctx, []ProviderInput{{
		SourceType: "openai-compatibility", SourceRef: "auth-1", Name: "Sub2API A",
		BaseURL: "https://sub2api.example.com", APIKey: "sk-sensitive-value", ProxyURL: &providerProxy,
	}})
	if err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	if len(views) != 1 || views[0].KeyHint != "****alue" || !views[0].ProxyConfigured || strings.Contains(views[0].ProxyHint, "provider-pass") {
		t.Fatalf("provider views = %+v", views)
	}
	providerID := views[0].ID

	started := time.Now().UTC()
	batch := BatchStatus{ID: "batch-1", Trigger: "manual", Status: "running", StartedAt: started, Total: 1}
	if err := storage.createBatch(ctx, batch); err != nil {
		t.Fatalf("createBatch() error = %v", err)
	}
	remaining := 0.0
	valid := true
	snapshot := BalanceSnapshot{
		BatchID: "batch-1", ProviderID: providerID, ObservedAt: started,
		Success: true, Mode: "legacy", IsValid: &valid, PlanName: "钱包余额",
		Remaining: &remaining, Unit: "USD", Usage: json.RawMessage(`{"rpm":1}`),
		Details:    json.RawMessage(`{"remaining":0,"unit":"USD","usage":{"rpm":1},"future_field":{"kept":true}}`),
		UsageQuery: &UsageQuery{Days: usageDays, StartDate: usageStartDate, EndDate: usageEndDate, Timezone: usageTimezone},
		Billing: &BillingInfo{Object: "sub2api.key_billing", SchemaVersion: 1, BillingScope: "token",
			GroupRateMultiplier: 0.75, ResolvedRateMultiplier: 0.5, EffectiveRateMultiplier: 0.5,
			ObservedAt: started},
	}
	if err := storage.saveSnapshot(ctx, snapshot); err != nil {
		t.Fatalf("saveSnapshot() error = %v", err)
	}
	finished := time.Now().UTC()
	batch.Status, batch.FinishedAt, batch.Succeeded = "completed", &finished, 1
	if err := storage.completeBatch(ctx, batch); err != nil {
		t.Fatalf("completeBatch() error = %v", err)
	}
	if err := storage.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}

	assertFilesDoNotContain(t, dataDir, []string{"sk-sensitive-value", "proxy-pass", "provider-pass"})
	keyInfo, err := os.Stat(filepath.Join(dataDir, "master.key"))
	if err != nil {
		t.Fatalf("stat master.key: %v", err)
	}
	if keyInfo.Size() != masterKeySize {
		t.Fatalf("master.key size = %d, want %d", keyInfo.Size(), masterKeySize)
	}
	if runtime.GOOS != "windows" && keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("master.key mode = %o, want 600", keyInfo.Mode().Perm())
	}

	reopened, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = reopened.close() }()
	settings, err := reopened.settings(ctx)
	if err != nil || settings.GlobalProxy != proxy || settings.Concurrency != concurrency || settings.RetryCount != retryCount || !settings.AutoRefresh ||
		settings.UsageDays != usageDays || settings.UsageStartDate != usageStartDate ||
		settings.UsageEndDate != usageEndDate || settings.UsageTimezone != usageTimezone {
		t.Fatalf("persisted settings = %+v, %v", settings, err)
	}
	secrets, err := reopened.providerSecrets(ctx, nil)
	if err != nil || len(secrets) != 1 || secrets[0].APIKey != "sk-sensitive-value" || secrets[0].ProxyURL != providerProxy {
		t.Fatalf("persisted providers = %+v, %v", secrets, err)
	}
	history, err := reopened.history(ctx, providerID, 10, 0)
	if err != nil || len(history) != 1 || history[0].Remaining == nil || *history[0].Remaining != 0 || string(history[0].Usage) != `{"rpm":1}` || !bytes.Contains(history[0].Details, []byte(`"future_field":{"kept":true}`)) ||
		history[0].UsageQuery == nil || history[0].UsageQuery.Timezone != usageTimezone ||
		history[0].Billing == nil || history[0].Billing.EffectiveRateMultiplier != 0.5 {
		t.Fatalf("persisted history = %+v, %v", history, err)
	}
	encoded, err := json.Marshal(history[0])
	if err != nil || !bytes.Contains(encoded, []byte(`"usage":{"rpm":1}`)) {
		t.Fatalf("snapshot JSON = %s, %v", encoded, err)
	}

	emptyProxy := ""
	views, err = reopened.replaceProviders(ctx, []ProviderInput{{
		ID: providerID, SourceType: "openai-compatibility", SourceRef: "auth-1",
		Name: "Sub2API renamed", BaseURL: "https://sub2api.example.com", ProxyURL: &emptyProxy,
	}})
	if err != nil || len(views) != 1 || views[0].ProxyConfigured || views[0].KeyHint != "****alue" {
		t.Fatalf("updated provider = %+v, %v", views, err)
	}
	if _, err := reopened.replaceProviders(ctx, nil); err != nil {
		t.Fatalf("delete provider: %v", err)
	}
	history, err = reopened.history(ctx, providerID, 10, 0)
	if err != nil || len(history) != 0 {
		t.Fatalf("history after provider deletion = %+v, %v", history, err)
	}
}

func TestStoreMigratesVersionTwoSettingsAndHistory(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	databasePath := filepath.Join(dataDir, databaseFileName)
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	_, err = db.Exec(`
CREATE TABLE settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    global_proxy_cipher BLOB,
    concurrency INTEGER NOT NULL,
    timeout_seconds INTEGER NOT NULL,
    auto_refresh INTEGER NOT NULL,
    refresh_interval_minutes INTEGER NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE balance_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    observed_at TEXT NOT NULL,
    success INTEGER NOT NULL,
    mode TEXT NOT NULL DEFAULT '',
    is_valid INTEGER,
    plan_name TEXT NOT NULL DEFAULT '',
    remaining REAL,
    unlimited INTEGER NOT NULL DEFAULT 0,
    unit TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    usage_json BLOB,
	details_json BLOB,
    error TEXT NOT NULL DEFAULT ''
);
PRAGMA user_version = 2;
`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() migration error = %v", err)
	}
	defer func() { _ = storage.close() }()
	var version int
	if err := storage.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != currentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, currentSchemaVersion)
	}
	for table, columns := range map[string][]string{
		"settings":        {"usage_days", "usage_start_date", "usage_end_date", "usage_timezone", "retry_count"},
		"balance_history": {"details_json", "usage_query_json", "billing_json", "billing_error"},
	} {
		for _, column := range columns {
			found, errColumn := tableHasColumn(context.Background(), storage.db, table, column)
			if errColumn != nil || !found {
				t.Fatalf("%s.%s migration = %v, %v", table, column, found, errColumn)
			}
		}
	}
	settings, err := storage.settings(context.Background())
	if err != nil || settings.UsageDays != defaultUsageDays || settings.UsageStartDate != "" || settings.UsageTimezone != "" {
		t.Fatalf("migrated settings = %+v, %v", settings, err)
	}
}

func TestStoreStillMigratesVersionOneBalanceHistory(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, databaseFileName))
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	_, err = db.Exec(`
CREATE TABLE balance_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    observed_at TEXT NOT NULL,
    success INTEGER NOT NULL,
    mode TEXT NOT NULL DEFAULT '',
    is_valid INTEGER,
    plan_name TEXT NOT NULL DEFAULT '',
    remaining REAL,
    unlimited INTEGER NOT NULL DEFAULT 0,
    unit TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    usage_json BLOB,
    error TEXT NOT NULL DEFAULT ''
);
PRAGMA user_version = 1;
`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("create version one schema: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() migration error = %v", err)
	}
	defer func() { _ = storage.close() }()
	for _, column := range []string{"details_json", "usage_query_json", "billing_json", "billing_error"} {
		found, errColumn := tableHasColumn(context.Background(), storage.db, "balance_history", column)
		if errColumn != nil || !found {
			t.Fatalf("balance_history.%s migration = %v, %v", column, found, errColumn)
		}
	}
}

func TestStoreSyncProviderNamesPreservesSecretsAndHistory(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() error = %v", err)
	}
	defer func() { _ = storage.close() }()

	providerProxy := "socks5h://provider-user:provider-pass@127.0.0.1:1080"
	views, err := storage.replaceProviders(ctx, []ProviderInput{{
		SourceType: "codex-api-key", SourceRef: "auth-codex-1", Name: "Codex 1",
		BaseURL: "https://sub2api.example.com", APIKey: "sk-secret-preserve-me", ProxyURL: &providerProxy,
	}})
	if err != nil || len(views) != 1 {
		t.Fatalf("replaceProviders() = %+v, %v", views, err)
	}
	providerID := views[0].ID
	origKeyHint := views[0].KeyHint
	origProxyHint := views[0].ProxyHint

	now := time.Now().UTC()
	if err := storage.createBatch(ctx, BatchStatus{
		ID: "batch-name-sync", Trigger: "manual", Status: "running", StartedAt: now, Total: 1,
	}); err != nil {
		t.Fatalf("createBatch() error = %v", err)
	}
	remaining := 12.5
	valid := true
	if err := storage.saveSnapshot(ctx, BalanceSnapshot{
		BatchID: "batch-name-sync", ProviderID: providerID, ObservedAt: now,
		Success: true, Mode: "legacy", IsValid: &valid, PlanName: "Balance",
		Remaining: &remaining, Unit: "USD",
	}); err != nil {
		t.Fatalf("saveSnapshot() error = %v", err)
	}

	updatedViews, err := storage.syncProviderNames(ctx, []ProviderNameUpdate{
		{ID: providerID, Name: "MockProvider-Codex #1", ExpectedName: "Codex 1"},
		{ID: "non-existent-provider-id", Name: "Ignored Name"},
	})
	if err != nil {
		t.Fatalf("syncProviderNames() error = %v", err)
	}
	if len(updatedViews) != 1 {
		t.Fatalf("updatedViews len = %d, want 1", len(updatedViews))
	}
	if updatedViews[0].Name != "MockProvider-Codex #1" {
		t.Fatalf("updated name = %q, want MockProvider-Codex #1", updatedViews[0].Name)
	}

	// Stale conditional update with outdated ExpectedName must NOT overwrite newer name
	staleViews, err := storage.syncProviderNames(ctx, []ProviderNameUpdate{
		{ID: providerID, Name: "Stale-Old-Session-Name", ExpectedName: "Codex 1"},
	})
	if err != nil {
		t.Fatalf("stale syncProviderNames() error = %v", err)
	}
	if len(staleViews) != 1 || staleViews[0].Name != "MockProvider-Codex #1" {
		t.Fatalf("stale update overwrote newer name: got %+v", staleViews)
	}
	if updatedViews[0].KeyHint != origKeyHint || updatedViews[0].ProxyHint != origProxyHint || !updatedViews[0].ProxyConfigured {
		t.Fatalf("hints altered: got %+v", updatedViews[0])
	}

	secrets, err := storage.providerSecrets(ctx, []string{providerID})
	if err != nil || len(secrets) != 1 {
		t.Fatalf("providerSecrets() = %+v, %v", secrets, err)
	}
	if secrets[0].APIKey != "sk-secret-preserve-me" || secrets[0].ProxyURL != providerProxy || secrets[0].Name != "MockProvider-Codex #1" {
		t.Fatalf("secrets altered: got %+v", secrets[0])
	}

	history, err := storage.history(ctx, providerID, 10, 0)
	if err != nil || len(history) != 1 {
		t.Fatalf("history() = %d records, err = %v", len(history), err)
	}
}

func TestNormalizeSiteOrigin(t *testing.T) {
	validCases := map[string]string{
		"HTTPS://Sub2.Example.COM:443/v1/chat?a=1#frag": "https://sub2.example.com",
		"http://a.test:80/api":                          "http://a.test",
		"http://a.test:8080/v1":                         "http://a.test:8080",
		"https://[2001:db8::1]:443/x":                   "https://[2001:db8::1]",
		"http://[::1]:8080/x":                           "http://[::1]:8080",
	}
	for input, want := range validCases {
		got, err := normalizeSiteOrigin(input)
		if err != nil {
			t.Fatalf("normalizeSiteOrigin(%q) error = %v", input, err)
		}
		if got != want {
			t.Fatalf("normalizeSiteOrigin(%q) = %q, want %q", input, got, want)
		}
	}
	for _, invalid := range []string{"", "   ", "ftp://a.test", "https://user:pass@a.test", "https:///path"} {
		if _, err := normalizeSiteOrigin(invalid); err == nil {
			t.Fatalf("normalizeSiteOrigin(%q) error = nil", invalid)
		}
	}
}

func TestStoreSchemaV6MigrationAndSiteSync(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	cipher, err := loadOrCreateSecretCipher(dataDir)
	if err != nil {
		t.Fatalf("loadOrCreateSecretCipher() error = %v", err)
	}
	dbPath := filepath.Join(dataDir, databaseFileName)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open v5 database: %v", err)
	}
	_, err = db.Exec(`
CREATE TABLE settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    global_proxy_cipher BLOB,
    concurrency INTEGER NOT NULL,
    timeout_seconds INTEGER NOT NULL,
    retry_count INTEGER NOT NULL DEFAULT 0,
    auto_refresh INTEGER NOT NULL,
    refresh_interval_minutes INTEGER NOT NULL,
    usage_days INTEGER NOT NULL DEFAULT 30,
    usage_start_date TEXT NOT NULL DEFAULT '',
    usage_end_date TEXT NOT NULL DEFAULT '',
    usage_timezone TEXT NOT NULL DEFAULT '',
    cleanup_auto_enabled INTEGER NOT NULL DEFAULT 0,
    cleanup_hour INTEGER NOT NULL DEFAULT 3,
    cleanup_days INTEGER NOT NULL DEFAULT 30,
    cleanup_timezone TEXT NOT NULL DEFAULT '',
    cleanup_provider_ids TEXT NOT NULL DEFAULT '[]',
    updated_at TEXT NOT NULL
);
CREATE TABLE providers (
    id TEXT PRIMARY KEY,
    source_type TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    name TEXT NOT NULL,
    base_url TEXT NOT NULL,
    api_key_cipher BLOB NOT NULL,
    api_key_fingerprint TEXT NOT NULL,
    proxy_cipher BLOB,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(source_type, source_ref)
);
CREATE TABLE refresh_batches (
    id TEXT PRIMARY KEY,
    trigger_type TEXT NOT NULL,
    status TEXT NOT NULL,
    started_at TEXT NOT NULL,
    finished_at TEXT,
    total INTEGER NOT NULL,
    succeeded INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE balance_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id TEXT NOT NULL REFERENCES refresh_batches(id) ON DELETE CASCADE,
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    observed_at TEXT NOT NULL,
    success INTEGER NOT NULL,
    mode TEXT NOT NULL DEFAULT '',
    is_valid INTEGER,
    plan_name TEXT NOT NULL DEFAULT '',
    remaining REAL,
    unlimited INTEGER NOT NULL DEFAULT 0,
    unit TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    usage_json BLOB,
    details_json BLOB,
    usage_query_json BLOB,
    billing_json BLOB,
    billing_error TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT ''
);
INSERT INTO settings (id, concurrency, timeout_seconds, auto_refresh, refresh_interval_minutes, updated_at)
VALUES (1, 4, 15, 0, 60, '2026-12-01T00:00:00Z');
PRAGMA user_version = 5;
`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("seed v5 schema: %v", err)
	}
	nowRaw := "2026-12-01T00:00:00Z"
	for _, p := range []struct {
		id, ref, name, baseURL, key string
	}{
		{"p-sub-1", "ref-1", "SubOne", "https://sub.example.com/v1", "sk-sub-1"},
		{"p-sub-2", "ref-2", "SubTwo", "https://SUB.EXAMPLE.COM:443/v2", "sk-sub-2"},
		{"p-other", "ref-3", "OtherSite", "https://other.example.com/v1", "sk-other"},
	} {
		enc, errEnc := cipher.encrypt(p.key, providerAAD(p.id, "api-key"))
		if errEnc != nil {
			_ = db.Close()
			t.Fatalf("encrypt key: %v", errEnc)
		}
		if _, errIns := db.Exec(`INSERT INTO providers (id, source_type, source_ref, name, base_url, api_key_cipher, api_key_fingerprint, created_at, updated_at) VALUES (?, 'codex-api-key', ?, ?, ?, ?, ?, ?, ?)`,
			p.id, p.ref, p.name, p.baseURL, enc, cipher.fingerprint(p.key), nowRaw, nowRaw); errIns != nil {
			_ = db.Close()
			t.Fatalf("insert provider %s: %v", p.id, errIns)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v5 db: %v", err)
	}

	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() migration error = %v", err)
	}
	defer func() { _ = storage.close() }()

	var version int
	if err := storage.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 9 {
		t.Fatalf("schema version = %d, %v; want 9", version, err)
	}
	settings, err := storage.settings(ctx)
	if err != nil {
		t.Fatalf("settings() error = %v", err)
	}
	if settings.CheckinAutoEnabled || settings.CheckinScheduleStart != "08:00" || settings.CheckinScheduleEnd != "11:00" || settings.CheckinTimezone != "" {
		t.Fatalf("default checkin settings = %+v", settings)
	}

	sites, err := storage.checkinSiteViews(ctx)
	if err != nil || len(sites) != 2 {
		t.Fatalf("checkinSiteViews() = %+v, %v; want 2 deduplicated sites", sites, err)
	}
	var subSite, otherSite CheckinSiteView
	for _, site := range sites {
		switch site.Origin {
		case "https://sub.example.com":
			subSite = site
		case "https://other.example.com":
			otherSite = site
		}
	}
	if subSite.ID == "" || len(subSite.ProviderIDs) != 2 || subSite.ProtocolMode != "auto" || subSite.Enabled {
		t.Fatalf("subSite = %+v", subSite)
	}
	if otherSite.ID == "" || len(otherSite.ProviderIDs) != 1 {
		t.Fatalf("otherSite = %+v", otherSite)
	}

	enabledTrue := true
	protoAuto := "auto"
	token1 := "tok-secret-6789"
	updated, err := storage.updateCheckinSite(ctx, CheckinSiteUpdate{
		SiteID:       subSite.ID,
		Enabled:      &enabledTrue,
		ProtocolMode: &protoAuto,
		Token:        &token1,
	})
	if err != nil {
		t.Fatalf("updateCheckinSite() error = %v", err)
	}
	if !updated.TokenConfigured || updated.TokenHint != "****6789" || !updated.Enabled || updated.ProtocolMode != "auto" {
		t.Fatalf("updated site = %+v", updated)
	}
	var fp string
	if err := storage.db.QueryRow(`SELECT token_fingerprint FROM checkin_sites WHERE id = ?`, subSite.ID).Scan(&fp); err != nil || fp == "" {
		t.Fatalf("token_fingerprint = %q, %v", fp, err)
	}

	if err := storage.recordCheckinResult(ctx, "b-exp", "manual", CheckinResult{
		SiteID:           subSite.ID,
		Protocol:         "xingchi",
		DetectedProtocol: "xingchi",
		Status:           "token_expired",
		Error:            "token expired",
		ObservedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatalf("recordCheckinResult() error = %v", err)
	}
	token2 := "tok-new-9999"
	updated, err = storage.updateCheckinSite(ctx, CheckinSiteUpdate{
		SiteID: subSite.ID,
		Token:  &token2,
	})
	if err != nil {
		t.Fatalf("updateCheckinSite(new token) error = %v", err)
	}
	if updated.LastStatus != "" || updated.TokenHint != "****9999" || updated.DetectedProtocol != "xingchi" {
		t.Fatalf("after token update = %+v", updated)
	}

	protoChat := "chat"
	updated, err = storage.updateCheckinSite(ctx, CheckinSiteUpdate{
		SiteID:       subSite.ID,
		ProtocolMode: &protoChat,
	})
	if err != nil {
		t.Fatalf("updateCheckinSite(proto change) error = %v", err)
	}
	if !updated.TokenConfigured || updated.TokenHint != "****9999" || updated.ProtocolMode != "chat" || updated.DetectedProtocol != "" {
		t.Fatalf("after protocol change = %+v", updated)
	}

	emptyTok := ""
	updated, err = storage.updateCheckinSite(ctx, CheckinSiteUpdate{
		SiteID: subSite.ID,
		Token:  &emptyTok,
	})
	if err != nil {
		t.Fatalf("updateCheckinSite(clear token) error = %v", err)
	}
	if updated.TokenConfigured || updated.TokenHint != "" {
		t.Fatalf("after token clear = %+v", updated)
	}

	tokenSub := "tok-sub-keep-1111"
	if _, err := storage.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: subSite.ID, Enabled: &enabledTrue, Token: &tokenSub}); err != nil {
		t.Fatal(err)
	}
	tokenOther := "tok-other-secret-2222"
	if _, err := storage.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: otherSite.ID, Enabled: &enabledTrue, Token: &tokenOther}); err != nil {
		t.Fatal(err)
	}
	if err := storage.recordCheckinResult(ctx, "b-other", "manual", CheckinResult{
		SiteID:     otherSite.ID,
		Protocol:   "chat",
		Status:     "success",
		Message:    "ok",
		ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := storage.replaceProviders(ctx, []ProviderInput{{
		ID: "p-sub-1", SourceType: "codex-api-key", SourceRef: "ref-1",
		Name: "SubOne", BaseURL: "https://sub.example.com/v1", APIKey: "sk-sub-1",
	}}); err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	sitesAfter, err := storage.checkinSiteViews(ctx)
	if err != nil || len(sitesAfter) != 1 || sitesAfter[0].ID != subSite.ID || len(sitesAfter[0].ProviderIDs) != 1 || !sitesAfter[0].TokenConfigured || sitesAfter[0].TokenHint != "****1111" || sitesAfter[0].ProtocolMode != "chat" {
		t.Fatalf("sitesAfter = %+v, %v", sitesAfter, err)
	}
	var otherLogCount int
	if err := storage.db.QueryRow(`SELECT COUNT(*) FROM checkin_logs WHERE site_id = ?`, otherSite.ID).Scan(&otherLogCount); err != nil || otherLogCount != 0 {
		t.Fatalf("cascade deleted logs count = %d, %v", otherLogCount, err)
	}
	if err := storage.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
	assertFilesDoNotContain(t, dataDir, []string{"tok-secret-6789", "tok-new-9999", "tok-sub-keep-1111", "tok-other-secret-2222"})
}

// 这些测试分别拦截迁移丢字段、凭证明文落盘、候选漏选与轮换只写半对凭证。
func newCheckinRefreshStore(t *testing.T) (*store, string) {
	t.Helper()
	s, err := openStore(filepath.Join(t.TempDir(), dataDirectory))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.close() })
	_, err = s.replaceProviders(context.Background(), []ProviderInput{{SourceType: "codex-api-key", SourceRef: "refresh", Name: "Refresh", BaseURL: "https://refresh.example.com", APIKey: "sk-fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	views, err := s.checkinSiteViews(context.Background())
	if err != nil || len(views) != 1 {
		t.Fatalf("sites: %+v, %v", views, err)
	}
	return s, views[0].ID
}

func TestStoreMigratesCheckinAutoTriggerV9(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), dataDirectory)
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	s, err := openStoreAt(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if has, err := tableHasColumn(ctx, s.db, "checkin_daily", "auto_triggered_at"); err != nil {
		t.Fatal(err)
	} else if has {
		if _, err := s.db.Exec(`ALTER TABLE checkin_daily DROP COLUMN auto_triggered_at`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`PRAGMA user_version=8;
DELETE FROM checkin_daily;
INSERT INTO checkin_daily(local_date,plan_key,planned_minute,auto_consumed) VALUES
('2026-12-02','fixture-a','08:30',1),
('2026-12-03','fixture-b','08:31',0);`); err != nil {
		_ = s.close()
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}

	for reopen := 0; reopen < 2; reopen++ {
		s, err = openStoreAt(dir, now)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 9 {
			_ = s.close()
			t.Fatalf("schema version = %d, %v; want 9", version, err)
		}
		rows, err := s.db.Query(`SELECT local_date,plan_key,planned_minute,auto_consumed,auto_triggered_at FROM checkin_daily ORDER BY local_date`)
		if err != nil {
			_ = s.close()
			t.Fatal(err)
		}
		type dailyRow struct {
			date, key, minute string
			consumed          int
			triggeredAt       sql.NullString
		}
		var got []dailyRow
		for rows.Next() {
			var row dailyRow
			if err := rows.Scan(&row.date, &row.key, &row.minute, &row.consumed, &row.triggeredAt); err != nil {
				_ = rows.Close()
				_ = s.close()
				t.Fatal(err)
			}
			got = append(got, row)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			_ = s.close()
			t.Fatal(err)
		}
		_ = rows.Close()
		want := []dailyRow{
			{date: "2026-12-02", key: "fixture-a", minute: "08:30", consumed: 1},
			{date: "2026-12-03", key: "fixture-b", minute: "08:31", consumed: 0},
		}
		if len(got) != len(want) {
			_ = s.close()
			t.Fatalf("daily rows = %+v; want %+v", got, want)
		}
		for i := range want {
			if got[i].date != want[i].date || got[i].key != want[i].key || got[i].minute != want[i].minute || got[i].consumed != want[i].consumed || got[i].triggeredAt.Valid {
				_ = s.close()
				t.Fatalf("daily row %d = %+v; want %+v with NULL trigger time", i, got[i], want[i])
			}
		}
		if err := s.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoreCheckinAutoTriggerClaim(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, id := newCheckinRefreshStore(t)
	enabled, start, end, zone, token := true, "08:30", "08:30", "Asia/Shanghai", "fixture-access"
	if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled, Token: &token}); err != nil {
		t.Fatal(err)
	}
	planAt := time.Date(2026, 12, 3, 8, 29, 0, 0, location)
	settings, plan, err := s.updateSettings(ctx, SettingsUpdate{
		CheckinAutoEnabled: &enabled, CheckinScheduleStart: &start, CheckinScheduleEnd: &end, CheckinTimezone: &zone,
	}, planAt)
	if err != nil || plan.Date != "2026-12-03" || plan.Minute != "08:30" {
		t.Fatalf("settings=%+v plan=%+v err=%v", settings, plan, err)
	}
	triggerAt := time.Date(2026, 12, 3, 8, 30, 5, 999_000_000, location)
	clockReads := 0
	claimed, err := s.claimAutoCheckinSites(ctx, func() time.Time {
		clockReads++
		return triggerAt
	}, settings, plan)
	if err != nil || len(claimed) != 1 || clockReads != 1 {
		t.Fatalf("first claim=%+v clockReads=%d err=%v", claimed, clockReads, err)
	}
	assertClaim := func(want string) {
		t.Helper()
		var consumed int
		var triggeredAt sql.NullString
		if err := s.db.QueryRow(`SELECT auto_consumed,auto_triggered_at FROM checkin_daily WHERE local_date=?`, plan.Date).Scan(&consumed, &triggeredAt); err != nil {
			t.Fatal(err)
		}
		if consumed != 1 || !triggeredAt.Valid || triggeredAt.String != want {
			t.Fatalf("consumed=%d triggeredAt=%+v; want 1 and %q", consumed, triggeredAt, want)
		}
	}
	assertClaim("2026-12-03T00:30:05Z")

	clockReads = 0
	retried, err := s.claimAutoCheckinSites(ctx, func() time.Time {
		clockReads++
		return triggerAt.Add(15 * time.Second)
	}, settings, plan)
	if err != nil || len(retried) != 0 || clockReads != 1 {
		t.Fatalf("retry=%+v clockReads=%d err=%v", retried, clockReads, err)
	}
	assertClaim("2026-12-03T00:30:05Z")

	dir := s.dataDir
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStoreAt(dir, planAt)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	var consumed int
	var triggeredAt sql.NullString
	if err := reopened.db.QueryRow(`SELECT auto_consumed,auto_triggered_at FROM checkin_daily WHERE local_date=?`, plan.Date).Scan(&consumed, &triggeredAt); err != nil || consumed != 1 || !triggeredAt.Valid || triggeredAt.String != "2026-12-03T00:30:05Z" {
		t.Fatalf("restart consumed=%d triggeredAt=%+v err=%v", consumed, triggeredAt, err)
	}

	for _, scenario := range []string{"no eligible site", "past end minute", "next day", "SQL rejection", "cancelled context"} {
		t.Run(scenario, func(t *testing.T) {
			store, siteID := newCheckinRefreshStore(t)
			scenarioSettings, siteStart, siteEnd, siteZone, siteToken := true, "08:30", "08:30", "Asia/Shanghai", "fixture-access"
			if scenario != "no eligible site" {
				if _, err := store.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: siteID, Enabled: &scenarioSettings, Token: &siteToken}); err != nil {
					t.Fatal(err)
				}
			}
			settings, dayPlan, err := store.updateSettings(ctx, SettingsUpdate{
				CheckinAutoEnabled: &scenarioSettings, CheckinScheduleStart: &siteStart, CheckinScheduleEnd: &siteEnd, CheckinTimezone: &siteZone,
			}, planAt)
			if err != nil {
				t.Fatal(err)
			}
			claimAt := time.Date(2026, 12, 3, 8, 30, 5, 0, location)
			if scenario == "past end minute" {
				claimAt = time.Date(2026, 12, 3, 8, 31, 0, 0, location)
			}
			if scenario == "next day" {
				claimAt = time.Date(2026, 12, 4, 8, 30, 5, 0, location)
			}
			if scenario == "SQL rejection" {
				if _, err := store.db.Exec(`CREATE TRIGGER reject_auto_claim BEFORE UPDATE OF auto_consumed ON checkin_daily BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
					t.Fatal(err)
				}
			}
			claimCtx := ctx
			if scenario == "cancelled context" {
				var cancel context.CancelFunc
				claimCtx, cancel = context.WithCancel(ctx)
				cancel()
			}
			reads := 0
			claimed, err := store.claimAutoCheckinSites(claimCtx, func() time.Time {
				reads++
				return claimAt
			}, settings, dayPlan)
			if len(claimed) != 0 || reads > 1 {
				t.Fatalf("claim=%+v clock reads=%d", claimed, reads)
			}
			switch scenario {
			case "SQL rejection":
				if err == nil || !strings.Contains(err.Error(), "fixture") {
					t.Fatalf("SQL rejection error = %v; want fixture", err)
				}
			case "cancelled context":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled claim error = %v; want context.Canceled", err)
				}
			default:
				if err != nil {
					t.Fatalf("claim error = %v", err)
				}
			}
			var consumed int
			var triggeredAt sql.NullString
			if err := store.db.QueryRow(`SELECT auto_consumed,auto_triggered_at FROM checkin_daily WHERE local_date=?`, dayPlan.Date).Scan(&consumed, &triggeredAt); err != nil || consumed != 0 || triggeredAt.Valid {
				t.Fatalf("rejected claim consumed=%d triggeredAt=%+v err=%v", consumed, triggeredAt, err)
			}
		})
	}
}

func TestStoreMigratesCheckinDailyV8Once(t *testing.T) {
	for _, trigger := range []string{"auto", "manual", "none", "previous", "invalid", "rollback"} {
		t.Run(trigger, func(t *testing.T) {
			s, id := newCheckinRefreshStore(t)
			ctx := t.Context()
			access, refresh, enabled := "migration-access", "migration-refresh", true
			if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled, Token: &access, RefreshToken: &refresh}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE settings SET checkin_auto_enabled=1,cleanup_timezone='Asia/Tokyo',usage_timezone='UTC'`); err != nil {
				t.Fatal(err)
			}
			var before []byte
			if err := s.db.QueryRow(`SELECT refresh_token_cipher FROM checkin_sites WHERE id=?`, id).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if trigger != "none" {
				kind, observed := "auto", "2026-12-02T23:30:00Z"
				if trigger == "manual" {
					kind = "manual"
				}
				if trigger == "previous" {
					observed = "2026-12-02T14:59:00Z"
				}
				if trigger == "invalid" {
					observed = "invalid"
				}
				if _, err := s.db.Exec(`INSERT INTO checkin_logs(batch_id,site_id,trigger_type,status,observed_at) VALUES('old',?,?, 'failed',?)`, id, kind, observed); err != nil {
					t.Fatal(err)
				}
			}
			// 物理移除 v8 字段与表，不能仅修改版本号冒充旧库。
			if _, err := s.db.Exec(`DROP TABLE IF EXISTS checkin_daily; ALTER TABLE settings DROP COLUMN checkin_schedule_start; ALTER TABLE settings DROP COLUMN checkin_schedule_end; PRAGMA user_version=7;`); err != nil {
				t.Fatal(err)
			}
			if trigger == "rollback" {
				if _, err := s.db.Exec(`INSERT INTO providers SELECT 'pending','codex-api-key','pending','pending','https://pending.example',api_key_cipher,api_key_fingerprint,NULL,created_at,updated_at FROM providers LIMIT 1;
CREATE TRIGGER reject_sync BEFORE INSERT ON checkin_sites BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
					t.Fatal(err)
				}
			}
			dir := s.dataDir
			if err := s.close(); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
			s, err := openStoreAt(dir, now)
			if trigger == "rollback" {
				if err == nil {
					s.close()
					t.Fatal("migration failure hidden")
				}
				db, err := sql.Open("sqlite", filepath.Join(dir, databaseFileName))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				var version, tableCount int
				if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 7 {
					t.Fatalf("version=%d err=%v", version, err)
				}
				if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='checkin_daily'`).Scan(&tableCount); err != nil || tableCount != 0 {
					t.Fatalf("partial table=%d err=%v", tableCount, err)
				}
				if has, err := tableHasColumn(ctx, db, "settings", "checkin_schedule_start"); err != nil || has {
					t.Fatalf("partial column=%v err=%v", has, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			settings, plan, err := s.checkinSettingsForDay(ctx, now)
			if err != nil || !settings.CheckinAutoEnabled || settings.CleanupTimezone != "Asia/Tokyo" || settings.CheckinScheduleStart != "08:00" || settings.CheckinScheduleEnd != "11:00" || plan.Consumed != (trigger == "auto") {
				t.Fatalf("settings=%+v plan=%+v err=%v", settings, plan, err)
			}
			var after []byte
			if err := s.db.QueryRow(`SELECT refresh_token_cipher FROM checkin_sites WHERE id=?`, id).Scan(&after); err != nil || !bytes.Equal(before, after) {
				t.Fatal("credential ciphertext changed")
			}
			plain, err := s.cipher.decrypt(after, siteAAD(id, "checkin-refresh-token"))
			if err != nil || plain != refresh {
				t.Fatal("credential lost")
			}
			var logCount int
			if err := s.db.QueryRow(`SELECT count(*) FROM checkin_logs`).Scan(&logCount); err != nil {
				t.Fatal(err)
			}
			wantLogs := 1
			if trigger == "none" {
				wantLogs = 0
			}
			if logCount != wantLogs {
				t.Fatalf("logs=%d want=%d", logCount, wantLogs)
			}
			if _, err := s.db.Exec(`DELETE FROM checkin_logs`); err != nil {
				t.Fatal(err)
			}
			if trigger != "auto" {
				if _, err := s.db.Exec(`INSERT INTO checkin_logs(batch_id,site_id,trigger_type,status,observed_at) VALUES('later',?,'auto','failed','2026-12-02T23:30:00Z')`, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.close(); err != nil {
				t.Fatal(err)
			}
			s, err = openStoreAt(dir, now)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			_, plan, err = s.checkinSettingsForDay(ctx, now)
			if err != nil || plan.Consumed != (trigger == "auto") {
				t.Fatalf("migration reinitialized: %+v %v", plan, err)
			}
		})
	}
}

func TestStoreCheckinRefreshMigration(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			s, id := newCheckinRefreshStore(t)
			ctx := context.Background()
			token, mode, enabled := "old-access-secret-1234", "zz", true
			if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Token: &token, ProtocolMode: &mode, Enabled: &enabled}); err != nil {
				t.Fatal(err)
			}
			if err := s.recordCheckinResult(ctx, "migration", "manual", CheckinResult{SiteID: id, DetectedProtocol: "zz", Status: "failed", Message: "preserved"}); err != nil {
				t.Fatal(err)
			}
			// 使用无新列的 v6 物理表，不以修改 user_version 冒充旧表。
			_, err := s.db.Exec(`PRAGMA foreign_keys=OFF;
CREATE TABLE old_sites (id TEXT PRIMARY KEY, origin TEXT NOT NULL UNIQUE, name TEXT NOT NULL,
enabled INTEGER NOT NULL DEFAULT 0, protocol_mode TEXT NOT NULL DEFAULT 'auto', detected_protocol TEXT NOT NULL DEFAULT '',
token_cipher BLOB, token_fingerprint TEXT NOT NULL DEFAULT '', last_status TEXT NOT NULL DEFAULT '', last_message TEXT NOT NULL DEFAULT '',
last_reward REAL, last_unit TEXT NOT NULL DEFAULT '', last_checkin_at TEXT, last_scheduled_slot TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
INSERT INTO old_sites SELECT id,origin,name,enabled,protocol_mode,detected_protocol,token_cipher,token_fingerprint,last_status,last_message,last_reward,last_unit,last_checkin_at,'old-slot',created_at,updated_at FROM checkin_sites;
DROP TABLE checkin_sites; ALTER TABLE old_sites RENAME TO checkin_sites; PRAGMA user_version=6; PRAGMA foreign_keys=ON;`)
			if err != nil {
				t.Fatal(err)
			}
			if partial {
				if _, err := s.db.Exec(`ALTER TABLE checkin_sites ADD COLUMN refresh_token_cipher BLOB`); err != nil {
					t.Fatal(err)
				}
			}
			dir := s.dataDir
			_ = s.close()
			for i := 0; i < 2; i++ {
				s, err = openStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				var version int
				if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 9 {
					t.Fatalf("version=%d err=%v", version, err)
				}
				views, err := s.checkinSiteViews(ctx)
				if err != nil || len(views) != 1 {
					t.Fatalf("views=%+v err=%v", views, err)
				}
				v := views[0]
				if v.ID != id || !v.Enabled || !v.TokenConfigured || v.TokenHint != "****1234" || v.RefreshTokenConfigured || v.ProtocolMode != "zz" || v.DetectedProtocol != "zz" || v.LastStatus != "failed" || v.LastMessage != "preserved" || v.LastScheduledSlot != "old-slot" {
					t.Fatalf("migration changed site: %+v", v)
				}
				logs, err := s.checkinLogs(ctx, id, 10, 0)
				if err != nil || len(logs) != 1 || logs[0].Message != "preserved" {
					t.Fatalf("logs=%+v err=%v", logs, err)
				}
				_ = s.close()
			}
		})
	}
}

func TestStoreCheckinRefreshSecrets(t *testing.T) {
	s, id := newCheckinRefreshStore(t)
	ctx := context.Background()
	access, refresh := "access-private-1234", "refresh-private-9876"
	v, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Token: &access, RefreshToken: &refresh})
	if err != nil || !v.RefreshTokenConfigured || v.RefreshTokenHint != "****9876" {
		t.Fatalf("view=%+v err=%v", v, err)
	}
	var encrypted []byte
	var fp string
	if err := s.db.QueryRow(`SELECT refresh_token_cipher,refresh_token_fingerprint FROM checkin_sites WHERE id=?`, id).Scan(&encrypted, &fp); err != nil {
		t.Fatal(err)
	}
	plain, err := s.cipher.decrypt(encrypted, siteAAD(id, "checkin-refresh-token"))
	if err != nil || plain != refresh || fp != s.cipher.fingerprint(refresh) {
		t.Fatal("refresh encryption/fingerprint mismatch")
	}
	if _, err := s.cipher.decrypt(encrypted, siteAAD(id, "checkin-token")); err == nil {
		t.Fatal("wrong AAD accepted")
	}
	v, err = s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id})
	if err != nil || !v.RefreshTokenConfigured {
		t.Fatalf("nil update cleared refresh: %+v %v", v, err)
	}
	for _, field := range []string{"token", "refresh"} {
		if err := s.recordCheckinResult(ctx, "expired", "manual", CheckinResult{SiteID: id, Status: "token_expired", DetectedProtocol: "zz"}); err != nil {
			t.Fatal(err)
		}
		blank := "  "
		u := CheckinSiteUpdate{SiteID: id}
		if field == "token" {
			u.Token = &blank
		} else {
			u.RefreshToken = &blank
		}
		v, err = s.updateCheckinSite(ctx, u)
		if err != nil || v.LastStatus != "" || v.DetectedProtocol != "zz" {
			t.Fatalf("reset: %+v %v", v, err)
		}
		if field == "token" && !v.RefreshTokenConfigured {
			t.Fatal("cleared other credential")
		}
	}
	short := "abc"
	v, err = s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, RefreshToken: &short})
	if err != nil || v.RefreshTokenHint != "****" {
		t.Fatalf("short hint: %+v %v", v, err)
	}
	encoded, _ := json.Marshal(v)
	if strings.Contains(string(encoded), refresh) || strings.Contains(string(encoded), access) {
		t.Fatal("view leaked credential")
	}
	assertFilesDoNotContain(t, s.dataDir, []string{access, refresh})
}

func TestStoreCheckinRefreshCandidates(t *testing.T) {
	for _, trigger := range []string{"manual", "auto", "single"} {
		t.Run(trigger, func(t *testing.T) {
			s, id := newCheckinRefreshStore(t)
			ctx := context.Background()
			enabled, refresh := true, "refresh-only-1234"
			if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled, RefreshToken: &refresh}); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 3, 8, 30, 10, 0, time.UTC)
			claim := func(day time.Time) ([]CheckinSiteSecret, error) { return claimStoreTestDay(t, s, day) }
			var ids []string
			if trigger == "single" {
				ids = []string{id}
			}
			first := func() ([]CheckinSiteSecret, error) {
				if trigger == "auto" {
					return claim(now)
				}
				return s.claimCheckinSites(ctx, "one", ids)
			}
			claimed, err := first()
			if err != nil || len(claimed) != 1 || claimed[0].Token != "" || claimed[0].RefreshToken != refresh {
				t.Fatalf("refresh-only omitted: %+v %v", claimed, err)
			}
			again, err := first()
			if len(again) != 0 || (trigger != "auto" && err != errCheckinSameMinute) || (trigger == "auto" && err != nil) {
				t.Fatalf("duplicate claim: %+v %v", again, err)
			}
			now = now.AddDate(0, 0, 1)
			if err := s.recordCheckinResult(ctx, "exp", "auto", CheckinResult{SiteID: id, Status: "token_expired"}); err != nil {
				t.Fatal(err)
			}
			if got, err := claim(now); err != nil || len(got) != 0 {
				t.Fatalf("expired auto: %+v %v", got, err)
			}
			if got, err := s.claimCheckinSites(ctx, "two", nil); err != nil || len(got) != 1 {
				t.Fatalf("expired manual: %+v %v", got, err)
			}
			updated := "updated-credential"
			update := CheckinSiteUpdate{SiteID: id, RefreshToken: &updated}
			if trigger == "single" {
				update.Token, update.RefreshToken = &updated, nil
			}
			if _, err := s.updateCheckinSite(ctx, update); err != nil {
				t.Fatal(err)
			}
			if got, err := claim(now); err != nil || len(got) != 1 {
				t.Fatalf("updated credential not eligible: %+v %v", got, err)
			}
			enabled = false
			if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled}); err != nil {
				t.Fatal(err)
			}
			if got, err := s.claimCheckinSites(ctx, "three", nil); err != nil || len(got) != 0 {
				t.Fatalf("disabled: %+v %v", got, err)
			}
			empty := ""
			if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, RefreshToken: &empty}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Token: &empty}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.claimCheckinSites(ctx, "four", []string{id}); err == nil {
				t.Fatal("empty credentials accepted")
			}
		})
	}
}

func TestStoreCheckinCredentialRotationCAS(t *testing.T) {
	for _, operation := range []string{"same access", "new access", "clear access", "new refresh", "clear refresh", "clear both", "empty access clear", "metadata"} {
		t.Run(operation, func(t *testing.T) {
			s, id := newCheckinRefreshStore(t)
			access, refresh := "old-access", "old-refresh"
			if operation == "empty access clear" {
				access = ""
			}
			if _, err := s.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, Token: &access, RefreshToken: &refresh}); err != nil {
				t.Fatal(err)
			}
			sites, _ := s.checkinSiteViews(t.Context())
			origin := sites[0].Origin
			before, found, err := s.webCredentialsByOrigin(t.Context(), origin)
			if err != nil || !found {
				t.Fatalf("credentials found=%v err=%v", found, err)
			}
			u := CheckinSiteUpdate{SiteID: id}
			switch operation {
			case "same access":
				u.Token = ptrString(access)
			case "new access":
				u.Token = ptrString("manual-access")
			case "clear access", "empty access clear":
				u.Token = ptrString("")
			case "new refresh":
				u.RefreshToken = ptrString("manual-refresh")
			case "clear refresh":
				u.RefreshToken = ptrString("")
			case "clear both":
				u.Token, u.RefreshToken = ptrString(""), ptrString("")
			case "metadata":
				u.ProtocolMode = ptrString("zz")
			}
			if _, err := s.updateCheckinSite(t.Context(), u); err != nil {
				t.Fatal(err)
			}
			manual, _, err := s.webCredentialsByOrigin(t.Context(), origin)
			if err != nil {
				t.Fatal(err)
			}
			ok, err := s.persistCheckinTokens(t.Context(), before, "background-access", "background-refresh", webRefreshBalance)
			if err != nil || ok != (operation == "metadata") {
				t.Fatalf("CAS applied=%v err=%v", ok, err)
			}
			if operation != "metadata" {
				got, _, err := s.webCredentialsByOrigin(t.Context(), origin)
				if err != nil || got.token != manual.token || got.refreshToken != manual.refreshToken || !bytes.Equal(got.tokenCipher, manual.tokenCipher) || !bytes.Equal(got.refreshCipher, manual.refreshCipher) {
					t.Fatal("manual credential overwritten")
				}
			}
			assertFilesDoNotContain(t, s.dataDir, []string{"old-access", refresh, "manual-access", "manual-refresh", "background-access", "background-refresh"})
		})
	}
	for _, use := range []webRefreshUse{webRefreshBalance, webRefreshCheckin} {
		t.Run(fmt.Sprint("state isolation ", use), func(t *testing.T) {
			s, id := newCheckinRefreshStore(t)
			if _, err := s.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, Token: ptrString("access"), RefreshToken: ptrString("refresh")}); err != nil {
				t.Fatal(err)
			}
			observed := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
			if err := s.recordCheckinResult(t.Context(), "previous", "auto", CheckinResult{SiteID: id, DetectedProtocol: "zz", Status: "token_expired", Message: "preserve", Reward: floatPointer(3), Unit: "USD", ObservedAt: observed}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE checkin_sites SET last_scheduled_slot='manual-slot'; INSERT INTO checkin_daily(local_date,plan_key,planned_minute,auto_consumed) VALUES('2026-12-03','fixture','08:30',1) ON CONFLICT(local_date) DO UPDATE SET plan_key='fixture',planned_minute='08:30',auto_consumed=1`); err != nil {
				t.Fatal(err)
			}
			views, _ := s.checkinSiteViews(t.Context())
			before, _, err := s.webCredentialsByOrigin(t.Context(), views[0].Origin)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := s.persistCheckinTokens(t.Context(), before, "new-access", "new-refresh", use); err != nil || !ok {
				t.Fatalf("applied=%v err=%v", ok, err)
			}
			views, _ = s.checkinSiteViews(t.Context())
			v := views[0]
			wantStatus, wantMessage := "token_expired", "preserve"
			if use == webRefreshCheckin {
				wantStatus, wantMessage = "", ""
			}
			if v.LastStatus != wantStatus || v.LastMessage != wantMessage || v.DetectedProtocol != "zz" || v.LastScheduledSlot != "manual-slot" || v.LastReward == nil || *v.LastReward != 3 || v.LastUnit != "USD" || v.LastCheckinAt == nil || !v.LastCheckinAt.Equal(observed) {
				t.Fatalf("state changed: %+v", v)
			}
			var consumed int
			var key, minute string
			if err := s.db.QueryRow(`SELECT plan_key,planned_minute,auto_consumed FROM checkin_daily WHERE local_date='2026-12-03'`).Scan(&key, &minute, &consumed); err != nil || key != "fixture" || minute != "08:30" || consumed != 1 {
				t.Fatal("daily state changed")
			}
			logs, err := s.checkinLogs(t.Context(), id, 10, 0)
			if err != nil || len(logs) != 1 || logs[0].Status != "token_expired" || logs[0].Message != "preserve" {
				t.Fatal("logs changed")
			}
		})
	}
}

func TestStoreCheckinRefreshRotationAtomic(t *testing.T) {
	s, id := newCheckinRefreshStore(t)
	ctx := context.Background()
	sites, _ := s.checkinSiteViews(ctx)
	before, _, err := s.webCredentialsByOrigin(ctx, sites[0].Origin)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := s.persistCheckinTokens(ctx, before, "new-access-1234", "new-refresh-9876", webRefreshCheckin); err != nil || !applied {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	missing := before
	missing.siteID = "missing"
	if applied, err := s.persistCheckinTokens(ctx, missing, "a", "r", webRefreshCheckin); err != nil || applied {
		t.Fatal("missing site accepted")
	}
	before, _, err = s.webCredentialsByOrigin(ctx, sites[0].Origin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_rotation BEFORE UPDATE OF refresh_token_cipher ON checkin_sites BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.persistCheckinTokens(ctx, before, "discarded-access", "discarded-refresh", webRefreshCheckin); err == nil {
		t.Fatal("write failure hidden")
	}
	if err := s.recordCheckinResult(ctx, "failed", "manual", CheckinResult{SiteID: id, Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	dir := s.dataDir
	_ = s.close()
	s, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := s.checkinSiteSecrets(ctx, tx, []string{id}, "manual")
	_ = tx.Rollback()
	if err != nil || len(secrets) != 1 || secrets[0].Token != "new-access-1234" || secrets[0].RefreshToken != "new-refresh-9876" {
		t.Fatalf("rotation lost: %+v %v", secrets, err)
	}
	var a, r string
	if err := s.db.QueryRow(`SELECT token_fingerprint,refresh_token_fingerprint FROM checkin_sites WHERE id=?`, id).Scan(&a, &r); err != nil || a != s.cipher.fingerprint("new-access-1234") || r != s.cipher.fingerprint("new-refresh-9876") {
		t.Fatal("rotation fingerprints incorrect")
	}
	assertFilesDoNotContain(t, dir, []string{"new-access-1234", "new-refresh-9876", "discarded-access", "discarded-refresh"})
}

func claimStoreTestDay(t *testing.T, s *store, now time.Time) ([]CheckinSiteSecret, error) {
	t.Helper()
	ctx := t.Context()
	enabled, minute, zone := true, "08:30", "UTC"
	settings, _, err := s.updateSettings(ctx, SettingsUpdate{CheckinAutoEnabled: &enabled, CheckinScheduleStart: &minute, CheckinScheduleEnd: &minute, CheckinTimezone: &zone}, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_, plan, err := s.checkinSettingsForDay(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	return s.claimAutoCheckinSites(ctx, func() time.Time { return now }, settings, plan)
}

func TestStoreCheckinLogsBoundedAt500(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() error = %v", err)
	}
	defer func() { _ = storage.close() }()

	if _, err := storage.replaceProviders(ctx, []ProviderInput{
		{SourceType: "codex-api-key", SourceRef: "r1", Name: "Site1", BaseURL: "https://s1.example.com", APIKey: "sk-1"},
		{SourceType: "codex-api-key", SourceRef: "r2", Name: "Site2", BaseURL: "https://s2.example.com", APIKey: "sk-2"},
	}); err != nil {
		t.Fatal(err)
	}
	sites, err := storage.checkinSiteViews(ctx)
	if err != nil || len(sites) != 2 {
		t.Fatalf("sites = %+v, %v", sites, err)
	}
	var site1ID, site2ID string
	for _, s := range sites {
		if s.Origin == "https://s1.example.com" {
			site1ID = s.ID
		} else {
			site2ID = s.ID
		}
	}
	enabledTrue := true
	tok1 := "tok-site-1"
	if _, err := storage.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site1ID, Enabled: &enabledTrue, Token: &tok1}); err != nil {
		t.Fatal(err)
	}

	day1 := time.Date(2026, 12, 3, 8, 30, 10, 0, time.UTC)
	claimed, err := claimStoreTestDay(t, storage, day1)
	if err != nil || len(claimed) != 1 || claimed[0].ID != site1ID {
		t.Fatalf("first claim = %+v, %v", claimed, err)
	}
	claimedAgain, err := claimStoreTestDay(t, storage, day1)
	if err != nil || len(claimedAgain) != 0 {
		t.Fatalf("second claim same slot = %+v, %v", claimedAgain, err)
	}

	tok2 := "tok-site-2"
	if _, err := storage.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site2ID, Enabled: &enabledTrue, Token: &tok2}); err != nil {
		t.Fatal(err)
	}
	claimedNewSite, err := claimStoreTestDay(t, storage, day1)
	if err != nil || len(claimedNewSite) != 0 {
		t.Fatalf("newly enabled site reopened the consumed day = %+v, %v", claimedNewSite, err)
	}

	const manualSlot = "2026-12-03 08:30"
	if manual, err := storage.claimCheckinSites(ctx, manualSlot, []string{site1ID}); err != nil || len(manual) != 1 {
		t.Fatalf("manual claim after auto = %+v, %v", manual, err)
	}
	claimedNextDay, err := claimStoreTestDay(t, storage, day1.AddDate(0, 0, 1))
	if err != nil || len(claimedNextDay) != 2 {
		t.Fatalf("next day claim = %+v, %v", claimedNextDay, err)
	}

	baseTime := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	for i := 1; i <= 520; i++ {
		reward := float64(i)
		errRec := storage.recordCheckinResult(ctx, fmt.Sprintf("b-%d", i), "auto", CheckinResult{
			SiteID:           site1ID,
			Protocol:         "xingchi",
			DetectedProtocol: "xingchi",
			Status:           "success",
			Reward:           &reward,
			Unit:             "USD",
			Message:          fmt.Sprintf("msg-%d", i),
			ObservedAt:       baseTime.Add(time.Duration(i) * time.Second),
		})
		if errRec != nil {
			t.Fatalf("recordCheckinResult(%d) error = %v", i, errRec)
		}
	}

	var total int
	if err := storage.db.QueryRow(`SELECT COUNT(*) FROM checkin_logs`).Scan(&total); err != nil || total != 500 {
		t.Fatalf("checkin_logs count = %d, %v; want 500", total, err)
	}
	logs, err := storage.checkinLogs(ctx, site1ID, 10, 0)
	if err != nil || len(logs) != 10 || logs[0].Message != "msg-520" || logs[9].Message != "msg-511" {
		t.Fatalf("latest logs = %+v, %v", logs, err)
	}
	viewsAfter, err := storage.checkinSiteViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range viewsAfter {
		if v.ID == site1ID {
			if v.LastStatus != "success" || v.LastReward == nil || *v.LastReward != 520 || v.LastUnit != "USD" || v.LastScheduledSlot != manualSlot {
				t.Fatalf("site1 view after logs = %+v", v)
			}
		}
	}
}

func TestStoreCheckinZZPersistenceAndProtocolMode(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), dataDirectory)
	storage, err := openStore(dataDir)
	if err != nil {
		t.Fatalf("openStore() error = %v", err)
	}
	defer func() { _ = storage.close() }()

	if _, err := storage.replaceProviders(ctx, []ProviderInput{
		{SourceType: "codex-api-key", SourceRef: "zz-r1", Name: "ZZHub", BaseURL: "https://zz.example.com/v1", APIKey: "sk-zz"},
	}); err != nil {
		t.Fatal(err)
	}
	sites, err := storage.checkinSiteViews(ctx)
	if err != nil || len(sites) != 1 {
		t.Fatalf("sites = %+v, %v", sites, err)
	}
	siteID := sites[0].ID
	mode := checkinProtocolZZ
	updated, err := storage.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: siteID, ProtocolMode: &mode})
	if err != nil || updated.ProtocolMode != checkinProtocolZZ {
		t.Fatalf("updateCheckinSite(zz) = %+v, %v", updated, err)
	}

	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	if err := storage.recordCheckinResult(ctx, "batch-zz-1", "manual", CheckinResult{
		SiteID:           siteID,
		Protocol:         checkinProtocolZZ,
		DetectedProtocol: checkinProtocolZZ,
		Status:           checkinStatusFailed,
		Message:          "zz_inactive",
		Error:            "",
		ObservedAt:       now,
	}); err != nil {
		t.Fatalf("recordCheckinResult(zz) error = %v", err)
	}
	views, err := storage.checkinSiteViews(ctx)
	if err != nil || len(views) != 1 {
		t.Fatalf("checkinSiteViews() = %+v, %v", views, err)
	}
	if views[0].DetectedProtocol != checkinProtocolZZ || views[0].LastStatus != checkinStatusFailed || views[0].LastMessage != "zz_inactive" {
		t.Fatalf("persisted zz site view = %+v", views[0])
	}
	logs, err := storage.checkinLogs(ctx, siteID, 5, 0)
	if err != nil || len(logs) != 1 {
		t.Fatalf("checkinLogs() = %+v, %v", logs, err)
	}
	if logs[0].Protocol != checkinProtocolZZ || logs[0].Status != checkinStatusFailed || logs[0].Message != "zz_inactive" || logs[0].Error != "" {
		t.Fatalf("persisted zz log = %+v", logs[0])
	}
}

func assertFilesDoNotContain(t *testing.T, directory string, secrets []string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read data directory: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		content, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		for _, secret := range secrets {
			if bytes.Contains(content, []byte(secret)) {
				t.Fatalf("%s contains plaintext secret %q", entry.Name(), secret)
			}
		}
	}
}
