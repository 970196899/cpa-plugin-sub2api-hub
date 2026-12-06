package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func credentialCheckinFixture(t *testing.T, site CheckinSiteSecret) (sub2APICheckinExecutor, CheckinSiteSecret, *store) {
	t.Helper()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.close() })
	if _, err := s.replaceProviders(t.Context(), []ProviderInput{{SourceType: "codex-api-key", SourceRef: "credential-fixture", Name: "Fixture", BaseURL: site.Origin, APIKey: "fixture-key"}}); err != nil {
		t.Fatal(err)
	}
	sites, err := s.checkinSiteViews(t.Context())
	if err != nil || len(sites) != 1 {
		t.Fatalf("sites=%d err=%v", len(sites), err)
	}
	site.ID = sites[0].ID
	if _, err := s.updateCheckinSite(t.Context(), CheckinSiteUpdate{SiteID: site.ID, Token: &site.Token, RefreshToken: &site.RefreshToken}); err != nil {
		t.Fatal(err)
	}
	return sub2APICheckinExecutor{credentials: newWebCredentialCoordinator(s)}, site, s
}

// OpenMinds 的识别字段、优先级或金额类型变化，应在真实 HTTP 流程中失败。
func TestCheckinOpenMindsDetection(t *testing.T) {
	for _, tc := range []struct {
		name, mode, remembered, statusBody string
		statusCode                         int
		legacy                             bool
	}{
		{"auto last", "auto", "", `{"enabled":true}`, 200, false},
		{"manual", "openminds", "", `{"enabled":true}`, 200, false},
		{"remembered", "auto", "openminds", `{"enabled":true}`, 200, false},
		{"forget 404", "auto", "openminds", `{}`, 404, true},
		{"forget HTML", "auto", "openminds", `<html>fallback</html>`, 200, true},
		{"forget reward", "auto", "openminds", `{"claimed_amount":1}`, 200, true},
		{"forget numeric string", "auto", "openminds", `{"available":"0.001"}`, 200, true},
		{"forget boolean string", "auto", "openminds", `{"enabled":"true"}`, 200, true},
		{"forget overflow", "auto", "openminds", `{"available":1e309}`, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				if r.URL.Path == "/claim/api/status" {
					w.WriteHeader(tc.statusCode)
					fmt.Fprint(w, tc.statusBody)
					return
				}
				if r.URL.Path == "/claim/api/daily" {
					fmt.Fprint(w, `{"amount":1}`)
					return
				}
				if tc.legacy && r.URL.Path == "/api/v1/user/checkin" {
					fmt.Fprint(w, `{"code":0,"data":{"checked_in":true}}`)
					return
				}
				http.NotFound(w, r)
			}))
			defer s.Close()
			res := (sub2APICheckinExecutor{}).Execute(t.Context(), CheckinSiteSecret{Origin: s.URL, Token: "fixture", ProtocolMode: tc.mode, DetectedProtocol: tc.remembered}, "", Settings{TimeoutSeconds: 2})
			wantProtocol, wantStatus := "openminds", "success"
			if tc.legacy {
				wantProtocol, wantStatus = "xingchi", "already_checked_in"
			}
			if res.Status != wantStatus || res.DetectedProtocol != wantProtocol {
				t.Fatalf("result=%+v calls=%v", res, calls)
			}
			want := []string{"GET /claim/api/status", "POST /claim/api/daily"}
			if tc.legacy {
				want = []string{"GET /claim/api/status", "GET /api/v1/user/checkin"}
			} else if tc.name == "auto last" {
				want = append([]string{"GET /api/v1/user/checkin", "GET /api/v1/check-in/status", "GET /api/checkin/status", "GET /support/api/checkin"}, want...)
			}
			if fmt.Sprint(calls) != fmt.Sprint(want) {
				t.Fatalf("calls=%v want=%v", calls, want)
			}
		})
	}
	for _, body := range []string{`{}`, `{"available":"1"}`, `null`, `[]`, `{"enabled":true} {}`} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/claim/api/status" {
				fmt.Fprint(w, body)
			} else {
				http.NotFound(w, r)
			}
		}))
		res := (sub2APICheckinExecutor{}).Execute(t.Context(), CheckinSiteSecret{Origin: s.URL, Token: "fixture", ProtocolMode: "auto", DetectedProtocol: "openminds"}, "", Settings{TimeoutSeconds: 2})
		s.Close()
		if res.Status != "unsupported" || res.DetectedProtocol != "" {
			t.Fatalf("stale memory for %s: %+v", body, res)
		}
	}
}

