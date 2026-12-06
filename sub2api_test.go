package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeWebBalancePayload(t *testing.T) {
	for _, tc := range []struct {
		body  string
		want  float64
		valid bool
	}{
		{`{"balance":1.5}`, 1.5, true}, {`{"code":0,"data":{"balance":0}}`, 0, true},
		{`{"balance":-1}`, -1, true}, {`{"data":{"balance":-2.5}}`, -2.5, true},
		{`{"balance":1e200}`, 1e200, true}, {`{"balance":null,"data":{"balance":2}}`, 2, true},
		{`{"balance":"1"}`, 0, false}, {`{"balance":null}`, 0, false}, {`{"balance":1e309}`, 0, false},
		{`{"balance":NaN}`, 0, false}, {`{"balance":Infinity}`, 0, false}, {`[]`, 0, false},
		{`{"code":1,"balance":1}`, 0, false}, {`{"code":"0","balance":1}`, 0, false},
		{`{"code":null,"balance":1}`, 0, false}, {`{"code":false,"balance":1}`, 0, false},
		{`{"code":1e-999,"balance":1}`, 0, false}, {`{"code":-0.0e100,"balance":1}`, 1, true},
		{`{"balance":1} {}`, 0, false}, {`{"data":{"balance":"2"}}`, 0, false},
	} {
		got, err := parseWebBalance([]byte(tc.body))
		if (err == nil) != tc.valid || (tc.valid && got != tc.want) {
			t.Errorf("body=%s got=%v err=%v want=%v/%v", tc.body, got, err, tc.want, tc.valid)
		}
	}
}

func TestParseUsageResponse(t *testing.T) {
	valid := true
	tests := []struct {
		name      string
		body      string
		remaining *float64
		mode      string
		unlimited bool
		wantError bool
	}{
		{name: "wallet zero", body: `{"planName":"钱包余额","remaining":0,"unit":"USD","usage":{"rpm":1}}`, remaining: floatPointer(0), mode: "legacy"},
		{name: "quota limited", body: `{"mode":"quota_limited","isValid":true,"quota":{"remaining":12.5,"unit":"USD"}}`, remaining: floatPointer(12.5), mode: "quota_limited"},
		{name: "unrestricted unlimited", body: `{"mode":"unrestricted","remaining":-1,"unit":"USD"}`, remaining: floatPointer(-1), mode: "unrestricted", unlimited: true},
		{name: "legacy balance", body: `{"balance":9.25}`, remaining: floatPointer(9.25), mode: "legacy"},
		{name: "subscription without balance", body: `{"mode":"unrestricted","subscription":{"renewsAt":"2026-09-01T00:00:00Z"}}`, mode: "unrestricted"},
		{name: "rate limits without balance", body: `{"mode":"quota_limited","isValid":true,"status":"active","rate_limits":[{"window":"5h","limit":10,"used":2,"remaining":8}]}`, mode: "quota_limited"},
		{name: "missing balance", body: `{"planName":"unknown"}`, wantError: true},
		{name: "invalid negative", body: `{"remaining":-2}`, wantError: true},
		{name: "unsupported mode", body: `{"mode":"other","remaining":1}`, wantError: true},
		{name: "invalid json", body: `{`, wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseUsageResponse([]byte(test.body))
			if test.wantError {
				if err == nil {
					t.Fatal("parseUsageResponse() error = nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseUsageResponse() error = %v", err)
			}
			if !got.Success || got.Mode != test.mode || got.Unlimited != test.unlimited {
				t.Fatalf("snapshot = %+v", got)
			}
			if (got.Remaining == nil) != (test.remaining == nil) {
				t.Fatalf("remaining = %v, want %v", got.Remaining, test.remaining)
			}
			if got.Remaining != nil && *got.Remaining != *test.remaining {
				t.Fatalf("remaining = %v, want %v", *got.Remaining, *test.remaining)
			}
			if test.name == "wallet zero" {
				if got.PlanName != "钱包余额" || got.Unit != "USD" || !json.Valid(got.Usage) {
					t.Fatalf("wallet snapshot = %+v", got)
				}
			}
			if test.name == "quota limited" && (got.IsValid == nil || *got.IsValid != valid) {
				t.Fatalf("is_valid = %v, want true", got.IsValid)
			}
		})
	}
}

