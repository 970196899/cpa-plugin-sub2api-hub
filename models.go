package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

const (
	defaultConcurrency            = 4
	defaultTimeoutSeconds         = 15
	defaultRetryCount             = 0
	defaultRefreshIntervalMinutes = 60
	defaultUsageDays              = 30
	maxUsageDays                  = 90
	defaultCleanupHour            = 3
	defaultCleanupDays            = 30
	maxCleanupDays                = 3650
	maxProviders                  = 500

	checkinProtocolAuto      = "auto"
	checkinProtocolXingchi   = "xingchi"
	checkinProtocolQingxiang = "qingxiang"
	checkinProtocolChat      = "chat"
	checkinProtocolZZ        = "zz"
	checkinProtocolOpenMinds = "openminds"

	checkinStatusSuccess          = "success"
	checkinStatusAlreadyCheckedIn = "already_checked_in"
	checkinStatusTokenExpired     = "token_expired"
	checkinStatusUnsupported      = "unsupported"
	checkinStatusFailed           = "failed"

	maxCheckinUnitLength    = 32
	maxCheckinMessageLength = 512
	maxCheckinLogs          = 500
)

const (
	defaultCheckinScheduleStart = "08:00"
	defaultCheckinScheduleEnd   = "11:00"
)

type Settings struct {
	GlobalProxy            string
	Concurrency            int
	TimeoutSeconds         int
	RetryCount             int
	AutoRefresh            bool
	RefreshIntervalMinutes int
	UsageDays              int
	UsageStartDate         string
	UsageEndDate           string
	UsageTimezone          string
	CleanupAutoEnabled     bool
	CleanupHour            int
	CleanupDays            int
	CleanupTimezone        string
	CleanupProviderIDs     []string
	CheckinAutoEnabled     bool
	CheckinScheduleStart   string
	CheckinScheduleEnd     string
	CheckinTimezone        string
	UpdatedAt              time.Time
}

type SettingsView struct {
	GlobalProxyConfigured       bool       `json:"global_proxy_configured"`
	GlobalProxyHint             string     `json:"global_proxy_hint,omitempty"`
	Concurrency                 int        `json:"concurrency"`
	TimeoutSeconds              int        `json:"timeout_seconds"`
	RetryCount                  int        `json:"retry_count"`
	AutoRefresh                 bool       `json:"auto_refresh"`
	RefreshIntervalMinutes      int        `json:"refresh_interval_minutes"`
	UsageDays                   int        `json:"usage_days"`
	UsageStartDate              string     `json:"usage_start_date"`
	UsageEndDate                string     `json:"usage_end_date"`
	UsageTimezone               string     `json:"usage_timezone"`
	CleanupAutoEnabled          bool       `json:"cleanup_auto_enabled"`
	CleanupHour                 int        `json:"cleanup_hour"`
	CleanupDays                 int        `json:"cleanup_days"`
	CleanupTimezone             string     `json:"cleanup_timezone"`
	CleanupProviderIDs          []string   `json:"cleanup_provider_ids,omitempty"`
	CheckinAutoEnabled          bool       `json:"checkin_auto_enabled"`
	CheckinScheduleStart        string     `json:"checkin_schedule_start"`
	CheckinScheduleEnd          string     `json:"checkin_schedule_end"`
	CheckinTodayPlanTime        string     `json:"checkin_today_plan_time"`
	CheckinTodayAutoTriggered   bool       `json:"checkin_today_auto_triggered"`
	CheckinTodayAutoTriggeredAt *time.Time `json:"checkin_today_auto_triggered_at,omitempty"`
	CheckinLastAutoTriggeredAt  *time.Time `json:"checkin_last_auto_triggered_at,omitempty"`
	CheckinTimezone             string     `json:"checkin_timezone"`
	CheckinEffectiveTimezone    string     `json:"checkin_effective_timezone,omitempty"`
	UpdatedAt                   time.Time  `json:"updated_at"`
}

