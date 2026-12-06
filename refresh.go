package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

var (
	errRefreshRunning    = errors.New("a refresh batch is already running")
	errNoProviders       = errors.New("no Sub2API providers are selected")
	errCheckinRunning    = errors.New("a check-in task is already running")
	errCheckinSameMinute = errors.New("these sites have already been checked this minute")
	errNoCheckinSites    = errors.New("no eligible check-in sites are available")
)

var checkinTimePattern = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

// 将每段真实时区区间映射到民用时间，保留有真实瞬间的分钟并消除回拨重复。
func realCheckinMinutes(day string, loc *time.Location, start, end string) []string {
	base, err := time.Parse("2006-01-02", day)
	if err != nil || start > end || !checkinTimePattern.MatchString(start) || !checkinTimePattern.MatchString(end) {
		return nil
	}
	startClock, _ := time.Parse("15:04", start)
	endClock, _ := time.Parse("15:04", end)
	lower := base.Add(time.Duration(startClock.Hour()*60+startClock.Minute()) * time.Minute)
	upper := base.Add(time.Duration(endClock.Hour()*60+endClock.Minute()+1) * time.Minute)
	var present [24 * 60]bool
	// IANA 偏移均落在相邻 UTC 日内；此范围不是用户调度参数限制。
	scanEnd := base.Add(48 * time.Hour)
	for instant := base.Add(-24 * time.Hour); instant.Before(scanEnd); {
		local := instant.In(loc)
		_, offset := local.Zone()
		_, zoneEnd := local.ZoneBounds()
		segmentEnd := scanEnd
		if !zoneEnd.IsZero() && zoneEnd.After(instant) && zoneEnd.Before(segmentEnd) {
			segmentEnd = zoneEnd
		}
		left := instant.Add(time.Duration(offset) * time.Second)
		right := segmentEnd.Add(time.Duration(offset) * time.Second)
		if left.Before(lower) {
			left = lower
		}
		if right.After(upper) {
			right = upper
		}
		if left.Before(right) {
			for minute := int(left.Sub(base) / time.Minute); base.Add(time.Duration(minute) * time.Minute).Before(right); minute++ {
				present[minute] = true
			}
		}
		instant = segmentEnd
	}
	var minutes []string
	for minute, exists := range present {
		if exists {
			minutes = append(minutes, fmt.Sprintf("%02d:%02d", minute/60, minute%60))
		}
	}
	return minutes
}

func cryptoCheckinIndex(n int) (int, error) {
	index, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(index.Int64()), nil
}

func pickCheckinMinute(minutes []string, drawIndex func(int) (int, error)) (string, error) {
	if len(minutes) == 0 {
		return "", nil
	}
	index, err := drawIndex(len(minutes))
	if err != nil {
		return "", err
	}
	return minutes[index], nil
}

type activeBatch struct {
	status  BatchStatus
	done    chan struct{}
	retries map[string]RetryProgress
}

type activeCheckinBatch struct {
	status CheckinBatchStatus
	done   chan struct{}
}

type application struct {
	store           *store
	prober          balanceProber
	checkinExec     checkinExecutor
	nowFunc         func() time.Time
	dataDir         string
	ctx             context.Context
	cancel          context.CancelFunc
	schedulerNotify chan struct{}
	checkinNotify   chan struct{}

	mu                           sync.RWMutex
	active                       *activeBatch
	checkinActive                *activeCheckinBatch
	pendingRefreshIDs            map[string]struct{}
	pendingRefreshRetryScheduled bool
	pendingRefreshRetryDelay     time.Duration
	startRefreshHook             func(trigger string, ids []string) error
	wg                           sync.WaitGroup
}

func newApplication(dataDir string, prober balanceProber) (*application, error) {
	return newApplicationWithDeps(dataDir, prober, nil, nil)
}

