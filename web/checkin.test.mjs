import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const indexHTMLPath = path.join(__dirname, 'index.html');

function loadCheckinHelpersFromHTML() {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const startMarker = '// @checkin-helpers:start';
  const endMarker = '// @checkin-helpers:end';
  const start = html.indexOf(startMarker);
  const end = html.indexOf(endMarker);
  assert.ok(start !== -1 && end !== -1 && end > start, 'missing @checkin-helpers block in web/index.html');
  const block = html.slice(start + startMarker.length, end);
  const wrapper = `${block}
exports.parseCheckinScheduleRange = typeof parseCheckinScheduleRange === 'function' ? parseCheckinScheduleRange : undefined;
exports.resolveEffectiveCheckinTimezone = resolveEffectiveCheckinTimezone;
exports.checkinAutoTriggerStatusText = typeof checkinAutoTriggerStatusText === 'function' ? checkinAutoTriggerStatusText : undefined;
exports.buildCheckinSitePatch = buildCheckinSitePatch;
exports.checkinStatusPresentation = checkinStatusPresentation;
exports.checkinMessageKey = typeof checkinMessageKey === 'function' ? checkinMessageKey : undefined;
exports.formatCheckinDetail = typeof formatCheckinDetail === 'function' ? formatCheckinDetail : undefined;
exports.createCheckinCoordinator = createCheckinCoordinator;
exports.createCheckinAutosaveController = typeof createCheckinAutosaveController === 'function' ? createCheckinAutosaveController : undefined;
`;
  const helpers = {};
  vm.compileFunction(wrapper, ['exports'], { filename: 'web/index.html#checkin-helpers' })(helpers);
  return helpers;
}

function checkinTranslations() {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  return JSON.parse(html.match(/<script id="translations" type="application\/json">([\s\S]*?)<\/script>/)[1]);
}

function checkinTranslate(locale = 'zh-CN') {
  const entries = checkinTranslations()[locale];
  return (key, values = {}) => (entries[key] || key).replace(/\{(\w+)\}/g, (_, name) => values[name] ?? `{${name}}`);
}

test('checkin auto trigger renders four states in every locale', () => {
  const translations = checkinTranslations();
  const statusText = loadCheckinHelpersFromHTML().checkinAutoTriggerStatusText;
  assert.equal(typeof statusText, 'function');
  const keys = ['autoTriggerTodayAt', 'autoTriggerTodayUnknown', 'autoTriggerNotTodayWithLast', 'autoTriggerNotTodayNoHistory'];
  const expected = {
    'zh-CN': ['今日自动签到：已触发（{time}）', '今日自动签到：已触发（时间未知）', '今日自动签到：未触发 · 上次触发：{time}', '今日自动签到：未触发（暂无自动触发记录）'],
    'zh-TW': ['今日自動簽到：已觸發（{time}）', '今日自動簽到：已觸發（時間未知）', '今日自動簽到：未觸發 · 上次觸發：{time}', '今日自動簽到：未觸發（暫無自動觸發記錄）'],
    en: ["Today's automatic check-in: Triggered ({time})", "Today's automatic check-in: Triggered (time unknown)", "Today's automatic check-in: Not triggered · Last trigger: {time}", "Today's automatic check-in: Not triggered (no automatic trigger records)"],
    ru: ['Автоматическая отметка сегодня: запущена ({time})', 'Автоматическая отметка сегодня: запущена (время неизвестно)', 'Автоматическая отметка сегодня: не запущена · Последний запуск: {time}', 'Автоматическая отметка сегодня: не запущена (записей об автоматических запусках нет)']
  };
  for (const [locale, texts] of Object.entries(expected)) {
    const translate = checkinTranslate(locale);
    for (const [i, key] of keys.entries()) assert.equal(translations[locale]['checkin.' + key], texts[i]);
    const precise = '2026-12-03T08:30:05+09:00';
    const states = [
      { checkin_today_auto_triggered: true, checkin_today_auto_triggered_at: precise },
      { checkin_today_auto_triggered: true, checkin_last_auto_triggered_at: precise },
      { checkin_today_auto_triggered: false, checkin_last_auto_triggered_at: precise },
      { checkin_today_auto_triggered: false }
    ];
    for (const [i, settings] of states.entries()) {
      assert.equal(statusText({ checkin_auto_enabled: false, ...settings }, translate), texts[i].replace('{time}', '2026-12-03 08:30:05'));
    }
    for (const invalid of ['', 'not-a-time', null, 42]) {
      assert.equal(statusText({ checkin_today_auto_triggered: true, checkin_today_auto_triggered_at: invalid, checkin_last_auto_triggered_at: precise }, translate), texts[1]);
      assert.equal(statusText({ checkin_today_auto_triggered: false, checkin_last_auto_triggered_at: invalid }, translate), texts[3]);
    }
    assert.equal(statusText({}, translate), '—');
    assert.equal(statusText({ checkin_today_auto_triggered: 'false' }, translate), '—');
  }
});

test('checkin auto trigger trusts backend status across browser dates', t => {
  const statusText = loadCheckinHelpersFromHTML().checkinAutoTriggerStatusText;
  assert.equal(typeof statusText, 'function');
  const oldTimezone = process.env.TZ;
  try {
    process.env.TZ = 'America/Los_Angeles';
    t.mock.timers.enable({ apis: ['Date'], now: Date.parse('2026-12-03T10:00:00Z') });
    assert.equal(new Date().getDate(), 3);
    assert.equal(new Date('2026-12-03T08:30:05+09:00').getDate(), 2);
    assert.equal(statusText({ checkin_today_auto_triggered: true, checkin_today_auto_triggered_at: '2026-12-03T08:30:05+09:00' }, checkinTranslate()), '今日自动签到：已触发（2026-12-03 08:30:05）');
    assert.equal(new Date('2026-12-03T23:59:40+14:00').getDate(), new Date().getDate());
    assert.equal(statusText({ checkin_today_auto_triggered: false, checkin_last_auto_triggered_at: '2026-12-03T23:59:40+14:00' }, checkinTranslate()), '今日自动签到：未触发 · 上次触发：2026-12-03 23:59:40');
  } finally {
    t.mock.timers.reset();
    if (oldTimezone === undefined) delete process.env.TZ;
    else process.env.TZ = oldTimezone;
  }
});

