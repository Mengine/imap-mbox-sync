'use strict';
const $ = id => document.getElementById(id);
const el = (tag, props = {}, ...kids) => {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === 'class') e.className = v; else if (k === 'text') e.textContent = v; else e[k] = v;
  }
  for (const k of kids) if (k != null) e.append(k);
  return e;
};

async function api(path, body) {
  const opt = body === undefined ? {} : {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)};
  let res;
  try { res = await fetch(path, opt); } catch (e) { throw new Error('The app is not responding.'); }
  let data = null;
  try { data = await res.json(); } catch (e) { /* not json */ }
  if (!res.ok) throw new Error(data && data.error ? data.error : 'Request failed (' + res.status + ')');
  return data;
}

// ---------- formatting ----------
const nf = new Intl.NumberFormat();
function bytes(n) {
  if (!isFinite(n) || n < 0) return '–';
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i === 0 ? n : n.toFixed(n < 10 ? 2 : 1)) + ' ' + u[i];
}
function dur(sec) {
  if (!isFinite(sec) || sec < 0) return '–';
  sec = Math.round(sec);
  const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  if (d) return d + 'd ' + h + 'h';
  if (h) return h + 'h ' + String(m).padStart(2, '0') + 'm';
  if (m) return m + 'm ' + String(s).padStart(2, '0') + 's';
  return s + 's';
}
function clock(ms) { return new Date(ms).toLocaleTimeString([], {hour12: false}); }
function day(ms) { return new Date(ms).toLocaleDateString(); }
function setStatus(id, text, cls) { const e = $(id); e.textContent = text || ''; e.className = 'status' + (cls ? ' ' + cls : '') + (e.classList.contains('grow') ? ' grow' : ''); }

// ---------- state ----------
let conn = null;        // {folders, proton}
let plan = null;        // last /api/plan answer
let state = {state: 'idle', kind: ''};
let overrides = {};     // label -> target
let destDirty = false;
let planTimer = null;
let quitting = false;

const PRESETS = {
  proton: {host: '127.0.0.1', port: 1143, security: 'starttls', insecure: true,
    hint: 'Proton Mail Bridge must be running. Use the username and the bridge password shown in Bridge under “Mailbox details” – not your Proton account password. If you changed the port or the connection mode in Bridge, adjust them here.'},
  gmail: {host: 'imap.gmail.com', port: 993, security: 'tls', insecure: false, hint: 'Gmail needs an app password (Google account → Security → 2-Step Verification → App passwords).'},
  outlook: {host: 'outlook.office365.com', port: 993, security: 'tls', insecure: false, hint: 'Microsoft accounts usually need an app password; accounts that only allow OAuth sign-in are not supported.'},
  icloud: {host: 'imap.mail.me.com', port: 993, security: 'tls', insecure: false, hint: 'iCloud needs an app-specific password (appleid.apple.com).'},
  fastmail: {host: 'imap.fastmail.com', port: 993, security: 'tls', insecure: false, hint: 'Fastmail needs an app password with IMAP access.'},
  tls: {port: 993, security: 'tls', insecure: false, hint: ''},
  starttls: {port: 143, security: 'starttls', insecure: false, hint: ''},
};

function active() { return ['running', 'paused', 'stopping'].includes(state.state); }
function importActive() { return state.kind === 'import' && active(); }

// ---------- connection ----------
$('preset').addEventListener('change', () => {
  const p = PRESETS[$('preset').value];
  if (!p) { $('conn-hint').textContent = ''; return; }
  if (p.host) $('host').value = p.host;
  $('port').value = p.port; $('security').value = p.security; $('insecure').checked = p.insecure;
  $('conn-hint').textContent = p.hint;
});
$('security').addEventListener('change', () => {
  const s = $('security').value, port = $('port').value;
  if (s === 'tls' && port === '143') $('port').value = 993;
  if (s === 'starttls' && port === '993') $('port').value = 143;
});