func newApplicationWithDeps(dataDir string, prober balanceProber, checkinExec checkinExecutor, nowFunc func() time.Time) (*application, error) {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	storage, errStore := openStoreAt(dataDir, nowFunc())
	if errStore != nil {
		return nil, errStore
	}
	credentials := newWebCredentialCoordinator(storage)
	if prober == nil {
		prober = sub2APIProber{credentials: credentials}
	}
	if checkinExec == nil {
		checkinExec = sub2APICheckinExecutor{credentials: credentials}
	}
	ctx, cancel := context.WithCancel(context.Background())
	app := &application{
		store:                    storage,
		prober:                   prober,
		checkinExec:              checkinExec,
		nowFunc:                  nowFunc,
		dataDir:                  storage.dataDir,
		ctx:                      ctx,
		cancel:                   cancel,
		schedulerNotify:          make(chan struct{}, 1),
		checkinNotify:            make(chan struct{}, 1),
		pendingRefreshIDs:        make(map[string]struct{}),
		pendingRefreshRetryDelay: 5 * time.Second,
	}
	app.wg.Add(1)
	go app.runScheduler()
	app.wg.Add(1)
	go app.runCleanupScheduler()
	app.wg.Add(1)
	go app.runCheckinScheduler()
	return app, nil
}

func (a *application) close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	a.wg.Wait()
	return a.store.close()
}

func (a *application) state(ctx context.Context) (StateResponse, error) {
	settings, plan, errSettings := a.store.checkinSettingsForDay(ctx, a.nowFunc())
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
	sites, errSites := a.store.checkinSiteViews(ctx)
	if errSites != nil {
		return StateResponse{}, errSites
	}
	logs, errLogs := a.store.checkinLogs(ctx, "", 50, 0)
	if errLogs != nil {
		return StateResponse{}, errLogs
	}
	return StateResponse{
		Version:           pluginVersion,
		DataDir:           a.dataDir,
		Settings:          settingsView(settings, plan.Minute),
		Providers:         providers,
		ActiveBatch:       a.activeStatus(),
		LatestBatch:       latest,
		CheckinSites:      sites,
		ActiveCheckin:     a.activeCheckinStatus(),
		LatestCheckinLogs: logs,
	}, nil
}