type SettingsUpdate struct {
	GlobalProxy            *string   `json:"global_proxy,omitempty"`
	Concurrency            *int      `json:"concurrency,omitempty"`
	TimeoutSeconds         *int      `json:"timeout_seconds,omitempty"`
	RetryCount             *int      `json:"retry_count,omitempty"`
	AutoRefresh            *bool     `json:"auto_refresh,omitempty"`
	RefreshIntervalMinutes *int      `json:"refresh_interval_minutes,omitempty"`
	UsageDays              *int      `json:"usage_days,omitempty"`
	UsageStartDate         *string   `json:"usage_start_date,omitempty"`
	UsageEndDate           *string   `json:"usage_end_date,omitempty"`
	UsageTimezone          *string   `json:"usage_timezone,omitempty"`
	CleanupAutoEnabled     *bool     `json:"cleanup_auto_enabled,omitempty"`
	CleanupHour            *int      `json:"cleanup_hour,omitempty"`
	CleanupDays            *int      `json:"cleanup_days,omitempty"`
	CleanupTimezone        *string   `json:"cleanup_timezone,omitempty"`
	CleanupProviderIDs     *[]string `json:"cleanup_provider_ids,omitempty"`
	CheckinAutoEnabled     *bool     `json:"checkin_auto_enabled,omitempty"`
	CheckinScheduleStart   *string   `json:"checkin_schedule_start,omitempty"`
	CheckinScheduleEnd     *string   `json:"checkin_schedule_end,omitempty"`
	CheckinTimezone        *string   `json:"checkin_timezone,omitempty"`
}

type UsageQuery struct {
	Days      int    `json:"days"`
	StartDate string `json:"start_date,omitempty"`
	EndDate   string `json:"end_date,omitempty"`
	Timezone  string `json:"timezone,omitempty"`
}

type BillingInfo struct {
	Object                  string    `json:"object"`
	SchemaVersion           int       `json:"schema_version"`
	BillingScope            string    `json:"billing_scope"`
	GroupRateMultiplier     float64   `json:"group_rate_multiplier"`
	UserRateMultiplier      *float64  `json:"user_rate_multiplier,omitempty"`
	ResolvedRateMultiplier  float64   `json:"resolved_rate_multiplier"`
	PeakRateEnabled         bool      `json:"peak_rate_enabled"`
	PeakStart               *string   `json:"peak_start,omitempty"`
	PeakEnd                 *string   `json:"peak_end,omitempty"`
	PeakRateMultiplier      *float64  `json:"peak_rate_multiplier,omitempty"`
	AppliedPeakMultiplier   *float64  `json:"applied_peak_multiplier,omitempty"`
	EffectiveRateMultiplier float64   `json:"effective_rate_multiplier"`
	Timezone                *string   `json:"timezone,omitempty"`
	ObservedAt              time.Time `json:"observed_at"`
}

type ProviderInput struct {
	ID         string  `json:"id,omitempty"`
	SourceType string  `json:"source_type"`
	SourceRef  string  `json:"source_ref"`
	Name       string  `json:"name"`
	BaseURL    string  `json:"base_url"`
	APIKey     string  `json:"api_key,omitempty"`
	ProxyURL   *string `json:"proxy_url,omitempty"`
}

type ProviderNameUpdate struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ExpectedName string `json:"expected_name,omitempty"`
}

