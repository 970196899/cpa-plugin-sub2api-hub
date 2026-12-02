package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testProber struct {
	delay    time.Duration
	release  <-chan struct{}
	started  chan ProviderSecret
	settings chan Settings

	active atomic.Int32
	max    atomic.Int32
	mu     sync.Mutex
	calls  []string
}

func (p *testProber) Probe(ctx context.Context, provider ProviderSecret, settings Settings) BalanceSnapshot {
	active := p.active.Add(1)
	defer p.active.Add(-1)
	for {
		maximum := p.max.Load()
		if active <= maximum || p.max.CompareAndSwap(maximum, active) {
			break
		}
	}
	p.mu.Lock()
	p.calls = append(p.calls, provider.ID)
	p.mu.Unlock()
	if p.started != nil {
		select {
		case p.started <- provider:
		default:
		}
	}
	if p.settings != nil {
		select {
		case p.settings <- settings:
		default:
		}
	}
	if p.release != nil {
		select {
		case <-ctx.Done():
			return BalanceSnapshot{Error: "cancelled"}
		case <-p.release:
		}
	} else if p.delay > 0 {
		select {
		case <-ctx.Done():
			return BalanceSnapshot{Error: "cancelled"}
		case <-time.After(p.delay):
		}
	}
	if provider.Name == "fail" {
		return BalanceSnapshot{Error: "expected failure"}
	}
	remaining := 10.0
	return BalanceSnapshot{Success: true, Remaining: &remaining, Unit: "USD"}
}

func TestRefreshHonorsConcurrencyAndIsolatesFailures(t *testing.T) {
	prober := &testProber{delay: 40 * time.Millisecond}
	app := newTestApplication(t, prober)
	providers := []ProviderInput{
		testProviderInput(1, "one"),
		testProviderInput(2, "two"),
		testProviderInput(3, "fail"),
		testProviderInput(4, "four"),
	}
	views, err := app.replaceProviders(context.Background(), providers)
	if err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	concurrency := 2
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{Concurrency: &concurrency}); err != nil {
		t.Fatalf("updateSettings() error = %v", err)
	}
	_, done, err := app.startRefreshWithDone(context.Background(), "manual", nil)
	if err != nil {
		t.Fatalf("startRefreshWithDone() error = %v", err)
	}
	waitDone(t, done)
	if got := prober.max.Load(); got != 2 {
		t.Fatalf("maximum concurrency = %d, want 2", got)
	}
	batch, err := app.store.latestBatch(context.Background())
	if err != nil {
		t.Fatalf("latestBatch() error = %v", err)
	}
	if batch == nil || batch.Status != "completed_with_errors" || batch.Succeeded != 3 || batch.Failed != 1 || batch.Completed != 4 {
		t.Fatalf("batch = %+v", batch)
	}
	for _, view := range views {
		history, err := app.history(context.Background(), view.ID, 10, 0)
		if err != nil || len(history) != 1 {
			t.Fatalf("history(%s) = %+v, %v", view.ID, history, err)
		}
	}
}

func TestRefreshRejectsOverlappingBatch(t *testing.T) {
	release := make(chan struct{})
	prober := &testProber{release: release, started: make(chan ProviderSecret, 1)}
	app := newTestApplication(t, prober)
	if _, err := app.replaceProviders(context.Background(), []ProviderInput{testProviderInput(1, "one")}); err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	_, done, err := app.startRefreshWithDone(context.Background(), "manual", nil)
	if err != nil {
		t.Fatalf("startRefreshWithDone() error = %v", err)
	}
	select {
	case <-prober.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first refresh did not start")
	}
	if _, err := app.startRefresh(context.Background(), "manual", nil); !errors.Is(err, errRefreshRunning) {
		t.Fatalf("overlapping start error = %v, want %v", err, errRefreshRunning)
	}
	if _, err := app.replaceProviders(context.Background(), []ProviderInput{testProviderInput(1, "one")}); !errors.Is(err, errRefreshRunning) {
		t.Fatalf("replace during refresh error = %v, want %v", err, errRefreshRunning)
	}
	close(release)
	waitDone(t, done)
}

func TestAutomaticRefreshWaitsForIntervalAndRuns(t *testing.T) {
	release := make(chan struct{})
	prober := &testProber{release: release, started: make(chan ProviderSecret, 2)}
	app := newTestApplication(t, prober)
	if _, err := app.replaceProviders(context.Background(), []ProviderInput{testProviderInput(1, "one")}); err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	auto := true
	interval := 1
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{AutoRefresh: &auto, RefreshIntervalMinutes: &interval}); err != nil {
		t.Fatalf("enable automatic refresh: %v", err)
	}
	select {
	case <-prober.started:
		t.Fatal("settings notification triggered an immediate refresh")
	case <-time.After(100 * time.Millisecond):
	}

	if _, err := app.store.db.ExecContext(context.Background(), "UPDATE settings SET refresh_interval_minutes = 0 WHERE id = 1"); err != nil {
		t.Fatalf("set test interval: %v", err)
	}
	app.notifyScheduler()
	select {
	case <-prober.started:
	case <-time.After(2 * time.Second):
		t.Fatal("automatic refresh did not start")
	}
	auto = false
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{AutoRefresh: &auto}); err != nil {
		t.Fatalf("disable automatic refresh: %v", err)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for app.activeStatus() != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	batch, err := app.store.latestBatch(context.Background())
	if err != nil || batch == nil || batch.Trigger != "auto" || batch.Status != "completed" {
		t.Fatalf("automatic batch = %+v, %v", batch, err)
	}
}

