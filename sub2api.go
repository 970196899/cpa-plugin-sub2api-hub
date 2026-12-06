package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxUsageResponseBytes = 1 << 20

type balanceProber interface {
	Probe(context.Context, ProviderSecret, Settings) BalanceSnapshot
}

type sub2APIProber struct{ credentials *webCredentialCoordinator }

const balanceModeWeb = "web_balance"

type progressBalanceProber interface {
	ProbeWithProgress(context.Context, ProviderSecret, Settings, func(RetryProgress)) BalanceSnapshot
}

type usageResponse struct {
	Mode         string          `json:"mode"`
	IsValid      *bool           `json:"isValid"`
	Status       json.RawMessage `json:"status"`
	PlanName     string          `json:"planName"`
	Remaining    *float64        `json:"remaining"`
	Unit         string          `json:"unit"`
	Balance      *float64        `json:"balance"`
	Quota        usageQuota      `json:"quota"`
	Usage        json.RawMessage `json:"usage"`
	Subscription json.RawMessage `json:"subscription"`
}

type usageQuota struct {
	Limit     *float64 `json:"limit"`
	Used      *float64 `json:"used"`
	Remaining *float64 `json:"remaining"`
	Unit      string   `json:"unit"`
}

func (p sub2APIProber) Probe(ctx context.Context, provider ProviderSecret, settings Settings) BalanceSnapshot {
	return p.ProbeWithProgress(ctx, provider, settings, nil)
}

func (p sub2APIProber) ProbeWithProgress(ctx context.Context, provider ProviderSecret, settings Settings, report func(RetryProgress)) BalanceSnapshot {
	usageQuery := usageQueryFromSettings(settings)
	result := BalanceSnapshot{
		ProviderID: provider.ID,
		ObservedAt: time.Now().UTC(),
		UsageQuery: &usageQuery,
	}
	usageURL, errURL := buildUsageURL(provider.BaseURL)
	if errURL != nil {
		result.Error = "invalid provider Base URL"
		return result
	}
	usageURL = addUsageQuery(usageURL, usageQuery)
	proxyURL := strings.TrimSpace(provider.ProxyURL)
	if proxyURL == "" {
		proxyURL = strings.TrimSpace(settings.GlobalProxy)
	}
	client, errClient := newProbeHTTPClient(proxyURL, time.Duration(settings.TimeoutSeconds)*time.Second)
	if errClient != nil {
		result.Error = "invalid proxy configuration"
		return result
	}
	defer client.CloseIdleConnections()

	status, body, finalOrigin, errRequest := requestWithRetries(ctx, client, usageURL, provider, "usage", settings.RetryCount, report)
	if errRequest != nil {
		result.Error = usageRequestError(ctx, errRequest)
		return result
	}
	if status == http.StatusNotFound && p.credentials != nil {
		origin, err := normalizeSiteOrigin(provider.BaseURL)
		if err == nil && origin == finalOrigin {
			credentials, found, err := p.credentials.storage.webCredentialsByOrigin(ctx, origin)
			if err != nil {
				result.Error = "web credentials are unavailable"
				return result
			}
			if found && (credentials.token != "" || credentials.refreshToken != "") {
				return p.probeWebBalance(ctx, originOnlyWebClient(client, origin), credentials, result)
			}
		}
	}
	if status < 200 || status >= 300 {
		result.Error = fmt.Sprintf("upstream returned HTTP %d", status)
		return result
	}

	parsed, errParse := parseUsageResponse(body)
	if errParse != nil {
		result.Error = errParse.Error()
		return result
	}
	parsed.ProviderID = provider.ID
	parsed.ObservedAt = result.ObservedAt
	parsed.UsageQuery = &usageQuery
	parsed.Billing, parsed.BillingError = probeBillingWithRetry(ctx, client, provider, settings.RetryCount, report)
	return parsed
}

