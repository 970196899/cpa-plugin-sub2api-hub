import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const indexHTMLPath = path.join(__dirname, 'index.html');

test('web balance renders signed amounts in monitor and history', () => {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const source = name => html.match(new RegExp(`^    function ${name}\\(.*?^    \\}`, 'ms'))[0];
  const constants = html.slice(html.indexOf('    const escapeHTML ='), html.indexOf('    const fieldLabel ='));
  const known = html.match(/^    const KNOWN_DETAILS = .*;$/m)[0];
  const functions = ['snapshotDetails', 'snapshotDetailsHTML', 'modeLabel', 'balanceView', 'historyPanelHTML', 'historyDetailHTML', 'billingHTML', 'extractSnapshotNumericRemaining', 'siteBalanceSummary'];
  const page = vm.compileFunction(`
    const language='en'; const SOURCES=[];
    const t = key => key;
    ${constants}
    ${known}
    ${functions.map(source).join('\n')}
    let historyLoading=false, historyError='', historyIndex=0, historyItems=[];
    return {balanceView, snapshotDetailsHTML, siteBalanceSummary,
      history: snapshot => {historyItems=[snapshot];return historyPanelHTML({name:'Fixture'});}};
  `)();
  for (const amount of [0, -1, -2.5]) {
    const snapshot = {success:true,mode:'web_balance',remaining:amount,unlimited:false,unit:'USD'};
    assert.equal(page.balanceView(snapshot).text, `${amount} USD`);
    const group = page.siteBalanceSummary({members:[{latest:{success:false,error:'failure'}},{latest:snapshot}]});
    assert.equal(page.balanceView(group.snapshot).text, `${amount} USD`);
    const details = page.snapshotDetailsHTML(snapshot);
    assert.ok(details.includes(`${amount} USD`), 'current detail must show signed wallet amount');
    assert.ok(!details.includes('section.billing') && !details.includes('section.dailyUsage'));
    assert.ok(page.history(snapshot).includes(`${amount} USD`), 'history list/detail must show signed amount');
  }
  for (const mode of ['legacy','unrestricted']) {
    assert.equal(page.balanceView({success:true,mode,remaining:-1,unlimited:true}).text, 'common.unlimited');
  }
});