test('checkin range form validates endpoints and keeps boundary minutes', () => {
  const { parseCheckinScheduleRange: parse } = loadCheckinHelpersFromHTML();
  assert.equal(typeof parse, 'function');
  assert.deepEqual(parse('00:00', '23:59'), { start: '00:00', end: '23:59' });
  assert.deepEqual(parse('08:30', '08:30'), { start: '08:30', end: '08:30' });
  for (const invalid of ['', '   ', '24:00', '8:30', '12:60', '08:30\n', ' 08:30']) {
    assert.throws(() => parse(invalid, '23:59'), { i18nKey: 'checkin.errorScheduleTime' });
    assert.throws(() => parse('00:00', invalid), { i18nKey: 'checkin.errorScheduleTime' });
  }
  assert.throws(() => parse('11:00', '08:00'), { i18nKey: 'checkin.errorScheduleRange' });
});

test('resolveEffectiveCheckinTimezone falls back checkin -> cleanup -> usage -> empty', () => {
  const helpers = loadCheckinHelpersFromHTML();
  assert.equal(
    helpers.resolveEffectiveCheckinTimezone({ checkin_timezone: 'Asia/Tokyo', cleanup_timezone: 'Asia/Shanghai', usage_timezone: 'UTC' }),
    'Asia/Tokyo'
  );
  assert.equal(
    helpers.resolveEffectiveCheckinTimezone({ checkin_timezone: '', cleanup_timezone: 'Asia/Shanghai', usage_timezone: 'UTC' }),
    'Asia/Shanghai'
  );
  assert.equal(
    helpers.resolveEffectiveCheckinTimezone({ checkin_timezone: '', cleanup_timezone: '', usage_timezone: 'UTC' }),
    'UTC'
  );
  assert.equal(helpers.resolveEffectiveCheckinTimezone({}), '');
});

test('buildCheckinSitePatch sends only changed fields and preserves/clears token explicitly', () => {
  const helpers = loadCheckinHelpersFromHTML();
  const baseSite = {
    id: 'site-1',
    enabled: false,
    protocol_mode: 'auto',
    token_configured: true
  };

  assert.equal(
    helpers.buildCheckinSitePatch(baseSite, { enabled: false, protocolMode: 'auto', tokenDraft: '   ' }),
    null
  );

  assert.deepEqual(
    helpers.buildCheckinSitePatch(baseSite, { enabled: true, protocolMode: 'chat', tokenDraft: '' }),
    { site_id: 'site-1', enabled: true, protocol_mode: 'chat' }
  );

  assert.deepEqual(
    helpers.buildCheckinSitePatch(baseSite, { enabled: false, protocolMode: 'auto', tokenDraft: '  new-tok-123  ' }),
    { site_id: 'site-1', token: 'new-tok-123' }
  );

  assert.deepEqual(
    helpers.buildCheckinSitePatch(baseSite, { clearToken: true }),
    { site_id: 'site-1', token: '' }
  );
});

test('checkinStatusPresentation maps all status values cleanly', () => {
  const helpers = loadCheckinHelpersFromHTML();
  assert.deepEqual(helpers.checkinStatusPresentation('success'), { className: 'ok', labelKey: 'checkin.statusSuccess' });
  assert.deepEqual(helpers.checkinStatusPresentation('already_checked_in'), { className: 'ok', labelKey: 'checkin.statusAlready' });
  assert.deepEqual(helpers.checkinStatusPresentation('token_expired'), { className: 'error', labelKey: 'checkin.statusExpired' });
  assert.deepEqual(helpers.checkinStatusPresentation('unsupported'), { className: 'warn', labelKey: 'checkin.statusUnsupported' });
  assert.deepEqual(helpers.checkinStatusPresentation('failed'), { className: 'error', labelKey: 'checkin.statusFailed' });
  assert.deepEqual(helpers.checkinStatusPresentation(''), { className: '', labelKey: 'checkin.statusNever' });
});