func (p sub2APIProber) probeWebBalance(ctx context.Context, client *http.Client, credentials webCredentials, result BalanceSnapshot) BalanceSnapshot {
	// 网页返回的是账户金额，不沿用 API Key 的用量、计费或不限额含义。
	result.UsageQuery = nil
	usedRefresh := false
	refresh := func() error {
		usedRefresh = true
		next, err := p.credentials.refresh(ctx, client, credentials, webRefreshBalance)
		if err != nil {
			return err
		}
		credentials = next
		return nil
	}
	failRefresh := func(err error) BalanceSnapshot {
		result.Error = "web login token refresh failed"
		var failure *checkinRefreshFailure
		if errors.As(err, &failure) {
			result.Error = failure.message
		} else if ctx.Err() != nil {
			result.Error = safeRequestError(ctx, err)
		}
		return result
	}
	if credentials.token == "" {
		if err := refresh(); err != nil {
			return failRefresh(err)
		}
	}
	code, body, err := doCheckinRequest(ctx, client, http.MethodGet, credentials.origin+"/api/v1/auth/me", credentials.token)
	if code == http.StatusUnauthorized && !usedRefresh && credentials.refreshToken != "" {
		if err := refresh(); err != nil {
			return failRefresh(err)
		}
		code, body, err = doCheckinRequest(ctx, client, http.MethodGet, credentials.origin+"/api/v1/auth/me", credentials.token)
	}
	if code == http.StatusUnauthorized {
		result.Error = "web login token expired; update the saved credentials"
		return result
	}
	if err != nil {
		result.Error = safeRequestError(ctx, err)
		return result
	}
	if code < 200 || code >= 300 {
		result.Error = fmt.Sprintf("web balance returned HTTP %d", code)
		return result
	}
	balance, err := parseWebBalance(body)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Success, result.Mode, result.Remaining, result.Unlimited, result.Unit = true, balanceModeWeb, &balance, false, "USD"
	return result
}

func parseWebBalance(body []byte) (float64, error) {
	obj, ok := parseNumberJSONObject(body)
	if !ok {
		return 0, errors.New("web balance response is not a JSON object")
	}
	if code, exists := obj["code"]; exists {
		number, valid := code.(json.Number)
		if !valid || !jsonNumberIsZero(number) {
			return 0, errors.New("web balance response indicates failure")
		}
	}
	for _, m := range unwrapCheckinObjects(obj) {
		if balance, valid := finiteJSONNumber(m["balance"]); valid {
			return balance, nil
		}
	}
	return 0, errors.New("web balance response has no valid numeric balance")
}

func jsonNumberIsZero(value json.Number) bool {
	coefficient := strings.SplitN(strings.ToLower(value.String()), "e", 2)[0]
	return strings.Trim(coefficient, "-0.") == ""
}

func usageQueryFromSettings(settings Settings) UsageQuery {
	days := settings.UsageDays
	if days == 0 {
		days = defaultUsageDays
	}
	return UsageQuery{
		Days:      days,
		StartDate: strings.TrimSpace(settings.UsageStartDate),
		EndDate:   strings.TrimSpace(settings.UsageEndDate),
		Timezone:  strings.TrimSpace(settings.UsageTimezone),
	}
}

func addUsageQuery(rawURL string, query UsageQuery) string {
	parsed, _ := url.Parse(rawURL)
	values := parsed.Query()
	values.Set("days", strconv.Itoa(query.Days))
	if query.StartDate != "" {
		values.Set("start_date", query.StartDate)
	}
	if query.EndDate != "" {
		values.Set("end_date", query.EndDate)
	}
	if query.Timezone != "" {
		values.Set("timezone", query.Timezone)
	}
	parsed.RawQuery = values.Encode()
	return parsed.String()
}

func probeBilling(ctx context.Context, client *http.Client, provider ProviderSecret) (*BillingInfo, string) {
	return probeBillingWithRetry(ctx, client, provider, 0, nil)
}

func probeBillingWithRetry(ctx context.Context, client *http.Client, provider ProviderSecret, retryCount int, report func(RetryProgress)) (*BillingInfo, string) {
	billingURL, errURL := buildBillingURL(provider.BaseURL)
	if errURL != nil {
		return nil, "invalid_url"
	}
	status, body, _, errRequest := requestWithRetries(ctx, client, billingURL, provider, "billing", retryCount, report)
	if errRequest != nil {
		if errRequest.Error() == "billing response read failed" {
			return nil, "read_failed"
		}
		if errRequest.Error() == "billing response exceeds 1 MiB" {
			return nil, "response_too_large"
		}
		safeError := safeRequestError(ctx, errRequest)
		switch {
		case strings.Contains(safeError, "timed out"):
			return nil, "timeout"
		case strings.Contains(safeError, "canceled"):
			return nil, "canceled"
		default:
			return nil, "request_failed"
		}
	}
	if status < 200 || status >= 300 {
		return nil, billingHTTPErrorCode(status)
	}
	billing, errParse := parseBillingResponse(body)
	if errParse != nil {
		return nil, "invalid_response"
	}
	return billing, ""
}