func TestParseUsageResponsePreservesCompleteDetails(t *testing.T) {
	body := []byte(`{
		"mode":"quota_limited",
		"isValid":true,
		"status":"active",
		"planName":"团队额度",
		"remaining":9,
		"unit":"USD",
		"quota":{"limit":10,"used":1,"remaining":9,"unit":"USD"},
		"rate_limits":[{"window":"5h","limit":5,"used":1,"remaining":4,"window_start":"2026-08-02T00:00:00Z","reset_at":"2026-08-02T05:00:00Z"}],
		"expires_at":"2026-09-01T00:00:00Z",
		"days_until_expiry":30,
		"subscription":{"daily_usage_usd":1,"daily_limit_usd":10,"weekly_usage_usd":2,"weekly_limit_usd":20,"monthly_usage_usd":3,"monthly_limit_usd":30,"weekly_window_start":"2026-07-27T00:00:00Z","expires_at":"2026-09-01T00:00:00Z"},
		"usage":{"today":{"requests":1,"input_tokens":10,"output_tokens":20,"cache_creation_tokens":2,"cache_read_tokens":3,"total_tokens":35,"cost":0.2,"actual_cost":0.1},"total":{"requests":4,"input_tokens":40,"output_tokens":50,"cache_creation_tokens":5,"cache_read_tokens":6,"total_tokens":101,"cost":1.2,"actual_cost":1},"average_duration_ms":1234,"rpm":2,"tpm":30},
		"daily_usage":[{"date":"2026-08-02","requests":1,"actual_cost":0.1}],
		"model_stats":[{"model":"claude-sonnet","requests":1,"actual_cost":0.1}],
		"future_field":{"kept":true}
	}`)

	got, err := parseUsageResponse(body)
	if err != nil {
		t.Fatalf("parseUsageResponse() error = %v", err)
	}
	if !json.Valid(got.Details) {
		t.Fatalf("details are not valid JSON: %q", got.Details)
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(got.Details, &details); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	for _, key := range []string{
		"mode", "isValid", "status", "planName", "remaining", "unit", "quota",
		"rate_limits", "expires_at", "days_until_expiry", "subscription", "usage",
		"daily_usage", "model_stats", "future_field",
	} {
		if _, ok := details[key]; !ok {
			t.Errorf("details do not preserve %q", key)
		}
	}
	var usage map[string]any
	if err := json.Unmarshal(got.Usage, &usage); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	if usage["rpm"] != float64(2) || usage["tpm"] != float64(30) || usage["average_duration_ms"] != float64(1234) {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestParseUsageResponseRejectsOversize(t *testing.T) {
	_, err := parseUsageResponse([]byte(strings.Repeat("x", maxUsageResponseBytes+1)))
	if err == nil {
		t.Fatal("parseUsageResponse() error = nil")
	}
}

func TestBuildUsageURL(t *testing.T) {
	tests := map[string]string{
		"https://api.example.com":                 "https://api.example.com/v1/usage",
		"https://api.example.com/tenant":          "https://api.example.com/tenant/v1/usage",
		"https://api.example.com/tenant/v1":       "https://api.example.com/tenant/v1/usage",
		"https://api.example.com/tenant/v1/usage": "https://api.example.com/tenant/v1/usage",
	}
	for input, want := range tests {
		got, err := buildUsageURL(input)
		if err != nil {
			t.Fatalf("buildUsageURL(%q) error = %v", input, err)
		}
		if got != want {
			t.Fatalf("buildUsageURL(%q) = %q, want %q", input, got, want)
		}
	}

	for _, input := range []string{"", "ftp://api.example.com", "https://user:pass@api.example.com", "https://api.example.com?q=1"} {
		if _, err := buildUsageURL(input); err == nil {
			t.Fatalf("buildUsageURL(%q) error = nil", input)
		}
	}
}

func TestBuildBillingURL(t *testing.T) {
	tests := map[string]string{
		"https://api.example.com":                           "https://api.example.com/v1/sub2api/billing",
		"https://api.example.com/tenant":                    "https://api.example.com/tenant/v1/sub2api/billing",
		"https://api.example.com/tenant/v1":                 "https://api.example.com/tenant/v1/sub2api/billing",
		"https://api.example.com/tenant/v1/usage":           "https://api.example.com/tenant/v1/sub2api/billing",
		"https://api.example.com/tenant/v1/sub2api/billing": "https://api.example.com/tenant/v1/sub2api/billing",
	}
	for input, want := range tests {
		got, err := buildBillingURL(input)
		if err != nil {
			t.Fatalf("buildBillingURL(%q) error = %v", input, err)
		}
		if got != want {
			t.Fatalf("buildBillingURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAddUsageQuery(t *testing.T) {
	got := addUsageQuery("https://api.example.com/tenant/v1/usage", UsageQuery{
		Days: 7, StartDate: "2026-07-01", EndDate: "2026-07-31", Timezone: "Asia/Shanghai",
	})
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse usage URL: %v", err)
	}
	want := map[string]string{
		"days": "7", "start_date": "2026-07-01", "end_date": "2026-07-31", "timezone": "Asia/Shanghai",
	}
	for key, value := range want {
		if parsed.Query().Get(key) != value {
			t.Errorf("query %s = %q, want %q", key, parsed.Query().Get(key), value)
		}
	}
}

func TestProbePreservesUsageQueryAndBilling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer secret-key" {
			t.Errorf("Authorization = %q", request.Header.Get("Authorization"))
		}
		if request.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", request.Header.Get("Accept"))
		}
		switch request.URL.Path {
		case "/v1/usage":
			for key, want := range map[string]string{
				"days": "7", "start_date": "2026-07-01", "end_date": "2026-07-31", "timezone": "Asia/Shanghai",
			} {
				if request.URL.Query().Get(key) != want {
					t.Errorf("usage query %s = %q, want %q", key, request.URL.Query().Get(key), want)
				}
			}
			_, _ = response.Write([]byte(`{"remaining":12,"unit":"USD"}`))
		case "/v1/sub2api/billing":
			_, _ = response.Write([]byte(`{"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token","group_rate_multiplier":0.75,"user_rate_multiplier":0.5,"resolved_rate_multiplier":0.5,"peak_rate_enabled":true,"peak_start":"09:00","peak_end":"18:00","peak_rate_multiplier":1.5,"applied_peak_multiplier":1.5,"effective_rate_multiplier":0.75,"timezone":"Asia/Shanghai","observed_at":"2026-08-03T00:00:00Z","future_field":"ignored"}`))
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	got := (sub2APIProber{}).Probe(context.Background(), ProviderSecret{
		ID: "provider-1", BaseURL: server.URL, APIKey: "secret-key",
	}, Settings{
		TimeoutSeconds: 2, UsageDays: 7, UsageStartDate: "2026-07-01",
		UsageEndDate: "2026-07-31", UsageTimezone: "Asia/Shanghai",
	})
	if !got.Success || got.UsageQuery == nil || got.UsageQuery.Days != 7 || got.UsageQuery.Timezone != "Asia/Shanghai" {
		t.Fatalf("usage snapshot = %+v", got)
	}
	if got.Billing == nil || got.Billing.EffectiveRateMultiplier != 0.75 || got.Billing.AppliedPeakMultiplier == nil || *got.Billing.AppliedPeakMultiplier != 1.5 || got.BillingError != "" {
		t.Fatalf("billing snapshot = %+v, error %q", got.Billing, got.BillingError)
	}
	encoded, err := json.Marshal(got.Billing)
	if err != nil || bytes.Contains(encoded, []byte("future_field")) {
		t.Fatalf("normalized billing = %s, %v", encoded, err)
	}
}

func TestProbeTreatsBillingFailureAsSupplementary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/usage" {
			_, _ = response.Write([]byte(`{"remaining":3,"unit":"USD"}`))
			return
		}
		http.NotFound(response, request)
	}))
	defer server.Close()

	got := (sub2APIProber{}).Probe(context.Background(), ProviderSecret{
		BaseURL: server.URL, APIKey: "secret-key",
	}, Settings{TimeoutSeconds: 2})
	if !got.Success || got.Remaining == nil || *got.Remaining != 3 || got.Billing != nil || got.BillingError != "not_supported" {
		t.Fatalf("Probe() = %+v", got)
	}
}

