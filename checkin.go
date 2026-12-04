package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type checkinExecutor interface {
	Execute(ctx context.Context, site CheckinSiteSecret, proxyURL string, settings Settings) CheckinResult
}

type sub2APICheckinExecutor struct {
	persistTokens func(context.Context, string, string, string) error
}

type checkinRefreshFailure struct {
	expired bool
	message string
}

func (e *checkinRefreshFailure) Error() string { return e.message }

func applyCheckinRequestFailure(res *CheckinResult, ctx context.Context, err error) {
	res.Status = checkinStatusFailed
	res.Error = safeCheckinError(ctx, err)
	var refreshErr *checkinRefreshFailure
	if errors.As(err, &refreshErr) {
		res.Error = refreshErr.message
		if refreshErr.expired {
			res.Status = checkinStatusTokenExpired
		}
	}
}

type checkinProtocolSpec struct {
	name        string
	statusPath  string
	checkinPath string
}

var checkinProtocolSpecs = map[string]checkinProtocolSpec{
	checkinProtocolXingchi: {
		name:        checkinProtocolXingchi,
		statusPath:  "/api/v1/user/checkin",
		checkinPath: "/api/v1/user/checkin",
	},
	checkinProtocolQingxiang: {
		name:        checkinProtocolQingxiang,
		statusPath:  "/api/v1/check-in/status",
		checkinPath: "/api/v1/check-in",
	},
	checkinProtocolChat: {
		name:        checkinProtocolChat,
		statusPath:  "/api/checkin/status",
		checkinPath: "/api/checkin",
	},
	checkinProtocolZZ: {
		name:        checkinProtocolZZ,
		statusPath:  "/support/api/checkin",
		checkinPath: "/support/api/checkin",
	},
}

var checkinProtocolOrder = []string{
	checkinProtocolXingchi,
	checkinProtocolQingxiang,
	checkinProtocolChat,
	checkinProtocolZZ,
}

var urlCredentialsPattern = regexp.MustCompile(`(?i)\b(?:https?|socks5h?)://[^\s/@:]+:[^\s/@]+@`)

func normalizeSiteOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("site URL is required")
	}
	if len(trimmed) > 2048 {
		return "", errors.New("site URL is too long")
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil {
		return "", errors.New("site URL is invalid")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("site URL must use http or https")
	}
	if parsed.User != nil || parsed.Host == "" {
		return "", errors.New("site URL requires a host and must not contain user information")
	}
	hostname := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if hostname == "" {
		return "", errors.New("site URL requires a valid host")
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	var host string
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	} else {
		host = hostname
	}
	return scheme + "://" + host, nil
}

func isValidCheckinProtocolMode(mode string) bool {
	switch mode {
	case checkinProtocolAuto, checkinProtocolXingchi, checkinProtocolQingxiang, checkinProtocolChat, checkinProtocolZZ:
		return true
	default:
		return false
	}
}

func isConcreteCheckinProtocol(protocol string) bool {
	_, ok := checkinProtocolSpecs[protocol]
	return ok
}

