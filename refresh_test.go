package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func balanceWebFixture(t *testing.T, origin, access, refresh string, count int) (*application, []ProviderSecret, string) {
	t.Helper()
	app, err := newApplicationWithDeps(t.TempDir(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.close() })
	var inputs []ProviderInput
	for i := 1; i <= count; i++ {
		inputs = append(inputs, ProviderInput{SourceType: "codex-api-key", SourceRef: fmt.Sprint(i), Name: fmt.Sprint(i), BaseURL: origin + "/v1", APIKey: fmt.Sprintf("api-fixture-%d", i)})
	}
	if _, err := app.replaceProviders(t.Context(), inputs); err != nil {
		t.Fatal(err)
	}
	sites, err := app.store.checkinSiteViews(t.Context())
	if err != nil || len(sites) != 1 {
		t.Fatalf("sites=%d err=%v", len(sites), err)
	}
	if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: sites[0].ID, Token: &access, RefreshToken: &refresh}); err != nil {
		t.Fatal(err)
	}
	providers, err := app.store.providerSecrets(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return app, providers, sites[0].ID
}

func TestBalanceWebFallbackFlow(t *testing.T) {
	for _, tc := range []struct {
		name, access, refresh, meBody string
		usageCode, meCode             int
		wantSuccess                   bool
		wantRefresh, wantMe           int
	}{
		{"direct", "web-access", "", `{"data":{"balance":-1,"email":"private-personal"}}`, 404, 200, true, 0, 1},
		{"refresh only", "", "old-refresh", `{"balance":0}`, 404, 200, true, 1, 1},
		{"401 refresh", "old-access", "old-refresh", `{"balance":3}`, 404, 401, true, 1, 2},
		{"no tokens", "", "", `{}`, 404, 200, false, 0, 0},
		{"usage unauthorized", "web-access", "", `{}`, 401, 200, false, 0, 0},
		{"usage failed", "web-access", "", `{}`, 500, 200, false, 0, 0},
		{"me forbidden", "web-access", "", `{"balance":3}`, 404, 403, false, 0, 1},
		{"expired no refresh", "web-access", "", `{}`, 404, 401, false, 0, 1},
		{"invalid payload", "web-access", "", `{"balance":"3","error":"web-access"}`, 404, 200, false, 0, 1},
		{"legacy unlimited", "web-access", "", `{}`, 200, 200, true, 0, 0},
		{"retry remains 401", "old-access", "old-refresh", `{}`, 404, 401, false, 1, 2},
		{"oversized", "web-access", "", strings.Repeat("x", maxUsageResponseBytes+1), 404, 200, false, 0, 1},
		{"refresh rejected", "", "old-refresh", `{}`, 404, 400, false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var me, rotations, billing atomic.Int32
			var app *application
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/usage":
					if r.Header.Get("Authorization") != "Bearer api-fixture-1" || r.URL.Query().Get("days") != "14" || r.URL.Query().Get("timezone") != "UTC" {
						t.Error("usage auth/query changed")
					}
					w.WriteHeader(tc.usageCode)
					if tc.usageCode == 200 {
						fmt.Fprint(w, `{"remaining":-1,"unit":"USD","usage":{"rpm":1}}`)
					} else {
						fmt.Fprint(w, `{"error":"fixture"}`)
					}
				case "/v1/sub2api/billing":
					billing.Add(1)
					w.WriteHeader(404)
				case "/api/v1/auth/refresh":
					rotations.Add(1)
					if tc.name == "refresh rejected" {
						w.WriteHeader(400)
						fmt.Fprint(w, "old-refresh")
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh"}}`)
				case "/api/v1/auth/me":
					me.Add(1)
					auth := r.Header.Get("Authorization")
					if strings.Contains(auth, "api-fixture") {
						t.Error("API key sent to webpage")
					}
					if auth == "Bearer new-access" {
						got, _, err := app.store.webCredentialsByOrigin(r.Context(), "http://"+r.Host)
						if err != nil || got.token != "new-access" || got.refreshToken != "new-refresh" {
							t.Error("web retry before persistence")
						}
						if tc.name != "retry remains 401" {
							fmt.Fprint(w, tc.meBody)
							return
						}
					}
					w.WriteHeader(tc.meCode)
					fmt.Fprint(w, tc.meBody)
				default:
					t.Error("unexpected endpoint")
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			var providers []ProviderSecret
			app, providers, _ = balanceWebFixture(t, server.URL, tc.access, tc.refresh, 1)
			settings, _ := app.store.settings(t.Context())
			settings.UsageDays, settings.UsageTimezone = 14, "UTC"
			got := app.prober.Probe(t.Context(), providers[0], settings)
			if got.Success != tc.wantSuccess || me.Load() != int32(tc.wantMe) || rotations.Load() != int32(tc.wantRefresh) {
				t.Fatalf("snapshot=%+v me=%d refresh=%d", got, me.Load(), rotations.Load())
			}
			if tc.name == "legacy unlimited" {
				if !got.Unlimited || got.Mode != "legacy" || got.BillingError != "not_supported" || got.UsageQuery == nil || len(got.Usage) == 0 || billing.Load() != 1 {
					t.Fatalf("legacy changed=%+v", got)
				}
			} else {
				if billing.Load() != 0 {
					t.Fatal("web fallback requested billing")
				}
				if tc.wantSuccess && (got.Mode != "web_balance" || got.Unlimited || got.Unit != "USD" || got.Remaining == nil || got.UsageQuery != nil || len(got.Details) != 0 || len(got.Usage) != 0) {
					t.Fatalf("web snapshot=%+v", got)
				}
			}
			if !got.Success && got.Error == "" {
				t.Fatal("missing safe error")
			}
			raw, _ := json.Marshal(got)
			for _, secret := range []string{"web-access", "old-access", "old-refresh", "new-access", "new-refresh", "private-personal"} {
				if strings.Contains(string(raw), secret) {
					t.Fatal("web response leaked secret")
				}
			}
		})
	}
	for _, mismatch := range []string{"scheme", "port"} {
		t.Run(mismatch, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/me" {
					calls.Add(1)
				}
				w.WriteHeader(404)
			}))
			defer server.Close()
			app, providers, id := balanceWebFixture(t, server.URL, "web-fixture", "", 1)
			origin := strings.Replace(server.URL, "http:", "https:", 1)
			if mismatch == "port" {
				origin = "http://127.0.0.1:1"
			}
			if _, err := app.store.db.Exec(`UPDATE checkin_sites SET origin=? WHERE id=?`, origin, id); err != nil {
				t.Fatal(err)
			}
			settings, _ := app.store.settings(t.Context())
			got := app.prober.Probe(t.Context(), providers[0], settings)
			if got.Success || got.Error != "upstream returned HTTP 404" || calls.Load() != 0 {
				t.Fatalf("cross identity=%+v calls=%d", got, calls.Load())
			}
		})
	}
}

func TestBalanceWebFallbackRedirectAndProxy(t *testing.T) {
	for _, endpoint := range []string{"/v1/usage", "/api/v1/auth/me"} {
		t.Run("redirect "+endpoint, func(t *testing.T) {
			var webTarget atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/usage" || r.Header.Get("Authorization") != "" {
					webTarget.Add(1)
				}
				w.WriteHeader(404)
			}))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == endpoint {
					http.Redirect(w, r, target.URL+r.URL.Path, 307)
					return
				}
				w.WriteHeader(404)
			}))
			defer server.Close()
			app, providers, _ := balanceWebFixture(t, server.URL, "private-web", "", 1)
			settings, _ := app.store.settings(t.Context())
			got := app.prober.Probe(t.Context(), providers[0], settings)
			if got.Success || webTarget.Load() != 0 {
				t.Fatalf("redirect result=%+v target credential requests=%d", got, webTarget.Load())
			}
		})
	}
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprint("proxy own=", own), func(t *testing.T) {
			var global, private atomic.Int32
			proxy := func(counter *atomic.Int32) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					counter.Add(1)
					if r.URL.Host != "fixture.invalid" {
						t.Error("proxy host changed")
					}
					if r.URL.Path == "/v1/usage" {
						if r.Header.Get("Authorization") != "Bearer api-fixture-1" {
							t.Error("usage auth")
						}
						w.WriteHeader(404)
						return
					}
					if r.URL.Path != "/api/v1/auth/me" || r.Header.Get("Authorization") != "Bearer private-web" {
						t.Error("web auth/path")
					}
					if r.Header.Get("Proxy-Authorization") == "" {
						t.Error("proxy credentials missing")
					}
					fmt.Fprint(w, `{"balance":-2.5}`)
				}))
			}
			g, p := proxy(&global), proxy(&private)
			defer g.Close()
			defer p.Close()
			app, providers, _ := balanceWebFixture(t, "http://fixture.invalid", "private-web", "", 1)
			settings, _ := app.store.settings(t.Context())
			settings.GlobalProxy = strings.Replace(g.URL, "http://", "http://user:proxy-secret@", 1)
			if own {
				providers[0].ProxyURL = strings.Replace(p.URL, "http://", "http://user:proxy-secret@", 1)
			}
			got := app.prober.Probe(t.Context(), providers[0], settings)
			if !got.Success || got.Remaining == nil || *got.Remaining != -2.5 {
				t.Fatalf("proxy result=%+v", got)
			}
			if own && (global.Load() != 0 || private.Load() != 2) || !own && (private.Load() != 0 || global.Load() != 2) {
				t.Fatalf("proxy priority global=%d own=%d", global.Load(), private.Load())
			}
		})
	}
}

