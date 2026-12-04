package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func newTestApplicationWithDeps(t *testing.T, prober balanceProber, exec checkinExecutor, nowFn func() time.Time) *application {
	t.Helper()
	app, err := newApplicationWithDeps(t.TempDir(), prober, exec, nowFn)
	if err != nil {
		t.Fatalf("newApplicationWithDeps() error = %v", err)
	}
	t.Cleanup(func() {
		if err := app.close(); err != nil {
			t.Errorf("close application: %v", err)
		}
	})
	return app
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not finish")
	}
}

type testCheckinExecutor struct {
	delay     time.Duration
	release   <-chan struct{}
	started   chan CheckinSiteSecret
	proxies   chan string
	resultFn  func(site CheckinSiteSecret, proxyURL string) CheckinResult
	callCount atomic.Int32
}

func (e *testCheckinExecutor) Execute(ctx context.Context, site CheckinSiteSecret, proxyURL string, settings Settings) CheckinResult {
	e.callCount.Add(1)
	if e.started != nil {
		select {
		case e.started <- site:
		default:
		}
	}
	if e.proxies != nil {
		select {
		case e.proxies <- proxyURL:
		default:
		}
	}
	if e.release != nil {
		select {
		case <-ctx.Done():
			return CheckinResult{SiteID: site.ID, Status: checkinStatusFailed, Error: "canceled", ObservedAt: time.Now().UTC()}
		case <-e.release:
		}
	} else if e.delay > 0 {
		select {
		case <-ctx.Done():
			return CheckinResult{SiteID: site.ID, Status: checkinStatusFailed, Error: "canceled", ObservedAt: time.Now().UTC()}
		case <-time.After(e.delay):
		}
	}
	if e.resultFn != nil {
		return e.resultFn(site, proxyURL)
	}
	reward := 1.0
	return CheckinResult{
		SiteID:           site.ID,
		Protocol:         checkinProtocolXingchi,
		DetectedProtocol: checkinProtocolXingchi,
		Status:           checkinStatusSuccess,
		Reward:           &reward,
		Unit:             "USD",
		Message:          "ok",
		ObservedAt:       time.Now().UTC(),
	}
}

func TestCheckinSettingsValidationAndTimezoneFallback(t *testing.T) {
	app := newTestApplication(t, &testProber{})
	for _, badTimes := range [][]string{
		{},
		{"25:00"},
		{"8:30"},
		{"12:60"},
	} {
		times := badTimes
		if _, err := app.updateSettings(context.Background(), SettingsUpdate{CheckinScheduleTimes: &times}); err == nil {
			t.Fatalf("CheckinScheduleTimes %v error = nil", badTimes)
		}
	}
	badTZ := "Invalid/Timezone_Name"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{CheckinTimezone: &badTZ}); err == nil {
		t.Fatal("invalid CheckinTimezone error = nil")
	}

	var manyTimes []string
	for i := 0; i < 25; i++ {
		manyTimes = append(manyTimes, fmt.Sprintf("08:%02d", 30+i))
	}
	if result, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinScheduleTimes: &manyTimes}); err != nil || len(result.CheckinScheduleTimes) != 25 {
		t.Fatalf("25 valid times: got %d, error=%v", len(result.CheckinScheduleTimes), err)
	}
	rawTimes := []string{"12:05", "08:30", "08:30"}
	autoCheckin := true
	settings, err := app.updateSettings(context.Background(), SettingsUpdate{
		CheckinAutoEnabled:   &autoCheckin,
		CheckinScheduleTimes: &rawTimes,
	})
	if err != nil {
		t.Fatalf("updateSettings() error = %v", err)
	}
	if !settings.CheckinAutoEnabled || len(settings.CheckinScheduleTimes) != 2 || settings.CheckinScheduleTimes[0] != "08:30" || settings.CheckinScheduleTimes[1] != "12:05" {
		t.Fatalf("normalized schedule times = %+v", settings.CheckinScheduleTimes)
	}

	if loc := resolveCheckinLocation(Settings{CheckinTimezone: "Asia/Tokyo", CleanupTimezone: "Asia/Shanghai", UsageTimezone: "UTC"}); loc.String() != "Asia/Tokyo" {
		t.Fatalf("loc(checkin) = %q, want Asia/Tokyo", loc.String())
	}
	if loc := resolveCheckinLocation(Settings{CleanupTimezone: "Asia/Shanghai", UsageTimezone: "UTC"}); loc.String() != "Asia/Shanghai" {
		t.Fatalf("loc(cleanup fallback) = %q, want Asia/Shanghai", loc.String())
	}
	if loc := resolveCheckinLocation(Settings{UsageTimezone: "UTC"}); loc.String() != "UTC" {
		t.Fatalf("loc(usage fallback) = %q, want UTC", loc.String())
	}
	if loc := resolveCheckinLocation(Settings{}); loc != time.Local {
		t.Fatalf("loc(default) = %v, want time.Local", loc)
	}
}