func TestProbeRetriesTransientUsageResponse(t *testing.T) {
	var usageCalls atomic.Int32
	var progress []RetryProgress
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/usage":
			if usageCalls.Add(1) == 1 {
				response.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = response.Write([]byte(`{"remaining":3,"unit":"USD"}`))
		case "/v1/sub2api/billing":
			response.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	got := (sub2APIProber{}).ProbeWithProgress(context.Background(), ProviderSecret{ID: "provider-1", BaseURL: server.URL, APIKey: "secret-key"}, Settings{TimeoutSeconds: 2, RetryCount: 1}, func(value RetryProgress) {
		progress = append(progress, value)
	})
	if !got.Success || usageCalls.Load() != 2 || got.BillingError != "not_supported" {
		t.Fatalf("ProbeWithProgress() = %+v, usage calls %d", got, usageCalls.Load())
	}
	if len(progress) < 2 || progress[0].Endpoint != "usage" || progress[0].Retry != 1 || progress[len(progress)-1].Retry != 0 {
		t.Fatalf("retry progress = %+v", progress)
	}
}

func TestBillingHTTPErrorCodes(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusUnauthorized: "unauthorized",
		http.StatusForbidden:    "forbidden",
		http.StatusNotFound:     "not_supported",
		http.StatusBadGateway:   "http_502",
	} {
		if got := billingHTTPErrorCode(status); got != want {
			t.Errorf("billingHTTPErrorCode(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestProbeBillingTimeoutIsSafe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = response.Write([]byte(`{}`))
	}))
	defer server.Close()
	client := &http.Client{Timeout: 10 * time.Millisecond}
	billing, code := probeBilling(context.Background(), client, ProviderSecret{BaseURL: server.URL, APIKey: "secret-key"})
	if billing != nil || code != "timeout" {
		t.Fatalf("probeBilling() = %+v, %q", billing, code)
	}
}