function loadHelpersFromHTML() {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const startMarker = '// @provider-name-helpers:start';
  const endMarker = '// @provider-name-helpers:end';
  const start = html.indexOf(startMarker);
  const end = html.indexOf(endMarker);
  assert.ok(start !== -1 && end !== -1 && end > start, 'missing @provider-name-helpers block in web/index.html');
  const block = html.slice(start + startMarker.length, end);
  const sandbox = {
    URL,
    AbortController,
    Map,
    Set,
    Promise,
    console,
    exports: {}
  };
  const wrapper = `${block}
exports.CONFIG_API_KEYS_MAP = CONFIG_API_KEYS_MAP;
exports.normalizeLookupBaseURL = normalizeLookupBaseURL;
exports.readAuthIndex = readAuthIndex;
exports.buildConfigNameIndex = buildConfigNameIndex;
exports.resolveCandidateNames = resolveCandidateNames;
exports.applyConfigNamesToCandidates = applyConfigNamesToCandidates;
exports.collectProviderNameUpdates = collectProviderNameUpdates;
exports.mergePendingNameOverrides = mergePendingNameOverrides;
exports.createProviderNameCoordinator = createProviderNameCoordinator;
`;
  vm.runInNewContext(wrapper, sandbox, { filename: 'web/index.html#provider-name-helpers' });
  return sandbox.exports;
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function flushMicrotasks(rounds = 8) {
  let p = Promise.resolve();
  for (let i = 0; i < rounds; i++) {
    p = p.then(() => undefined);
  }
  return p;
}

const TEST_SOURCES = [
  { type: 'openai-compatibility', label: 'OpenAI 兼容', endpoint: '/v0/management/openai-compatibility', root: 'openai-compatibility', openai: true },
  { type: 'claude-api-key', label: 'Claude', endpoint: '/v0/management/claude-api-key', root: 'claude-api-key' },
  { type: 'codex-api-key', label: 'Codex', endpoint: '/v0/management/codex-api-key', root: 'codex-api-key' },
  { type: 'gemini-api-key', label: 'Gemini', endpoint: '/v0/management/gemini-api-key', root: 'gemini-api-key' },
  { type: 'interactions-api-key', label: 'Interactions', endpoint: '/v0/management/interactions-api-key', root: 'interactions-api-key' },
  { type: 'xai-api-key', label: 'xAI', endpoint: '/v0/management/xai-api-key', root: 'xai-api-key' },
  { type: 'vertex-api-key', label: 'Vertex 兼容', endpoint: '/v0/management/vertex-api-key', root: 'vertex-api-key' }
];

function createHarness(helpers, { initialState, authFetch, sources = TEST_SOURCES }) {
  let loggedIn = true;
  let mutating = false;
  let state = initialState;
  let candidates = [];
  let language = 'zh-CN';
  let renderCalls = 0;

  const sourceKey = item => (item.sourceType || item.source_type) + '\u0000' + (item.sourceRef || item.source_ref);
  const sourceLabel = type => sources.find(s => s.type === type)?.label || type;
  const localizeCandidate = candidate => {
    if (candidate.nameTemplate === 'openai') {
      candidate.name = `OpenAI 兼容 ${candidate.nameIndex}` + (candidate.nameSuffix || '');
    } else if (candidate.nameTemplate === 'source') {
      const label = sourceLabel(candidate.sourceType);
      candidate.name = candidate.namePart ? `${label} · ${candidate.namePart}` : `${label} ${candidate.nameIndex}`;
    }
  };

  const normalizeSource = (source, rawItems) => {
    if (!Array.isArray(rawItems)) return [];
    const out = [];
    if (source.openai) {
      rawItems.forEach((provider, providerIndex) => {
        const baseURL = String(provider['base-url'] || '').trim();
        let entries = Array.isArray(provider['api-key-entries']) ? provider['api-key-entries'] : [];
        if (!entries.length && Array.isArray(provider['api-keys'])) {
          entries = provider['api-keys'].map(key => ({ 'api-key': key }));
        }
        const validEntries = entries.filter(entry => Boolean(baseURL && String(entry?.['api-key'] || '').trim()));
        validEntries.forEach((entry, keyIndex) => {
          const apiKey = String(entry['api-key'] || '').trim();
          const configuredName = String(provider.name || '').trim();
          const nameSuffix = validEntries.length > 1 ? ` #${keyIndex + 1}` : '';
          const name = (configuredName || `OpenAI 兼容 ${providerIndex + 1}`) + nameSuffix;
          const authIndex = helpers.readAuthIndex(entry);
          const ref = String(authIndex || `${providerIndex}:${keyIndex}:${baseURL}:${apiKey.slice(-4)}`);
          out.push({
            sourceType: source.type,
            sourceRef: ref,
            authIndex,
            name,
            baseURL,
            apiKey,
            keyHint: '****' + apiKey.slice(-4),
            selected: false,
            saved: null,
            hasExplicitName: Boolean(configuredName),
            nameTemplate: configuredName ? '' : 'openai',
            defaultNameTemplate: configuredName ? '' : 'openai',
            nameIndex: providerIndex + 1,
            nameSuffix
          });
        });
      });
      return out;
    }
    rawItems.forEach((item, index) => {
      const baseURL = String(item['base-url'] || '').trim();
      const apiKey = String(item['api-key'] || '').trim();
      if (!baseURL || !apiKey) return;
      const namePart = String(item.prefix || '').trim();
      const label = sourceLabel(source.type);
      const name = namePart ? `${label} · ${namePart}` : `${label} ${index + 1}`;
      const authIndex = helpers.readAuthIndex(item);
      const ref = String(authIndex || `${index}:${baseURL}:${apiKey.slice(-4)}`);
      out.push({
        sourceType: source.type,
        sourceRef: ref,
        authIndex,
        name,
        baseURL,
        apiKey,
        keyHint: '****' + apiKey.slice(-4),
        selected: false,
        saved: null,
        hasExplicitName: false,
        nameTemplate: 'source',
        defaultNameTemplate: 'source',
        nameIndex: index + 1,
        namePart
      });
    });
    return out;
  };

  const syncCandidatesFromState = () => {
    const saved = new Map((state?.providers || []).map(p => [sourceKey(p), p]));
    candidates = candidates.filter(c => !c.missing || saved.has(sourceKey(c)));
    candidates.forEach(c => {
      c.saved = saved.get(sourceKey(c)) || null;
      c.selected = Boolean(c.saved);
      saved.delete(sourceKey(c));
    });
    for (const p of saved.values()) {
      candidates.push({
        sourceType: p.source_type, sourceRef: p.source_ref, name: p.name,
        baseURL: p.base_url, apiKey: '', keyHint: p.key_hint, saved: p, selected: true, missing: true
      });
    }
    candidates.sort((a, b) => a.name.localeCompare(b.name, language));
  };

  const coordinator = helpers.createProviderNameCoordinator({
    isLoggedIn: () => loggedIn,
    isMutating: () => mutating,
    getState: () => state,
    setState: next => { state = next; },
    getCandidates: () => candidates,
    setCandidates: next => { candidates = next; },
    getLanguage: () => language,
    authFetch,
    apiPrefix: '/v0/management/sub2api-hub',
    sources,
    normalizeSource,
    syncCandidatesFromState,
    localizeCandidate,
    sourceKey,
    onCandidatesLoaded: () => { renderCalls++; },
    onNamesUpdated: () => { renderCalls++; },
    onStateReloaded: () => { renderCalls++; }
  });

  return {
    coordinator,
    getState: () => state,
    setState: next => { state = next; },
    getCandidates: () => candidates,
    setCandidates: next => { candidates = next; },
    setLoggedIn: val => { loggedIn = val; },
    setMutating: val => { mutating = val; },
    getRenderCalls: () => renderCalls,
    syncCandidatesFromState
  };
}

test('test_auth_index_exact_match', () => {
  const helpers = loadHelpersFromHTML();
  const configData = {
    'api-keys': {
      codex: [{ name: 'Alpha-Codex', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-codex-1', 'api-key': 'sk-c1' }] }],
      claude: [{ name: 'Beta-Claude', 'base-url': 'https://b.example.com', keys: [{ 'auth-index': 'idx-claude-1', 'api-key': 'sk-cl1' }] }],
      gemini: [{ name: 'Gamma-Gemini', 'base-url': 'https://g.example.com', keys: [{ auth_index: 'idx-gem-1', 'api-key': 'sk-g1' }] }],
      xai: [{ name: 'Delta-xAI', 'base-url': 'https://x.example.com', keys: [{ 'auth-index': 'idx-xai-1', 'api-key': 'sk-x1' }] }],
      vertex: [{ name: 'Eps-Vertex', 'base-url': 'https://v.example.com', keys: [{ auth_index: 'idx-vtx-1', 'api-key': 'sk-v1' }] }],
      interactions: [{ name: 'Zeta-Inter', 'base-url': 'https://i.example.com', keys: [{ 'auth-index': 'idx-int-1', 'api-key': 'sk-i1' }] }]
    }
  };
  const index = helpers.buildConfigNameIndex(configData);
  const candidates = [
    { sourceType: 'codex-api-key', authIndex: 'idx-codex-1', baseURL: 'https://a.example.com', apiKey: 'sk-c1', name: 'Codex 1', nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: 1, namePart: '' },
    { sourceType: 'claude-api-key', authIndex: 'idx-claude-1', baseURL: 'https://b.example.com', apiKey: 'sk-cl1', name: 'Claude 1', nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: 1, namePart: '' },
    { sourceType: 'gemini-api-key', authIndex: 'idx-gem-1', baseURL: 'https://g.example.com', apiKey: 'sk-g1', name: 'Gemini 1', nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: 1, namePart: '' },
    { sourceType: 'xai-api-key', authIndex: 'idx-xai-1', baseURL: 'https://x.example.com', apiKey: 'sk-x1', name: 'xAI 1', nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: 1, namePart: '' },
    { sourceType: 'vertex-api-key', authIndex: 'idx-vtx-1', baseURL: 'https://v.example.com', apiKey: 'sk-v1', name: 'Vertex 1', nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: 1, namePart: '' },
    { sourceType: 'interactions-api-key', authIndex: 'idx-int-1', baseURL: 'https://i.example.com', apiKey: 'sk-i1', name: 'Interactions 1', nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: 1, namePart: '' }
  ];
  helpers.resolveCandidateNames(candidates, index);

  assert.deepEqual(candidates.map(c => c.name), [
    'Alpha-Codex', 'Beta-Claude', 'Gamma-Gemini', 'Delta-xAI', 'Eps-Vertex', 'Zeta-Inter'
  ]);
  for (const c of candidates) {
    assert.equal(c.nameTemplate, '', 'resolved real name must clear nameTemplate to survive language switch');
    assert.equal(c.hasExplicitName, true);
  }
});

test('test_multi_key_suffix', () => {
  const helpers = loadHelpersFromHTML();
  const configData = {
    'api-keys': {
      codex: [
        {
          name: 'MultiGroup',
          'base-url': 'https://multi.example.com',
          keys: [
            { auth_index: 'm-1', 'api-key': 'sk-m1' },
            { auth_index: 'm-empty', 'api-key': '   ' },
            { auth_index: 'm-2', 'api-key': 'sk-m2' }
          ]
        },
        {
          name: 'SingleValidGroup',
          'base-url': 'https://single.example.com',
          keys: [
            { auth_index: 's-empty', 'api-key': '' },
            { auth_index: 's-1', 'api-key': 'sk-s1' }
          ]
        }
      ]
    }
  };
  const index = helpers.buildConfigNameIndex(configData);
  const candidates = [
    { sourceType: 'codex-api-key', authIndex: 'm-1', baseURL: 'https://multi.example.com', apiKey: 'sk-m1', name: 'Codex 1', nameTemplate: 'source' },
    { sourceType: 'codex-api-key', authIndex: 'm-2', baseURL: 'https://multi.example.com', apiKey: 'sk-m2', name: 'Codex 2', nameTemplate: 'source' },
    { sourceType: 'codex-api-key', authIndex: 's-1', baseURL: 'https://single.example.com', apiKey: 'sk-s1', name: 'Codex 3', nameTemplate: 'source' }
  ];
  helpers.resolveCandidateNames(candidates, index);
  assert.deepEqual(candidates.map(c => c.name), [
    'MultiGroup #1',
    'MultiGroup #2',
    'SingleValidGroup'
  ]);
});

test('test_shared_consumption_mixed_and_duplicate_names', () => {
  const helpers = loadHelpersFromHTML();
  // Two different groups share the exact same base-url + api-key; candidate order puts the fallback one FIRST!
  const configData = {
    'api-keys': {
      codex: [
        { name: 'Group-A', 'base-url': 'https://Shared.Example.com/', keys: [{ auth_index: 'auth-a', 'api-key': 'sk-shared' }] },
        { name: 'Group-B', 'base-url': 'https://shared.example.com', keys: [{ 'api-key': 'sk-shared' }] },
        { name: 'SameName', 'base-url': 'https://dup1.example.com', keys: [{ auth_index: 'dup-1', 'api-key': 'sk-d1' }] },
        { name: 'SameName', 'base-url': 'https://dup2.example.com', keys: [{ auth_index: 'dup-2', 'api-key': 'sk-d2' }] }
      ]
    }
  };
  const index = helpers.buildConfigNameIndex(configData);
  const candidates = [
    // Fallback candidate appears BEFORE auth_index candidate; Pass 1 must claim Group-A first so Pass 2 gets Group-B!
    { sourceType: 'codex-api-key', authIndex: '', baseURL: 'https://shared.example.com', apiKey: 'sk-shared', name: 'Codex 1', nameTemplate: 'source' },
    { sourceType: 'codex-api-key', authIndex: 'auth-a', baseURL: 'https://shared.example.com/', apiKey: 'sk-shared', name: 'Codex 2', nameTemplate: 'source' },
    { sourceType: 'codex-api-key', authIndex: 'dup-1', baseURL: 'https://dup1.example.com', apiKey: 'sk-d1', name: 'Codex 3', nameTemplate: 'source' },
    { sourceType: 'codex-api-key', authIndex: 'dup-2', baseURL: 'https://dup2.example.com', apiKey: 'sk-d2', name: 'Codex 4', nameTemplate: 'source' }
  ];
  helpers.resolveCandidateNames(candidates, index);
  assert.equal(candidates[0].name, 'Group-B');
  assert.equal(candidates[1].name, 'Group-A');
  assert.equal(candidates[2].name, 'SameName');
  assert.equal(candidates[3].name, 'SameName');
});

test('test_priority_and_404_degradation', async () => {
  const helpers = loadHelpersFromHTML();
  // 1. Priority: CPA name > prefix > default
  const configData = {
    'api-keys': {
      codex: [{ name: 'Real-Codex', 'base-url': 'https://p1.example.com', keys: [{ auth_index: 'a1', 'api-key': 'sk-1' }] }]
    }
  };
  const index = helpers.buildConfigNameIndex(configData);
  const items = [
    { sourceType: 'codex-api-key', authIndex: 'a1', baseURL: 'https://p1.example.com', apiKey: 'sk-1', name: 'Codex · pref1', nameTemplate: 'source', defaultNameTemplate: 'source', namePart: 'pref1', nameIndex: 1 },
    { sourceType: 'codex-api-key', authIndex: 'a2', baseURL: 'https://p2.example.com', apiKey: 'sk-2', name: 'Codex · pref2', nameTemplate: 'source', defaultNameTemplate: 'source', namePart: 'pref2', nameIndex: 2 },
    { sourceType: 'codex-api-key', authIndex: 'a3', baseURL: 'https://p3.example.com', apiKey: 'sk-3', name: 'Codex 3', nameTemplate: 'source', defaultNameTemplate: 'source', namePart: '', nameIndex: 3 }
  ];
  helpers.resolveCandidateNames(items, index);
  assert.deepEqual(items.map(i => i.name), ['Real-Codex', 'Codex · pref2', 'Codex 3']);

  // 2. 404 degradation preserves saved real name and does not send overwrite POST
  const postCalls = [];
  const harness = createHarness(helpers, {
    initialState: {
      providers: [
        { id: 'p-1', source_type: 'codex-api-key', source_ref: 'a1', name: 'PreviouslySavedRealName', base_url: 'https://p1.example.com', key_hint: '****sk-1' }
      ]
    },
    authFetch: async (url, options = {}) => {
      if (url === '/v8/management/config') {
        const err = new Error('Not Found');
        err.status = 404;
        throw err;
      }
      if (url === '/v0/management/codex-api-key') {
        return {
          'codex-api-key': [
            { 'auth-index': 'a1', 'base-url': 'https://p1.example.com', 'api-key': 'sk-1' },
            { 'auth-index': 'a2', 'base-url': 'https://p2.example.com', 'api-key': 'sk-2', prefix: 'pref2' },
            { 'auth-index': 'a3', 'base-url': 'https://p3.example.com', 'api-key': 'sk-3' }
          ]
        };
      }
      if (url.endsWith('/providers/names')) {
        postCalls.push(JSON.parse(options.body));
        return { providers: [] };
      }
      return {};
    }
  });

  const { configPromise } = await harness.coordinator.loadCandidates();
  await configPromise;
  await flushMicrotasks();

  const byRef = new Map(harness.getCandidates().map(c => [c.sourceRef, c.name]));
  assert.equal(byRef.get('a1'), 'PreviouslySavedRealName');
  assert.equal(byRef.get('a2'), 'Codex · pref2');
  assert.equal(byRef.get('a3'), 'Codex 3');
  assert.equal(postCalls.length, 0, '404 degradation must not overwrite saved real name');
});

test('test_explicit_source_name_syncs_immediately_without_v8', async () => {
  const helpers = loadHelpersFromHTML();

  for (const mode of ['404', 'pending']) {
    const v8Pending = deferred();
    const syncedUpdates = [];
    const harness = createHarness(helpers, {
      initialState: {
        providers: [
          { id: 'oa-1', source_type: 'openai-compatibility', source_ref: 'oa-idx-1', name: 'Old-OpenAI-Name', base_url: 'https://oa.example.com', key_hint: '****k1' }
        ]
      },
      authFetch: async (url, options = {}) => {
        if (url === '/v8/management/config') {
          if (mode === '404') {
            const err = new Error('Not Found');
            err.status = 404;
            throw err;
          }
          return v8Pending.promise;
        }
        if (url === '/v0/management/openai-compatibility') {
          return {
            'openai-compatibility': [
              {
                name: 'Fresh-OpenAI-Name',
                'base-url': 'https://oa.example.com',
                'api-key-entries': [{ 'auth-index': 'oa-idx-1', 'api-key': 'sk-oa-k1' }]
              }
            ]
          };
        }
        if (url.endsWith('/providers/names')) {
          const payload = JSON.parse(options.body);
          syncedUpdates.push(payload.updates);
          return {
            providers: [{ id: 'oa-1', source_type: 'openai-compatibility', source_ref: 'oa-idx-1', name: 'Fresh-OpenAI-Name', base_url: 'https://oa.example.com', key_hint: '****k1' }]
          };
        }
        return {};
      }
    });

    await harness.coordinator.loadCandidates();
    await flushMicrotasks();

    assert.equal(harness.getCandidates()[0].name, 'Fresh-OpenAI-Name', `mode=${mode}: config page must show new explicit name`);
    assert.equal(harness.getState().providers[0].name, 'Fresh-OpenAI-Name', `mode=${mode}: monitor page must show new explicit name`);
    assert.deepEqual(syncedUpdates, [[{ id: 'oa-1', name: 'Fresh-OpenAI-Name', expected_name: 'Old-OpenAI-Name' }]], `mode=${mode}: must independently sync explicit name`);
  }
});

test('test_put_interleaved_with_v8_recollects_and_syncs_after_unlock', async () => {
  const helpers = loadHelpersFromHTML();
  const v8Deferred = deferred();
  const putDeferred = deferred();
  const nameSyncPosts = [];

  const harness = createHarness(helpers, {
    initialState: { providers: [] },
    authFetch: async (url, options = {}) => {
      if (url === '/v8/management/config') return v8Deferred.promise;
      if (url === '/v0/management/codex-api-key') {
        return {
          'codex-api-key': [{ 'auth-index': 'c-new', 'base-url': 'https://c.example.com', 'api-key': 'sk-c-new' }]
        };
      }
      if (url.endsWith('/providers') && options.method === 'PUT') return putDeferred.promise;
      if (url.endsWith('/providers/names') && options.method === 'POST') {
        const body = JSON.parse(options.body);
        nameSyncPosts.push(body.updates);
        return {
          providers: [{ id: 'srv-new-id', source_type: 'codex-api-key', source_ref: 'c-new', name: 'Real-Codex-Team', base_url: 'https://c.example.com', key_hint: '****-new' }]
        };
      }
      return {};
    }
  });

  const { configPromise } = await harness.coordinator.loadCandidates();
  assert.equal(harness.getCandidates()[0].name, 'Codex 1');

  // 1. User toggles selection on; PUT starts with old default name 'Codex 1'
  harness.getCandidates()[0].selected = true;
  harness.setMutating(true);
  harness.coordinator.beforeProvidersMutation();
  const putReq = putDeferred.promise;

  // 2. While PUT is in flight, /v8 resolves with real name 'Real-Codex-Team'
  v8Deferred.resolve({
    'api-keys': {
      codex: [{ name: 'Real-Codex-Team', 'base-url': 'https://c.example.com', keys: [{ auth_index: 'c-new', 'api-key': 'sk-c-new' }] }]
    }
  });
  await configPromise;
  await flushMicrotasks();
  assert.equal(harness.getCandidates()[0].name, 'Real-Codex-Team');
  assert.equal(nameSyncPosts.length, 0, 'candidate has no saved ID yet and mutation is running');

  // 3. PUT resolves with newly assigned server ID + old name 'Codex 1'
  putDeferred.resolve({
    providers: [{ id: 'srv-new-id', source_type: 'codex-api-key', source_ref: 'c-new', name: 'Codex 1', base_url: 'https://c.example.com', key_hint: '****-new' }]
  });
  const putResp = await putReq;
  harness.getState().providers = putResp.providers || [];
  harness.syncCandidatesFromState();
  harness.coordinator.afterProvidersMutation();

  // Monitor & config must already show real name immediately
  assert.equal(harness.getState().providers[0].name, 'Real-Codex-Team');
  assert.equal(harness.getCandidates()[0].name, 'Real-Codex-Team');
  assert.equal(nameSyncPosts.length, 0, 'still mutating inside persistSelectedProviders');

  // 4. Outer finally clears providerMutationRunning and calls flushPendingSync()
  harness.setMutating(false);
  harness.coordinator.flushPendingSync();
  await flushMicrotasks();

  assert.deepEqual(nameSyncPosts, [[{ id: 'srv-new-id', name: 'Real-Codex-Team', expected_name: 'Codex 1' }]]);
  assert.equal(harness.getState().providers[0].name, 'Real-Codex-Team');
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.size, 0);
});

test('test_pending_overrides_survive_polling_and_retry_deterministically', async () => {
  const helpers = loadHelpersFromHTML();
  let postAttempt = 0;
  const secondSessionPostDeferred = deferred();
  const firstSessionOldPostDeferred = deferred();
  let sessionPhase = 'first';

  const harness = createHarness(helpers, {
    initialState: {
      providers: [
        { id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }
      ]
    },
    authFetch: async (url, options = {}) => {
      if (url === '/v0/management/codex-api-key') {
        return { 'codex-api-key': [{ 'auth-index': 'idx-1', 'base-url': 'https://a.example.com', 'api-key': 'sk-1111' }] };
      }
      if (url === '/v8/management/config') {
        return {
          'api-keys': {
            codex: [{ name: 'Verified-Codex', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] }]
          }
        };
      }
      if (url.endsWith('/providers/names')) {
        postAttempt++;
        if (sessionPhase === 'first' && postAttempt === 1) {
          throw new Error('transient 500');
        }
        if (sessionPhase === 'first' && postAttempt === 2) {
          return {
            providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Verified-Codex', base_url: 'https://a.example.com', key_hint: '****1111' }]
          };
        }
        if (sessionPhase === 'hang-first') {
          return firstSessionOldPostDeferred.promise;
        }
        return secondSessionPostDeferred.promise;
      }
      return {};
    }
  });

  // Part 1: First POST fails -> finally resets activeNameSyncToken to 0 -> poll preserves override & deterministically triggers 2nd POST -> clears override
  const { configPromise } = await harness.coordinator.loadCandidates();
  await configPromise;
  await flushMicrotasks();

  assert.equal(postAttempt, 1);
  assert.equal(harness.coordinator.getDebugState().activeNameSyncToken, 0, 'token must be released in finally after POST failure');
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.get('p-1'), 'Verified-Codex');
  assert.equal(harness.getState().providers[0].name, 'Verified-Codex');

  // Poll returns stale server name 'Codex 1'; override must survive AND retry 2nd POST
  const reqVer = harness.coordinator.captureStateVersion();
  const applied = harness.coordinator.applyPolledState({
    providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }]
  }, reqVer);
  assert.equal(applied, true);
  assert.equal(harness.getState().providers[0].name, 'Verified-Codex', 'monitor view must keep real name across polling');
  assert.equal(harness.getCandidates()[0].name, 'Verified-Codex', 'config view must keep real name across polling');

  await flushMicrotasks();
  assert.equal(postAttempt, 2, 'polling must deterministically retry failed name sync');
  assert.equal(harness.coordinator.getDebugState().activeNameSyncToken, 0);
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.size, 0, 'override cleared after successful retry');

  // Part 2: Old POST in flight -> logout + new session starts new POST -> old POST settles in finally without releasing new token or mutating new session
  sessionPhase = 'hang-first';
  harness.coordinator.queueUpdates([{ id: 'p-1', name: 'Session1-Name' }]);
  const oldSyncPromise = harness.coordinator.syncPendingProviderNames();
  const token1 = harness.coordinator.getDebugState().activeNameSyncToken;
  assert.ok(token1 > 0);

  // Logout & re-login into session 2
  harness.coordinator.resetSession();
  assert.equal(harness.coordinator.getDebugState().activeNameSyncToken, 0);
  sessionPhase = 'second';
  harness.setState({
    providers: [{ id: 'p-2', source_type: 'codex-api-key', source_ref: 'idx-2', name: 'Old-S2', base_url: 'https://s2.example.com', key_hint: '****2222' }]
  });
  harness.coordinator.queueUpdates([{ id: 'p-2', name: 'Session2-Name' }]);
  const newSyncPromise = harness.coordinator.syncPendingProviderNames();
  const token2 = harness.coordinator.getDebugState().activeNameSyncToken;
  assert.ok(token2 > token1);

  // Now settle old session 1 POST
  firstSessionOldPostDeferred.resolve({
    providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Session1-Name' }]
  });
  await oldSyncPromise;
  await flushMicrotasks();

  assert.equal(harness.coordinator.getDebugState().activeNameSyncToken, token2, 'old POST finally must NOT release new session token');
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.get('p-2'), 'Session2-Name');
  assert.equal(harness.getState().providers[0].name, 'Session2-Name');

  // Finally settle session 2 POST cleanly
  secondSessionPostDeferred.resolve({
    providers: [{ id: 'p-2', source_type: 'codex-api-key', source_ref: 'idx-2', name: 'Session2-Name' }]
  });
  await newSyncPromise;
  assert.equal(harness.coordinator.getDebugState().activeNameSyncToken, 0);
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.size, 0);
});

