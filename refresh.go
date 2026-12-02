package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

var (
	errRefreshRunning = errors.New("a refresh batch is already running")
	errNoProviders    = errors.New("no Sub2API providers are selected")
)

type activeBatch struct {
	status  BatchStatus
	done    chan struct{}
	retries map[string]RetryProgress
}

type application struct {
	store           *store
	prober          balanceProber
	dataDir         string
	ctx             context.Context
	cancel          context.CancelFunc
	schedulerNotify chan struct{}

	mu     sync.RWMutex
	active *activeBatch
	wg     sync.WaitGroup
}

func newApplication(dataDir string, prober balanceProber) (*application, error) {
	storage, errStore := openStore(dataDir)
	if errStore != nil {
		return nil, errStore
	}
	if prober == nil {
		prober = sub2APIProber{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	app := &application{
		store:           storage,
		prober:          prober,
		dataDir:         storage.dataDir,
		ctx:             ctx,
		cancel:          cancel,
		schedulerNotify: make(chan struct{}, 1),
	}
	app.wg.Add(1)
	go app.runScheduler()
	app.wg.Add(1)
	go app.runCleanupScheduler()
	return app, nil
}

func (a *application) close() error {
	if a == nil {
		return nil
	}
	a.cancel()
	a.wg.Wait()
	return a.store.close()
}

func (a *application) state(ctx context.Context) (StateResponse, error) {
	settings, errSettings := a.store.settings(ctx)
	if errSettings != nil {
		return StateResponse{}, errSettings
	}
	providers, errProviders := a.store.providerViews(ctx)
	if errProviders != nil {
		return StateResponse{}, errProviders
	}
	latest, errLatest := a.store.latestBatch(ctx)
	if errLatest != nil {
		return StateResponse{}, errLatest
	}
	return StateResponse{
		Version:     pluginVersion,
		DataDir:     a.dataDir,
		Settings:    settingsView(settings),
		Providers:   providers,
		ActiveBatch: a.activeStatus(),
		LatestBatch: latest,
	}, nil
}

func (a *application) updateSettings(ctx context.Context, update SettingsUpdate) (SettingsView, error) {
	if errValidate := validateSettingsUpdate(&update); errValidate != nil {
		return SettingsView{}, errValidate
	}
	settings, errUpdate := a.store.updateSettings(ctx, update)
	if errUpdate != nil {
		return SettingsView{}, errUpdate
	}
	a.notifyScheduler()
	return settingsView(settings), nil
}

func (a *application) replaceProviders(ctx context.Context, inputs []ProviderInput) ([]ProviderView, error) {
	if len(inputs) > maxProviders {
		return nil, fmt.Errorf("at most %d providers can be selected", maxProviders)
	}
	normalized := make([]ProviderInput, len(inputs))
	for i := range inputs {
		item, errNormalize := normalizeProviderInput(inputs[i])
		if errNormalize != nil {
			return nil, fmt.Errorf("provider %d: %w", i+1, errNormalize)
		}
		normalized[i] = item
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active != nil {
		return nil, errRefreshRunning
	}
	return a.store.replaceProviders(ctx, normalized)
}

func (a *application) syncProviderNames(ctx context.Context, updates []ProviderNameUpdate) ([]ProviderView, error) {
	normalized, errNormalize := normalizeProviderNameUpdates(updates)
	if errNormalize != nil {
		return nil, errNormalize
	}
	return a.store.syncProviderNames(ctx, normalized)
}

func normalizeProviderNameUpdates(updates []ProviderNameUpdate) ([]ProviderNameUpdate, error) {
	if len(updates) > maxProviders {
		return nil, fmt.Errorf("at most %d provider name updates can be submitted", maxProviders)
	}
	out := make([]ProviderNameUpdate, 0, len(updates))
	seen := make(map[string]struct{}, len(updates))
	for i, item := range updates {
		id := strings.TrimSpace(item.ID)
		name := strings.TrimSpace(item.Name)
		expectedName := strings.TrimSpace(item.ExpectedName)
		if id == "" || len(id) > 128 {
			return nil, fmt.Errorf("update %d: id is required and must not exceed 128 characters", i+1)
		}
		if _, exists := seen[id]; exists {
			return nil, fmt.Errorf("update %d: duplicate provider id %q", i+1, id)
		}
		if name == "" || len(name) > 200 {
			return nil, fmt.Errorf("update %d: name is required and must not exceed 200 characters", i+1)
		}
		if len(expectedName) > 200 {
			return nil, fmt.Errorf("update %d: expected_name must not exceed 200 characters", i+1)
		}
		seen[id] = struct{}{}
		out = append(out, ProviderNameUpdate{ID: id, Name: name, ExpectedName: expectedName})
	}
	return out, nil
}

func (a *application) startRefresh(ctx context.Context, trigger string, ids []string) (BatchStatus, error) {
	status, _, errStart := a.startRefreshWithDone(ctx, trigger, ids)
	return status, errStart
}

func (a *application) startRefreshWithDone(ctx context.Context, trigger string, ids []string) (BatchStatus, <-chan struct{}, error) {
	ids, errIDs := normalizeProviderIDs(ids)
	if errIDs != nil {
		return BatchStatus{}, nil, errIDs
	}
	if trigger != "manual" && trigger != "auto" {
		return BatchStatus{}, nil, errors.New("invalid refresh trigger")
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if errContext := a.ctx.Err(); errContext != nil {
		return BatchStatus{}, nil, errors.New("plugin is shutting down")
	}
	if a.active != nil {
		return BatchStatus{}, a.active.done, errRefreshRunning
	}
	settings, errSettings := a.store.settings(ctx)
	if errSettings != nil {
		return BatchStatus{}, nil, errSettings
	}
	providers, errProviders := a.store.providerSecrets(ctx, ids)
	if errProviders != nil {
		return BatchStatus{}, nil, errProviders
	}
	if len(providers) == 0 {
		return BatchStatus{}, nil, errNoProviders
	}
	id, errID := newUUID()
	if errID != nil {
		return BatchStatus{}, nil, errID
	}
	status := BatchStatus{
		ID:        id,
		Trigger:   trigger,
		Status:    "running",
		StartedAt: time.Now().UTC(),
		Total:     len(providers),
	}
	if errCreate := a.store.createBatch(ctx, status); errCreate != nil {
		return BatchStatus{}, nil, errCreate
	}
	active := &activeBatch{status: status, done: make(chan struct{}), retries: make(map[string]RetryProgress)}
	a.active = active
	a.wg.Add(1)
	go a.runBatch(active, providers, settings)
	return status, active.done, nil
}

func (a *application) runBatch(active *activeBatch, providers []ProviderSecret, settings Settings) {
	defer a.wg.Done()
	batchID := active.status.ID
	workers := settings.Concurrency
	if workers > len(providers) {
		workers = len(providers)
	}
	jobs := make(chan ProviderSecret, len(providers))
	results := make(chan BalanceSnapshot, len(providers))
	for _, provider := range providers {
		jobs <- provider
	}
	close(jobs)

	var workersWG sync.WaitGroup
	workersWG.Add(workers)
	for range workers {
		go func() {
			defer workersWG.Done()
			for provider := range jobs {
				var result BalanceSnapshot
				if prober, ok := a.prober.(progressBalanceProber); ok {
					result = prober.ProbeWithProgress(a.ctx, provider, settings, func(progress RetryProgress) {
						a.updateRetryProgress(active, progress)
					})
				} else {
					result = a.prober.Probe(a.ctx, provider, settings)
				}
				result.BatchID = batchID
				result.ProviderID = provider.ID
				if result.ObservedAt.IsZero() {
					result.ObservedAt = time.Now().UTC()
				}
				if errSave := a.store.saveSnapshot(context.Background(), result); errSave != nil {
					result.Success = false
					result.Error = "failed to persist balance result"
				}
				results <- result
			}
		}()
	}
	go func() {
		workersWG.Wait()
		close(results)
	}()

	for result := range results {
		a.mu.Lock()
		if a.active == active {
			a.active.status.Completed++
			if result.Success {
				a.active.status.Succeeded++
			} else {
				a.active.status.Failed++
			}
		}
		a.mu.Unlock()
	}

	finished := time.Now().UTC()
	a.mu.Lock()
	final := active.status
	final.FinishedAt = &finished
	switch {
	case a.ctx.Err() != nil:
		final.Status = "cancelled"
	case final.Failed > 0:
		final.Status = "completed_with_errors"
	default:
		final.Status = "completed"
	}
	active.status = final
	a.mu.Unlock()

	_ = a.store.completeBatch(context.Background(), final)
	a.mu.Lock()
	if a.active == active {
		a.active = nil
	}
	close(active.done)
	a.mu.Unlock()
}

func (a *application) history(ctx context.Context, providerID string, limit int, beforeID int64) ([]BalanceSnapshot, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return nil, errors.New("provider_id is required")
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		return nil, errors.New("history limit cannot exceed 200")
	}
	return a.store.history(ctx, providerID, limit, beforeID)
}

func (a *application) cleanupHistory(ctx context.Context, providerIDs []string, days int, beforeDate string) (int64, error) {
	ids, errIDs := normalizeProviderIDs(providerIDs)
	if errIDs != nil {
		return 0, errIDs
	}
	if len(ids) == 0 {
		return 0, errors.New("at least one provider is required")
	}
	if days < 0 {
		return 0, errors.New("cleanup days must not be negative")
	}
	if days > 0 && strings.TrimSpace(beforeDate) != "" {
		return 0, errors.New("choose either days or before_date")
	}
	var before time.Time
	if days > 0 {
		if days > maxCleanupDays {
			return 0, fmt.Errorf("cleanup days must be between 1 and %d", maxCleanupDays)
		}
		before = time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	} else {
		beforeDate = strings.TrimSpace(beforeDate)
		if beforeDate == "" {
			return a.store.deleteHistory(ctx, ids, time.Time{})
		}
		if _, errDate := time.Parse("2006-01-02", beforeDate); errDate != nil {
			return 0, errors.New("before_date must use YYYY-MM-DD")
		}
		before, _ = time.ParseInLocation("2006-01-02", beforeDate, time.UTC)
	}
	return a.store.deleteHistory(ctx, ids, before)
}

func (a *application) activeStatus() *BatchStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.active == nil {
		return nil
	}
	copy := a.active.status
	copy.Retrying = make([]RetryProgress, 0, len(a.active.retries))
	for _, progress := range a.active.retries {
		copy.Retrying = append(copy.Retrying, progress)
	}
	return &copy
}

func (a *application) updateRetryProgress(active *activeBatch, progress RetryProgress) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active != active {
		return
	}
	key := progress.ProviderID + "\x00" + progress.Endpoint
	if progress.Retry <= 0 {
		delete(active.retries, key)
		return
	}
	active.status.RetryCount++
	active.retries[key] = progress
}

func (a *application) runScheduler() {
	defer a.wg.Done()
	for {
		settings, errSettings := a.store.settings(a.ctx)
		if errSettings != nil {
			_, keepRunning := a.waitForScheduler(30 * time.Second)
			if !keepRunning {
				return
			}
			continue
		}
		if !settings.AutoRefresh {
			select {
			case <-a.ctx.Done():
				return
			case <-a.schedulerNotify:
				continue
			}
		}
		interval := time.Duration(settings.RefreshIntervalMinutes) * time.Minute
		timerFired, keepRunning := a.waitForScheduler(interval)
		if !keepRunning {
			return
		}
		if !timerFired {
			continue
		}
		if a.ctx.Err() != nil {
			return
		}
		_, done, errStart := a.startRefreshWithDone(a.ctx, "auto", nil)
		if errors.Is(errStart, errNoProviders) {
			continue
		}
		if errStart != nil && !errors.Is(errStart, errRefreshRunning) {
			continue
		}
		if done != nil {
			select {
			case <-a.ctx.Done():
				return
			case <-done:
			}
		}
	}
}

func (a *application) runCleanupScheduler() {
	defer a.wg.Done()
	lastRunDate := ""
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
		}
		settings, errSettings := a.store.settings(a.ctx)
		if errSettings != nil || !settings.CleanupAutoEnabled {
			continue
		}
		location := time.Local
		if settings.CleanupTimezone != "" {
			if loaded, errLocation := time.LoadLocation(settings.CleanupTimezone); errLocation == nil {
				location = loaded
			}
		}
		now := time.Now().In(location)
		date := now.Format("2006-01-02")
		if now.Hour() != settings.CleanupHour || date == lastRunDate {
			continue
		}
		ids := append([]string(nil), settings.CleanupProviderIDs...)
		if len(ids) == 0 {
			ids, errSettings = a.store.providerIDs(a.ctx)
			if errSettings != nil {
				continue
			}
		}
		if _, errCleanup := a.cleanupHistory(a.ctx, ids, settings.CleanupDays, ""); errCleanup == nil {
			lastRunDate = date
		}
	}
}