func (e sub2APICheckinExecutor) Execute(ctx context.Context, site CheckinSiteSecret, proxyURL string, settings Settings) CheckinResult {
	observedAt := time.Now().UTC()
	detected := ""
	if isConcreteCheckinProtocol(site.DetectedProtocol) && (site.ProtocolMode == checkinProtocolAuto || site.ProtocolMode == site.DetectedProtocol) {
		detected = site.DetectedProtocol
	}
	res := CheckinResult{
		SiteID:           site.ID,
		DetectedProtocol: detected,
		ObservedAt:       observedAt,
	}
	token := strings.TrimSpace(site.Token)
	refreshToken := strings.TrimSpace(site.RefreshToken)
	secrets := []string{settings.GlobalProxy, token, refreshToken}
	if token == "" && refreshToken == "" {
		res.Status = checkinStatusFailed
		res.Error = "check-in token is not configured"
		return res
	}
	origin, errOrigin := normalizeSiteOrigin(site.Origin)
	if errOrigin != nil {
		res.Status = checkinStatusFailed
		res.Error = sanitizeCheckinText(errOrigin.Error(), token, proxyURL, maxCheckinMessageLength, secrets...)
		return res
	}
	timeoutSeconds := settings.TimeoutSeconds
	if timeoutSeconds <= 0 {
		timeoutSeconds = defaultTimeoutSeconds
	}
	client, errClient := newProbeHTTPClient(proxyURL, time.Duration(timeoutSeconds)*time.Second)
	if errClient != nil {
		res.Status = checkinStatusFailed
		res.Error = sanitizeCheckinText("invalid proxy configuration", token, proxyURL, maxCheckinMessageLength, secrets...)
		return res
	}
	defer client.CloseIdleConnections()

	usedRefresh := false
	refresh := func() error {
		usedRefresh = true
		if e.persistTokens == nil {
			return &checkinRefreshFailure{message: "check-in token refresh persistence is unavailable"}
		}
		nextToken, nextRefresh, expired, err := refreshCheckinTokens(ctx, client, origin, refreshToken)
		if err != nil {
			message := "check-in token refresh: " + safeCheckinError(ctx, err)
			if expired {
				message = "check-in refresh token expired (HTTP 400/401)"
			}
			return &checkinRefreshFailure{expired: expired, message: message}
		}
		secrets = append(secrets, nextToken, nextRefresh)
		// 服务端可能已作废旧刷新令牌；取消签到也必须先完成本地提交。
		if err := e.persistTokens(context.WithoutCancel(ctx), site.ID, nextToken, nextRefresh); err != nil {
			return &checkinRefreshFailure{message: "failed to persist refreshed check-in tokens"}
		}
		token, refreshToken = nextToken, nextRefresh
		return nil
	}
	request := func(method, rawURL string) (int, []byte, error) {
		code, body, err := doCheckinRequest(ctx, client, method, rawURL, token)
		if code == http.StatusUnauthorized && !usedRefresh && refreshToken != "" {
			if errRefresh := refresh(); errRefresh != nil {
				return 0, nil, errRefresh
			}
			return doCheckinRequest(ctx, client, method, rawURL, token)
		}
		return code, body, err
	}
	if token == "" {
		if err := refresh(); err != nil {
			applyCheckinRequestFailure(&res, ctx, err)
			return res
		}
	}

	autoMode := site.ProtocolMode == "" || site.ProtocolMode == checkinProtocolAuto
	candidates := buildCheckinCandidates(site.ProtocolMode, detected)

	var (
		matchedSpec     checkinProtocolSpec
		matchedObj      map[string]any
		matchedZZStatus zzCheckinStatus
		found           bool
	)
	for _, spec := range candidates {
		statusCode, body, errReq := request(http.MethodGet, origin+spec.statusPath)
		if errReq != nil {
			applyCheckinRequestFailure(&res, ctx, errReq)
			return res
		}
		if statusCode == http.StatusUnauthorized {
			res.Protocol = spec.name
			res.Status = checkinStatusTokenExpired
			res.Error = "check-in token expired (HTTP 401)"
			return res
		}

		obj, isObj := parseJSONObject(body)
		if statusCode == http.StatusNotFound || (statusCode >= 200 && statusCode < 300 && !isObj) {
			if autoMode {
				// Remembered protocol returned 404 or SPA HTML fallback -> forget stale memory and keep probing.
				if res.DetectedProtocol == spec.name {
					res.DetectedProtocol = ""
				}
				continue
			}
			res.Protocol = spec.name
			res.DetectedProtocol = ""
			if statusCode == http.StatusNotFound {
				res.Status = checkinStatusUnsupported
				res.Error = "site does not support this check-in protocol (HTTP 404)"
			} else {
				res.Status = checkinStatusFailed
				res.Error = "check-in endpoint returned non-JSON response"
			}
			return res
		}

		if statusCode == http.StatusConflict || (spec.name != checkinProtocolZZ && isAlreadyClaimedPayload(obj)) {
			reward, unit, message := extractCheckinFields(obj, token, proxyURL, secrets...)
			res.Protocol = spec.name
			res.DetectedProtocol = spec.name
			res.Status = checkinStatusAlreadyCheckedIn
			res.Reward = reward
			res.Unit = unit
			if message == "" {
				message = "already checked in today"
			}
			res.Message = message
			return res
		}

		if statusCode < 200 || statusCode >= 300 {
			res.Protocol = spec.name
			res.Status = checkinStatusFailed
			errDetail := extractCheckinError(obj, body, statusCode)
			res.Error = sanitizeCheckinText(errDetail, token, proxyURL, maxCheckinMessageLength, secrets...)
			return res
		}

		if spec.name == checkinProtocolZZ {
			parsed := parseZZStatus(obj)
			if !parsed.valid() {
				if autoMode {
					if res.DetectedProtocol == spec.name {
						res.DetectedProtocol = ""
					}
					continue
				}
				res.Protocol = spec.name
				res.DetectedProtocol = ""
				res.Status = checkinStatusFailed
				res.Message = ""
				res.Error = "check-in endpoint returned unrecognized response"
				return res
			}
			matchedZZStatus = parsed
		}

		matchedSpec = spec
		matchedObj = obj
		found = true
		break
	}

	if !found {
		res.DetectedProtocol = ""
		res.Status = checkinStatusUnsupported
		res.Error = "site does not support check-in"
		return res
	}

	res.Protocol = matchedSpec.name
	res.DetectedProtocol = matchedSpec.name

	if matchedSpec.name == checkinProtocolZZ {
		if matchedZZStatus.hasToday && matchedZZStatus.today {
			reward, unit, message := extractCheckinFields(matchedObj, token, proxyURL, secrets...)
			res.Status = checkinStatusAlreadyCheckedIn
			res.Reward = reward
			res.Unit = unit
			if message == "" {
				message = "already checked in today"
			}
			res.Message = message
			return res
		}
		if matchedZZStatus.hasEnabled && !matchedZZStatus.enabled {
			res.Status = checkinStatusFailed
			res.Message = "zz_checkin_paused"
			res.Error = ""
			return res
		}
		if matchedZZStatus.hasFull && matchedZZStatus.full {
			res.Status = checkinStatusFailed
			res.Message = "zz_quota_full"
			res.Error = ""
			return res
		}
	} else if statusFlag, known := inspectCheckinStatus(matchedObj); known && statusFlag {
		reward, unit, message := extractCheckinFields(matchedObj, token, proxyURL, secrets...)
		res.Status = checkinStatusAlreadyCheckedIn
		res.Reward = reward
		res.Unit = unit
		if message == "" {
			message = "already checked in today"
		}
		res.Message = message
		return res
	}

	postCode, postBody, errPost := request(http.MethodPost, origin+matchedSpec.checkinPath)
	if errPost != nil {
		applyCheckinRequestFailure(&res, ctx, errPost)
		return res
	}
	if postCode == http.StatusUnauthorized {
		res.Status = checkinStatusTokenExpired
		res.Error = "check-in token expired (HTTP 401)"
		return res
	}

	postObj, isPostObj := parseJSONObject(postBody)
	if postCode == http.StatusConflict || (matchedSpec.name != checkinProtocolZZ && isAlreadyClaimedPayload(postObj)) {
		reward, unit, message := extractCheckinFields(postObj, token, proxyURL, secrets...)
		res.Status = checkinStatusAlreadyCheckedIn
		res.Reward = reward
		res.Unit = unit
		if message == "" {
			message = "already checked in today"
		}
		res.Message = message
		return res
	}
	if postCode < 200 || postCode >= 300 {
		res.Status = checkinStatusFailed
		res.Error = sanitizeCheckinText(extractCheckinError(postObj, postBody, postCode), token, proxyURL, maxCheckinMessageLength, secrets...)
		return res
	}
	if !isPostObj {
		res.Status = checkinStatusFailed
		res.Error = "check-in response is not a JSON object"
		return res
	}
	if matchedSpec.name == checkinProtocolZZ {
		switch normalizeZZResult(postObj) {
		case "inactive":
			res.Status = checkinStatusFailed
			res.Message = "zz_inactive"
			res.Error = ""
			return res
		case "paused", "disabled":
			res.Status = checkinStatusFailed
			res.Message = "zz_checkin_paused"
			res.Error = ""
			return res
		case "full":
			res.Status = checkinStatusFailed
			res.Message = "zz_quota_full"
			res.Error = ""
			return res
		case "failed", "failure", "error", "denied", "forbidden", "rejected":
			res.Status = checkinStatusFailed
			res.Message = "zz_result_failed"
			res.Error = ""
			return res
		case "already", "duplicate":
			reward, unit, message := extractCheckinFields(postObj, token, proxyURL, secrets...)
			res.Status = checkinStatusAlreadyCheckedIn
			res.Reward = reward
			res.Unit = unit
			if message == "" {
				message = "already checked in today"
			}
			res.Message = message
			return res
		case "claimed":
			reward, unit, message := extractCheckinFields(postObj, token, proxyURL, secrets...)
			res.Status = checkinStatusSuccess
			res.Reward = reward
			res.Unit = unit
			if message == "" {
				message = "check-in succeeded"
			}
			res.Message = message
			return res
		}
		if isAlreadyClaimedPayload(postObj) {
			reward, unit, message := extractCheckinFields(postObj, token, proxyURL, secrets...)
			res.Status = checkinStatusAlreadyCheckedIn
			res.Reward = reward
			res.Unit = unit
			if message == "" {
				message = "already checked in today"
			}
			res.Message = message
			return res
		}
	}
	if isCheckinBusinessFailure(postObj) {
		res.Status = checkinStatusFailed
		res.Error = sanitizeCheckinText(extractCheckinError(postObj, postBody, postCode), token, proxyURL, maxCheckinMessageLength, secrets...)
		return res
	}

	reward, unit, message := extractCheckinFields(postObj, token, proxyURL, secrets...)
	res.Status = checkinStatusSuccess
	res.Reward = reward
	res.Unit = unit
	if message == "" {
		message = "check-in succeeded"
	}
	res.Message = message
	return res
}

