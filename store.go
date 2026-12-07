package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	databaseFileName     = "sub2api-hub.db"
	timeFormat           = time.RFC3339Nano
	currentSchemaVersion = 9
)

type store struct {
	db      *sql.DB
	cipher  *secretCipher
	dataDir string
}

func openStore(dataDir string) (*store, error) {
	return openStoreAt(dataDir, time.Now())
}

func openStoreAt(dataDir string, now time.Time) (*store, error) {
	dataDir = filepath.Clean(strings.TrimSpace(dataDir))
	if dataDir == "." || dataDir == "" {
		return nil, errors.New("data directory is required")
	}
	if errMkdir := os.MkdirAll(dataDir, 0o700); errMkdir != nil {
		return nil, fmt.Errorf("create data directory: %w", errMkdir)
	}
	if errChmod := os.Chmod(dataDir, 0o700); errChmod != nil {
		return nil, fmt.Errorf("protect data directory: %w", errChmod)
	}

	secret, errSecret := loadOrCreateSecretCipher(dataDir)
	if errSecret != nil {
		return nil, errSecret
	}
	db, errOpen := sql.Open("sqlite", filepath.Join(dataDir, databaseFileName))
	if errOpen != nil {
		return nil, fmt.Errorf("open SQLite database: %w", errOpen)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &store{db: db, cipher: secret, dataDir: dataDir}
	if errInit := s.initialize(now); errInit != nil {
		_ = db.Close()
		return nil, errInit
	}
	return s, nil
}

func (s *store) initialize(now time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, statement := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA busy_timeout = 5000",
	} {
		if _, errExec := s.db.ExecContext(ctx, statement); errExec != nil {
			return fmt.Errorf("configure SQLite: %w", errExec)
		}
	}
	var schemaVersion int
	if errVersion := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schemaVersion); errVersion != nil {
		return fmt.Errorf("read SQLite schema version: %w", errVersion)
	}
	if schemaVersion > currentSchemaVersion {
		return fmt.Errorf("SQLite schema version %d is newer than supported version %d", schemaVersion, currentSchemaVersion)
	}

	tx, errTx := s.db.BeginTx(ctx, nil)
	if errTx != nil {
		return fmt.Errorf("begin schema migration: %w", errTx)
	}
	defer func() { _ = tx.Rollback() }()
	const schema = `
CREATE TABLE IF NOT EXISTS settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    global_proxy_cipher BLOB,
    concurrency INTEGER NOT NULL,
    timeout_seconds INTEGER NOT NULL,
	retry_count INTEGER NOT NULL DEFAULT 0,
    auto_refresh INTEGER NOT NULL,
    refresh_interval_minutes INTEGER NOT NULL,
    usage_days INTEGER NOT NULL DEFAULT 30,
    usage_start_date TEXT NOT NULL DEFAULT '',
    usage_end_date TEXT NOT NULL DEFAULT '',
    usage_timezone TEXT NOT NULL DEFAULT '',
    cleanup_auto_enabled INTEGER NOT NULL DEFAULT 0,
    cleanup_hour INTEGER NOT NULL DEFAULT 3,
    cleanup_days INTEGER NOT NULL DEFAULT 30,
    cleanup_timezone TEXT NOT NULL DEFAULT '',
    cleanup_provider_ids TEXT NOT NULL DEFAULT '[]',
    checkin_auto_enabled INTEGER NOT NULL DEFAULT 0,
    checkin_schedule_times TEXT NOT NULL DEFAULT '["08:30","12:05"]',
    checkin_schedule_start TEXT NOT NULL DEFAULT '` + defaultCheckinScheduleStart + `',
    checkin_schedule_end TEXT NOT NULL DEFAULT '` + defaultCheckinScheduleEnd + `',
    checkin_timezone TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS providers (
    id TEXT PRIMARY KEY,
    source_type TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    name TEXT NOT NULL,
    base_url TEXT NOT NULL,
    api_key_cipher BLOB NOT NULL,
    api_key_fingerprint TEXT NOT NULL,
    proxy_cipher BLOB,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(source_type, source_ref)
);
CREATE TABLE IF NOT EXISTS refresh_batches (
    id TEXT PRIMARY KEY,
    trigger_type TEXT NOT NULL,
    status TEXT NOT NULL,
    started_at TEXT NOT NULL,
    finished_at TEXT,
    total INTEGER NOT NULL,
    succeeded INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS balance_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id TEXT NOT NULL REFERENCES refresh_batches(id) ON DELETE CASCADE,
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    observed_at TEXT NOT NULL,
    success INTEGER NOT NULL,
    mode TEXT NOT NULL DEFAULT '',
    is_valid INTEGER,
    plan_name TEXT NOT NULL DEFAULT '',
    remaining REAL,
    unlimited INTEGER NOT NULL DEFAULT 0,
    unit TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    usage_json BLOB,
    details_json BLOB,
    usage_query_json BLOB,
    billing_json BLOB,
    billing_error TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS checkin_sites (
    id TEXT PRIMARY KEY,
    origin TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 0,
    protocol_mode TEXT NOT NULL DEFAULT 'auto',
    detected_protocol TEXT NOT NULL DEFAULT '',
    token_cipher BLOB,
    token_fingerprint TEXT NOT NULL DEFAULT '',
    refresh_token_cipher BLOB,
    refresh_token_fingerprint TEXT NOT NULL DEFAULT '',
    last_status TEXT NOT NULL DEFAULT '',
    last_message TEXT NOT NULL DEFAULT '',
    last_reward REAL,
    last_unit TEXT NOT NULL DEFAULT '',
    last_checkin_at TEXT,
    last_scheduled_slot TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS checkin_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id TEXT NOT NULL,
    site_id TEXT NOT NULL REFERENCES checkin_sites(id) ON DELETE CASCADE,
    trigger_type TEXT NOT NULL,
    protocol TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    reward REAL,
    unit TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    observed_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_balance_history_provider_id_id
    ON balance_history(provider_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_balance_history_batch_id
    ON balance_history(batch_id);
CREATE INDEX IF NOT EXISTS idx_checkin_logs_site_id_id
    ON checkin_logs(site_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_checkin_logs_id
    ON checkin_logs(id DESC);
CREATE TABLE IF NOT EXISTS checkin_daily (
    local_date TEXT PRIMARY KEY,
    plan_key TEXT NOT NULL DEFAULT '',
    planned_minute TEXT NOT NULL DEFAULT '',
    auto_consumed INTEGER NOT NULL DEFAULT 0,
    auto_triggered_at TEXT
);
INSERT OR IGNORE INTO settings (
    id, concurrency, timeout_seconds, auto_refresh,
    refresh_interval_minutes, updated_at
) VALUES (1, 4, 15, 0, 60, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
`
	if _, errSchema := tx.ExecContext(ctx, schema); errSchema != nil {
		return fmt.Errorf("initialize SQLite schema: %w", errSchema)
	}
	migrations := []struct {
		table     string
		column    string
		statement string
	}{
		{table: "balance_history", column: "details_json", statement: "ALTER TABLE balance_history ADD COLUMN details_json BLOB"},
		{table: "settings", column: "usage_days", statement: "ALTER TABLE settings ADD COLUMN usage_days INTEGER NOT NULL DEFAULT 30"},
		{table: "settings", column: "usage_start_date", statement: "ALTER TABLE settings ADD COLUMN usage_start_date TEXT NOT NULL DEFAULT ''"},
		{table: "settings", column: "usage_end_date", statement: "ALTER TABLE settings ADD COLUMN usage_end_date TEXT NOT NULL DEFAULT ''"},
		{table: "settings", column: "usage_timezone", statement: "ALTER TABLE settings ADD COLUMN usage_timezone TEXT NOT NULL DEFAULT ''"},
		{table: "settings", column: "cleanup_auto_enabled", statement: "ALTER TABLE settings ADD COLUMN cleanup_auto_enabled INTEGER NOT NULL DEFAULT 0"},
		{table: "settings", column: "cleanup_hour", statement: "ALTER TABLE settings ADD COLUMN cleanup_hour INTEGER NOT NULL DEFAULT 3"},
		{table: "settings", column: "cleanup_days", statement: "ALTER TABLE settings ADD COLUMN cleanup_days INTEGER NOT NULL DEFAULT 30"},
		{table: "settings", column: "cleanup_timezone", statement: "ALTER TABLE settings ADD COLUMN cleanup_timezone TEXT NOT NULL DEFAULT ''"},
		{table: "settings", column: "cleanup_provider_ids", statement: "ALTER TABLE settings ADD COLUMN cleanup_provider_ids TEXT NOT NULL DEFAULT '[]'"},
		{table: "settings", column: "retry_count", statement: "ALTER TABLE settings ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0"},
		{table: "settings", column: "checkin_auto_enabled", statement: "ALTER TABLE settings ADD COLUMN checkin_auto_enabled INTEGER NOT NULL DEFAULT 0"},
		{table: "settings", column: "checkin_schedule_times", statement: `ALTER TABLE settings ADD COLUMN checkin_schedule_times TEXT NOT NULL DEFAULT '["08:30","12:05"]'`},
		{table: "settings", column: "checkin_schedule_start", statement: "ALTER TABLE settings ADD COLUMN checkin_schedule_start TEXT NOT NULL DEFAULT '08:00'"},
		{table: "settings", column: "checkin_schedule_end", statement: "ALTER TABLE settings ADD COLUMN checkin_schedule_end TEXT NOT NULL DEFAULT '11:00'"},
		{table: "settings", column: "checkin_timezone", statement: "ALTER TABLE settings ADD COLUMN checkin_timezone TEXT NOT NULL DEFAULT ''"},
		{table: "balance_history", column: "usage_query_json", statement: "ALTER TABLE balance_history ADD COLUMN usage_query_json BLOB"},
		{table: "balance_history", column: "billing_json", statement: "ALTER TABLE balance_history ADD COLUMN billing_json BLOB"},
		{table: "balance_history", column: "billing_error", statement: "ALTER TABLE balance_history ADD COLUMN billing_error TEXT NOT NULL DEFAULT ''"},
		{table: "checkin_sites", column: "refresh_token_cipher", statement: "ALTER TABLE checkin_sites ADD COLUMN refresh_token_cipher BLOB"},
		{table: "checkin_sites", column: "refresh_token_fingerprint", statement: "ALTER TABLE checkin_sites ADD COLUMN refresh_token_fingerprint TEXT NOT NULL DEFAULT ''"},
		{table: "checkin_daily", column: "auto_triggered_at", statement: "ALTER TABLE checkin_daily ADD COLUMN auto_triggered_at TEXT"},
	}
	for _, migration := range migrations {
		hasColumn, errColumn := tableHasColumn(ctx, tx, migration.table, migration.column)
		if errColumn != nil {
			return errColumn
		}
		if hasColumn {
			continue
		}
		if _, errAlter := tx.ExecContext(ctx, migration.statement); errAlter != nil {
			return fmt.Errorf("migrate SQLite schema to version %d: %w", currentSchemaVersion, errAlter)
		}
	}
	if schemaVersion < 8 {
		var settings Settings
		if err := tx.QueryRowContext(ctx, `SELECT checkin_timezone, cleanup_timezone, usage_timezone FROM settings WHERE id=1`).Scan(&settings.CheckinTimezone, &settings.CleanupTimezone, &settings.UsageTimezone); err != nil {
			return fmt.Errorf("read legacy check-in timezone: %w", err)
		}
		loc := resolveCheckinLocation(settings)
		day := now.In(loc).Format(time.DateOnly)
		rows, err := tx.QueryContext(ctx, "SELECT observed_at FROM checkin_logs WHERE trigger_type='auto'")
		if err != nil {
			return fmt.Errorf("read legacy automatic check-ins: %w", err)
		}
		consumed := false
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			if observed, err := time.Parse(timeFormat, raw); err == nil && observed.In(loc).Format(time.DateOnly) == day {
				consumed = true
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO checkin_daily(local_date,auto_consumed) VALUES(?,?)", day, boolInt(consumed)); err != nil {
			return err
		}
	}
	if err := syncCheckinSitesTx(ctx, tx, now.UTC().Format(timeFormat)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", currentSchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func tableHasColumn(ctx context.Context, db rowsQuerier, table, column string) (bool, error) {
	rows, errQuery := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if errQuery != nil {
		return false, fmt.Errorf("read %s schema: %w", table, errQuery)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid, notNull, primaryKey int
			name, columnType         string
			defaultValue             any
		)
		if errScan := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); errScan != nil {
			return false, fmt.Errorf("scan %s schema: %w", table, errScan)
		}
		if name == column {
			return true, nil
		}
	}
	if errRows := rows.Err(); errRows != nil {
		return false, fmt.Errorf("iterate %s schema: %w", table, errRows)
	}
	return false, nil
}