func TestBalanceWebFallbackCoordinates(t *testing.T) {
	for _, leader := range []string{"balance", "checkin"} {
		t.Run(leader, func(t *testing.T) {
			refreshEntered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			var rotations, oldRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/usage" {
					w.WriteHeader(404)
					return
				}
				if r.URL.Path == "/api/v1/auth/refresh" {
					if rotations.Add(1) == 1 {
						close(refreshEntered)
					}
					select {
					case <-release:
					case <-r.Context().Done():
						return
					case <-time.After(3 * time.Second):
						t.Error("refresh gate timeout")
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"same-access"}}`)
					return
				}
				if r.Header.Get("Authorization") == "Bearer same-access" && rotations.Load() == 0 {
					oldRequests.Add(1)
					first := r.URL.Path == "/claim/api/status"
					if leader == "balance" {
						first = !first
					}
					if !first {
						select {
						case <-refreshEntered:
						case <-time.After(2 * time.Second):
							t.Error("leader never entered refresh")
						}
					}
					w.WriteHeader(401)
					return
				}
				if r.URL.Path == "/api/v1/auth/me" {
					fmt.Fprint(w, `{"balance":1}`)
				} else {
					fmt.Fprint(w, `{"claimed_today":true}`)
				}
			}))
			defer server.Close()
			defer unblock()
			app, providers, id := balanceWebFixture(t, server.URL, "same-access", "old-refresh", 2)
			if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, ProtocolMode: ptrString("openminds")}); err != nil {
				t.Fatal(err)
			}
			if err := app.store.recordCheckinResult(t.Context(), "old", "manual", CheckinResult{SiteID: id, Status: "token_expired", Message: "preserve"}); err != nil {
				t.Fatal(err)
			}
			settings, _ := app.store.settings(t.Context())
			balanceResults := make(chan BalanceSnapshot, 2)
			var checkinDone <-chan struct{}
			launchBalance := func() {
				for _, provider := range providers {
					go func(p ProviderSecret) { balanceResults <- app.prober.Probe(t.Context(), p, settings) }(provider)
				}
			}
			launchCheckin := func() {
				_, done, err := app.startCheckinWithDone(t.Context(), []string{id})
				if err != nil {
					t.Fatal(err)
				}
				checkinDone = done
			}
			if leader == "balance" {
				launchBalance()
			} else {
				launchCheckin()
			}
			select {
			case <-refreshEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("refresh never started")
			}
			if leader == "balance" {
				launchCheckin()
			} else {
				launchBalance()
			}
			// 另一站的真实请求不受本站挂起的续期锁阻塞。
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"remaining":2}`) }))
			defer other.Close()
			independent := app.prober.Probe(t.Context(), ProviderSecret{ID: "other", BaseURL: other.URL, APIKey: "other"}, settings)
			if !independent.Success {
				t.Fatal("other origin blocked")
			}
			unblock()
			for i := 0; i < 2; i++ {
				select {
				case got := <-balanceResults:
					if !got.Success || got.Remaining == nil || *got.Remaining != 1 {
						t.Fatalf("balance=%+v", got)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("balance waiter blocked")
				}
			}
			waitDone(t, checkinDone)
			if rotations.Load() != 1 {
				t.Fatalf("refresh calls=%d old requests=%d", rotations.Load(), oldRequests.Load())
			}
			credentials, _, err := app.store.webCredentialsByOrigin(t.Context(), server.URL)
			if err != nil || credentials.token != "same-access" || credentials.refreshToken != "old-refresh" {
				t.Fatal("same-token rotation lost")
			}
		})
	}
}

func TestBalanceWebFallbackConcurrentManualWrite(t *testing.T) {
	for _, operation := range []string{"access replace", "access clear", "refresh replace", "refresh clear", "both clear", "empty access clear"} {
		t.Run(operation, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			var obsoleteRequests, refreshCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/usage" {
					w.WriteHeader(404)
					return
				}
				if r.URL.Path == "/api/v1/auth/refresh" {
					refreshCalls.Add(1)
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					case <-time.After(3 * time.Second):
						t.Error("gate timeout")
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"obsolete-access","refresh_token":"obsolete-refresh"}}`)
					return
				}
				if r.Header.Get("Authorization") == "Bearer obsolete-access" {
					obsoleteRequests.Add(1)
				}
				if r.Header.Get("Authorization") == "Bearer manual-access" {
					fmt.Fprint(w, `{"balance":1}`)
				} else {
					w.WriteHeader(401)
				}
			}))
			defer server.Close()
			defer unblock()
			access := "old-access"
			if operation == "empty access clear" {
				access = ""
			}
			app, _, id := balanceWebFixture(t, server.URL, access, "old-refresh", 1)
			if err := app.store.recordCheckinResult(t.Context(), "unchanged", "manual", CheckinResult{SiteID: id, Status: "token_expired", Message: "state preserved", DetectedProtocol: "zz"}); err != nil {
				t.Fatal(err)
			}
			_, done, err := app.startRefreshWithDone(t.Context(), "manual", nil)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("fallback refresh not entered")
			}
			patch := map[string]any{"site_id": id}
			switch operation {
			case "access replace":
				patch["token"] = "manual-access"
			case "access clear", "empty access clear":
				patch["token"] = ""
			case "refresh replace":
				patch["refresh_token"] = "manual-refresh"
			case "refresh clear":
				patch["refresh_token"] = ""
			case "both clear":
				patch["token"], patch["refresh_token"] = "", ""
			}
			body, _ := json.Marshal(patch)
			resp := handleManagement(app, managementRequest{Method: "PUT", Path: apiPathPrefix + "/checkin/site", Body: body})
			if resp.StatusCode != 200 {
				t.Fatalf("manual edit blocked=%d %s", resp.StatusCode, resp.Body)
			}
			manual, _, err := app.store.webCredentialsByOrigin(t.Context(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			views, _ := app.store.checkinSiteViews(t.Context())
			wantStatus, wantMessage := views[0].LastStatus, views[0].LastMessage
			unblock()
			waitDone(t, done)
			got, _, err := app.store.webCredentialsByOrigin(t.Context(), server.URL)
			if err != nil || !sameWebCredentials(got, manual) || obsoleteRequests.Load() != 0 || refreshCalls.Load() != 1 {
				t.Fatal("old rotation overwrote manual credentials or retried obsolete response")
			}
			views, _ = app.store.checkinSiteViews(t.Context())
			if views[0].LastStatus != wantStatus || views[0].LastMessage != wantMessage {
				t.Fatal("balance altered checkin state")
			}
			if err := app.close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openStore(app.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.close()
			got, _, err = reopened.webCredentialsByOrigin(t.Context(), server.URL)
			if err != nil || !sameWebCredentials(got, manual) {
				t.Fatal("manual values lost on restart")
			}
		})
	}
}

func TestBalanceWebFallbackStoredAmount(t *testing.T) {
	for _, amount := range []float64{0, -1, -2.5} {
		t.Run(fmt.Sprint(amount), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/usage" {
					w.WriteHeader(404)
					return
				}
				fmt.Fprintf(w, `{"data":{"balance":%g,"email":"private-personal"}}`, amount)
			}))
			defer server.Close()
			app, providers, id := balanceWebFixture(t, server.URL, "web-fixture", "", 1)
			if err := app.store.recordCheckinResult(t.Context(), "state", "manual", CheckinResult{SiteID: id, Status: "token_expired", Message: "preserve"}); err != nil {
				t.Fatal(err)
			}
			_, done, err := app.startRefreshWithDone(t.Context(), "manual", nil)
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, done)
			check := func(snapshot *BalanceSnapshot) {
				t.Helper()
				if snapshot == nil || !snapshot.Success || snapshot.Mode != "web_balance" || snapshot.Unlimited || snapshot.Remaining == nil || *snapshot.Remaining != amount || snapshot.Unit != "USD" {
					t.Fatalf("stored=%+v", snapshot)
				}
			}
			latest, err := app.store.latestSnapshot(t.Context(), providers[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			check(latest)
			history, err := app.store.history(t.Context(), providers[0].ID, 10, 0)
			if err != nil || len(history) != 1 {
				t.Fatalf("history=%v err=%v", history, err)
			}
			check(&history[0])
			state, err := app.state(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			check(state.Providers[0].Latest)
			if state.CheckinSites[0].LastStatus != "token_expired" || state.CheckinSites[0].LastMessage != "preserve" {
				t.Fatal("web query changed checkin")
			}
			raw, _ := json.Marshal(state)
			if strings.Contains(string(raw), "private-personal") || strings.Contains(string(raw), "web-fixture") {
				t.Fatal("response persisted private fields")
			}
			if err := app.close(); err != nil {
				t.Fatal(err)
			}
			s, err := openStore(app.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			latest, err = s.latestSnapshot(t.Context(), providers[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			check(latest)
		})
	}
}

func TestCheckinCredentialRotationInFlight(t *testing.T) {
	for _, operation := range []string{"replace access", "clear both", "empty access clear"} {
		t.Run(operation, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					case <-time.After(3 * time.Second):
						t.Error("refresh gate timeout")
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"obsolete-access","refresh_token":"obsolete-refresh"}}`)
					return
				}
				requests.Add(1)
				if r.Header.Get("Authorization") != "Bearer manual-access" {
					t.Error("used an uncommitted or cleared token")
				}
				fmt.Fprint(w, `{"claimed_today":true}`)
			}))
			defer server.Close()
			app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
			defer unblock()
			if _, err := app.replaceProviders(t.Context(), []ProviderInput{{SourceType: "codex-api-key", SourceRef: "race", Name: "Fixture", BaseURL: server.URL, APIKey: "fixture"}}); err != nil {
				t.Fatal(err)
			}
			sites, _ := app.store.checkinSiteViews(t.Context())
			id := sites[0].ID
			if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, ProtocolMode: ptrString("openminds"), RefreshToken: ptrString("old-refresh")}); err != nil {
				t.Fatal(err)
			}
			_, done, err := app.startCheckinWithDone(t.Context(), []string{id})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("refresh not reached")
			}
			u := CheckinSiteUpdate{SiteID: id, Token: ptrString("")}
			if operation == "replace access" {
				u.Token = ptrString("manual-access")
			}
			if operation == "clear both" {
				u.RefreshToken = ptrString("")
			}
			if _, err := app.store.updateCheckinSite(t.Context(), u); err != nil {
				t.Fatal(err)
			}
			unblock()
			waitDone(t, done)
			got, _, err := app.store.webCredentialsByOrigin(t.Context(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			if operation == "replace access" {
				if got.token != "manual-access" || requests.Load() != 1 {
					t.Fatal("manual replacement not reused")
				}
			} else if got.token != "" || requests.Load() != 0 {
				t.Fatal("cleared access resurrected")
			}
			if got.refreshToken == "obsolete-refresh" {
				t.Fatal("old refresh response overwrote manual state")
			}
		})
	}
}