func TestParseBillingResponseKeepsZeroMultiplier(t *testing.T) {
	body := []byte(`{"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token","group_rate_multiplier":1,"resolved_rate_multiplier":1,"peak_rate_enabled":true,"peak_start":"00:00","peak_end":"23:59","peak_rate_multiplier":0,"applied_peak_multiplier":0,"effective_rate_multiplier":0,"timezone":"UTC","observed_at":"2026-08-03T00:00:00Z"}`)
	got, err := parseBillingResponse(body)
	if err != nil || got.PeakRateMultiplier == nil || *got.PeakRateMultiplier != 0 || got.EffectiveRateMultiplier != 0 {
		t.Fatalf("parseBillingResponse() = %+v, %v", got, err)
	}
	for _, invalid := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token","group_rate_multiplier":null,"resolved_rate_multiplier":1,"peak_rate_enabled":false,"effective_rate_multiplier":1,"observed_at":"2026-08-03T00:00:00Z"}`),
		[]byte(`{"object":"other","schema_version":1,"billing_scope":"token","group_rate_multiplier":1,"resolved_rate_multiplier":1,"peak_rate_enabled":false,"effective_rate_multiplier":1,"observed_at":"2026-08-03T00:00:00Z"}`),
		[]byte(`{"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token","group_rate_multiplier":-1,"resolved_rate_multiplier":1,"peak_rate_enabled":false,"effective_rate_multiplier":1,"observed_at":"2026-08-03T00:00:00Z"}`),
	} {
		if _, err := parseBillingResponse(invalid); err == nil {
			t.Fatalf("parseBillingResponse(%s) error = nil", invalid)
		}
	}
	if _, err := parseBillingResponse([]byte(strings.Repeat("x", maxUsageResponseBytes+1))); err == nil {
		t.Fatal("oversized billing response error = nil")
	}
}