func (s *store) close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

type settingsQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *store) settings(ctx context.Context) (Settings, error) { return s.readSettings(ctx, s.db) }

func (s *store) readSettings(ctx context.Context, db settingsQuerier) (Settings, error) {
	return scanSettings(db.QueryRowContext(ctx, `
SELECT global_proxy_cipher, concurrency, timeout_seconds, retry_count, auto_refresh,
       refresh_interval_minutes, usage_days, usage_start_date, usage_end_date,
       usage_timezone, cleanup_auto_enabled, cleanup_hour, cleanup_days,
       cleanup_timezone, cleanup_provider_ids,
       checkin_auto_enabled, checkin_schedule_start, checkin_schedule_end, checkin_timezone, updated_at
FROM settings WHERE id = 1`), s.cipher)
}

func scanSettings(row *sql.Row, secret *secretCipher) (Settings, error) {
	var (
		out                Settings
		proxy              []byte
		auto               int
		cleanupAuto        int
		cleanupProviderIDs string
		checkinAuto        int
		updatedRaw         string
	)
	if errScan := row.Scan(&proxy, &out.Concurrency, &out.TimeoutSeconds, &out.RetryCount, &auto, &out.RefreshIntervalMinutes,
		&out.UsageDays, &out.UsageStartDate, &out.UsageEndDate, &out.UsageTimezone, &cleanupAuto, &out.CleanupHour,
		&out.CleanupDays, &out.CleanupTimezone, &cleanupProviderIDs,
		&checkinAuto, &out.CheckinScheduleStart, &out.CheckinScheduleEnd, &out.CheckinTimezone, &updatedRaw); errScan != nil {
		return Settings{}, fmt.Errorf("read settings: %w", errScan)
	}
	if len(proxy) > 0 {
		value, errDecrypt := secret.decrypt(proxy, "settings:global-proxy")
		if errDecrypt != nil {
			return Settings{}, fmt.Errorf("decrypt global proxy: %w", errDecrypt)
		}
		out.GlobalProxy = value
	}
	out.AutoRefresh = auto != 0
	out.CleanupAutoEnabled = cleanupAuto != 0
	out.CheckinAutoEnabled = checkinAuto != 0
	if strings.TrimSpace(cleanupProviderIDs) != "" {
		if errJSON := json.Unmarshal([]byte(cleanupProviderIDs), &out.CleanupProviderIDs); errJSON != nil {
			return Settings{}, fmt.Errorf("decode cleanup provider IDs: %w", errJSON)
		}
	}
	if out.CleanupHour == 0 && out.CleanupDays == 0 {
		out.CleanupHour = defaultCleanupHour
		out.CleanupDays = defaultCleanupDays
	}
	updated, errTime := time.Parse(timeFormat, updatedRaw)
	if errTime != nil {
		return Settings{}, fmt.Errorf("parse settings timestamp: %w", errTime)
	}
	out.UpdatedAt = updated
	return out, nil
}

func (s *store) updateSettings(ctx context.Context, update SettingsUpdate, now time.Time) (Settings, checkinDayPlan, error) {
	if err := validateSettingsUpdate(&update); err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, errCurrent := s.readSettings(ctx, tx)
	if errCurrent != nil {
		return Settings{}, checkinDayPlan{}, errCurrent
	}
	oldKey := checkinPlanKey(current)
	if update.Concurrency != nil {
		current.Concurrency = *update.Concurrency
	}
	if update.TimeoutSeconds != nil {
		current.TimeoutSeconds = *update.TimeoutSeconds
	}
	if update.RetryCount != nil {
		current.RetryCount = *update.RetryCount
	}
	if update.AutoRefresh != nil {
		current.AutoRefresh = *update.AutoRefresh
	}
	if update.RefreshIntervalMinutes != nil {
		current.RefreshIntervalMinutes = *update.RefreshIntervalMinutes
	}
	if update.UsageDays != nil {
		current.UsageDays = *update.UsageDays
	}
	if update.UsageStartDate != nil {
		current.UsageStartDate = strings.TrimSpace(*update.UsageStartDate)
	}
	if update.UsageEndDate != nil {
		current.UsageEndDate = strings.TrimSpace(*update.UsageEndDate)
	}
	if update.UsageTimezone != nil {
		current.UsageTimezone = strings.TrimSpace(*update.UsageTimezone)
	}
	if update.CleanupAutoEnabled != nil {
		current.CleanupAutoEnabled = *update.CleanupAutoEnabled
	}
	if update.CleanupHour != nil {
		current.CleanupHour = *update.CleanupHour
	}
	if update.CleanupDays != nil {
		current.CleanupDays = *update.CleanupDays
	}
	if update.CleanupTimezone != nil {
		current.CleanupTimezone = strings.TrimSpace(*update.CleanupTimezone)
	}
	if update.CleanupProviderIDs != nil {
		current.CleanupProviderIDs = append([]string(nil), (*update.CleanupProviderIDs)...)
	}
	if update.CheckinAutoEnabled != nil {
		current.CheckinAutoEnabled = *update.CheckinAutoEnabled
	}
	if update.CheckinScheduleStart != nil {
		current.CheckinScheduleStart = *update.CheckinScheduleStart
	}
	if update.CheckinScheduleEnd != nil {
		current.CheckinScheduleEnd = *update.CheckinScheduleEnd
	}
	if current.CheckinScheduleStart > current.CheckinScheduleEnd {
		return Settings{}, checkinDayPlan{}, errors.New("checkin_schedule_start must not exceed checkin_schedule_end")
	}
	if update.CheckinTimezone != nil {
		current.CheckinTimezone = strings.TrimSpace(*update.CheckinTimezone)
	}
	if update.GlobalProxy != nil {
		current.GlobalProxy = strings.TrimSpace(*update.GlobalProxy)
	}
	if errValidate := validateUsageDateRange(current.UsageStartDate, current.UsageEndDate); errValidate != nil {
		return Settings{}, checkinDayPlan{}, errValidate
	}

	var proxyCipher []byte
	if current.GlobalProxy != "" {
		var errEncrypt error
		proxyCipher, errEncrypt = s.cipher.encrypt(current.GlobalProxy, "settings:global-proxy")
		if errEncrypt != nil {
			return Settings{}, checkinDayPlan{}, fmt.Errorf("encrypt global proxy: %w", errEncrypt)
		}
	}
	current.UpdatedAt = now.UTC()
	providerIDsJSON, errProviderIDs := json.Marshal(current.CleanupProviderIDs)
	if errProviderIDs != nil {
		return Settings{}, checkinDayPlan{}, fmt.Errorf("encode cleanup provider IDs: %w", errProviderIDs)
	}
	_, errUpdate := tx.ExecContext(ctx, `
UPDATE settings
SET global_proxy_cipher = ?, concurrency = ?, timeout_seconds = ?, retry_count = ?, auto_refresh = ?,
    refresh_interval_minutes = ?, usage_days = ?, usage_start_date = ?, usage_end_date = ?,
    usage_timezone = ?, cleanup_auto_enabled = ?, cleanup_hour = ?, cleanup_days = ?,
    cleanup_timezone = ?, cleanup_provider_ids = ?,
    checkin_auto_enabled = ?, checkin_schedule_start = ?, checkin_schedule_end = ?, checkin_timezone = ?, updated_at = ?
WHERE id = 1`, proxyCipher, current.Concurrency, current.TimeoutSeconds, current.RetryCount, boolInt(current.AutoRefresh),
		current.RefreshIntervalMinutes, current.UsageDays, current.UsageStartDate, current.UsageEndDate,
		current.UsageTimezone, boolInt(current.CleanupAutoEnabled), current.CleanupHour, current.CleanupDays,
		current.CleanupTimezone, string(providerIDsJSON),
		boolInt(current.CheckinAutoEnabled), current.CheckinScheduleStart, current.CheckinScheduleEnd, current.CheckinTimezone, current.UpdatedAt.Format(timeFormat))
	if errUpdate != nil {
		return Settings{}, checkinDayPlan{}, fmt.Errorf("update settings: %w", errUpdate)
	}
	plan, err := checkinPlanTx(ctx, tx, current, now, oldKey != checkinPlanKey(current))
	if err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	if err = checkinTriggerTimesTx(ctx, tx, current, &plan); err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	if err = tx.Commit(); err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	return current, plan, nil
}

