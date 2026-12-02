package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
	updated, err := storage.updateSettings(ctx, SettingsUpdate{
		GlobalProxy: &proxy, Concurrency: &concurrency, TimeoutSeconds: &timeout, RetryCount: &retryCount,
		RefreshIntervalMinutes: &interval, AutoRefresh: &auto,
		UsageDays: &usageDays, UsageStartDate: &usageStartDate, UsageEndDate: &usageEndDate,
		UsageTimezone: &usageTimezone,
	})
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