function connConfig() {
  return {host: $('host').value.trim(), port: parseInt($('port').value, 10) || 0, security: $('security').value,
    username: $('username').value.trim(), password: $('password').value, insecureTLS: $('insecure').checked};
}

function setConnected(c) {
  conn = c;
  const badge = $('conn-badge');
  badge.classList.toggle('hidden', !c);
  if (c) { badge.textContent = c.proton ? 'connected · Proton Bridge' : 'connected'; badge.className = 'pill ok'; }
  $('disconnect').classList.toggle('hidden', !c);
  $('connect').textContent = c ? 'Reconnect' : 'Connect';
  const dl = $('folder-list');
  dl.replaceChildren();
  if (c) for (const f of c.folders) if (!f.noSelect) dl.append(el('option', {value: f.name}));
  $('prefix-wrap').classList.toggle('hidden', !!(c && c.proton));
  $('proton-prefix-wrap').classList.toggle('hidden', !(c && c.proton));
  $('multi-wrap').classList.toggle('hidden', !!(c && c.proton));
  refreshPlanSoon(0);
  updateControls();
}

$('conn-form').addEventListener('submit', async ev => {
  ev.preventDefault();
  const cfg = connConfig();
  $('connect').disabled = true;
  setStatus('conn-status', 'Connecting…');
  try {
    const r = await api('/api/connect', cfg);
    setStatus('conn-status', r.tls, 'ok');
    destDirty = destDirty && $('dest').value.trim() !== '';
    setConnected({folders: r.folders, proton: r.proton});
  } catch (e) {
    setStatus('conn-status', e.message, 'err');
  }
  $('connect').disabled = false;
  updateControls();
});
$('disconnect').addEventListener('click', async () => {
  try { await api('/api/disconnect', {}); $('password').value = ''; setConnected(null); setStatus('conn-status', 'Disconnected.'); }
  catch (e) { setStatus('conn-status', e.message, 'err'); }
});

// ---------- options ----------
function mode() { return document.querySelector('input[name=mode]:checked').value; }
function delimiter() {
  if (conn) for (const f of conn.folders) if (f.delimiter) return f.delimiter;
  return '/';
}
function labelPrefix() {
  if (conn && conn.proton) return $('proton-prefix').value;
  let p = $('prefix').value.trim();
  if (p && !p.endsWith(delimiter())) p += delimiter();
  return p;
}
function options() {
  return {path: $('path').value.trim(), mode: mode(), destFolder: $('dest').value.trim(), labelPrefix: labelPrefix(),
    labelMap: overrides, multiLabel: $('multi').checked, skipSpamTrash: $('skipspam').checked,
    skipDuplicates: $('skipdup').checked, unescape: $('unescape').checked,
    workers: parseInt($('workers').value, 10) || 1, maxMessageMB: parseInt($('maxmb').value, 10) || 0, resume: false};
}
function defaultDest() {
  if (!conn) return '';
  if (mode() === 'labels') return (plan && plan.special && plan.special.archive) || 'Archive';
  return conn.proton ? 'Folders/Imported' : ((plan && plan.nsPrefix) || '') + 'Imported';
}
function applyDefaults() {
  $('labels-opts').classList.toggle('hidden', mode() !== 'labels');
  $('dest-label').textContent = mode() === 'labels' ? 'Folder for mail without a label (archived mail)' : 'Destination folder';
  if (conn && (!destDirty || !$('dest').value.trim())) { $('dest').value = defaultDest(); destDirty = false; }
}
$('dest').addEventListener('input', () => { destDirty = true; });
for (const r of document.querySelectorAll('input[name=mode]')) r.addEventListener('change', () => { destDirty = false; applyDefaults(); refreshPlanSoon(0); });
for (const id of ['prefix', 'proton-prefix', 'skipspam', 'multi', 'skipdup', 'path', 'dest', 'unescape', 'maxmb'])
  $(id).addEventListener(id === 'prefix' || id === 'path' || id === 'dest' ? 'input' : 'change', () => refreshPlanSoon(400));