func TestCheckinProxyPriorityAndConcurrencyConflict(t *testing.T) {
	ctx := context.Background()
	alreadyDone := func(site CheckinSiteSecret, _ string) CheckinResult {
		return CheckinResult{
			SiteID:           site.ID,
			Protocol:         checkinProtocolXingchi,
			DetectedProtocol: checkinProtocolXingchi,
			Status:           checkinStatusAlreadyCheckedIn,
			Message:          "already",
			ObservedAt:       time.Now().UTC(),
		}
	}
	exec := &testCheckinExecutor{proxies: make(chan string, 10), resultFn: alreadyDone}
	clock := &testClock{now: time.Date(2026, 12, 3, 0, 26, 10, 0, time.UTC)}
	app := newTestApplicationWithDeps(t, &testProber{}, exec, clock.Now)

	pProxy := "http://127.0.0.1:18888"
	gProxy := "http://127.0.0.1:19999"
	if _, err := app.updateSettings(ctx, SettingsUpdate{GlobalProxy: &gProxy}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.replaceProviders(ctx, []ProviderInput{
		{SourceType: "codex-api-key", SourceRef: "r-a", Name: "Alpha", BaseURL: "https://site1.example.com/v1", APIKey: "sk-1"},
		{SourceType: "codex-api-key", SourceRef: "r-b", Name: "Beta", BaseURL: "https://site1.example.com/v2", APIKey: "sk-2", ProxyURL: &pProxy},
		{SourceType: "codex-api-key", SourceRef: "r-c", Name: "Gamma", BaseURL: "https://site2.example.com/v1", APIKey: "sk-3"},
	}); err != nil {
		t.Fatal(err)
	}
	st, err := app.state(ctx)
	if err != nil || len(st.CheckinSites) != 2 {
		t.Fatalf("state sites = %+v, %v", st.CheckinSites, err)
	}
	var site1ID, site2ID string
	for _, s := range st.CheckinSites {
		if s.Origin == "https://site1.example.com" {
			site1ID = s.ID
		} else {
			site2ID = s.ID
		}
		en := true
		tok := "tok-" + s.Name
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: s.ID, Enabled: &en, Token: &tok}); err != nil {
			t.Fatal(err)
		}
	}

	_, done1, err := app.startCheckinWithDone(ctx, "manual", []string{site1ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, done1)
	if got := <-exec.proxies; got != pProxy {
		t.Fatalf("proxy(provider) = %q, want %q", got, pProxy)
	}

	empty := ""
	providers, _ := app.store.providerSecrets(ctx, nil)
	var inputs []ProviderInput
	for _, p := range providers {
		pi := ProviderInput{ID: p.ID, SourceType: p.SourceType, SourceRef: p.SourceRef, Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey}
		if p.ProxyURL != "" {
			pi.ProxyURL = &empty
		}
		inputs = append(inputs, pi)
	}
	if _, err := app.replaceProviders(ctx, inputs); err != nil {
		t.Fatal(err)
	}
	clock.Set(clock.Now().Add(time.Minute))
	_, done2, err := app.startCheckinWithDone(ctx, "manual", []string{site1ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, done2)
	if got := <-exec.proxies; got != gProxy {
		t.Fatalf("proxy(global fallback) = %q, want %q", got, gProxy)
	}

	if _, err := app.updateSettings(ctx, SettingsUpdate{GlobalProxy: &empty}); err != nil {
		t.Fatal(err)
	}
	clock.Set(clock.Now().Add(time.Minute))
	_, done3, err := app.startCheckinWithDone(ctx, "manual", []string{site1ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, done3)
	if got := <-exec.proxies; got != "" {
		t.Fatalf("proxy(direct) = %q, want empty", got)
	}

	release := make(chan struct{})
	blockExec := &testCheckinExecutor{release: release, started: make(chan CheckinSiteSecret, 4), resultFn: alreadyDone}
	app.mu.Lock()
	app.checkinExec = blockExec
	app.mu.Unlock()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	autoTrue := true
	times := []string{"08:30"}
	tz := "Asia/Shanghai"
	if _, err := app.updateSettings(ctx, SettingsUpdate{CheckinAutoEnabled: &autoTrue, CheckinScheduleTimes: &times, CheckinTimezone: &tz}); err != nil {
		t.Fatal(err)
	}

	// 手动任务占用巡检分钟：同站不重签，另一站仍可巡检。
	clock.Set(time.Date(2026, 12, 3, 0, 30, 10, 0, time.UTC))
	batch1, doneBlock, err := app.startCheckinWithDone(ctx, "manual", []string{site1ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-blockExec.started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked checkin did not start")
	}

	for _, conflictIDs := range [][]string{{site1ID}, {site2ID}, nil} {
		if _, err := app.startCheckin(ctx, "manual", conflictIDs); !errors.Is(err, errCheckinRunning) {
			t.Fatalf("conflict startCheckin(%v) = %v, want errCheckinRunning", conflictIDs, err)
		}
	}
	if active := app.activeCheckinStatus(); active == nil || active.ID != batch1.ID {
		t.Fatalf("activeCheckinStatus overwritten: %+v, want %s", active, batch1.ID)
	}
	if _, err := app.replaceProviders(ctx, inputs); !errors.Is(err, errCheckinRunning) {
		t.Fatalf("replaceProviders during checkin = %v, want errCheckinRunning", err)
	}
	if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site2ID}); !errors.Is(err, errCheckinRunning) {
		t.Fatalf("updateCheckinSite during checkin = %v, want errCheckinRunning", err)
	}

	tickTime := time.Date(2026, 12, 3, 8, 30, 10, 0, shanghai)
	if _, ran := app.runCheckinTick(tickTime); ran {
		t.Fatal("runCheckinTick must skip while manual checkin batch is active")
	}
	viewsMid, _ := app.store.checkinSiteViews(ctx)
	for _, v := range viewsMid {
		want := ""
		if v.ID == site1ID {
			want = clock.Now().UTC().Format("2006-01-02 15:04")
		}
		if v.LastScheduledSlot != want {
			t.Fatalf("site %s claim=%q want=%q", v.ID, v.LastScheduledSlot, want)
		}
	}

	close(release)
	waitDone(t, doneBlock)
	blockExec.release = nil
	tickDone, ran := app.runCheckinTick(tickTime.Add(10 * time.Second))
	if !ran || tickDone == nil {
		t.Fatal("runCheckinTick after manual batch finished did not run")
	}
	waitDone(t, tickDone)
	if blockExec.callCount.Load() != 2 {
		t.Fatalf("manual + scheduled site calls=%d, want 2", blockExec.callCount.Load())
	}
	if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site2ID}); err != nil {
		t.Fatalf("updateCheckinSite after finish error = %v", err)
	}
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func TestCheckinSchedulerMultiTimesAndSameMinuteDedupeAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	exec1 := &testCheckinExecutor{release: release, started: make(chan CheckinSiteSecret, 4)}
	clock1 := &testClock{now: time.Date(2026, 12, 3, 8, 29, 0, 0, shanghai)}
	app1, err := newApplicationWithDeps(dataDir, &testProber{}, exec1, clock1.Now)
	if err != nil {
		t.Fatal(err)
	}
	closedApp1 := false
	t.Cleanup(func() {
		if !closedApp1 {
			_ = app1.close()
		}
	})

	if _, err := app1.replaceProviders(ctx, []ProviderInput{
		{SourceType: "codex-api-key", SourceRef: "r1", Name: "Site1", BaseURL: "https://sched1.example.com", APIKey: "sk-1"},
		{SourceType: "codex-api-key", SourceRef: "r2", Name: "Site2", BaseURL: "https://sched2.example.com", APIKey: "sk-2"},
	}); err != nil {
		t.Fatal(err)
	}
	sites, _ := app1.store.checkinSiteViews(ctx)
	var site1ID, site2ID string
	for _, s := range sites {
		if s.Origin == "https://sched1.example.com" {
			site1ID = s.ID
		} else {
			site2ID = s.ID
		}
	}
	en := true
	tok1 := "tok-sched-1"
	if _, err := app1.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site1ID, Enabled: &en, Token: &tok1}); err != nil {
		t.Fatal(err)
	}
	autoTrue := true
	times := []string{"08:30", "12:05"}
	tz := "Asia/Shanghai"
	if _, err := app1.updateSettings(ctx, SettingsUpdate{
		CheckinAutoEnabled:   &autoTrue,
		CheckinScheduleTimes: &times,
		CheckinTimezone:      &tz,
	}); err != nil {
		t.Fatal(err)
	}

	if _, ran := app1.runCheckinTick(clock1.Now()); ran || exec1.callCount.Load() != 0 {
		t.Fatalf("08:29 unexpectedly triggered: ran=%v calls=%d", ran, exec1.callCount.Load())
	}

	if _, ran := app1.runCheckinTick(time.Date(2026, 12, 3, 8, 30, 5, 0, shanghai)); !ran {
		t.Fatal("08:30:05 did not trigger")
	}
	select {
	case <-exec1.started:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduled checkin did not enter executor")
	}
	if err := app1.close(); err != nil {
		t.Fatalf("app1.close() during blocked checkin error = %v", err)
	}
	closedApp1 = true

	exec2 := &testCheckinExecutor{}
	clock2 := &testClock{now: time.Date(2026, 12, 3, 8, 30, 20, 0, shanghai)}
	app2, err := newApplicationWithDeps(dataDir, &testProber{}, exec2, clock2.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app2.close(); err != nil {
			t.Errorf("app2.close() error = %v", err)
		}
	})

	if _, ran := app2.runCheckinTick(clock2.Now()); ran || exec2.callCount.Load() != 0 {
		t.Fatalf("restart within same minute re-fired site1: ran=%v calls=%d", ran, exec2.callCount.Load())
	}
	if _, ran := app2.runCheckinTick(clock2.Now().Add(20 * time.Second)); ran || exec2.callCount.Load() != 0 {
		t.Fatalf("second tick within same minute re-fired: ran=%v calls=%d", ran, exec2.callCount.Load())
	}

	if _, done, err := app2.startCheckinWithDone(ctx, "manual", []string{site1ID}, ""); err == nil || done != nil {
		t.Fatal("manual run after restart reused the automatic run's minute")
	}

	tok2 := "tok-sched-2"
	if _, err := app2.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site2ID, Enabled: &en, Token: &tok2}); err != nil {
		t.Fatal(err)
	}
	tickNewSiteDone, ran := app2.runCheckinTick(clock2.Now().Add(25 * time.Second))
	if !ran || tickNewSiteDone == nil {
		t.Fatal("newly enabled site2 in same minute did not trigger")
	}
	waitDone(t, tickNewSiteDone)
	if exec2.callCount.Load() != 1 {
		t.Fatalf("callCount after site2 = %d, want 1", exec2.callCount.Load())
	}
	clock2.Set(clock2.Now().Add(time.Minute))
	_, manualDone, err := app2.startCheckinWithDone(ctx, "manual", []string{site1ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, manualDone)
	if _, _, err := app2.startCheckinWithDone(ctx, "manual", []string{site1ID}, ""); err == nil {
		t.Fatal("second manual run reused the same minute")
	}

	clock2.Set(time.Date(2026, 12, 3, 12, 5, 10, 0, shanghai))
	slot2Done, ran := app2.runCheckinTick(clock2.Now())
	if !ran || slot2Done == nil {
		t.Fatal("12:05:10 did not trigger")
	}
	waitDone(t, slot2Done)
	if exec2.callCount.Load() != 4 {
		t.Fatalf("callCount after 12:05 slot = %d, want 4", exec2.callCount.Load())
	}
}

