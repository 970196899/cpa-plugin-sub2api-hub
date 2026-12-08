package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const (
	pluginName       = "Sub2API Hub"
	pluginMenu       = "Sub2API Hub"
	pluginAuthor     = "970196899"
	pluginRepository = "https://github.com/970196899/cpa-plugin-sub2api-hub"
	resourcePath     = "/open"
	dataDirectory    = "cpa-plugin-sub2api-hub-data"
	dataDirConfigKey = "data-dir"
	apiPathPrefix    = "/sub2api-hub"
	resourceFullPath = "/v0/resource/plugins/sub2api-hub" + resourcePath
	maxRequestBytes  = 1 << 20
	rpcSchemaVersion = 2

	methodPluginRegister     = "plugin.register"
	methodPluginReconfigure  = "plugin.reconfigure"
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"
)

var pluginVersion = "0.3.3.8-dev"

//go:embed web/index.html
var webAssets embed.FS

var (
	runtimeMu  sync.Mutex
	runtimeApp *application
	runtimeErr error
	runtimeDir string
)

type rpcEnvelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type capabilityFlags struct {
	ManagementAPI bool `json:"management_api"`
}

type registrationResult struct {
	SchemaVersion uint32          `json:"schema_version"`
	Metadata      pluginMetadata  `json:"metadata"`
	Capabilities  capabilityFlags `json:"capabilities"`
}

type pluginMetadata struct {
	Name             string        `json:"Name"`
	Version          string        `json:"Version"`
	Author           string        `json:"Author"`
	GitHubRepository string        `json:"GitHubRepository"`
	Logo             string        `json:"Logo"`
	ConfigFields     []configField `json:"ConfigFields"`
}

type configField struct {
	Name        string   `json:"Name"`
	Type        string   `json:"Type"`
	EnumValues  []string `json:"EnumValues"`
	Description string   `json:"Description"`
}

type lifecycleRequest struct {
	SchemaVersion uint32 `json:"schema_version"`
	ConfigYAML    []byte `json:"config_yaml"`
}

type pluginConfig struct {
	DataDir string `yaml:"data-dir"`
}

type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

type managementRoute struct {
	Method      string `json:"Method"`
	Path        string `json:"Path"`
	Description string `json:"Description,omitempty"`
}

type resourceRoute struct {
	Path        string `json:"Path"`
	Menu        string `json:"Menu"`
	Description string `json:"Description"`
}

type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   url.Values
	Body    []byte
}

type managementResponse struct {
	StatusCode int         `json:"StatusCode"`
	Headers    http.Header `json:"Headers,omitempty"`
	Body       []byte      `json:"Body,omitempty"`
}

func handleMethod(method string, request []byte) ([]byte, error) {
	if method == methodPluginRegister || method == methodPluginReconfigure {
		if errConfigure := configureRuntime(request); errConfigure != nil {
			return nil, errConfigure
		}
		return handlePluginMethod(nil, method, request)
	}

	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	app, errRuntime := getRuntimeLocked()
	if errRuntime != nil {
		return nil, errRuntime
	}
	return handlePluginMethod(app, method, request)
}

