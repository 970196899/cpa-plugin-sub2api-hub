package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCheckinAutoDetectsThreeProtocolsAndReusesMemory(t *testing.T) {
	cases := []struct {
		name       string
		statusPath string
		postPath   string
		wantProto  string
	}{
		{name: "xingchi", statusPath: "/api/v1/user/checkin", postPath: "/api/v1/user/checkin", wantProto: checkinProtocolXingchi},
		{name: "qingxiang", statusPath: "/api/v1/check-in/status", postPath: "/api/v1/check-in", wantProto: checkinProtocolQingxiang},
		{name: "chat", statusPath: "/api/checkin/status", postPath: "/api/checkin", wantProto: checkinProtocolChat},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var probePaths []string
			var checked atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok-proto-1234" {
					t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
				}
				if r.Header.Get("Accept") != "application/json" {
					t.Errorf("Accept = %q", r.Header.Get("Accept"))
				}
				if !strings.HasPrefix(r.Header.Get("User-Agent"), "cpa-plugin-sub2api-hub/") {
					t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
				}
				if r.Method == http.MethodGet {
					probePaths = append(probePaths, r.URL.Path)
				}
				if r.URL.Path == tc.statusPath && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					if checked.Load() {
						_, _ = w.Write([]byte(`{"code":0,"data":{"checked_in":true,"reward":1.25,"unit":"USD"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"code":0,"data":{"checked_in":false}}`))
					return
				}
				if r.URL.Path == tc.postPath && r.Method == http.MethodPost {
					if r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("POST Content-Type = %q", r.Header.Get("Content-Type"))
					}
					body, _ := io.ReadAll(r.Body)
					if strings.TrimSpace(string(body)) != "{}" {
						t.Errorf("POST body = %q, want {}", string(body))
					}
					checked.Store(true)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"code":0,"message":"checkin ok","data":{"reward":1.25,"unit":"USD"}}`))
					return
				}
				http.NotFound(w, r)
			}))
			defer server.Close()

			exec := sub2APICheckinExecutor{}
			site := CheckinSiteSecret{
				ID:           "site-1",
				Origin:       server.URL,
				Enabled:      true,
				ProtocolMode: checkinProtocolAuto,
				Token:        "tok-proto-1234",
			}
			settings := Settings{TimeoutSeconds: 5}

			res := exec.Execute(context.Background(), site, "", settings)
			if res.Status != checkinStatusSuccess || res.Protocol != tc.wantProto || res.DetectedProtocol != tc.wantProto {
				t.Fatalf("Execute(1st) = %+v, want protocol %q", res, tc.wantProto)
			}
			if res.Reward == nil || *res.Reward != 1.25 || res.Unit != "USD" || res.Message == "" {
				t.Fatalf("Execute(1st) reward/unit/msg = %+v", res)
			}

			// Second run with remembered protocol should hit tc.statusPath directly without probing earlier paths.
			probePaths = nil
			site.DetectedProtocol = res.DetectedProtocol
			res2 := exec.Execute(context.Background(), site, "", settings)
			if res2.Status != checkinStatusAlreadyCheckedIn || res2.DetectedProtocol != tc.wantProto {
				t.Fatalf("Execute(2nd) = %+v", res2)
			}
			if len(probePaths) != 1 || probePaths[0] != tc.statusPath {
				t.Fatalf("remembered protocol probePaths = %v, want [%s]", probePaths, tc.statusPath)
			}
		})
	}
}

func TestCheckinAutoRedetectsWhenRememberedProtocolTurns404(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/check-in/status" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"checked_in":false}`))
		case r.URL.Path == "/api/v1/check-in" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"success":true,"amount":0.8,"unit":"USD","message":"done"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:               "site-re",
		Origin:           server.URL,
		ProtocolMode:     checkinProtocolAuto,
		DetectedProtocol: checkinProtocolXingchi,
		Token:            "tok-re-1111",
	}, "", Settings{TimeoutSeconds: 5})
	if res.Status != checkinStatusSuccess || res.Protocol != checkinProtocolQingxiang || res.DetectedProtocol != checkinProtocolQingxiang {
		t.Fatalf("redetect result = %+v", res)
	}
	if res.Reward == nil || *res.Reward != 0.8 {
		t.Fatalf("redetect reward = %+v", res)
	}
}