function refreshPlanSoon(ms) { clearTimeout(planTimer); planTimer = setTimeout(refreshPlan, ms); }
async function refreshPlan() {
  try { plan = await api('/api/plan', options()); } catch (e) { return; }
  applyDefaults();
  renderScan(plan.scan);
  renderMapping();
  renderResume();
  updateControls();
}

function renderScan(s) {
  const box = $('scan-info');
  box.classList.toggle('hidden', !s);
  if (!s) return;
  const fact = (k, v, full) => el('div', full ? {class: 'full'} : {}, el('b', {text: k + ': '}), v);
  box.replaceChildren(
    fact('Messages', nf.format(s.messages)), fact('File size', bytes(s.size)),
    fact('Largest message', bytes(s.largest)), fact('Gmail labels', s.withLabels ? nf.format(Object.keys(s.labels).length) : 'none'),
    fact('Period', s.oldest ? day(s.oldest) + ' – ' + day(s.newest) : 'unknown', true));
  if (s.repeatedIds) box.append(fact('Repeated Message-IDs', nf.format(s.repeatedIds) + ' (imported once with “Skip messages that are already on the server”)', true));
  if (s.messages && !s.withLabels && mode() === 'labels')
    box.append(fact('Note', 'this file has no Gmail labels, so every message goes to the folder chosen below.', true));
}

function renderMapping() {
  const labels = (plan && plan.labels) || [];
  $('map-details').classList.toggle('hidden', !labels.length || !conn);
  $('map-count').textContent = labels.length ? '(' + labels.length + ' labels)' : '';
  const body = $('map-table').tBodies[0];
  body.replaceChildren();
  const describe = t => t === '' ? 'no folder (ignored)' : t === '!skip' ? 'not imported' : t === '!unread' ? 'marks as unread' : t === '!starred' ? 'marks as starred' : t;
  for (const l of labels) {
    const sel = el('select', {title: 'Where messages with this label go'});
    sel.append(el('option', {value: '\u0000default', text: 'Automatic: ' + describe(l.default)}),
      el('option', {value: '', text: 'No folder (ignore label)'}),
      el('option', {value: '!skip', text: 'Do not import these messages'}),
      el('option', {value: '\u0000custom', text: 'Other folder…'}));
    const custom = el('input', {class: 'custom hidden', placeholder: 'Folder name', spellcheck: false});
    custom.setAttribute('list', 'folder-list');
    const has = Object.prototype.hasOwnProperty.call(overrides, l.label);
    if (has) {
      const v = overrides[l.label];
      if (v === '' || v === '!skip') sel.value = v; else { sel.value = '\u0000custom'; custom.value = v; custom.classList.remove('hidden'); }
    }
    const apply = () => {
      const v = sel.value;
      custom.classList.toggle('hidden', v !== '\u0000custom');
      if (v === '\u0000default') delete overrides[l.label];
      else if (v === '\u0000custom') { if (custom.value.trim()) overrides[l.label] = custom.value.trim(); else delete overrides[l.label]; }
      else overrides[l.label] = v;
      renderResume();
    };
    sel.addEventListener('change', apply); custom.addEventListener('input', apply);
    body.append(el('tr', {}, el('td', {text: l.label + (l.system ? '' : '')}), el('td', {class: 'num', text: nf.format(l.count)}), el('td', {}, sel, custom)));
  }
}