func TestCheckinPreparationFailureKeepsMinuteAvailable(t *testing.T) {
	for _, field := range []string{"proxy_cipher", "token_cipher"} {
		t.Run(field, func(t *testing.T) {
			ctx := t.Context()
			exec := &testCheckinExecutor{}
			app := newTestApplicationWithDeps(t, &testProber{}, exec, nil)
			if _, err := app.replaceProviders(ctx, []ProviderInput{testProviderInput(1, "one")}); err != nil {
				t.Fatal(err)
			}
			sites, err := app.store.checkinSiteViews(ctx)
			if err != nil || len(sites) != 1 {
				t.Fatalf("sites=%d err=%v", len(sites), err)
			}
			enabled, token := true, "fixture-token"
			if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: sites[0].ID, Enabled: &enabled, Token: &token}); err != nil {
				t.Fatal(err)
			}
			table := "providers"
			if field == "token_cipher" {
				table = "checkin_sites"
			}
			var original []byte
			if err := app.store.db.QueryRow("SELECT " + field + " FROM " + table).Scan(&original); err != nil {
				t.Fatal(err)
			}
			if _, err := app.store.db.Exec("UPDATE " + table + " SET " + field + "=X'01'"); err != nil {
				t.Fatal(err)
			}
			const slot = "2026-12-03 08:30"
			if _, _, err := app.startCheckinWithDone(ctx, "auto", nil, slot); err == nil {
				t.Fatal("expected invalid ciphertext to prevent batch start")
			}
			if exec.callCount.Load() != 0 {
				t.Fatal("network request started before preparation succeeded")
			}
			if _, err := app.store.db.Exec("UPDATE "+table+" SET "+field+"=?", original); err != nil {
				t.Fatal(err)
			}
			_, done, err := app.startCheckinWithDone(ctx, "auto", nil, slot)
			if err != nil {
				t.Fatalf("same-minute retry after repair: %v", err)
			}
			waitDone(t, done)
			if exec.callCount.Load() != 1 {
				t.Fatalf("requests=%d, want 1", exec.callCount.Load())
			}
		})
	}
}