func TestCheckinOpenMindsStatusAndClaim(t *testing.T) {
	for _, tc := range []struct {
		name, statusBody, postBody, want, message string
		getCode, postCode                         int
		post                                      bool
		reward                                    *float64
	}{
		{name: "paused wins", statusBody: `{"enabled":false,"claimed_today":true,"available":-1}`, want: "failed", message: "openminds_claim_paused"},
		{name: "claimed zero", statusBody: `{"claimed_today":true,"claimed_amount":0,"available":-1}`, want: "already_checked_in", reward: floatPointer(0)},
		{name: "claimed negative", statusBody: `{"data":{"claimed_today":true,"claimed_amount":-1}}`, want: "already_checked_in", reward: floatPointer(-1)},
		{name: "claimed string", statusBody: `{"claimed_today":true,"claimed_amount":"1"}`, want: "already_checked_in"},
		{name: "claimed overflow", statusBody: `{"claimed_today":true,"claimed_amount":1e309}`, want: "already_checked_in"},
		{name: "full negative", statusBody: `{"available":-1}`, want: "already_checked_in", message: "openminds_balance_full"},
		{name: "full threshold", statusBody: `{"available":0.009}`, want: "already_checked_in", message: "openminds_balance_full"},
		{name: "boundary", statusBody: `{"available":0.01}`, post: true, postBody: `{"amount":2.5}`, want: "success", reward: floatPointer(2.5)},
		{name: "boundary decimal", statusBody: `{"available":0.010}`, post: true, postBody: `{}`, want: "success"},
		{name: "partial overflow", statusBody: `{"enabled":true,"available":1e309}`, post: true, postBody: `{"amount":0}`, want: "success", reward: floatPointer(0)},
		{name: "post no reward alias", post: true, postBody: `{"reward":9}`, want: "success"},
		{name: "post string amount", post: true, postBody: `{"amount":"1"}`, want: "success"},
		{name: "post overflow amount", post: true, postBody: `{"amount":1e309}`, want: "success"},
		{name: "post unauthorized first", post: true, postCode: 401, postBody: `{"error":"already claimed"}`, want: "token_expired"},
		{name: "conflict HTML", post: true, postCode: 409, postBody: `<html>error</html>`, want: "already_checked_in"},
		{name: "conflict empty", post: true, postCode: 409, want: "already_checked_in"},
		{name: "conflict failure", post: true, postCode: 409, postBody: `{"success":false}`, want: "already_checked_in"},
		{name: "already error", post: true, postBody: `{"error":"already claimed"}`, want: "already_checked_in"},
		{name: "already text", post: true, postBody: `already claimed`, want: "already_checked_in"},
		{name: "already JSON string", post: true, postBody: `"already claimed"`, want: "already_checked_in"},
		{name: "already on 500", post: true, postCode: 500, postBody: `{"message":"already claimed"}`, want: "already_checked_in"},
		{name: "HTML not a claim", post: true, postBody: `<html>already claimed</html>`, want: "failed"},
		{name: "foreign nested claim", post: true, postBody: `{"unrelated":{"message":"already claimed"},"error":"denied"}`, want: "failed"},
		{name: "business false", post: true, postBody: `{"success":false}`, want: "failed"},
		{name: "ok false", post: true, postBody: `{"ok":false}`, want: "failed"},
		{name: "code failed", post: true, postBody: `{"code":123}`, want: "failed"},
		{name: "error string", post: true, postBody: `{"error":"denied"}`, want: "failed"},
		{name: "error array", post: true, postBody: `{"error":["denied"]}`, want: "failed"},
		{name: "error object", post: true, postBody: `{"error":{"reason":"denied"}}`, want: "failed"},
		{name: "error true", post: true, postBody: `{"error":true}`, want: "failed"},
		{name: "error number", post: true, postBody: `{"error":1}`, want: "failed"},
		{name: "empty error", post: true, postBody: `{"error":null}`, want: "success"},
		{name: "false error", post: true, postBody: `{"error":false}`, want: "success"},
		{name: "zero error", post: true, postBody: `{"error":0}`, want: "success"},
		{name: "empty collection error", post: true, postBody: `{"error":[]}`, want: "success"},
		{name: "nonobject", post: true, postBody: `[]`, want: "failed"},
		{name: "post 500", post: true, postCode: 500, postBody: `{}`, want: "failed"},
		{name: "manual 404", getCode: 404, want: "unsupported"},
		{name: "manual shape", statusBody: `{"available":"0.001"}`, want: "failed"},
		{name: "manual nonJSON", statusBody: `<html>fallback</html>`, want: "failed"},
		{name: "GET failure", getCode: 500, statusBody: `{"message":"upstream-private"}`, want: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer upstream-private" {
					t.Error("wrong web token")
				}
				if r.URL.Path == "/claim/api/status" {
					code := tc.getCode
					if code == 0 {
						code = 200
					}
					w.WriteHeader(code)
					body := tc.statusBody
					if body == "" {
						body = `{"enabled":true}`
					}
					fmt.Fprint(w, body)
					return
				}
				if r.URL.Path != "/claim/api/daily" {
					http.NotFound(w, r)
					return
				}
				posts++
				if r.Method != "POST" {
					t.Error("claim method")
				}
				code := tc.postCode
				if code == 0 {
					code = 200
				}
				w.WriteHeader(code)
				fmt.Fprint(w, tc.postBody)
			}))
			defer s.Close()
			res := (sub2APICheckinExecutor{}).Execute(t.Context(), CheckinSiteSecret{Origin: s.URL, Token: "upstream-private", ProtocolMode: "openminds"}, "", Settings{TimeoutSeconds: 2})
			if res.Status != tc.want || (posts == 1) != tc.post || posts > 1 {
				t.Fatalf("result=%+v posts=%d want=%s/%v", res, posts, tc.want, tc.post)
			}
			if tc.message != "" && res.Message != tc.message {
				t.Fatalf("message=%q want=%q", res.Message, tc.message)
			}
			if (res.Reward == nil) != (tc.reward == nil) || (res.Reward != nil && *res.Reward != *tc.reward) {
				t.Fatalf("reward=%v want=%v", res.Reward, tc.reward)
			}
			if res.Reward != nil && res.Unit != "USD" {
				t.Fatalf("unit=%q", res.Unit)
			}
			if strings.Contains(res.Message+res.Error, "upstream-private") {
				t.Fatal("credential leaked")
			}
		})
	}
}