func requestWithRetries(ctx context.Context, client *http.Client, rawURL string, provider ProviderSecret, endpoint string, retryCount int, report func(RetryProgress)) (int, []byte, string, error) {
	if retryCount < 0 {
		retryCount = 0
	}
	for attempt := 0; attempt <= retryCount; attempt++ {
		request, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if errRequest != nil {
			return 0, nil, "", errors.New("request_failed")
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Authorization", "Bearer "+provider.APIKey)
		request.Header.Set("User-Agent", "cpa-plugin-sub2api-hub/"+pluginVersion)
		response, errDo := client.Do(request)
		if errDo != nil {
			if attempt < retryCount && retryableRequestError(ctx, errDo) {
				if !waitForRetry(ctx, attempt+1, provider, endpoint, retryCount, report) {
					clearRetryProgress(provider, endpoint, report)
					return 0, nil, "", errDo
				}
				continue
			}
			clearRetryProgress(provider, endpoint, report)
			return 0, nil, "", errDo
		}
		finalOrigin := ""
		if response.Request != nil {
			finalOrigin, _ = normalizeSiteOrigin(response.Request.URL.String())
		}
		body, errRead := io.ReadAll(io.LimitReader(response.Body, maxUsageResponseBytes+1))
		_ = response.Body.Close()
		if errRead != nil {
			if attempt < retryCount {
				if !waitForRetry(ctx, attempt+1, provider, endpoint, retryCount, report) {
					clearRetryProgress(provider, endpoint, report)
					return 0, nil, "", errRead
				}
				continue
			}
			clearRetryProgress(provider, endpoint, report)
			return response.StatusCode, nil, finalOrigin, errors.New(endpoint + " response read failed")
		}
		if len(body) > maxUsageResponseBytes {
			clearRetryProgress(provider, endpoint, report)
			return response.StatusCode, body, finalOrigin, fmt.Errorf("%s response exceeds 1 MiB", endpoint)
		}
		if attempt < retryCount && (len(bytesTrimSpace(body)) == 0 || retryableStatus(response.StatusCode)) {
			if !waitForRetry(ctx, attempt+1, provider, endpoint, retryCount, report) {
				clearRetryProgress(provider, endpoint, report)
				return response.StatusCode, body, finalOrigin, ctx.Err()
			}
			continue
		}
		if report != nil {
			report(RetryProgress{ProviderID: provider.ID, Endpoint: endpoint})
		}
		return response.StatusCode, body, finalOrigin, nil
	}
	return 0, nil, "", errors.New("request_failed")
}

func usageRequestError(ctx context.Context, err error) string {
	switch err.Error() {
	case "usage response read failed":
		return "failed to read balance response"
	case "usage response exceeds 1 MiB":
		return "balance response exceeds 1 MiB"
	}
	return safeRequestError(ctx, err)
}

func clearRetryProgress(provider ProviderSecret, endpoint string, report func(RetryProgress)) {
	if report != nil {
		report(RetryProgress{ProviderID: provider.ID, Endpoint: endpoint})
	}
}

func waitForRetry(ctx context.Context, retry int, provider ProviderSecret, endpoint string, maxRetries int, report func(RetryProgress)) bool {
	if report != nil {
		report(RetryProgress{ProviderID: provider.ID, Endpoint: endpoint, Retry: retry, MaxRetries: maxRetries})
	}
	delay := 250 * time.Millisecond * time.Duration(1<<minInt(retry-1, 3))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func retryableRequestError(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, context.Canceled)
}

func retryableStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func bytesTrimSpace(value []byte) []byte {
	return []byte(strings.TrimSpace(string(value)))
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func billingHTTPErrorCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_supported"
	default:
		return "http_" + strconv.Itoa(status)
	}
}