type checkinDayPlan struct {
	Date, Key, Minute                         string
	Consumed                                  bool
	TodayAutoTriggeredAt, LastAutoTriggeredAt *time.Time
}

func checkinPlanKey(settings Settings) string {
	return resolveCheckinLocation(settings).String() + "|" + settings.CheckinScheduleStart + "|" + settings.CheckinScheduleEnd
}

func checkinPlanTx(ctx context.Context, tx *sql.Tx, settings Settings, now time.Time, changed bool) (checkinDayPlan, error) {
	local := now.In(resolveCheckinLocation(settings))
	plan := checkinDayPlan{Date: local.Format(time.DateOnly)}
	err := tx.QueryRowContext(ctx, `SELECT plan_key, planned_minute, auto_consumed FROM checkin_daily WHERE local_date=?`, plan.Date).Scan(&plan.Key, &plan.Minute, &plan.Consumed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return checkinDayPlan{}, fmt.Errorf("read daily check-in plan: %w", err)
	}
	key := checkinPlanKey(settings)
	if !changed && plan.Key == key {
		return plan, nil
	}
	plan.Key, plan.Minute = key, ""
	start, end := settings.CheckinScheduleStart, settings.CheckinScheduleEnd
	clock := local.Format("15:04")
	if !plan.Consumed && (!changed || clock < end) {
		if changed {
			wall, _ := time.Parse("15:04", clock)
			start = max(start, wall.Add(time.Minute).Format("15:04"))
		}
		plan.Minute, err = pickCheckinMinute(realCheckinMinutes(plan.Date, local.Location(), start, end), cryptoCheckinIndex)
		if err != nil {
			return checkinDayPlan{}, fmt.Errorf("draw daily check-in time: %w", err)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO checkin_daily(local_date,plan_key,planned_minute,auto_consumed) VALUES(?,?,?,?)
ON CONFLICT(local_date) DO UPDATE SET plan_key=excluded.plan_key, planned_minute=excluded.planned_minute`, plan.Date, plan.Key, plan.Minute, boolInt(plan.Consumed))
	if err != nil {
		return checkinDayPlan{}, fmt.Errorf("write daily check-in plan: %w", err)
	}
	return plan, nil
}

func (s *store) checkinSettingsForDay(ctx context.Context, now time.Time) (Settings, checkinDayPlan, error) {
	return s.readCheckinSettingsForDay(ctx, now, false)
}

func (s *store) readCheckinSettingsForDay(ctx context.Context, now time.Time, includeTriggerTimes bool) (Settings, checkinDayPlan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()
	settings, err := s.readSettings(ctx, tx)
	if err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	plan, err := checkinPlanTx(ctx, tx, settings, now, false)
	if err != nil {
		return Settings{}, checkinDayPlan{}, err
	}
	if includeTriggerTimes {
		if err := checkinTriggerTimesTx(ctx, tx, settings, &plan); err != nil {
			return Settings{}, checkinDayPlan{}, err
		}
	}
	return settings, plan, tx.Commit()
}

func checkinTriggerTimesTx(ctx context.Context, tx *sql.Tx, settings Settings, plan *checkinDayPlan) error {
	var todayRaw, lastRaw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT
(SELECT auto_triggered_at FROM checkin_daily WHERE local_date=? AND auto_consumed=1),
(SELECT MAX(auto_triggered_at) FROM checkin_daily WHERE auto_consumed=1)`, plan.Date).Scan(&todayRaw, &lastRaw); err != nil {
		return fmt.Errorf("read automatic check-in trigger times: %w", err)
	}
	loc := resolveCheckinLocation(settings)
	parsePrecise := func(raw sql.NullString) (*time.Time, error) {
		if !raw.Valid || raw.String == "" {
			return nil, nil
		}
		parsed, err := time.Parse(time.RFC3339, raw.String)
		if err != nil {
			return nil, fmt.Errorf("parse automatic check-in trigger time: %w", err)
		}
		local := parsed.In(loc).Truncate(time.Second)
		return &local, nil
	}
	var err error
	if plan.TodayAutoTriggeredAt, err = parsePrecise(todayRaw); err != nil {
		return err
	}
	if plan.LastAutoTriggeredAt, err = parsePrecise(lastRaw); err != nil {
		return err
	}
	needToday := plan.Consumed && plan.TodayAutoTriggeredAt == nil
	needLast := plan.LastAutoTriggeredAt == nil
	if !needToday && !needLast {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT observed_at FROM checkin_logs WHERE trigger_type='auto' ORDER BY id DESC LIMIT ?`, maxCheckinLogs)
	if err != nil {
		return fmt.Errorf("read legacy automatic check-in times: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		observed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			continue
		}
		local := observed.In(loc).Truncate(time.Second)
		if needLast {
			plan.LastAutoTriggeredAt = &local
			needLast = false
		}
		if needToday && local.Format(time.DateOnly) == plan.Date {
			plan.TodayAutoTriggeredAt = &local
			needToday = false
		}
		if !needToday && !needLast {
			break
		}
	}
	return rows.Err()
}

type encryptedProvider struct {
	ID             string
	SourceType     string
	SourceRef      string
	Name           string
	BaseURL        string
	APIKeyCipher   []byte
	KeyFingerprint string
	ProxyCipher    []byte
	CreatedAt      string
	UpdatedAt      string
}

func (s *store) replaceProviders(ctx context.Context, inputs []ProviderInput) ([]ProviderView, error) {
	tx, errBegin := s.db.BeginTx(ctx, nil)
	if errBegin != nil {
		return nil, fmt.Errorf("begin provider update: %w", errBegin)
	}
	defer func() { _ = tx.Rollback() }()

	existing, errExisting := loadEncryptedProviders(ctx, tx)
	if errExisting != nil {
		return nil, errExisting
	}
	byID := make(map[string]encryptedProvider, len(existing))
	bySource := make(map[string]encryptedProvider, len(existing))
	for _, item := range existing {
		byID[item.ID] = item
		bySource[providerSourceKey(item.SourceType, item.SourceRef)] = item
	}

	now := time.Now().UTC().Format(timeFormat)
	kept := make([]string, 0, len(inputs))
	seenSources := make(map[string]struct{}, len(inputs))
	for _, input := range inputs {
		sourceKey := providerSourceKey(input.SourceType, input.SourceRef)
		if _, duplicate := seenSources[sourceKey]; duplicate {
			return nil, fmt.Errorf("duplicate provider source %q", sourceKey)
		}
		seenSources[sourceKey] = struct{}{}

		current, found := bySource[sourceKey]
		if input.ID != "" {
			byInputID, idFound := byID[input.ID]
			if idFound {
				if providerSourceKey(byInputID.SourceType, byInputID.SourceRef) != sourceKey {
					return nil, fmt.Errorf("provider %q source cannot be changed", input.ID)
				}
				current, found = byInputID, true
			} else if found && current.ID != input.ID {
				return nil, fmt.Errorf("provider source %q already exists", sourceKey)
			}
		}

		id := current.ID
		createdAt := current.CreatedAt
		if !found {
			var errID error
			id, errID = newUUID()
			if errID != nil {
				return nil, errID
			}
			createdAt = now
		}

		apiKeyCipher := current.APIKeyCipher
		fingerprint := current.KeyFingerprint
		if input.APIKey != "" {
			var errEncrypt error
			apiKeyCipher, errEncrypt = s.cipher.encrypt(input.APIKey, providerAAD(id, "api-key"))
			if errEncrypt != nil {
				return nil, fmt.Errorf("encrypt API key for %q: %w", input.Name, errEncrypt)
			}
			fingerprint = s.cipher.fingerprint(input.APIKey)
		}
		if len(apiKeyCipher) == 0 {
			return nil, fmt.Errorf("API key is required for provider %q", input.Name)
		}

		proxyCipher := current.ProxyCipher
		if input.ProxyURL != nil {
			proxyCipher = nil
			if value := strings.TrimSpace(*input.ProxyURL); value != "" {
				var errEncrypt error
				proxyCipher, errEncrypt = s.cipher.encrypt(value, providerAAD(id, "proxy"))
				if errEncrypt != nil {
					return nil, fmt.Errorf("encrypt proxy for %q: %w", input.Name, errEncrypt)
				}
			}
		}

		_, errUpsert := tx.ExecContext(ctx, `
INSERT INTO providers (
    id, source_type, source_ref, name, base_url, api_key_cipher,
    api_key_fingerprint, proxy_cipher, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    name = excluded.name,
    base_url = excluded.base_url,
    api_key_cipher = excluded.api_key_cipher,
    api_key_fingerprint = excluded.api_key_fingerprint,
    proxy_cipher = excluded.proxy_cipher,
    updated_at = excluded.updated_at`,
			id, input.SourceType, input.SourceRef, input.Name, input.BaseURL,
			apiKeyCipher, fingerprint, proxyCipher, createdAt, now)
		if errUpsert != nil {
			return nil, fmt.Errorf("save provider %q: %w", input.Name, errUpsert)
		}
		kept = append(kept, id)
	}

	if errDelete := deleteProvidersExcept(ctx, tx, kept); errDelete != nil {
		return nil, errDelete
	}
	if errSync := syncCheckinSitesTx(ctx, tx, now); errSync != nil {
		return nil, errSync
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return nil, fmt.Errorf("commit provider update: %w", errCommit)
	}
	return s.providerViews(ctx)
}

func (s *store) syncProviderNames(ctx context.Context, updates []ProviderNameUpdate) ([]ProviderView, error) {
	if len(updates) == 0 {
		return s.providerViews(ctx)
	}
	now := time.Now().UTC().Format(timeFormat)
	tx, errTx := s.db.BeginTx(ctx, nil)
	if errTx != nil {
		return nil, fmt.Errorf("begin provider name sync: %w", errTx)
	}
	defer func() { _ = tx.Rollback() }()

	for _, item := range updates {
		var errExec error
		if item.ExpectedName != "" {
			_, errExec = tx.ExecContext(ctx,
				`UPDATE providers SET name = ?, updated_at = ? WHERE id = ? AND name = ? AND name != ?`,
				item.Name, now, item.ID, item.ExpectedName, item.Name,
			)
		} else {
			_, errExec = tx.ExecContext(ctx,
				`UPDATE providers SET name = ?, updated_at = ? WHERE id = ? AND name != ?`,
				item.Name, now, item.ID, item.Name,
			)
		}
		if errExec != nil {
			return nil, fmt.Errorf("sync provider name %q: %w", item.ID, errExec)
		}
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return nil, fmt.Errorf("commit provider name sync: %w", errCommit)
	}
	return s.providerViews(ctx)
}

func loadEncryptedProviders(ctx context.Context, tx *sql.Tx) ([]encryptedProvider, error) {
	rows, errQuery := tx.QueryContext(ctx, `
SELECT id, source_type, source_ref, name, base_url, api_key_cipher,
       api_key_fingerprint, proxy_cipher, created_at, updated_at
FROM providers`)
	if errQuery != nil {
		return nil, fmt.Errorf("query providers: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	var out []encryptedProvider
	for rows.Next() {
		var item encryptedProvider
		if errScan := rows.Scan(&item.ID, &item.SourceType, &item.SourceRef, &item.Name, &item.BaseURL,
			&item.APIKeyCipher, &item.KeyFingerprint, &item.ProxyCipher, &item.CreatedAt, &item.UpdatedAt); errScan != nil {
			return nil, fmt.Errorf("scan provider: %w", errScan)
		}
		out = append(out, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate providers: %w", errRows)
	}
	return out, nil
}

func deleteProvidersExcept(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		if _, errDelete := tx.ExecContext(ctx, "DELETE FROM providers"); errDelete != nil {
			return fmt.Errorf("delete providers: %w", errDelete)
		}
		return nil
	}
	args := make([]any, len(ids))
	marks := make([]string, len(ids))
	for i, id := range ids {
		args[i] = id
		marks[i] = "?"
	}
	query := "DELETE FROM providers WHERE id NOT IN (" + strings.Join(marks, ",") + ")"
	if _, errDelete := tx.ExecContext(ctx, query, args...); errDelete != nil {
		return fmt.Errorf("delete unselected providers: %w", errDelete)
	}
	return nil
}

func (s *store) providerSecrets(ctx context.Context, ids []string) ([]ProviderSecret, error) {
	query := `
SELECT id, source_type, source_ref, name, base_url, api_key_cipher,
       proxy_cipher, created_at, updated_at
FROM providers`
	var args []any
	if len(ids) > 0 {
		marks := make([]string, len(ids))
		args = make([]any, len(ids))
		for i, id := range ids {
			marks[i] = "?"
			args[i] = id
		}
		query += " WHERE id IN (" + strings.Join(marks, ",") + ")"
	}
	query += " ORDER BY name COLLATE NOCASE, id"
	rows, errQuery := s.db.QueryContext(ctx, query, args...)
	if errQuery != nil {
		return nil, fmt.Errorf("query provider secrets: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()

	var out []ProviderSecret
	for rows.Next() {
		var (
			item                   ProviderSecret
			apiKeyCipher, proxy    []byte
			createdRaw, updatedRaw string
		)
		if errScan := rows.Scan(&item.ID, &item.SourceType, &item.SourceRef, &item.Name, &item.BaseURL,
			&apiKeyCipher, &proxy, &createdRaw, &updatedRaw); errScan != nil {
			return nil, fmt.Errorf("scan provider secret: %w", errScan)
		}
		apiKey, errAPIKey := s.cipher.decrypt(apiKeyCipher, providerAAD(item.ID, "api-key"))
		if errAPIKey != nil {
			return nil, fmt.Errorf("decrypt API key for provider %q: %w", item.ID, errAPIKey)
		}
		item.APIKey = apiKey
		if len(proxy) > 0 {
			proxyURL, errProxy := s.cipher.decrypt(proxy, providerAAD(item.ID, "proxy"))
			if errProxy != nil {
				return nil, fmt.Errorf("decrypt proxy for provider %q: %w", item.ID, errProxy)
			}
			item.ProxyURL = proxyURL
		}
		created, errCreated := time.Parse(timeFormat, createdRaw)
		if errCreated != nil {
			return nil, fmt.Errorf("parse provider creation time: %w", errCreated)
		}
		updated, errUpdated := time.Parse(timeFormat, updatedRaw)
		if errUpdated != nil {
			return nil, fmt.Errorf("parse provider update time: %w", errUpdated)
		}
		item.CreatedAt, item.UpdatedAt = created, updated
		out = append(out, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate provider secrets: %w", errRows)
	}
	if len(ids) > 0 && len(out) != len(ids) {
		return nil, errors.New("one or more providers do not exist")
	}
	return out, nil
}

func (s *store) providerViews(ctx context.Context) ([]ProviderView, error) {
	providers, errProviders := s.providerSecrets(ctx, nil)
	if errProviders != nil {
		return nil, errProviders
	}
	views := make([]ProviderView, 0, len(providers))
	for _, item := range providers {
		latest, errLatest := s.latestSnapshot(ctx, item.ID)
		if errLatest != nil {
			return nil, errLatest
		}
		siteOrigin, errOrigin := normalizeSiteOrigin(item.BaseURL)
		if errOrigin != nil {
			siteOrigin = ""
		}
		views = append(views, ProviderView{
			ID:              item.ID,
			SourceType:      item.SourceType,
			SourceRef:       item.SourceRef,
			Name:            item.Name,
			BaseURL:         item.BaseURL,
			SiteOrigin:      siteOrigin,
			KeyHint:         keyHint(item.APIKey),
			ProxyConfigured: item.ProxyURL != "",
			ProxyHint:       proxyHint(item.ProxyURL),
			CreatedAt:       item.CreatedAt,
			UpdatedAt:       item.UpdatedAt,
			Latest:          latest,
		})
	}
	return views, nil
}

func (s *store) createBatch(ctx context.Context, batch BatchStatus) error {
	_, errInsert := s.db.ExecContext(ctx, `
INSERT INTO refresh_batches (id, trigger_type, status, started_at, total, succeeded, failed)
VALUES (?, ?, ?, ?, ?, 0, 0)`, batch.ID, batch.Trigger, batch.Status, batch.StartedAt.Format(timeFormat), batch.Total)
	if errInsert != nil {
		return fmt.Errorf("create refresh batch: %w", errInsert)
	}
	return nil
}

func (s *store) saveSnapshot(ctx context.Context, value BalanceSnapshot) error {
	var usageQueryJSON, billingJSON []byte
	var errJSON error
	if value.UsageQuery != nil {
		usageQueryJSON, errJSON = json.Marshal(value.UsageQuery)
		if errJSON != nil {
			return fmt.Errorf("encode usage query: %w", errJSON)
		}
	}
	if value.Billing != nil {
		billingJSON, errJSON = json.Marshal(value.Billing)
		if errJSON != nil {
			return fmt.Errorf("encode billing information: %w", errJSON)
		}
	}
	_, errInsert := s.db.ExecContext(ctx, `
INSERT INTO balance_history (
    batch_id, provider_id, observed_at, success, mode, is_valid, plan_name,
    remaining, unlimited, unit, status, usage_json, details_json, usage_query_json,
    billing_json, billing_error, error
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		value.BatchID, value.ProviderID, value.ObservedAt.Format(timeFormat), boolInt(value.Success), value.Mode,
		nullableBool(value.IsValid), value.PlanName, nullableFloat(value.Remaining), boolInt(value.Unlimited),
		value.Unit, value.Status, nullableBytes(value.Usage), nullableBytes(value.Details), nullableBytes(usageQueryJSON),
		nullableBytes(billingJSON), value.BillingError, value.Error)
	if errInsert != nil {
		return fmt.Errorf("save balance snapshot: %w", errInsert)
	}
	return nil
}

func (s *store) completeBatch(ctx context.Context, batch BatchStatus) error {
	if batch.FinishedAt == nil {
		return errors.New("finished batch requires a finish time")
	}
	_, errUpdate := s.db.ExecContext(ctx, `
UPDATE refresh_batches
SET status = ?, finished_at = ?, succeeded = ?, failed = ?
WHERE id = ?`, batch.Status, batch.FinishedAt.Format(timeFormat), batch.Succeeded, batch.Failed, batch.ID)
	if errUpdate != nil {
		return fmt.Errorf("complete refresh batch: %w", errUpdate)
	}
	return nil
}

func (s *store) latestBatch(ctx context.Context) (*BatchStatus, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, trigger_type, status, started_at, finished_at, total, succeeded, failed
FROM refresh_batches ORDER BY started_at DESC LIMIT 1`)
	batch, errScan := scanBatch(row)
	if errors.Is(errScan, sql.ErrNoRows) {
		return nil, nil
	}
	if errScan != nil {
		return nil, fmt.Errorf("read latest batch: %w", errScan)
	}
	return &batch, nil
}

func scanBatch(row *sql.Row) (BatchStatus, error) {
	var (
		out         BatchStatus
		startedRaw  string
		finishedRaw sql.NullString
	)
	if errScan := row.Scan(&out.ID, &out.Trigger, &out.Status, &startedRaw, &finishedRaw, &out.Total, &out.Succeeded, &out.Failed); errScan != nil {
		return BatchStatus{}, errScan
	}
	started, errStarted := time.Parse(timeFormat, startedRaw)
	if errStarted != nil {
		return BatchStatus{}, fmt.Errorf("parse batch start time: %w", errStarted)
	}
	out.StartedAt = started
	out.Completed = out.Succeeded + out.Failed
	if finishedRaw.Valid {
		finished, errFinished := time.Parse(timeFormat, finishedRaw.String)
		if errFinished != nil {
			return BatchStatus{}, fmt.Errorf("parse batch finish time: %w", errFinished)
		}
		out.FinishedAt = &finished
	}
	return out, nil
}

func (s *store) latestSnapshot(ctx context.Context, providerID string) (*BalanceSnapshot, error) {
	row := s.db.QueryRowContext(ctx, snapshotSelect+" WHERE provider_id = ? ORDER BY id DESC LIMIT 1", providerID)
	snapshot, errScan := scanSnapshot(row)
	if errors.Is(errScan, sql.ErrNoRows) {
		return nil, nil
	}
	if errScan != nil {
		return nil, fmt.Errorf("read latest balance for provider %q: %w", providerID, errScan)
	}
	return &snapshot, nil
}

func (s *store) history(ctx context.Context, providerID string, limit int, beforeID int64) ([]BalanceSnapshot, error) {
	query := snapshotSelect + " WHERE provider_id = ?"
	args := []any{providerID}
	if beforeID > 0 {
		query += " AND id < ?"
		args = append(args, beforeID)
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, errQuery := s.db.QueryContext(ctx, query, args...)
	if errQuery != nil {
		return nil, fmt.Errorf("query balance history: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	var out []BalanceSnapshot
	for rows.Next() {
		snapshot, errScan := scanSnapshot(rows)
		if errScan != nil {
			return nil, fmt.Errorf("scan balance history: %w", errScan)
		}
		out = append(out, snapshot)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate balance history: %w", errRows)
	}
	return out, nil
}

func (s *store) providerIDs(ctx context.Context) ([]string, error) {
	rows, errQuery := s.db.QueryContext(ctx, "SELECT id FROM providers ORDER BY id")
	if errQuery != nil {
		return nil, fmt.Errorf("query provider IDs: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if errScan := rows.Scan(&id); errScan != nil {
			return nil, fmt.Errorf("scan provider ID: %w", errScan)
		}
		out = append(out, id)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate provider IDs: %w", errRows)
	}
	return out, nil
}

func (s *store) deleteHistory(ctx context.Context, providerIDs []string, before time.Time) (int64, error) {
	if len(providerIDs) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(providerIDs))
	args := make([]any, 0, len(providerIDs)+1)
	for index, id := range providerIDs {
		placeholders[index] = "?"
		args = append(args, id)
	}
	query := "DELETE FROM balance_history WHERE provider_id IN (" + strings.Join(placeholders, ",") + ")"
	if !before.IsZero() {
		args = append(args, before.UTC().Format(timeFormat))
		query += " AND observed_at < ?"
	}
	result, errDelete := s.db.ExecContext(ctx, query, args...)
	if errDelete != nil {
		return 0, fmt.Errorf("delete balance history: %w", errDelete)
	}
	deleted, errRows := result.RowsAffected()
	if errRows != nil {
		return 0, fmt.Errorf("read deleted balance history count: %w", errRows)
	}
	return deleted, nil
}

const snapshotSelect = `
SELECT id, batch_id, provider_id, observed_at, success, mode, is_valid,
       plan_name, remaining, unlimited, unit, status, usage_json, details_json,
       usage_query_json, billing_json, billing_error, error
FROM balance_history`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSnapshot(row rowScanner) (BalanceSnapshot, error) {
	var (
		out         BalanceSnapshot
		observedRaw string
		success     int
		valid       sql.NullInt64
		remaining   sql.NullFloat64
		unlimited   int
		usage       []byte
		details     []byte
		usageQuery  []byte
		billing     []byte
	)
	if errScan := row.Scan(&out.ID, &out.BatchID, &out.ProviderID, &observedRaw, &success, &out.Mode, &valid,
		&out.PlanName, &remaining, &unlimited, &out.Unit, &out.Status, &usage, &details, &usageQuery,
		&billing, &out.BillingError, &out.Error); errScan != nil {
		return BalanceSnapshot{}, errScan
	}
	observed, errTime := time.Parse(timeFormat, observedRaw)
	if errTime != nil {
		return BalanceSnapshot{}, fmt.Errorf("parse snapshot time: %w", errTime)
	}
	out.ObservedAt = observed
	out.Success = success != 0
	out.Unlimited = unlimited != 0
	if valid.Valid {
		value := valid.Int64 != 0
		out.IsValid = &value
	}
	if remaining.Valid {
		value := remaining.Float64
		out.Remaining = &value
	}
	if len(usage) > 0 {
		out.Usage = append(json.RawMessage(nil), usage...)
	}
	if len(details) > 0 {
		out.Details = append(json.RawMessage(nil), details...)
	}
	if len(usageQuery) > 0 {
		var value UsageQuery
		if errJSON := json.Unmarshal(usageQuery, &value); errJSON != nil {
			return BalanceSnapshot{}, fmt.Errorf("decode usage query: %w", errJSON)
		}
		out.UsageQuery = &value
	}
	if len(billing) > 0 {
		var value BillingInfo
		if errJSON := json.Unmarshal(billing, &value); errJSON != nil {
			return BalanceSnapshot{}, fmt.Errorf("decode billing information: %w", errJSON)
		}
		out.Billing = &value
	}
	return out, nil
}

func siteAAD(id, field string) string {
	return "checkin-site:" + id + ":" + field
}

func syncCheckinSitesTx(ctx context.Context, tx *sql.Tx, now string) error {
	rows, errQuery := tx.QueryContext(ctx, `SELECT id, name, base_url FROM providers ORDER BY name COLLATE NOCASE, id`)
	if errQuery != nil {
		return fmt.Errorf("query providers for check-in sync: %w", errQuery)
	}
	type providerBrief struct {
		id      string
		name    string
		baseURL string
	}
	var providers []providerBrief
	for rows.Next() {
		var item providerBrief
		if errScan := rows.Scan(&item.id, &item.name, &item.baseURL); errScan != nil {
			_ = rows.Close()
			return fmt.Errorf("scan provider for check-in sync: %w", errScan)
		}
		providers = append(providers, item)
	}
	if errRows := rows.Err(); errRows != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate providers for check-in sync: %w", errRows)
	}
	_ = rows.Close()

	var originOrder []string
	originNames := make(map[string]string)
	for _, p := range providers {
		origin, errOrigin := normalizeSiteOrigin(p.baseURL)
		if errOrigin != nil {
			continue
		}
		if _, seen := originNames[origin]; !seen {
			originOrder = append(originOrder, origin)
			name := strings.TrimSpace(p.name)
			if name == "" {
				name = origin
			}
			originNames[origin] = name
		}
	}

	siteRows, errSites := tx.QueryContext(ctx, `SELECT id, origin, name FROM checkin_sites`)
	if errSites != nil {
		return fmt.Errorf("query check-in sites: %w", errSites)
	}
	type existingSite struct {
		id     string
		origin string
		name   string
	}
	var existing []existingSite
	existingByOrigin := make(map[string]existingSite)
	for siteRows.Next() {
		var item existingSite
		if errScan := siteRows.Scan(&item.id, &item.origin, &item.name); errScan != nil {
			_ = siteRows.Close()
			return fmt.Errorf("scan check-in site: %w", errScan)
		}
		existing = append(existing, item)
		existingByOrigin[item.origin] = item
	}
	if errRows := siteRows.Err(); errRows != nil {
		_ = siteRows.Close()
		return fmt.Errorf("iterate check-in sites: %w", errRows)
	}
	_ = siteRows.Close()

	for _, site := range existing {
		defaultName, keep := originNames[site.origin]
		if !keep {
			if _, errDel := tx.ExecContext(ctx, `DELETE FROM checkin_sites WHERE id = ?`, site.id); errDel != nil {
				return fmt.Errorf("delete orphaned check-in site %q: %w", site.origin, errDel)
			}
			continue
		}
		if strings.TrimSpace(site.name) == "" && defaultName != "" {
			if _, errUpd := tx.ExecContext(ctx, `UPDATE checkin_sites SET name = ?, updated_at = ? WHERE id = ?`, defaultName, now, site.id); errUpd != nil {
				return fmt.Errorf("update check-in site name %q: %w", site.origin, errUpd)
			}
		}
	}

	for _, origin := range originOrder {
		if _, exists := existingByOrigin[origin]; exists {
			continue
		}
		id, errID := newUUID()
		if errID != nil {
			return errID
		}
		if _, errIns := tx.ExecContext(ctx, `
INSERT INTO checkin_sites (id, origin, name, enabled, protocol_mode, created_at, updated_at)
VALUES (?, ?, ?, 0, ?, ?, ?)`, id, origin, originNames[origin], checkinProtocolAuto, now, now); errIns != nil {
			return fmt.Errorf("create check-in site %q: %w", origin, errIns)
		}
	}
	return nil
}

type originProviderMapping struct {
	ids   []string
	names []string
}

type rowsQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadOriginProviders(ctx context.Context, db rowsQuerier) (map[string]originProviderMapping, error) {
	rows, errQuery := db.QueryContext(ctx, `SELECT id, name, base_url FROM providers ORDER BY name COLLATE NOCASE, id`)
	if errQuery != nil {
		return nil, fmt.Errorf("query providers for origin mapping: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]originProviderMapping)
	for rows.Next() {
		var id, name, baseURL string
		if errScan := rows.Scan(&id, &name, &baseURL); errScan != nil {
			return nil, fmt.Errorf("scan provider origin mapping: %w", errScan)
		}
		origin, errOrigin := normalizeSiteOrigin(baseURL)
		if errOrigin != nil {
			continue
		}
		m := out[origin]
		m.ids = append(m.ids, id)
		m.names = append(m.names, name)
		out[origin] = m
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate provider origin mapping: %w", errRows)
	}
	return out, nil
}

func (s *store) checkinSiteViews(ctx context.Context) ([]CheckinSiteView, error) {
	return s.queryCheckinSiteViews(ctx, nil)
}

func (s *store) queryCheckinSiteViews(ctx context.Context, siteIDs []string) ([]CheckinSiteView, error) {
	originMap, errMap := loadOriginProviders(ctx, s.db)
	if errMap != nil {
		return nil, errMap
	}
	query := `
SELECT id, origin, name, enabled, protocol_mode, detected_protocol, token_cipher, refresh_token_cipher,
       last_status, last_message, last_reward, last_unit, last_checkin_at,
       last_scheduled_slot, created_at, updated_at
FROM checkin_sites`
	var args []any
	if len(siteIDs) > 0 {
		marks := make([]string, len(siteIDs))
		args = make([]any, len(siteIDs))
		for i, id := range siteIDs {
			marks[i] = "?"
			args[i] = id
		}
		query += " WHERE id IN (" + strings.Join(marks, ",") + ")"
	}
	query += " ORDER BY name COLLATE NOCASE, origin"
	rows, errQuery := s.db.QueryContext(ctx, query, args...)
	if errQuery != nil {
		return nil, fmt.Errorf("query check-in site views: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()

	views := make([]CheckinSiteView, 0)
	for rows.Next() {
		var (
			item               CheckinSiteView
			enabled            int
			tokenCipher        []byte
			refreshTokenCipher []byte
			lastReward         sql.NullFloat64
			lastCheckinAt      sql.NullString
			createdRaw         string
			updatedRaw         string
		)
		if errScan := rows.Scan(
			&item.ID, &item.Origin, &item.Name, &enabled, &item.ProtocolMode, &item.DetectedProtocol,
			&tokenCipher, &refreshTokenCipher, &item.LastStatus, &item.LastMessage, &lastReward, &item.LastUnit,
			&lastCheckinAt, &item.LastScheduledSlot, &createdRaw, &updatedRaw,
		); errScan != nil {
			return nil, fmt.Errorf("scan check-in site view: %w", errScan)
		}
		item.Enabled = enabled != 0
		if len(tokenCipher) > 0 {
			token, errDecrypt := s.cipher.decrypt(tokenCipher, siteAAD(item.ID, "checkin-token"))
			if errDecrypt != nil {
				return nil, fmt.Errorf("decrypt check-in token for site %q: %w", item.ID, errDecrypt)
			}
			item.TokenConfigured = true
			item.TokenHint = keyHint(token)
		}
		if len(refreshTokenCipher) > 0 {
			token, errDecrypt := s.cipher.decrypt(refreshTokenCipher, siteAAD(item.ID, "checkin-refresh-token"))
			if errDecrypt != nil {
				return nil, fmt.Errorf("decrypt check-in refresh token for site %q: %w", item.ID, errDecrypt)
			}
			item.RefreshTokenConfigured = true
			item.RefreshTokenHint = keyHint(token)
		}
		if lastReward.Valid {
			val := lastReward.Float64
			item.LastReward = &val
		}
		if lastCheckinAt.Valid && strings.TrimSpace(lastCheckinAt.String) != "" {
			t, errTime := time.Parse(timeFormat, lastCheckinAt.String)
			if errTime != nil {
				return nil, fmt.Errorf("parse check-in timestamp: %w", errTime)
			}
			item.LastCheckinAt = &t
		}
		created, errCreated := time.Parse(timeFormat, createdRaw)
		if errCreated != nil {
			return nil, fmt.Errorf("parse check-in site creation time: %w", errCreated)
		}
		updated, errUpdated := time.Parse(timeFormat, updatedRaw)
		if errUpdated != nil {
			return nil, fmt.Errorf("parse check-in site update time: %w", errUpdated)
		}
		item.CreatedAt = created
		item.UpdatedAt = updated
		mapping := originMap[item.Origin]
		item.ProviderIDs = append([]string(nil), mapping.ids...)
		item.ProviderNames = append([]string(nil), mapping.names...)
		views = append(views, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate check-in site views: %w", errRows)
	}
	return views, nil
}

func (s *store) checkinSiteSecrets(ctx context.Context, tx *sql.Tx, siteIDs []string, trigger string) ([]CheckinSiteSecret, error) {
	originMap, errMap := loadOriginProviders(ctx, tx)
	if errMap != nil {
		return nil, errMap
	}
	query := `
SELECT id, origin, name, enabled, protocol_mode, detected_protocol, token_cipher, refresh_token_cipher,
       last_scheduled_slot, created_at, updated_at
FROM checkin_sites`
	var args []any
	if len(siteIDs) > 0 {
		marks := make([]string, len(siteIDs))
		args = make([]any, len(siteIDs))
		for i, id := range siteIDs {
			marks[i] = "?"
			args[i] = id
		}
		query += " WHERE id IN (" + strings.Join(marks, ",") + ")"
	}
	if len(siteIDs) == 0 {
		query += " WHERE enabled = 1 AND (length(token_cipher) > 0 OR length(refresh_token_cipher) > 0)"
		if trigger == "auto" {
			query += " AND last_status != 'token_expired'"
		}
	}
	query += " ORDER BY name COLLATE NOCASE, origin"
	rows, errQuery := tx.QueryContext(ctx, query, args...)
	if errQuery != nil {
		return nil, fmt.Errorf("query check-in site secrets: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()

	var out []CheckinSiteSecret
	for rows.Next() {
		var (
			item               CheckinSiteSecret
			enabled            int
			tokenCipher        []byte
			refreshTokenCipher []byte
			createdRaw         string
			updatedRaw         string
		)
		if errScan := rows.Scan(
			&item.ID, &item.Origin, &item.Name, &enabled, &item.ProtocolMode, &item.DetectedProtocol,
			&tokenCipher, &refreshTokenCipher, &item.LastScheduledSlot, &createdRaw, &updatedRaw,
		); errScan != nil {
			return nil, fmt.Errorf("scan check-in site secret: %w", errScan)
		}
		item.Enabled = enabled != 0
		if len(tokenCipher) > 0 {
			token, errDecrypt := s.cipher.decrypt(tokenCipher, siteAAD(item.ID, "checkin-token"))
			if errDecrypt != nil {
				return nil, fmt.Errorf("decrypt check-in token for site %q: %w", item.ID, errDecrypt)
			}
			item.Token = token
		}
		if len(refreshTokenCipher) > 0 {
			token, errDecrypt := s.cipher.decrypt(refreshTokenCipher, siteAAD(item.ID, "checkin-refresh-token"))
			if errDecrypt != nil {
				return nil, fmt.Errorf("decrypt check-in refresh token for site %q: %w", item.ID, errDecrypt)
			}
			item.RefreshToken = token
		}
		created, errCreated := time.Parse(timeFormat, createdRaw)
		if errCreated != nil {
			return nil, fmt.Errorf("parse check-in site creation time: %w", errCreated)
		}
		updated, errUpdated := time.Parse(timeFormat, updatedRaw)
		if errUpdated != nil {
			return nil, fmt.Errorf("parse check-in site update time: %w", errUpdated)
		}
		item.CreatedAt = created
		item.UpdatedAt = updated
		mapping := originMap[item.Origin]
		item.ProviderIDs = append([]string(nil), mapping.ids...)
		item.ProviderNames = append([]string(nil), mapping.names...)
		out = append(out, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate check-in site secrets: %w", errRows)
	}
	if len(siteIDs) > 0 && len(out) != len(siteIDs) {
		return nil, errors.New("one or more check-in sites do not exist")
	}
	return out, nil
}

func (s *store) updateCheckinSite(ctx context.Context, update CheckinSiteUpdate) (CheckinSiteView, error) {
	siteID := strings.TrimSpace(update.SiteID)
	if siteID == "" {
		return CheckinSiteView{}, errors.New("site_id is required")
	}
	if update.ProtocolMode != nil {
		mode := strings.TrimSpace(*update.ProtocolMode)
		if !isValidCheckinProtocolMode(mode) {
			return CheckinSiteView{}, errors.New("invalid check-in protocol_mode")
		}
	}

	tx, errTx := s.db.BeginTx(ctx, nil)
	if errTx != nil {
		return CheckinSiteView{}, fmt.Errorf("begin check-in site update: %w", errTx)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		enabled                 int
		protocolMode            string
		detectedProtocol        string
		tokenCipher             []byte
		tokenFingerprint        string
		refreshTokenCipher      []byte
		refreshTokenFingerprint string
		lastStatus              string
		lastMessage             string
	)
	errRow := tx.QueryRowContext(ctx, `
SELECT enabled, protocol_mode, detected_protocol, token_cipher, token_fingerprint, refresh_token_cipher, refresh_token_fingerprint, last_status, last_message
FROM checkin_sites WHERE id = ?`, siteID).Scan(
		&enabled, &protocolMode, &detectedProtocol, &tokenCipher, &tokenFingerprint, &refreshTokenCipher, &refreshTokenFingerprint, &lastStatus, &lastMessage,
	)
	if errors.Is(errRow, sql.ErrNoRows) {
		return CheckinSiteView{}, errors.New("check-in site not found")
	}
	if errRow != nil {
		return CheckinSiteView{}, fmt.Errorf("read check-in site: %w", errRow)
	}

	if update.Enabled != nil {
		enabled = boolInt(*update.Enabled)
	}
	if update.ProtocolMode != nil {
		nextMode := strings.TrimSpace(*update.ProtocolMode)
		if nextMode != protocolMode {
			if nextMode != checkinProtocolAuto || (detectedProtocol != "" && detectedProtocol != nextMode) {
				detectedProtocol = ""
			}
			if lastStatus == checkinStatusUnsupported {
				lastStatus = ""
				lastMessage = ""
			}
			protocolMode = nextMode
		}
	}
	if update.Token != nil {
		nextToken := strings.TrimSpace(*update.Token)
		if nextToken == "" {
			tokenCipher = nil
			tokenFingerprint = ""
			if lastStatus == checkinStatusTokenExpired {
				lastStatus = ""
				lastMessage = ""
			}
		} else {
			enc, errEnc := s.cipher.encrypt(nextToken, siteAAD(siteID, "checkin-token"))
			if errEnc != nil {
				return CheckinSiteView{}, fmt.Errorf("encrypt check-in token: %w", errEnc)
			}
			tokenCipher = enc
			tokenFingerprint = s.cipher.fingerprint(nextToken)
			if lastStatus == checkinStatusTokenExpired {
				lastStatus = ""
				lastMessage = ""
			}
		}
	}

	if update.RefreshToken != nil {
		nextToken := strings.TrimSpace(*update.RefreshToken)
		refreshTokenCipher = nil
		refreshTokenFingerprint = ""
		if nextToken != "" {
			enc, errEnc := s.cipher.encrypt(nextToken, siteAAD(siteID, "checkin-refresh-token"))
			if errEnc != nil {
				return CheckinSiteView{}, fmt.Errorf("encrypt check-in refresh token: %w", errEnc)
			}
			refreshTokenCipher = enc
			refreshTokenFingerprint = s.cipher.fingerprint(nextToken)
		}
		if lastStatus == checkinStatusTokenExpired {
			lastStatus = ""
			lastMessage = ""
		}
	}
	// 显式清空空访问令牌也须使在途旧轮换的版本失效。
	if update.Token != nil && strings.TrimSpace(*update.Token) == "" && update.RefreshToken == nil && len(refreshTokenCipher) > 0 {
		plain, err := s.cipher.decrypt(refreshTokenCipher, siteAAD(siteID, "checkin-refresh-token"))
		if err != nil {
			return CheckinSiteView{}, err
		}
		refreshTokenCipher, err = s.cipher.encrypt(plain, siteAAD(siteID, "checkin-refresh-token"))
		if err != nil {
			return CheckinSiteView{}, err
		}
	}
	now := time.Now().UTC().Format(timeFormat)
	if _, errUpd := tx.ExecContext(ctx, `
UPDATE checkin_sites
SET enabled = ?, protocol_mode = ?, detected_protocol = ?, token_cipher = ?,
    token_fingerprint = ?, refresh_token_cipher = ?, refresh_token_fingerprint = ?, last_status = ?, last_message = ?, updated_at = ?
WHERE id = ?`,
		enabled, protocolMode, detectedProtocol, nullableBytes(tokenCipher),
		tokenFingerprint, nullableBytes(refreshTokenCipher), refreshTokenFingerprint, lastStatus, lastMessage, now, siteID,
	); errUpd != nil {
		return CheckinSiteView{}, fmt.Errorf("update check-in site: %w", errUpd)
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return CheckinSiteView{}, fmt.Errorf("commit check-in site update: %w", errCommit)
	}
	views, errViews := s.queryCheckinSiteViews(ctx, []string{siteID})
	if errViews != nil {
		return CheckinSiteView{}, errViews
	}
	if len(views) == 0 {
		return CheckinSiteView{}, errors.New("check-in site not found")
	}
	return views[0], nil
}

// 轮换与签到结果分开提交，后续签到或日志失败不能回滚新凭证。
func (s *store) persistCheckinTokens(ctx context.Context, before webCredentials, token, refreshToken string, use webRefreshUse) (bool, error) {
	tokenCipher, err := s.cipher.encrypt(token, siteAAD(before.siteID, "checkin-token"))
	if err != nil {
		return false, fmt.Errorf("encrypt check-in token: %w", err)
	}
	var refreshCipher []byte
	if refreshToken != "" {
		refreshCipher, err = s.cipher.encrypt(refreshToken, siteAAD(before.siteID, "checkin-refresh-token"))
		if err != nil {
			return false, fmt.Errorf("encrypt check-in refresh token: %w", err)
		}
	}
	res, err := s.db.ExecContext(ctx, `UPDATE checkin_sites SET token_cipher=?, token_fingerprint=?, refresh_token_cipher=?, refresh_token_fingerprint=?,
last_message=CASE WHEN ? AND last_status='token_expired' THEN '' ELSE last_message END,
last_status=CASE WHEN ? AND last_status='token_expired' THEN '' ELSE last_status END, updated_at=?
WHERE id=? AND origin=? AND token_cipher IS ? AND refresh_token_cipher IS ?`,
		nullableBytes(tokenCipher), s.cipher.fingerprint(token), nullableBytes(refreshCipher), s.cipher.fingerprint(refreshToken),
		use == webRefreshCheckin, use == webRefreshCheckin, time.Now().UTC().Format(timeFormat), before.siteID, before.origin, nullableBytes(before.tokenCipher), nullableBytes(before.refreshCipher))
	if err != nil {
		return false, fmt.Errorf("persist check-in tokens: %w", err)
	}
	count, err := res.RowsAffected()
	return count == 1, err
}

func (s *store) webCredentialsByOrigin(ctx context.Context, origin string) (webCredentials, bool, error) {
	out := webCredentials{origin: origin}
	err := s.db.QueryRowContext(ctx, `SELECT id, token_cipher, refresh_token_cipher FROM checkin_sites WHERE origin=?`, origin).Scan(&out.siteID, &out.tokenCipher, &out.refreshCipher)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	if len(out.tokenCipher) > 0 {
		out.token, err = s.cipher.decrypt(out.tokenCipher, siteAAD(out.siteID, "checkin-token"))
		if err != nil {
			return webCredentials{}, false, err
		}
	}
	if len(out.refreshCipher) > 0 {
		out.refreshToken, err = s.cipher.decrypt(out.refreshCipher, siteAAD(out.siteID, "checkin-refresh-token"))
		if err != nil {
			return webCredentials{}, false, err
		}
	}
	return out, true, nil
}

func (s *store) claimAutoCheckinSites(ctx context.Context, now func() time.Time, settings Settings, plan checkinDayPlan) ([]CheckinSiteSecret, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	sites, err := s.checkinSiteSecrets(ctx, tx, nil, "auto")
	if err != nil || len(sites) == 0 {
		return nil, err
	}
	claimAt := now()
	if !plan.canStart(claimAt, settings) {
		return nil, nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE checkin_daily SET auto_consumed=1, auto_triggered_at=? WHERE local_date=? AND plan_key=? AND planned_minute=? AND auto_consumed=0`, claimAt.UTC().Format(time.RFC3339), plan.Date, plan.Key, plan.Minute)
	if err != nil {
		return nil, fmt.Errorf("claim daily check-in: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit daily check-in claim: %w", err)
	}
	return sites, nil
}

func (s *store) claimCheckinSites(ctx context.Context, slot string, ids []string) ([]CheckinSiteSecret, error) {
	slot = strings.TrimSpace(slot)
	if slot == "" {
		return nil, errors.New("scheduled slot is required")
	}
	tx, errTx := s.db.BeginTx(ctx, nil)
	if errTx != nil {
		return nil, fmt.Errorf("begin claim scheduled check-in sites: %w", errTx)
	}
	defer func() { _ = tx.Rollback() }()

	candidates, err := s.checkinSiteSecrets(ctx, tx, ids, "manual")
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(timeFormat)
	var claimed []CheckinSiteSecret
	for _, site := range candidates {
		if site.Token == "" && site.RefreshToken == "" {
			return nil, errors.New("check-in token is not configured")
		}
		id := site.ID
		res, errExec := tx.ExecContext(ctx, `
UPDATE checkin_sites
SET last_scheduled_slot = ?, updated_at = ?
WHERE id = ? AND last_scheduled_slot != ?`,
			slot, now, id, slot)
		if errExec != nil {
			return nil, fmt.Errorf("claim check-in site %q: %w", id, errExec)
		}
		affected, errAffected := res.RowsAffected()
		if errAffected != nil {
			return nil, fmt.Errorf("check claimed rows for %q: %w", id, errAffected)
		}
		if affected == 1 {
			site.LastScheduledSlot = slot
			claimed = append(claimed, site)
		}
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return nil, fmt.Errorf("commit claimed check-in sites: %w", errCommit)
	}
	if len(candidates) > 0 && len(claimed) == 0 {
		return nil, errCheckinSameMinute
	}
	return claimed, nil
}

func (s *store) recordCheckinResult(ctx context.Context, batchID, trigger string, result CheckinResult) error {
	if result.ObservedAt.IsZero() {
		result.ObservedAt = time.Now().UTC()
	}
	observedRaw := result.ObservedAt.UTC().Format(timeFormat)
	summaryMsg := result.Message
	if summaryMsg == "" {
		summaryMsg = result.Error
	}
	tx, errTx := s.db.BeginTx(ctx, nil)
	if errTx != nil {
		return fmt.Errorf("begin record check-in result: %w", errTx)
	}
	defer func() { _ = tx.Rollback() }()

	if _, errUpd := tx.ExecContext(ctx, `
UPDATE checkin_sites
SET detected_protocol = ?, last_status = ?, last_message = ?, last_reward = ?,
    last_unit = ?, last_checkin_at = ?, updated_at = ?
WHERE id = ?`,
		result.DetectedProtocol, result.Status, summaryMsg, nullableFloat(result.Reward),
		result.Unit, observedRaw, observedRaw, result.SiteID,
	); errUpd != nil {
		return fmt.Errorf("update check-in site result: %w", errUpd)
	}
	if _, errIns := tx.ExecContext(ctx, `
INSERT INTO checkin_logs (
    batch_id, site_id, trigger_type, protocol, status, reward, unit, message, error, observed_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		batchID, result.SiteID, trigger, result.Protocol, result.Status,
		nullableFloat(result.Reward), result.Unit, result.Message, result.Error, observedRaw,
	); errIns != nil {
		return fmt.Errorf("insert check-in log: %w", errIns)
	}
	if _, errPrune := tx.ExecContext(ctx, `
DELETE FROM checkin_logs
WHERE id NOT IN (SELECT id FROM checkin_logs ORDER BY id DESC LIMIT ?)`, maxCheckinLogs); errPrune != nil {
		return fmt.Errorf("prune check-in logs: %w", errPrune)
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return fmt.Errorf("commit check-in result: %w", errCommit)
	}
	return nil
}

func (s *store) checkinLogs(ctx context.Context, siteID string, limit int, beforeID int64) ([]CheckinLogEntry, error) {
	query := `
SELECT l.id, l.batch_id, l.site_id, COALESCE(s.origin, ''), COALESCE(s.name, ''),
       l.trigger_type, l.protocol, l.status, l.reward, l.unit, l.message, l.error, l.observed_at
FROM checkin_logs l
LEFT JOIN checkin_sites s ON s.id = l.site_id`
	var clauses []string
	var args []any
	if siteID != "" {
		clauses = append(clauses, "l.site_id = ?")
		args = append(args, siteID)
	}
	if beforeID > 0 {
		clauses = append(clauses, "l.id < ?")
		args = append(args, beforeID)
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY l.id DESC LIMIT ?"
	args = append(args, limit)

	rows, errQuery := s.db.QueryContext(ctx, query, args...)
	if errQuery != nil {
		return nil, fmt.Errorf("query check-in logs: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()

	out := make([]CheckinLogEntry, 0)
	for rows.Next() {
		var (
			item        CheckinLogEntry
			reward      sql.NullFloat64
			observedRaw string
		)
		if errScan := rows.Scan(
			&item.ID, &item.BatchID, &item.SiteID, &item.SiteOrigin, &item.SiteName,
			&item.Trigger, &item.Protocol, &item.Status, &reward, &item.Unit,
			&item.Message, &item.Error, &observedRaw,
		); errScan != nil {
			return nil, fmt.Errorf("scan check-in log: %w", errScan)
		}
		if reward.Valid {
			val := reward.Float64
			item.Reward = &val
		}
		observed, errTime := time.Parse(timeFormat, observedRaw)
		if errTime != nil {
			return nil, fmt.Errorf("parse check-in log timestamp: %w", errTime)
		}
		item.ObservedAt = observed
		out = append(out, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate check-in logs: %w", errRows)
	}
	return out, nil
}

func (s *store) siteProxyURLs(ctx context.Context) (map[string]string, error) {
	rows, errQuery := s.db.QueryContext(ctx, `
SELECT id, base_url, proxy_cipher
FROM providers
WHERE proxy_cipher IS NOT NULL AND length(proxy_cipher) > 0
ORDER BY name COLLATE NOCASE, id`)
	if errQuery != nil {
		return nil, fmt.Errorf("query site proxies: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string)
	for rows.Next() {
		var (
			id          string
			baseURL     string
			proxyCipher []byte
		)
		if errScan := rows.Scan(&id, &baseURL, &proxyCipher); errScan != nil {
			return nil, fmt.Errorf("scan site proxy: %w", errScan)
		}
		origin, errOrigin := normalizeSiteOrigin(baseURL)
		if errOrigin != nil {
			continue
		}
		if _, exists := out[origin]; exists {
			continue
		}
		proxyURL, errDecrypt := s.cipher.decrypt(proxyCipher, providerAAD(id, "proxy"))
		if errDecrypt != nil {
			return nil, fmt.Errorf("decrypt proxy for provider %q: %w", id, errDecrypt)
		}
		if trimmed := strings.TrimSpace(proxyURL); trimmed != "" {
			out[origin] = trimmed
		}
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate site proxies: %w", errRows)
	}
	return out, nil
}

func resolveEffectiveCheckinTimezoneName(value Settings) string {
	_, name := effectiveCheckinLocation(value)
	return name
}

func providerAAD(id, field string) string {
	return "provider:" + id + ":" + field
}

func providerSourceKey(sourceType, sourceRef string) string {
	return strings.TrimSpace(sourceType) + "\x00" + strings.TrimSpace(sourceRef)
}

func keyHint(value string) string {
	if len(value) <= 4 {
		return "****"
	}
	return "****" + value[len(value)-4:]
}

func proxyHint(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, errParse := url.Parse(raw)
	if errParse != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "configured"
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host
}

func settingsView(value Settings, plan checkinDayPlan) SettingsView {
	return SettingsView{
		GlobalProxyConfigured:       value.GlobalProxy != "",
		GlobalProxyHint:             proxyHint(value.GlobalProxy),
		Concurrency:                 value.Concurrency,
		TimeoutSeconds:              value.TimeoutSeconds,
		RetryCount:                  value.RetryCount,
		AutoRefresh:                 value.AutoRefresh,
		RefreshIntervalMinutes:      value.RefreshIntervalMinutes,
		UsageDays:                   value.UsageDays,
		UsageStartDate:              value.UsageStartDate,
		UsageEndDate:                value.UsageEndDate,
		UsageTimezone:               value.UsageTimezone,
		CleanupAutoEnabled:          value.CleanupAutoEnabled,
		CleanupHour:                 value.CleanupHour,
		CleanupDays:                 value.CleanupDays,
		CleanupTimezone:             value.CleanupTimezone,
		CleanupProviderIDs:          append([]string(nil), value.CleanupProviderIDs...),
		CheckinAutoEnabled:          value.CheckinAutoEnabled,
		CheckinScheduleStart:        value.CheckinScheduleStart,
		CheckinScheduleEnd:          value.CheckinScheduleEnd,
		CheckinTodayPlanTime:        plan.Minute,
		CheckinTodayAutoTriggered:   plan.Consumed,
		CheckinTodayAutoTriggeredAt: plan.TodayAutoTriggeredAt,
		CheckinLastAutoTriggeredAt:  plan.LastAutoTriggeredAt,
		CheckinTimezone:             value.CheckinTimezone,
		CheckinEffectiveTimezone:    resolveEffectiveCheckinTimezoneName(value),
		UpdatedAt:                   value.UpdatedAt,
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nullableBool(value *bool) any {
	if value == nil {
		return nil
	}
	return boolInt(*value)
}

func nullableFloat(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}