func TestCheckinOpenMindsRefreshAndRedirect(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			var refresh, requests atomic.Int32
			var storage *store
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					refresh.Add(1)
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"new","refresh_token":"rotated"}}`)
					return
				}
				requests.Add(1)
				if r.Method == method && r.Header.Get("Authorization") == "Bearer old" {
					w.WriteHeader(401)
					return
				}
				if r.Header.Get("Authorization") == "Bearer new" {
					saved, _, err := storage.webCredentialsByOrigin(r.Context(), "http://"+r.Host)
					if err != nil || saved.token != "new" || saved.refreshToken != "rotated" {
						t.Error("retry before persistence")
					}
				}
				if r.Method == "GET" {
					fmt.Fprint(w, `{"enabled":true}`)
				} else {
					fmt.Fprint(w, `{"amount":0}`)
				}
			}))
			defer s.Close()
			exec, site, storeFixture := credentialCheckinFixture(t, CheckinSiteSecret{Origin: s.URL, Token: "old", RefreshToken: "refresh", ProtocolMode: "openminds"})
			storage = storeFixture
			res := exec.Execute(t.Context(), site, "", Settings{TimeoutSeconds: 2})
			if res.Status != "success" || refresh.Load() != 1 || requests.Load() != 3 {
				t.Fatalf("res=%+v refresh=%d requests=%d", res, refresh.Load(), requests.Load())
			}
		})
	}
	t.Run("cross origin", func(t *testing.T) {
		var calls atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); fmt.Fprint(w, `{"enabled":true}`) }))
		defer target.Close()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL+r.URL.Path, 307) }))
		defer s.Close()
		res := (sub2APICheckinExecutor{}).Execute(t.Context(), CheckinSiteSecret{Origin: s.URL, Token: "private", ProtocolMode: "openminds"}, "", Settings{TimeoutSeconds: 2})
		if calls.Load() != 0 || res.Status != "failed" {
			t.Fatalf("cross-origin calls=%d res=%+v", calls.Load(), res)
		}
	})
	for _, code := range []int{401, 409} {
		t.Run(fmt.Sprint("truncated", code), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprint(w, `{"enabled":true}`)
					return
				}
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(code)
				fmt.Fprint(w, "x")
			}))
			defer s.Close()
			res := (sub2APICheckinExecutor{}).Execute(t.Context(), CheckinSiteSecret{Origin: s.URL, Token: "private", ProtocolMode: "openminds"}, "", Settings{TimeoutSeconds: 2})
			want := "already_checked_in"
			if code == 401 {
				want = "token_expired"
			}
			if res.Status != want {
				t.Fatalf("res=%+v", res)
			}
		})
	}
}

// 删除刷新或先重试后落盘，均应使这些真实 HTTP 流程断言失败。
func TestCheckinRefreshFlow(t *testing.T) {
	for _, tc := range []struct {
		name              string
		initial           string
		unauthorized      string
		rotate            bool
		retryUnauthorized bool
	}{
		{"refresh-only", "", "", true, false}, {"get401", "old-access", "GET", true, false},
		{"post401", "old-access", "POST", true, false}, {"preserve-refresh", "", "", false, false},
		{"second401", "old-access", "GET", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refreshCalls, getCalls, postCalls atomic.Int32
			var storage *store
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					refreshCalls.Add(1)
					body, _ := io.ReadAll(r.Body)
					if r.Method != "POST" || string(body) != `{"refresh_token":"old-refresh"}` || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("invalid refresh request: %s %s", r.Method, body)
					}
					if tc.rotate {
						fmt.Fprint(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh"}}`)
					} else {
						fmt.Fprint(w, `{"code":0,"data":{"access_token":"new-access"}}`)
					}
					return
				}
				if r.URL.Path != "/api/v1/user/checkin" {
					t.Error("unexpected protocol probe")
					http.NotFound(w, r)
					return
				}
				if r.Method == "GET" {
					getCalls.Add(1)
				} else {
					postCalls.Add(1)
				}
				if r.Header.Get("Authorization") == "Bearer new-access" {
					saved, _, err := storage.webCredentialsByOrigin(r.Context(), "http://"+r.Host)
					wantRefresh := "old-refresh"
					if tc.rotate {
						wantRefresh = "new-refresh"
					}
					if err != nil || saved.token != "new-access" || saved.refreshToken != wantRefresh {
						t.Error("retry occurred before durable save")
					}
					if tc.retryUnauthorized {
						w.WriteHeader(401)
						return
					}
				} else if r.Header.Get("Authorization") != "Bearer old-access" {
					t.Error("unexpected bearer")
				}
				if r.Header.Get("Authorization") == "Bearer old-access" && r.Method == tc.unauthorized {
					w.WriteHeader(401)
					return
				}
				if r.Method == "GET" {
					fmt.Fprint(w, `{"code":0,"data":{"checked_in":false}}`)
				} else {
					fmt.Fprint(w, `{"code":0,"message":"ok","data":{"reward":1}}`)
				}
			}))
			defer server.Close()
			exec, site, storeFixture := credentialCheckinFixture(t, CheckinSiteSecret{Origin: server.URL, Token: tc.initial, RefreshToken: "old-refresh", ProtocolMode: "auto"})
			storage = storeFixture
			if _, err := storage.db.Exec(`CREATE TABLE rotation_audit(n INTEGER); INSERT INTO rotation_audit VALUES(0); CREATE TRIGGER audit_rotation AFTER UPDATE OF token_cipher ON checkin_sites BEGIN UPDATE rotation_audit SET n=n+1; END;`); err != nil {
				t.Fatal(err)
			}
			res := exec.Execute(context.Background(), site, "", Settings{TimeoutSeconds: 3, RetryCount: 3})
			var persistCalls int
			if err := storage.db.QueryRow(`SELECT n FROM rotation_audit`).Scan(&persistCalls); err != nil {
				t.Fatal(err)
			}
			want := "success"
			if tc.retryUnauthorized {
				want = "token_expired"
			}
			if res.Status != want || refreshCalls.Load() != 1 || persistCalls != 1 {
				t.Fatalf("result=%+v refresh=%d persist=%d", res, refreshCalls.Load(), persistCalls)
			}
			if tc.unauthorized == "POST" && (getCalls.Load() != 1 || postCalls.Load() != 2) {
				t.Fatal("POST retry restarted protocol detection")
			}
		})
	}
	t.Run("remembered fallback", func(t *testing.T) {
		var paths []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			if r.URL.Path == "/api/v1/auth/refresh" {
				fmt.Fprint(w, `{"code":0,"data":{"access_token":"new"}}`)
				return
			}
			if r.URL.Path == "/api/checkin/status" {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("Authorization") == "Bearer old" {
				w.WriteHeader(401)
				return
			}
			if r.Method == "GET" {
				fmt.Fprint(w, `{"code":0,"data":{"checked_in":false}}`)
			} else {
				fmt.Fprint(w, `{"code":0}`)
			}
		}))
		defer server.Close()
		exec, site, _ := credentialCheckinFixture(t, CheckinSiteSecret{Origin: server.URL, Token: "old", RefreshToken: "refresh", ProtocolMode: "auto", DetectedProtocol: "chat"})
		res := exec.Execute(context.Background(), site, "", Settings{TimeoutSeconds: 3})
		want := "GET /api/checkin/status,GET /api/v1/user/checkin,POST /api/v1/auth/refresh,GET /api/v1/user/checkin,POST /api/v1/user/checkin"
		if res.Status != "success" || strings.Join(paths, ",") != want {
			t.Fatalf("result=%+v paths=%v", res, paths)
		}
	})
	t.Run("non401 never refreshes", func(t *testing.T) {
		for _, status := range []int{200, 403, 404, 409} {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					calls.Add(1)
				}
				w.WriteHeader(status)
				fmt.Fprint(w, `{"code":1,"message":"business failure"}`)
			}))
			exec, site, _ := credentialCheckinFixture(t, CheckinSiteSecret{Origin: s.URL, Token: "a", RefreshToken: "r", ProtocolMode: "xingchi"})
			exec.Execute(context.Background(), site, "", Settings{TimeoutSeconds: 3})
			s.Close()
			if calls.Load() != 0 {
				t.Fatal("non401 triggered refresh")
			}
		}
	})
}

func TestCheckinRefreshFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		expired bool
	}{
		{"400", 400, "not JSON", true}, {"401", 401, "invalid refresh", true},
		{"403", 403, "", false}, {"404", 404, "", false}, {"429", 429, "", false}, {"500", 500, "", false}, {"503", 503, "", false},
		{"html", 200, "<html>fallback</html>", false}, {"missing-code", 200, `{"data":{"access_token":"a"}}`, false},
		{"missing-data", 200, `{"code":0}`, false}, {"business", 200, `{"code":1,"data":{"access_token":"a"}}`, false},
		{"empty-access", 200, `{"code":0,"data":{"access_token":" "}}`, false}, {"wrong-access", 200, `{"code":0,"data":{"access_token":12}}`, false},
		{"wrong-refresh", 200, `{"code":0,"data":{"access_token":"a","refresh_token":12}}`, false},
		{"wrong-code", 200, `{"code":"0","data":{"access_token":"a"}}`, false}, {"large", 200, strings.Repeat("x", maxUsageResponseBytes+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
				if tc.expired {
					fmt.Fprint(w, " Bearer upstream-private original-refresh http://fixture-user:fixture-password@fixture.example/")
				}
			}))
			defer s.Close()
			exec, site, storage := credentialCheckinFixture(t, CheckinSiteSecret{Origin: s.URL, RefreshToken: "original-refresh"})
			before, _, err := storage.webCredentialsByOrigin(t.Context(), s.URL)
			if err != nil {
				t.Fatal(err)
			}
			res := exec.Execute(context.Background(), site, "", Settings{TimeoutSeconds: 3})
			after, _, err := storage.webCredentialsByOrigin(t.Context(), s.URL)
			if err != nil || !sameWebCredentials(before, after) {
				t.Fatal("invalid response persisted")
			}
			const rejected = "checkin_refresh_token_rejected"
			if (res.Error == rejected) != tc.expired {
				t.Errorf("error = %q; want rejection code only for refresh HTTP 400/401", res.Error)
			}
			for _, secret := range []string{"upstream-private", "original-refresh", "fixture-user", "fixture-password"} {
				if strings.Contains(res.Error+res.Message, secret) {
					t.Fatal("upstream credentials leaked")
				}
			}
			want := "failed"
			if tc.expired {
				want = "token_expired"
			}
			if res.Status != want || count.Load() != 1 {
				t.Fatalf("res=%+v calls=%d", res, count.Load())
			}
		})
	}
	for _, headers := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout-body-%v", headers), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// 读完 POST 请求体后，服务端才启动连接断开探测。
				_, _ = io.Copy(io.Discard, r.Body)
				if headers {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
					t.Error("request cancellation did not release handler")
				}
			}))
			defer s.Close()
			client := s.Client()
			client.Timeout = 25 * time.Millisecond
			_, _, expired, err := refreshCheckinTokens(context.Background(), client, s.URL, "r")
			if expired || err == nil || !strings.Contains(safeCheckinError(context.Background(), err), "timed out") {
				t.Fatalf("timeout classification: expired=%v err=%v", expired, err)
			}
		})
	}
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		if cancelled {
			cancel()
		}
		if !cancelled {
			var c context.CancelFunc
			ctx, c = context.WithDeadline(ctx, time.Now().Add(-time.Second))
			defer c()
		}
		defer cancel()
		_, _, expired, err := refreshCheckinTokens(ctx, &http.Client{}, "http://127.0.0.1:1", "r")
		if expired || err == nil {
			t.Fatal("cancellation misclassified")
		}
		text := safeCheckinError(ctx, err)
		if !strings.Contains(text, "canceled") && !strings.Contains(text, "timed out") {
			t.Fatal(text)
		}
	}
}

func TestCheckinRefreshRedactionAndRedirect(t *testing.T) {
	for _, code := range []int{307, 308} {
		var calls atomic.Int32
		destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, code) }))
		_, _, expired, err := refreshCheckinTokens(context.Background(), s.Client(), s.URL, "private-refresh")
		s.Close()
		destination.Close()
		if calls.Load() != 0 || err == nil || expired {
			t.Fatal("refresh followed redirect")
		}
	}
	secrets := []string{"old-access+/secret", "old-refresh+/secret", "new-access+/secret", strings.Repeat("long-refresh-secret-", 80)}
	for _, field := range []string{"message", "unit", "streak", "error"} {
		t.Run(field, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"access_token": secrets[2], "refresh_token": secrets[3]}})
					return
				}
				if r.Header.Get("Authorization") == "Bearer "+secrets[0] {
					w.WriteHeader(401)
					return
				}
				if r.Method == "GET" {
					fmt.Fprint(w, `{"code":0,"data":{"checked_in":false}}`)
					return
				}
				parts := append([]string{}, secrets...)
				for _, v := range secrets {
					parts = append(parts, url.QueryEscape(v))
				}
				parts = append(parts, "proxy-password")
				if field == "error" {
					w.WriteHeader(500)
				}
				json.NewEncoder(w).Encode(map[string]any{"code": 0, field: strings.Join(parts, " ")})
			}))
			defer s.Close()
			exec, site, _ := credentialCheckinFixture(t, CheckinSiteSecret{Origin: s.URL, Token: secrets[0], RefreshToken: secrets[1]})
			res := exec.Execute(context.Background(), site, "", Settings{TimeoutSeconds: 3, GlobalProxy: "http://user:proxy-password@proxy.test"})
			all := res.Message + res.Unit + res.Error
			for _, secret := range append(append([]string{}, secrets...), "proxy-password") {
				if strings.Contains(all, secret) || strings.Contains(all, url.QueryEscape(secret)) {
					t.Fatal("credential leaked")
				}
			}
			if strings.Contains(all, "long-refresh-secret-") {
				t.Fatal("credential truncated before redaction")
			}
		})
	}
}