func TestCheckinCredentialRotationClose(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(entered)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(3 * time.Second):
			t.Error("close failed to cancel refresh")
		}
	}))
	defer server.Close()
	app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
	if _, err := app.replaceProviders(t.Context(), []ProviderInput{{SourceType: "codex-api-key", SourceRef: "close-refresh", Name: "Fixture", BaseURL: server.URL, APIKey: "fixture"}}); err != nil {
		t.Fatal(err)
	}
	sites, _ := app.store.checkinSiteViews(t.Context())
	id := sites[0].ID
	if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, RefreshToken: ptrString("old-refresh")}); err != nil {
		t.Fatal(err)
	}
	_, done, err := app.startCheckinWithDone(t.Context(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh not reached")
	}
	closed := make(chan error, 1)
	go func() { closed <- app.close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("close blocked")
	}
	waitDone(t, done)
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("network not cancelled")
	}
	s, err := openStore(app.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	got, _, err := s.webCredentialsByOrigin(t.Context(), server.URL)
	if err != nil || got.token != "" || got.refreshToken != "old-refresh" {
		t.Fatal("cancel changed credentials")
	}
}

type flightWaitContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *flightWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestCheckinCredentialRotationWaiters(t *testing.T) {
	for _, mode := range []string{"success", "failure", "waiter cancellation"} {
		t.Run(mode, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					case <-time.After(3 * time.Second):
						t.Error("gate timeout")
						return
					}
				}
				if mode == "failure" && n == 1 {
					w.WriteHeader(500)
					return
				}
				fmt.Fprint(w, `{"code":0,"data":{"access_token":"rotated-access"}}`)
			}))
			defer server.Close()
			storage, id := newCheckinRefreshStore(t)
			// 测试站点身份保持真实外键，HTTP 只指向回环服务。
			if _, err := storage.db.Exec(`UPDATE checkin_sites SET origin=? WHERE id=?`, server.URL, id); err != nil {
				t.Fatal(err)
			}
			if _, err := storage.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, RefreshToken: ptrString("old-refresh")}); err != nil {
				t.Fatal(err)
			}
			before, _, err := storage.webCredentialsByOrigin(t.Context(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			coordinator := newWebCredentialCoordinator(storage)
			results := make(chan error, 2)
			go func() {
				_, err := coordinator.refresh(t.Context(), server.Client(), before, webRefreshCheckin)
				results <- err
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("refresh not reached")
			}
			waitCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			observer := &flightWaitContext{Context: waitCtx, entered: make(chan struct{})}
			go func() {
				_, err := coordinator.refresh(observer, server.Client(), before, webRefreshBalance)
				results <- err
			}()
			select {
			case <-observer.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("waiter not reached")
			}
			if mode == "waiter cancellation" {
				cancel()
				select {
				case err := <-results:
					if err == nil {
						t.Fatal("cancelled waiter succeeded")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("waiter stuck")
				}
			}
			unblock()
			n := 2
			if mode == "waiter cancellation" {
				n = 1
			}
			for i := 0; i < n; i++ {
				select {
				case err := <-results:
					if (err != nil) != (mode == "failure") {
						t.Fatalf("refresh err=%v mode=%s", err, mode)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("flight stuck")
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("same flight refresh calls=%d", calls.Load())
			}
			if mode == "failure" {
				if _, err := coordinator.refresh(t.Context(), server.Client(), before, webRefreshBalance); err != nil {
					t.Fatal(err)
				}
				if calls.Load() != 2 {
					t.Fatal("independent retry omitted")
				}
			}
		})
	}
}

func TestCheckinOpenMindsFollowup(t *testing.T) {
	for _, tc := range []struct {
		name, status, post string
		code               int
		success            bool
	}{
		{"positive", `{"enabled":true}`, `{"amount":1}`, 200, true},
		{"zero", `{"enabled":true}`, `{"amount":0}`, 200, true},
		{"absent", `{"enabled":true}`, `{}`, 200, true},
		{"conflict", `{"enabled":true}`, `{}`, 409, false},
		{"already text", `{"enabled":true}`, `{"error":"already claimed"}`, 200, false},
		{"already status", `{"claimed_today":true}`, `{}`, 200, false},
		{"paused", `{"enabled":false}`, `{}`, 200, false},
		{"full", `{"available":-1}`, `{}`, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/claim/api/status" {
					fmt.Fprint(w, tc.status)
					return
				}
				if r.URL.Path == "/claim/api/daily" {
					w.WriteHeader(tc.code)
					fmt.Fprint(w, tc.post)
					return
				}
				http.NotFound(w, r)
			}))
			defer server.Close()
			prober := &testProber{started: make(chan ProviderSecret, 1)}
			app := newTestApplicationWithDeps(t, prober, nil, nil)
			providers, err := app.replaceProviders(t.Context(), []ProviderInput{{SourceType: "codex-api-key", SourceRef: "followup", Name: "Fixture", BaseURL: server.URL, APIKey: "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			sites, err := app.store.checkinSiteViews(t.Context())
			if err != nil || len(sites) != 1 {
				t.Fatalf("sites=%d err=%v", len(sites), err)
			}
			if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: sites[0].ID, ProtocolMode: ptrString("openminds"), Token: ptrString("web-fixture")}); err != nil {
				t.Fatal(err)
			}
			_, done, err := app.startCheckinWithDone(t.Context(), []string{sites[0].ID})
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, done)
			if tc.success {
				select {
				case p := <-prober.started:
					if p.ID != providers[0].ID {
						t.Fatal("unrelated provider")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("success did not refresh balance")
				}
			} else {
				app.mu.RLock()
				active, pending := app.active, len(app.pendingRefreshIDs)
				app.mu.RUnlock()
				prober.mu.Lock()
				calls := len(prober.calls)
				prober.mu.Unlock()
				if calls != 0 || active != nil || pending != 0 {
					t.Fatal("non-success refreshed balance")
				}
			}
			logs, err := app.store.checkinLogs(t.Context(), sites[0].ID, 10, 0)
			if err != nil || len(logs) != 1 {
				t.Fatalf("logs=%+v err=%v", logs, err)
			}
			if tc.success && logs[0].Status != "success" {
				t.Fatalf("logged status=%q", logs[0].Status)
			}
		})
	}
}