test('test_stale_get_state_rejected_after_name_sync', async () => {
  const helpers = loadHelpersFromHTML();
  const harness = createHarness(helpers, {
    initialState: {
      providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }]
    },
    authFetch: async (url) => {
      if (url === '/v0/management/codex-api-key') {
        return { 'codex-api-key': [{ 'auth-index': 'idx-1', 'base-url': 'https://a.example.com', 'api-key': 'sk-1111' }] };
      }
      if (url === '/v8/management/config') {
        return {
          'api-keys': {
            codex: [{ name: 'Fresh-Name', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] }]
          }
        };
      }
      if (url.endsWith('/providers/names')) {
        return {
          providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Fresh-Name', base_url: 'https://a.example.com', key_hint: '****1111' }]
        };
      }
      return {};
    }
  });

  // Old GET /state captured version BEFORE name sync succeeds
  const staleVersion = harness.coordinator.captureStateVersion();
  const { configPromise } = await harness.coordinator.loadCandidates();
  await configPromise;
  await flushMicrotasks();

  assert.equal(harness.getState().providers[0].name, 'Fresh-Name');
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.size, 0);

  // Stale GET /state arrives carrying old name 'Codex 1'
  const applied = harness.coordinator.applyPolledState({
    providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }]
  }, staleVersion);

  assert.equal(applied, false, 'stale GET /state must be discarded');
  assert.equal(harness.getState().providers[0].name, 'Fresh-Name');
  assert.equal(harness.getCandidates()[0].name, 'Fresh-Name');
});

test('test_name_sync_partial_merge_preserves_concurrent_selection_and_put', async () => {
  const helpers = loadHelpersFromHTML();
  const postDeferred = deferred();
  const harness = createHarness(helpers, {
    initialState: {
      providers: [
        { id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }
      ]
    },
    authFetch: async (url) => {
      if (url === '/v0/management/codex-api-key') {
        return {
          'codex-api-key': [
            { 'auth-index': 'idx-1', 'base-url': 'https://a.example.com', 'api-key': 'sk-1111' },
            { 'auth-index': 'idx-2', 'base-url': 'https://b.example.com', 'api-key': 'sk-2222' }
          ]
        };
      }
      if (url === '/v8/management/config') {
        return {
          'api-keys': {
            codex: [
              { name: 'Alpha-Name', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] },
              { name: 'Beta-Name', 'base-url': 'https://b.example.com', keys: [{ auth_index: 'idx-2', 'api-key': 'sk-2222' }] }
            ]
          }
        };
      }
      if (url.endsWith('/providers/names')) return postDeferred.promise;
      return {};
    }
  });

  await harness.coordinator.loadCandidates();
  await flushMicrotasks();

  // While POST /providers/names (which only knew about p-1) is in flight,
  // user selects candidate 2 and state.providers now contains p-1 and p-2
  const cand2 = harness.getCandidates().find(c => c.sourceRef === 'idx-2');
  cand2.selected = true;
  harness.getState().providers.push({
    id: 'p-2', source_type: 'codex-api-key', source_ref: 'idx-2', name: 'Beta-Name', base_url: 'https://b.example.com', key_hint: '****2222'
  });

  // POST returns older snapshot containing ONLY p-1
  postDeferred.resolve({
    providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Alpha-Name', base_url: 'https://a.example.com', key_hint: '****1111' }]
  });
  await flushMicrotasks();

  // p-1 name updated, p-2 NOT dropped, cand2.selected NOT reset!
  assert.deepEqual(harness.getState().providers.map(p => [p.id, p.name]), [
    ['p-1', 'Alpha-Name'],
    ['p-2', 'Beta-Name']
  ]);
  assert.equal(cand2.selected, true, 'partial merge must never reset user selection');
});

test('test_nonblocking_config_fetch_and_abort_stale_generation', async () => {
  const helpers = loadHelpersFromHTML();
  const firstV8Deferred = deferred();
  const secondV8Deferred = deferred();
  const seenSignals = [];
  let v8Call = 0;

  const harness = createHarness(helpers, {
    initialState: {
      providers: [
        { id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }
      ]
    },
    authFetch: async (url, options = {}) => {
      if (url === '/v0/management/codex-api-key') {
        return { 'codex-api-key': [{ 'auth-index': 'idx-1', 'base-url': 'https://a.example.com', 'api-key': 'sk-1111' }] };
      }
      if (url === '/v8/management/config') {
        seenSignals.push(options.signal);
        v8Call++;
        return v8Call === 1 ? firstV8Deferred.promise : secondV8Deferred.promise;
      }
      if (url.endsWith('/providers/names')) {
        const body = JSON.parse(options.body);
        return {
          providers: body.updates.map(u => ({ id: u.id, source_type: 'codex-api-key', source_ref: 'idx-1', name: u.name, base_url: 'https://a.example.com', key_hint: '****1111' }))
        };
      }
      return {};
    }
  });

  // loadCandidates must resolve immediately while /v8 is still pending
  const firstLoad = await harness.coordinator.loadCandidates();
  assert.equal(firstLoad.aborted, false);
  assert.equal(harness.getCandidates().length, 1);
  assert.equal(seenSignals[0].aborted, false);

  // Trigger a second loadCandidates -> first signal must be aborted
  const secondLoad = await harness.coordinator.loadCandidates();
  assert.equal(seenSignals[0].aborted, true, 'new loadCandidates must abort previous /v8 request');
  assert.equal(seenSignals[1].aborted, false);

  // Resolving stale first /v8 response must be ignored
  firstV8Deferred.resolve({
    'api-keys': {
      codex: [{ name: 'Stale-Name-Should-Be-Ignored', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] }]
    }
  });
  const firstApplied = await firstLoad.configPromise;
  assert.equal(firstApplied, false);
  assert.equal(harness.getCandidates()[0].name, 'Codex 1');

  // Resolving current second /v8 response updates names & syncs
  secondV8Deferred.resolve({
    'api-keys': {
      codex: [{ name: 'Current-Gen-Name', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] }]
    }
  });
  await secondLoad.configPromise;
  await flushMicrotasks();
  assert.equal(harness.getCandidates()[0].name, 'Current-Gen-Name');
  assert.equal(harness.getState().providers[0].name, 'Current-Gen-Name');

  // Logout aborts active controller if a third load is pending
  const thirdLoad = await harness.coordinator.loadCandidates();
  assert.equal(seenSignals[2].aborted, false);
  harness.coordinator.resetSession();
  assert.equal(seenSignals[2].aborted, true, 'resetSession/logout must abort pending /v8 request');
  assert.equal(thirdLoad.aborted, false);
});

test('test_cross_session_delayed_post_cas_and_poll_convergence', async () => {
  const helpers = loadHelpersFromHTML();
  // Real in-memory DB backing the server with SQL CAS semantics:
  // UPDATE providers SET name = ? WHERE id = ? AND (expected_name == '' OR name == expected_name)
  const dbProviders = [
    { id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Codex 1', base_url: 'https://a.example.com', key_hint: '****1111' }
  ];
  const snapshotDB = () => dbProviders.map(p => ({ ...p }));
  const applyServerNameSync = updates => {
    for (const u of updates) {
      const row = dbProviders.find(p => p.id === u.id);
      if (!row) continue;
      if (u.expected_name && row.name !== u.expected_name) continue;
      row.name = u.name;
    }
    return { providers: snapshotDB() };
  };

  let cpaConfiguredName = 'Name-A';
  let holdFirstPost = true;
  let delayedFirstPostPayload = null;
  const delayedFirstPostGate = deferred();
  const postLog = [];

  const harness = createHarness(helpers, {
    initialState: { providers: snapshotDB() },
    authFetch: async (url, options = {}) => {
      if (url === '/v0/management/codex-api-key') {
        return { 'codex-api-key': [{ 'auth-index': 'idx-1', 'base-url': 'https://a.example.com', 'api-key': 'sk-1111' }] };
      }
      if (url === '/v8/management/config') {
        return {
          'api-keys': {
            codex: [{ name: cpaConfiguredName, 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] }]
          }
        };
      }
      if (url.endsWith('/providers/names') && options.method === 'POST') {
        const body = JSON.parse(options.body);
        postLog.push(body.updates);
        if (holdFirstPost) {
          holdFirstPost = false;
          delayedFirstPostPayload = body.updates;
          await delayedFirstPostGate.promise;
          return applyServerNameSync(body.updates);
        }
        return applyServerNameSync(body.updates);
      }
      return {};
    }
  });

  // 1. Session 1 loads config 'Name-A' and sends POST p-1 -> 'Name-A' (expected_name: 'Codex 1'), held in flight
  const s1Load = await harness.coordinator.loadCandidates();
  await flushMicrotasks();
  assert.equal(delayedFirstPostPayload?.[0]?.id, 'p-1');
  assert.equal(delayedFirstPostPayload?.[0]?.name, 'Name-A');
  assert.equal(delayedFirstPostPayload?.[0]?.expected_name, 'Codex 1');

  // 2. Logout & re-login as Session 2 while CPA config has changed to 'Name-B'
  harness.coordinator.resetSession();
  cpaConfiguredName = 'Name-B';
  harness.setState({ providers: snapshotDB() });
  const s2Load = await harness.coordinator.loadCandidates();
  await s2Load.configPromise;
  await flushMicrotasks();

  // Session 2 commits 'Name-B' first
  assert.equal(dbProviders[0].name, 'Name-B');
  assert.equal(harness.getState().providers[0].name, 'Name-B');
  assert.equal(harness.getCandidates()[0].name, 'Name-B');
  assert.equal(harness.coordinator.getDebugState().pendingNameOverrides.size, 0);

  // 3. Delayed Session 1 POST finally reaches server and attempts to write 'Name-A' with expected_name='Codex 1'
  delayedFirstPostGate.resolve();
  await s1Load.configPromise;
  await flushMicrotasks();

  // CAS rejects stale overwrite; DB remains 'Name-B'
  assert.equal(dbProviders[0].name, 'Name-B', 'delayed old session POST must NOT overwrite newer DB name');

  // 4. Subsequent poll reads DB -> monitor & config stay converged on 'Name-B'
  const pollVer1 = harness.coordinator.captureStateVersion();
  assert.equal(harness.coordinator.applyPolledState({ providers: snapshotDB() }, pollVer1), true);
  assert.equal(harness.getState().providers[0].name, 'Name-B');
  assert.equal(harness.getCandidates()[0].name, 'Name-B');

  // 5. Even if an external writer mutated DB to stale 'External-Old', next poll re-detects drift and converges DB & both views back to 'Name-B'
  dbProviders[0].name = 'External-Old';
  const pollVer2 = harness.coordinator.captureStateVersion();
  assert.equal(harness.coordinator.applyPolledState({ providers: snapshotDB() }, pollVer2), true);
  assert.equal(harness.getState().providers[0].name, 'Name-B', 'poll must immediately protect monitor view from drifted DB name');
  await flushMicrotasks();
  assert.equal(dbProviders[0].name, 'Name-B', 'poll self-healing retry must converge DB back to Name-B');
  assert.equal(harness.getCandidates()[0].name, 'Name-B');
});

test('test_noop_config_response_does_not_trigger_redundant_rerender', async () => {
  const helpers = loadHelpersFromHTML();
  let namesUpdatedCalls = 0;
  let state = {
    providers: [{ id: 'p-1', source_type: 'codex-api-key', source_ref: 'idx-1', name: 'Already-Current', base_url: 'https://a.example.com', key_hint: '****1111' }]
  };
  let candidates = [];
  const sourceKey = item => (item.sourceType || item.source_type) + '\u0000' + (item.sourceRef || item.source_ref);

  const coordinator = helpers.createProviderNameCoordinator({
    isLoggedIn: () => true,
    isMutating: () => false,
    getState: () => state,
    setState: next => { state = next; },
    getCandidates: () => candidates,
    setCandidates: next => { candidates = next; },
    getLanguage: () => 'zh-CN',
    authFetch: async url => {
      if (url === '/v0/management/codex-api-key') {
        return { 'codex-api-key': [{ 'auth-index': 'idx-1', 'base-url': 'https://a.example.com', 'api-key': 'sk-1111' }] };
      }
      if (url === '/v8/management/config') {
        return { 'api-keys': { codex: [{ name: 'Already-Current', 'base-url': 'https://a.example.com', keys: [{ auth_index: 'idx-1', 'api-key': 'sk-1111' }] }] } };
      }
      return {};
    },
    apiPrefix: '/v0/management/sub2api-hub',
    sources: TEST_SOURCES,
    normalizeSource: (source, rawItems) => {
      if (source.type !== 'codex-api-key') return [];
      return rawItems.map((item, i) => ({
        sourceType: source.type, sourceRef: item['auth-index'], authIndex: item['auth-index'],
        name: `Codex ${i + 1}`, baseURL: item['base-url'], apiKey: item['api-key'],
        keyHint: '****1111', selected: false, saved: null, hasExplicitName: false,
        nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: i + 1, namePart: ''
      }));
    },
    syncCandidatesFromState: () => {},
    localizeCandidate: () => {},
    sourceKey,
    onNamesUpdated: () => { namesUpdatedCalls++; }
  });

  const { configPromise } = await coordinator.loadCandidates();
  await configPromise;
  await flushMicrotasks();
  assert.equal(namesUpdatedCalls, 0, 'no name change must not trigger redundant DOM rebuild');
});

function loadSiteGroupingHelpersFromHTML() {
  const html = fs.readFileSync(indexHTMLPath, 'utf8');
  const startMarker = '// @site-grouping-helpers:start';
  const endMarker = '// @site-grouping-helpers:end';
  const start = html.indexOf(startMarker);
  const end = html.indexOf(endMarker);
  assert.ok(start !== -1 && end !== -1 && end > start, 'missing @site-grouping-helpers block in web/index.html');
  const block = html.slice(start + startMarker.length, end);
  const wrapper = `${block}
exports.sourceKey = typeof siteItemSourceKey === 'function' ? siteItemSourceKey : undefined;
exports.siteDomainFromOrigin = typeof siteDomainFromOrigin === 'function' ? siteDomainFromOrigin : undefined;
exports.deriveSiteDisplayName = typeof deriveSiteDisplayName === 'function' ? deriveSiteDisplayName : undefined;
exports.buildSiteGroups = typeof buildSiteGroups === 'function' ? buildSiteGroups : undefined;
exports.resolveCandidateOrigins = typeof resolveCandidateOrigins === 'function' ? resolveCandidateOrigins : undefined;
exports.effectiveConfigSource = typeof effectiveConfigSource === 'function' ? effectiveConfigSource : undefined;
exports.checkboxGroupState = typeof checkboxGroupState === 'function' ? checkboxGroupState : undefined;
exports.createSessionLoginRunner = typeof createSessionLoginRunner === 'function' ? createSessionLoginRunner : undefined;
exports.createSiteConfigController = typeof createSiteConfigController === 'function' ? createSiteConfigController : undefined;
exports.siteBalanceSummary = typeof siteBalanceSummary === 'function' ? siteBalanceSummary : undefined;
exports.filterMonitorSites = typeof filterMonitorSites === 'function' ? filterMonitorSites : undefined;
exports.createSiteMonitorController = typeof createSiteMonitorController === 'function' ? createSiteMonitorController : undefined;
exports.createSiteCleanupController = typeof createSiteCleanupController === 'function' ? createSiteCleanupController : undefined;
`;
  const helpers = {};
  vm.compileFunction(wrapper, ['exports', 'TextEncoder'], { filename: 'web/index.html#site-grouping-helpers' })(helpers, TextEncoder);
  return helpers;
}

