'use strict';

const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const { SourceMap } = require('node:module');
const { fileURLToPath } = require('node:url');

const manifestKey = 'AUTOPILOT_MANAGED_INTENT_MANIFEST';
const manifestPath = process.env[manifestKey];
delete process.env[manifestKey];
const symbol = Symbol.for('autopilot.managed-intent.observer');
const slots = ['target', 'action', 'enqueued', 'transmitted', 'incoming-result', 'queue',
  'request', 'predicate', 'resolved', 'disconnect', 'cleanup'];
const constants = fs.constants;
const nofollow = constants.O_NOFOLLOW;
const digest = (bytes) => crypto.createHash('sha256').update(bytes).digest('hex');
const safeCounter = (value) => Number.isSafeInteger(value) && value >= 0;
function statusCode(value) {
  switch (value) {
    case 'applied': return 1;
    case 'refused': return 2;
    case 'resync': return 3;
    case 'unsupported': return 4;
    default: return null;
  }
}
function stateCode(value) {
  switch (value) {
    case 'standalone': return 0;
    case 'opening': return 1;
    case 'ready': return 2;
    case 'recovering': return 3;
    case 'refused': return 4;
    default: return null;
  }
}
function refusalCode(value) {
  switch (value) {
    case 'notReady': return 1;
    case 'wrongPlace': return 2;
    case 'outOfReach': return 3;
    case 'busy': return 4;
    case 'full': return 5;
    case 'notOwned': return 6;
    case 'occupied': return 7;
    case 'blocked': return 8;
    case 'expired': return 9;
    case 'stale': return 10;
    default: return null;
  }
}
let manifest;
let captureDirectory;
let descriptor;
let session;
let inspector;
let failed = false;
let clock = 0;
let ordinal = 0;
const references = new WeakMap();
const aliases = new WeakMap();
const targets = new WeakSet();
const records = new Map();
const bindings = new Set();
const bindingEvidence = new Map();
const boundScripts = new Set();
const health = {
  complete: false,
  target_observed: false,
  binding_count: 0,
  unavailable_locals: false,
  mapping_failure: false,
  output_overflow: false,
  unexpected_pauses: 0,
  inspector_port_open: false,
  errors: [],
};

function localFile(filename, maxBytes, requirePrivate = false) {
  const fd = fs.openSync(filename, constants.O_RDONLY | constants.O_NONBLOCK | nofollow);
  try {
    const stat = fs.fstatSync(fd);
    if (!stat.isFile() || stat.size > maxBytes || (requirePrivate &&
      ((stat.mode & 0o777) !== 0o600 || stat.uid !== process.getuid() || stat.nlink !== 1))) throw new Error();
    const buffer = Buffer.alloc(maxBytes + 1);
    let length = 0;
    while (length <= maxBytes) {
      const count = fs.readSync(fd, buffer, length, buffer.length - length, null);
      if (count === 0) return buffer.subarray(0, length);
      length += count;
    }
    throw new Error();
  } finally { fs.closeSync(fd); }
}

function canonical(filename) {
  if (!path.isAbsolute(filename) || path.normalize(filename) !== filename) return false;
  let current = path.parse(filename).root;
  for (const part of filename.slice(current.length).split(path.sep)) {
    if (!part) continue;
    current = path.join(current, part);
    if (fs.lstatSync(current).isSymbolicLink()) return false;
  }
  return fs.realpathSync(filename) === filename;
}

function fail(code) {
  failed = true;
  health.complete = false;
  if (!health.errors.includes(code) && health.errors.length < 16) health.errors.push(code);
}

function incompleteMarker() {
  if (!captureDirectory) return;
  try {
    const fd = fs.openSync(path.join(captureDirectory, 'incomplete'),
      constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | nofollow, 0o600);
    fs.writeSync(fd, 'incomplete\n');
    fs.closeSync(fd);
  } catch {}
}

function claim() {
  if (descriptor !== undefined) return true;
  for (let slot = 0; slot < 16; slot++) {
    try {
      descriptor = fs.openSync(path.join(captureDirectory, `worker-${slot}.json`),
        constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | nofollow, 0o600);
      return true;
    } catch (error) {
      if (error?.code !== 'EEXIST') {
        fail('capture_open_failed');
        incompleteMarker();
        return false;
      }
    }
  }
  fail('capture_worker_limit');
  incompleteMarker();
  return false;
}