func TestCheckinRotationIntegration(t *testing.T) {
	t.Run("batch tokens stay with their own site", func(t *testing.T) {
		app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
		ctx := context.Background()
		var providers []ProviderInput
		for i := 0; i < 2; i++ {
			label := fmt.Sprint(i)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					fmt.Fprintf(w, `{"code":0,"data":{"access_token":"access-%s","refresh_token":"refresh-%s"}}`, label, label)
					return
				}
				if r.Header.Get("Authorization") != "Bearer access-"+label {
					t.Error("cross-site access token")
				}
				fmt.Fprint(w, `{"code":0,"data":{"checked_in":true}}`)
			}))
			defer s.Close()
			providers = append(providers, ProviderInput{SourceType: "codex-api-key", SourceRef: label, Name: label, BaseURL: s.URL, APIKey: "fixture"})
		}
		if _, err := app.replaceProviders(ctx, providers); err != nil {
			t.Fatal(err)
		}
		sites, err := app.store.checkinSiteViews(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range sites {
			enabled, refresh := true, "original-"+s.Name
			if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: s.ID, Enabled: &enabled, RefreshToken: &refresh}); err != nil {
				t.Fatal(err)
			}
		}
		_, done, err := app.startCheckinWithDone(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, done)
		tx, err := app.store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		secrets, err := app.store.checkinSiteSecrets(ctx, tx, nil, "manual")
		_ = tx.Rollback()
		if err != nil || len(secrets) != 2 {
			t.Fatal("batch incomplete")
		}
		for _, s := range secrets {
			if s.Token != "access-"+s.Name || s.RefreshToken != "refresh-"+s.Name {
				t.Fatal("cross-site rotation")
			}
		}
	})
	t.Run("close cancels network after durable rotation", func(t *testing.T) {
		arrived := make(chan struct{})
		var reached atomic.Bool
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if r.URL.Path == "/api/v1/auth/refresh" {
				fmt.Fprint(w, `{"code":0,"data":{"access_token":"access-close","refresh_token":"refresh-close"}}`)
				return
			}
			reached.Store(true)
			close(arrived)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				t.Error("close did not cancel network")
			}
		}))
		defer s.Close()
		app := newTestApplicationWithDeps(t, &testProber{}, nil, nil)
		ctx := context.Background()
		if _, err := app.replaceProviders(ctx, []ProviderInput{{SourceType: "codex-api-key", SourceRef: "close", Name: "Close", BaseURL: s.URL, APIKey: "fixture"}}); err != nil {
			t.Fatal(err)
		}
		sites, _ := app.store.checkinSiteViews(ctx)
		id := sites[0].ID
		enabled, refresh := true, "original-close"
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled, RefreshToken: &refresh}); err != nil {
			t.Fatal(err)
		}
		_, done, err := app.startCheckinWithDone(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-arrived:
		case <-time.After(2 * time.Second):
			t.Fatal("rotation did not reach check-in")
		}
		if err := app.close(); err != nil {
			t.Fatal(err)
		}
		waitDone(t, done)
		reopened, err := openStore(app.dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.close()
		tx, err := reopened.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		secrets, err := reopened.checkinSiteSecrets(ctx, tx, []string{id}, "manual")
		_ = tx.Rollback()
		if !reached.Load() || err != nil || len(secrets) != 1 || secrets[0].RefreshToken != "refresh-close" {
			t.Fatal("close lost rotation")
		}
	})
	for _, mode := range []string{"manual-all", "auto", "post500", "post401", "cancel", "log-failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			var app *application
			var id string
			var persistedBeforeRequest atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"rotated-access-1234","refresh_token":"rotated-refresh-9876"}}`)
					return
				}
				if r.URL.Path != "/api/v1/user/checkin" {
					http.NotFound(w, r)
					return
				}
				var cipher []byte
				if err := app.store.db.QueryRow(`SELECT refresh_token_cipher FROM checkin_sites WHERE id=?`, id).Scan(&cipher); err != nil {
					t.Error(err)
				}
				plain, err := app.store.cipher.decrypt(cipher, siteAAD(id, "checkin-refresh-token"))
				if err != nil || plain != "rotated-refresh-9876" {
					t.Error("new request preceded durable rotation")
				} else {
					persistedBeforeRequest.Store(true)
				}
				if r.Header.Get("Authorization") != "Bearer rotated-access-1234" {
					t.Error("wrong access token")
				}
				if mode == "cancel" {
					app.cancel()
					return
				}
				if r.Method == "GET" {
					fmt.Fprint(w, `{"code":0,"data":{"checked_in":false}}`)
					return
				}
				if mode == "post500" {
					w.WriteHeader(500)
					return
				}
				if mode == "post401" {
					w.WriteHeader(401)
					return
				}
				fmt.Fprint(w, `{"code":0,"data":{"reward":1}}`)
			}))
			defer server.Close()
			clock := &testClock{now: time.Date(2026, 12, 4, 8, 29, 0, 0, time.UTC)}
			prober := &testProber{started: make(chan ProviderSecret, 4)}
			app = newCheckinTickTestApplication(t, t.TempDir(), nil, clock)
			app.prober = prober
			if _, err := app.replaceProviders(ctx, []ProviderInput{{SourceType: "codex-api-key", SourceRef: "rotation", Name: "Rotation", BaseURL: server.URL, APIKey: "fixture-key"}}); err != nil {
				t.Fatal(err)
			}
			sites, err := app.store.checkinSiteViews(ctx)
			if err != nil || len(sites) != 1 {
				t.Fatal("site missing")
			}
			id = sites[0].ID
			enabled, refresh := true, "original-refresh-1234"
			if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled, RefreshToken: &refresh}); err != nil {
				t.Fatal(err)
			}
			if mode == "log-failure" {
				if _, err := app.store.db.Exec(`CREATE TRIGGER reject_log BEFORE INSERT ON checkin_logs BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
					t.Fatal(err)
				}
			}
			var done <-chan struct{}
			if mode == "auto" {
				configureDailyCheckin(t, app, "08:30", "08:30", "UTC")
				clock.Set(time.Date(2026, 12, 4, 8, 30, 0, 0, time.UTC))
				var ran bool
				done, ran = app.runCheckinTick()
				if !ran {
					t.Fatal("refresh-only schedule omitted")
				}
			} else {
				var ids []string
				if mode != "manual-all" {
					ids = []string{id}
				}
				_, manualDone, err := app.startCheckinWithDone(ctx, ids)
				if err != nil {
					t.Fatal(err)
				}
				done = manualDone
			}
			waitDone(t, done)
			if !persistedBeforeRequest.Load() {
				t.Fatal("rotation never reached real check-in")
			}
			if mode == "manual-all" || mode == "auto" {
				select {
				case <-prober.started:
				case <-time.After(2 * time.Second):
					t.Fatal("success did not trigger balance follow-up")
				}
			} else {
				prober.mu.Lock()
				n := len(prober.calls)
				prober.mu.Unlock()
				if n != 0 {
					t.Fatal("failed check-in triggered balance follow-up")
				}
			}
			dir := app.dataDir
			if err := app.close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.close()
			tx, err := reopened.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			secret, err := reopened.checkinSiteSecrets(ctx, tx, []string{id}, "manual")
			_ = tx.Rollback()
			if err != nil || len(secret) != 1 || secret[0].Token != "rotated-access-1234" || secret[0].RefreshToken != "rotated-refresh-9876" {
				t.Fatal("rotation lost after reopening")
			}
			assertFilesDoNotContain(t, dir, []string{"original-refresh-1234", "rotated-access-1234", "rotated-refresh-9876"})
		})
	}
	t.Run("global exclusion and next rotation", func(t *testing.T) {
		ctx := context.Background()
		arrived, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		defer once.Do(func() { close(release) })
		var count atomic.Int32
		var receivedMu sync.Mutex
		var received []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/refresh" {
				body, _ := io.ReadAll(r.Body)
				var payload map[string]string
				_ = json.Unmarshal(body, &payload)
				receivedMu.Lock()
				received = append(received, payload["refresh_token"])
				receivedMu.Unlock()
				if count.Add(1) == 1 {
					close(arrived)
					select {
					case <-release:
					case <-time.After(2 * time.Second):
						t.Error("release not signaled")
						return
					}
				}
				fmt.Fprint(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh"}}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer new-access" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"checked_in":true}}`)
		}))
		defer server.Close()
		clock := &testClock{now: time.Date(2026, 12, 4, 8, 30, 0, 0, time.UTC)}
		app := newTestApplicationWithDeps(t, &testProber{}, nil, clock.Now)
		if _, err := app.replaceProviders(ctx, []ProviderInput{{SourceType: "codex-api-key", SourceRef: "a", Name: "A", BaseURL: server.URL, APIKey: "a"}, {SourceType: "codex-api-key", SourceRef: "b", Name: "B", BaseURL: "https://other.example", APIKey: "b"}}); err != nil {
			t.Fatal(err)
		}
		sites, err := app.store.checkinSiteViews(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var id, other string
		for _, s := range sites {
			if s.Origin == server.URL {
				id = s.ID
			} else {
				other = s.ID
			}
		}
		enabled, refresh := true, "original-refresh"
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Enabled: &enabled, RefreshToken: &refresh}); err != nil {
			t.Fatal(err)
		}
		_, done, err := app.startCheckinWithDone(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-arrived:
		case <-time.After(2 * time.Second):
			t.Fatal("refresh not started")
		}
		for _, ids := range [][]string{{id}, {other}, nil} {
			if _, err := app.startCheckin(ctx, ids); !errors.Is(err, errCheckinRunning) {
				t.Fatal("concurrent start accepted", err)
			}
		}
		if _, ran := app.runCheckinTick(); ran {
			t.Fatal("concurrent schedule accepted")
		}
		for _, field := range []string{"token", "refresh_token"} {
			for _, v := range []string{"manual-new", ""} {
				body, _ := json.Marshal(map[string]string{"site_id": id, field: v})
				response := handleManagement(app, managementRequest{Method: "PUT", Path: "/v0/management" + apiPathPrefix + "/checkin/site", Body: body})
				if response.StatusCode != 409 {
					t.Fatalf("concurrent update=%d", response.StatusCode)
				}
			}
		}
		once.Do(func() { close(release) })
		waitDone(t, done)
		clock.Set(clock.Now().Add(time.Minute))
		stale := "stale"
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, Token: &stale}); err != nil {
			t.Fatal(err)
		}
		_, done, err = app.startCheckinWithDone(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, done)
		receivedMu.Lock()
		defer receivedMu.Unlock()
		if len(received) != 2 || received[0] != "original-refresh" || received[1] != "new-refresh" {
			t.Fatalf("rotation reused stale refresh: %v", received)
		}
		manual := "hand-replaced"
		if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: id, RefreshToken: &manual}); err != nil {
			t.Fatal(err)
		}
	})
	var refreshCalls, getCalls, postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/refresh":
			refreshCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"rotated-access-1234","refresh_token":"rotated-refresh-9876"}}`))
		case "/api/v1/user/checkin":
			if r.Method == http.MethodGet {
				getCalls.Add(1)
				_, _ = w.Write([]byte(`{"code":0,"data":{"checked_in":false}}`))
			} else {
				postCalls.Add(1)
				_, _ = w.Write([]byte(`{"code":0,"message":"ok","data":{"reward":1}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	app, err := newApplicationWithDeps(t.TempDir(), &testProber{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.close() }()
	if _, err := app.replaceProviders(context.Background(), []ProviderInput{{
		SourceType: "codex-api-key", SourceRef: "refresh-integration", Name: "Refresh Integration", BaseURL: server.URL, APIKey: "sk-fixture",
	}}); err != nil {
		t.Fatal(err)
	}
	state, err := app.state(context.Background())
	if err != nil || len(state.CheckinSites) != 1 {
		t.Fatalf("state sites=%+v err=%v", state.CheckinSites, err)
	}
	enabled := true
	refreshToken := "original-refresh-1234"
	if _, err := app.updateCheckinSite(context.Background(), CheckinSiteUpdate{SiteID: state.CheckinSites[0].ID, Enabled: &enabled, RefreshToken: &refreshToken}); err != nil {
		t.Fatal(err)
	}
	_, done, err := app.startCheckinWithDone(context.Background(), []string{state.CheckinSites[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	if refreshCalls.Load() != 1 || getCalls.Load() != 1 || postCalls.Load() != 1 {
		t.Fatalf("request counts refresh=%d get=%d post=%d", refreshCalls.Load(), getCalls.Load(), postCalls.Load())
	}
	tx, err := app.store.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := app.store.checkinSiteSecrets(context.Background(), tx, []string{state.CheckinSites[0].ID}, "manual")
	_ = tx.Rollback()
	if err != nil || len(secrets) != 1 {
		t.Fatalf("secrets=%+v err=%v", secrets, err)
	}
	if secrets[0].Token != "rotated-access-1234" || secrets[0].RefreshToken != "rotated-refresh-9876" {
		t.Fatalf("rotated secrets=%+v", secrets[0])
	}
}

func TestRealCheckinMinutes(t *testing.T) {
	cases := []struct {
		name, day, zone, start, end string
		want                        []string
		count                       int
	}{
		{"full day", "2026-12-03", "UTC", "00:00", "23:59", nil, 1440},
		{"fixed", "2026-12-03", "UTC", "08:30", "08:30", []string{"08:30"}, 1},
		{"reverse", "2026-12-03", "UTC", "09:00", "08:00", nil, 0},
		{"spring gap", "2026-03-08", "America/New_York", "01:58", "03:01", []string{"01:58", "01:59", "03:00", "03:01"}, 4},
		{"all missing", "2026-03-08", "America/New_York", "02:00", "02:59", nil, 0},
		{"fall fold", "2026-11-01", "America/New_York", "00:59", "02:00", nil, 62},
		{"half hour jump", "2026-10-04", "Australia/Lord_Howe", "01:59", "02:30", []string{"01:59", "02:30"}, 2},
		{"partial minute", "1972-01-07", "Africa/Monrovia", "00:43", "00:45", []string{"00:44", "00:45"}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			got := realCheckinMinutes(tc.day, loc, tc.start, tc.end)
			if len(got) != tc.count {
				t.Fatalf("minutes=%v, count=%d, want %d", got, len(got), tc.count)
			}
			for i, minute := range got {
				if minute < tc.start || minute > tc.end || (i > 0 && got[i-1] >= minute) {
					t.Fatalf("invalid minute order: %v", got)
				}
			}
			if tc.want != nil && fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("minutes=%v, want %v", got, tc.want)
			}
			if tc.name == "full day" && (got[0] != "00:00" || got[1439] != "23:59") {
				t.Fatalf("lost endpoints: %v", got)
			}
			if tc.name == "fall fold" {
				count := 0
				for _, minute := range got {
					if minute == "01:30" {
						count++
					}
				}
				if count != 1 {
					t.Fatalf("01:30 appears %d times", count)
				}
			}
		})
	}
}

func TestPickCheckinMinute(t *testing.T) {
	minutes := []string{"08:00", "08:01", "11:00"}
	for _, index := range []int{0, 2} {
		calls := 0
		got, err := pickCheckinMinute(minutes, func(n int) (int, error) {
			calls++
			if n != 3 || calls != 1 {
				t.Fatalf("draw n=%d calls=%d", n, calls)
			}
			return index, nil
		})
		if err != nil || got != minutes[index] || calls != 1 {
			t.Fatalf("got=%q err=%v calls=%d", got, err, calls)
		}
	}
	got, err := pickCheckinMinute(nil, func(int) (int, error) { t.Fatal("empty set drew an index"); return 0, nil })
	if got != "" || err != nil {
		t.Fatalf("empty got=%q err=%v", got, err)
	}
	wantErr := errors.New("entropy unavailable")
	got, err = pickCheckinMinute(minutes, func(int) (int, error) { return 0, wantErr })
	if got != "" || !errors.Is(err, wantErr) {
		t.Fatalf("failed draw got=%q err=%v", got, err)
	}
}

func TestCheckinSettingsValidationAndTimezoneFallback(t *testing.T) {
	app := newTestApplication(t, &testProber{})
	for _, bad := range []string{"", "25:00", "8:30", "12:60", "08:30 ", " 08:30"} {
		if _, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinScheduleStart: &bad}); err == nil {
			t.Fatalf("start %q error=nil", bad)
		}
		if _, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinScheduleEnd: &bad}); err == nil {
			t.Fatalf("end %q error=nil", bad)
		}
	}
	badTZ := "Invalid/Timezone_Name"
	if _, err := app.updateSettings(context.Background(), SettingsUpdate{CheckinTimezone: &badTZ}); err == nil {
		t.Fatal("invalid CheckinTimezone error = nil")
	}

	autoCheckin := true
	settings, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinAutoEnabled: &autoCheckin, CheckinScheduleStart: ptrString("00:00"), CheckinScheduleEnd: ptrString("23:59")})
	if err != nil || !settings.CheckinAutoEnabled || settings.CheckinScheduleStart != "00:00" || settings.CheckinScheduleEnd != "23:59" {
		t.Fatalf("full day=%+v err=%v", settings, err)
	}
	if _, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinScheduleStart: ptrString("23:59"), CheckinScheduleEnd: ptrString("00:00")}); err == nil {
		t.Fatal("reverse range accepted")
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
	app := newCheckinTickTestApplication(t, t.TempDir(), exec, clock)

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

	_, done1, err := app.startCheckinWithDone(ctx, []string{site1ID})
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
	_, done2, err := app.startCheckinWithDone(ctx, []string{site1ID})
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
	_, done3, err := app.startCheckinWithDone(ctx, []string{site1ID})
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
	clock.Set(time.Date(2026, 12, 3, 0, 29, 30, 0, time.UTC))
	configureDailyCheckin(t, app, "08:30", "08:30", "Asia/Shanghai")

	// 手动只暂时阻塞自动批次，不消耗轮次。
	clock.Set(time.Date(2026, 12, 3, 0, 30, 10, 0, time.UTC))
	batch1, doneBlock, err := app.startCheckinWithDone(ctx, []string{site1ID})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-blockExec.started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked checkin did not start")
	}

	for _, conflictIDs := range [][]string{{site1ID}, {site2ID}, nil} {
		if _, err := app.startCheckin(ctx, conflictIDs); !errors.Is(err, errCheckinRunning) {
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

	if _, ran := app.runCheckinTick(); ran {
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
	assertDailyConsumed(t, app, "2026-12-03", false)
	blockExec.release = nil
	clock.Set(clock.Now().Add(10 * time.Second))
	tickDone, ran := app.runCheckinTick()
	if !ran || tickDone == nil {
		t.Fatal("runCheckinTick after manual batch finished did not run")
	}
	waitDone(t, tickDone)
	if blockExec.callCount.Load() != 3 {
		t.Fatalf("manual + scheduled site calls=%d, want 3", blockExec.callCount.Load())
	}
	if _, err := app.updateCheckinSite(ctx, CheckinSiteUpdate{SiteID: site2ID}); err != nil {
		t.Fatalf("updateCheckinSite after finish error = %v", err)
	}
}

// 调度单元测试不启动真实 ticker，避免与显式 tick 竞争。
func newCheckinTickTestApplication(t *testing.T, dir string, exec checkinExecutor, clock *testClock) *application {
	t.Helper()
	storage, err := openStoreAt(dir, clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if exec == nil {
		exec = sub2APICheckinExecutor{credentials: newWebCredentialCoordinator(storage)}
	}
	app := &application{store: storage, prober: &testProber{}, checkinExec: exec, nowFunc: clock.Now, dataDir: dir, ctx: ctx, cancel: cancel,
		schedulerNotify: make(chan struct{}, 1), checkinNotify: make(chan struct{}, 1), pendingRefreshIDs: make(map[string]struct{}), pendingRefreshRetryDelay: time.Second}
	t.Cleanup(func() {
		if err := app.close(); err != nil {
			t.Error(err)
		}
	})
	return app
}

func configureDailyCheckin(t *testing.T, app *application, start, end, timezone string) {
	t.Helper()
	enabled := true
	if _, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinAutoEnabled: &enabled, CheckinScheduleStart: &start, CheckinScheduleEnd: &end, CheckinTimezone: &timezone}); err != nil {
		t.Fatal(err)
	}
}

func addDailyCheckinSite(t *testing.T, app *application) string {
	t.Helper()
	if _, err := app.replaceProviders(t.Context(), []ProviderInput{testProviderInput(1, "one")}); err != nil {
		t.Fatal(err)
	}
	sites, err := app.store.checkinSiteViews(t.Context())
	if err != nil || len(sites) != 1 {
		t.Fatalf("sites=%v err=%v", sites, err)
	}
	enabled, token := true, "fixture-daily-token"
	if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: sites[0].ID, Enabled: &enabled, Token: &token}); err != nil {
		t.Fatal(err)
	}
	return sites[0].ID
}

func assertDailyConsumed(t *testing.T, app *application, date string, want bool) {
	t.Helper()
	var got int
	if err := app.store.db.QueryRow(`SELECT auto_consumed FROM checkin_daily WHERE local_date=?`, date).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if (got != 0) != want {
		t.Fatalf("date %s consumed=%d want %v", date, got, want)
	}
}

func TestCheckinDailyWindowAndDST(t *testing.T) {
	for _, tc := range []struct {
		name, day, zone, start, end, tick string
		want                              bool
	}{
		{"before plan", "2026-12-03", "UTC", "08:30", "08:30", "2026-12-03T08:29:59Z", false},
		{"end minute included", "2026-12-03", "UTC", "08:30", "08:30", "2026-12-03T08:30:59.999Z", true},
		{"next minute excluded", "2026-12-03", "UTC", "08:30", "08:30", "2026-12-03T08:31:00Z", false},
		{"late catchup", "2026-12-03", "UTC", "08:30", "08:35", "2026-12-03T08:34:10Z", true},
		{"missing spring hour", "2026-03-08", "America/New_York", "02:00", "02:59", "2026-03-08T07:00:00Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			day, _ := time.Parse("2006-01-02", tc.day)
			clock := &testClock{now: time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)}
			exec := &testCheckinExecutor{}
			app := newCheckinTickTestApplication(t, t.TempDir(), exec, clock)
			addDailyCheckinSite(t, app)
			configureDailyCheckin(t, app, tc.start, tc.end, tc.zone)
			if tc.name == "late catchup" {
				if _, err := app.store.db.Exec(`UPDATE checkin_daily SET planned_minute='08:30'`); err != nil {
					t.Fatal(err)
				}
			}
			tick, _ := time.Parse(time.RFC3339Nano, tc.tick)
			clock.Set(tick)
			done, ran := app.runCheckinTick()
			if ran != tc.want {
				t.Fatalf("ran=%v want %v", ran, tc.want)
			}
			if ran {
				waitDone(t, done)
			}
			assertDailyConsumed(t, app, tc.day, tc.want)
			if tc.name == "missing spring hour" {
				clock.Set(time.Date(2026, 3, 9, 1, 0, 0, 0, loc))
				s, err := app.state(t.Context())
				if err != nil || s.Settings.CheckinTodayPlanTime == "" {
					t.Fatalf("next day=%+v err=%v", s.Settings, err)
				}
			}
		})
	}
	t.Run("fall repeated minute", func(t *testing.T) {
		clock := &testClock{now: time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)}
		exec := &testCheckinExecutor{}
		app := newCheckinTickTestApplication(t, t.TempDir(), exec, clock)
		addDailyCheckinSite(t, app)
		configureDailyCheckin(t, app, "01:30", "01:30", "America/New_York")
		for i, hour := range []int{5, 6} {
			clock.Set(time.Date(2026, 11, 1, hour, 30, 10, 0, time.UTC))
			done, ran := app.runCheckinTick()
			if ran != (i == 0) {
				t.Fatalf("occurrence %d ran=%v", i, ran)
			}
			if ran {
				waitDone(t, done)
			}
		}
		if exec.callCount.Load() != 1 {
			t.Fatalf("requests=%d", exec.callCount.Load())
		}
	})
}

func TestCheckinDailyPlanRecomputeAndDateSwitch(t *testing.T) {
	t.Run("stable persisted and cutoff", func(t *testing.T) {
		clock := &testClock{now: time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)}
		dir := t.TempDir()
		app := newCheckinTickTestApplication(t, dir, &testCheckinExecutor{}, clock)
		configureDailyCheckin(t, app, "08:00", "11:00", "UTC")
		first, err := app.state(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.store.db.Exec(`CREATE TRIGGER reject_plan_insert BEFORE INSERT ON checkin_daily BEGIN SELECT RAISE(ABORT,'stable plan'); END;
CREATE TRIGGER reject_plan_update BEFORE UPDATE ON checkin_daily BEGIN SELECT RAISE(ABORT,'stable plan'); END;`); err != nil {
			t.Fatal(err)
		}
		for _, u := range []SettingsUpdate{{}, {CheckinScheduleStart: ptrString("08:00")}, {CleanupTimezone: ptrString("Asia/Tokyo")}, {UsageTimezone: ptrString("Asia/Shanghai")}} {
			got, err := app.updateSettings(t.Context(), u)
			if err != nil || got.CheckinTodayPlanTime != first.Settings.CheckinTodayPlanTime {
				t.Fatalf("stable update=%+v err=%v", got, err)
			}
		}
		if err := app.close(); err != nil {
			t.Fatal(err)
		}
		app = newCheckinTickTestApplication(t, dir, &testCheckinExecutor{}, clock)
		got, err := app.state(t.Context())
		if err != nil || got.Settings.CheckinTodayPlanTime != first.Settings.CheckinTodayPlanTime {
			t.Fatalf("restart=%+v err=%v", got.Settings, err)
		}
		if _, err := app.store.db.Exec(`DROP TRIGGER reject_plan_insert; DROP TRIGGER reject_plan_update;`); err != nil {
			t.Fatal(err)
		}
		clock.Set(time.Date(2026, 12, 3, 8, 29, 50, 0, time.UTC))
		configureDailyCheckin(t, app, "08:20", "08:30", "UTC")
		got, err = app.state(t.Context())
		if err != nil || got.Settings.CheckinTodayPlanTime != "08:30" {
			t.Fatalf("next minute=%+v %v", got.Settings, err)
		}
		clock.Set(time.Date(2026, 12, 3, 8, 30, 0, 0, time.UTC))
		view, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinScheduleStart: ptrString("08:21")})
		if err != nil || view.CheckinTodayPlanTime != "" {
			t.Fatalf("cutoff=%+v %v", view, err)
		}
		if err := app.close(); err != nil {
			t.Fatal(err)
		}
		app = newCheckinTickTestApplication(t, dir, &testCheckinExecutor{}, clock)
		got, err = app.state(t.Context())
		if err != nil || got.Settings.CheckinTodayPlanTime != "" {
			t.Fatalf("empty restart=%+v %v", got.Settings, err)
		}
		clock.Set(clock.Now().AddDate(0, 0, 1))
		got, err = app.state(t.Context())
		if err != nil || got.Settings.CheckinTodayPlanTime == "" {
			t.Fatalf("next day=%+v %v", got.Settings, err)
		}
	})
	t.Run("inherited timezone and transaction rollback", func(t *testing.T) {
		clock := &testClock{now: time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)}
		app := newCheckinTickTestApplication(t, t.TempDir(), &testCheckinExecutor{}, clock)
		configureDailyCheckin(t, app, "08:30", "08:30", "")
		for _, tc := range []struct {
			update       SettingsUpdate
			zone, minute string
		}{
			{SettingsUpdate{UsageTimezone: ptrString("UTC")}, "UTC", "08:30"},
			{SettingsUpdate{CleanupTimezone: ptrString("Asia/Tokyo")}, "Asia/Tokyo", ""},
			{SettingsUpdate{CleanupTimezone: ptrString("")}, "UTC", "08:30"},
		} {
			got, err := app.updateSettings(t.Context(), tc.update)
			if err != nil || got.CheckinEffectiveTimezone != tc.zone || got.CheckinTodayPlanTime != tc.minute {
				t.Fatalf("inherit=%+v err=%v", got, err)
			}
		}
		if _, err := app.store.db.Exec(`CREATE TRIGGER reject_new_plan BEFORE UPDATE ON checkin_daily BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
			t.Fatal(err)
		}
		if _, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinTimezone: ptrString("Asia/Tokyo"), CheckinScheduleStart: ptrString("08:20")}); err == nil {
			t.Fatal("write failure hidden")
		}
		got, err := app.state(t.Context())
		if err != nil || got.Settings.CheckinTimezone != "" || got.Settings.CheckinScheduleStart != "08:30" || got.Settings.CheckinTodayPlanTime != "08:30" {
			t.Fatalf("not rolled back=%+v err=%v", got.Settings, err)
		}
	})
	t.Run("completed date survives timezone switch back", func(t *testing.T) {
		clock := &testClock{now: time.Date(2026, 12, 3, 9, 39, 10, 0, time.UTC)}
		exec := &testCheckinExecutor{}
		app := newCheckinTickTestApplication(t, t.TempDir(), exec, clock)
		addDailyCheckinSite(t, app)
		configureDailyCheckin(t, app, "23:40", "23:41", "Pacific/Honolulu")
		if _, err := app.store.db.Exec(`UPDATE checkin_daily SET planned_minute='23:40' WHERE local_date='2026-12-02'`); err != nil {
			t.Fatal(err)
		}
		clock.Set(time.Date(2026, 12, 3, 9, 40, 10, 0, time.UTC))
		done, ran := app.runCheckinTick()
		if !ran {
			t.Fatal("first date omitted")
		}
		waitDone(t, done)
		assertView := func(view SettingsView, triggered bool, today, last string) {
			t.Helper()
			raw, err := json.Marshal(view)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			assertCheckinTriggerFields(t, fields, triggered, today, last)
		}
		state, err := app.state(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		assertView(state.Settings, true, "2026-12-02T23:40:10-10:00", "2026-12-02T23:40:10-10:00")
		got, err := app.updateSettings(t.Context(), SettingsUpdate{CheckinTimezone: ptrString("Pacific/Kiritimati")})
		if err != nil || got.CheckinTodayPlanTime != "23:41" {
			t.Fatalf("new date=%+v %v", got, err)
		}
		assertView(got, false, "", "2026-12-03T23:40:10+14:00")
		clock.Set(time.Date(2026, 12, 3, 9, 41, 10, 0, time.UTC))
		done, ran = app.runCheckinTick()
		if !ran {
			t.Fatal("second date omitted")
		}
		waitDone(t, done)
		got, err = app.updateSettings(t.Context(), SettingsUpdate{CheckinTimezone: ptrString("Pacific/Honolulu"), CheckinScheduleEnd: ptrString("23:42")})
		if err != nil || got.CheckinTodayPlanTime != "" {
			t.Fatalf("consumed switch=%+v %v", got, err)
		}
		assertView(got, true, "2026-12-02T23:40:10-10:00", "2026-12-02T23:41:10-10:00")
		clock.Set(time.Date(2026, 12, 3, 9, 42, 10, 0, time.UTC))
		if _, ran := app.runCheckinTick(); ran {
			t.Fatal("completed date restarted")
		}
		assertDailyConsumed(t, app, "2026-12-02", true)
		assertDailyConsumed(t, app, "2026-12-03", true)
		if exec.callCount.Load() != 2 {
			t.Fatalf("calls=%d", exec.callCount.Load())
		}
	})
}