test('site-grouping: origins and naming', () => {
  const helpers = loadSiteGroupingHelpersFromHTML();
  const { buildSiteGroups } = helpers;

  const groups = buildSiteGroups([
    // Multi-channel common prefix trimming '-', '_', ' '
    { sourceType: 'claude-api-key', sourceRef: 'r1', name: '星驰API-Claude', baseURL: 'https://xc.test/v1', siteOrigin: 'https://xc.test' },
    { sourceType: 'codex-api-key', sourceRef: 'r2', name: '星驰API-gpt', baseURL: 'https://xc.test/chat', siteOrigin: 'https://xc.test' },
    // Prefix < 2 code points after trim -> fallback to first member name (in stable sourceKey order)
    { sourceType: 'claude-api-key', sourceRef: 's2', name: '中-乙', baseURL: 'https://short.test/v1', siteOrigin: 'https://short.test' },
    { sourceType: 'claude-api-key', sourceRef: 's1', name: '中-甲', baseURL: 'https://short.test/v2', siteOrigin: 'https://short.test' },
    // Surrogate pair: 𠮷野 is 2 code points -> valid prefix; 𠮷 is 1 code point -> fallback to first member
    { sourceType: 'claude-api-key', sourceRef: 'u1', name: '𠮷野_A', baseURL: 'https://u2.test/v1', siteOrigin: 'https://u2.test' },
    { sourceType: 'codex-api-key', sourceRef: 'u2', name: '𠮷野_B', baseURL: 'https://u2.test/v2', siteOrigin: 'https://u2.test' },
    { sourceType: 'claude-api-key', sourceRef: 'u3', name: '𠮷-A', baseURL: 'https://u1.test/v1', siteOrigin: 'https://u1.test' },
    { sourceType: 'codex-api-key', sourceRef: 'u4', name: '𠮷-B', baseURL: 'https://u1.test/v2', siteOrigin: 'https://u1.test' },
    // Same display name, different identities -> both preserved; duplicate sourceKey -> first kept
    { sourceType: 'claude-api-key', sourceRef: 'dup-1', name: 'SameName', baseURL: 'https://dup.test/v1', siteOrigin: 'https://dup.test' },
    { sourceType: 'claude-api-key', sourceRef: 'dup-1', name: 'DuplicateShouldDrop', baseURL: 'https://dup.test/v1', siteOrigin: 'https://dup.test' },
    { sourceType: 'codex-api-key', sourceRef: 'dup-2', name: 'SameName', baseURL: 'https://dup.test/v2', siteOrigin: 'https://dup.test' },
    // Empty first name + no usable common prefix -> fallback address
    { sourceType: 'claude-api-key', sourceRef: 'e1', name: '   ', baseURL: 'https://empty.test/v1', siteOrigin: 'https://empty.test' },
    { sourceType: 'codex-api-key', sourceRef: 'e2', name: 'Beta', baseURL: 'https://empty.test/v2', siteOrigin: 'https://empty.test' },
    // Single channel keeps trailing symbols intact
    { sourceType: 'claude-api-key', sourceRef: 'single-1', name: 'Single-Trail-_ ', baseURL: 'https://[2001:db8::1]:8443/v1', siteOrigin: 'https://[2001:db8::1]:8443' },
    // Invalid origins: same raw URL shares raw bucket; different raw URLs & empty URLs separate
    { sourceType: 'claude-api-key', sourceRef: 'bad-1', name: 'Bad-A', baseURL: 'not-a-url', siteOrigin: '' },
    { sourceType: 'codex-api-key', sourceRef: 'bad-2', name: 'Bad-B', baseURL: 'not-a-url', siteOrigin: '' },
    { sourceType: 'claude-api-key', sourceRef: 'bad-3', name: 'BadOther', baseURL: 'other-bad', siteOrigin: '' },
    { sourceType: 'claude-api-key', sourceRef: 'no-url-1', name: '', baseURL: '', siteOrigin: '' },
    { sourceType: 'claude-api-key', sourceRef: 'no-url-2', name: '', baseURL: '', siteOrigin: '' }
  ], 'zh-CN', '未命名站点');

  const byKey = new Map(groups.map(g => [g.key, g]));
  assert.equal(byKey.get('origin:https://xc.test').name, '星驰API');
  assert.equal(byKey.get('origin:https://xc.test').domain, 'xc.test');
  assert.equal(byKey.get('origin:https://short.test').name, '中-甲');
  assert.equal(byKey.get('origin:https://u2.test').name, '𠮷野');
  assert.equal(byKey.get('origin:https://u1.test').name, '𠮷-A');
  assert.equal(byKey.get('origin:https://dup.test').members.length, 2);
  assert.equal(byKey.get('origin:https://dup.test').name, 'SameName');
  assert.equal(byKey.get('origin:https://empty.test').name, 'https://empty.test');
  assert.equal(byKey.get('origin:https://[2001:db8::1]:8443').name, 'Single-Trail-_');
  assert.equal(byKey.get('origin:https://[2001:db8::1]:8443').domain, '[2001:db8::1]:8443');
  assert.equal(byKey.get('raw:not-a-url').members.length, 2);
  assert.equal(byKey.get('raw:not-a-url').name, 'Bad');
  assert.equal(byKey.get('raw:not-a-url').domain, 'not-a-url');
  assert.equal(byKey.get('raw:other-bad').members.length, 1);
  assert.equal(byKey.get('missing:claude-api-key\u0000no-url-1').name, '未命名站点');
  assert.equal(byKey.get('missing:claude-api-key\u0000no-url-1').domain, '—');
  assert.equal(byKey.get('missing:claude-api-key\u0000no-url-2').members.length, 1);
});

test('site-grouping: candidate origin requests', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  const nameHelpers = loadHelpersFromHTML();
  const requestedBatches = [];

  // 1. Deduplication, saved reuse only on exact baseURL match, chunking by UTF-8 JSON bytes, saveError propagation
  const hugeURL = 'https://huge.test/' + 'a'.repeat(1024 * 1024);
  const candidates = [
    { sourceType: 'claude-api-key', sourceRef: '1', baseURL: 'https://saved.test/v1', saved: { base_url: 'https://saved.test/v1', site_origin: 'https://saved.test' } },
    { sourceType: 'claude-api-key', sourceRef: '2', baseURL: 'https://saved.test/v2', saved: { base_url: 'https://saved.test/v1', site_origin: 'https://saved.test' } },
    { sourceType: 'codex-api-key', sourceRef: '3', baseURL: 'https://saved.test/v2', saved: null },
    { sourceType: 'codex-api-key', sourceRef: '4', baseURL: 'HTTPS://Relay.Test:443/v1?q=1#x', saved: null },
    { sourceType: 'codex-api-key', sourceRef: '5', baseURL: 'not-a-url', saved: null },
    { sourceType: 'codex-api-key', sourceRef: '6', baseURL: hugeURL, saved: null }
  ];

  const resolved = await siteHelpers.resolveCandidateOrigins(candidates, {
    apiPrefix: '/v0/management/sub2api-hub',
    maxBatchBytes: 70,
    authFetch: async (url, options) => {
      assert.equal(url, '/v0/management/sub2api-hub/provider-origins');
      assert.equal(options.method, 'POST');
      const body = JSON.parse(options.body);
      requestedBatches.push(body.base_urls);
      return {
        origins: body.base_urls.map(u => {
          if (u === 'https://saved.test/v2') return 'https://saved.test';
          if (u === 'HTTPS://Relay.Test:443/v1?q=1#x') return 'https://relay.test';
          return '';
        }),
        save_errors: body.base_urls.map(u => {
          if (u === 'https://saved.test/v2') return '';
          if (u === 'HTTPS://Relay.Test:443/v1?q=1#x') return 'Base URL must not contain a query or fragment';
          return 'Base URL must use http or https';
        })
      };
    }
  });

  // Saved exact match was NOT sent; duplicates were deduplicated; hugeURL bypassed network with too-long error
  const allRequested = requestedBatches.flat();
  assert.deepEqual(allRequested.sort(), [
    'HTTPS://Relay.Test:443/v1?q=1#x',
    'https://saved.test/v2',
    'not-a-url'
  ]);
  assert.ok(requestedBatches.length >= 2, 'must split requests when exceeding maxBatchBytes');
  assert.deepEqual(resolved.get('https://saved.test/v1'), { siteOrigin: 'https://saved.test', saveError: '' });
  assert.deepEqual(resolved.get('https://saved.test/v2'), { siteOrigin: 'https://saved.test', saveError: '' });
  assert.deepEqual(resolved.get('HTTPS://Relay.Test:443/v1?q=1#x'), {
    siteOrigin: 'https://relay.test',
    saveError: 'Base URL must not contain a query or fragment'
  });
  assert.deepEqual(resolved.get('not-a-url'), { siteOrigin: '', saveError: 'Base URL must use http or https' });
  assert.deepEqual(resolved.get(hugeURL), { siteOrigin: '', saveError: 'Base URL is too long' });

  // 2. Coordinator integration: malformed response leaves unresolved items undefined and marks originLoadFailed; reload recovers
  let shouldFailOrigins = true;
  let originFailedFlag = false;
  const harness = createHarness(nameHelpers, {
    initialState: {
      providers: [
        { id: 'p-saved', source_type: 'claude-api-key', source_ref: 's1', name: 'Saved', base_url: 'https://saved.test/v1', site_origin: 'https://saved.test', key_hint: '****1111' }
      ]
    },
    authFetch: async (url, options) => {
      if (url === '/v0/management/claude-api-key') {
        return {
          'claude-api-key': [
            { 'auth-index': 's1', 'base-url': 'https://saved.test/v1', 'api-key': 'sk-1111' },
            { 'auth-index': 's2', 'base-url': 'https://new.test/v1', 'api-key': 'sk-2222' }
          ]
        };
      }
      if (url === '/v8/management/config') {
        const err = new Error('Not Found');
        err.status = 404;
        throw err;
      }
      if (url === '/v0/management/sub2api-hub/provider-origins') {
        if (shouldFailOrigins) return { origins: ['https://new.test'], save_errors: [] }; // mismatched length
        return { origins: ['https://new.test'], save_errors: [''] };
      }
      return {};
    }
  });

  // Wire resolver via createProviderNameCoordinator directly to verify optional resolveOrigins dependency
  let state = {
    providers: [
      { id: 'p-saved', source_type: 'claude-api-key', source_ref: 's1', name: 'Saved', base_url: 'https://saved.test/v1', site_origin: 'https://saved.test', key_hint: '****1111' }
    ]
  };
  let list = [];
  const sourceKey = item => (item.sourceType || item.source_type) + '\u0000' + (item.sourceRef || item.source_ref);
  const coord = nameHelpers.createProviderNameCoordinator({
    isLoggedIn: () => true,
    isMutating: () => false,
    getState: () => state,
    setState: next => { state = next; },
    getCandidates: () => list,
    setCandidates: next => { list = next; },
    getLanguage: () => 'zh-CN',
    authFetch: async (url) => {
      if (url === '/v0/management/claude-api-key') {
        return {
          'claude-api-key': [
            { 'auth-index': 's1', 'base-url': 'https://saved.test/v1', 'api-key': 'sk-1111' },
            { 'auth-index': 's2', 'base-url': 'https://new.test/v1', 'api-key': 'sk-2222' }
          ]
        };
      }
      if (url === '/v8/management/config') {
        const err = new Error('Not Found');
        err.status = 404;
        throw err;
      }
      if (url === '/v0/management/sub2api-hub/provider-origins') {
        if (shouldFailOrigins) return { origins: ['https://new.test'], save_errors: [] };
        return { origins: ['https://new.test'], save_errors: [''] };
      }
      return {};
    },
    apiPrefix: '/v0/management/sub2api-hub',
    sources: TEST_SOURCES,
    normalizeSource: (source, rawItems) => {
      if (source.type !== 'claude-api-key') return [];
      return rawItems.map((item, i) => ({
        sourceType: source.type, sourceRef: item['auth-index'], authIndex: item['auth-index'],
        name: `Claude ${i + 1}`, baseURL: item['base-url'], apiKey: item['api-key'],
        keyHint: '****', selected: false, saved: null, hasExplicitName: false,
        nameTemplate: 'source', defaultNameTemplate: 'source', nameIndex: i + 1, namePart: ''
      }));
    },
    syncCandidatesFromState: () => {},
    localizeCandidate: () => {},
    sourceKey,
    resolveOrigins: (cands, signal) => siteHelpers.resolveCandidateOrigins(cands, {
      apiPrefix: '/v0/management/sub2api-hub',
      signal,
      authFetch: async (url, opts) => {
        if (shouldFailOrigins) return { origins: ['https://new.test'], save_errors: [] };
        return { origins: ['https://new.test'], save_errors: [''] };
      }
    }),
    onCandidatesLoaded: (_failed, originFailed) => { originFailedFlag = Boolean(originFailed); }
  });

  await coord.loadCandidates();
  assert.equal(originFailedFlag, true, 'mismatched response shape must mark originFailed');
  const savedCand = list.find(c => c.sourceRef === 's1');
  const newCand = list.find(c => c.sourceRef === 's2');
  assert.equal(savedCand.siteOrigin, 'https://saved.test');
  assert.equal(savedCand.saveError, '');
  assert.equal(newCand.siteOrigin, undefined, 'unresolved candidate must stay undefined on error');
  assert.equal(newCand.saveError, undefined);

  shouldFailOrigins = false;
  await coord.loadCandidates();
  assert.equal(originFailedFlag, false, 'reload must recover origin resolution');
  assert.equal(list.find(c => c.sourceRef === 's2').siteOrigin, 'https://new.test');
  assert.equal(list.find(c => c.sourceRef === 's2').saveError, '');
});