function save() {
  if (!manifest || !claim()) return;
  health.binding_count = bindings.size;
  health.inspector_port_open ||= inspector?.url() !== undefined;
  if (health.inspector_port_open) fail('inspector_port_open');
  health.complete = !failed && bindings.size === slots.length && health.target_observed &&
    ![...records.values()].some((record) => record.overflow) &&
    [...records.values()].some((record) => record.target && record.frozen &&
      record.action_observed && record.request_observed && record.latest_predicate !== null);
  let body = JSON.stringify({
    version: 1,
    preset_sha256: manifest.preset_sha256,
    authorization_sha256: manifest.authorization_sha256,
    head: manifest.head,
    source_hashes: manifest.sources.map((source) => source.sha256),
    bindings: [...bindingEvidence.values()],
    health,
    sockets: [...records.values()],
  });
  if (Buffer.byteLength(body) > 56 * 1024) {
    health.output_overflow = true;
    fail('capture_byte_limit');
    for (const record of records.values()) record.events = [];
    body = JSON.stringify({
      version: 1,
      preset_sha256: manifest.preset_sha256,
      health,
      sockets: [...records.values()],
    });
  }
  if (Buffer.byteLength(body) > 56 * 1024) {
    incompleteMarker();
    return;
  }
  fs.ftruncateSync(descriptor, 0);
  fs.writeSync(descriptor, body, 0, 'utf8');
  fs.fsyncSync(descriptor);
}

function socketRecord(reference) {
  if (reference === null || (typeof reference !== 'object' && typeof reference !== 'function')) return undefined;
  let record = references.get(reference);
  if (!record) {
    if (records.size >= 16) {
      fail('socket_limit');
      save();
      return undefined;
    }
    record = { socket: ++ordinal, target: targets.has(reference), pending: false, event_count: 0,
      transmitted_total: 0, transmitted_intents: 0,
      poll_count: 0, overflow: false, events: [], latest_predicate: null };
    references.set(reference, record);
    records.set(record.socket, record);
  }
  return record;
}

const fields = {
  action: ['owner_present', 'generation', 'owner_sequence', 'applied_request', 'entry',
    'queue_length', 'current_request', 'current_generation', 'current_entry', 'next_request',
    'waiting_results', 'rate_window', 'socket_state', 'authority_state'],
  enqueued: ['request', 'generation', 'entry', 'queue_length', 'current_request', 'current_generation',
    'current_entry', 'next_request', 'socket_state'],
  transmitted: ['sent_request', 'sent_generation', 'current_request', 'rate_window', 'socket_state', 'intent_bytes_matched'],
  'incoming-result': ['result_present', 'generation', 'request', 'status', 'refusal', 'owner_sequence',
    'current_request', 'owner_generation', 'applied_request'],
  queue: ['queue_length', 'current_request', 'current_generation', 'current_entry', 'next_request', 'waiting_results', 'owner_generation',
    'owner_sequence', 'applied_request', 'socket_state'],
  request: ['request'],
  predicate: ['request', 'owner_present', 'owner_generation', 'owner_sequence', 'applied_request',
    'result_present', 'result_generation', 'result_request', 'result_status', 'result_refusal', 'result_owner_sequence'],
  resolved: ['request'],
  disconnect: ['queue_length', 'current_request', 'next_request', 'owner_generation',
    'owner_sequence', 'applied_request', 'socket_state'],
};