function renderResume() {
  const cp = plan && plan.checkpoint, box = $('resume-box');
  const usable = !!(cp && cp.exists && cp.usable) && !importActive();
  box.classList.toggle('hidden', !(cp && cp.exists) || importActive());
  $('startover').classList.toggle('hidden', !usable);
  $('start').textContent = usable ? 'Resume import' : 'Start import';
  $('start').dataset.resume = usable ? '1' : '';
  if (!cp || !cp.exists) return;
  if (usable) {
    const pct = cp.size ? (100 * cp.offset / cp.size).toFixed(1) : '0';
    box.textContent = 'An earlier import of this file to this account stopped at ' + pct + '% (' + nf.format(cp.imported) + ' imported, ' +
      nf.format(cp.duplicates) + ' already present, ' + nf.format(cp.skipped) + ' skipped, ' + nf.format(cp.failed) + ' failed; saved ' +
      new Date(cp.savedAt).toLocaleString() + '). You can resume exactly where it stopped.' +
      (cp.sameOptions ? '' : ' The options differ from that run; they will apply to the remaining messages.');
  } else {
    box.textContent = 'Saved progress of an earlier import exists but cannot be used: ' + cp.reason + '. A new import starts from the beginning' +
      ($('skipdup').checked ? '; messages that are already on the server are skipped.' : '. Enable “Skip messages that are already on the server” to avoid duplicates.');
  }
}

async function startImport(resume) {
  const o = options();
  o.resume = resume;
  $('start').disabled = true;
  setStatus('start-status', 'Starting…');
  try { await api('/api/import', o); setStatus('start-status', ''); }
  catch (e) { setStatus('start-status', e.message, 'err'); }
  updateControls();
}
$('start').addEventListener('click', () => startImport($('start').dataset.resume === '1'));
$('startover').addEventListener('click', async () => {
  if (!confirm('Discard the saved progress and start from the beginning of the file?' +
    ($('skipdup').checked ? '\n\nMessages that are already on the server will be skipped.' : '\n\n“Skip messages that are already on the server” is off: everything imported so far will be uploaded a second time.'))) return;
  try { await api('/api/discard', {path: $('path').value.trim()}); } catch (e) { setStatus('start-status', e.message, 'err'); return; }
  startImport(false);
});

// ---------- file ----------
$('analyze').addEventListener('click', async () => {
  setStatus('file-status', '');
  try { await api('/api/scan', {path: $('path').value.trim()}); } catch (e) { setStatus('file-status', e.message, 'err'); }
});

let fsDir = '';
async function fsLoad(dir) {
  setStatus('fs-status', 'Loading…');
  try {
    const r = await api('/api/fs?dir=' + encodeURIComponent(dir || '') + ($('fs-hidden').checked ? '&hidden=1' : ''));
    fsDir = r.dir; $('fs-dir').value = r.dir; $('fs-up').disabled = !r.parent; $('fs-up').dataset.parent = r.parent;
    $('fs-places').replaceChildren(...r.places.map(p => { const li = el('li', {text: p.name, title: p.path}); li.addEventListener('click', () => fsLoad(p.path)); return li; }));
    const rows = r.entries.map(e => {
      const tr = el('tr', {class: e.dir ? 'dir' : e.mbox ? 'mbox' : 'other'},
        el('td', {text: (e.dir ? '📁 ' : e.mbox ? '✉ ' : '') + e.name}),
        el('td', {class: 'num', text: e.dir ? '' : bytes(e.size)}),
        el('td', {class: 'num', text: new Date(e.modTime).toLocaleDateString()}));
      const path = (r.dir === '/' ? '' : r.dir) + '/' + e.name;
      tr.addEventListener('click', () => { if (e.dir) fsLoad(path); else fsChoose(path); });
      return tr;
    });
    $('fs-table').tBodies[0].replaceChildren(...rows);
    setStatus('fs-status', rows.length ? 'Click a file to select it.' : 'This folder is empty.');
  } catch (e) { setStatus('fs-status', e.message, 'err'); }
}
function fsChoose(path) {
  $('path').value = path; $('fs-dialog').close();
  setStatus('file-status', '');
  refreshPlanSoon(0);
  api('/api/scan', {path}).catch(e => setStatus('file-status', e.message, 'err'));
}
$('browse').addEventListener('click', () => {
  const cur = $('path').value.trim();
  $('fs-dialog').showModal();
  fsLoad(cur ? cur.replace(/\/[^/]*$/, '') || '/' : '');
});
$('fs-up').addEventListener('click', () => fsLoad($('fs-up').dataset.parent));
$('fs-dir').addEventListener('keydown', e => { if (e.key === 'Enter') { e.preventDefault(); fsLoad($('fs-dir').value.trim()); } });
$('fs-hidden').addEventListener('change', () => fsLoad(fsDir));
$('fs-cancel').addEventListener('click', () => $('fs-dialog').close());
$('fs-native').addEventListener('click', async () => {
  setStatus('fs-status', 'Waiting for the system dialog…');
  try { const r = await api('/api/pick', {dir: fsDir}); if (r.path) fsChoose(r.path); else setStatus('fs-status', ''); }
  catch (e) { setStatus('fs-status', e.message, 'err'); }
});