test('site-grouping: candidate auth and login generation', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  const nameHelpers = loadHelpersFromHTML();

  // Part 1: Single CPA source 401/403 degrades per source; /provider-origins 401/403 throws and blocks login
  let failedSourceCount = 0;
  let publishedCandidates = null;
  let rememberedSaved = false;
  let appShown = false;
  let rendered = false;
  let pollScheduled = false;
  let activeKey = '';
  let state = null;
  const sourceKey = item => (item.sourceType || item.source_type) + '\u0000' + (item.sourceRef || item.source_ref);

  let originsStatus = 200;
  const makeCoordinator = (authFetchFn) => nameHelpers.createProviderNameCoordinator({
    isLoggedIn: () => Boolean(activeKey),
    isMutating: () => false,
    getState: () => state,
    setState: next => { state = next; },
    getCandidates: () => publishedCandidates || [],
    setCandidates: next => { publishedCandidates = next; },
    getLanguage: () => 'zh-CN',
    authFetch: authFetchFn,
    apiPrefix: '/v0/management/sub2api-hub',
    sources: TEST_SOURCES.slice(0, 2),
    normalizeSource: (source, rawItems) => rawItems.map((item, i) => ({
      sourceType: source.type, sourceRef: item['auth-index'] || String(i),
      name: item.name || `Item ${i + 1}`, baseURL: item['base-url'], apiKey: item['api-key'],
      keyHint: '****', selected: false, saved: null, hasExplicitName: Boolean(item.name),
      nameTemplate: '', defaultNameTemplate: '', nameIndex: i + 1, namePart: ''
    })),
    syncCandidatesFromState: () => {},
    localizeCandidate: () => {},
    sourceKey,
    resolveOrigins: (cands, signal) => siteHelpers.resolveCandidateOrigins(cands, {
      apiPrefix: '/v0/management/sub2api-hub',
      signal,
      authFetch: authFetchFn
    }),
    onCandidatesLoaded: failed => { failedSourceCount = failed; }
  });

  const authFetch401Origin = async (url) => {
    if (url === '/v0/management/sub2api-hub/state') return { providers: [], latest_checkin_logs: [] };
    if (url === '/v0/management/openai-compatibility') {
      const err = new Error('Forbidden');
      err.status = 403;
      throw err;
    }
    if (url === '/v0/management/claude-api-key') {
      return { 'claude-api-key': [{ 'auth-index': 'c1', 'base-url': 'https://a.test/v1', 'api-key': 'sk-1' }] };
    }
    if (url === '/v8/management/config') return {};
    if (url === '/v0/management/sub2api-hub/provider-origins') {
      if (originsStatus === 401) {
        const err = new Error('Unauthorized');
        err.status = 401;
        throw err;
      }
      return { origins: ['https://a.test'], save_errors: [''] };
    }
    return {};
  };

  let coord = makeCoordinator(authFetch401Origin);
  const runner = siteHelpers.createSessionLoginRunner({
    resetCoordinators: () => coord.resetSession(),
    setSessionKey: (key) => { activeKey = key; },
    fetchState: () => authFetch401Origin('/v0/management/sub2api-hub/state'),
    applyState: (next) => { state = next; },
    loadCandidates: () => coord.loadCandidates(),
    onRemember: () => { rememberedSaved = true; },
    onClearRemember: () => {},
    onShowApp: () => { appShown = true; },
    onRenderAll: () => { rendered = true; },
    onSchedulePoll: () => { pollScheduled = true; }
  });

  // First: /provider-origins returns 401 -> login throws 401, does NOT publish candidates, save key, showApp, renderAll, or poll
  originsStatus = 401;
  await assert.rejects(() => runner.login('same-key', true, 999999999), err => err.status === 401);
  assert.equal(publishedCandidates, null, 'must not publish candidates on /provider-origins 401');
  assert.equal(rememberedSaved, false);
  assert.equal(appShown, false);
  assert.equal(rendered, false);
  assert.equal(pollScheduled, false);

  // Second: /provider-origins succeeds while one CPA source returns 403 -> degrades gracefully, reports failed=1, keeps claude candidate
  originsStatus = 200;
  await runner.login('same-key', true, 999999999);
  assert.equal(failedSourceCount, 1);
  assert.equal(publishedCandidates.length, 1);
  assert.equal(publishedCandidates[0].siteOrigin, 'https://a.test');
  assert.equal(appShown, true);
  assert.equal(rendered, true);
  assert.equal(pollScheduled, true);

  // Part 2: Re-login with SAME key after logout; stale first login resolving or rejecting must not touch session 2
  const firstStateGate = deferred();
  const secondStateGate = deferred();
  let stateCall = 0;
  let stateAppliedLog = [];
  let appShownCount = 0;
  let activeKey2 = '';
  let state2 = null;
  let cands2 = [];
  const authFetchGen = async (url) => {
    if (url === '/v0/management/sub2api-hub/state') {
      stateCall++;
      return stateCall === 1 ? firstStateGate.promise : secondStateGate.promise;
    }
    if (url === '/v0/management/claude-api-key') {
      return { 'claude-api-key': [{ 'auth-index': 'c2', 'base-url': 'https://b.test/v1', 'api-key': 'sk-2' }] };
    }
    if (url === '/v0/management/sub2api-hub/provider-origins') {
      return { origins: ['https://b.test'], save_errors: [''] };
    }
    return {};
  };
  const coord2 = nameHelpers.createProviderNameCoordinator({
    isLoggedIn: () => Boolean(activeKey2),
    isMutating: () => false,
    getState: () => state2,
    setState: next => { state2 = next; },
    getCandidates: () => cands2,
    setCandidates: next => { cands2 = next; },
    getLanguage: () => 'zh-CN',
    authFetch: authFetchGen,
    apiPrefix: '/v0/management/sub2api-hub',
    sources: [TEST_SOURCES[1]],
    normalizeSource: (source, rawItems) => rawItems.map((item, i) => ({
      sourceType: source.type, sourceRef: item['auth-index'],
      name: `C ${i + 1}`, baseURL: item['base-url'], apiKey: item['api-key'],
      keyHint: '****', selected: false, saved: null, hasExplicitName: false,
      nameTemplate: '', defaultNameTemplate: '', nameIndex: i + 1, namePart: ''
    })),
    syncCandidatesFromState: () => {},
    localizeCandidate: () => {},
    sourceKey,
    resolveOrigins: (cands, signal) => siteHelpers.resolveCandidateOrigins(cands, {
      apiPrefix: '/v0/management/sub2api-hub',
      signal,
      authFetch: authFetchGen
    })
  });
  const runner2 = siteHelpers.createSessionLoginRunner({
    resetCoordinators: () => coord2.resetSession(),
    setSessionKey: (key) => { activeKey2 = key; },
    fetchState: () => authFetchGen('/v0/management/sub2api-hub/state'),
    applyState: (next) => { state2 = next; stateAppliedLog.push(next.tag); },
    loadCandidates: () => coord2.loadCandidates(),
    onRemember: () => {},
    onClearRemember: () => {},
    onShowApp: () => { appShownCount++; },
    onRenderAll: () => {},
    onSchedulePoll: () => {}
  });

  const login1 = runner2.login('same-key', false, undefined);
  runner2.invalidateSession(); // simulates showLogin/logout
  const login2 = runner2.login('same-key', false, undefined);
  secondStateGate.resolve({ tag: 'session-2', providers: [] });
  const r2 = await login2;
  assert.equal(r2.aborted, false);
  assert.deepEqual(stateAppliedLog, ['session-2']);
  assert.equal(appShownCount, 1);

  // Now stale login1 rejects with 401 — must be swallowed as stale and must not clobber session 2
  const staleErr = new Error('Unauthorized');
  staleErr.status = 401;
  firstStateGate.reject(staleErr);
  const r1 = await login1;
  assert.equal(r1.aborted, true);
  assert.equal(activeKey2, 'same-key');
  assert.deepEqual(stateAppliedLog, ['session-2']);
  assert.equal(appShownCount, 1);
});

function createSiteConfigTestHarness(siteHelpers, { initialState, initialCandidates, onPut, onConfirm, initialWriteBlocked = false }) {
  let state = initialState;
  let candidates = initialCandidates;
  let writeBlocked = initialWriteBlocked;
  let mutating = false;
  let sessionGen = 1;
  let renderCount = 0;
  let monitorRenders = 0;
  let refreshCalls = 0;
  const confirmCalls = [];
  const putPayloads = [];
  const toasts = [];
  const errors = [];

  const dict = {
    'site.unnamed': '未命名站点',
    'config.monitorAria': '监控 {name}',
    'config.missingCPA': ' · CPA 中未发现',
    'config.inheritProxy': '继承全局代理',
    'config.saveProxy': '保存代理',
    'config.clearDedicatedProxy': '清除专属代理',
    'config.monitored': '已纳入监控',
    'config.partialMonitored': '部分监控 ({selected}/{total})',
    'config.unmonitored': '未监控',
    'config.channelCount': '{count} 条渠道',
    'config.expand': '展开',
    'config.collapse': '收起',
    'config.unselectAll': '取消全部',
    'config.proxyNoAutoInherit': '新增渠道不会自动继承；保存代理后统一应用到当前已勾选渠道',
    'config.savedBaseURLInUse': '当前沿用已存地址：{url}',
    'confirm.removeProvider': '移出“{name}”将删除该供应商的已保存探测历史，确定继续？',
    'confirm.removeSite': '取消监控“{name}”下已勾选的 {count} 条渠道？这将同时删除对应的历史记录。',
    'confirm.removeCheckinSuffix': '同时将清理相应站点的每日签到配置与记录。',
    'message.providerAdded': '{name} 已纳入监控',
    'message.providerRemoved': '{name} 已移出监控',
    'message.siteAdded': '{name} 已纳入监控',
    'message.siteRemoved': '{name} 已移出监控',
    'message.dedicatedProxySaved': '{name} 的专属代理已保存',
    'message.dedicatedProxyCleared': '{name} 的专属代理已清除',
    'settings.configured': '已配置：{hint}',
    'error.enterDedicatedProxy': '请输入专属代理地址；如需删除请使用“清除专属代理”'
  };
  const t = (key, vars = {}) => {
    let text = dict[key] ?? key;
    for (const [k, v] of Object.entries(vars)) text = text.replaceAll(`{${k}}`, String(v));
    return text;
  };
  const escapeHTML = value => String(value ?? '').replace(/[&<>'"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', "'": '&#39;', '"': '&quot;' }[c]));
  const sourceKey = siteHelpers.sourceKey;

  const syncCandidatesFromState = () => {
    const saved = new Map((state?.providers || []).map(p => [sourceKey(p), p]));
    candidates = candidates.filter(c => !c.missing || saved.has(sourceKey(c)));
    candidates.forEach(c => {
      c.saved = saved.get(sourceKey(c)) || null;
      c.selected = Boolean(c.saved);
      if (c.saved && c.saved.base_url === c.baseURL && typeof c.saved.site_origin === 'string') {
        c.siteOrigin = c.saved.site_origin;
        c.saveError = '';
      }
      saved.delete(sourceKey(c));
    });
    for (const p of saved.values()) {
      const hasOrigin = typeof p.site_origin === 'string';
      candidates.push({
        sourceType: p.source_type, sourceRef: p.source_ref, name: p.name, baseURL: p.base_url,
        siteOrigin: hasOrigin ? p.site_origin : undefined, saveError: hasOrigin ? '' : undefined,
        apiKey: '', keyHint: p.key_hint, saved: p, selected: true, missing: true
      });
    }
  };

  let lastRendered = { rowsHTML: '', sites: [] };
  const controller = siteHelpers.createSiteConfigController({
    t,
    escapeHTML,
    sourceLabel: type => type,
    getLanguage: () => 'zh-CN',
    getState: () => state,
    setStateProviders: response => { state.providers = response.providers || []; },
    getCandidates: () => candidates,
    syncCandidatesFromState,
    isBusy: () => mutating || Boolean(state?.active_batch) || Boolean(state?.active_checkin),
    setMutating: next => { mutating = next; },
    isWriteBlocked: () => writeBlocked || candidates.some(c => typeof c.siteOrigin !== 'string' || typeof c.saveError !== 'string'),
    getSessionGen: () => sessionGen,
    confirm: msg => {
      confirmCalls.push(msg);
      return onConfirm ? onConfirm(msg) : true;
    },
    putProviders: async payload => {
      putPayloads.push(payload);
      if (onPut) {
        const custom = await onPut(payload);
        if (custom !== undefined) return custom;
      }
      const next = payload.map((p, idx) => ({
        id: p.id || `new-${idx + 1}`,
        source_type: p.source_type,
        source_ref: p.source_ref,
        name: p.name,
        base_url: p.base_url,
        site_origin: p.base_url.startsWith('https://xc.test') ? 'https://xc.test'
          : p.base_url.startsWith('https://relay.test') ? 'https://relay.test'
          : p.base_url.startsWith('https://other.test') ? 'https://other.test'
          : '',
        key_hint: '****',
        proxy_configured: p.proxy_url !== undefined ? Boolean(p.proxy_url) : Boolean((state.providers || []).find(s => s.id === p.id)?.proxy_configured),
        proxy_hint: p.proxy_url !== undefined ? (p.proxy_url ? 'http://proxy-hint' : '') : ((state.providers || []).find(s => s.id === p.id)?.proxy_hint || '')
      }));
      return { providers: next };
    },
    beforeMutation: () => {},
    afterMutation: () => {},
    flushPendingSync: () => {},
    reloadCheckinAfterMutation: async () => {},
    onRenderView: snapshot => { renderCount++; lastRendered = snapshot; },
    onMonitorUpdated: () => { monitorRenders++; },
    onToast: (msg, isErr) => { toasts.push({ msg, isErr: Boolean(isErr) }); },
    onActionError: err => { errors.push(err); }
  });

  return {
    controller,
    getState: () => state,
    setState: next => { state = next; },
    getCandidates: () => candidates,
    setCandidates: next => { candidates = next; },
    setWriteBlocked: next => { writeBlocked = next; },
    bumpSessionGen: () => { sessionGen++; mutating = false; controller.resetSession(); },
    getLastRendered: () => lastRendered,
    getRenderCount: () => renderCount,
    getConfirmCalls: () => confirmCalls,
    getPutPayloads: () => putPayloads,
    getToasts: () => toasts,
    getErrors: () => errors,
    getRefreshCalls: () => refreshCalls,
    getMonitorRenders: () => monitorRenders
  };
}