func (a *application) updateSettings(ctx context.Context, update SettingsUpdate) (SettingsView, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	settings, plan, errUpdate := a.store.updateSettings(ctx, update, a.nowFunc())
	if errUpdate != nil {
		return SettingsView{}, errUpdate
	}
	a.notifyScheduler()
	a.notifyCheckinScheduler()
	return settingsView(settings, plan.Minute), nil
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
	if a.checkinActive != nil {
		return nil, errCheckinRunning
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
	return a.startRefreshLocked(ctx, trigger, ids)
}

func (a *application) startRefreshLocked(ctx context.Context, trigger string, ids []string) (BatchStatus, <-chan struct{}, error) {
	if errContext := a.ctx.Err(); errContext != nil {
		return BatchStatus{}, nil, errors.New("plugin is shutting down")
	}
	if a.active != nil {
		return BatchStatus{}, a.active.done, errRefreshRunning
	}
	if a.startRefreshHook != nil {
		if errHook := a.startRefreshHook(trigger, ids); errHook != nil {
			return BatchStatus{}, nil, errHook
		}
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
	a.drainPendingRefreshLocked()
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

func (a *application) notifyCheckinScheduler() {
	select {
	case a.checkinNotify <- struct{}{}:
	default:
	}
}

func (a *application) activeCheckinStatus() *CheckinBatchStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.checkinActive == nil {
		return nil
	}
	copyStatus := a.checkinActive.status
	return &copyStatus
}

func (a *application) updateCheckinSite(ctx context.Context, update CheckinSiteUpdate) (CheckinSiteView, error) {
	update.SiteID = strings.TrimSpace(update.SiteID)
	if update.SiteID == "" {
		return CheckinSiteView{}, errors.New("site_id is required")
	}
	if update.ProtocolMode != nil {
		mode := strings.TrimSpace(*update.ProtocolMode)
		if !isValidCheckinProtocolMode(mode) {
			return CheckinSiteView{}, errors.New("invalid check-in protocol_mode")
		}
		update.ProtocolMode = &mode
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.checkinActive != nil {
		return CheckinSiteView{}, errCheckinRunning
	}
	return a.store.updateCheckinSite(ctx, update)
}

func (a *application) checkinLogs(ctx context.Context, siteID string, limit int, beforeID int64) ([]CheckinLogEntry, error) {
	siteID = strings.TrimSpace(siteID)
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		return nil, errors.New("check-in logs limit cannot exceed 200")
	}
	if beforeID < 0 {
		return nil, errors.New("before_id must not be negative")
	}
	return a.store.checkinLogs(ctx, siteID, limit, beforeID)
}

func (a *application) startCheckin(ctx context.Context, siteIDs []string) (CheckinBatchStatus, error) {
	status, _, errStart := a.startCheckinWithDone(ctx, siteIDs)
	return status, errStart
}

func (a *application) startCheckinWithDone(ctx context.Context, siteIDs []string) (CheckinBatchStatus, <-chan struct{}, error) {
	ids, errIDs := normalizeCheckinSiteIDs(siteIDs)
	if errIDs != nil {
		return CheckinBatchStatus{}, nil, errIDs
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if errContext := a.ctx.Err(); errContext != nil {
		return CheckinBatchStatus{}, nil, errors.New("plugin is shutting down")
	}
	if a.checkinActive != nil {
		return CheckinBatchStatus{}, a.checkinActive.done, errCheckinRunning
	}

	settings, errSettings := a.store.settings(ctx)
	if errSettings != nil {
		return CheckinBatchStatus{}, nil, errSettings
	}
	siteProxies, errProxies := a.store.siteProxyURLs(ctx)
	if errProxies != nil {
		return CheckinBatchStatus{}, nil, errProxies
	}
	batchID, errID := newUUID()
	if errID != nil {
		return CheckinBatchStatus{}, nil, errID
	}
	slot := a.nowFunc().UTC().Format("2006-01-02 15:04")
	sites, err := a.store.claimCheckinSites(ctx, slot, ids)
	if err != nil {
		return CheckinBatchStatus{}, nil, err
	}
	if len(sites) == 0 {
		return CheckinBatchStatus{}, nil, errNoCheckinSites
	}
	status, done := a.launchCheckinLocked("manual", batchID, sites, siteProxies, settings)
	return status, done, nil
}

func (a *application) launchCheckinLocked(trigger, batchID string, sites []CheckinSiteSecret, siteProxies map[string]string, settings Settings) (CheckinBatchStatus, <-chan struct{}) {
	status := CheckinBatchStatus{
		ID:        batchID,
		Trigger:   trigger,
		Status:    "running",
		StartedAt: time.Now().UTC(),
		Total:     len(sites),
	}
	active := &activeCheckinBatch{
		status: status,
		done:   make(chan struct{}),
	}
	a.checkinActive = active
	exec := a.checkinExec
	a.wg.Add(1)
	go a.runCheckinBatch(active, exec, sites, siteProxies, settings)
	return status, active.done
}

type checkinWorkerOutcome struct {
	result      CheckinResult
	providerIDs []string
}

func (a *application) runCheckinBatch(active *activeCheckinBatch, exec checkinExecutor, sites []CheckinSiteSecret, siteProxies map[string]string, settings Settings) {
	defer a.wg.Done()
	batchID := active.status.ID
	trigger := active.status.Trigger
	workers := settings.Concurrency
	if workers < 1 {
		workers = 1
	}
	if workers > len(sites) {
		workers = len(sites)
	}

	jobs := make(chan CheckinSiteSecret, len(sites))
	outcomes := make(chan checkinWorkerOutcome, len(sites))
	for _, site := range sites {
		jobs <- site
	}
	close(jobs)

	var workersWG sync.WaitGroup
	workersWG.Add(workers)
	for range workers {
		go func() {
			defer workersWG.Done()
			for site := range jobs {
				proxyURL := strings.TrimSpace(siteProxies[site.Origin])
				if proxyURL == "" {
					proxyURL = strings.TrimSpace(settings.GlobalProxy)
				}
				res := exec.Execute(a.ctx, site, proxyURL, settings)
				res.SiteID = site.ID
				if res.ObservedAt.IsZero() {
					res.ObservedAt = time.Now().UTC()
				}
				if !isConcreteCheckinProtocol(res.Protocol) {
					res.Protocol = ""
				}
				if !isConcreteCheckinProtocol(res.DetectedProtocol) {
					res.DetectedProtocol = ""
				}
				res.Unit = sanitizeCheckinText(res.Unit, site.Token, proxyURL, maxCheckinUnitLength, settings.GlobalProxy, site.RefreshToken)
				res.Message = sanitizeCheckinText(res.Message, site.Token, proxyURL, maxCheckinMessageLength, settings.GlobalProxy, site.RefreshToken)
				res.Error = sanitizeCheckinText(res.Error, site.Token, proxyURL, maxCheckinMessageLength, settings.GlobalProxy, site.RefreshToken)

				if errSave := a.store.recordCheckinResult(context.Background(), batchID, trigger, res); errSave != nil {
					res.Status = checkinStatusFailed
					res.Error = "failed to persist check-in result"
				}
				outcomes <- checkinWorkerOutcome{
					result:      res,
					providerIDs: site.ProviderIDs,
				}
			}
		}()
	}
	go func() {
		workersWG.Wait()
		close(outcomes)
	}()

	var (
		refreshProviderIDs []string
		seenRefresh        = make(map[string]struct{})
	)
	for outcome := range outcomes {
		succeeded := outcome.result.Status == checkinStatusSuccess || outcome.result.Status == checkinStatusAlreadyCheckedIn
		if outcome.result.Status == checkinStatusSuccess {
			for _, pid := range outcome.providerIDs {
				if _, ok := seenRefresh[pid]; !ok {
					seenRefresh[pid] = struct{}{}
					refreshProviderIDs = append(refreshProviderIDs, pid)
				}
			}
		}
		a.mu.Lock()
		if a.checkinActive == active {
			a.checkinActive.status.Completed++
			if succeeded {
				a.checkinActive.status.Succeeded++
			} else {
				a.checkinActive.status.Failed++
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
	if a.checkinActive == active {
		a.checkinActive = nil
	}
	close(active.done)
	if len(refreshProviderIDs) > 0 && a.ctx.Err() == nil {
		a.enqueueFollowupRefreshLocked(refreshProviderIDs)
	}
	a.mu.Unlock()
}

func (a *application) enqueueFollowupRefreshLocked(ids []string) {
	if len(ids) == 0 || a.ctx.Err() != nil {
		return
	}
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			a.pendingRefreshIDs[trimmed] = struct{}{}
		}
	}
	a.drainPendingRefreshLocked()
}

func (a *application) drainPendingRefreshLocked() {
	if len(a.pendingRefreshIDs) == 0 || a.ctx.Err() != nil || a.active != nil {
		return
	}
	existingIDs, errIDs := a.store.providerIDs(a.ctx)
	if errIDs != nil {
		a.schedulePendingRefreshRetryLocked()
		return
	}
	validSet := make(map[string]struct{}, len(existingIDs))
	for _, id := range existingIDs {
		validSet[id] = struct{}{}
	}
	batchIDs := make([]string, 0, len(a.pendingRefreshIDs))
	for id := range a.pendingRefreshIDs {
		if _, ok := validSet[id]; ok {
			batchIDs = append(batchIDs, id)
		} else {
			delete(a.pendingRefreshIDs, id)
		}
	}
	if len(batchIDs) == 0 {
		return
	}
	sort.Strings(batchIDs)
	_, _, errStart := a.startRefreshLocked(a.ctx, "auto", batchIDs)
	if errStart == nil || errors.Is(errStart, errNoProviders) {
		for _, id := range batchIDs {
			delete(a.pendingRefreshIDs, id)
		}
		return
	}
	if errors.Is(errStart, errRefreshRunning) {
		return
	}
	a.schedulePendingRefreshRetryLocked()
}

func (a *application) schedulePendingRefreshRetryLocked() {
	if a.pendingRefreshRetryScheduled || a.ctx.Err() != nil {
		return
	}
	delay := a.pendingRefreshRetryDelay
	if delay <= 0 {
		delay = 5 * time.Second
	}
	a.pendingRefreshRetryScheduled = true
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-a.ctx.Done():
			a.mu.Lock()
			a.pendingRefreshRetryScheduled = false
			a.mu.Unlock()
			return
		case <-timer.C:
		}
		a.mu.Lock()
		a.pendingRefreshRetryScheduled = false
		a.drainPendingRefreshLocked()
		a.mu.Unlock()
	}()
}

func resolveCheckinLocation(settings Settings) *time.Location {
	loc, _ := effectiveCheckinLocation(settings)
	return loc
}

func effectiveCheckinLocation(settings Settings) (*time.Location, string) {
	for _, candidate := range []string{settings.CheckinTimezone, settings.CleanupTimezone, settings.UsageTimezone} {
		if name := strings.TrimSpace(candidate); name != "" {
			if loc, err := time.LoadLocation(name); err == nil {
				return loc, name
			}
		}
	}
	return time.Local, ""
}

func (plan checkinDayPlan) canStart(now time.Time, settings Settings) bool {
	local := now.In(resolveCheckinLocation(settings))
	hhmm := local.Format("15:04")
	return settings.CheckinAutoEnabled && !plan.Consumed && plan.Minute != "" &&
		local.Format(time.DateOnly) == plan.Date && plan.Minute <= hhmm && hhmm <= settings.CheckinScheduleEnd
}

func (a *application) runCheckinTick() (<-chan struct{}, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.checkinActive != nil {
		return nil, false
	}
	now := a.nowFunc()
	settings, plan, err := a.store.checkinSettingsForDay(a.ctx, now)
	if err != nil || !plan.canStart(now, settings) {
		return nil, false
	}
	proxies, err := a.store.siteProxyURLs(a.ctx)
	if err != nil {
		return nil, false
	}
	id, err := newUUID()
	if err != nil {
		return nil, false
	}
	sites, err := a.store.claimAutoCheckinSites(a.ctx, a.nowFunc, settings, plan)
	if err != nil || len(sites) == 0 {
		return nil, false
	}
	_, done := a.launchCheckinLocked("auto", id, sites, proxies, settings)
	return done, true
}

func (a *application) runCheckinScheduler() {
	defer a.wg.Done()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-a.checkinNotify:
		case <-ticker.C:
		}
		if a.ctx.Err() != nil {
			return
		}
		a.runCheckinTick()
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
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"checkin_schedule_start", update.CheckinScheduleStart},
		{"checkin_schedule_end", update.CheckinScheduleEnd},
	} {
		if field.value != nil && !checkinTimePattern.MatchString(*field.value) {
			return fmt.Errorf("%s must use 24-hour HH:MM format", field.name)
		}
	}
	if update.CheckinTimezone != nil {
		*update.CheckinTimezone = strings.TrimSpace(*update.CheckinTimezone)
		if *update.CheckinTimezone != "" {
			if len(*update.CheckinTimezone) > 100 {
				return errors.New("checkin_timezone must not exceed 100 characters")
			}
			if _, errTimezone := time.LoadLocation(*update.CheckinTimezone); errTimezone != nil {
				return errors.New("checkin_timezone must be a valid IANA timezone")
			}
		}
	}
	return nil
}

func normalizeCheckinSiteIDs(ids []string) ([]string, error) {
	if len(ids) > maxProviders {
		return nil, fmt.Errorf("at most %d check-in site IDs can be triggered", maxProviders)
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, errors.New("site ID must not be empty")
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, errors.New("site IDs must be unique")
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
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