func TestCheckinSuccessTriggersFollowupBalanceRefreshEvenWhenBatchRunning(t *testing.T) {
	ctx := context.Background()

	t.Run("success refreshes only associated providers", func(t *testing.T) {
		prober := &testProber{}
		var statusToReturn atomic.Value
		statusToReturn.Store(checkinStatusSuccess)
		exec := &testCheckinExecutor{
			resultFn: func(site CheckinSiteSecret, _ string) CheckinResult {
				return CheckinResult{
					SiteID:           site.ID,
					Protocol:         checkinProtocolChat,
					DetectedProtocol: checkinProtocolChat,
					Status:           statusToReturn.Load().(string),
					ObservedAt:       time.Now().UTC(),
				}
			},
		}
		clock := &testClock{now: time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC)}
		app := newTestApplicationWithDeps(t, prober, exec, clock.Now)
		views, err := app.replaceProviders(ctx, []ProviderInput{
			{SourceType: "codex-api-key", SourceRef: "a1", Name: "Site1-A", BaseURL: "https://assoc.example.com/v1", APIKey: "sk-1"},
			{SourceType: "codex-api-key", SourceRef: "a2", Name: "Site1-B", BaseURL: "https://assoc.example.com/v2", APIKey: "sk-2"},
			{SourceType: "codex-api-key", SourceRef: "b1", Name: "Other-C", BaseURL: "https://unrelated.example.com/v1", APIKey: "sk-3"},
		})
		if err != nil {
			t.Fatal(err)
		}
		var assocIDs = make(map[string]bool)
		var unrelatedID string
		for _, v := range views {
			if v.Name == "Other-C" {
				unrelatedID = v.ID
			} else {
				assocIDs[v.ID] = true
			}
		}
		sites, _ := app.store.checkinSiteViews(ctx)
		var assocSiteID string
		for _, s := range sites {
			if s.Origin == "https://assoc.example.com" {
				assocSiteID = s.ID
			}
		}
		tok := "tok-assoc"
		en := true
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: assocSiteID, Enabled: &en, Token: &tok}); err != nil {
			t.Fatal(err)
		}

		for _, nonSuccess := range []string{checkinStatusAlreadyCheckedIn, checkinStatusTokenExpired, checkinStatusFailed} {
			clock.Set(clock.Now().Add(time.Minute))
			statusToReturn.Store(nonSuccess)
			_, done, err := app.startCheckinWithDone(ctx, "manual", []string{assocSiteID}, "")
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, done)
			time.Sleep(30 * time.Millisecond)
			if len(prober.calls) != 0 {
				t.Fatalf("status %s unexpectedly triggered balance refresh: %v", nonSuccess, prober.calls)
			}
		}

		clock.Set(clock.Now().Add(time.Minute))
		statusToReturn.Store(checkinStatusSuccess)
		_, done, err := app.startCheckinWithDone(ctx, "manual", []string{assocSiteID}, "")
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, done)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			prober.mu.Lock()
			n := len(prober.calls)
			prober.mu.Unlock()
			if n >= 2 && app.activeStatus() == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		prober.mu.Lock()
		gotCalls := append([]string(nil), prober.calls...)
		prober.mu.Unlock()
		if len(gotCalls) != 2 {
			t.Fatalf("followup refresh calls = %v, want 2 associated providers", gotCalls)
		}
		for _, c := range gotCalls {
			if c == unrelatedID || !assocIDs[c] {
				t.Fatalf("unrelated provider %s was refreshed: %v", c, gotCalls)
			}
		}
	})

	t.Run("queued followup survives running batch and concurrent manual refresh", func(t *testing.T) {
		releaseRefresh := make(chan struct{})
		prober := &testProber{release: releaseRefresh, started: make(chan ProviderSecret, 4)}
		exec := &testCheckinExecutor{}
		app := newTestApplicationWithDeps(t, prober, exec, nil)
		views, err := app.replaceProviders(ctx, []ProviderInput{
			{SourceType: "codex-api-key", SourceRef: "q1", Name: "QueueA", BaseURL: "https://queue.example.com/v1", APIKey: "sk-1"},
			{SourceType: "codex-api-key", SourceRef: "q2", Name: "QueueOther", BaseURL: "https://other-q.example.com/v1", APIKey: "sk-2"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sites, _ := app.store.checkinSiteViews(ctx)
		var qSiteID string
		for _, s := range sites {
			if s.Origin == "https://queue.example.com" {
				qSiteID = s.ID
			}
		}
		tok := "tok-queue"
		en := true
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: qSiteID, Enabled: &en, Token: &tok}); err != nil {
			t.Fatal(err)
		}

		_, batchDone, err := app.startRefreshWithDone(ctx, "manual", []string{views[1].ID})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-prober.started:
		case <-time.After(2 * time.Second):
			t.Fatal("initial refresh did not start")
		}

		_, checkinDone, err := app.startCheckinWithDone(ctx, "manual", []string{qSiteID}, "")
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, checkinDone)

		prober.mu.Lock()
		callsBeforeRelease := len(prober.calls)
		prober.mu.Unlock()
		if callsBeforeRelease != 1 {
			t.Fatalf("calls before release = %d, want 1 (no overlap)", callsBeforeRelease)
		}

		close(releaseRefresh)
		waitDone(t, batchDone)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			prober.mu.Lock()
			hasFollowup := false
			for _, id := range prober.calls {
				if id == views[0].ID {
					hasFollowup = true
				}
			}
			prober.mu.Unlock()
			if hasFollowup && app.activeStatus() == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if maxConcurrent := prober.max.Load(); maxConcurrent > 1 {
			t.Fatalf("max concurrent prober calls across single-provider batches = %d, want <= 1", maxConcurrent)
		}

		releaseRace := make(chan struct{})
		prober.release = releaseRace
		_, raceDone, err := app.startRefreshWithDone(ctx, "manual", []string{views[1].ID})
		if err != nil {
			t.Fatal(err)
		}
		app.mu.Lock()
		app.enqueueFollowupRefreshLocked([]string{views[0].ID})
		pendingCount := len(app.pendingRefreshIDs)
		app.mu.Unlock()
		if pendingCount != 1 {
			t.Fatalf("pendingCount during errRefreshRunning = %d, want 1", pendingCount)
		}
		close(releaseRace)
		waitDone(t, raceDone)
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			app.mu.Lock()
			rem := len(app.pendingRefreshIDs)
			act := app.active
			app.mu.Unlock()
			if rem == 0 && act == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		app.mu.Lock()
		remAfterRace := len(app.pendingRefreshIDs)
		app.mu.Unlock()
		if remAfterRace != 0 {
			t.Fatalf("pendingRefreshIDs did not drain after race: %d", remAfterRace)
		}
	})

	t.Run("stale deleted provider IDs pruned while manual refresh rejects invalid IDs", func(t *testing.T) {
		prober := &testProber{}
		app := newTestApplicationWithDeps(t, prober, &testCheckinExecutor{}, nil)
		views, err := app.replaceProviders(ctx, []ProviderInput{
			{SourceType: "codex-api-key", SourceRef: "d1", Name: "KeepMe", BaseURL: "https://keep.example.com", APIKey: "sk-1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.startRefresh(ctx, "manual", []string{"non-existent-id"}); err == nil {
			t.Fatal("manual startRefresh with non-existent ID succeeded, want error")
		}
		app.mu.Lock()
		app.enqueueFollowupRefreshLocked([]string{"non-existent-id", views[0].ID})
		app.mu.Unlock()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			prober.mu.Lock()
			n := len(prober.calls)
			prober.mu.Unlock()
			app.mu.Lock()
			rem := len(app.pendingRefreshIDs)
			act := app.active
			app.mu.Unlock()
			if n == 1 && rem == 0 && act == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		prober.mu.Lock()
		defer prober.mu.Unlock()
		if len(prober.calls) != 1 || prober.calls[0] != views[0].ID {
			t.Fatalf("prober.calls = %v, want [%s]", prober.calls, views[0].ID)
		}
	})

	t.Run("transient startRefreshLocked error retries deterministically", func(t *testing.T) {
		prober := &testProber{}
		app, err := newApplicationWithDeps(t.TempDir(), prober, &testCheckinExecutor{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		closed := false
		t.Cleanup(func() {
			if !closed {
				_ = app.close()
			}
		})
		app.mu.Lock()
		app.pendingRefreshRetryDelay = 10 * time.Millisecond
		var failOnce atomic.Bool
		failOnce.Store(true)
		app.startRefreshHook = func(string, []string) error {
			if failOnce.Swap(false) {
				return errors.New("transient start failure")
			}
			return nil
		}
		app.mu.Unlock()

		views, err := app.replaceProviders(ctx, []ProviderInput{
			{SourceType: "codex-api-key", SourceRef: "e1", Name: "RetryTarget", BaseURL: "https://retry.example.com", APIKey: "sk-1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		app.mu.Lock()
		app.enqueueFollowupRefreshLocked([]string{views[0].ID})
		app.mu.Unlock()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			prober.mu.Lock()
			n := len(prober.calls)
			prober.mu.Unlock()
			app.mu.Lock()
			rem := len(app.pendingRefreshIDs)
			act := app.active
			app.mu.Unlock()
			if n == 1 && rem == 0 && act == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		prober.mu.Lock()
		got := append([]string(nil), prober.calls...)
		prober.mu.Unlock()
		if len(got) != 1 || got[0] != views[0].ID {
			t.Fatalf("deterministic retry calls = %v, want [%s]", got, views[0].ID)
		}

		app.mu.Lock()
		app.pendingRefreshRetryDelay = 30 * time.Second
		app.startRefreshHook = func(string, []string) error { return errors.New("keep failing") }
		app.enqueueFollowupRefreshLocked([]string{views[0].ID})
		app.mu.Unlock()
		if err := app.close(); err != nil {
			t.Fatalf("close() with active retry timer error = %v", err)
		}
		closed = true
	})

	t.Run("zz batch counts semantic failures without balance refresh and persists zz protocol", func(t *testing.T) {
		var getBody atomic.Value
		var postBody atomic.Value
		getBody.Store(`{"today":false,"enabled":true,"full":false}`)
		postBody.Store(`{"result":"inactive","reward":0.75}`)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(getBody.Load().(string)))
				return
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodPost {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(postBody.Load().(string)))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		prober := &testProber{}
		clock := &testClock{now: time.Date(2026, 12, 4, 8, 30, 0, 0, time.UTC)}
		app := newTestApplicationWithDeps(t, prober, sub2APICheckinExecutor{}, clock.Now)
		views, err := app.replaceProviders(ctx, []ProviderInput{
			{SourceType: "codex-api-key", SourceRef: "zz1", Name: "ZZSite", BaseURL: srv.URL + "/v1", APIKey: "sk-zz-1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sites, _ := app.store.checkinSiteViews(ctx)
		if len(sites) != 1 {
			t.Fatalf("sites = %+v, want 1", sites)
		}
		siteID := sites[0].ID
		tok := "tok-zz-batch"
		en := true
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: siteID, Enabled: &en, Token: &tok}); err != nil {
			t.Fatal(err)
		}

		// Semantic failures count as failed and do not refresh balance.
		failureSteps := []struct {
			name    string
			get     string
			post    string
			wantMsg string
		}{
			{name: "paused", get: `{"today":false,"enabled":false}`, post: `{}`, wantMsg: "zz_checkin_paused"},
			{name: "full", get: `{"today":false,"enabled":true,"full":true}`, post: `{}`, wantMsg: "zz_quota_full"},
			{name: "inactive", get: `{"today":false,"enabled":true,"full":false}`, post: `{"result":"inactive","reward":0.75}`, wantMsg: "zz_inactive"},
			{name: "failed_result", get: `{"today":false,"enabled":true,"full":false}`, post: `{"result":"failed","reward":0.75}`, wantMsg: "zz_result_failed"},
		}
		for _, step := range failureSteps {
			getBody.Store(step.get)
			postBody.Store(step.post)
			clock.Set(clock.Now().Add(time.Minute))
			_, done, err := app.startCheckinWithDone(ctx, "manual", []string{siteID}, "")
			if err != nil {
				t.Fatalf("%s startCheckin error = %v", step.name, err)
			}
			waitDone(t, done)
			time.Sleep(30 * time.Millisecond)

			prober.mu.Lock()
			refreshCalls := len(prober.calls)
			prober.mu.Unlock()
			if refreshCalls != 0 {
				t.Fatalf("%s unexpectedly triggered balance refresh: %d", step.name, refreshCalls)
			}
			curSites, _ := app.store.checkinSiteViews(ctx)
			if curSites[0].DetectedProtocol != checkinProtocolZZ || curSites[0].LastStatus != checkinStatusFailed || curSites[0].LastMessage != step.wantMsg {
				t.Fatalf("%s site view = %+v, want zz/failed/%s", step.name, curSites[0], step.wantMsg)
			}
		}

		// already_checked_in counts as non-refreshing success.
		getBody.Store(`{"today":true}`)
		clock.Set(clock.Now().Add(time.Minute))
		_, done, err := app.startCheckinWithDone(ctx, "manual", []string{siteID}, "")
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, done)
		time.Sleep(30 * time.Millisecond)
		prober.mu.Lock()
		refreshCalls := len(prober.calls)
		prober.mu.Unlock()
		if refreshCalls != 0 {
			t.Fatalf("already_checked_in triggered balance refresh: %d", refreshCalls)
		}

		// claimed triggers balance refresh for associated provider.
		getBody.Store(`{"today":false,"enabled":true,"full":false}`)
		postBody.Store(`{"result":"claimed","reward":0.5}`)
		clock.Set(clock.Now().Add(time.Minute))
		_, done, err = app.startCheckinWithDone(ctx, "manual", []string{siteID}, "")
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, done)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			prober.mu.Lock()
			n := len(prober.calls)
			prober.mu.Unlock()
			if n >= 1 && app.activeStatus() == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		prober.mu.Lock()
		gotCalls := append([]string(nil), prober.calls...)
		prober.mu.Unlock()
		if len(gotCalls) != 1 || gotCalls[0] != views[0].ID {
			t.Fatalf("claimed followup refresh calls = %v, want [%s]", gotCalls, views[0].ID)
		}
	})
}