function observe(kind, reference, alias, ...values) {
  try {
    if (failed) return;
    if (kind === 'target') {
      if (!reference || typeof reference !== 'object') {
        fail('target_session_unavailable');
      } else if (bindings.size !== slots.length) {
        health.mapping_failure = true;
        fail('bindings_not_ready_before_action');
      } else targets.add(reference);
      save();
      return;
    }
    if (kind === 'cleanup') {
      const record = alias && typeof alias === 'object' ? aliases.get(alias) : undefined;
      if (!record) {
        fail('target_socket_unavailable');
      } else if (targets.has(alias)) {
        record.target = true;
        record.frozen = true;
        record.unresolved_at_cleanup = record.pending;
        health.target_observed = true;
      }
      save();
      return;
    }
    const record = socketRecord(reference);
    if (!record) {
      if (kind === 'request' || kind === 'predicate' || kind === 'resolved') fail('socket_reference_unavailable');
      return;
    }
    if (alias && typeof alias === 'object') {
      aliases.set(alias, record);
      if (targets.has(alias)) {
        record.target = true;
        if (record.events.some((event) => event.event === 'action' && !event.bindings_ready)) {
          health.mapping_failure = true;
          fail('bindings_not_ready_before_action');
        }
      }
    }
    if (record.frozen) return;
    const names = fields[kind];
    if (!names || values.length !== names.length ||
      values.some((value) => value !== null && typeof value !== 'boolean' && !safeCounter(value))) {
      fail('scalar_schema_invalid');
      save();
      return;
    }
    if (record.target && bindings.size !== slots.length) {
      health.mapping_failure = true;
      fail('bindings_not_ready_before_action');
      save();
      return;
    }
    const event = { event: kind, order: ++clock, bindings_ready: bindings.size === slots.length,
      elapsed_ms: Math.max(0, Math.floor(performance.now() - started)) };
    for (let index = 0; index < names.length; index++) event[names[index]] = values[index];
    record.event_count++;
    if (record.events.length < 128) record.events.push(event);
    else record.overflow = true;
    if (kind === 'request') {
      record.request_observed = true;
      record.pending = true;
      record.actual_request = values[0];
    }
    if (kind === 'action') record.action_observed = true;
    if (kind === 'resolved') record.pending = false;
    if (kind === 'transmitted') {
      record.transmitted_total++;
      if (values[5] === true) record.transmitted_intents++;
    }
    if (kind === 'predicate') {
      record.poll_count++;
      record.latest_predicate = event;
    }
  } catch {
    fail('recorder_failed');
    incompleteMarker();
  }
}

function unavailable() {
  health.unavailable_locals = true;
  fail('local_unavailable');
  try { save(); } catch { incompleteMarker(); }
}

const key = 'Symbol.for("autopilot.managed-intent.observer")';
const optional = (expression) => `(${expression} ?? null)`;
const projections = {
  target: { reference: 'browser.session', alias: 'null', values: [] },
  action: { reference: 'socket', alias: 'null', values: ['view !== undefined', optional('view?.generation'),
    optional('view?.sequence'), optional('view?.appliedRequest'), optional('view?.entry'), 'queue.length',
    optional('current?.request'), optional('current?.generation'), optional('current?.entry'),
    'nextRequest', 'waitingResults.length', 'sentTimes.length',
    optional('socket?.readyState'), `globalThis[${key}].stateCode(state.kind)`] },
  enqueued: { reference: 'socket', alias: 'null', values: ['header.request', 'header.generation', 'header.entry',
    'queue.length', optional('current?.request'), optional('current?.generation'), optional('current?.entry'),
    'nextRequest', optional('socket?.readyState')] },
  transmitted: { reference: 'socket', alias: 'null', values: [
    '(bytes === queue[0]?.bytes ? queue[0].request : bytes === current?.bytes ? current.request : null)',
    '(bytes === queue[0]?.bytes ? queue[0].generation : bytes === current?.bytes ? current.generation : null)',
    optional('current?.request'), 'sentTimes.length', optional('socket?.readyState'),
    '(bytes !== undefined && (bytes === queue[0]?.bytes || bytes === current?.bytes))'] },
  'incoming-result': { reference: 'socket', alias: 'null', values: ['value !== undefined',
    optional('value?.generation'), optional('value?.request'), `globalThis[${key}].statusCode(value?.status)`,
    `globalThis[${key}].refusalCode(value?.refusal)`, optional('value?.ownerSequence'),
    optional('current?.request'), optional('view?.generation'), optional('view?.appliedRequest')] },
  queue: { reference: 'socket', alias: 'null', values: ['queue.length', optional('current?.request'),
    optional('current?.generation'), optional('current?.entry'), 'nextRequest', 'waitingResults.length',
    optional('view?.generation'), optional('view?.sequence'),
    optional('view?.appliedRequest'), optional('socket?.readyState')] },
  request: { reference: 'sockets[sockets.length - 1]', alias: 'session', values: ['request'] },
  predicate: { reference: 'sockets[sockets.length - 1]', alias: 'session', values: ['request',
    'current !== undefined', optional('current?.generation'), optional('current?.sequence'),
    optional('current?.appliedRequest'), 'result !== undefined', optional('result?.generation'),
    optional('result?.request'), optional('result?.status'), optional('result?.refusal'), optional('result?.ownerSequence')] },
  resolved: { reference: 'sockets[sockets.length - 1]', alias: 'session', values: ['request'] },
  disconnect: { reference: 'socket', alias: 'null', values: ['queue.length', optional('current?.request'),
    'nextRequest', optional('view?.generation'), optional('view?.sequence'), optional('view?.appliedRequest'),
    optional('socket?.readyState')] },
  cleanup: { reference: 'null', alias: 'browser.session', values: [] },
};
const started = performance.now();