func (a *application) waitForScheduler(duration time.Duration) (bool, bool) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-a.ctx.Done():
		return false, false
	case <-a.schedulerNotify:
		return false, true
	case <-timer.C:
		return true, true
	}
}

func (a *application) notifyScheduler() {
	select {
	case a.schedulerNotify <- struct{}{}:
	default:
	}
}

func validateSettingsUpdate(update *SettingsUpdate) error {
	if update.Concurrency != nil && (*update.Concurrency < 1 || *update.Concurrency > 32) {
		return errors.New("concurrency must be between 1 and 32")
	}
	if update.TimeoutSeconds != nil && (*update.TimeoutSeconds < 1 || *update.TimeoutSeconds > 300) {
		return errors.New("timeout_seconds must be between 1 and 300")
	}
	if update.RetryCount != nil && (*update.RetryCount < 0 || *update.RetryCount > 5) {
		return errors.New("retry_count must be between 0 and 5")
	}
	if update.RefreshIntervalMinutes != nil && (*update.RefreshIntervalMinutes < 1 || *update.RefreshIntervalMinutes > 10080) {
		return errors.New("refresh_interval_minutes must be between 1 and 10080")
	}
	if update.CleanupHour != nil && (*update.CleanupHour < 0 || *update.CleanupHour > 23) {
		return errors.New("cleanup_hour must be between 0 and 23")
	}
	if update.CleanupDays != nil && (*update.CleanupDays < 1 || *update.CleanupDays > maxCleanupDays) {
		return fmt.Errorf("cleanup_days must be between 1 and %d", maxCleanupDays)
	}
	if update.CleanupTimezone != nil {
		*update.CleanupTimezone = strings.TrimSpace(*update.CleanupTimezone)
		if *update.CleanupTimezone != "" {
			if len(*update.CleanupTimezone) > 100 {
				return errors.New("cleanup_timezone must not exceed 100 characters")
			}
			if _, errTimezone := time.LoadLocation(*update.CleanupTimezone); errTimezone != nil {
				return errors.New("cleanup_timezone must be a valid IANA timezone")
			}
		}
	}
	if update.CleanupProviderIDs != nil {
		if _, errIDs := normalizeProviderIDs(*update.CleanupProviderIDs); errIDs != nil {
			return errIDs
		}
	}
	if update.UsageDays != nil && (*update.UsageDays < 1 || *update.UsageDays > maxUsageDays) {
		return fmt.Errorf("usage_days must be between 1 and %d", maxUsageDays)
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{name: "usage_start_date", value: update.UsageStartDate},
		{name: "usage_end_date", value: update.UsageEndDate},
	} {
		if field.value == nil {
			continue
		}
		*field.value = strings.TrimSpace(*field.value)
		if *field.value != "" {
			if _, errDate := time.Parse("2006-01-02", *field.value); errDate != nil {
				return fmt.Errorf("%s must use YYYY-MM-DD", field.name)
			}
		}
	}
	if update.UsageTimezone != nil {
		*update.UsageTimezone = strings.TrimSpace(*update.UsageTimezone)
		if *update.UsageTimezone != "" {
			if len(*update.UsageTimezone) > 100 {
				return errors.New("usage_timezone must not exceed 100 characters")
			}
			if _, errTimezone := time.LoadLocation(*update.UsageTimezone); errTimezone != nil {
				return errors.New("usage_timezone must be a valid IANA timezone")
			}
		}
	}
	if update.GlobalProxy != nil {
		normalized, errProxy := normalizeProxyURL(*update.GlobalProxy)
		if errProxy != nil {
			return errProxy
		}
		*update.GlobalProxy = normalized
	}
	return nil
}