func parseBillingResponse(body []byte) (*BillingInfo, error) {
	if len(body) == 0 {
		return nil, errors.New("billing response is empty")
	}
	if len(body) > maxUsageResponseBytes {
		return nil, errors.New("billing response exceeds 1 MiB")
	}
	var fields map[string]json.RawMessage
	if errJSON := json.Unmarshal(body, &fields); errJSON != nil || fields == nil {
		return nil, errors.New("billing response is not a JSON object")
	}
	for _, field := range []string{
		"object", "schema_version", "billing_scope", "group_rate_multiplier",
		"resolved_rate_multiplier", "peak_rate_enabled", "effective_rate_multiplier", "observed_at",
	} {
		raw, ok := fields[field]
		if !ok {
			return nil, fmt.Errorf("billing response is missing %s", field)
		}
		if strings.TrimSpace(string(raw)) == "null" {
			return nil, fmt.Errorf("billing response contains null %s", field)
		}
	}
	var billing BillingInfo
	if errJSON := json.Unmarshal(body, &billing); errJSON != nil {
		return nil, errors.New("billing response is not valid JSON")
	}
	if billing.Object != "sub2api.key_billing" || billing.SchemaVersion < 1 || billing.BillingScope != "token" || billing.ObservedAt.IsZero() {
		return nil, errors.New("billing response has an unsupported schema")
	}
	for _, multiplier := range []*float64{
		&billing.GroupRateMultiplier,
		billing.UserRateMultiplier,
		&billing.ResolvedRateMultiplier,
		billing.PeakRateMultiplier,
		billing.AppliedPeakMultiplier,
		&billing.EffectiveRateMultiplier,
	} {
		if multiplier != nil && (math.IsNaN(*multiplier) || math.IsInf(*multiplier, 0) || *multiplier < 0) {
			return nil, errors.New("billing response contains an invalid multiplier")
		}
	}
	if billing.PeakStart != nil {
		value := strings.TrimSpace(*billing.PeakStart)
		billing.PeakStart = &value
	}
	if billing.PeakEnd != nil {
		value := strings.TrimSpace(*billing.PeakEnd)
		billing.PeakEnd = &value
	}
	if billing.Timezone != nil {
		value := strings.TrimSpace(*billing.Timezone)
		billing.Timezone = &value
	}
	return &billing, nil
}

func parseUsageResponse(body []byte) (BalanceSnapshot, error) {
	if len(body) == 0 {
		return BalanceSnapshot{}, errors.New("balance response is empty")
	}
	if len(body) > maxUsageResponseBytes {
		return BalanceSnapshot{}, errors.New("balance response exceeds 1 MiB")
	}
	var response usageResponse
	if errJSON := json.Unmarshal(body, &response); errJSON != nil {
		return BalanceSnapshot{}, errors.New("balance response is not valid JSON")
	}
	details := compactJSONObject(body)
	if len(details) == 0 {
		return BalanceSnapshot{}, errors.New("balance response must be a JSON object")
	}

	mode := strings.TrimSpace(response.Mode)
	explicitMode := mode != ""
	switch mode {
	case "", "quota_limited", "unrestricted":
	default:
		return BalanceSnapshot{}, fmt.Errorf("unsupported balance mode %q", truncate(mode, 40))
	}
	remaining := response.Remaining
	if remaining == nil {
		remaining = response.Balance
	}
	if remaining == nil {
		remaining = response.Quota.Remaining
	}
	if remaining != nil {
		if math.IsNaN(*remaining) || math.IsInf(*remaining, 0) || *remaining < -1 {
			return BalanceSnapshot{}, errors.New("balance response contains an invalid remaining value")
		}
	} else if !explicitMode && !validJSONObject(response.Subscription) {
		return BalanceSnapshot{}, errors.New("balance response does not contain a remaining balance")
	}
	if mode == "" {
		mode = "legacy"
	}
	unit := truncate(strings.TrimSpace(response.Unit), 16)
	if unit == "" {
		unit = truncate(strings.TrimSpace(response.Quota.Unit), 16)
	}
	if unit == "" {
		unit = "USD"
	}

	return BalanceSnapshot{
		Success:   true,
		Mode:      mode,
		IsValid:   response.IsValid,
		PlanName:  truncate(strings.TrimSpace(response.PlanName), 200),
		Remaining: remaining,
		Unlimited: remaining != nil && *remaining == -1,
		Unit:      unit,
		Status:    rawScalarString(response.Status, 100),
		Usage:     compactJSONObject(response.Usage),
		Details:   details,
	}, nil
}