// ---------- job controls ----------
async function post(path, body, statusId) { try { await api(path, body || {}); } catch (e) { setStatus(statusId || 'start-status', e.message, 'err'); } }
$('pause').addEventListener('click', () => post('/api/pause'));
$('resume').addEventListener('click', () => post('/api/resume'));
$('stop').addEventListener('click', () => {
  const force = state.state === 'stopping';
  if (force && !confirm('Close the connections immediately? Uploads in flight are cut off and verified when you resume.')) return;
  post('/api/stop', {force});
});
$('quit').addEventListener('click', async () => {
  if (importActive() && !confirm('An import is running. Quit anyway?\n\nProgress is saved and the import can be resumed the next time you start the app.')) return;
  quitting = true;
  try { await api('/api/quit', {force: true}); } catch (e) { /* already gone */ }
  $('gone').classList.remove('hidden');
});

function updateControls() {
  const busy = active(), imp = importActive();
  for (const id of ['host', 'port', 'security', 'insecure', 'username', 'password', 'preset', 'connect', 'disconnect']) $(id).disabled = imp;
  for (const id of ['path', 'browse']) $(id).disabled = busy;
  $('analyze').disabled = busy || !$('path').value.trim();
  for (const e of document.querySelectorAll('#card-opts input, #card-opts select')) e.disabled = imp;
  const ready = !!conn && !busy && !!$('path').value.trim() && !!$('dest').value.trim();
  $('start').disabled = !ready; $('startover').disabled = !ready;
  if (!busy && !$('start-status').classList.contains('err'))
    setStatus('start-status', !conn ? 'Connect to the server first.' : !$('path').value.trim() ? 'Select an mbox file.' : '');
  $('pause').classList.toggle('hidden', !(imp && state.state === 'running'));
  $('resume').classList.toggle('hidden', state.state !== 'paused');
  $('stop').classList.toggle('hidden', !busy);
  $('stop').textContent = state.state === 'stopping' ? 'Force stop' : state.kind === 'scan' ? 'Cancel' : 'Stop';
}

// ---------- progress rendering ----------
const PHASES = {starting: 'Starting…', connecting: 'Connecting to the server…', scanning: 'Analyzing the file…', importing: 'Uploading messages…',
  indexing: 'Reading what is already on the server…', 'finishing uploads in flight': 'Stopping – finishing the uploads in flight…'};
let prev = {state: 'idle', kind: ''};