func TestCheckinRefreshPersistenceFailure(t *testing.T) {
	for _, mode := range []string{"missing", "failed", "cancel-after-refresh"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var refreshCalls, checkinCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/refresh" {
					refreshCalls.Add(1)
					fmt.Fprint(w, `{"code":0,"data":{"access_token":"new"}}`)
				} else {
					checkinCalls.Add(1)
				}
			}))
			defer server.Close()
			exec, site, storage := credentialCheckinFixture(t, CheckinSiteSecret{Origin: server.URL, RefreshToken: "refresh"})
			if mode == "missing" {
				exec.credentials = nil
			}
			if mode == "failed" {
				if _, err := storage.db.Exec(`CREATE TRIGGER reject_rotation BEFORE UPDATE OF token_cipher ON checkin_sites BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "cancel-after-refresh" {
				before, _, err := storage.webCredentialsByOrigin(t.Context(), server.URL)
				if err != nil {
					t.Fatal(err)
				}
				client := server.Client()
				transport := client.Transport
				client.Transport = credentialTestTransport(func(req *http.Request) (*http.Response, error) {
					response, err := transport.RoundTrip(req)
					if err == nil {
						response.Body = &credentialCancelBody{ReadCloser: response.Body, cancel: cancel}
					}
					return response, err
				})
				saved, err := exec.credentials.refresh(ctx, client, before, webRefreshCheckin)
				if err != nil || saved.token != "new" || saved.refreshToken != "refresh" || ctx.Err() == nil {
					t.Fatalf("cancelled persistence: saved token=%v err=%v", saved.token == "new", err)
				}
				if refreshCalls.Load() != 1 || checkinCalls.Load() != 0 {
					t.Fatal("unexpected cancellation flow")
				}
				return
			}
			res := exec.Execute(ctx, site, "", Settings{TimeoutSeconds: 3})
			want := int32(1)
			if mode == "missing" {
				want = 0
			}
			if res.Status != "failed" || refreshCalls.Load() != want || checkinCalls.Load() != 0 {
				t.Fatalf("res=%+v refresh=%d checkin=%d", res, refreshCalls.Load(), checkinCalls.Load())
			}
		})
	}
}

type credentialTestTransport func(*http.Request) (*http.Response, error)

func (f credentialTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type credentialCancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *credentialCancelBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.cancel()
	}
	return n, err
}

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

func TestCheckinZZAutoDetectionRejectsUnknownJSONAndAcceptsValidState(t *testing.T) {
	t.Run("auto probes zz after three existing protocols and remembers it", func(t *testing.T) {
		var probePaths []string
		var postCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				probePaths = append(probePaths, r.URL.Path)
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"today":true,"enabled":true,"full":false}`))
				return
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodPost {
				postCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		site := CheckinSiteSecret{
			ID:           "site-zz-auto",
			Origin:       srv.URL,
			Enabled:      true,
			ProtocolMode: checkinProtocolAuto,
			Token:        "tok-zz-auto-1234",
		}
		res := (sub2APICheckinExecutor{}).Execute(context.Background(), site, "", Settings{TimeoutSeconds: 5})
		if res.Status != checkinStatusAlreadyCheckedIn || res.Protocol != checkinProtocolZZ || res.DetectedProtocol != checkinProtocolZZ {
			t.Fatalf("auto zz 1st = %+v, want already_checked_in + zz", res)
		}
		if postCalls.Load() != 0 {
			t.Fatalf("postCalls = %d, want 0", postCalls.Load())
		}
		wantOrder := []string{"/api/v1/user/checkin", "/api/v1/check-in/status", "/api/checkin/status", "/support/api/checkin"}
		if strings.Join(probePaths, ",") != strings.Join(wantOrder, ",") {
			t.Fatalf("probePaths = %v, want %v", probePaths, wantOrder)
		}

		// Remembered zz protocol hits /support/api/checkin directly.
		probePaths = nil
		site.DetectedProtocol = res.DetectedProtocol
		res2 := (sub2APICheckinExecutor{}).Execute(context.Background(), site, "", Settings{TimeoutSeconds: 5})
		if res2.Status != checkinStatusAlreadyCheckedIn || res2.Protocol != checkinProtocolZZ || res2.DetectedProtocol != checkinProtocolZZ {
			t.Fatalf("auto zz 2nd = %+v", res2)
		}
		if len(probePaths) != 1 || probePaths[0] != "/support/api/checkin" {
			t.Fatalf("remembered zz probePaths = %v, want [/support/api/checkin]", probePaths)
		}
	})

	rejectCases := []struct {
		name        string
		statusCode  int
		contentType string
		body        string
	}{
		{name: "404", statusCode: http.StatusNotFound, contentType: "application/json", body: `{"detail":"not found"}`},
		{name: "html", statusCode: http.StatusOK, contentType: "text/html", body: `<!doctype html><html><body>SPA</body></html>`},
		{name: "empty object", statusCode: http.StatusOK, contentType: "application/json", body: `{}`},
		{name: "unknown already message", statusCode: http.StatusOK, contentType: "application/json", body: `{"message":"already claimed"}`},
		{name: "string bool top level", statusCode: http.StatusOK, contentType: "application/json", body: `{"today":"true"}`},
		{name: "string bool nested", statusCode: http.StatusOK, contentType: "application/json", body: `{"data":{"today":"true"}}`},
	}

	for _, tc := range rejectCases {
		t.Run("auto rejects "+tc.name, func(t *testing.T) {
			var postCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					postCalls.Add(1)
				}
				if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", tc.contentType)
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
				ID:               "site-zz-reject",
				Origin:           srv.URL,
				ProtocolMode:     checkinProtocolAuto,
				DetectedProtocol: checkinProtocolZZ,
				Token:            "tok-zz-reject-1234",
			}, "", Settings{TimeoutSeconds: 5})
			if res.Status != checkinStatusUnsupported || res.Protocol != "" || res.DetectedProtocol != "" {
				t.Fatalf("auto reject %s = %+v, want unsupported and empty protocol", tc.name, res)
			}
			if postCalls.Load() != 0 {
				t.Fatalf("auto reject %s postCalls = %d, want 0", tc.name, postCalls.Load())
			}
		})
	}

	t.Run("manual zz rejects unknown json without POST or already_checked_in", func(t *testing.T) {
		var postCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postCalls.Add(1)
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"message":"already claimed"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
			ID:               "site-zz-manual-bad",
			Origin:           srv.URL,
			ProtocolMode:     checkinProtocolZZ,
			DetectedProtocol: checkinProtocolZZ,
			Token:            "tok-zz-manual-1234",
		}, "", Settings{TimeoutSeconds: 5})
		if res.Status != checkinStatusFailed || res.Protocol != checkinProtocolZZ || res.DetectedProtocol != "" {
			t.Fatalf("manual zz unknown json = %+v, want failed + protocol=zz + empty detected", res)
		}
		if res.Message != "" || res.Error == "" {
			t.Fatalf("manual zz unknown json message/error = %q / %q, want empty message and non-empty error", res.Message, res.Error)
		}
		if postCalls.Load() != 0 {
			t.Fatalf("manual zz unknown json postCalls = %d, want 0", postCalls.Load())
		}
	})
}