func buildUsageURL(rawBaseURL string) (string, error) {
	baseURL, errNormalize := normalizeProviderBaseURL(rawBaseURL)
	if errNormalize != nil {
		return "", errNormalize
	}
	parsed, _ := url.Parse(baseURL)
	path := strings.TrimRight(parsed.Path, "/")
	switch {
	case strings.HasSuffix(path, "/v1/usage"):
	case strings.HasSuffix(path, "/v1"):
		path += "/usage"
	default:
		path += "/v1/usage"
	}
	if path == "" {
		path = "/v1/usage"
	}
	parsed.Path = path
	parsed.RawPath = ""
	return parsed.String(), nil
}

func buildBillingURL(rawBaseURL string) (string, error) {
	baseURL, errNormalize := normalizeProviderBaseURL(rawBaseURL)
	if errNormalize != nil {
		return "", errNormalize
	}
	parsed, _ := url.Parse(baseURL)
	path := strings.TrimRight(parsed.Path, "/")
	switch {
	case strings.HasSuffix(path, "/v1/sub2api/billing"):
	case strings.HasSuffix(path, "/v1/usage"):
		path = strings.TrimSuffix(path, "/usage") + "/sub2api/billing"
	case strings.HasSuffix(path, "/v1"):
		path += "/sub2api/billing"
	default:
		path += "/v1/sub2api/billing"
	}
	if path == "" {
		path = "/v1/sub2api/billing"
	}
	parsed.Path = path
	parsed.RawPath = ""
	return parsed.String(), nil
}

func normalizeProviderBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("Base URL is required")
	}
	if len(trimmed) > 2048 {
		return "", errors.New("Base URL is too long")
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil {
		return "", errors.New("Base URL is invalid")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("Base URL must use http or https")
	}
	if parsed.Host == "" || parsed.User != nil {
		return "", errors.New("Base URL requires a host and must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("Base URL must not contain a query or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed.String(), nil
}

func normalizeProxyURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 2048 {
		return "", errors.New("proxy URL is too long")
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed.Host == "" {
		return "", errors.New("proxy URL is invalid")
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("proxy URL must use http, https, socks5, or socks5h")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("proxy URL must not contain a query or fragment")
	}
	parsed.Scheme = scheme
	return parsed.String(), nil
}

func newProbeHTTPClient(rawProxy string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		return nil, errors.New("request timeout must be positive")
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       30 * time.Second,
	}
	if strings.TrimSpace(rawProxy) != "" {
		normalized, errProxy := normalizeProxyURL(rawProxy)
		if errProxy != nil {
			return nil, errProxy
		}
		proxyURL, _ := url.Parse(normalized)
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if len(via) > 0 && (!strings.EqualFold(request.URL.Host, via[0].URL.Host) || !strings.EqualFold(request.URL.Scheme, via[0].URL.Scheme)) {
			request.Header.Del("Authorization")
		}
		return nil
	}
	return client, nil
}

func safeRequestError(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "balance request timed out"
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return "balance request was canceled"
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "balance request timed out"
	}
	return "balance request failed"
}

func validJSONObject(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed != "{}" && trimmed != "null"
}

func compactJSONObject(raw json.RawMessage) []byte {
	if !validJSONObject(raw) {
		return nil
	}
	var value any
	if errJSON := json.Unmarshal(raw, &value); errJSON != nil {
		return nil
	}
	compact, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return nil
	}
	return compact
}

func rawScalarString(raw json.RawMessage, limit int) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value any
	if errJSON := json.Unmarshal(raw, &value); errJSON != nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return truncate(strings.TrimSpace(typed), limit)
	case float64, bool:
		return truncate(fmt.Sprint(typed), limit)
	default:
		return ""
	}
}

func truncate(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return value[:limit]
}
