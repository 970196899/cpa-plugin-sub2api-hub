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
exports.parseScheduleTimesInput = parseScheduleTimesInput;
exports.resolveEffectiveCheckinTimezone = resolveEffectiveCheckinTimezone;
exports.buildCheckinSitePatch = buildCheckinSitePatch;
exports.checkinStatusPresentation = checkinStatusPresentation;
exports.checkinMessageKey = typeof checkinMessageKey === 'function' ? checkinMessageKey : undefined;
exports.formatCheckinDetail = typeof formatCheckinDetail === 'function' ? formatCheckinDetail : undefined;
exports.createCheckinCoordinator = createCheckinCoordinator;
exports.submitCheckinSiteDraft = typeof submitCheckinSiteDraft === 'function' ? submitCheckinSiteDraft : undefined;
`;
  const helpers = {};
  vm.compileFunction(wrapper, ['exports'], { filename: 'web/index.html#checkin-helpers' })(helpers);
  return helpers;
}

test('parseScheduleTimesInput parses separators, deduplicates, sorts, and rejects invalid inputs', () => {
  const helpers = loadCheckinHelpersFromHTML();
  assert.deepEqual(
    helpers.parseScheduleTimesInput('12:05，08:30\n08:30; 00:00  23:59'),
    ['00:00', '08:30', '12:05', '23:59']
  );

  for (const invalid of ['', '   ', '25:00', '8:30', '12:60', 'abc']) {
    assert.throws(() => helpers.parseScheduleTimesInput(invalid), Error, `expected error for ${JSON.stringify(invalid)}`);
  }

  const times = Array.from({ length: 25 }, (_, i) => `08:${String(i).padStart(2, '0')}`);
  assert.deepEqual(helpers.parseScheduleTimesInput(times.join(',')), times);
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
      checkin_schedule_times: ['08:30', '12:05'],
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
  await coordinator.saveSettings({ enabled: true, scheduleTimesText: '12:05, 08:30', timezone: 'Asia/Shanghai' });
  assert.equal(state.settings.checkin_auto_enabled, true);
  assert.deepEqual(state.settings.checkin_schedule_times, ['08:30', '12:05']);
  assert.equal(state.settings.checkin_timezone, 'Asia/Shanghai');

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

test('提交或清除令牌时，重绘无法再复制输入框里的明文', async () => {
  const { submitCheckinSiteDraft } = loadCheckinHelpersFromHTML();
  for (const clear of [false, true]) {
    const token = { value: 'sample-browser-draft' };
    const card = { dataset: { siteId: 'site-a' }, querySelector: key => ({
      '.checkin-token': token, '.checkin-enabled': {checked:true}, '.checkin-protocol': {value:'auto'}
    })[key] };
    const coordinator = { saveSite(id, patch) {
      assert.equal(id, 'site-a');
      assert.equal(token.value, '');
      if (clear) assert.deepEqual(patch, {clearToken:true});
      else assert.deepEqual(patch, {enabled:true, protocolMode:'auto', tokenDraft:'sample-browser-draft'});
    } };
    await submitCheckinSiteDraft(card, coordinator, clear);
    assert.equal(token.value, '');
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
  assert.equal(zzOptions.length, 1, 'expected exactly one ZZ protocol option in select');
  assert.match(html, /case 'zz':\s*return t\('checkin\.protocolZZ'\);/, 'checkinProtocolLabel must map zz to checkin.protocolZZ');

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