type ProviderSecret struct {
	ID         string
	SourceType string
	SourceRef  string
	Name       string
	BaseURL    string
	APIKey     string
	ProxyURL   string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type ProviderView struct {
	ID              string           `json:"id"`
	SourceType      string           `json:"source_type"`
	SourceRef       string           `json:"source_ref"`
	Name            string           `json:"name"`
	BaseURL         string           `json:"base_url"`
	SiteOrigin      string           `json:"site_origin"`
	KeyHint         string           `json:"key_hint"`
	ProxyConfigured bool             `json:"proxy_configured"`
	ProxyHint       string           `json:"proxy_hint,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
	Latest          *BalanceSnapshot `json:"latest,omitempty"`
}

type BatchStatus struct {
	ID         string          `json:"id"`
	Trigger    string          `json:"trigger"`
	Status     string          `json:"status"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	Total      int             `json:"total"`
	Completed  int             `json:"completed"`
	Succeeded  int             `json:"succeeded"`
	Failed     int             `json:"failed"`
	RetryCount int             `json:"retry_count"`
	Retrying   []RetryProgress `json:"retrying,omitempty"`
}

type RetryProgress struct {
	ProviderID string `json:"provider_id"`
	Endpoint   string `json:"endpoint"`
	Retry      int    `json:"retry"`
	MaxRetries int    `json:"max_retries"`
}

type BalanceSnapshot struct {
	ID           int64           `json:"id"`
	BatchID      string          `json:"batch_id"`
	ProviderID   string          `json:"provider_id"`
	ObservedAt   time.Time       `json:"observed_at"`
	Success      bool            `json:"success"`
	Mode         string          `json:"mode,omitempty"`
	IsValid      *bool           `json:"is_valid,omitempty"`
	PlanName     string          `json:"plan_name,omitempty"`
	Remaining    *float64        `json:"remaining,omitempty"`
	Unlimited    bool            `json:"unlimited"`
	Unit         string          `json:"unit,omitempty"`
	Status       string          `json:"status,omitempty"`
	Usage        json.RawMessage `json:"usage,omitempty"`
	Details      json.RawMessage `json:"details,omitempty"`
	UsageQuery   *UsageQuery     `json:"usage_query,omitempty"`
	Billing      *BillingInfo    `json:"billing,omitempty"`
	BillingError string          `json:"billing_error,omitempty"`
	Error        string          `json:"error,omitempty"`
}

type CheckinSiteSecret struct {
	ID                string
	Origin            string
	Name              string
	ProviderIDs       []string
	ProviderNames     []string
	Enabled           bool
	ProtocolMode      string
	DetectedProtocol  string
	Token             string
	RefreshToken      string
	LastScheduledSlot string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type CheckinSiteView struct {
	ID                     string     `json:"id"`
	Origin                 string     `json:"origin"`
	Name                   string     `json:"name"`
	ProviderIDs            []string   `json:"provider_ids"`
	ProviderNames          []string   `json:"provider_names"`
	Enabled                bool       `json:"enabled"`
	ProtocolMode           string     `json:"protocol_mode"`
	DetectedProtocol       string     `json:"detected_protocol,omitempty"`
	TokenConfigured        bool       `json:"token_configured"`
	TokenHint              string     `json:"token_hint,omitempty"`
	RefreshTokenConfigured bool       `json:"refresh_token_configured"`
	RefreshTokenHint       string     `json:"refresh_token_hint,omitempty"`
	LastStatus             string     `json:"last_status,omitempty"`
	LastMessage            string     `json:"last_message,omitempty"`
	LastReward             *float64   `json:"last_reward,omitempty"`
	LastUnit               string     `json:"last_unit,omitempty"`
	LastCheckinAt          *time.Time `json:"last_checkin_at,omitempty"`
	LastScheduledSlot      string     `json:"last_scheduled_slot,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

type CheckinSiteUpdate struct {
	SiteID       string  `json:"site_id"`
	Enabled      *bool   `json:"enabled,omitempty"`
	ProtocolMode *string `json:"protocol_mode,omitempty"`
	Token        *string `json:"token,omitempty"`
	RefreshToken *string `json:"refresh_token,omitempty"`
}

type CheckinLogEntry struct {
	ID         int64     `json:"id"`
	BatchID    string    `json:"batch_id"`
	SiteID     string    `json:"site_id"`
	SiteOrigin string    `json:"site_origin,omitempty"`
	SiteName   string    `json:"site_name,omitempty"`
	Trigger    string    `json:"trigger"`
	Protocol   string    `json:"protocol,omitempty"`
	Status     string    `json:"status"`
	Reward     *float64  `json:"reward,omitempty"`
	Unit       string    `json:"unit,omitempty"`
	Message    string    `json:"message,omitempty"`
	Error      string    `json:"error,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

type CheckinBatchStatus struct {
	ID         string     `json:"id"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Total      int        `json:"total"`
	Completed  int        `json:"completed"`
	Succeeded  int        `json:"succeeded"`
	Failed     int        `json:"failed"`
}

type CheckinResult struct {
	SiteID           string
	Protocol         string
	DetectedProtocol string
	Status           string
	Reward           *float64
	Unit             string
	Message          string
	Error            string
	ObservedAt       time.Time
}

type StateResponse struct {
	Version           string              `json:"version"`
	DataDir           string              `json:"data_dir"`
	Settings          SettingsView        `json:"settings"`
	Providers         []ProviderView      `json:"providers"`
	ActiveBatch       *BatchStatus        `json:"active_batch,omitempty"`
	LatestBatch       *BatchStatus        `json:"latest_batch,omitempty"`
	CheckinSites      []CheckinSiteView   `json:"checkin_sites"`
	ActiveCheckin     *CheckinBatchStatus `json:"active_checkin,omitempty"`
	LatestCheckinLogs []CheckinLogEntry   `json:"latest_checkin_logs,omitempty"`
}

func newUUID() (string, error) {
	var value [16]byte
	if _, errRead := rand.Read(value[:]); errRead != nil {
		return "", fmt.Errorf("generate UUID: %w", errRead)
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := make([]byte, 36)
	hex.Encode(encoded[0:8], value[0:4])
	encoded[8] = '-'
	hex.Encode(encoded[9:13], value[4:6])
	encoded[13] = '-'
	hex.Encode(encoded[14:18], value[6:8])
	encoded[18] = '-'
	hex.Encode(encoded[19:23], value[8:10])
	encoded[23] = '-'
	hex.Encode(encoded[24:36], value[10:16])
	return string(encoded), nil
}
