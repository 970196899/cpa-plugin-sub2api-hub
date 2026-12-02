import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const indexHTMLPath = path.join(__dirname, 'index.html');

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