function renderState(s) {
  state = s;
  const pill = $('job-state');
  pill.textContent = s.kind ? (s.kind === 'scan' ? 'analysis ' : 'import ') + s.state : 'idle';
  pill.className = 'pill ' + s.state;
  const isImport = s.kind === 'import';
  const pct = s.fileSize ? Math.min(100, 100 * s.bytesDone / s.fileSize) : 0;
  const bar = $('bar').parentElement;
  $('bar').style.width = (s.kind ? pct : 0) + '%';
  $('bar-text').textContent = s.kind ? (pct >= 99.95 && s.state !== 'completed' ? '99.9' : pct.toFixed(1)) + ' %' : '';
  bar.className = 'bar big' + (s.state === 'running' ? ' busy' : s.state === 'completed' ? ' done' : s.state === 'failed' ? ' err' : ['paused', 'stopping', 'stopped'].includes(s.state) ? ' hold' : '');

  let phase = 'Nothing running yet.';
  if (s.kind) {
    const what = isImport ? 'Import' : 'Analysis';
    if (s.state === 'completed') phase = what + ' finished' + (isImport && s.failed ? ' – ' + nf.format(s.failed) + ' messages failed, see below.' : '.');
    else if (s.state === 'failed') phase = what + ' aborted: ' + s.error;
    else if (s.state === 'stopped') phase = isImport ? 'Import stopped. Progress is saved – use “Resume import” to continue.' : 'Analysis cancelled.';
    else if (s.state === 'paused') phase = 'Paused.';
    else if (s.state === 'stopping') phase = 'Stopping – finishing the uploads in flight…';
    else phase = PHASES[s.phase] || s.phase;
    if (s.path) phase += '  ·  ' + s.path.replace(/^.*\//, '');
  }
  $('phase').textContent = phase;
  $('phase').classList.toggle('bad', s.state === 'failed');

  const running = s.state === 'running' || s.state === 'stopping';
  $('s-eta').textContent = s.state === 'completed' ? 'done' : running && s.etaSec >= 0 ? dur(s.etaSec) : running ? 'calculating…' : '–';
  $('s-finish').textContent = running && s.etaSec >= 0 && s.state === 'running' ? finishTime(s.etaSec) : '–';
  $('s-elapsed').textContent = s.kind ? dur(s.elapsedMs / 1000) : '–';
  $('s-speed').textContent = running && s.bytesPerSec > 0 ? bytes(s.bytesPerSec) + '/s' : '–';
  $('s-speed-label').textContent = running && s.bytesPerSec > 0 ? 'Speed · ' + (s.msgsPerSec >= 10 ? Math.round(s.msgsPerSec) : s.msgsPerSec.toFixed(1)) + ' msg/s' : 'Speed';
  $('s-bytes').textContent = s.kind ? bytes(s.bytesDone) : '–';
  $('s-bytes-label').textContent = s.kind ? 'Processed of ' + bytes(s.fileSize) : 'Of file processed';
  $('s-msgs').textContent = s.kind ? nf.format(s.messages) + (s.totalMessages ? ' / ' + nf.format(s.totalMessages) : '') : '–';
  $('s-imported').textContent = nf.format(s.imported || 0);
  $('s-dup').textContent = nf.format(s.duplicates || 0);
  $('s-skipped').textContent = nf.format(s.skipped || 0);
  $('s-failed').textContent = nf.format(s.failed || 0);
  $('s-failed').classList.toggle('nz', (s.failed || 0) > 0);

  const idx = s.phase === 'indexing' && running;
  $('index-box').classList.toggle('hidden', !idx);
  if (idx) {
    $('index-text').textContent = 'Reading “' + s.indexFolder + '” for duplicate detection: ' + nf.format(s.indexDone) + (s.indexTotal ? ' / ' + nf.format(s.indexTotal) : '') + ' messages';
    $('index-bar').style.width = (s.indexTotal ? 100 * s.indexDone / s.indexTotal : 0) + '%';
  }
  renderWorkers(isImport && active() ? s.workers : []);
  renderFolders(s.folders || []);
  renderFailures(s);

  const changed = prev.state !== s.state || prev.kind !== s.kind;
  if (changed) {
    const ended = !active() && ['running', 'paused', 'stopping'].includes(prev.state);
    if (ended || (prev.state === 'idle' && s.kind)) refreshPlanSoon(0);
    if (s.kind === 'scan' && s.state === 'failed') setStatus('file-status', s.error, 'err');
    if (s.kind === 'scan' && s.state === 'completed') setStatus('file-status', 'Analyzed.', 'ok');
    renderResume();
    updateControls();
  }
  document.title = active() && s.kind ? pct.toFixed(0) + '% · IMAP Mbox Sync' : 'IMAP Mbox Sync';
  prev = {state: s.state, kind: s.kind};
}
function finishTime(eta) {
  const d = new Date(Date.now() + eta * 1000);
  const t = d.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit', hour12: false});
  return d.toDateString() === new Date().toDateString() ? t : d.toLocaleDateString([], {weekday: 'short'}) + ' ' + t;
}

const workerRows = [];
function renderWorkers(ws) {
  const box = $('workers-box');
  while (workerRows.length > ws.length) workerRows.pop().row.remove();
  ws.forEach((w, i) => {
    let r = workerRows[i];
    if (!r) {
      r = {id: el('span', {class: 'wid'}), st: el('span'), sub: el('span', {class: 'wsub'}), fill: el('div', {class: 'fill'})};
      r.row = el('div', {class: 'worker'}, r.id, r.st, r.sub, el('div', {class: 'bar'}, r.fill));
      workerRows.push(r); box.append(r.row);
    }
    r.id.textContent = w.id;
    r.st.textContent = w.state; r.st.className = 'wstate ' + w.state;
    const busy = w.subject && w.state !== 'idle';
    r.sub.replaceChildren();
    if (busy) r.sub.append(el('i', {text: '#' + nf.format(w.seq) + ' → ' + w.folder + ' · ' + bytes(w.size) + ' · '}), w.subject);
    r.sub.title = busy ? w.subject : '';
    r.fill.style.width = (busy && w.size ? Math.min(100, 100 * w.sent / w.size) : 0) + '%';
  });
}
let foldersKey = '';
function renderFolders(fs) {
  $('folders-details').classList.toggle('hidden', !fs.length);
  const key = JSON.stringify(fs);
  if (key === foldersKey) return;
  foldersKey = key;
  $('folders-count').textContent = '(' + fs.length + ')';
  $('folders-table').tBodies[0].replaceChildren(...fs.map(f => el('tr', {}, el('td', {text: f.name}), el('td', {class: 'num', text: nf.format(f.count)}))));
}
let failN = -1;
function renderFailures(s) {
  const fl = s.failures || [];
  $('fail-details').classList.toggle('hidden', !fl.length);
  if (fl.length === failN) return;
  failN = fl.length;
  $('fail-count').textContent = '(' + nf.format(s.failed) + ')';
  $('fail-file').textContent = s.failedMbox ? 'The original messages were saved to ' + s.failedMbox + ' so nothing is lost; that file can be imported again later.' : '';
  $('fail-table').tBodies[0].replaceChildren(...fl.map(f => el('tr', {}, el('td', {class: 'num', text: nf.format(f.seq)}), el('td', {text: f.subject}),
    el('td', {class: 'num', text: bytes(f.size)}), el('td', {text: f.reason}))));
}

// ---------- log ----------
const logEl = $('log');
const MAX_LOG = 5000;
let lastLogId = 0;
function appendLog(entries) {
  const frag = document.createDocumentFragment();
  for (const e of entries) {
    if (e.id <= lastLogId) continue;
    lastLogId = e.id;
    frag.append(el('div', {class: e.l}, el('span', {class: 't', text: clock(e.t) + '  '}), e.m));
  }
  logEl.append(frag);
  while (logEl.childElementCount > MAX_LOG) logEl.firstElementChild.remove();
  if ($('log-follow').checked) logEl.scrollTop = logEl.scrollHeight;
}
logEl.addEventListener('wheel', e => { if (e.deltaY < 0) $('log-follow').checked = false; }, {passive: true});
logEl.addEventListener('scroll', () => { if (logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 4) $('log-follow').checked = true; });
$('log-follow').addEventListener('change', () => { if ($('log-follow').checked) logEl.scrollTop = logEl.scrollHeight; });
$('log-msgs').addEventListener('change', () => { logEl.classList.toggle('nomsg', !$('log-msgs').checked); if ($('log-follow').checked) logEl.scrollTop = logEl.scrollHeight; });
$('log-clear').addEventListener('click', () => logEl.replaceChildren());
$('log-copy').addEventListener('click', async () => {
  const text = [...logEl.children].filter(d => $('log-msgs').checked || !d.classList.contains('msg')).map(d => d.textContent).join('\n');
  try { await navigator.clipboard.writeText(text); $('log-copy').textContent = 'Copied'; } catch (e) { $('log-copy').textContent = 'Failed'; }
  setTimeout(() => { $('log-copy').textContent = 'Copy'; }, 1500);
});

// ---------- live connection ----------
let es = null, retry = null;
function setLive(ok) { const p = $('live'); p.textContent = ok ? 'live' : 'reconnecting…'; p.className = 'pill ' + (ok ? 'ok' : 'err'); }
function connectEvents() {
  clearTimeout(retry);
  es = new EventSource('/api/events?after=' + lastLogId);
  es.onopen = () => setLive(true);
  es.addEventListener('log', e => appendLog(JSON.parse(e.data)));
  es.addEventListener('state', e => renderState(JSON.parse(e.data)));
  es.onerror = () => {
    es.close();
    if (quitting) return;
    setLive(false);
    retry = setTimeout(async () => {
      try { const r = await fetch('/api/init'); if (r.status === 403) throw new Error('gone'); if (!r.ok) throw new Error(); connectEvents(); }
      catch (e) { if (e.message === 'gone') $('gone').classList.remove('hidden'); else retries(); }
    }, 1000);
  };
}
let fails = 0;
function retries() { if (++fails >= 5) $('gone').classList.remove('hidden'); else connectEvents(); }

// ---------- start ----------
(async function init() {
  let d;
  try { d = await api('/api/init'); } catch (e) { $('gone').classList.remove('hidden'); return; }
  $('version').textContent = d.version;
  $('log-file').textContent = d.logFile || '(none)';
  $('fs-native').classList.toggle('hidden', !d.native);
  const s = d.settings || {};
  if (s.host) {
    $('host').value = s.host; $('port').value = s.port; $('security').value = s.security || 'tls';
    $('username').value = s.username || ''; $('insecure').checked = !!s.insecureTLS;
  } else {
    $('preset').value = 'proton'; $('preset').dispatchEvent(new Event('change'));
  }
  const o = s.options;
  if (o) {
    $('path').value = o.path || '';
    const m = document.querySelector('input[name=mode][value="' + (o.mode === 'single' ? 'single' : 'labels') + '"]'); if (m) m.checked = true;
    if (o.destFolder) { $('dest').value = o.destFolder; destDirty = true; }
    if (o.labelPrefix === 'Labels/' || o.labelPrefix === 'Folders/') $('proton-prefix').value = o.labelPrefix; else $('prefix').value = o.labelPrefix || '';
    overrides = o.labelMap || {};
    $('multi').checked = !!o.multiLabel; $('skipspam').checked = !!o.skipSpamTrash; $('skipdup').checked = !!o.skipDuplicates;
    $('unescape').checked = o.unescape !== false; $('workers').value = o.workers || 4; $('maxmb').value = o.maxMessageMB || 0;
  }
  if (d.connected) {
    $('password').required = false; $('password').placeholder = '(kept in memory)';
    setConnected({folders: d.connected.folders, proton: d.connected.proton});
    setStatus('conn-status', 'Connected.', 'ok');
  }
  applyDefaults();
  updateControls();
  connectEvents();
  refreshPlanSoon(0);
})();
window.addEventListener('beforeunload', e => { if (importActive() && !quitting) { e.preventDefault(); e.returnValue = ''; } });