func validateUsageDateRange(startDate, endDate string) error {
	if startDate != "" && endDate != "" {
		start, _ := time.Parse("2006-01-02", startDate)
		end, _ := time.Parse("2006-01-02", endDate)
		if start.After(end) {
			return errors.New("usage_start_date must not be after usage_end_date")
		}
	}
	return nil
}

func normalizeProviderInput(input ProviderInput) (ProviderInput, error) {
	input.ID = strings.TrimSpace(input.ID)
	input.SourceType = strings.TrimSpace(input.SourceType)
	input.SourceRef = strings.TrimSpace(input.SourceRef)
	input.Name = strings.TrimSpace(input.Name)
	input.APIKey = strings.TrimSpace(input.APIKey)
	if input.SourceType == "" || len(input.SourceType) > 80 {
		return ProviderInput{}, errors.New("source_type is required and must not exceed 80 characters")
	}
	if input.SourceRef == "" || len(input.SourceRef) > 512 {
		return ProviderInput{}, errors.New("source_ref is required and must not exceed 512 characters")
	}
	if input.Name == "" || len(input.Name) > 200 {
		return ProviderInput{}, errors.New("name is required and must not exceed 200 characters")
	}
	if len(input.APIKey) > 8192 {
		return ProviderInput{}, errors.New("API key is too long")
	}
	baseURL, errBaseURL := normalizeProviderBaseURL(input.BaseURL)
	if errBaseURL != nil {
		return ProviderInput{}, errBaseURL
	}
	input.BaseURL = baseURL
	if input.ProxyURL != nil {
		proxyURL, errProxy := normalizeProxyURL(*input.ProxyURL)
		if errProxy != nil {
			return ProviderInput{}, errProxy
		}
		input.ProxyURL = &proxyURL
	}
	return input, nil
}

func normalizeProviderIDs(ids []string) ([]string, error) {
	if len(ids) > maxProviders {
		return nil, fmt.Errorf("at most %d provider IDs can be refreshed", maxProviders)
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, errors.New("provider ID must not be empty")
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, errors.New("provider IDs must be unique")
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}