func TestCheckinAutoIgnoresSPAHTMLFallbackAndMarksAll404Unsupported(t *testing.T) {
	// Scenario A: first two endpoints return 200 HTML SPA fallback; third (chat) returns JSON.
	spaAndChat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/user/checkin" || r.URL.Path == "/api/v1/check-in/status":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body>SPA Index</body></html>`))
		case r.URL.Path == "/api/checkin/status" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"checked_in":false}`))
		case r.URL.Path == "/api/checkin" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"reward":0.5,"unit":"USD","message":"chat ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer spaAndChat.Close()

	resA := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-spa",
		Origin:       spaAndChat.URL,
		ProtocolMode: checkinProtocolAuto,
		Token:        "tok-spa-1111",
	}, "", Settings{TimeoutSeconds: 5})
	if resA.Status != checkinStatusSuccess || resA.DetectedProtocol != checkinProtocolChat {
		t.Fatalf("SPA fallback result = %+v, want chat success", resA)
	}

	// Scenario B: all 3 protocols return 404 (or HTML) -> unsupported & empty detected protocol.
	all404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer all404.Close()

	resB := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:               "site-404",
		Origin:           all404.URL,
		ProtocolMode:     checkinProtocolAuto,
		DetectedProtocol: checkinProtocolXingchi,
		Token:            "tok-404-1111",
	}, "", Settings{TimeoutSeconds: 5})
	if resB.Status != checkinStatusUnsupported || resB.DetectedProtocol != "" {
		t.Fatalf("all 404 result = %+v, want unsupported and cleared detected_protocol", resB)
	}
}

func TestCheckinHandles401TokenExpiredWithoutRetry(t *testing.T) {
	// Scenario A: GET returns 401 -> stops immediately (1 call even with RetryCount=3).
	var getCalls atomic.Int32
	get401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		getCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer get401.Close()

	resA := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-401-get",
		Origin:       get401.URL,
		ProtocolMode: checkinProtocolAuto,
		Token:        "tok-expired-1111",
	}, "", Settings{TimeoutSeconds: 5, RetryCount: 3})
	if resA.Status != checkinStatusTokenExpired || getCalls.Load() != 1 {
		t.Fatalf("GET 401 = %+v, calls=%d; want token_expired and 1 call", resA, getCalls.Load())
	}

	// Scenario B: GET succeeds unsigned, POST returns 401 -> 1 POST call, token_expired.
	var postCalls atomic.Int32
	post401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/checkin" {
			_, _ = w.Write([]byte(`{"checked_in":false}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/user/checkin" {
			postCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.NotFound(w, r)
	}))
	defer post401.Close()

	resB := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:               "site-401-post",
		Origin:           post401.URL,
		ProtocolMode:     checkinProtocolAuto,
		DetectedProtocol: checkinProtocolXingchi,
		Token:            "tok-expired-2222",
	}, "", Settings{TimeoutSeconds: 5, RetryCount: 3})
	if resB.Status != checkinStatusTokenExpired || postCalls.Load() != 1 {
		t.Fatalf("POST 401 = %+v, postCalls=%d; want token_expired and 1 call", resB, postCalls.Load())
	}
}