func handlePluginMethod(app *application, method string, request []byte) ([]byte, error) {
	switch method {
	case methodPluginRegister, methodPluginReconfigure:
		if len(bytes.TrimSpace(request)) > 0 {
			var lifecycle lifecycleRequest
			if errJSON := json.Unmarshal(request, &lifecycle); errJSON != nil {
				return errorEnvelope("invalid_request", "invalid plugin lifecycle request"), nil
			}
		}
		return okEnvelope(registrationResult{
			SchemaVersion: rpcSchemaVersion,
			Metadata: pluginMetadata{
				Name:             pluginName,
				Version:          pluginVersion,
				Author:           pluginAuthor,
				GitHubRepository: pluginRepository,
				ConfigFields: []configField{{
					Name:        dataDirConfigKey,
					Type:        "string",
					EnumValues:  []string{},
					Description: "持久化位置。留空时使用插件旁的 cpa-plugin-sub2api-hub-data 目录；相对路径以插件目录为基准。",
				}},
			},
			Capabilities: capabilityFlags{ManagementAPI: true},
		})
	case methodManagementRegister:
		return okEnvelope(managementRegistrationResponse{
			Routes: []managementRoute{
				{Method: http.MethodGet, Path: apiPathPrefix + "/state", Description: "Read Sub2API balance state."},
				{Method: http.MethodPut, Path: apiPathPrefix + "/settings", Description: "Update Sub2API balance settings."},
				{Method: http.MethodPut, Path: apiPathPrefix + "/providers", Description: "Replace selected Sub2API providers."},
				{Method: http.MethodPost, Path: apiPathPrefix + "/providers/names", Description: "Sync Sub2API Hub provider display names."},
				{Method: http.MethodPost, Path: apiPathPrefix + "/provider-origins", Description: "Resolve normalized site origins and save validation errors for candidate base URLs."},
				{Method: http.MethodPost, Path: apiPathPrefix + "/refresh", Description: "Start a Sub2API balance refresh."},
				{Method: http.MethodGet, Path: apiPathPrefix + "/history", Description: "Read Sub2API balance history."},
				{Method: http.MethodPost, Path: apiPathPrefix + "/cleanup", Description: "Delete selected Sub2API balance history."},
				{Method: http.MethodPut, Path: apiPathPrefix + "/checkin/site", Description: "Update Sub2API daily check-in site settings."},
				{Method: http.MethodPost, Path: apiPathPrefix + "/checkin/run", Description: "Start Sub2API daily check-in."},
				{Method: http.MethodGet, Path: apiPathPrefix + "/checkin/logs", Description: "Read Sub2API daily check-in logs."},
			},
			Resources: []resourceRoute{{
				Path:        resourcePath,
				Menu:        pluginMenu,
				Description: "Inspect and refresh balances for selected Sub2API providers.",
			}},
		})
	case methodManagementHandle:
		var req managementRequest
		if errJSON := json.Unmarshal(request, &req); errJSON != nil {
			return errorEnvelope("invalid_request", "invalid management request"), nil
		}
		response := handleManagement(app, req)
		return okEnvelope(response)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func handleManagement(app *application, req managementRequest) managementResponse {
	if req.Method == http.MethodGet && req.Path == resourceFullPath {
		return resourceResponse()
	}
	path := strings.TrimPrefix(req.Path, "/v0/management")
	switch {
	case req.Method == http.MethodGet && path == apiPathPrefix+"/state":
		state, errState := app.state(context.Background())
		if errState != nil {
			return jsonErrorResponse(http.StatusInternalServerError, "failed to read plugin state")
		}
		return jsonResponse(http.StatusOK, state)

	case req.Method == http.MethodPut && path == apiPathPrefix+"/settings":
		update, errDecode := decodeSettingsUpdate(req.Body)
		if errDecode != nil {
			return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
		}
		settings, errUpdate := app.updateSettings(context.Background(), update)
		if errUpdate != nil {
			return jsonErrorResponse(http.StatusBadRequest, errUpdate.Error())
		}
		return jsonResponse(http.StatusOK, settings)

	case req.Method == http.MethodPut && path == apiPathPrefix+"/providers":
		var body struct {
			Providers []ProviderInput `json:"providers"`
		}
		if errDecode := decodeJSONBody(req.Body, &body); errDecode != nil {
			return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
		}
		providers, errReplace := app.replaceProviders(context.Background(), body.Providers)
		if errors.Is(errReplace, errRefreshRunning) || errors.Is(errReplace, errCheckinRunning) {
			return jsonErrorResponse(http.StatusConflict, errReplace.Error())
		}
		if errReplace != nil {
			return jsonErrorResponse(http.StatusBadRequest, errReplace.Error())
		}
		return jsonResponse(http.StatusOK, map[string]any{"providers": providers})

	case req.Method == http.MethodPost && path == apiPathPrefix+"/providers/names":
		var body struct {
			Updates []ProviderNameUpdate `json:"updates"`
		}
		if errDecode := decodeJSONBody(req.Body, &body); errDecode != nil {
			return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
		}
		providers, errSync := app.syncProviderNames(context.Background(), body.Updates)
		if errSync != nil {
			return jsonErrorResponse(http.StatusBadRequest, errSync.Error())
		}
		return jsonResponse(http.StatusOK, map[string]any{"providers": providers})

	case req.Method == http.MethodPost && path == apiPathPrefix+"/provider-origins":
		var body struct {
			BaseURLs []json.RawMessage `json:"base_urls"`
		}
		if errDecode := decodeJSONBody(req.Body, &body); errDecode != nil {
			return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
		}
		if body.BaseURLs == nil {
			return jsonErrorResponse(http.StatusBadRequest, "base_urls must be an array of strings")
		}
		origins := make([]string, len(body.BaseURLs))
		saveErrors := make([]string, len(body.BaseURLs))
		for i, rawElem := range body.BaseURLs {
			trimmedElem := bytes.TrimSpace(rawElem)
			if len(trimmedElem) == 0 || trimmedElem[0] != '"' {
				return jsonErrorResponse(http.StatusBadRequest, "base_urls must be an array of strings")
			}
			var rawURL string
			if errStr := json.Unmarshal(trimmedElem, &rawURL); errStr != nil {
				return jsonErrorResponse(http.StatusBadRequest, "base_urls must be an array of strings")
			}
			if origin, errOrigin := normalizeSiteOrigin(rawURL); errOrigin == nil {
				origins[i] = origin
			}
			if _, errSave := normalizeProviderBaseURL(rawURL); errSave != nil {
				saveErrors[i] = errSave.Error()
			}
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"origins":     origins,
			"save_errors": saveErrors,
		})

	case req.Method == http.MethodPost && path == apiPathPrefix+"/refresh":
		var body struct {
			ProviderIDs []string `json:"provider_ids"`
		}
		if len(bytes.TrimSpace(req.Body)) > 0 {
			if errDecode := decodeJSONBody(req.Body, &body); errDecode != nil {
				return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
			}
		}
		batch, errStart := app.startRefresh(context.Background(), "manual", body.ProviderIDs)
		if errors.Is(errStart, errRefreshRunning) {
			return jsonErrorResponse(http.StatusConflict, errStart.Error())
		}
		if errStart != nil {
			return jsonErrorResponse(http.StatusBadRequest, errStart.Error())
		}
		return jsonResponse(http.StatusAccepted, batch)

	case req.Method == http.MethodGet && path == apiPathPrefix+"/history":
		providerID := req.Query.Get("provider_id")
		limit, errLimit := parseOptionalInt(req.Query.Get("limit"), 50)
		if errLimit != nil {
			return jsonErrorResponse(http.StatusBadRequest, "limit must be an integer")
		}
		beforeID, errBefore := parseOptionalInt64(req.Query.Get("before_id"), 0)
		if errBefore != nil {
			return jsonErrorResponse(http.StatusBadRequest, "before_id must be an integer")
		}
		history, errHistory := app.history(context.Background(), providerID, limit, beforeID)
		if errHistory != nil {
			return jsonErrorResponse(http.StatusBadRequest, errHistory.Error())
		}
		return jsonResponse(http.StatusOK, map[string]any{"history": history})

	case req.Method == http.MethodPost && path == apiPathPrefix+"/cleanup":
		var body struct {
			ProviderIDs []string `json:"provider_ids"`
			Days        int      `json:"days"`
			BeforeDate  string   `json:"before_date"`
		}
		if errDecode := decodeJSONBody(req.Body, &body); errDecode != nil {
			return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
		}
		deleted, errCleanup := app.cleanupHistory(context.Background(), body.ProviderIDs, body.Days, body.BeforeDate)
		if errCleanup != nil {
			return jsonErrorResponse(http.StatusBadRequest, errCleanup.Error())
		}
		return jsonResponse(http.StatusOK, map[string]any{"deleted": deleted})

	case req.Method == http.MethodPut && path == apiPathPrefix+"/checkin/site":
		var update CheckinSiteUpdate
		if errDecode := decodeJSONBody(req.Body, &update); errDecode != nil {
			return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
		}
		site, errSite := app.updateCheckinSite(context.Background(), update)
		if errors.Is(errSite, errCheckinRunning) {
			return jsonErrorResponse(http.StatusConflict, errSite.Error())
		}
		if errSite != nil {
			return jsonErrorResponse(http.StatusBadRequest, errSite.Error())
		}
		return jsonResponse(http.StatusOK, map[string]any{"site": site})

	case req.Method == http.MethodPost && path == apiPathPrefix+"/checkin/run":
		var body struct {
			SiteIDs []string `json:"site_ids"`
		}
		if len(bytes.TrimSpace(req.Body)) > 0 {
			if errDecode := decodeJSONBody(req.Body, &body); errDecode != nil {
				return jsonErrorResponse(http.StatusBadRequest, errDecode.Error())
			}
		}
		batch, errStart := app.startCheckin(context.Background(), body.SiteIDs)
		if errors.Is(errStart, errCheckinRunning) || errors.Is(errStart, errCheckinSameMinute) {
			return jsonErrorResponse(http.StatusConflict, errStart.Error())
		}
		if errStart != nil {
			return jsonErrorResponse(http.StatusBadRequest, errStart.Error())
		}
		return jsonResponse(http.StatusAccepted, batch)

	case req.Method == http.MethodGet && path == apiPathPrefix+"/checkin/logs":
		siteID := req.Query.Get("site_id")
		limit, errLimit := parseOptionalInt(req.Query.Get("limit"), 50)
		if errLimit != nil {
			return jsonErrorResponse(http.StatusBadRequest, "limit must be an integer")
		}
		beforeID, errBefore := parseOptionalInt64(req.Query.Get("before_id"), 0)
		if errBefore != nil {
			return jsonErrorResponse(http.StatusBadRequest, "before_id must be an integer")
		}
		logs, errLogs := app.checkinLogs(context.Background(), siteID, limit, beforeID)
		if errLogs != nil {
			return jsonErrorResponse(http.StatusBadRequest, errLogs.Error())
		}
		return jsonResponse(http.StatusOK, map[string]any{"logs": logs})
	default:
		return jsonErrorResponse(http.StatusNotFound, "plugin route not found")
	}
}

func configureRuntime(request []byte) error {
	modulePath, errPath := currentModulePath()
	if errPath != nil {
		return errPath
	}
	return configureRuntimeAt(modulePath, request)
}

func configureRuntimeAt(modulePath string, request []byte) error {
	configuredDir, errConfig := dataDirFromLifecycle(request)
	if errConfig != nil {
		return errConfig
	}
	dataDir, errDataDir := pluginDataDir(modulePath, configuredDir)
	if errDataDir != nil {
		return errDataDir
	}

	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	if runtimeApp != nil && runtimeDir == dataDir {
		runtimeErr = nil
		return nil
	}
	app, errApp := newApplication(dataDir, nil)
	if errApp != nil {
		return fmt.Errorf("initialize plugin data at %s: %w", dataDir, errApp)
	}
	previous := runtimeApp
	runtimeApp = app
	runtimeErr = nil
	runtimeDir = dataDir
	if previous != nil {
		_ = previous.close()
	}
	return nil
}

func dataDirFromLifecycle(request []byte) (string, error) {
	var lifecycle lifecycleRequest
	if len(bytes.TrimSpace(request)) > 0 {
		if errJSON := json.Unmarshal(request, &lifecycle); errJSON != nil {
			return "", errors.New("invalid plugin lifecycle request")
		}
	}
	var config pluginConfig
	if len(bytes.TrimSpace(lifecycle.ConfigYAML)) > 0 {
		if errYAML := yaml.Unmarshal(lifecycle.ConfigYAML, &config); errYAML != nil {
			return "", fmt.Errorf("invalid plugin configuration: %w", errYAML)
		}
	}
	return strings.TrimSpace(config.DataDir), nil
}

func getRuntimeLocked() (*application, error) {
	if runtimeApp != nil || runtimeErr != nil {
		return runtimeApp, runtimeErr
	}
	modulePath, errPath := currentModulePath()
	if errPath != nil {
		runtimeErr = errPath
		return nil, runtimeErr
	}
	dataDir, errDataDir := pluginDataDir(modulePath, runtimeDir)
	if errDataDir != nil {
		runtimeErr = errDataDir
		return nil, runtimeErr
	}
	app, errApp := newApplication(dataDir, nil)
	if errApp != nil {
		runtimeErr = fmt.Errorf("initialize plugin data at %s: %w", dataDir, errApp)
		return nil, runtimeErr
	}
	runtimeApp = app
	runtimeDir = dataDir
	return runtimeApp, nil
}

func pluginDataDir(modulePath, configuredDir string) (string, error) {
	modulePath = strings.TrimSpace(modulePath)
	if modulePath == "" {
		return "", errors.New("plugin module path is required")
	}
	absolute, errAbsolute := filepath.Abs(modulePath)
	if errAbsolute != nil {
		return "", fmt.Errorf("resolve plugin module path: %w", errAbsolute)
	}
	moduleDir := filepath.Dir(absolute)
	configuredDir = strings.TrimSpace(configuredDir)
	if configuredDir == "" {
		return filepath.Join(moduleDir, dataDirectory), nil
	}
	if !filepath.IsAbs(configuredDir) {
		configuredDir = filepath.Join(moduleDir, configuredDir)
	}
	resolved, errResolved := filepath.Abs(configuredDir)
	if errResolved != nil {
		return "", fmt.Errorf("resolve plugin data directory: %w", errResolved)
	}
	return filepath.Clean(resolved), nil
}

func shutdownRuntime() {
	runtimeMu.Lock()
	app := runtimeApp
	runtimeApp = nil
	runtimeErr = nil
	runtimeDir = ""
	runtimeMu.Unlock()
	if app != nil {
		_ = app.close()
	}
}

func resourceResponse() managementResponse {
	body, errRead := webAssets.ReadFile("web/index.html")
	if errRead != nil {
		return jsonErrorResponse(http.StatusInternalServerError, "plugin page is unavailable")
	}
	return managementResponse{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Content-Type":            []string{"text/html; charset=utf-8"},
			"Cache-Control":           []string{"no-store"},
			"Content-Security-Policy": []string{"default-src 'none'; connect-src 'self'; img-src 'self' data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'"},
			"Referrer-Policy":         []string{"no-referrer"},
			"X-Content-Type-Options":  []string{"nosniff"},
			"X-Frame-Options":         []string{"SAMEORIGIN"},
		},
		Body: body,
	}
}