func TestUsageSettingsValidation(t *testing.T) {
	app := newTestApplication(t, &testProber{})
	for _, days := range []int{0, maxUsageDays + 1} {
		if _, err := app.updateSettings(context.Background(), SettingsUpdate{UsageDays: &days}); err == nil {
			t.Fatalf("usage_days %d error = nil", days)
		}
	}
	invalidDate := "2026-02-30"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{UsageStartDate: &invalidDate}); err == nil {
		t.Fatal("invalid usage_start_date error = nil")
	}
	invalidTimezone := "Not/A-Timezone"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{UsageTimezone: &invalidTimezone}); err == nil {
		t.Fatal("invalid usage_timezone error = nil")
	}

	days := 7
	startDate, endDate, timezone := "2026-07-01", "2026-07-31", "Asia/Shanghai"
	settings, err := app.updateSettings(context.Background(), SettingsUpdate{
		UsageDays: &days, UsageStartDate: &startDate, UsageEndDate: &endDate, UsageTimezone: &timezone,
	})
	if err != nil || settings.UsageDays != days || settings.UsageTimezone != timezone {
		t.Fatalf("valid usage settings = %+v, %v", settings, err)
	}

	startDate = "2026-08-01"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{UsageStartDate: &startDate}); err == nil {
		t.Fatal("inverted persisted usage date range error = nil")
	}
}

func TestRetryCountValidation(t *testing.T) {
	for _, retryCount := range []int{-1, 6} {
		if err := validateSettingsUpdate(&SettingsUpdate{RetryCount: &retryCount}); err == nil {
			t.Fatalf("retry_count %d error = nil", retryCount)
		}
	}
}

func TestCleanupHistoryValidation(t *testing.T) {
	app := newTestApplication(t, &testProber{})
	providers, err := app.replaceProviders(context.Background(), []ProviderInput{testProviderInput(1, "one")})
	if err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	providerID := providers[0].ID
	for _, test := range []struct {
		name       string
		days       int
		beforeDate string
	}{
		{name: "negative days", days: -1},
		{name: "both ranges", days: 7, beforeDate: "2026-08-01"},
		{name: "invalid date", beforeDate: "2026-02-30"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := app.cleanupHistory(context.Background(), []string{providerID}, test.days, test.beforeDate); err == nil {
				t.Fatal("cleanupHistory() error = nil")
			}
		})
	}
	_, done, err := app.startRefreshWithDone(context.Background(), "manual", []string{providerID})
	if err != nil {
		t.Fatalf("startRefreshWithDone() error = %v", err)
	}
	waitDone(t, done)
	deleted, err := app.cleanupHistory(context.Background(), []string{providerID}, 0, "")
	if err != nil || deleted != 1 {
		t.Fatalf("cleanupHistory(all) = %d, %v", deleted, err)
	}
	history, err := app.history(context.Background(), providerID, 10, 0)
	if err != nil || len(history) != 0 {
		t.Fatalf("history after cleanup = %+v, %v", history, err)
	}
	state, err := app.state(context.Background())
	if err != nil || len(state.Providers) != 1 || state.Providers[0].Latest != nil {
		t.Fatalf("state after cleanup = %+v, %v", state.Providers, err)
	}
}

func TestRefreshUsesPersistedUsageQuerySettings(t *testing.T) {
	prober := &testProber{settings: make(chan Settings, 1)}
	app := newTestApplication(t, prober)
	if _, err := app.replaceProviders(context.Background(), []ProviderInput{testProviderInput(1, "one")}); err != nil {
		t.Fatalf("replaceProviders() error = %v", err)
	}
	days := 7
	startDate, endDate, timezone := "2026-07-01", "2026-07-31", "Asia/Shanghai"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{
		UsageDays: &days, UsageStartDate: &startDate, UsageEndDate: &endDate, UsageTimezone: &timezone,
	}); err != nil {
		t.Fatalf("updateSettings() error = %v", err)
	}
	_, done, err := app.startRefreshWithDone(context.Background(), "manual", nil)
	if err != nil {
		t.Fatalf("startRefreshWithDone() error = %v", err)
	}
	select {
	case got := <-prober.settings:
		if got.UsageDays != days || got.UsageStartDate != startDate || got.UsageEndDate != endDate || got.UsageTimezone != timezone {
			t.Fatalf("probe settings = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not receive settings")
	}
	waitDone(t, done)
}

func newTestApplication(t *testing.T, prober balanceProber) *application {
	t.Helper()
	app, err := newApplication(t.TempDir(), prober)
	if err != nil {
		t.Fatalf("newApplication() error = %v", err)
	}
	t.Cleanup(func() {
		if err := app.close(); err != nil {
			t.Errorf("close application: %v", err)
		}
	})
	return app
}

func testProviderInput(index int, name string) ProviderInput {
	return ProviderInput{
		SourceType: "openai-compatibility",
		SourceRef:  fmt.Sprintf("auth-%d", index),
		Name:       name,
		BaseURL:    fmt.Sprintf("https://sub2api-%d.example.com", index),
		APIKey:     fmt.Sprintf("sk-test-%d", index),
	}
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not finish")
	}
}