func TestCheckinIdempotencyAlreadyCheckedInAnd409(t *testing.T) {
	t.Run("explicit false still claims", func(t *testing.T) {
		var posts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				io.WriteString(w, `{"data":{"already_checked_in":false}}`)
				return
			}
			posts.Add(1)
			io.WriteString(w, `{"success":true}`)
		}))
		defer srv.Close()
		res := (sub2APICheckinExecutor{}).Execute(t.Context(), CheckinSiteSecret{Origin: srv.URL, Token: "test", ProtocolMode: "chat"}, "", Settings{TimeoutSeconds: 2})
		if res.Status != checkinStatusSuccess || posts.Load() != 1 {
			t.Fatalf("status=%s posts=%d", res.Status, posts.Load())
		}
	})
	t.Run("GET already checked in skips POST", func(t *testing.T) {
		for _, payload := range []string{
			`{"data":{"already_checked_in":true}}`,
			`{"data":{"checked_in":true,"reward":2.5,"unit":"USD"}}`,
			`{"is_checked_in":true}`,
			`{"code":"CHECKIN_ALREADY_CLAIMED","message":"already claimed"}`,
		} {
			var postCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					postCalls.Add(1)
				}
				if r.URL.Path == "/api/v1/user/checkin" && r.Method == http.MethodGet {
					_, _ = w.Write([]byte(payload))
					return
				}
				http.NotFound(w, r)
			}))
			res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
				ID:           "site-idem-get",
				Origin:       srv.URL,
				ProtocolMode: checkinProtocolAuto,
				Token:        "tok-idem-1111",
			}, "", Settings{TimeoutSeconds: 5})
			srv.Close()
			if res.Status != checkinStatusAlreadyCheckedIn || postCalls.Load() != 0 {
				t.Fatalf("payload=%s => res=%+v, postCalls=%d", payload, res, postCalls.Load())
			}
		}
	})

	t.Run("POST 409 or already claimed treated as already_checked_in", func(t *testing.T) {
		for _, postCase := range []struct {
			code int
			body string
		}{
			{code: http.StatusConflict, body: `{"message":"already checked in"}`},
			{code: http.StatusBadRequest, body: `{"code":"CHECKIN_ALREADY_CLAIMED","message":"already claimed"}`},
			{code: http.StatusOK, body: `{"success":false,"message":"今日已签到"}`},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/checkin/status" && r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"checked_in":false}`))
					return
				}
				if r.URL.Path == "/api/checkin" && r.Method == http.MethodPost {
					w.WriteHeader(postCase.code)
					_, _ = w.Write([]byte(postCase.body))
					return
				}
				http.NotFound(w, r)
			}))
			res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
				ID:           "site-idem-post",
				Origin:       srv.URL,
				ProtocolMode: checkinProtocolChat,
				Token:        "tok-idem-2222",
			}, "", Settings{TimeoutSeconds: 5})
			srv.Close()
			if res.Status != checkinStatusAlreadyCheckedIn {
				t.Fatalf("postCase=%+v => res=%+v, want already_checked_in", postCase, res)
			}
		}
	})
}