test('site-config: tri-state selection and confirmation', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  assert.equal(typeof siteHelpers.createSiteConfigController, 'function', 'createSiteConfigController must be exported');

  // 1. Half-selected site A(selected) + B(unselected) + cross-site C(selected)
  let confirmAnswer = true;
  let putBehavior = null;
  const h = createSiteConfigTestHarness(siteHelpers, {
    initialState: {
      providers: [
        { id: 'id-a', source_type: 'claude-api-key', source_ref: 'ref-a', name: '星驰API-Claude', base_url: 'https://xc.test/v1', site_origin: 'https://xc.test', key_hint: '****a', proxy_configured: false, proxy_hint: '' },
        { id: 'id-c', source_type: 'codex-api-key', source_ref: 'ref-c', name: 'OtherSite', base_url: 'https://other.test/v1', site_origin: 'https://other.test', key_hint: '****c', proxy_configured: true, proxy_hint: 'http://other-proxy' }
      ]
    },
    initialCandidates: [
      { sourceType: 'claude-api-key', sourceRef: 'ref-a', name: '星驰API-Claude', baseURL: 'https://xc.test/v1', siteOrigin: 'https://xc.test', saveError: '', apiKey: 'sk-a', keyHint: '****a', selected: true, saved: { id: 'id-a', source_type: 'claude-api-key', source_ref: 'ref-a', name: '星驰API-Claude', base_url: 'https://xc.test/v1', site_origin: 'https://xc.test', proxy_configured: false, proxy_hint: '' } },
      { sourceType: 'codex-api-key', sourceRef: 'ref-b', name: '星驰API-gpt', baseURL: 'https://xc.test/chat', siteOrigin: 'https://xc.test', saveError: '', apiKey: 'sk-b', keyHint: '****b', selected: false, saved: null },
      { sourceType: 'codex-api-key', sourceRef: 'ref-c', name: 'OtherSite', baseURL: 'https://other.test/v1', siteOrigin: 'https://other.test', saveError: '', apiKey: 'sk-c', keyHint: '****c', selected: true, saved: { id: 'id-c', source_type: 'codex-api-key', source_ref: 'ref-c', name: 'OtherSite', base_url: 'https://other.test/v1', site_origin: 'https://other.test', proxy_configured: true, proxy_hint: 'http://other-proxy' } }
    ],
    onConfirm: () => confirmAnswer,
    onPut: payload => (putBehavior ? putBehavior(payload) : undefined)
  });

  const snap0 = h.controller.render();
  const xc0 = snap0.sites.find(s => s.key === 'origin:https://xc.test');
  assert.equal(xc0.name, '星驰API');
  assert.deepEqual(xc0.checkboxState, { checked: false, indeterminate: true });
  assert.equal(xc0.showUnselectAll, true, 'half-selected site must offer unselect-all button');

  // Expand does NOT send PUT
  h.controller.toggleExpand('origin:https://xc.test');
  assert.equal(h.getPutPayloads().length, 0);
  assert.equal(h.controller.isExpanded('origin:https://xc.test'), true);

  // Clicking half-selected master checkbox selects all (A + B) in one PUT, keeping C
  await h.controller.setSiteSelection('origin:https://xc.test', true);
  assert.equal(h.getConfirmCalls().length, 0);
  assert.equal(h.getPutPayloads().length, 1);
  assert.deepEqual(h.getPutPayloads()[0].map(p => p.source_ref).sort(), ['ref-a', 'ref-b', 'ref-c']);
  assert.equal(h.getRefreshCalls(), 0);
  const xcFull = h.getLastRendered().sites.find(s => s.key === 'origin:https://xc.test');
  assert.deepEqual(xcFull.checkboxState, { checked: true, indeterminate: false });

  // Removing single child B while A remains on same origin -> single confirm WITHOUT checkin suffix
  confirmAnswer = true;
  await h.controller.setSiteSelection('origin:https://xc.test', false, 'codex-api-key\u0000ref-b');
  assert.equal(h.getConfirmCalls().length, 1);
  assert.match(h.getConfirmCalls()[0], /星驰API-gpt/);
  assert.match(h.getConfirmCalls()[0], /探测历史/);
  assert.doesNotMatch(h.getConfirmCalls()[0], /每日签到/);

  // Half-selected "unselect all" triggers ONE site confirm WITH checkin suffix; cancel keeps state & sends no PUT
  confirmAnswer = false;
  const putsBeforeCancel = h.getPutPayloads().length;
  await h.controller.setSiteSelection('origin:https://xc.test', false);
  assert.equal(h.getConfirmCalls().length, 2);
  assert.match(h.getConfirmCalls()[1], /星驰API/);
  assert.match(h.getConfirmCalls()[1], /1 条渠道/);
  assert.match(h.getConfirmCalls()[1], /历史记录/);
  assert.match(h.getConfirmCalls()[1], /每日签到配置与记录/);
  assert.equal(h.getPutPayloads().length, putsBeforeCancel);
  assert.deepEqual(h.getLastRendered().sites.find(s => s.key === 'origin:https://xc.test').checkboxState, { checked: false, indeterminate: true });

  // Re-select B, then full-site uncheck -> ONE confirm listing 2 channels + checkin suffix, and 409 error leaves selection unchanged
  confirmAnswer = true;
  await h.controller.setSiteSelection('origin:https://xc.test', true);
  putBehavior = async () => { const err = new Error('Conflict'); err.status = 409; throw err; };
  await h.controller.setSiteSelection('origin:https://xc.test', false);
  assert.match(h.getConfirmCalls().at(-1), /2 条渠道/);
  assert.match(h.getConfirmCalls().at(-1), /每日签到配置与记录/);
  assert.equal(h.getCandidates().filter(c => c.siteOrigin === 'https://xc.test' && c.selected).length, 2, '409 must keep previous selection');
  putBehavior = null;

  // Origin resolution failed -> writeBlocked prevents even confirmation dialog or PUT
  h.setWriteBlocked(true);
  const confirmsBeforeBlocked = h.getConfirmCalls().length;
  const putsBeforeBlocked = h.getPutPayloads().length;
  await h.controller.setSiteSelection('origin:https://xc.test', false);
  assert.equal(h.getConfirmCalls().length, confirmsBeforeBlocked, 'writeBlocked must not even open confirm dialog');
  assert.equal(h.getPutPayloads().length, putsBeforeBlocked);
  h.setWriteBlocked(false);

  // Saved empty site_origin (legacy invalid origin) removal must NOT mention check-in site deletion
  h.setState({
    providers: [
      { id: 'id-raw', source_type: 'claude-api-key', source_ref: 'ref-raw', name: 'RawLegacy', base_url: 'not-a-url', site_origin: '', key_hint: '****r', proxy_configured: false, proxy_hint: '' }
    ]
  });
  h.setCandidates([
    { sourceType: 'claude-api-key', sourceRef: 'ref-raw', name: 'RawLegacy', baseURL: 'not-a-url', siteOrigin: '', saveError: '', apiKey: 'sk-r', keyHint: '****r', selected: true, saved: h.getState().providers[0] }
  ]);
  h.controller.render();
  const cCount = h.getConfirmCalls().length;
  await h.controller.setSiteSelection('raw:not-a-url', false);
  assert.equal(h.getConfirmCalls().length, cCount + 1);
  assert.doesNotMatch(h.getConfirmCalls().at(-1), /每日签到/);

  // Saved provider whose candidate URL moved to another origin: removing it checks OLD persisted origin against predicted remaining origins
  h.setState({
    providers: [
      { id: 'id-m1', source_type: 'claude-api-key', source_ref: 'm1', name: 'Moved-1', base_url: 'https://old.test/v1', site_origin: 'https://old.test', key_hint: '****1', proxy_configured: false, proxy_hint: '' },
      { id: 'id-m2', source_type: 'codex-api-key', source_ref: 'm2', name: 'StillOld-2', base_url: 'https://old.test/v2', site_origin: 'https://old.test', key_hint: '****2', proxy_configured: false, proxy_hint: '' }
    ]
  });
  h.setCandidates([
    { sourceType: 'claude-api-key', sourceRef: 'm1', name: 'Moved-1', baseURL: 'https://new.test/v1', siteOrigin: 'https://new.test', saveError: '', apiKey: 'sk-1', keyHint: '****1', selected: true, saved: h.getState().providers[0] },
    { sourceType: 'codex-api-key', sourceRef: 'm2', name: 'StillOld-2', baseURL: 'https://old.test/v2', siteOrigin: 'https://old.test', saveError: '', apiKey: 'sk-2', keyHint: '****2', selected: true, saved: h.getState().providers[1] }
  ]);
  h.controller.render();
  // Removing m1 (persisted under https://old.test) while m2 still keeps https://old.test -> NO checkin suffix
  await h.controller.setSiteSelection('origin:https://new.test', false);
  assert.doesNotMatch(h.getConfirmCalls().at(-1), /每日签到/);
});

test('site-config: mixed savable and read-only candidates', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();

  // Mixed site: A valid, B has query/fragment saveError; plus read-only site D (only unsavable)
  const h = createSiteConfigTestHarness(siteHelpers, {
    initialState: { providers: [] },
    initialCandidates: [
      { sourceType: 'claude-api-key', sourceRef: 'a', name: 'Relay-A', baseURL: 'https://relay.test/v1', siteOrigin: 'https://relay.test', saveError: '', apiKey: 'sk-a', keyHint: '****a', selected: false, saved: null },
      { sourceType: 'codex-api-key', sourceRef: 'b', name: 'Relay-B', baseURL: 'https://relay.test/v1?q=1#x', siteOrigin: 'https://relay.test', saveError: 'Base URL must not contain a query or fragment <script>', apiKey: 'sk-b', keyHint: '****b', selected: false, saved: null },
      { sourceType: 'codex-api-key', sourceRef: 'd', name: 'BadOnly', baseURL: 'ftp://bad.test/v1', siteOrigin: '', saveError: 'Base URL must use http or https', apiKey: 'sk-d', keyHint: '****d', selected: false, saved: null }
    ]
  });

  h.controller.toggleExpand('origin:https://relay.test');
  const snap = h.controller.render();
  const relaySite = snap.sites.find(s => s.key === 'origin:https://relay.test');
  const badSite = snap.sites.find(s => s.key === 'raw:ftp://bad.test/v1');
  assert.equal(relaySite.members.length, 2, 'channel count must still show total 2');
  assert.equal(badSite.readOnly, true);
  assert.ok(snap.rowsHTML.includes('&lt;script&gt;'), 'saveError must be HTML-escaped');
  assert.ok(!snap.rowsHTML.includes('<script>'));

  // Direct calls on unsavable child B or read-only site D do nothing
  await h.controller.setSiteSelection('origin:https://relay.test', true, 'codex-api-key\u0000b');
  await h.controller.setSiteSelection('raw:ftp://bad.test/v1', true);
  await h.controller.setSiteProxy('raw:ftp://bad.test/v1', false);
  assert.equal(h.getPutPayloads().length, 0);

  // Select all on mixed site submits ONLY A (raw baseURL preserved), master becomes checked (not indeterminate)
  await h.controller.setSiteSelection('origin:https://relay.test', true);
  assert.equal(h.getPutPayloads().length, 1);
  assert.deepEqual(h.getPutPayloads()[0].map(p => [p.source_ref, p.base_url]), [['a', 'https://relay.test/v1']]);
  const relayAfter = h.getLastRendered().sites.find(s => s.key === 'origin:https://relay.test');
  assert.equal(relayAfter.members.length, 2);
  assert.deepEqual(relayAfter.checkboxState, { checked: true, indeterminate: false });

  // Save & clear proxy on mixed site covers ONLY A, never B
  h.controller.setSiteProxyDraft('origin:https://relay.test', 'http://127.0.0.1:7890');
  await h.controller.setSiteProxy('origin:https://relay.test', false);
  assert.equal(h.getPutPayloads().at(-1).length, 1);
  assert.equal(h.getPutPayloads().at(-1)[0].source_ref, 'a');
  assert.equal(h.getPutPayloads().at(-1)[0].proxy_url, 'http://127.0.0.1:7890');

  await h.controller.setSiteProxy('origin:https://relay.test', true);
  assert.equal(h.getPutPayloads().at(-1).length, 1);
  assert.equal(h.getPutPayloads().at(-1)[0].proxy_url, '');

  // Saved provider A whose CPA baseURL later became invalid & points to another origin:
  // grouped under persisted origin, PUT keeps saved base_url & omits candidate api_key, cannot re-add after removal
  const savedA = { id: 'saved-a', source_type: 'claude-api-key', source_ref: 'a', name: 'Relay-A', base_url: 'https://relay.test/v1', site_origin: 'https://relay.test', key_hint: '****old', proxy_configured: false, proxy_hint: '' };
  const h2 = createSiteConfigTestHarness(siteHelpers, {
    initialState: { providers: [savedA] },
    initialCandidates: [
      { sourceType: 'claude-api-key', sourceRef: 'a', name: 'Relay-A', baseURL: 'https://evil.test/v1?q=1', siteOrigin: 'https://evil.test', saveError: 'Base URL must not contain a query or fragment', apiKey: 'sk-new-evil-key', keyHint: '****new', selected: true, saved: savedA }
    ]
  });
  h2.controller.toggleExpand('origin:https://relay.test');
  const snap2 = h2.controller.render();
  assert.ok(snap2.sites.some(s => s.key === 'origin:https://relay.test'), 'must stay under persisted site origin');
  assert.ok(snap2.rowsHTML.includes('https://evil.test/v1?q=1'));
  assert.ok(snap2.rowsHTML.includes('https://relay.test/v1'));

  h2.controller.setSiteProxyDraft('origin:https://relay.test', 'http://127.0.0.1:9999');
  await h2.controller.setSiteProxy('origin:https://relay.test', false);
  const proxyPut = h2.getPutPayloads().at(-1);
  assert.equal(proxyPut.length, 1);
  assert.equal(proxyPut[0].id, 'saved-a');
  assert.equal(proxyPut[0].base_url, 'https://relay.test/v1', 'must keep persisted base_url');
  assert.equal('api_key' in proxyPut[0], false, 'must NOT send CPA candidate api_key on invalid fallback');

  // Remove A after confirm -> now A is unselected with saveError and cannot be re-added
  await h2.controller.setSiteSelection('origin:https://relay.test', false);
  assert.equal(h2.getState().providers.length, 0);
  const putsBeforeReadd = h2.getPutPayloads().length;
  await h2.controller.setSiteSelection('origin:https://evil.test', true);
  assert.equal(h2.getPutPayloads().length, putsBeforeReadd, 'cannot re-add removed provider with invalid CPA URL');
});