func ptrString(value string) *string { return &value }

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

func TestCheckinDailyClaimAndRestart(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprint(interrupted), func(t *testing.T) {
			clock := &testClock{now: time.Date(2026, 12, 3, 8, 29, 0, 0, time.UTC)}
			exec := &testCheckinExecutor{resultFn: func(site CheckinSiteSecret, _ string) CheckinResult {
				return CheckinResult{SiteID: site.ID, Status: checkinStatusFailed}
			}}
			if interrupted {
				exec.release = make(chan struct{})
				exec.started = make(chan CheckinSiteSecret, 1)
			}
			dir := t.TempDir()
			app := newCheckinTickTestApplication(t, dir, exec, clock)
			id := addDailyCheckinSite(t, app)
			configureDailyCheckin(t, app, "08:30", "08:35", "UTC")
			if _, err := app.store.db.Exec(`UPDATE checkin_daily SET planned_minute='08:30'`); err != nil {
				t.Fatal(err)
			}
			if _, ran := app.runCheckinTick(); ran || exec.callCount.Load() != 0 {
				t.Fatal("early batch")
			}
			clock.Set(time.Date(2026, 12, 3, 8, 30, 5, 0, time.UTC))
			done, ran := app.runCheckinTick()
			if !ran {
				t.Fatal("batch omitted")
			}
			assertDailyConsumed(t, app, "2026-12-03", true)
			if interrupted {
				select {
				case <-exec.started:
				case <-time.After(2 * time.Second):
					t.Fatal("worker not entered")
				}
				logs, err := app.store.checkinLogs(t.Context(), "", 50, 0)
				if err != nil || len(logs) != 0 {
					t.Fatalf("pre-result logs=%v err=%v", logs, err)
				}
				if _, err := app.store.db.Exec(`CREATE TRIGGER reject_result BEFORE INSERT ON checkin_logs BEGIN SELECT RAISE(ABORT,'interrupted'); END;`); err != nil {
					t.Fatal(err)
				}
			} else {
				waitDone(t, done)
			}
			if err := app.close(); err != nil {
				t.Fatal(err)
			}
			waitDone(t, done)
			exec2 := &testCheckinExecutor{resultFn: func(site CheckinSiteSecret, _ string) CheckinResult {
				return CheckinResult{SiteID: site.ID, Status: checkinStatusAlreadyCheckedIn}
			}}
			clock.Set(time.Date(2026, 12, 3, 8, 31, 10, 0, time.UTC))
			app2 := newCheckinTickTestApplication(t, dir, exec2, clock)
			if interrupted {
				if _, err := app2.store.db.Exec(`DROP TRIGGER reject_result`); err != nil {
					t.Fatal(err)
				}
			}
			if _, ran := app2.runCheckinTick(); ran {
				t.Fatal("restart reopened daily round")
			}
			// 自动认领不占手动分钟；手动不改变自动日期记录。
			_, manual, err := app2.startCheckinWithDone(t.Context(), []string{id})
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, manual)
			if _, _, err := app2.startCheckinWithDone(t.Context(), []string{id}); !errors.Is(err, errCheckinSameMinute) {
				t.Fatalf("manual dedupe=%v", err)
			}
			assertDailyConsumed(t, app2, "2026-12-03", true)
			inputs := []ProviderInput{testProviderInput(1, "one"), testProviderInput(2, "two")}
			if _, err := app2.replaceProviders(t.Context(), inputs); err != nil {
				t.Fatal(err)
			}
			sites, _ := app2.store.checkinSiteViews(t.Context())
			enabled, token := true, "new-site-token"
			for _, s := range sites {
				if s.ID != id {
					if _, err := app2.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: s.ID, Enabled: &enabled, Token: &token}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, ran := app2.runCheckinTick(); ran {
				t.Fatal("new site reopened consumed round")
			}
			clock.Set(time.Date(2026, 12, 4, 8, 35, 10, 0, time.UTC))
			next, ran := app2.runCheckinTick()
			if !ran {
				t.Fatal("next day omitted")
			}
			waitDone(t, next)
			if exec2.callCount.Load() != 3 {
				t.Fatalf("manual + next day calls=%d want 3", exec2.callCount.Load())
			}
		})
	}
	t.Run("no eligible sites keeps round", func(t *testing.T) {
		clock := &testClock{now: time.Date(2026, 12, 3, 8, 29, 0, 0, time.UTC)}
		exec := &testCheckinExecutor{}
		app := newCheckinTickTestApplication(t, t.TempDir(), exec, clock)
		configureDailyCheckin(t, app, "08:30", "08:30", "UTC")
		clock.Set(time.Date(2026, 12, 3, 8, 30, 10, 0, time.UTC))
		if _, ran := app.runCheckinTick(); ran {
			t.Fatal("empty batch started")
		}
		assertDailyConsumed(t, app, "2026-12-03", false)
		addDailyCheckinSite(t, app)
		done, ran := app.runCheckinTick()
		if !ran {
			t.Fatal("new eligible site omitted")
		}
		waitDone(t, done)
		assertDailyConsumed(t, app, "2026-12-03", true)
	})
}