function condition(kind) {
  const projection = projections[kind];
  const args = [JSON.stringify(kind), projection.reference, projection.alias, ...projection.values].join(',');
  return `(() => { try { if (globalThis[${key}].active()) globalThis[${key}].observe(${args}); } catch { try { globalThis[${key}].unavailable(); } catch {} } return false; })()`;
}

function sourceMapFor(filename, source) {
  const module = globalThis.__vitest_worker__?.evaluatedModules?.getModuleById(filename);
  const raw = module?.meta?.sourceMap;
  const code = module?.meta?.code;
  if (typeof raw !== 'string' || typeof code !== 'string' || code.length === 0 ||
    !source.endsWith(`${code}\n}}`)) throw new Error();
  const wrapper = source.slice(0, source.length - code.length - 3);
  if (!/^'use strict';async \((?:[A-Za-z_$][\w$]*(?:,[A-Za-z_$][\w$]*)*)?\)=>\{\{$/.test(wrapper)) throw new Error();
  if (Buffer.byteLength(raw) > 2 * 1024 * 1024) throw new Error();
  const payload = JSON.parse(raw);
  if (payload.version !== 3 || !Array.isArray(payload.sources) || !Array.isArray(payload.sourcesContent)) throw new Error();
  return { map: new SourceMap(payload), payload };
}

function bind(params, filename, approved) {
  session.post('Debugger.getScriptSource', { scriptId: params.scriptId }, (error, response) => {
    try {
      if (error || !response || Buffer.byteLength(response.scriptSource) > 4 * 1024 * 1024) throw new Error();
      const generated = response.scriptSource;
      const { map, payload } = sourceMapFor(filename, generated);
      const sourceIndices = payload.sources.map((name, index) => {
        if (typeof name !== 'string') return -1;
        let resolved;
        try { resolved = name.startsWith('file:') ? fileURLToPath(name) : path.resolve(path.dirname(filename), payload.sourceRoot || '', name); }
        catch { return -1; }
        return resolved === filename && typeof payload.sourcesContent[index] === 'string'
          && digest(Buffer.from(payload.sourcesContent[index])) === approved.sha256 ? index : -1;
      }).filter((index) => index !== -1);
      if (sourceIndices.length !== 1) throw new Error();
      const sourceName = payload.sources[sourceIndices[0]];
      session.post('Debugger.getPossibleBreakpoints', {
        start: { scriptId: params.scriptId, lineNumber: params.startLine, columnNumber: Math.max(0, params.startColumn) },
        end: { scriptId: params.scriptId, lineNumber: params.endLine, columnNumber: params.endColumn },
      }, (locationError, result) => {
        try {
          if (locationError || !result || result.locations.length > 100000) throw new Error();
          for (const site of manifest.sites.filter((item) => item.source === approved.path)) {
            const candidates = result.locations.filter((location) => {
              const entry = map.findEntry(location.lineNumber, location.columnNumber);
              if (typeof entry.originalSource !== 'string') return false;
              const original = entry.originalSource.startsWith('file:') ? fileURLToPath(entry.originalSource)
                : path.resolve(path.dirname(filename), payload.sourceRoot || '', entry.originalSource);
              return (entry.originalSource === sourceName || original === filename) &&
                entry.originalLine === site.line && entry.originalColumn === site.column;
            });
            if (candidates.length !== 1) throw new Error();
            const location = candidates[0];
            session.post('Debugger.setBreakpoint', { location, condition: condition(site.kind) }, (bindingError, binding) => {
              if (bindingError || !binding || binding.actualLocation.lineNumber !== location.lineNumber
                || binding.actualLocation.columnNumber !== location.columnNumber) {
                health.mapping_failure = true;
                fail('mapping_unavailable_or_ambiguous');
              } else {
                bindings.add(site.kind);
                bindingEvidence.set(site.kind, { site: site.kind, source_sha256: approved.sha256,
                  generated_sha256: digest(Buffer.from(generated)), map_sha256: digest(Buffer.from(JSON.stringify(payload))),
                  original_line: site.line, original_column: site.column,
                  generated_line: location.lineNumber, generated_column: location.columnNumber });
              }
              try { save(); } catch { incompleteMarker(); }
            });
          }
        } catch {
          health.mapping_failure = true;
          fail('mapping_unavailable_or_ambiguous');
          try { save(); } catch { incompleteMarker(); }
        }
      });
    } catch {
      health.mapping_failure = true;
      fail('source_map_unavailable_or_unverified');
      try { save(); } catch { incompleteMarker(); }
    }
  });
}

try {
  if (!manifestPath || !canonical(manifestPath)) throw new Error();
  manifest = JSON.parse(localFile(manifestPath, 65536, true));
  if (manifest.version !== 1 || manifest.preset !== 'managed-intent-v1' ||
    manifest.capture !== path.join(path.dirname(manifestPath), 'capture') ||
    !canonical(manifest.capture) || !canonical(manifest.checkout) ||
    !Number.isFinite(Date.parse(manifest.expires_at)) || Date.now() >= Date.parse(manifest.expires_at) ||
    digest(localFile(__filename, 32768, true)) !== manifest.preset_sha256 ||
    !Array.isArray(manifest.sources) || !Array.isArray(manifest.sites) ||
    manifest.sources.length > 3 || manifest.sites.length !== slots.length ||
    new Set(manifest.sites.map((site) => site.kind)).size !== slots.length ||
    manifest.sites.some((site) => !slots.includes(site.kind))) throw new Error();
  const captureStat = fs.statSync(manifest.capture);
  if (!captureStat.isDirectory() || (captureStat.mode & 0o777) !== 0o700 || captureStat.uid !== process.getuid()) throw new Error();
  for (const source of manifest.sources) {
    const filename = path.resolve(manifest.checkout, source.path);
    if (!filename.startsWith(`${manifest.checkout}${path.sep}`) || !canonical(filename)
      || digest(localFile(filename, 1024 * 1024)) !== source.sha256) throw new Error();
  }
  captureDirectory = manifest.capture;
  inspector = require('node:inspector');
  if (inspector.url() !== undefined) throw new Error();
  Object.defineProperty(globalThis, symbol, { value: Object.freeze({ active: () => !failed,
    observe, unavailable, statusCode, stateCode, refusalCode }),
    enumerable: false, writable: false, configurable: false });
  session = new inspector.Session();
  session.connect();
  session.on('Debugger.paused', () => {
    health.unexpected_pauses++;
    fail('unexpected_pause');
    session.post('Debugger.resume', {}, (error) => {
      if (error) fail('resume_failed');
    });
    try { save(); } catch { incompleteMarker(); }
  });
  session.on('Debugger.scriptParsed', ({ params }) => {
    try {
      const filename = params.url.startsWith('file:') ? fileURLToPath(params.url) : params.url;
      const approved = manifest.sources.find((source) => path.join(manifest.checkout, source.path) === filename);
      if (!approved || boundScripts.has(params.scriptId)) return;
      boundScripts.add(params.scriptId);
      if (!canonical(filename) || digest(localFile(filename, 1024 * 1024)) !== approved.sha256) {
        fail('source_hash_mismatch');
        save();
        return;
      }
      bind(params, filename, approved);
    } catch {
      fail('source_binding_failed');
      try { save(); } catch { incompleteMarker(); }
    }
  });
  session.post('Debugger.enable', {}, (error) => {
    if (error) {
      fail('debugger_unavailable');
      incompleteMarker();
    }
  });
  session.post('Debugger.setPauseOnExceptions', { state: 'none' }, (error) => {
    if (error) {
      fail('nonpausing_debugger_unavailable');
      incompleteMarker();
    }
  });
  process.on('exit', () => {
    try { save(); } catch { incompleteMarker(); }
  });
} catch {
  fail('observer_bootstrap_refused');
  incompleteMarker();
}