test('createCheckinCoordinator orchestrates settings, site updates, runs, logs, and error forwarding', async () => {
  const helpers = loadCheckinHelpersFromHTML();
  let state = {
    settings: {
      checkin_auto_enabled: false,
      checkin_schedule_start: '08:00',
      checkin_schedule_end: '11:00',
      checkin_today_plan_time: '08:45',
      checkin_timezone: ''
    },
    checkin_sites: [
      { id: 's-1', origin: 'https://s1.example.com', name: 'Site1', enabled: true, protocol_mode: 'auto', token_configured: true, token_hint: '****1111' }
    ],
    active_checkin: null,
    latest_checkin_logs: []
  };
  let logs = [];
  let renderCount = 0;
  let rejectRunWithConflict = false;

  const requests = [];
  const coordinator = helpers.createCheckinCoordinator({
    apiPrefix: '/v0/management/sub2api-hub',
    getState: () => state,
    setLogs: next => { logs = next; },
    onChanged: () => { renderCount++; },
    writeSettings: async body => {
      requests.push({ url: '/v0/management/sub2api-hub/settings', method: 'PUT', body });
      state.settings = { ...state.settings, ...body, checkin_today_plan_time: '08:47' };
      return state.settings;
    },
    authFetch: async (url, options = {}) => {
      requests.push({ url, method: options.method || 'GET', body: options.body ? JSON.parse(options.body) : null });
      if (url.endsWith('/settings') && options.method === 'PUT') {
        const body = JSON.parse(options.body);
        return { ...state.settings, ...body };
      }
      if (url.endsWith('/checkin/site') && options.method === 'PUT') {
        const body = JSON.parse(options.body);
        return { site: { ...state.checkin_sites[0], ...body, token_configured: body.token === '' ? false : true, token_hint: body.token === '' ? '' : '****9999' } };
      }
      if (url.endsWith('/checkin/run') && options.method === 'POST') {
        if (rejectRunWithConflict) {
          const err = new Error('a check-in task is already running');
          err.status = 409;
          throw err;
        }
        return { id: 'chk-1', trigger: 'manual', status: 'running', total: 1, completed: 0, succeeded: 0, failed: 0 };
      }
      if (url.includes('/checkin/logs')) {
        return { logs: [{ id: 10, site_id: 's-1', status: 'success', message: 'ok' }] };
      }
      return {};
    }
  });

  // 1. Save check-in settings
  const saved = await coordinator.saveSettings({ enabled: true, scheduleStart: '08:30', scheduleEnd: '12:05', timezone: 'Asia/Shanghai' });
  assert.deepEqual(requests[0]?.body, { checkin_auto_enabled: true, checkin_schedule_start: '08:30', checkin_schedule_end: '12:05', checkin_timezone: 'Asia/Shanghai' });
  assert.equal(saved.checkin_today_plan_time, '08:47');

  // 2. Save site token & clear token
  await coordinator.saveSite('s-1', { enabled: true, protocolMode: 'qingxiang', tokenDraft: 'tok-abc-9999' });
  assert.equal(state.checkin_sites[0].protocol_mode, 'qingxiang');
  assert.equal(state.checkin_sites[0].token_hint, '****9999');

  await coordinator.clearSiteToken('s-1');
  assert.equal(state.checkin_sites[0].token_configured, false);

  // 3. Run single-site check-in -> prevents concurrent re-entry while active_checkin is set
  await coordinator.runCheckin(['s-1']);
  assert.equal(state.active_checkin?.id, 'chk-1');
  await assert.rejects(() => coordinator.runCheckin([]), /already running|checkinRunning/i);

  // Clear active_checkin and verify 409 propagation from server
  state.active_checkin = null;
  rejectRunWithConflict = true;
  await assert.rejects(() => coordinator.runCheckin([]), err => err.status === 409);

  // 4. Load logs with site filter
  await coordinator.loadLogs('s-1');
  assert.equal(logs.length, 1);
  assert.equal(logs[0].site_id, 's-1');
  assert.ok(requests.some(r => r.url === '/v0/management/sub2api-hub/checkin/logs?site_id=s-1&limit=100'));
  assert.ok(renderCount >= 4);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

function settingsPageFixture() {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const getFunction = name => html.match(new RegExp(`^    (?:async )?function ${name}\\(.*?^    \\}`, 'ms'))?.[0] || '';
  const controls = Object.fromEntries(Object.entries({
    usageDays: '30', usageStartDate: '', usageEndDate: '', usageTimezone: 'Asia/Tokyo', retryCount: '0',
    concurrency: '4', timeoutSeconds: '15', intervalMinutes: '60', globalProxy: 'http://fixture.example',
    cleanupHour: '3', cleanupAutoDays: '30', cleanupTimezone: 'Asia/Shanghai',
    checkinScheduleStart: '07:31', checkinScheduleEnd: '09:31', checkinTodayPlan: '', checkinEffectiveTz: '', checkinAutoTriggerStatus: ''
  }).map(([key, value]) => [key, { value }]));
  const requests = [], messages = [];
  const authFetch = (url, options = {}) => {
    const request = { ...deferred(), url, method: options.method || 'GET', body: options.body && JSON.parse(options.body) };
    requests.push(request);
    return request.promise;
  };
  const el = id => controls[id] ||= {};
  const document = { querySelector: () => ({ checked: true }) };
  const translate = checkinTranslate();
  const t = (key, params) => params?.tz || (key.startsWith('checkin.autoTrigger') ? translate(key, params) : key);
  const noop = () => {};
  const block = html.split('// @provider-name-helpers:start')[1].split('// @provider-name-helpers:end')[0];
  const writer = html.match(/^    const settingsWriter = createSettingsWriter\(\{.*?^    \}\);/ms)?.[0] || '';
  const methods = ['createSessionLoginRunner', 'saveCleanupSettings', 'saveSettings', 'clearGlobalProxy', 'reloadState', 'reloadEverything', 'readSettingsSnapshot', 'renderCheckinScheduleMeta', 'renderCheckinSettings', 'resolveEffectiveCheckinTimezone', 'checkinAutoTriggerStatusText', 'createSettingsWriter'];
  const page = vm.compileFunction(`
    requireBlock();
    ${block}
    ${methods.map(getFunction).join('\n')}
    const API = '/v0/management/sub2api-hub';
    let state = {providers:[{id:'p'}],settings:{checkin_today_plan_time:'08:30'}};
    let checkinLogs = [], checkinLogSiteFilter = '';
    const sessionLoginRunner = createSessionLoginRunner({});
    const checkinCoordinator = {isMutating: () => false};
    const nameCoordinator = createProviderNameCoordinator({isLoggedIn:()=>true,isMutating:()=>false,setState:s=>{state=s;},getState:()=>state,syncCandidatesFromState:noop,getCandidates:()=>[]});
    const renderMonitor = noop, syncCleanupProviderLabels = noop, renderBatch = noop, renderSettings = noop, renderCleanupPage = noop, renderProviderConfig = noop, loadCandidates = noop, isISODate = () => true;
    const toast = message => messages.push(message);
    const renderCheckinPage = () => { if (typeof renderCheckinScheduleMeta === 'function') renderCheckinScheduleMeta(); };
    const renderAll = renderCheckinPage;
    ${writer}
    return {saveCleanupSettings,saveSettings,clearGlobalProxy,reloadState,reloadEverything,renderCheckinSettings,sessionLoginRunner,saveSettingsPatch:settingsWriter.save,getState:()=>state};
  `, ['authFetch', 'el', 'document', 't', 'noop', 'messages', 'requireBlock'])(authFetch, el, document, t, noop, messages, noop);
  return { ...page, controls, requests, messages };
}

const afterTurn = () => new Promise(resolve => setImmediate(resolve));
const snapshot = (minute, timezone = 'UTC') => ({ providers: [{ id: 'p' }], settings: { checkin_today_plan_time: minute, checkin_effective_timezone: timezone } });

test('checkin auto trigger polling and settings writes keep status and drafts', { timeout: 2000 }, async () => {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  assert.match(html, /<section class="band">\s*<div class="section-head">\s*<h3 data-i18n="checkin.settingsTitle">[\s\S]*?id="checkinTodayPlan">[^<]*<\/output><\/p>\s*<p class="muted small"><output id="checkinAutoTriggerStatus">—<\/output><\/p>\s*<div class="checkin-settings-grid">/);
  const f = settingsPageFixture();
  const notTriggered = { ...snapshot('08:47'), settings: { ...snapshot('08:47').settings, checkin_auto_enabled: true, checkin_today_auto_triggered: false } };
  const triggered = { ...snapshot('08:47'), settings: { ...snapshot('08:47').settings, checkin_auto_enabled: true, checkin_today_auto_triggered: true, checkin_today_auto_triggered_at: '2026-12-03T08:30:05Z', checkin_last_auto_triggered_at: '2026-12-03T08:30:05Z' } };
  let read = f.reloadState(false);
  f.requests.at(-1).resolve(notTriggered);
  await read;
  assert.equal(f.controls.checkinAutoTriggerStatus.textContent, '今日自动签到：未触发（暂无自动触发记录）');
  read = f.reloadState(false);
  f.requests.at(-1).resolve(triggered);
  await read;
  const assertPreciseAndDrafts = () => {
    assert.equal(f.controls.checkinAutoTriggerStatus.textContent, '今日自动签到：已触发（2026-12-03 08:30:05）');
    assert.equal(f.controls.checkinTodayPlan.textContent, '08:47');
    assert.equal(f.controls.checkinScheduleStart.value, '07:31');
    assert.equal(f.controls.checkinScheduleEnd.value, '09:31');
  };
  assertPreciseAndDrafts();
  const staleRead = f.reloadState(false);
  const save = f.saveSettingsPatch({ checkin_auto_enabled: false });
  await afterTurn();
  assert.deepEqual(f.requests.map(r => r.method), ['GET', 'GET', 'GET', 'PUT']);
  assert.deepEqual(f.requests[3].body, { checkin_auto_enabled: false });
  assert.ok(f.requests.slice(0, 3).every(r => r.url.endsWith('/state')));
  assert.ok(f.requests[3].url.endsWith('/settings'));
  f.requests[3].resolve({ ...triggered.settings, checkin_auto_enabled: false });
  await save;
  assertPreciseAndDrafts();
  f.requests[2].resolve(notTriggered);
  await staleRead;
  assertPreciseAndDrafts();
  assert.equal(f.requests.length, 4);
  assert.equal(f.getState().settings.checkin_auto_enabled, false);
});

test('checkin plan display updates without rewriting schedule drafts', { timeout: 2000 }, async () => {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  for (const id of ['checkinScheduleStart', 'checkinScheduleEnd']) assert.match(html, new RegExp(`id="${id}" type="time" step="60"`));
  assert.match(html, /id="checkinTodayPlan"/);
  for (const key of ['scheduleStart', 'scheduleEnd', 'todayPlan', 'errorScheduleTime', 'errorScheduleRange']) {
    assert.equal(html.match(new RegExp(`"checkin\\.${key}":`, 'g'))?.length, 4);
  }
  const f = settingsPageFixture();
  for (const minute of ['08:47', '']) {
    const poll = f.reloadState();
    f.requests.at(-1).resolve(snapshot(minute));
    await poll;
    assert.equal(f.controls.checkinTodayPlan.textContent, minute || '—');
    assert.equal(f.controls.checkinScheduleStart.value, '07:31');
    assert.equal(f.controls.checkinScheduleEnd.value, '09:31');
  }
});

for (const [method, poll, zone] of [
  ['saveCleanupSettings', 'reloadState', 'Asia/Shanghai'], ['saveSettings', 'reloadState', 'Asia/Tokyo'],
  ['saveSettings', 'reloadEverything', 'Asia/Tokyo']
]) {
  test(`${method} keeps the new plan when ${poll} returns late`, { timeout: 2000 }, async () => {
    const f = settingsPageFixture();
    const staleRead = f[poll]();
    const save = f[method]();
    await afterTurn();
    assert.deepEqual(f.requests.map(r => r.method), ['GET', 'PUT']);
    f.requests[1].resolve(snapshot('08:47', zone).settings);
    await save;
    f.requests[0].resolve(snapshot('08:30'));
    await staleRead;
    assert.equal(f.getState().settings.checkin_today_plan_time, '08:47');
    assert.equal(f.controls.checkinTodayPlan.textContent, '08:47');
    assert.equal(f.controls.checkinEffectiveTz.textContent, zone);
    assert.equal(f.controls.checkinScheduleStart.value, '07:31');
  });
}

for (const fail of [false, true]) {
  test(`settings PUTs serialize even when the first request ${fail ? 'fails' : 'succeeds'}`, { timeout: 2000 }, async () => {
    const f = settingsPageFixture();
    const a = f.saveSettings();
    const aCheck = fail ? assert.rejects(a, /fixture failure/) : a;
    const b = f.clearGlobalProxy();
    await afterTurn();
    assert.equal(f.requests.length, 1);
    await f.reloadState();
    assert.equal(f.requests.length, 1);
    if (fail) f.requests[0].reject(new Error('fixture failure'));
    else f.requests[0].resolve({ ...snapshot('08:47').settings, global_proxy_configured: true });
    await aCheck;
    await afterTurn();
    assert.equal(f.requests[1].body.global_proxy, '');
    f.requests[1].resolve({ ...snapshot('08:48').settings, global_proxy_configured: false });
    await b;
    assert.equal(f.getState().settings.global_proxy_configured, false);
    assert.equal(f.controls.checkinTodayPlan.textContent, '08:48');
  });
}

for (const unauthorized of [false, true]) {
  test(`settings from a prior session skip queued writes and ignore stale ${unauthorized ? '401' : 'success'}`, { timeout: 2000 }, async () => {
    const f = settingsPageFixture();
    const a = f.saveSettings();
    const b = f.clearGlobalProxy();
    await afterTurn();
    f.sessionLoginRunner.invalidateSession();
    const c = f.saveCleanupSettings();
    await afterTurn();
    assert.equal(f.requests.length, 1);
    if (unauthorized) f.requests[0].reject(Object.assign(new Error('old key'), { status: 401 }));
    else f.requests[0].resolve(snapshot('08:47').settings);
    await Promise.all([a, b]);
    await afterTurn();
    assert.equal(f.getState().settings.checkin_today_plan_time, '08:30');
    assert.equal(f.messages.length, 0);
    assert.equal(f.requests.length, 2);
    assert.equal(f.requests[1].body.cleanup_timezone, 'Asia/Shanghai');
    f.requests[1].resolve(snapshot('08:48').settings);
    await c;
    assert.equal(f.controls.checkinTodayPlan.textContent, '08:48');
  });
}

function cardFixture(id = 'site-a') {
  const fields = {};
  for (const key of ['.checkin-token', '.checkin-refresh-token', '.checkin-enabled', '.checkin-clear-token', '.checkin-clear-refresh-token', '.checkin-run-site']) {
    const listeners = new Map();
    fields[key] = { value: '', checked: true, isConnected: true, selectionStart: 0, selectionEnd: 0,
      addEventListener(type, fn) { listeners.set(type, fn); },
      dispatch(type, detail = {}) {
        const event = { target: this, currentTarget: this, prevented: false, preventDefault() { this.prevented = true; }, ...detail };
        listeners.get(type)?.(event);
        return event;
      }
    };
  }
  return { dataset: { siteId: id }, fields, querySelector: key => fields[key] };
}

function autosaveFixture(fetchHook) {
  const helpers = loadCheckinHelpersFromHTML();
  let state = { checkin_sites: [{ id: 'site-a', enabled: true, protocol_mode: 'auto', token_configured: false, refresh_token_configured: false }], active_checkin: null };
  let cards = [cardFixture()];
  const requests = [], errors = [], rootListeners = new Map(), documentListeners = new Map();
  const documentRoot = { addEventListener(type, fn) { documentListeners.set(type, fn); }, dispatch(type, pointerId = 1) { documentListeners.get(type)?.({ target: documentRoot, pointerId }); } };
  const root = { addEventListener(type, fn) { rootListeners.set(type, fn); }, dispatch(type, pointerId = 1) { const event = { target: root, pointerId }; rootListeners.get(type)?.(event); documentListeners.get(type)?.(event); } };
  const outside = { dispatch(type, pointerId = 1) { documentListeners.get(type)?.({ target: outside, pointerId }); } };
  let controller;
  const redraw = () => { for (const field of Object.values(cards[0].fields)) field.isConnected = false; const next = cardFixture(); for (const key of ['.checkin-token', '.checkin-refresh-token']) next.fields[key].value = cards[0].fields[key].value; cards = [next]; controller.bindCard(next); };
  let version = 0, changed = 0;
  const coordinator = helpers.createCheckinCoordinator({
    apiPrefix: '/test', getState: () => state, onChanged: () => { changed++; if (controller?.renderOrDefer) controller.renderOrDefer(redraw); else redraw(); }, onMutation: () => { version++; },
    authFetch: async (url, options) => {
      const body = JSON.parse(options.body);
      requests.push({ url, body, signal: options.signal });
      // 排队期间允许用户输入下一条草稿；同步清空在 submit/paste 的调用处断言。
      await fetchHook?.(requests.length, body);
      if (url.endsWith('/run')) return { id: 'batch' };
      const site = { ...state.checkin_sites[0] };
      if ('enabled' in body) site.enabled = body.enabled;
      for (const field of ['token', 'refresh_token']) if (field in body) {
        site[field + '_configured'] = body[field] !== '';
        site[field + '_hint'] = body[field] ? '****' + body[field].slice(-4) : '';
      }
      return { site };
    }
  });
  controller = helpers.createCheckinAutosaveController({
    coordinator, getCards: () => cards, getInteractionRoot: () => documentRoot, onError: error => errors.push(error),
    onSaved: () => { if (controller.renderOrDefer) controller.renderOrDefer(redraw); else redraw(); },
    onRun: ids => coordinator.runCheckin(ids, () => controller.flush(ids))
  });
  controller.bindCard(cards[0]);
  return { coordinator, controller, requests, errors, get state() { return state; }, get card() { return cards[0]; }, get changed() { return changed; }, get version() { return version; },
    redraw, root, outside, documentRoot,
    replaceState() { state = { ...state, checkin_sites: state.checkin_sites.map(s => ({...s})) }; }
  };
}

test('refresh token patches preserve blank values and clear independently', () => {
  const { buildCheckinSitePatch } = loadCheckinHelpersFromHTML();
  const site = { id: 's', protocol_mode: 'zz' };
  assert.equal(buildCheckinSitePatch(site, { tokenDraft: ' ', refreshTokenDraft: ' ' }), null);
  assert.deepEqual(buildCheckinSitePatch(site, { refreshTokenDraft: ' new-r ' }), { site_id: 's', refresh_token: 'new-r' });
  assert.deepEqual(buildCheckinSitePatch(site, { clearRefreshToken: true }), { site_id: 's', refresh_token: '' });
  assert.deepEqual(buildCheckinSitePatch(site, { clearToken: true }), { site_id: 's', token: '' });
  assert.deepEqual(buildCheckinSitePatch(site, { protocolMode: 'chat' }), { site_id: 's', protocol_mode: 'chat' });
});

test('autosave serializes paste enter blur and toggle intent', { timeout: 3000 }, async () => {
  for (const key of ['.checkin-token', '.checkin-refresh-token']) {
    const f = autosaveFixture();
    const input = f.card.fields[key];
    const paste = input.dispatch('paste', { clipboardData: { getData: () => 'private-value' } });
    assert.equal(paste.prevented, true);
    input.dispatch('keydown', { key: 'Enter' }); input.dispatch('blur');
    await f.controller.flush();
    assert.equal(f.requests.length, 1);
    assert.equal(input.value, '');
    input.value = 'composing'; input.dispatch('keydown', { key: 'Enter', isComposing: true });
    assert.equal(f.requests.length, 1);
    input.value = '';
  }
  const gate = deferred();
  const f = autosaveFixture(n => n === 1 ? gate.promise : undefined);
  const toggle = f.card.fields['.checkin-enabled'];
  toggle.checked = false; toggle.dispatch('change');
  toggle.checked = true; toggle.dispatch('change');
  gate.resolve(); await f.controller.flush();
  assert.deepEqual(f.requests.map(r => r.body.enabled), [false, true]);
  assert.equal(f.state.checkin_sites[0].enabled, true);
});

test('autosave restores only the latest failed draft and reports errors', { timeout: 3000 }, async () => {
  const gate = deferred();
  const f = autosaveFixture(n => n === 1 ? gate.promise : undefined);
  f.card.fields['.checkin-token'].value = 'sample-browser-draft';
  const saving = f.controller.submit('site-a');
  assert.equal(f.card.fields['.checkin-token'].value, '');
  f.redraw(); gate.reject(new Error('request contained sample-browser-draft'));
  await assert.rejects(saving);
  assert.equal(f.card.fields['.checkin-token'].value, 'sample-browser-draft');
  assert.equal(f.errors.length, 1);
  assert.ok(!JSON.stringify(f.errors).includes('sample-browser-draft'));
  await f.controller.submit('site-a'); await f.controller.flush();
  f.redraw(); assert.equal(f.card.fields['.checkin-token'].value, '');

  const late = deferred(), newer = autosaveFixture(n => n === 1 ? late.promise : undefined);
  newer.card.fields['.checkin-token'].value = 'old-draft';
  const old = newer.controller.submit('site-a');
  newer.card.fields['.checkin-token'].value = 'new-draft'; newer.card.fields['.checkin-token'].dispatch('input');
  late.reject(new Error('failed')); await assert.rejects(old);
  assert.equal(newer.card.fields['.checkin-token'].value, 'new-draft');
  await newer.controller.submit('site-a');

  const clear = autosaveFixture(() => { throw new Error('failed'); });
  clear.card.fields['.checkin-token'].value = 'keep-draft';
  await assert.rejects(clear.controller.submit('site-a', 'clear-refresh-token'));
  assert.equal(clear.card.fields['.checkin-token'].value, 'keep-draft');
});

test('checkin flush waits for all saves and blocks on failure', { timeout: 3000 }, async () => {
  for (const ids of [[], ['site-a']]) {
    const gate = deferred(), f = autosaveFixture(n => n === 1 ? gate.promise : undefined);
    f.card.fields['.checkin-refresh-token'].value = 'pending-refresh';
    const pending = f.controller.submit('site-a');
    const run = f.coordinator.runCheckin(ids, () => f.controller.flush(ids));
    await assert.rejects(f.coordinator.runCheckin(ids), /running/i);
    assert.equal(f.requests.filter(r => r.url.endsWith('/run')).length, 0);
    gate.resolve(); await pending; await run;
    assert.deepEqual(f.requests.map(r => r.url), ['/test/checkin/site', '/test/checkin/run']);
    assert.equal(f.state.checkin_sites[0].refresh_token_configured, true);
  }
  const gate = deferred(), f = autosaveFixture(() => gate.promise);
  f.card.fields['.checkin-token'].value = 'do-not-run';
  const pending = f.controller.submit('site-a');
  const run = f.coordinator.runCheckin([], () => f.controller.flush());
  gate.reject(new Error('write failed'));
  await assert.rejects(pending); await assert.rejects(run);
  assert.equal(f.requests.filter(r => r.url.endsWith('/run')).length, 0);
});

test('clear refresh token wins over pending save', { timeout: 3000 }, async () => {
  const gate = deferred(), f = autosaveFixture(n => n === 1 ? gate.promise : undefined);
  f.state.checkin_sites[0].token_configured = true;
  f.card.fields['.checkin-refresh-token'].value = 'save-then-clear';
  const first = f.controller.submit('site-a');
  const clear = f.controller.submit('site-a', 'clear-refresh-token');
  gate.resolve(); await first; await clear;
  assert.equal(f.state.checkin_sites[0].refresh_token_configured, false);
  assert.equal(f.state.checkin_sites[0].token_configured, true);
  assert.equal(f.requests[1].body.refresh_token, '');
});

test('autosave ignores stale state and logged out callbacks', { timeout: 3000 }, async () => {
  const gate = deferred(), f = autosaveFixture(() => gate.promise);
  f.card.fields['.checkin-token'].value = 'never-restore';
  const pending = f.controller.submit('site-a');
  // 先让请求真正进入传输层，再模拟退出。
  for (let step = 0; step < 8 && !f.requests.length; step++) await Promise.resolve();
  assert.equal(f.requests.length, 1);
  assert.equal(f.coordinator.isMutating(), true);
  const before = f.changed;
  f.controller.resetSession(); f.coordinator.resetSession();
  gate.resolve(); await assert.rejects(pending);
  assert.equal(f.changed, before);
  assert.equal(f.card.fields['.checkin-token'].value, '');
  assert.equal(f.errors.length, 0);
  assert.equal(f.coordinator.isMutating(), false);

  const delayed = deferred(), current = autosaveFixture(() => delayed.promise);
  current.card.fields['.checkin-token'].value = 'new-state-token';
  const saving = current.controller.submit('site-a');
  current.replaceState(); delayed.resolve(); await saving;
  assert.equal(current.state.checkin_sites[0].token_hint, '****oken');
  assert.ok(current.version >= 2);
});

test('pointerdown retains the original action through autosave redraw', { timeout: 3000 }, async () => {
  for (const action of ['.checkin-run-site', '.checkin-clear-token', '.checkin-clear-refresh-token']) {
    const gate = deferred();
    const f = autosaveFixture(n => n === 1 ? gate.promise : undefined);
    f.state.checkin_sites[0].token_configured = true;
    f.state.checkin_sites[0].refresh_token_configured = true;
    f.card.fields['.checkin-refresh-token'].value = 'pending-refresh';
    const saving = f.controller.submit('site-a');
    const original = f.card.fields[action];
    original.dispatch('pointerdown', { pointerId: 1 });
    gate.resolve(); await saving;
    assert.equal(original.isConnected, true, 'redraw removed pointer target before click');
    f.root.dispatch('pointerup');
    original.dispatch('click');
    await new Promise(resolve => setTimeout(resolve, 0));
    if (action === '.checkin-run-site') {
      assert.equal(f.requests.filter(r => r.url.endsWith('/run')).length, 1);
    } else {
      const clears = f.requests.filter(r => r.url.endsWith('/checkin/site') && (r.body.token === '' || r.body.refresh_token === ''));
      assert.equal(clears.length, 1);
      assert.equal(clears[0].body[action === '.checkin-clear-token' ? 'token' : 'refresh_token'], '');
    }
  }
});

test('pointer release outside the list clears interaction and resumes rendering', { timeout: 3000 }, async () => {
  const gate = deferred();
  const f = autosaveFixture(n => n === 1 ? gate.promise : undefined);
  f.state.checkin_sites[0].refresh_token_configured = true;
  f.card.fields['.checkin-refresh-token'].value = 'pending-refresh';
  const saving = f.controller.submit('site-a');
  const button = f.card.fields['.checkin-clear-refresh-token'];
  button.dispatch('pointerdown', { pointerId: 7 });
  gate.resolve(); await saving;
  assert.equal(button.isConnected, true);
  f.outside.dispatch('pointerup', 7);
  button.dispatch('click');
  await f.controller.flush();
  assert.equal(f.requests.some(request => request.body.refresh_token === ''), true);
  assert.equal(button.isConnected, false, 'outside pointerup left rendering deferred');
});

test('checkin card events survive redraw and support four locales', { timeout: 3000 }, async () => {
  const f = autosaveFixture();
  f.card.fields['.checkin-refresh-token'].dispatch('paste', { clipboardData: { getData: () => 'pasted-refresh' } });
  const button = f.card.fields['.checkin-run-site'];
  assert.equal(button.dispatch('pointerdown').prevented, true);
  button.dispatch('click');
  await f.controller.flush();
  for (let step = 0; step < 8 && !f.state.active_checkin; step++) await Promise.resolve();
  assert.equal(f.requests.filter(r => r.url.endsWith('/run')).length, 1);
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  assert.doesNotMatch(html, /<(select|button)[^>]*class="[^"]*checkin-(protocol|save-site)/);
  assert.match(html, /<input[^>]*class="checkin-refresh-token"[^>]*type="password"/);
  const translations = JSON.parse(html.match(/<script id="translations" type="application\/json">([\s\S]*?)<\/script>/)[1]);
  for (const locale of ['zh-CN','zh-TW','en','ru']) for (const key of ['refreshTokenLabel','refreshTokenPlaceholder','refreshTokenConfigured','clearRefreshToken','refreshTokenCleared','saveFailed']) {
    const text = translations[locale]['checkin.'+key];
    assert.equal(typeof text, 'string'); assert.ok(text.trim());
    if (key === 'refreshTokenConfigured') assert.match(text, /\{hint\}/);
    if (key === 'refreshTokenCleared') assert.match(text, /\{name\}/);
  }
});

test('OpenMinds protocol labels and claim messages', () => {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const translations = JSON.parse(html.match(/<script id="translations" type="application\/json">([\s\S]*?)<\/script>/)[1]);
  const source = name => html.match(new RegExp(`^    function ${name}\\(.*?^    \\}`, 'ms'))[0];
  const helpers = loadCheckinHelpersFromHTML();
  const label = vm.compileFunction(`${source('checkinProtocolLabel')};return checkinProtocolLabel;`)();
  for (const [locale, protocol, paused, full] of [
    ['zh-CN', 'OpenMinds 协议', '每日领取已暂停', '余额已满，暂无需领取'],
    ['zh-TW', 'OpenMinds 協定', '每日領取已暫停', '餘額已滿，暫無需領取'],
    ['en', 'OpenMinds protocol', 'Daily claims are paused', 'Balance is full; no claim needed'],
    ['ru', 'Протокол OpenMinds', 'Ежедневное получение приостановлено', 'Баланс заполнен, получение не требуется']
  ]) {
    const translate = key => translations[locale][key];
    assert.equal(label('openminds', translate), protocol);
    assert.equal(helpers.formatCheckinDetail('openminds_claim_paused', '', translate), paused);
    assert.equal(helpers.formatCheckinDetail('', 'openminds_balance_full', translate), full);
  }
  assert.equal(helpers.checkinStatusPresentation('failed').className, 'error');
  assert.equal(helpers.checkinStatusPresentation('already_checked_in').className, 'ok');
  assert.equal(helpers.formatCheckinDetail('custom detail', '', key => key), 'custom detail');
  assert.doesNotMatch(html, /<select[^>]*checkin-protocol/);

  const constants = html.slice(html.indexOf('    const escapeHTML ='), html.indexOf('    const fieldLabel ='));
  for (const amount of [-1, 0]) {
    const nodes = {};
    const el = id => nodes[id] ||= { querySelectorAll: () => [], classList: { toggle() {} } };
    const render = vm.compileFunction(`
      const language = 'en'; const SOURCES = [];
      const t = (key, params) => key === 'checkin.reward' ? params.amount : key;
      ${constants}
      const {checkinStatusPresentation,formatCheckinDetail} = helpers;
      const renderCheckinScheduleMeta = () => {}, renderCheckinBatch = () => {}, updateCheckinRunButtons = () => {};
      const state = {checkin_sites:[{id:'site',origin:'https://fixture.test',detected_protocol:'openminds',last_reward:amount,last_unit:'USD'}]};
      let checkinLogSiteFilter = '';
      const checkinLogs = [{site_id:'site',protocol:'openminds',reward:amount,unit:'USD'}];
      ${source('checkinProtocolLabel')}
      ${source('renderCheckinPage')}
      ${source('renderCheckinLogs')}
      renderCheckinPage();
    `, ['helpers', 'el', 'amount'])(helpers, el, amount);
    assert.match(nodes.checkinSiteList.innerHTML, new RegExp(`${amount} USD`));
    assert.match(nodes.checkinLogsBody.innerHTML, new RegExp(`${amount} USD`));
  }
});

test('refresh token guidance and rejection details work in all four languages', () => {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  assert.match(html, /<label for="checkin-refresh-[^\n]+checkin\.refreshTokenLabel[^\n]+\n[^\n]+checkin\.refreshTokenPrivateHint/);
  const translations = JSON.parse(html.match(/<script id="translations" type="application\/json">([\s\S]*?)<\/script>/)[1]);
  const { formatCheckinDetail } = loadCheckinHelpersFromHTML();
  for (const [locale, privateMode, close, logout] of [
    ['zh-CN', /无痕/, /关闭/, /不要.*退出/], ['zh-TW', /無痕/, /關閉/, /不要.*登出/],
    ['en', /private window/i, /close/i, /without signing out/i], ['ru', /приватн/i, /закройте/i, /не выходя/i]
  ]) {
    const translate = key => translations[locale][key];
    const hint = translate('checkin.refreshTokenPrivateHint');
    for (const part of [privateMode, close, logout]) assert.match(hint, part);
    const rejection = translate('checkin.refreshTokenRejected');
    assert.match(rejection, privateMode);
    for (const code of ['checkin_refresh_token_rejected', 'check-in refresh token expired (HTTP 400/401)']) {
      assert.equal(formatCheckinDetail(code, '', translate), rejection);
      assert.equal(formatCheckinDetail('', code, translate), rejection);
    }
    assert.equal(formatCheckinDetail('', 'unrecognized', translate), 'unrecognized');
  }
});

test('ZZ protocol UI option, labels, four-language translations, and message-code formatting', () => {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const match = html.match(/<script id="translations" type="application\/json">([\s\S]*?)<\/script>/);
  assert.ok(match, 'missing translations JSON script in web/index.html');
  const translations = JSON.parse(match[1]);

  const expectedByLocale = {
    'zh-CN': {
      'checkin.protocolZZ': 'ZZ 协议',
      'checkin.statusPaused': '签到已暂停',
      'checkin.statusQuotaFull': '今日额度已领完',
      'checkin.statusInactive': '账号暂不可签到'
    },
    'zh-TW': {
      'checkin.protocolZZ': 'ZZ 協定',
      'checkin.statusPaused': '簽到已暫停',
      'checkin.statusQuotaFull': '今日額度已領完',
      'checkin.statusInactive': '帳號暫不可簽到'
    },
    en: {
      'checkin.protocolZZ': 'ZZ protocol',
      'checkin.statusPaused': 'Check-in is paused',
      'checkin.statusQuotaFull': "Today's quota is fully claimed",
      'checkin.statusInactive': 'Account is currently unavailable for check-in'
    },
    ru: {
      'checkin.protocolZZ': 'Протокол ZZ',
      'checkin.statusPaused': 'Отметка приостановлена',
      'checkin.statusQuotaFull': 'Дневная квота уже полностью получена',
      'checkin.statusInactive': 'Аккаунт пока не может выполнить отметку'
    }
  };

  for (const [locale, entries] of Object.entries(expectedByLocale)) {
    assert.ok(translations[locale], `missing locale ${locale}`);
    for (const [key, want] of Object.entries(entries)) {
      assert.equal(translations[locale][key], want, `${locale}.${key}`);
    }
  }

  const zzOptions = html.match(/<option value="zz"(?:\s|>)/g) || [];
  assert.equal(zzOptions.length, 0, '协议选择已由自动探测替代');
  const protocolLabel = vm.compileFunction(`${html.match(/^    function checkinProtocolLabel\(.*?^    \}/ms)[0]};return checkinProtocolLabel;`)();
  for (const locale of ['zh-CN', 'zh-TW', 'en', 'ru']) assert.equal(protocolLabel('zz', key => translations[locale][key]), translations[locale]['checkin.protocolZZ']);

  const helpers = loadCheckinHelpersFromHTML();
  assert.equal(typeof helpers.checkinMessageKey, 'function', 'checkinMessageKey helper must exist');
  assert.equal(typeof helpers.formatCheckinDetail, 'function', 'formatCheckinDetail helper must exist');

  assert.deepEqual(helpers.checkinStatusPresentation('failed'), { className: 'error', labelKey: 'checkin.statusFailed' });
  assert.equal(helpers.checkinMessageKey('zz_checkin_paused'), 'checkin.statusPaused');
  assert.equal(helpers.checkinMessageKey('zz_quota_full'), 'checkin.statusQuotaFull');
  assert.equal(helpers.checkinMessageKey('zz_inactive'), 'checkin.statusInactive');
  assert.equal(helpers.checkinMessageKey('zz_result_failed'), 'checkin.statusFailed');
  assert.equal(helpers.checkinMessageKey('upstream custom detail'), '');
  assert.equal(helpers.checkinMessageKey(''), '');

  const tZh = key => translations['zh-CN'][key] || key;
  assert.equal(helpers.formatCheckinDetail('zz_checkin_paused', '', tZh), '签到已暂停');
  assert.equal(helpers.formatCheckinDetail('zz_quota_full', '', tZh), '今日额度已领完');
  assert.equal(helpers.formatCheckinDetail('zz_inactive', '', tZh), '账号暂不可签到');
  assert.equal(helpers.formatCheckinDetail('zz_result_failed', '', tZh), '签到失败');
  assert.equal(helpers.formatCheckinDetail('', 'bad token ***', tZh), 'bad token ***');
  assert.equal(helpers.formatCheckinDetail('upstream custom detail', '', tZh), 'upstream custom detail');
  assert.equal(helpers.formatCheckinDetail('', '', tZh), '');
});