func TestNormalizeProxyURL(t *testing.T) {
	for _, input := range []string{
		"http://127.0.0.1:7890",
		"https://proxy.example.com",
		"socks5://127.0.0.1:1080",
		"socks5h://user:pass@proxy.example.com:1080",
	} {
		if _, err := normalizeProxyURL(input); err != nil {
			t.Fatalf("normalizeProxyURL(%q) error = %v", input, err)
		}
	}
	for _, input := range []string{"proxy.example.com:8080", "ftp://proxy.example.com", "http://proxy.example.com?q=1"} {
		if _, err := normalizeProxyURL(input); err == nil {
			t.Fatalf("normalizeProxyURL(%q) error = nil", input)
		}
	}
}

func TestProbeUsesProviderProxyBeforeGlobalProxy(t *testing.T) {
	var providerCalls atomic.Int32
	var globalCalls atomic.Int32
	providerProxy := usageProxyServer(t, &providerCalls, 7)
	defer providerProxy.Close()
	globalProxy := usageProxyServer(t, &globalCalls, 3)
	defer globalProxy.Close()

	provider := ProviderSecret{
		ID:       "provider-1",
		BaseURL:  "http://upstream.invalid",
		APIKey:   "secret-key",
		ProxyURL: providerProxy.URL,
	}
	settings := Settings{GlobalProxy: globalProxy.URL, TimeoutSeconds: 2}
	got := (sub2APIProber{}).Probe(context.Background(), provider, settings)
	if !got.Success || got.Remaining == nil || *got.Remaining != 7 {
		t.Fatalf("Probe() = %+v", got)
	}
	if providerCalls.Load() != 2 || globalCalls.Load() != 0 {
		t.Fatalf("proxy calls: provider=%d global=%d", providerCalls.Load(), globalCalls.Load())
	}

	provider.ProxyURL = ""
	got = (sub2APIProber{}).Probe(context.Background(), provider, settings)
	if !got.Success || got.Remaining == nil || *got.Remaining != 3 {
		t.Fatalf("Probe() with global proxy = %+v", got)
	}
	if globalCalls.Load() != 2 {
		t.Fatalf("global proxy calls = %d, want 2", globalCalls.Load())
	}
}

func TestProbeClientDropsAuthorizationOnCrossOriginRedirect(t *testing.T) {
	client, err := newProbeHTTPClient("", 2*time.Second)
	if err != nil {
		t.Fatalf("newProbeHTTPClient() error = %v", err)
	}
	defer client.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodGet, "http://other.example.com/v1/usage", nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer secret")
	original, err := http.NewRequest(http.MethodGet, "https://api.example.com/v1/usage", nil)
	if err != nil {
		t.Fatalf("create original request: %v", err)
	}
	if err := client.CheckRedirect(request, []*http.Request{original}); err != nil {
		t.Fatalf("CheckRedirect() error = %v", err)
	}
	if request.Header.Get("Authorization") != "" {
		t.Fatal("Authorization was retained across origin redirect")
	}

	request.URL.Host = original.URL.Host
	request.URL.Scheme = "http"
	request.Header.Set("Authorization", "Bearer secret")
	if err := client.CheckRedirect(request, []*http.Request{original}); err != nil {
		t.Fatalf("CheckRedirect() scheme change error = %v", err)
	}
	if request.Header.Get("Authorization") != "" {
		t.Fatal("Authorization was retained across scheme redirect")
	}
}

func usageProxyServer(t *testing.T, calls *atomic.Int32, remaining float64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Header.Get("Authorization") != "Bearer secret-key" {
			t.Errorf("Authorization = %q", request.Header.Get("Authorization"))
		}
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/v1/usage":
			if request.URL.Query().Get("days") != "30" {
				t.Errorf("usage days = %q, want 30", request.URL.Query().Get("days"))
			}
			_, _ = response.Write([]byte(`{"remaining":` + formatTestFloat(remaining) + `,"unit":"USD"}`))
		case "/v1/sub2api/billing":
			_, _ = response.Write([]byte(`{"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token","group_rate_multiplier":0.75,"resolved_rate_multiplier":0.5,"peak_rate_enabled":false,"effective_rate_multiplier":0.5,"observed_at":"2026-08-03T00:00:00Z"}`))
		default:
			t.Errorf("request path = %q", request.URL.Path)
		}
	}))
}

func floatPointer(value float64) *float64 {
	return &value
}

func formatTestFloat(value float64) string {
	data, _ := json.Marshal(value)
	return string(data)
}