test('site-config: explicit proxy and session boundary', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  const savedA = { id: 'id-a', source_type: 'claude-api-key', source_ref: 'ref-a', name: '星驰API-Claude', base_url: 'https://xc.test/v1', site_origin: 'https://xc.test', key_hint: '****a', proxy_configured: true, proxy_hint: 'http://hint-a:7890' };
  const savedC = { id: 'id-c', source_type: 'codex-api-key', source_ref: 'ref-c', name: 'OtherSite', base_url: 'https://other.test/v1', site_origin: 'https://other.test', key_hint: '****c', proxy_configured: true, proxy_hint: 'http://hint-c:7891' };

  let failNextPut = false;
  let putGate = null;
  const h = createSiteConfigTestHarness(siteHelpers, {
    initialState: { providers: [savedA, savedC] },
    initialCandidates: [
      { sourceType: 'claude-api-key', sourceRef: 'ref-a', name: '星驰API-Claude', baseURL: 'https://xc.test/v1', siteOrigin: 'https://xc.test', saveError: '', apiKey: 'sk-a', keyHint: '****a', selected: true, saved: savedA },
      { sourceType: 'codex-api-key', sourceRef: 'ref-b', name: '星驰API-gpt', baseURL: 'https://xc.test/chat', siteOrigin: 'https://xc.test', saveError: '', apiKey: 'sk-b', keyHint: '****b', selected: false, saved: null },
      { sourceType: 'codex-api-key', sourceRef: 'ref-c', name: 'OtherSite', baseURL: 'https://other.test/v1', siteOrigin: 'https://other.test', saveError: '', apiKey: 'sk-c', keyHint: '****c', selected: true, saved: savedC }
    ],
    onPut: async payload => {
      if (putGate) await putGate.promise;
      if (failNextPut) {
        failNextPut = false;
        throw new Error('proxy rejected');
      }
      return {
        providers: payload.map((p, idx) => ({
          id: p.id || `new-${idx + 1}`,
          source_type: p.source_type,
          source_ref: p.source_ref,
          name: p.name,
          base_url: p.base_url,
          site_origin: p.base_url.startsWith('https://xc.test') ? 'https://xc.test' : 'https://other.test',
          key_hint: '****',
          proxy_configured: p.proxy_url !== undefined ? Boolean(p.proxy_url) : Boolean((h.getState().providers || []).find(s => s.id === p.id)?.proxy_configured),
          proxy_hint: p.proxy_url !== undefined ? (p.proxy_url ? 'http://saved-hint' : '') : ((h.getState().providers || []).find(s => s.id === p.id)?.proxy_hint || '')
        }))
      };
    }
  });

  // Draft input does not prefill hint into password value; hint is placeholder only
  const snap0 = h.controller.render();
  const xc0 = snap0.sites.find(s => s.key === 'origin:https://xc.test');
  assert.equal(xc0.proxyHint, 'http://hint-a:7890');
  assert.equal(h.controller.getSiteProxyDraft('origin:https://xc.test'), '');

  // Type draft, then select B -> PUT must NOT include proxy_url, draft stays intact
  h.controller.setSiteProxyDraft('origin:https://xc.test', 'http://u:secret-draft@127.0.0.1:8080');
  await h.controller.setSiteSelection('origin:https://xc.test', true, 'codex-api-key\u0000ref-b');
  const selectPayload = h.getPutPayloads().at(-1);
  assert.ok(selectPayload.every(p => !('proxy_url' in p)), 'selecting channel must never submit proxy draft');
  assert.equal(h.controller.getSiteProxyDraft('origin:https://xc.test'), 'http://u:secret-draft@127.0.0.1:8080');

  // Remove B then re-select B -> still no proxy_url in PUT, draft still kept
  await h.controller.setSiteSelection('origin:https://xc.test', false, 'codex-api-key\u0000ref-b');
  await h.controller.setSiteSelection('origin:https://xc.test', true, 'codex-api-key\u0000ref-b');
  assert.ok(h.getPutPayloads().at(-1).every(p => !('proxy_url' in p)));
  assert.equal(h.controller.getSiteProxyDraft('origin:https://xc.test'), 'http://u:secret-draft@127.0.0.1:8080');

  // Explicit save fails -> draft is preserved for retry
  failNextPut = true;
  await assert.rejects(() => h.controller.setSiteProxy('origin:https://xc.test', false), /proxy rejected/);
  assert.equal(h.controller.getSiteProxyDraft('origin:https://xc.test'), 'http://u:secret-draft@127.0.0.1:8080');

  // Retry succeeds -> A & B receive same proxy_url, C has NO proxy_url field, draft cleared
  await h.controller.setSiteProxy('origin:https://xc.test', false);
  const savePayload = h.getPutPayloads().at(-1);
  assert.equal(savePayload.find(p => p.source_ref === 'ref-a').proxy_url, 'http://u:secret-draft@127.0.0.1:8080');
  assert.equal(savePayload.find(p => p.source_ref === 'ref-b').proxy_url, 'http://u:secret-draft@127.0.0.1:8080');
  assert.equal('proxy_url' in savePayload.find(p => p.source_ref === 'ref-c'), false);
  assert.equal(h.controller.getSiteProxyDraft('origin:https://xc.test'), '');

  // Explicit clear -> A & B receive '', C has NO proxy_url field
  await h.controller.setSiteProxy('origin:https://xc.test', true);
  const clearPayload = h.getPutPayloads().at(-1);
  assert.equal(clearPayload.find(p => p.source_ref === 'ref-a').proxy_url, '');
  assert.equal(clearPayload.find(p => p.source_ref === 'ref-b').proxy_url, '');
  assert.equal('proxy_url' in clearPayload.find(p => p.source_ref === 'ref-c'), false);

  // Logout while PUT is in flight -> stale completion must not overwrite new session state or drafts
  putGate = deferred();
  h.controller.setSiteProxyDraft('origin:https://xc.test', 'http://stale-draft:1111');
  const inFlight = h.controller.setSiteProxy('origin:https://xc.test', false);
  h.bumpSessionGen(); // simulates logout + new session
  assert.equal(h.controller.getSiteProxyDraft('origin:https://xc.test'), '');
  h.setState({ providers: [{ id: 'new-session-p', source_type: 'claude-api-key', source_ref: 's2', name: 'S2', base_url: 'https://s2.test/v1', site_origin: 'https://s2.test', key_hint: '****' }] });
  putGate.resolve();
  await inFlight;
  assert.deepEqual(h.getState().providers.map(p => p.id), ['new-session-p'], 'stale PUT must not clobber new session');

  // Stale PUT rejecting with 401 after logout/re-login must be swallowed and NOT leak to runAction/handleActionError
  const staleErrGate = deferred();
  putGate = staleErrGate;
  failNextPut = false;
  h.setCandidates([
    { sourceType: 'claude-api-key', sourceRef: 's2', name: 'S2', baseURL: 'https://s2.test/v1', siteOrigin: 'https://s2.test', saveError: '', apiKey: 'sk-s2', keyHint: '****', selected: true, saved: h.getState().providers[0] }
  ]);
  h.controller.setSiteProxyDraft('origin:https://s2.test', 'http://stale-401:8080');
  const staleRejectingPut = h.controller.setSiteProxy('origin:https://s2.test', false);
  h.bumpSessionGen(); // simulates logout + new session
  h.controller.setSiteProxyDraft('origin:https://s2.test', 'http://fresh-session-draft:9090');
  const err401 = new Error('Unauthorized');
  err401.status = 401;
  staleErrGate.reject(err401);
  await assert.doesNotReject(() => staleRejectingPut, 'stale setSiteProxy 401 rejection must not bubble to runAction/handleActionError');
  assert.equal(h.getErrors().length, 0);
  assert.equal(h.controller.getSiteProxyDraft('origin:https://s2.test'), 'http://fresh-session-draft:9090');
});

test('site-monitor: balance search and detail', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  assert.equal(typeof siteHelpers.siteBalanceSummary, 'function', 'siteBalanceSummary must be exported');
  assert.equal(typeof siteHelpers.filterMonitorSites, 'function', 'filterMonitorSites must be exported');
  assert.equal(typeof siteHelpers.createSiteMonitorController, 'function', 'createSiteMonitorController must be exported');

  // 1. Representative balance: A failed (newer), B succeeded with 0 USD & 0x multiplier, C succeeded with 9 USD
  const pA = {
    id: 'id-a', source_type: 'claude-api-key', source_ref: 'a', name: '星驰API-Claude',
    base_url: 'https://xc.test/v1', site_origin: 'https://xc.test', key_hint: '****a',
    updated_at: '2026-12-03T12:00:00Z',
    latest: { id: 10, success: false, observed_at: '2026-12-03T11:30:00Z', error: 'timeout' }
  };
  const pB = {
    id: 'id-b', source_type: 'codex-api-key', source_ref: 'b', name: '星驰API-gpt',
    base_url: 'https://xc.test/chat', site_origin: 'https://xc.test', key_hint: '****b',
    updated_at: '2026-12-03T08:00:00Z',
    latest: {
      id: 11, success: true, is_valid: true, observed_at: '2026-12-03T10:00:00Z',
      remaining: 0, unit: 'USD', plan_name: 'Plan-B',
      billing: { effective_rate_multiplier: 0 }
    }
  };
  const pC = {
    id: 'id-c', source_type: 'openai-compatibility', source_ref: 'c', name: '星驰API-extra',
    base_url: 'https://xc.test/openai', site_origin: 'https://xc.test', key_hint: '****c',
    updated_at: '2026-12-03T07:00:00Z',
    latest: {
      id: 12, success: true, is_valid: true, observed_at: '2026-12-03T09:00:00Z',
      remaining: 9, unit: 'CNY', plan_name: 'Plan-C',
      billing: { effective_rate_multiplier: 1.5 }
    }
  };
  const sites = siteHelpers.buildSiteGroups([pA, pB, pC], 'zh-CN', '未命名站点');
  assert.equal(sites.length, 1);
  const summary = siteHelpers.siteBalanceSummary(sites[0]);
  assert.equal(summary.hasSnapshots, true);
  assert.equal(summary.snapshot.id, 11, 'must pick first valid numeric snapshot (B=0 USD), never sum or skip zero');
  assert.equal(summary.snapshot.remaining, 0);
  assert.equal(summary.observedAt, '2026-12-03T11:30:00Z', 'observedAt must pick latest observation even from failed attempt, not updated_at');

  // Edge cases: is_valid:false skipped, rule-based fallback, unlimited, only-failed, zero-snapshots
  const invalidSnap = { id: 'i1', source_type: 'claude-api-key', source_ref: '1', name: 'S1', base_url: 'https://s1.test/v1', site_origin: 'https://s1.test', latest: { id: 1, success: true, is_valid: false, remaining: 50, unit: 'USD', observed_at: '2026-12-03T09:00:00Z' } };
  const ruleSnap = { id: 'i2', source_type: 'codex-api-key', source_ref: '2', name: 'S2', base_url: 'https://s1.test/v2', site_origin: 'https://s1.test', latest: { id: 2, success: true, is_valid: true, observed_at: '2026-12-03T08:00:00Z' } };
  const ruleSite = siteHelpers.buildSiteGroups([invalidSnap, ruleSnap], 'zh-CN', '未命名站点')[0];
  assert.equal(siteHelpers.siteBalanceSummary(ruleSite).snapshot.id, 2, 'must skip is_valid:false and fall back to rule-based valid snapshot');

  const unlimSite = siteHelpers.buildSiteGroups([
    { id: 'u1', source_type: 'claude-api-key', source_ref: '1', name: 'Unlim', base_url: 'https://u.test/v1', site_origin: 'https://u.test', latest: { id: 3, success: true, unlimited: true, observed_at: '2026-12-03T08:00:00Z' } }
  ], 'zh-CN', '未命名站点')[0];
  assert.equal(siteHelpers.siteBalanceSummary(unlimSite).snapshot.unlimited, true);

  const failOnlySite = siteHelpers.buildSiteGroups([
    { id: 'f1', source_type: 'claude-api-key', source_ref: '1', name: 'Fail', base_url: 'https://f.test/v1', site_origin: 'https://f.test', latest: { id: 4, success: false, observed_at: '2026-12-03T08:00:00Z', error: 'err' } }
  ], 'zh-CN', '未命名站点')[0];
  assert.deepEqual(siteHelpers.siteBalanceSummary(failOnlySite), { snapshot: null, observedAt: '2026-12-03T08:00:00Z', hasSnapshots: true });

  const noSnapSite = siteHelpers.buildSiteGroups([
    { id: 'n1', source_type: 'claude-api-key', source_ref: '1', name: 'New', base_url: 'https://n.test/v1', site_origin: 'https://n.test', updated_at: '2026-12-03T12:00:00Z' }
  ], 'zh-CN', '未命名站点')[0];
  assert.deepEqual(siteHelpers.siteBalanceSummary(noSnapSite), { snapshot: null, observedAt: '', hasSnapshots: false });

  // 2. Search matches site name, child name, domain; never resets current child
  const pOther = { id: 'id-other', source_type: 'codex-api-key', source_ref: 'o', name: 'AlphaOnly', base_url: 'https://alpha.example/v1', site_origin: 'https://alpha.example', latest: null };
  const allSites = siteHelpers.buildSiteGroups([pA, pB, pC, pOther], 'zh-CN', '未命名站点');
  assert.deepEqual(siteHelpers.filterMonitorSites(allSites, '星驰API', 'zh-CN').map(s => s.key), ['origin:https://xc.test']);
  assert.deepEqual(siteHelpers.filterMonitorSites(allSites, '星驰API-gpt', 'zh-CN').map(s => s.key), ['origin:https://xc.test']);
  assert.deepEqual(siteHelpers.filterMonitorSites(allSites, 'xc.test', 'zh-CN').map(s => s.key), ['origin:https://xc.test']);
  assert.deepEqual(siteHelpers.filterMonitorSites(allSites, 'alpha.example', 'zh-CN').map(s => s.key), ['origin:https://alpha.example']);

  // 3. History request isolation & snapshot-change reload (no redundant fetch on same snapshot)
  let state = { providers: [pA, pB, pC, pOther], active_batch: null };
  let selectedProviderID = '';
  let detailMode = 'history';
  const historyFetches = [];
  const gateA = deferred();
  const gateB = deferred();
  const historyResults = [];

  const mon = siteHelpers.createSiteMonitorController({
    getState: () => state,
    getLanguage: () => 'zh-CN',
    fallbackName: () => '未命名站点',
    getSelectedProviderID: () => selectedProviderID,
    setSelectedProviderID: id => { selectedProviderID = id; },
    getDetailMode: () => detailMode,
    setDetailMode: m => { detailMode = m; },
    getSessionGen: () => 1,
    bumpStateVersion: () => 1,
    postRefresh: async () => ({}),
    loadHistory: async (provider, isCurrent) => {
      historyFetches.push(provider.id);
      if (provider.id === 'id-a') {
        await gateA.promise;
        if (isCurrent()) historyResults.push('A-stale');
      } else if (provider.id === 'id-b') {
        await gateB.promise;
        if (isCurrent()) historyResults.push('B-fresh');
      }
    },
    onResetHistory: () => {},
    onResetScroll: () => {},
    onRender: () => {
      // Simulates real renderMonitor() calling syncHistoryForCurrent() when in history mode
      if (detailMode === 'history') mon.syncHistoryForCurrent();
    },
    onToast: () => {},
    onSchedulePoll: () => {}
  });

  mon.ensureSelection();
  assert.equal(selectedProviderID, 'id-a');
  mon.syncHistoryForCurrent(); // starts history fetch for A
  mon.selectMonitorProvider('id-b'); // switches to B -> must start history fetch for B EXACTLY ONCE
  assert.deepEqual(historyFetches, ['id-a', 'id-b']);

  gateB.resolve();
  await flushMicrotasks();
  gateA.resolve(); // late A arrives after B -> must NOT overwrite B
  await flushMicrotasks();
  assert.deepEqual(historyResults, ['B-fresh']);

  // Polling with SAME snapshot id for B must NOT refetch history
  mon.syncHistoryForCurrent();
  assert.deepEqual(historyFetches, ['id-a', 'id-b']);

  // Polling with NEW snapshot id for B reloads history once
  pB.latest = { ...pB.latest, id: 99, remaining: 5 };
  mon.syncHistoryForCurrent();
  assert.deepEqual(historyFetches, ['id-a', 'id-b', 'id-b']);

  // Switching site in history mode must also fetch target channel history EXACTLY ONCE
  mon.selectMonitorSite('origin:https://alpha.example');
  assert.deepEqual(historyFetches, ['id-a', 'id-b', 'id-b', 'id-other']);
});