func buildCheckinCandidates(protocolMode, detected string) []checkinProtocolSpec {
	if isConcreteCheckinProtocol(protocolMode) {
		return []checkinProtocolSpec{checkinProtocolSpecs[protocolMode]}
	}
	out := make([]checkinProtocolSpec, 0, len(checkinProtocolOrder))
	seen := make(map[string]struct{}, len(checkinProtocolOrder))
	if isConcreteCheckinProtocol(detected) {
		out = append(out, checkinProtocolSpecs[detected])
		seen[detected] = struct{}{}
	}
	for _, key := range checkinProtocolOrder {
		if _, ok := seen[key]; ok {
			continue
		}
		out = append(out, checkinProtocolSpecs[key])
	}
	return out
}

func refreshCheckinTokens(ctx context.Context, client *http.Client, origin, refreshToken string) (string, string, bool, error) {
	payload, err := json.Marshal(map[string]string{"refresh_token": refreshToken})
	if err != nil {
		return "", "", false, errors.New("invalid refresh request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/v1/auth/refresh", bytes.NewReader(payload))
	if err != nil {
		return "", "", false, errors.New("invalid refresh request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cpa-plugin-sub2api-hub/"+pluginVersion)
	refreshClient := *client
	refreshClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := refreshClient.Do(req)
	if err != nil {
		return "", "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", resp.StatusCode == 400 || resp.StatusCode == 401, fmt.Errorf("token refresh returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageResponseBytes+1))
	if err != nil {
		return "", "", false, fmt.Errorf("read token refresh response: %w", err)
	}
	if len(body) > maxUsageResponseBytes {
		return "", "", false, errors.New("token refresh response exceeds 1 MiB")
	}
	var result struct {
		Code *int `json:"code"`
		Data struct {
			AccessToken  string  `json:"access_token"`
			RefreshToken *string `json:"refresh_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Code == nil || *result.Code != 0 || strings.TrimSpace(result.Data.AccessToken) == "" {
		return "", "", false, errors.New("invalid token refresh response")
	}
	nextRefresh := refreshToken
	if result.Data.RefreshToken != nil && strings.TrimSpace(*result.Data.RefreshToken) != "" {
		nextRefresh = strings.TrimSpace(*result.Data.RefreshToken)
	}
	return strings.TrimSpace(result.Data.AccessToken), nextRefresh, false, nil
}

func doCheckinRequest(ctx context.Context, client *http.Client, method, rawURL, token string) (int, []byte, error) {
	var bodyReader io.Reader
	if method == http.MethodPost {
		bodyReader = bytes.NewReader([]byte("{}"))
	}
	req, errReq := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if errReq != nil {
		return 0, nil, errors.New("check-in request failed")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "cpa-plugin-sub2api-hub/"+pluginVersion)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		return 0, nil, errDo
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxUsageResponseBytes+1))
	_ = resp.Body.Close()
	if errRead != nil {
		return resp.StatusCode, nil, fmt.Errorf("failed to read check-in response: %w", errRead)
	}
	if len(body) > maxUsageResponseBytes {
		return resp.StatusCode, nil, errors.New("check-in response exceeds 1 MiB")
	}
	return resp.StatusCode, body, nil
}

func safeCheckinError(ctx context.Context, err error) string {
	if err != nil {
		switch err.Error() {
		case "failed to read check-in response", "check-in response exceeds 1 MiB":
			return err.Error()
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "check-in request timed out"
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return "check-in request was canceled"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "check-in request timed out"
	}
	return "check-in request failed"
}

func parseJSONObject(body []byte) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]any
	if errJSON := json.Unmarshal(trimmed, &obj); errJSON != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func unwrapCheckinObjects(obj map[string]any) []map[string]any {
	if obj == nil {
		return nil
	}
	out := []map[string]any{obj}
	if data, ok := obj["data"].(map[string]any); ok && data != nil {
		out = append(out, data)
	}
	return out
}

type zzCheckinStatus struct {
	today      bool
	hasToday   bool
	enabled    bool
	hasEnabled bool
	full       bool
	hasFull    bool
}

func (s zzCheckinStatus) valid() bool {
	return s.hasToday || s.hasEnabled || s.hasFull
}

func parseZZStatus(obj map[string]any) zzCheckinStatus {
	var parsed zzCheckinStatus
	for _, m := range unwrapCheckinObjects(obj) {
		if !parsed.hasToday {
			if raw, ok := m["today"]; ok {
				if b, okBool := raw.(bool); okBool {
					parsed.today = b
					parsed.hasToday = true
				}
			}
		}
		if !parsed.hasEnabled {
			if raw, ok := m["enabled"]; ok {
				if b, okBool := raw.(bool); okBool {
					parsed.enabled = b
					parsed.hasEnabled = true
				}
			}
		}
		if !parsed.hasFull {
			if raw, ok := m["full"]; ok {
				if b, okBool := raw.(bool); okBool {
					parsed.full = b
					parsed.hasFull = true
				}
			}
		}
	}
	return parsed
}

func normalizeZZResult(obj map[string]any) string {
	for _, m := range unwrapCheckinObjects(obj) {
		if raw, ok := m["result"]; ok {
			if text, okStr := raw.(string); okStr {
				if trimmed := strings.ToLower(strings.TrimSpace(text)); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func inspectCheckinStatus(obj map[string]any) (bool, bool) {
	for _, m := range unwrapCheckinObjects(obj) {
		for _, key := range []string{"checked_in", "checkedIn", "is_checked_in", "isCheckedIn", "already_checked_in", "alreadyCheckedIn", "signed", "has_checked_in", "today_checked_in"} {
			if raw, ok := m[key]; ok {
				if b, okBool := asBoolValue(raw); okBool {
					return b, true
				}
			}
		}
		if rawStatus, ok := m["status"]; ok {
			if text, okStr := rawStatus.(string); okStr {
				lower := strings.ToLower(strings.TrimSpace(text))
				switch lower {
				case "checked_in", "checked", "claimed", "done", "signed":
					return true, true
				case "unchecked", "pending", "available", "not_checked_in":
					return false, true
				}
			}
		}
	}
	return false, false
}

func isAlreadyClaimedPayload(obj map[string]any) bool {
	for _, m := range unwrapCheckinObjects(obj) {
		for _, key := range []string{"code", "reason", "error_code", "errorCode", "error", "message", "msg", "detail", "status"} {
			if raw, ok := m[key]; ok {
				if text, okStr := raw.(string); okStr && containsAlreadyClaimedText(text) {
					return true
				}
			}
		}
	}
	return false
}

func containsAlreadyClaimedText(text string) bool {
	upper := strings.ToUpper(text)
	if strings.Contains(upper, "CHECKIN_ALREADY_CLAIMED") || strings.Contains(upper, "ALREADY_CHECKED_IN") || strings.Contains(upper, "ALREADY_CLAIMED") {
		return true
	}
	lower := strings.ToLower(text)
	for _, phrase := range []string{
		"already checked in",
		"already claimed",
		"already signed",
		"今日已签到",
		"今日已签",
		"今天已经签到",
		"已经签到",
		"已签到",
		"请勿重复签到",
		"重复签到",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func isCheckinBusinessFailure(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	for _, key := range []string{"success", "ok"} {
		if raw, ok := obj[key]; ok {
			if b, okBool := asBoolValue(raw); okBool && !b {
				return true
			}
		}
	}
	if rawCode, ok := obj["code"]; ok {
		switch v := rawCode.(type) {
		case float64:
			if v != 0 && v != 200 {
				return true
			}
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed != "" && trimmed != "0" && !strings.EqualFold(trimmed, "ok") && !strings.EqualFold(trimmed, "success") {
				return true
			}
		}
	}
	if rawErr, ok := obj["error"]; ok {
		if str, okStr := rawErr.(string); okStr && strings.TrimSpace(str) != "" {
			return true
		}
		if m, okMap := rawErr.(map[string]any); okMap && len(m) > 0 {
			return true
		}
	}
	return false
}

func extractCheckinFields(obj map[string]any, token, proxyURL string, extraProxies ...string) (*float64, string, string) {
	var (
		reward  *float64
		unit    string
		message string
		streak  string
	)
	for _, m := range unwrapCheckinObjects(obj) {
		if reward == nil {
			for _, key := range []string{"reward", "amount", "quota", "credit", "credits", "points", "balance_added", "reward_amount"} {
				if val, ok := asFloatValue(m[key]); ok {
					v := val
					reward = &v
					break
				}
			}
		}
		if unit == "" {
			for _, key := range []string{"unit", "currency"} {
				if str, ok := m[key].(string); ok && strings.TrimSpace(str) != "" {
					unit = sanitizeCheckinText(str, token, proxyURL, maxCheckinUnitLength, extraProxies...)
					break
				}
			}
		}
		if message == "" {
			for _, key := range []string{"message", "msg", "detail"} {
				if str, ok := m[key].(string); ok && strings.TrimSpace(str) != "" {
					message = sanitizeCheckinText(str, token, proxyURL, maxCheckinMessageLength, extraProxies...)
					break
				}
			}
		}
		if streak == "" {
			for _, key := range []string{"streak", "consecutive_days", "days"} {
				if raw, exists := m[key]; exists {
					if str := scalarToString(raw); str != "" {
						streak = sanitizeCheckinText(str, token, proxyURL, 64, extraProxies...)
						break
					}
				}
			}
		}
	}
	if unit == "" && reward != nil {
		unit = "USD"
	}
	if message == "" && streak != "" {
		message = sanitizeCheckinText("streak: "+streak, token, proxyURL, maxCheckinMessageLength, extraProxies...)
	}
	return reward, unit, message
}

func extractCheckinError(obj map[string]any, body []byte, statusCode int) string {
	for _, m := range unwrapCheckinObjects(obj) {
		for _, key := range []string{"error", "message", "msg", "detail"} {
			if raw, ok := m[key]; ok {
				switch v := raw.(type) {
				case string:
					if trimmed := strings.TrimSpace(v); trimmed != "" {
						return trimmed
					}
				case map[string]any:
					if nested, okNested := v["message"].(string); okNested && strings.TrimSpace(nested) != "" {
						return strings.TrimSpace(nested)
					}
				}
			}
		}
	}
	if statusCode >= 400 {
		return fmt.Sprintf("upstream returned HTTP %d", statusCode)
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" {
		return trimmed
	}
	return "check-in failed"
}

func sanitizeCheckinText(raw, token, proxyURL string, maxLen int, extraProxies ...string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")

	trimmedToken := strings.TrimSpace(token)
	if trimmedToken != "" {
		text = strings.ReplaceAll(text, trimmedToken, "***")
		if escaped := url.QueryEscape(trimmedToken); escaped != "" && escaped != trimmedToken {
			text = strings.ReplaceAll(text, escaped, "***")
		}
	}

	allProxies := make([]string, 0, 1+len(extraProxies))
	allProxies = append(allProxies, proxyURL)
	allProxies = append(allProxies, extraProxies...)
	for _, rawProxy := range allProxies {
		trimmedProxy := strings.TrimSpace(rawProxy)
		if trimmedProxy == "" {
			continue
		}
		text = strings.ReplaceAll(text, trimmedProxy, "***")
		if escaped := url.QueryEscape(trimmedProxy); escaped != trimmedProxy {
			text = strings.ReplaceAll(text, escaped, "***")
		}
		if parsed, errParse := url.Parse(trimmedProxy); errParse == nil && parsed.User != nil {
			user := parsed.User.Username()
			pass, hasPass := parsed.User.Password()
			if hasPass && pass != "" {
				text = strings.ReplaceAll(text, pass, "***")
				if escPass := url.QueryEscape(pass); escPass != "" && escPass != pass {
					text = strings.ReplaceAll(text, escPass, "***")
				}
			}
			if user != "" && hasPass {
				text = strings.ReplaceAll(text, user+":"+pass, "***:***")
			}
		}
	}

	text = urlCredentialsPattern.ReplaceAllStringFunc(text, func(match string) string {
		if idx := strings.Index(match, "://"); idx >= 0 {
			return match[:idx+3] + "***:***@"
		}
		return "***@"
	})

	if maxLen > 0 {
		text = truncateRunes(text, maxLen)
	}
	return strings.TrimSpace(text)
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	count := 0
	for idx := range text {
		if count == limit {
			return text[:idx]
		}
		count++
	}
	return text
}

func asBoolValue(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case float64:
		return v != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		}
	}
	return false, false
}

func asFloatValue(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			if parsed, errParse := strconv.ParseFloat(trimmed, 64); errParse == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func scalarToString(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}