func TestCheckinPreparationFailureKeepsMinuteAvailable(t *testing.T) {
	for _, field := range []string{"proxy_cipher", "token_cipher", "refresh_token_cipher", "claim_sql", "cancel", "past_end"} {
		t.Run(field, func(t *testing.T) {
			clock := &testClock{now: time.Date(2026, 12, 3, 8, 29, 0, 0, time.UTC)}
			exec := &testCheckinExecutor{}
			app := newCheckinTickTestApplication(t, t.TempDir(), exec, clock)
			id := addDailyCheckinSite(t, app)
			refresh := "fixture-refresh"
			if _, err := app.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: id, RefreshToken: &refresh}); err != nil {
				t.Fatal(err)
			}
			configureDailyCheckin(t, app, "08:30", "08:30", "UTC")
			clock.Set(time.Date(2026, 12, 3, 8, 30, 10, 0, time.UTC))
			table := "checkin_sites"
			if field == "proxy_cipher" {
				table = "providers"
			}
			var original []byte
			switch field {
			case "claim_sql":
				if _, err := app.store.db.Exec(`CREATE TRIGGER reject_claim BEFORE UPDATE OF auto_consumed ON checkin_daily BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				app.cancel()
			case "past_end":
				calls := 0
				app.nowFunc = func() time.Time {
					calls++
					switch calls {
					case 1:
						return clock.Now()
					case 2:
						return clock.Now().Add(time.Minute)
					default:
						t.Fatal("unbounded clock consumption")
						return time.Time{}
					}
				}
			default:
				if err := app.store.db.QueryRow("SELECT " + field + " FROM " + table).Scan(&original); err != nil {
					t.Fatal(err)
				}
				if field == "refresh_token_cipher" && len(original) == 0 {
					t.Fatal("refresh failure fixture is empty")
				}
				if _, err := app.store.db.Exec("UPDATE " + table + " SET " + field + "=X'01'"); err != nil {
					t.Fatal(err)
				}
			}
			if _, ran := app.runCheckinTick(); ran {
				t.Fatal("preparation failure started batch")
			}
			assertDailyConsumed(t, app, "2026-12-03", false)
			if exec.callCount.Load() != 0 {
				t.Fatal("request before successful preparation")
			}
			switch field {
			case "claim_sql":
				if _, err := app.store.db.Exec(`DROP TRIGGER reject_claim`); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				app.ctx, app.cancel = context.WithCancel(context.Background())
			case "past_end":
				app.nowFunc = clock.Now
				clock.Set(clock.Now().AddDate(0, 0, 1))
			default:
				if _, err := app.store.db.Exec("UPDATE "+table+" SET "+field+"=?", original); err != nil {
					t.Fatal(err)
				}
			}
			done, ran := app.runCheckinTick()
			if !ran {
				t.Fatal("repaired retry omitted")
			}
			waitDone(t, done)
			if exec.callCount.Load() != 1 {
				t.Fatalf("requests=%d", exec.callCount.Load())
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
			_, done, err := app.startCheckinWithDone(ctx, []string{assocSiteID})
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
		_, done, err := app.startCheckinWithDone(ctx, []string{assocSiteID})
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

		_, checkinDone, err := app.startCheckinWithDone(ctx, []string{qSiteID})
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
			_, done, err := app.startCheckinWithDone(ctx, []string{siteID})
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
		_, done, err := app.startCheckinWithDone(ctx, []string{siteID})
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
		_, done, err = app.startCheckinWithDone(ctx, []string{siteID})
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