func TestCheckinManualProtocolModeAndOversizedOrCanceledHandling(t *testing.T) {
	// Manual qingxiang does not fall back to chat even if chat exists.
	var seenPaths []string
	manualSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		if r.URL.Path == "/api/checkin/status" {
			_, _ = w.Write([]byte(`{"checked_in":false}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer manualSrv.Close()

	manualRes := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-manual",
		Origin:       manualSrv.URL,
		ProtocolMode: checkinProtocolQingxiang,
		Token:        "tok-manual-1111",
	}, "", Settings{TimeoutSeconds: 5})
	if manualRes.Status != checkinStatusUnsupported || len(seenPaths) != 1 || seenPaths[0] != "/api/v1/check-in/status" {
		t.Fatalf("manual qingxiang = %+v, seenPaths=%v", manualRes, seenPaths)
	}

	// Oversized response (> 1 MiB) fails safely.
	oversizedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/user/checkin" {
			_, _ = w.Write([]byte(`{"message":"` + strings.Repeat("a", maxUsageResponseBytes+10) + `"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer oversizedSrv.Close()

	oversizedRes := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-big",
		Origin:       oversizedSrv.URL,
		ProtocolMode: checkinProtocolXingchi,
		Token:        "tok-big-1111",
	}, "", Settings{TimeoutSeconds: 5})
	if oversizedRes.Status != checkinStatusFailed || !strings.Contains(oversizedRes.Error, "1 MiB") {
		t.Fatalf("oversized result = %+v", oversizedRes)
	}

	// Canceled context fails safely without exposing token.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelRes := (sub2APICheckinExecutor{}).Execute(cancelCtx, CheckinSiteSecret{
		ID:           "site-cancel",
		Origin:       manualSrv.URL,
		ProtocolMode: checkinProtocolXingchi,
		Token:        "tok-secret-cancel-9999",
	}, "", Settings{TimeoutSeconds: 5})
	if cancelRes.Status != checkinStatusFailed || strings.Contains(cancelRes.Error, "tok-secret-cancel-9999") {
		t.Fatalf("canceled result = %+v", cancelRes)
	}

	// Proxy routing passes through configured proxy server.
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		switch {
		case r.URL.Path == "/api/checkin/status" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"checked_in":false}`))
		case r.URL.Path == "/api/checkin" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"reward":1,"unit":"USD"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	proxyRes := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-proxy",
		Origin:       "http://upstream.invalid",
		ProtocolMode: checkinProtocolChat,
		Token:        "tok-proxy-1111",
	}, proxySrv.URL, Settings{TimeoutSeconds: 5})
	if proxyRes.Status != checkinStatusSuccess || proxyHits.Load() != 2 {
		t.Fatalf("proxy result = %+v, hits=%d", proxyRes, proxyHits.Load())
	}
}

func TestCheckinSanitizesEchoedTokenAndProxyCredentials(t *testing.T) {
	token := "eyJ-super-secret-checkin-token-7788"
	proxyPass := "proxy-secret-999"
	genericLeakURL := "http://leak-user:leak-pass@127.0.0.1:17890"

	// Scenario 1: 200 success through an authenticated proxy echoing token, Bearer token, proxy password, generic URL credentials, and oversized strings.
	var authProxyURL string
	echoSuccess := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/user/checkin" && r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"checked_in":false,"status":"ready ` + token + `"}`))
			return
		}
		if r.URL.Path == "/api/v1/user/checkin" && r.Method == http.MethodPost {
			longMsg := "ok Bearer " + token + " via " + authProxyURL + " and " + genericLeakURL + " streak=" + token + " " + strings.Repeat("x", 600)
			longUnit := "USD-" + token + "-" + proxyPass + "-" + strings.Repeat("u", 40)
			_, _ = w.Write([]byte(`{"reward":1.5,"unit":"` + longUnit + `","status":"ok ` + proxyPass + `","streak":"7 ` + token + `","message":"` + longMsg + `"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer echoSuccess.Close()
	authProxyURL = "http://proxy-user:" + proxyPass + "@" + strings.TrimPrefix(echoSuccess.URL, "http://")

	res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-sanitize",
		Origin:       "http://upstream.invalid",
		ProtocolMode: checkinProtocolXingchi,
		Token:        token,
	}, authProxyURL, Settings{TimeoutSeconds: 5})
	if res.Status != checkinStatusSuccess {
		t.Fatalf("echoSuccess result = %+v", res)
	}
	for _, field := range []string{res.Unit, res.Message, res.Error} {
		if strings.Contains(field, token) || strings.Contains(field, proxyPass) || strings.Contains(field, "leak-pass") {
			t.Fatalf("leaked credential in result field %q", field)
		}
	}
	if utf8.RuneCountInString(res.Unit) > maxCheckinUnitLength {
		t.Fatalf("unit rune length = %d > %d", utf8.RuneCountInString(res.Unit), maxCheckinUnitLength)
	}
	if utf8.RuneCountInString(res.Message) > maxCheckinMessageLength {
		t.Fatalf("message rune length = %d > %d", utf8.RuneCountInString(res.Message), maxCheckinMessageLength)
	}
	if !isConcreteCheckinProtocol(res.DetectedProtocol) {
		t.Fatalf("detected_protocol = %q not in allowlist", res.DetectedProtocol)
	}

	// Scenario 2: real authenticated proxy + 500 error body echoing token & proxy credentials.
	var errProxyURL string
	echoErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/user/checkin" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"upstream failed for Bearer ` + token + ` and ` + errProxyURL + ` ` + strings.Repeat("e", 600) + `"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer echoErr.Close()
	errProxyURL = "http://proxy-user:" + proxyPass + "@" + strings.TrimPrefix(echoErr.URL, "http://")

	resErr := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
		ID:           "site-sanitize-err",
		Origin:       "http://upstream.invalid",
		ProtocolMode: checkinProtocolXingchi,
		Token:        token,
	}, errProxyURL, Settings{TimeoutSeconds: 5})
	if resErr.Status != checkinStatusFailed {
		t.Fatalf("echoErr result = %+v", resErr)
	}
	if strings.Contains(resErr.Error, token) || strings.Contains(resErr.Error, proxyPass) {
		t.Fatalf("leaked credential in error %q", resErr.Error)
	}
	if utf8.RuneCountInString(resErr.Error) > maxCheckinMessageLength {
		t.Fatalf("error rune length = %d > %d", utf8.RuneCountInString(resErr.Error), maxCheckinMessageLength)
	}

	// Direct proxy credential redaction with exact proxyURL configured.
	sanitized := sanitizeCheckinText("proxy "+errProxyURL+" user=proxy-user pass="+proxyPass+" tok="+token+" "+strings.Repeat("z", 600), token, errProxyURL, maxCheckinMessageLength)
	if strings.Contains(sanitized, token) || strings.Contains(sanitized, proxyPass) {
		t.Fatalf("sanitizeCheckinText leaked secret: %q", sanitized)
	}
	if utf8.RuneCountInString(sanitized) > maxCheckinMessageLength {
		t.Fatalf("sanitized rune len = %d > %d", utf8.RuneCountInString(sanitized), maxCheckinMessageLength)
	}

	_ = time.Second
}