func jsonResponse(status int, value any) managementResponse {
	body, errJSON := json.Marshal(value)
	if errJSON != nil {
		return jsonErrorResponse(http.StatusInternalServerError, "failed to encode response")
	}
	return managementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           []string{"application/json; charset=utf-8"},
			"Cache-Control":          []string{"no-store"},
			"X-Content-Type-Options": []string{"nosniff"},
		},
		Body: body,
	}
}

func jsonErrorResponse(status int, message string) managementResponse {
	return jsonResponse(status, map[string]string{"error": message})
}

func decodeSettingsUpdate(body []byte) (SettingsUpdate, error) {
	var fields map[string]json.RawMessage
	if err := decodeJSONBody(body, &fields); err != nil {
		return SettingsUpdate{}, err
	}
	if fields == nil {
		return SettingsUpdate{}, errors.New("request body is invalid")
	}
	for key := range fields {
		if strings.EqualFold(key, "checkin_schedule_times") {
			return SettingsUpdate{}, errors.New("checkin_schedule_times is no longer supported; refresh the page")
		}
	}
	for key, raw := range fields {
		if (strings.EqualFold(key, "checkin_schedule_start") || strings.EqualFold(key, "checkin_schedule_end")) && bytes.Equal(raw, []byte("null")) {
			return SettingsUpdate{}, errors.New("check-in schedule endpoints must use 24-hour HH:MM format")
		}
	}
	var update SettingsUpdate
	err := decodeJSONBody(body, &update)
	return update, err
}

func decodeJSONBody(body []byte, target any) error {
	if len(body) == 0 {
		return errors.New("request body is required")
	}
	if len(body) > maxRequestBytes {
		return errors.New("request body exceeds 1 MiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if errDecode := decoder.Decode(target); errDecode != nil {
		return errors.New("request body is invalid")
	}
	if errTrailing := decoder.Decode(&struct{}{}); !errors.Is(errTrailing, io.EOF) {
		return errors.New("request body must contain one JSON value")
	}
	return nil
}

func parseOptionalInt(raw string, fallback int) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	return strconv.Atoi(raw)
}

func parseOptionalInt64(raw string, fallback int64) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

func okEnvelope(value any) ([]byte, error) {
	result, errResult := json.Marshal(value)
	if errResult != nil {
		return nil, errResult
	}
	return json.Marshal(rpcEnvelope{OK: true, Result: result})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(rpcEnvelope{OK: false, Error: &rpcError{Code: code, Message: message}})
	return raw
}