func TestCheckinZZStatusPriorityAndNestedData(t *testing.T) {
	cases := []struct {
		name        string
		getBody     string
		wantStatus  string
		wantMessage string
		wantError   string
		wantPosts   int32
	}{
		{
			name:       "today true top level",
			getBody:    `{"today":true}`,
			wantStatus: checkinStatusAlreadyCheckedIn,
			wantPosts:  0,
		},
		{
			name:       "today true nested in data",
			getBody:    `{"data":{"today":true}}`,
			wantStatus: checkinStatusAlreadyCheckedIn,
			wantPosts:  0,
		},
		{
			name:       "today true beats enabled false and full true",
			getBody:    `{"today":true,"enabled":false,"full":true}`,
			wantStatus: checkinStatusAlreadyCheckedIn,
			wantPosts:  0,
		},
		{
			name:       "today true ignores null enabled",
			getBody:    `{"today":true,"enabled":null,"full":true}`,
			wantStatus: checkinStatusAlreadyCheckedIn,
			wantPosts:  0,
		},
		{
			name:        "enabled false beats full true and already message",
			getBody:     `{"today":false,"enabled":false,"full":true,"message":"already checked in"}`,
			wantStatus:  checkinStatusFailed,
			wantMessage: "zz_checkin_paused",
			wantError:   "",
			wantPosts:   0,
		},
		{
			name:        "enabled false alone",
			getBody:     `{"enabled":false}`,
			wantStatus:  checkinStatusFailed,
			wantMessage: "zz_checkin_paused",
			wantError:   "",
			wantPosts:   0,
		},
		{
			name:        "full true when enabled true",
			getBody:     `{"today":false,"enabled":true,"full":true}`,
			wantStatus:  checkinStatusFailed,
			wantMessage: "zz_quota_full",
			wantError:   "",
			wantPosts:   0,
		},
		{
			name:        "full true alone",
			getBody:     `{"full":true}`,
			wantStatus:  checkinStatusFailed,
			wantMessage: "zz_quota_full",
			wantError:   "",
			wantPosts:   0,
		},
		{
			name:       "today false proceeds to POST",
			getBody:    `{"today":false}`,
			wantStatus: checkinStatusSuccess,
			wantPosts:  1,
		},
		{
			name:       "today false ignores old protocol signed field",
			getBody:    `{"today":false,"signed":true}`,
			wantStatus: checkinStatusSuccess,
			wantPosts:  1,
		},
		{
			name:       "today false ignores old protocol status checked field",
			getBody:    `{"today":false,"status":"checked"}`,
			wantStatus: checkinStatusSuccess,
			wantPosts:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var postCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.getBody))
					return
				}
				if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodPost {
					postCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"result":"claimed","reward":0.5}`))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
				ID:           "site-zz-prio",
				Origin:       srv.URL,
				ProtocolMode: checkinProtocolAuto,
				Token:        "tok-zz-prio-1234",
			}, "", Settings{TimeoutSeconds: 5})
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q (res=%+v)", res.Status, tc.wantStatus, res)
			}
			if res.Protocol != checkinProtocolZZ || res.DetectedProtocol != checkinProtocolZZ {
				t.Fatalf("protocol/detected = %q/%q, want zz/zz", res.Protocol, res.DetectedProtocol)
			}
			if postCalls.Load() != tc.wantPosts {
				t.Fatalf("postCalls = %d, want %d", postCalls.Load(), tc.wantPosts)
			}
			if tc.wantMessage != "" && res.Message != tc.wantMessage {
				t.Fatalf("message = %q, want %q", res.Message, tc.wantMessage)
			}
			if tc.wantStatus == checkinStatusFailed && res.Error != tc.wantError {
				t.Fatalf("error = %q, want %q", res.Error, tc.wantError)
			}
		})
	}
}

func TestCheckinZZGetErrors(t *testing.T) {
	t.Run("GET 409 persists zz protocol and already_checked_in without POST", func(t *testing.T) {
		var postCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postCalls.Add(1)
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"detail":"already claimed"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
			ID:           "site-zz-409",
			Origin:       srv.URL,
			ProtocolMode: checkinProtocolAuto,
			Token:        "tok-zz-409-1234",
		}, "", Settings{TimeoutSeconds: 5})
		if res.Status != checkinStatusAlreadyCheckedIn || res.Protocol != checkinProtocolZZ || res.DetectedProtocol != checkinProtocolZZ {
			t.Fatalf("GET 409 = %+v, want already_checked_in + zz/zz", res)
		}
		if postCalls.Load() != 0 {
			t.Fatalf("GET 409 postCalls = %d, want 0", postCalls.Load())
		}
	})

	for _, statusCode := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			token := "tok-zz-secret-err-9876"
			var postCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					postCalls.Add(1)
				}
				if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(statusCode)
					_, _ = w.Write([]byte(`{"detail":"bad token ` + token + `"}`))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
				ID:           "site-zz-err",
				Origin:       srv.URL,
				ProtocolMode: checkinProtocolAuto,
				Token:        token,
			}, "", Settings{TimeoutSeconds: 5})
			if res.Status != checkinStatusFailed || res.Protocol != checkinProtocolZZ {
				t.Fatalf("GET %d = %+v, want failed + protocol=zz", statusCode, res)
			}
			if res.Message != "" || !strings.Contains(res.Error, "bad token") || strings.Contains(res.Error, token) {
				t.Fatalf("GET %d message/error = %q / %q", statusCode, res.Message, res.Error)
			}
			if postCalls.Load() != 0 {
				t.Fatalf("GET %d postCalls = %d, want 0", statusCode, postCalls.Load())
			}
		})
	}

	t.Run("GET 401 returns token_expired without POST", func(t *testing.T) {
		var postCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postCalls.Add(1)
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"detail":"请先登录"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
			ID:           "site-zz-401",
			Origin:       srv.URL,
			ProtocolMode: checkinProtocolZZ,
			Token:        "tok-zz-401-1234",
		}, "", Settings{TimeoutSeconds: 5})
		if res.Status != checkinStatusTokenExpired || res.Protocol != checkinProtocolZZ || postCalls.Load() != 0 {
			t.Fatalf("GET 401 = %+v, postCalls=%d", res, postCalls.Load())
		}
	})
}

func TestCheckinOldProtocolsIgnoreZZFields(t *testing.T) {
	cases := []struct {
		name       string
		protocol   string
		statusPath string
		postPath   string
	}{
		{name: "xingchi", protocol: checkinProtocolXingchi, statusPath: "/api/v1/user/checkin", postPath: "/api/v1/user/checkin"},
		{name: "qingxiang", protocol: checkinProtocolQingxiang, statusPath: "/api/v1/check-in/status", postPath: "/api/v1/check-in"},
		{name: "chat", protocol: checkinProtocolChat, statusPath: "/api/checkin/status", postPath: "/api/checkin"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var postCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.statusPath && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"checked_in":false,"today":true,"enabled":false,"full":true}`))
					return
				}
				if r.URL.Path == tc.postPath && r.Method == http.MethodPost {
					postCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"success":true,"reward":1.0,"unit":"USD"}`))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
				ID:           "site-old-" + tc.name,
				Origin:       srv.URL,
				ProtocolMode: tc.protocol,
				Token:        "tok-old-1234",
			}, "", Settings{TimeoutSeconds: 5})
			if res.Status != checkinStatusSuccess || res.Protocol != tc.protocol || postCalls.Load() != 1 {
				t.Fatalf("old protocol %s = %+v, postCalls=%d, want success and 1 POST", tc.name, res, postCalls.Load())
			}
		})
	}
}

func TestCheckinZZPostResultAndHeaders(t *testing.T) {
	t.Run("explicit result semantics, normalization, nested data, and headers", func(t *testing.T) {
		cases := []struct {
			name        string
			postCode    int
			postBody    string
			wantStatus  string
			wantMessage string
			wantError   string
			wantReward  *float64
			wantUnit    string
		}{
			{
				name:       "claimed trimmed lowercase string reward defaults USD",
				postCode:   http.StatusOK,
				postBody:   `{"result":" claimed ","reward":"0.75"}`,
				wantStatus: checkinStatusSuccess,
				wantReward: floatPtr(0.75),
				wantUnit:   "USD",
			},
			{
				name:       "CLAIMED uppercase preserves explicit unit",
				postCode:   http.StatusOK,
				postBody:   `{"result":"CLAIMED","reward":1.25,"unit":"credits"}`,
				wantStatus: checkinStatusSuccess,
				wantReward: floatPtr(1.25),
				wantUnit:   "credits",
			},
			{
				name:       "claimed beats already message text",
				postCode:   http.StatusOK,
				postBody:   `{"result":"claimed","message":"already claimed","reward":0.75}`,
				wantStatus: checkinStatusSuccess,
				wantReward: floatPtr(0.75),
				wantUnit:   "USD",
			},
			{
				name:       "nested data claimed defaults USD",
				postCode:   http.StatusOK,
				postBody:   `{"data":{"result":"claimed","reward":0.5}}`,
				wantStatus: checkinStatusSuccess,
				wantReward: floatPtr(0.5),
				wantUnit:   "USD",
			},
			{
				name:       "already trimmed",
				postCode:   http.StatusOK,
				postBody:   `{"result":" already "}`,
				wantStatus: checkinStatusAlreadyCheckedIn,
			},
			{
				name:       "duplicate",
				postCode:   http.StatusOK,
				postBody:   `{"result":"duplicate"}`,
				wantStatus: checkinStatusAlreadyCheckedIn,
			},
			{
				name:        "inactive mixed case and spaces",
				postCode:    http.StatusOK,
				postBody:    `{"result":" Inactive "}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_inactive",
				wantError:   "",
			},
			{
				name:        "inactive beats already message",
				postCode:    http.StatusOK,
				postBody:    `{"result":"inactive","message":"already claimed"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_inactive",
				wantError:   "",
			},
			{
				name:        "nested inactive fails",
				postCode:    http.StatusOK,
				postBody:    `{"data":{"result":"inactive","reward":0.75}}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_inactive",
				wantError:   "",
			},
			{
				name:        "failed with reward still fails",
				postCode:    http.StatusOK,
				postBody:    `{"result":"failed","reward":0.75}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_result_failed",
				wantError:   "",
			},
			{
				name:        "failure fails",
				postCode:    http.StatusOK,
				postBody:    `{"result":"failure"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_result_failed",
				wantError:   "",
			},
			{
				name:        "error with reward still fails",
				postCode:    http.StatusOK,
				postBody:    `{"result":"error","reward":0.75}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_result_failed",
				wantError:   "",
			},
			{
				name:        "disabled maps to paused",
				postCode:    http.StatusOK,
				postBody:    `{"result":"disabled"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_checkin_paused",
				wantError:   "",
			},
			{
				name:        "paused maps to paused",
				postCode:    http.StatusOK,
				postBody:    `{"result":"paused"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_checkin_paused",
				wantError:   "",
			},
			{
				name:        "full maps to quota full",
				postCode:    http.StatusOK,
				postBody:    `{"result":"full"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_quota_full",
				wantError:   "",
			},
			{
				name:        "denied fails",
				postCode:    http.StatusOK,
				postBody:    `{"result":"denied"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_result_failed",
				wantError:   "",
			},
			{
				name:        "forbidden fails",
				postCode:    http.StatusOK,
				postBody:    `{"result":"forbidden"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_result_failed",
				wantError:   "",
			},
			{
				name:        "rejected fails",
				postCode:    http.StatusOK,
				postBody:    `{"result":"rejected"}`,
				wantStatus:  checkinStatusFailed,
				wantMessage: "zz_result_failed",
				wantError:   "",
			},
			{
				name:       "empty result falls back to already claimed",
				postCode:   http.StatusOK,
				postBody:   `{"result":"","message":"今日已签到"}`,
				wantStatus: checkinStatusAlreadyCheckedIn,
			},
			{
				name:       "ok result falls back to business failure",
				postCode:   http.StatusOK,
				postBody:   `{"result":"ok","success":false,"detail":"custom fail"}`,
				wantStatus: checkinStatusFailed,
				wantError:  "custom fail",
			},
			{
				name:       "success result extracts reward and defaults USD",
				postCode:   http.StatusOK,
				postBody:   `{"result":"success","reward":0.4}`,
				wantStatus: checkinStatusSuccess,
				wantReward: floatPtr(0.4),
				wantUnit:   "USD",
			},
			{
				name:       "missing result extracts reward and defaults USD",
				postCode:   http.StatusOK,
				postBody:   `{"reward":0.3}`,
				wantStatus: checkinStatusSuccess,
				wantReward: floatPtr(0.3),
				wantUnit:   "USD",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				token := "tok-zz-post-5678"
				var sawPost atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"today":false,"enabled":true,"full":false}`))
						return
					}
					if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodPost {
						sawPost.Store(true)
						if r.Header.Get("Authorization") != "Bearer "+token {
							t.Errorf("POST Authorization = %q", r.Header.Get("Authorization"))
						}
						if r.Header.Get("Accept") != "application/json" {
							t.Errorf("POST Accept = %q", r.Header.Get("Accept"))
						}
						if r.Header.Get("Content-Type") != "application/json" {
							t.Errorf("POST Content-Type = %q", r.Header.Get("Content-Type"))
						}
						body, _ := io.ReadAll(r.Body)
						if strings.TrimSpace(string(body)) != "{}" {
							t.Errorf("POST body = %q, want {}", string(body))
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.postCode)
						_, _ = w.Write([]byte(tc.postBody))
						return
					}
					http.NotFound(w, r)
				}))
				defer srv.Close()

				res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
					ID:           "site-zz-post",
					Origin:       srv.URL,
					ProtocolMode: checkinProtocolZZ,
					Token:        token,
				}, "", Settings{TimeoutSeconds: 5})
				if !sawPost.Load() {
					t.Fatal("expected POST /support/api/checkin to be sent")
				}
				if res.Status != tc.wantStatus {
					t.Fatalf("status = %q, want %q (res=%+v)", res.Status, tc.wantStatus, res)
				}
				if res.Protocol != checkinProtocolZZ || res.DetectedProtocol != checkinProtocolZZ {
					t.Fatalf("protocol/detected = %q/%q, want zz/zz", res.Protocol, res.DetectedProtocol)
				}
				if tc.wantMessage != "" && res.Message != tc.wantMessage {
					t.Fatalf("message = %q, want %q", res.Message, tc.wantMessage)
				}
				if tc.wantStatus == checkinStatusFailed {
					if tc.wantMessage != "" && res.Error != "" {
						t.Fatalf("semantic failure error = %q, want empty", res.Error)
					}
					if tc.wantError != "" && res.Error != tc.wantError {
						t.Fatalf("error = %q, want %q", res.Error, tc.wantError)
					}
				}
				if tc.wantReward != nil {
					if res.Reward == nil || *res.Reward != *tc.wantReward {
						t.Fatalf("reward = %v, want %v", res.Reward, *tc.wantReward)
					}
					if res.Unit != tc.wantUnit {
						t.Fatalf("unit = %q, want %q", res.Unit, tc.wantUnit)
					}
				}
			})
		}
	})

	t.Run("POST 400 detail is extracted and token redacted", func(t *testing.T) {
		token := "tok-zz-400-secret-9999"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"today":false,"enabled":true,"full":false}`))
				return
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodPost {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"detail":"bad token ` + token + `"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
			ID:           "site-zz-post-400",
			Origin:       srv.URL,
			ProtocolMode: checkinProtocolZZ,
			Token:        token,
		}, "", Settings{TimeoutSeconds: 5})
		if res.Status != checkinStatusFailed || res.Message != "" {
			t.Fatalf("POST 400 = %+v, want failed with empty message", res)
		}
		if !strings.Contains(res.Error, "bad token") || strings.Contains(res.Error, token) {
			t.Fatalf("POST 400 error = %q, want redacted detail", res.Error)
		}
	})

	t.Run("POST 401 returns token_expired", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"today":false,"enabled":true,"full":false}`))
				return
			}
			if r.URL.Path == "/support/api/checkin" && r.Method == http.MethodPost {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"detail":"请先登录"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		res := (sub2APICheckinExecutor{}).Execute(context.Background(), CheckinSiteSecret{
			ID:           "site-zz-post-401",
			Origin:       srv.URL,
			ProtocolMode: checkinProtocolZZ,
			Token:        "tok-zz-401-post",
		}, "", Settings{TimeoutSeconds: 5})
		if res.Status != checkinStatusTokenExpired || res.Protocol != checkinProtocolZZ {
			t.Fatalf("POST 401 = %+v, want token_expired + zz", res)
		}
	})
}

func floatPtr(v float64) *float64 {
	return &v
}