test('site-monitor: site selection and refresh', async () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  const pA = { id: 'id-a', source_type: 'claude-api-key', source_ref: 'a', name: '星驰API-Claude', base_url: 'https://xc.test/v1', site_origin: 'https://xc.test', latest: null };
  const pB = { id: 'id-b', source_type: 'codex-api-key', source_ref: 'b', name: '星驰API-gpt', base_url: 'https://xc.test/chat', site_origin: 'https://xc.test', latest: null };
  const pC = { id: 'id-c', source_type: 'codex-api-key', source_ref: 'c', name: 'OtherSite', base_url: 'https://other.test/v1', site_origin: 'https://other.test', latest: null };

  let state = { providers: [pA, pB, pC], active_batch: null };
  let selectedProviderID = '';
  let detailMode = 'current';
  let stateVersion = 0;
  let sessionGen = 1;
  let toasts = [];
  let postCalls = [];
  let postGate = null;
  let nextPostError = null;

  const mon = siteHelpers.createSiteMonitorController({
    getState: () => state,
    getLanguage: () => 'zh-CN',
    fallbackName: () => '未命名站点',
    getSelectedProviderID: () => selectedProviderID,
    setSelectedProviderID: id => { selectedProviderID = id; },
    getDetailMode: () => detailMode,
    setDetailMode: m => { detailMode = m; },
    getSessionGen: () => sessionGen,
    bumpStateVersion: () => ++stateVersion,
    postRefresh: async ids => {
      postCalls.push(ids);
      if (postGate) await postGate.promise;
      if (nextPostError) {
        const err = nextPostError;
        nextPostError = null;
        throw err;
      }
      return { id: 'batch-1', status: 'running', total: ids.length, completed: 0, succeeded: 0, failed: 0 };
    },
    loadHistory: async () => {},
    onResetHistory: () => {},
    onResetScroll: () => {},
    onRender: () => {},
    onToast: msg => toasts.push(msg),
    onSchedulePoll: () => {}
  });

  // Selection persistence across refresh, switch away & back, member removal, site removal, search miss
  mon.ensureSelection();
  assert.equal(mon.getSelectedSiteKey(), 'origin:https://xc.test');
  assert.equal(selectedProviderID, 'id-a');

  mon.selectMonitorProvider('id-b');
  assert.equal(selectedProviderID, 'id-b');

  // Switch away to OtherSite then back to xc -> restores id-b
  mon.selectMonitorSite('origin:https://other.test');
  assert.equal(selectedProviderID, 'id-c');
  mon.selectMonitorSite('origin:https://xc.test');
  assert.equal(selectedProviderID, 'id-b');

  // Refresh site sends ONE POST with ONLY this site's IDs, blocks double click, bumps stateVersion before & after
  postGate = deferred();
  const verBefore = stateVersion;
  const r1 = mon.refreshSite('origin:https://xc.test');
  const r2 = mon.refreshSite('origin:https://xc.test'); // double click ignored while submitting
  assert.equal(postCalls.length, 1);
  assert.deepEqual(postCalls[0], ['id-a', 'id-b']);
  assert.ok(stateVersion > verBefore, 'must bump state version on refresh start to block stale poll');
  assert.equal(mon.isRefreshing(), true);
  const verMid = stateVersion;
  postGate.resolve();
  await Promise.all([r1, r2]);
  assert.ok(stateVersion > verMid, 'must bump state version on batch acceptance');
  assert.equal(state.active_batch.id, 'batch-1');
  assert.equal(toasts.length, 1);

  // While active_batch is running, refreshSite is blocked
  await mon.refreshSite('origin:https://other.test');
  assert.equal(postCalls.length, 1);

  // Clear active_batch; 409 unlocks & does NOT show refresh-started toast
  state.active_batch = null;
  postGate = null;
  const err409 = new Error('Conflict');
  err409.status = 409;
  nextPostError = err409;
  await assert.rejects(() => mon.refreshSite('origin:https://other.test'), err => err.status === 409);
  assert.equal(mon.isRefreshing(), false, '409 must unlock refreshing flag');
  assert.equal(toasts.length, 1, '409 must not show refresh-started toast');

  // Missing/removed site does NOT send empty array (no accidental refresh-all)
  const callsBeforeMissing = postCalls.length;
  await mon.refreshSite('origin:https://gone.test');
  assert.equal(postCalls.length, callsBeforeMissing);

  // Search miss does not alter selectedSiteKey or selectedProviderID
  assert.equal(siteHelpers.filterMonitorSites(mon.getSites(), 'no-such-site', 'zh-CN').length, 0);
  assert.equal(mon.getSelectedSiteKey(), 'origin:https://xc.test');
  assert.equal(selectedProviderID, 'id-b');

  // Remove B from xc -> falls back to A; remove whole xc site -> falls back to first site (OtherSite / id-c)
  state.providers = [pA, pC];
  mon.ensureSelection();
  assert.equal(mon.getSelectedSiteKey(), 'origin:https://xc.test');
  assert.equal(selectedProviderID, 'id-a');

  state.providers = [pC];
  mon.ensureSelection();
  assert.equal(mon.getSelectedSiteKey(), 'origin:https://other.test');
  assert.equal(selectedProviderID, 'id-c');

  // Stale POST /refresh rejecting with 401 after logout/re-login must be swallowed and NOT clobber new session
  const staleRefreshGate = deferred();
  postGate = staleRefreshGate;
  const staleRefresh = mon.refreshSite('origin:https://other.test');
  sessionGen++;
  mon.resetSession();
  state.active_batch = { id: 'new-session-batch', status: 'running' };
  const err401 = new Error('Unauthorized');
  err401.status = 401;
  staleRefreshGate.reject(err401);
  await assert.doesNotReject(() => staleRefresh, 'stale refreshSite 401 rejection must not bubble to runAction/handleActionError');
  assert.equal(state.active_batch.id, 'new-session-batch');
});

test('site-cleanup: grouped selection and original payloads', () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  assert.equal(typeof siteHelpers.createSiteCleanupController, 'function', 'createSiteCleanupController must be exported');

  const pA = { id: 'id-a', source_type: 'claude-api-key', source_ref: 'a', name: '星驰API-Claude', base_url: 'https://xc.test/v1', site_origin: 'https://xc.test' };
  const pB = { id: 'id-b', source_type: 'codex-api-key', source_ref: 'b', name: '星驰API-gpt', base_url: 'https://xc.test/chat', site_origin: 'https://xc.test' };
  const pC = { id: 'id-c', source_type: 'codex-api-key', source_ref: 'c', name: 'OtherSite', base_url: 'https://other.test/v1', site_origin: 'https://other.test' };

  const escapeHTML = value => String(value ?? '').replace(/[&<>'"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', "'": '&#39;', '"': '&quot;' }[c]));
  const t = (key, vars = {}) => {
    const dict = {
      'site.unnamed': '未命名站点',
      'cleanup.noProviders': '暂无已监控的供应商',
      'cleanup.allProviders': '全部供应商',
      'config.channelCount': '{count} 条渠道'
    };
    let text = dict[key] ?? key;
    for (const [k, v] of Object.entries(vars)) text = text.replaceAll(`{${k}}`, String(v));
    return text;
  };

  // 1. Auto loaded with cleanup_provider_ids: [] stays allSelected=true; manual starts empty
  const ctrl = siteHelpers.createSiteCleanupController({ t, escapeHTML, getLanguage: () => 'zh-CN' });
  const manual = ctrl.createZoneState([pA, pB, pC], new Set(), false);
  const auto = ctrl.createZoneState([pA, pB, pC], new Set(), true);

  // Verify HTML renders site checkboxes without value=siteKey and real channel checkboxes with provider.id
  const manualHTML = ctrl.renderOptionsHTML([pA, pB, pC], 'cleanup-manual-provider', manual.selectedIDs, manual.allSelected);
  assert.ok(manualHTML.includes('cleanup-manual-provider-site'));
  assert.ok(manualHTML.includes('星驰API'));
  assert.ok(manualHTML.includes('value="id-a"'));
  assert.ok(!manualHTML.includes('value="origin:'));

  // Manual: select xc site -> selects id-a & id-b; unselect id-b -> site becomes indeterminate; payload has ONLY id-a; auto unaffected
  ctrl.toggleSite(manual, [pA, pB, pC], 'origin:https://xc.test', true);
  assert.deepEqual(ctrl.selectedProviderIDs(manual, [pA, pB, pC]), ['id-a', 'id-b']);
  assert.deepEqual(ctrl.siteCheckboxState(manual, [pA, pB, pC], 'origin:https://xc.test'), { checked: true, indeterminate: false });

  ctrl.toggleProvider(manual, [pA, pB, pC], 'id-b', false);
  assert.deepEqual(ctrl.siteCheckboxState(manual, [pA, pB, pC], 'origin:https://xc.test'), { checked: false, indeterminate: true });
  assert.deepEqual(ctrl.selectedProviderIDs(manual, [pA, pB, pC]), ['id-a']);
  assert.equal(auto.allSelected, true, 'manual changes must never affect auto zone');

  // Manual: select all -> submits all real IDs [id-a, id-b, id-c]
  ctrl.toggleAll(manual, [pA, pB, pC], true);
  assert.deepEqual(ctrl.selectedProviderIDs(manual, [pA, pB, pC]).sort(), ['id-a', 'id-b', 'id-c']);

  // Manual: clear all -> empty selection (blocks POST)
  ctrl.toggleAll(manual, [pA, pB, pC], false);
  assert.deepEqual(ctrl.selectedProviderIDs(manual, [pA, pB, pC]), []);

  // Auto: allSelected=true submits [] sentinel; partial submits explicit real IDs; re-checking all submits []
  assert.deepEqual(ctrl.autoCleanupProviderIDs(auto, [pA, pB, pC]), []);
  ctrl.toggleProvider(auto, [pA, pB, pC], 'id-c', false);
  assert.equal(auto.allSelected, false);
  assert.deepEqual(ctrl.autoCleanupProviderIDs(auto, [pA, pB, pC]).sort(), ['id-a', 'id-b']);
  ctrl.toggleProvider(auto, [pA, pB, pC], 'id-c', true);
  assert.equal(auto.allSelected, true);
  assert.deepEqual(ctrl.autoCleanupProviderIDs(auto, [pA, pB, pC]), []);

  // Auto initialized with explicit list covering all current providers must NOT auto-convert to [] on initial render
  const autoExplicitAll = ctrl.createZoneState([pA, pB, pC], new Set(['id-a', 'id-b', 'id-c']), false);
  assert.equal(autoExplicitAll.allSelected, false);
  assert.deepEqual(ctrl.autoCleanupProviderIDs(autoExplicitAll, [pA, pB, pC]).sort(), ['id-a', 'id-b', 'id-c']);
});

test('site-cleanup: names and membership preserve drafts', () => {
  const siteHelpers = loadSiteGroupingHelpersFromHTML();
  const escapeHTML = value => String(value ?? '').replace(/[&<>'"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', "'": '&#39;', '"': '&quot;' }[c]));
  const t = (key, vars = {}) => {
    const dict = { 'site.unnamed': '未命名站点', 'cleanup.noProviders': '空', 'cleanup.allProviders': '全部', 'config.channelCount': '{count} 条渠道' };
    let text = dict[key] ?? key;
    for (const [k, v] of Object.entries(vars)) text = text.replaceAll(`{${k}}`, String(v));
    return text;
  };
  const ctrl = siteHelpers.createSiteCleanupController({ t, escapeHTML, getLanguage: () => 'zh-CN' });

  const pA = { id: 'id-a', source_type: 'claude-api-key', source_ref: 'a', name: 'Old-Claude', base_url: 'https://xc.test/v1', site_origin: 'https://xc.test' };
  const pB = { id: 'id-b', source_type: 'codex-api-key', source_ref: 'b', name: 'Old-gpt', base_url: 'https://xc.test/chat', site_origin: 'https://xc.test' };
  const pC = { id: 'id-c', source_type: 'codex-api-key', source_ref: 'c', name: 'Other', base_url: 'https://other.test/v1', site_origin: 'https://other.test' };

  const sig1 = ctrl.membershipSignature([pA, pB, pC]);
  // Renaming channels keeps signature identical (only labels update; drafts untouched)
  const pARenamed = { ...pA, name: '星驰API-Claude' };
  const pBRenamed = { ...pB, name: '星驰API-gpt' };
  assert.equal(ctrl.membershipSignature([pARenamed, pBRenamed, pC]), sig1);

  const labels = ctrl.siteAndProviderLabels([pARenamed, pBRenamed, pC]);
  assert.equal(labels.siteNameByKey.get('origin:https://xc.test'), '星驰API');
  assert.equal(labels.providerNameByID.get('id-a'), '星驰API-Claude');

  // Removing pB changes signature; reconciling zones intersects selected IDs and preserves still-valid ones without cross-zone bleed
  const manual = ctrl.createZoneState([pARenamed, pBRenamed, pC], new Set(['id-a', 'id-b']), false);
  const autoAll = ctrl.createZoneState([pARenamed, pBRenamed, pC], new Set(), true);
  const autoPartial = ctrl.createZoneState([pARenamed, pBRenamed, pC], new Set(['id-b', 'id-c']), false);

  const nextProviders = [pARenamed, pC];
  assert.notEqual(ctrl.membershipSignature(nextProviders), sig1);

  const nextManual = ctrl.reconcileZoneState(manual, nextProviders);
  assert.deepEqual(ctrl.selectedProviderIDs(nextManual, nextProviders), ['id-a'], 'must drop removed id-b and keep id-a');

  const nextAutoAll = ctrl.reconcileZoneState(autoAll, nextProviders);
  assert.equal(nextAutoAll.allSelected, true, 'all-selected zone stays allSelected across membership change');
  assert.deepEqual(ctrl.autoCleanupProviderIDs(nextAutoAll, nextProviders), []);

  const nextAutoPartial = ctrl.reconcileZoneState(autoPartial, nextProviders);
  assert.equal(nextAutoPartial.allSelected, false);
  assert.deepEqual(ctrl.autoCleanupProviderIDs(nextAutoPartial, nextProviders), ['id-c'], 'must drop removed id-b and keep id-c');
});
