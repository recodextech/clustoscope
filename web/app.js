'use strict';

// ---------- tiny helpers ----------
const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => Array.from(r.querySelectorAll(s));
const enc = encodeURIComponent;
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

function age(ts) {
  if (!ts) return '';
  const s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000);
  if (s < 60) return Math.floor(s) + 's';
  if (s < 3600) return Math.floor(s / 60) + 'm';
  if (s < 86400) { const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60); return h + 'h' + (h < 10 && m ? m + 'm' : ''); }
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600);
  return d + 'd' + (d < 10 && h ? h + 'h' : '');
}

function statusClass(s) {
  if (!s) return '';
  if (s === 'Running') return 's-ok';
  if (s === 'Completed' || s === 'Succeeded') return 's-done';
  if (/^(Pending|ContainerCreating|PodInitializing|Init:\d+\/\d+|Terminating|RUNNING_WITH_ERROR|PROVISIONING|RECONCILING)$/.test(s)) return 's-warn';
  if (s === 'RUNNING') return 's-ok';
  return 's-err';
}

let toastTimer;
function toast(msg, isErr = false) {
  const t = $('#toast');
  t.textContent = msg;
  t.className = 'toast' + (isErr ? ' err' : '');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.add('hidden'), isErr ? 6000 : 2800);
}

const store = {
  get() { try { return JSON.parse(localStorage.getItem('clustoscope') || '{}'); } catch { return {}; } },
  set(patch) { try { localStorage.setItem('clustoscope', JSON.stringify({ ...store.get(), ...patch })); } catch { /* storage unavailable */ } },
};

class ApiError extends Error {
  constructor(msg, status, code) { super(msg); this.status = status; this.code = code; }
}

async function api(path, opts = {}) {
  const init = { method: opts.method || 'GET', headers: {}, signal: opts.signal };
  if (init.method !== 'GET') init.headers['X-Clustoscope'] = '1';
  if (opts.body !== undefined) { init.headers['Content-Type'] = 'application/json'; init.body = JSON.stringify(opts.body); }
  const res = await fetch(path, init);
  if (opts.raw && res.ok) return res;
  let data = null;
  const text = await res.text();
  try { data = text ? JSON.parse(text) : null; } catch { data = { error: text }; }
  if (!res.ok) {
    const err = new ApiError((data && data.error) || res.statusText, res.status, data && data.code);
    if (err.code === 'auth_required') showLogin({ expired: true, error: err.message });
    if (err.code === 'session') showSessionExpired();
    throw err;
  }
  return data;
}

// ---------- state ----------
const state = {
  authed: false,
  project: null,
  clusters: [],
  cluster: null,     // cluster object
  ep: '',
  namespaces: [],
  namespace: '',     // '' = all
  pods: [],
  sort: { key: 'name', desc: false },
  selected: null,    // {namespace, name}
  detail: null,
  tab: 'overview',
  forwards: [],
  loadingPods: false,
};

function clusterBase() {
  const c = state.cluster;
  return `/api/clusters/${enc(c.project)}/${enc(c.location)}/${enc(c.name)}`;
}
function epQuery(prefix = '?') { return state.ep ? `${prefix}ep=${enc(state.ep)}` : ''; }

// ---------- auth ----------
let authPoll = null;

function showLogin(opts = {}) {
  state.authed = false;
  $('#loginOverlay').classList.remove('hidden');
  $('#loginMsg').textContent = opts.expired
    ? 'Your Google session has expired or you are signed out. Sign in again to continue.'
    : 'Sign in with your Google account to browse your clusters.';
  const err = $('#loginErr');
  if (opts.error && !opts.loginInProgress && opts.showError) { err.textContent = opts.error; err.classList.remove('hidden'); }
  else err.classList.add('hidden');
  setLoginWaiting(!!opts.loginInProgress, opts.loginUrl);
  if (opts.gcloudFound === false) {
    err.innerHTML = 'The <code>gcloud</code> CLI was not found. Install the Google Cloud SDK, then restart Clustoscope K3s. If it is already installed, set its path in <b>Clustoscope K3s → Settings</b> (or pass <code>-gcloud /path/to/gcloud</code> on the command line).';
    err.classList.remove('hidden');
    $('#loginBtn').disabled = true;
  }
}

function setLoginWaiting(on, url) {
  $('#loginBtn').classList.toggle('hidden', on);
  $('#loginWaiting').classList.toggle('hidden', !on);
  const link = $('#loginLink');
  if (url) { link.href = url; link.parentElement.classList.remove('hidden'); }
  else link.parentElement.classList.add('hidden');
}

function hideLogin() { $('#loginOverlay').classList.add('hidden'); }

function showSessionExpired() {
  showLogin();
  $('#loginBtn').classList.add('hidden');
  $('#loginMsg').innerHTML = 'This session is no longer valid. Quit and reopen Clustoscope K3s, or open the link printed in the terminal if you started it there.';
}

async function startLogin() {
  $('#loginErr').classList.add('hidden');
  showLogin({ loginInProgress: true });
  try {
    const st = await api('/api/auth/login', { method: 'POST' });
    setLoginWaiting(true, st.loginUrl);
  } catch (e) {
    setLoginWaiting(false);
    $('#loginErr').textContent = e.message; $('#loginErr').classList.remove('hidden');
    return;
  }
  pollAuth();
}

function pollAuth() {
  clearInterval(authPoll);
  authPoll = setInterval(async () => {
    let st;
    try { st = await api('/api/auth/status'); } catch { return; }
    if (st.loginInProgress) { setLoginWaiting(true, st.loginUrl); return; }
    clearInterval(authPoll);
    if (st.authenticated) { onAuthenticated(st, true); }
    else { showLogin({ ...st, showError: true }); }
  }, 1500);
}

async function checkAuth() {
  const st = await api('/api/auth/status');
  if (st.loginInProgress) { showLogin(st); pollAuth(); return false; }
  if (!st.authenticated) { showLogin(st); return false; }
  onAuthenticated(st, false);
  return true;
}

function onAuthenticated(st, fresh) {
  const wasAuthed = state.authed;
  const sameAccount = state.account && state.account === st.account;
  state.authed = true;
  state.account = st.account;
  hideLogin();
  $('#accountEmail').textContent = st.account || '';
  if (fresh) toast('Signed in as ' + (st.account || 'Google account'));
  if (wasAuthed) return;
  // Session renewed for the same account: keep the current view.
  if (sameAccount && state.cluster) { loadNamespaces(); return; }
  loadProjects(st.project);
}

// ---------- projects / clusters ----------
async function loadProjects(defaultProject) {
  const sel = $('#projectSel');
  sel.disabled = true;
  sel.innerHTML = '<option>Loading…</option>';
  let projects;
  try { projects = await api('/api/projects'); }
  catch (e) { sel.innerHTML = '<option>Error</option>'; showPodError('Could not list projects: ' + e.message); return; }
  if (!projects.length) { sel.innerHTML = '<option>No projects</option>'; return; }
  sel.innerHTML = projects.map((p) => `<option value="${esc(p.id)}">${esc(p.id)}${p.name && p.name !== p.id ? ' — ' + esc(p.name) : ''}</option>`).join('');
  const saved = store.get().project;
  const pick = [saved, defaultProject].find((id) => id && projects.some((p) => p.id === id)) || projects[0].id;
  sel.value = pick;
  sel.disabled = false;
  selectProject(pick);
}

async function selectProject(id) {
  state.project = id;
  store.set({ project: id });
  const sel = $('#clusterSel');
  sel.disabled = true;
  sel.innerHTML = '<option>Loading…</option>';
  resetCluster();
  try { state.clusters = await api(`/api/projects/${enc(id)}/clusters`); }
  catch (e) { sel.innerHTML = '<option>Error</option>'; showPodError('Could not list clusters: ' + e.message); return; }
  if (!state.clusters.length) {
    sel.innerHTML = '<option>No clusters in this project</option>';
    $('#clusterCard').className = 'cluster-card empty-card';
    $('#clusterCard').textContent = 'No clusters';
    return;
  }
  sel.innerHTML = state.clusters.map((c, i) => `<option value="${i}">${esc(c.name)}${c.kind === 'k3s' ? ' (k3s)' : ''} · ${esc(c.location)}${c.status !== 'RUNNING' ? ' (' + esc(c.status) + ')' : ''}</option>`).join('');
  const saved = (store.get().clusters || {})[id];
  let idx = state.clusters.findIndex((c) => saved && c.name === saved.name && c.location === saved.location);
  if (idx < 0) idx = 0;
  sel.value = String(idx);
  sel.disabled = false;
  selectCluster(state.clusters[idx]);
}

function resetCluster() {
  state.cluster = null; state.pods = []; state.namespaces = [];
  closeDrawer();
  renderPods();
  $('#nsList').innerHTML = '';
}

function selectCluster(c) {
  resetCluster();
  state.cluster = c;
  const s = store.get();
  store.set({ clusters: { ...(s.clusters || {}), [state.project]: { name: c.name, location: c.location } } });
  state.ep = c.kind === 'k3s' ? '' : ((s.endpoints || {})[`${c.project}/${c.location}/${c.name}`]) || '';
  $('#epSel').value = state.ep;
  $('#epSel').disabled = c.kind === 'k3s'; // always the SSH tunnel
  renderClusterCard();
  loadNamespaces();
}

function renderClusterCard() {
  const c = state.cluster, el = $('#clusterCard');
  if (!c) { el.className = 'cluster-card empty-card'; el.textContent = 'Select a cluster'; return; }
  el.className = 'cluster-card';
  if (c.kind === 'k3s') {
    el.innerHTML = `
    <div class="cname"><span class="dot ${statusClass(c.status)}"></span>${esc(c.name)}</div>
    <dl>
      <dt>Location</dt><dd>${esc(c.location)}</dd>
      <dt>Mode</dt><dd>k3s on a VM</dd>
      <dt>Endpoint</dt><dd>SSH tunnel</dd>
      <dt>Access</dt><dd>View only</dd>
    </dl>`;
    return;
  }
  const pools = (c.nodePools || []).map((p) => `${p.name} (${p.machineType || 'auto'}${p.autoscaling ? `, ${p.minNodes}–${p.maxNodes}` : ''}${p.spot ? ', spot' : ''})`).join('<br>');
  const ep = c.endpoints || {};
  el.innerHTML = `
    <div class="cname"><span class="dot ${statusClass(c.status)}"></span>${esc(c.name)}</div>
    <dl>
      <dt>Location</dt><dd>${esc(c.location)}</dd>
      <dt>Version</dt><dd>${esc(c.masterVersion)}</dd>
      <dt>Mode</dt><dd>${c.autopilot ? 'Autopilot' : 'Standard'}${c.releaseChannel ? ' · ' + esc(c.releaseChannel) : ''}</dd>
      <dt>Nodes</dt><dd>${c.nodeCount || '—'}</dd>
      <dt>Endpoint</dt><dd title="${esc([ep.public && 'public ' + ep.public, ep.private && 'private ' + ep.private, ep.dns && 'dns ' + ep.dns].filter(Boolean).join('\n'))}">${esc(ep.public || ep.dns || ep.private || '—')}</dd>
      ${pools ? `<dt>Pools</dt><dd style="white-space:normal">${pools.split('<br>').map(esc).join('<br>')}</dd>` : ''}
    </dl>
    ${c.statusMessage ? `<div class="small s-warn" style="margin-top:6px">${esc(c.statusMessage)}</div>` : ''}`;
}

// ---------- namespaces ----------
async function loadNamespaces() {
  const c = state.cluster;
  $('#nsList').innerHTML = '<li class="muted">Loading…</li>';
  try {
    const ns = await api(`${clusterBase()}/namespaces${epQuery()}`);
    if (state.cluster !== c) return;
    state.namespaces = ns;
  } catch (e) {
    if (state.cluster !== c) return;
    state.namespaces = [];
    if (e.code !== 'auth_required') showPodError(e.code === 'forbidden'
      ? 'You cannot list namespaces in this cluster. Type a namespace in the filter box and press Enter.'
      : 'Cannot reach cluster: ' + e.message + endpointHint());
  }
  const saved = (store.get().ns || {})[`${c.project}/${c.name}`];
  state.namespace = saved !== undefined && (saved === '' || state.namespaces.includes(saved)) ? saved : (state.namespaces.length ? '' : 'default');
  renderNamespaces();
  loadPods();
}

function endpointHint() {
  return state.cluster?.kind !== 'k3s' && state.ep === '' ? ' — if this is a private cluster, try Endpoint = dns or private (needs VPN/VPC access).' : '';
}

function renderNamespaces() {
  const f = $('#nsFilter').value.trim().toLowerCase();
  const counts = {};
  state.pods.forEach((p) => { counts[p.namespace] = (counts[p.namespace] || 0) + 1; });
  const items = [''].concat(state.namespaces).filter((n) => !f || n === '' || n.toLowerCase().includes(f));
  if (state.namespace && !state.namespaces.includes(state.namespace)) items.push(state.namespace);
  $('#nsList').innerHTML = items.map((n) => `<li data-ns="${esc(n)}" class="${n === state.namespace ? 'active' : ''}">
      <span>${n === '' ? 'All namespaces' : esc(n)}</span>
      <span class="n">${state.namespace === '' && n !== '' && counts[n] ? counts[n] : ''}</span></li>`).join('');
}

function selectNamespace(ns) {
  state.namespace = ns;
  const c = state.cluster;
  store.set({ ns: { ...(store.get().ns || {}), [`${c.project}/${c.name}`]: ns } });
  renderNamespaces();
  loadPods();
}

// ---------- pods ----------
function showPodError(msg) { const b = $('#podError'); b.textContent = msg; b.classList.remove('hidden'); }
function clearPodError() { $('#podError').classList.add('hidden'); }

let podsReq = 0;
async function loadPods(silent = false) {
  if (!state.cluster || !state.authed) return;
  const id = ++podsReq;
  const c = state.cluster;
  if (!silent) { $('#podEmpty').textContent = 'Loading pods…'; $('#podEmpty').classList.remove('hidden'); }
  const q = new URLSearchParams();
  if (state.namespace) q.set('namespace', state.namespace);
  const sel = $('#labelSel').value.trim();
  if (sel) q.set('labelSelector', sel);
  if (state.ep) q.set('ep', state.ep);
  try {
    const pods = await api(`${clusterBase()}/pods?${q}`);
    if (id !== podsReq || state.cluster !== c) return;
    state.pods = pods;
    clearPodError();
  } catch (e) {
    if (id !== podsReq) return;
    if (!silent) state.pods = [];
    if (e.code !== 'auth_required') showPodError(e.message + (e.status === 502 || e.status === 500 ? endpointHint() : ''));
  }
  renderPods();
  renderNamespaces();
}

function sortVal(p, key) {
  switch (key) {
    case 'age': return -new Date(p.createdAt).getTime();
    case 'restarts': return p.restarts;
    default: return String(p[key] || '').toLowerCase();
  }
}

function renderPods() {
  const tbody = $('#podTable tbody');
  const q = $('#podSearch').value.trim().toLowerCase();
  let pods = state.pods;
  if (q) {
    pods = pods.filter((p) => p.name.toLowerCase().includes(q) || p.namespace.includes(q) || (p.node || '').includes(q) ||
      p.status.toLowerCase().includes(q) || Object.entries(p.labels || {}).some(([k, v]) => `${k}=${v}`.toLowerCase().includes(q)));
  }
  const { key, desc } = state.sort;
  pods = pods.slice().sort((a, b) => { const x = sortVal(a, key), y = sortVal(b, key); return (x < y ? -1 : x > y ? 1 : 0) * (desc ? -1 : 1); });
  $$('#podTable th[data-sort]').forEach((th) => { th.classList.toggle('sorted', th.dataset.sort === key); th.classList.toggle('desc', th.dataset.sort === key && desc); });

  $('#podCount').textContent = state.pods.length ? (pods.length === state.pods.length ? `(${pods.length})` : `(${pods.length} of ${state.pods.length})`) : '';
  const sel = state.selected;
  tbody.innerHTML = pods.map((p) => {
    const labels = Object.entries(p.labels || {}).filter(([k]) => k !== 'pod-template-hash' && k !== 'controller-revision-hash');
    const shown = labels.slice(0, 3).map(([k, v]) => `<span class="chip" data-label="${esc(k)}=${esc(v)}" title="${esc(k)}=${esc(v)}  (click to filter)"><span class="k">${esc(k)}</span>=${esc(v)}</span>`).join('');
    const more = labels.length > 3 ? `<span class="chip more" title="${esc(labels.slice(3).map(([k, v]) => k + '=' + v).join('\n'))}">+${labels.length - 3}</span>` : '';
    const isSel = sel && sel.namespace === p.namespace && sel.name === p.name;
    return `<tr data-ns="${esc(p.namespace)}" data-name="${esc(p.name)}" class="${isSel ? 'selected' : ''}">
      <td class="name" title="${esc(p.name)}">${esc(p.name)}</td>
      <td>${esc(p.namespace)}</td>
      <td>${esc(p.ready)}</td>
      <td><span class="status ${statusClass(p.status)}"><span class="dot"></span>${esc(p.status)}</span></td>
      <td class="num ${p.restarts > 0 ? 'restarts-hot' : ''}">${p.restarts}</td>
      <td title="${esc(p.createdAt)}">${age(p.createdAt)}</td>
      <td class="muted">${esc(p.node || '—')}</td>
      <td class="labels">${shown}${more}</td></tr>`;
  }).join('');

  const empty = $('#podEmpty');
  if (!state.cluster) { empty.textContent = 'Select a project and cluster.'; empty.classList.remove('hidden'); }
  else if (!pods.length) { empty.textContent = state.pods.length ? 'No pods match your search.' : 'No pods found.'; empty.classList.remove('hidden'); }
  else empty.classList.add('hidden');
}

function addLabelFilter(kv) {
  const input = $('#labelSel');
  const terms = input.value.split(',').map((s) => s.trim()).filter(Boolean);
  if (!terms.includes(kv)) terms.push(kv);
  input.value = terms.join(',');
  loadPods();
}

// ---------- drawer ----------
function openPod(namespace, name) {
  stopLogs();
  state.selected = { namespace, name };
  state.detail = null;
  $('#drawer').classList.remove('hidden');
  $('#dName').textContent = name;
  $('#dNs').textContent = namespace + ' · ' + state.cluster.name;
  $('#dStatusDot').className = 'dot';
  $('#tab-overview').innerHTML = '<div class="muted">Loading…</div>';
  $('#logView').innerHTML = '';
  logLines = [];
  $$('#podTable tbody tr').forEach((tr) => tr.classList.toggle('selected', tr.dataset.ns === namespace && tr.dataset.name === name));
  setTab(state.tab === 'forward' || state.tab === 'logs' ? state.tab : 'overview');
  loadDetail();
}

function closeDrawer() {
  stopLogs();
  state.selected = null; state.detail = null;
  $('#drawer').classList.add('hidden');
  $$('#podTable tbody tr.selected').forEach((tr) => tr.classList.remove('selected'));
}

async function loadDetail() {
  const sel = state.selected;
  if (!sel) return;
  try {
    const d = await api(`${clusterBase()}/pods/${enc(sel.namespace)}/${enc(sel.name)}${epQuery()}`);
    if (state.selected !== sel) return;
    const first = !state.detail;
    state.detail = d;
    $('#dStatusDot').className = 'dot ' + statusClass(d.status);
    renderOverview();
    renderForwardTab();
    if (first) fillContainerSelect();
    if (first && state.tab === 'logs') startLogs();
  } catch (e) {
    if (state.selected !== sel) return;
    $('#tab-overview').innerHTML = `<div class="banner error">${esc(e.message)}</div>`;
  }
}

function setTab(tab) {
  state.tab = tab;
  $$('.tabs button').forEach((b) => b.classList.toggle('active', b.dataset.tab === tab));
  ['overview', 'logs', 'forward'].forEach((t) => $('#tab-' + t).classList.toggle('hidden', t !== tab));
  if (tab === 'logs') { if (state.detail && !logAbort) startLogs(); }
  else stopLogs();
  if (tab === 'forward') renderForwardTab();
}

function chipList(obj, clickable) {
  const entries = Object.entries(obj || {});
  if (!entries.length) return '<span class="muted">none</span>';
  return entries.map(([k, v]) => `<span class="chip" ${clickable ? `data-label="${esc(k)}=${esc(v)}"` : ''} title="${esc(k)}=${esc(v)}"><span class="k">${esc(k)}</span>=${esc(v)}</span>`).join('');
}

function containerCard(c) {
  const res = [c.requests && Object.keys(c.requests).length ? 'req ' + Object.entries(c.requests).map(([k, v]) => `${k} ${v}`).join(', ') : '',
    c.limits && Object.keys(c.limits).length ? 'lim ' + Object.entries(c.limits).map(([k, v]) => `${k} ${v}`).join(', ') : ''].filter(Boolean).join(' · ');
  const stCls = c.state === 'Running' ? (c.ready ? 's-ok' : 's-warn') : c.state === 'Terminated' ? 's-done' : 's-err';
  return `<div class="card">
    <div class="head"><span class="strong">${esc(c.name)}${c.init ? ' <span class="muted small">(init)</span>' : ''}</span>
      <span class="status ${stCls}"><span class="dot"></span>${esc(c.state)}${c.ready ? ' · ready' : ''}</span></div>
    <dl class="kv">
      <dt>Image</dt><dd class="mono small">${esc(c.image)}</dd>
      ${c.stateDetail ? `<dt>State</dt><dd>${esc(c.stateDetail)}</dd>` : ''}
      <dt>Restarts</dt><dd class="${c.restarts ? 'restarts-hot' : ''}">${c.restarts}</dd>
      ${c.lastState ? `<dt>Last state</dt><dd>${esc(c.lastState)}</dd>` : ''}
      ${(c.ports || []).length ? `<dt>Ports</dt><dd>${c.ports.map((p) => `<button class="small" data-fwd="${p.port}" title="Port-forward ${p.port}">${p.name ? esc(p.name) + ' ' : ''}${p.port}/${esc(p.protocol)} ⇢</button>`).join(' ')}</dd>` : ''}
      ${res ? `<dt>Resources</dt><dd class="small">${esc(res)}</dd>` : ''}
    </dl>
    <div style="margin-top:6px"><button class="small" data-logs="${esc(c.name)}">View logs</button>
      ${c.hasPrevious ? `<button class="small" data-prevlogs="${esc(c.name)}">Previous logs</button>` : ''}</div>
  </div>`;
}

function renderOverview() {
  const d = state.detail;
  if (!d) return;
  const conds = (d.conditions || []).map((c) => `<span class="chip" style="cursor:default" title="${esc(c.message || '')}"><span class="k">${esc(c.type)}</span>=${esc(c.status)}</span>`).join('');
  const events = (d.events || []).map((e) => `<tr class="${e.type === 'Warning' ? 'ev-warn' : ''}">
      <td>${esc(e.type)}</td><td>${esc(e.reason)}</td><td>${esc(e.message)}</td><td>${e.count > 1 ? '×' + e.count : ''}</td><td class="muted">${age(e.last)}</td></tr>`).join('');
  const annots = Object.entries(d.annotations || {});
  $('#tab-overview').innerHTML = `
    <div class="section"><h4>Summary</h4>
      <dl class="kv">
        <dt>Status</dt><dd><span class="status ${statusClass(d.status)}"><span class="dot"></span>${esc(d.status)}</span>${d.message ? ` <span class="muted">— ${esc(d.message)}</span>` : ''}</dd>
        <dt>Ready</dt><dd>${esc(d.ready)}</dd>
        <dt>Restarts</dt><dd>${d.restarts}</dd>
        <dt>Age</dt><dd>${age(d.createdAt)} <span class="muted small">(${esc(new Date(d.createdAt).toLocaleString())})</span></dd>
        <dt>Node</dt><dd>${esc(d.node || '—')}</dd>
        <dt>Pod IP</dt><dd class="mono">${esc(d.ip || '—')}</dd>
        <dt>Host IP</dt><dd class="mono">${esc(d.hostIP || '—')}</dd>
        <dt>Controlled by</dt><dd>${esc(d.owner || '—')}</dd>
        <dt>Service account</dt><dd>${esc(d.serviceAccount || '—')}</dd>
        <dt>QoS</dt><dd>${esc(d.qosClass || '—')}</dd>
      </dl>
    </div>
    <div class="section"><h4>Labels <button class="ghost small" data-copy="labels">Copy</button></h4>${chipList(d.labels, true)}</div>
    <div class="section"><h4>Conditions</h4>${conds || '<span class="muted">none</span>'}</div>
    <div class="section"><h4>Containers</h4>${(d.initContainers || []).map(containerCard).join('')}${(d.containers || []).map(containerCard).join('')}</div>
    <div class="section"><h4>Events</h4>${d.eventsError ? `<div class="muted">${esc(d.eventsError)}</div>` :
      events ? `<table class="list-table"><tbody>${events}</tbody></table>` : '<span class="muted">No recent events</span>'}</div>
    <div class="section"><h4>Annotations</h4>${annots.length ? annots.map(([k, v]) => `<div class="annot"><span style="color:#8fb3ff">${esc(k)}</span>: ${esc(v.length > 300 ? v.slice(0, 300) + '…' : v)}</div>`).join('') : '<span class="muted">none</span>'}</div>`;
}

// ---------- logs ----------
let logAbort = null;
let logLines = [];
let logAutoScroll = true;
let logFilterRe = null;
const MAX_LOG_LINES = 50000;

function fillContainerSelect() {
  const d = state.detail;
  const opts = [...(d.containers || []), ...(d.initContainers || [])];
  $('#logContainer').innerHTML = opts.map((c) => `<option value="${esc(c.name)}">${esc(c.name)}${c.init ? ' (init)' : ''}</option>`).join('');
}

function parseFilter(s) {
  s = s.trim();
  if (!s) return null;
  const m = s.match(/^\/(.+)\/([i]*)$/);
  try { return m ? new RegExp(m[1], m[2] || 'i') : new RegExp(s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'i'); } catch { return null; }
}

function lineClass(l) {
  if (/\b(ERROR|FATAL|PANIC|CRITICAL)\b|"level":"(error|fatal|panic)"|level=(error|fatal)|^panic:/i.test(l)) return 'l err';
  if (/\bWARN(ING)?\b|"level":"warn(ing)?"|level=warn/i.test(l)) return 'l warn';
  return 'l';
}

function renderLine(l) {
  const div = document.createElement('div');
  div.className = lineClass(l);
  if (logFilterRe) {
    const re = new RegExp(logFilterRe.source, logFilterRe.flags.includes('g') ? logFilterRe.flags : logFilterRe.flags + 'g');
    let last = 0, html = '', m;
    while ((m = re.exec(l)) && m[0].length) { html += esc(l.slice(last, m.index)) + '<mark>' + esc(m[0]) + '</mark>'; last = m.index + m[0].length; }
    div.innerHTML = html + esc(l.slice(last));
  } else div.textContent = l;
  return div;
}

function appendLines(lines) {
  const view = $('#logView');
  const frag = document.createDocumentFragment();
  for (const l of lines) {
    logLines.push(l);
    if (!logFilterRe || logFilterRe.test(l)) frag.appendChild(renderLine(l));
  }
  if (logLines.length > MAX_LOG_LINES) {
    const drop = logLines.length - MAX_LOG_LINES;
    logLines.splice(0, drop);
    if (!logFilterRe) for (let i = 0; i < drop && view.firstChild; i++) view.removeChild(view.firstChild);
  }
  view.appendChild(frag);
  if (logAutoScroll) view.scrollTop = view.scrollHeight;
}

function rerenderLogs() {
  const view = $('#logView');
  view.innerHTML = '';
  const frag = document.createDocumentFragment();
  for (const l of logLines) if (!logFilterRe || logFilterRe.test(l)) frag.appendChild(renderLine(l));
  view.appendChild(frag);
  if (logAutoScroll) view.scrollTop = view.scrollHeight;
}

function setLogStatus(text, live = false) {
  const s = $('#logStatus');
  s.textContent = text;
  s.classList.toggle('live', live);
}

function stopLogs() {
  if (logAbort) { logAbort.abort(); logAbort = null; }
}

async function startLogs() {
  stopLogs();
  const sel = state.selected;
  if (!sel || !state.detail) return;
  logLines = [];
  $('#logView').innerHTML = '';
  logAutoScroll = true;
  $('#logJump').classList.add('hidden');
  $('#logView').classList.toggle('wrap', $('#logWrap').checked);

  const container = $('#logContainer').value;
  const previous = $('#logPrevious').checked;
  const follow = $('#logFollow').checked && !previous;
  const q = new URLSearchParams({ container, tail: $('#logTail').value, follow: String(follow), previous: String(previous), timestamps: String($('#logTs').checked) });
  if (state.ep) q.set('ep', state.ep);

  const ctrl = new AbortController();
  logAbort = ctrl;
  setLogStatus('Connecting…');
  let res;
  try {
    res = await api(`${clusterBase()}/pods/${enc(sel.namespace)}/${enc(sel.name)}/logs?${q}`, { raw: true, signal: ctrl.signal });
  } catch (e) {
    if (ctrl.signal.aborted) return;
    setLogStatus('');
    appendLines([`[clustoscope] ${e.message}`]);
    logAbort = null;
    return;
  }
  setLogStatus(follow ? `Streaming ${container}…` : `Loaded ${container}${previous ? ' (previous instance)' : ''}`, follow);
  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let partial = '';
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      partial += decoder.decode(value, { stream: true });
      const parts = partial.split('\n');
      partial = parts.pop();
      if (parts.length) appendLines(parts);
    }
    if (partial) appendLines([partial]);
    if (logAbort === ctrl) {
      setLogStatus(follow ? 'Stream ended (container stopped or connection closed). Click Reload to reconnect.' : `${logLines.length} lines`);
      logAbort = null;
    }
  } catch (e) {
    if (!ctrl.signal.aborted) { setLogStatus('Stream interrupted: ' + e.message); logAbort = null; }
  }
}

function downloadLogs() {
  const sel = state.selected;
  if (!sel) return;
  const blob = new Blob([logLines.join('\n') + '\n'], { type: 'text/plain' });
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = `${sel.name}_${$('#logContainer').value}.log`;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 2000);
}

// ---------- port forwarding ----------
async function startForward(remotePort, localPort) {
  const sel = state.selected, c = state.cluster;
  if (!sel || !c) return;
  try {
    const f = await api('/api/portforwards', {
      method: 'POST',
      body: { project: c.project, location: c.location, cluster: c.name, endpoint: state.ep, namespace: sel.namespace, pod: sel.name, remotePort: Number(remotePort), localPort: Number(localPort) || 0 },
    });
    toast(`Forwarding localhost:${f.localPort} → ${sel.name}:${f.remotePort}`);
    await refreshForwards();
    if (state.tab !== 'forward') setTab('forward');
  } catch (e) {
    toast(e.message, true);
  }
}

async function stopForward(id) {
  try { await api(`/api/portforwards/${enc(id)}`, { method: 'DELETE' }); }
  catch (e) { toast(e.message, true); }
  refreshForwards();
}

async function refreshForwards() {
  try { state.forwards = await api('/api/portforwards'); } catch { return; }
  const n = state.forwards.length;
  const cnt = $('#pfCount');
  cnt.textContent = n;
  cnt.classList.toggle('on', n > 0);
  if (!$('#pfPanel').classList.contains('hidden')) renderForwardPanel();
  const editing = document.activeElement && document.activeElement.tagName === 'INPUT' && $('#tab-forward').contains(document.activeElement);
  if (state.tab === 'forward' && !editing) renderForwardTab();
}

function forwardRow(f, showPod) {
  return `<tr>
    ${showPod ? `<td><div class="mono small">${esc(f.pod)}</div><div class="muted small">${esc(f.namespace)} · ${esc(f.cluster)}</div></td>` : ''}
    <td class="mono"><a href="${esc(f.url)}" target="_blank" rel="noopener">localhost:${f.localPort}</a> → ${f.remotePort}</td>
    <td class="muted small">${f.activeConns} active · ${f.totalConns} total</td>
    <td class="small">${f.lastError ? `<span class="s-err" title="${esc(f.lastError)}">${esc(f.lastError.length > 70 ? f.lastError.slice(0, 70) + '…' : f.lastError)}</span>` : '<span class="s-ok">ok</span>'}</td>
    <td style="text-align:right;white-space:nowrap">
      <button class="small" data-copyurl="${esc(f.url)}">Copy</button>
      <a href="${esc(f.url)}" target="_blank" rel="noopener"><button class="small">Open</button></a>
      <button class="small danger" data-stop="${esc(f.id)}">Stop</button></td></tr>`;
}

function renderForwardPanel() {
  const list = state.forwards;
  $('#pfList').innerHTML = list.length
    ? `<table class="list-table"><thead><tr><th>Pod</th><th>Forward</th><th>Connections</th><th>Status</th><th></th></tr></thead><tbody>${list.map((f) => forwardRow(f, true)).join('')}</tbody></table>`
    : '<div class="empty">No active port forwards. Open a pod and use the Port forward tab.</div>';
}

function renderForwardTab() {
  const d = state.detail, sel = state.selected;
  const pane = $('#tab-forward');
  if (!d || !sel) { pane.innerHTML = '<div class="muted">Loading…</div>'; return; }
  const mine = state.forwards.filter((f) => f.namespace === sel.namespace && f.pod === sel.name && f.cluster === state.cluster.name);
  const ports = [];
  (d.containers || []).forEach((c) => (c.ports || []).forEach((p) => { if (p.protocol === 'TCP') ports.push({ ...p, container: c.name }); }));
  const running = d.phase === 'Running';
  // Keep what the user typed if we re-render while they are editing.
  const typed = {};
  $$('#tab-forward input[data-local]').forEach((i) => { typed[i.dataset.local] = i.value; });
  if ($('#customRemote')) { typed.customR = $('#customRemote').value; typed.customL = $('#customLocal').value; }
  pane.innerHTML = `
    ${running ? '' : `<div class="banner error" style="margin:0 0 12px">Pod is ${esc(d.status)} — port-forward needs a Running pod.</div>`}
    <div class="section"><h4>Container ports</h4>
      ${ports.length ? `<div class="card">${ports.map((p) => `<div class="port-row">
          <span class="mono strong" style="min-width:60px">${p.port}</span>
          <span class="pname">${esc(p.name || '')} <span class="small">(${esc(p.container)})</span></span>
          <span class="spacer"></span>
          <span class="muted small">local</span><input data-local="${p.port}" type="number" min="0" max="65535" value="${esc(typed[p.port] ?? (p.port >= 1024 ? p.port : 0))}" title="0 = pick a free port">
          <button class="primary small" data-start="${p.port}" ${running ? '' : 'disabled'}>Forward</button></div>`).join('')}</div>`
        : '<div class="muted">This pod declares no TCP container ports. Use a custom port below.</div>'}
    </div>
    <div class="section"><h4>Custom port</h4>
      <div class="card"><div class="port-row custom">
        <span class="muted small">pod port</span><input id="customRemote" type="number" min="1" max="65535" placeholder="8080" value="${esc(typed.customR || '')}">
        <span class="muted small">local port</span><input id="customLocal" type="number" min="0" max="65535" placeholder="auto" value="${esc(typed.customL || '')}">
        <span class="spacer"></span>
        <button class="primary small" id="customStart" ${running ? '' : 'disabled'}>Forward</button>
      </div></div>
    </div>
    <div class="section"><h4>Active for this pod</h4>
      ${mine.length ? `<table class="list-table"><tbody>${mine.map((f) => forwardRow(f, false)).join('')}</tbody></table>` : '<span class="muted">None</span>'}
    </div>
    <p class="muted small">Forwards listen on 127.0.0.1 only and stay up until you stop them or quit Clustoscope K3s. Each new local connection opens a fresh tunnel through the cluster’s control plane, like <code>kubectl port-forward</code>.</p>`;
}

// ---------- events ----------
function bind() {
  $('#loginBtn').onclick = startLogin;
  $('#switchAcct').onclick = startLogin;
  $('#loginCancel').onclick = async () => {
    clearInterval(authPoll);
    try { await api('/api/auth/cancel', { method: 'POST' }); } catch { /* ignore */ }
    setLoginWaiting(false);
    try { await checkAuth(); } catch { /* shown by api() */ }
  };

  $('#projectSel').onchange = (e) => selectProject(e.target.value);
  $('#clusterSel').onchange = (e) => selectCluster(state.clusters[Number(e.target.value)]);
  $('#epSel').onchange = (e) => {
    state.ep = e.target.value;
    const c = state.cluster;
    if (!c) return;
    const s = store.get();
    store.set({ endpoints: { ...(s.endpoints || {}), [`${c.project}/${c.location}/${c.name}`]: state.ep } });
    clearPodError();
    closeDrawer();
    loadNamespaces();
  };

  $('#nsList').onclick = (e) => { const li = e.target.closest('li[data-ns]'); if (li) selectNamespace(li.dataset.ns); };
  $('#nsFilter').oninput = renderNamespaces;
  $('#nsFilter').onkeydown = (e) => {
    if (e.key === 'Enter') { const v = e.target.value.trim(); if (v) { e.target.value = ''; selectNamespace(v); } }
  };

  let searchT;
  $('#podSearch').oninput = () => { clearTimeout(searchT); searchT = setTimeout(renderPods, 80); };
  $('#labelSel').onkeydown = (e) => { if (e.key === 'Enter') loadPods(); };
  $('#labelSel').onchange = () => loadPods();
  $('#refreshBtn').onclick = () => loadPods();

  $('#podTable thead').onclick = (e) => {
    const th = e.target.closest('th[data-sort]');
    if (!th) return;
    const k = th.dataset.sort;
    state.sort = { key: k, desc: state.sort.key === k ? !state.sort.desc : false };
    renderPods();
  };
  $('#podTable tbody').onclick = (e) => {
    const chip = e.target.closest('.chip[data-label]');
    if (chip) { e.stopPropagation(); addLabelFilter(chip.dataset.label); return; }
    const tr = e.target.closest('tr[data-name]');
    if (tr) openPod(tr.dataset.ns, tr.dataset.name);
  };

  $('#drawerClose').onclick = closeDrawer;
  $$('.tabs button').forEach((b) => { b.onclick = () => setTab(b.dataset.tab); });

  $('#tab-overview').onclick = (e) => {
    const t = e.target.closest('button, .chip[data-label]');
    if (!t) return;
    if (t.dataset.label) { addLabelFilter(t.dataset.label); return; }
    if (t.dataset.copy === 'labels') {
      const txt = Object.entries(state.detail.labels || {}).map(([k, v]) => `${k}=${v}`).join(',');
      navigator.clipboard.writeText(txt).then(() => toast('Labels copied as selector'));
    }
    if (t.dataset.logs || t.dataset.prevlogs) {
      $('#logContainer').value = t.dataset.logs || t.dataset.prevlogs;
      $('#logPrevious').checked = !!t.dataset.prevlogs;
      stopLogs();
      setTab('logs');
    }
    if (t.dataset.fwd) { setTab('forward'); }
  };

  $('#tab-forward').onclick = (e) => {
    const b = e.target.closest('button');
    if (!b) return;
    if (b.dataset.start) {
      const local = $(`#tab-forward input[data-local="${b.dataset.start}"]`).value;
      startForward(b.dataset.start, local);
    } else if (b.id === 'customStart') {
      const r = $('#customRemote').value;
      if (!r) { toast('Enter the pod port', true); return; }
      startForward(r, $('#customLocal').value);
    }
  };

  const fwdActions = (e) => {
    const b = e.target.closest('button');
    if (!b) return;
    if (b.dataset.stop) stopForward(b.dataset.stop);
    if (b.dataset.copyurl) navigator.clipboard.writeText(b.dataset.copyurl).then(() => toast('Copied ' + b.dataset.copyurl));
  };
  $('#tab-forward').addEventListener('click', fwdActions);
  $('#pfList').onclick = fwdActions;
  $('#pfBadge').onclick = () => { $('#pfPanel').classList.remove('hidden'); refreshForwards(); renderForwardPanel(); };
  $('#pfClose').onclick = () => $('#pfPanel').classList.add('hidden');
  $('#pfPanel').onclick = (e) => { if (e.target.id === 'pfPanel') $('#pfPanel').classList.add('hidden'); };

  // logs
  ['#logContainer', '#logTail', '#logFollow', '#logPrevious', '#logTs'].forEach((s) => { $(s).onchange = startLogs; });
  $('#logWrap').onchange = (e) => $('#logView').classList.toggle('wrap', e.target.checked);
  $('#logReload').onclick = startLogs;
  $('#logClear').onclick = () => { logLines = []; $('#logView').innerHTML = ''; };
  $('#logDownload').onclick = downloadLogs;
  let filterT;
  $('#logFilter').oninput = (e) => { clearTimeout(filterT); filterT = setTimeout(() => { logFilterRe = parseFilter(e.target.value); rerenderLogs(); }, 120); };
  $('#logView').onscroll = () => {
    const v = $('#logView');
    logAutoScroll = v.scrollHeight - v.scrollTop - v.clientHeight < 40;
    $('#logJump').classList.toggle('hidden', logAutoScroll);
  };
  $('#logJump').onclick = () => { const v = $('#logView'); v.scrollTop = v.scrollHeight; logAutoScroll = true; $('#logJump').classList.add('hidden'); };

  document.addEventListener('keydown', (e) => {
    const typing = /^(INPUT|SELECT|TEXTAREA)$/.test(document.activeElement.tagName);
    if (e.key === 'Escape') {
      if (!$('#pfPanel').classList.contains('hidden')) $('#pfPanel').classList.add('hidden');
      else if (state.selected) closeDrawer();
    } else if (!typing && e.key === '/') { e.preventDefault(); $('#podSearch').focus(); }
    else if (!typing && (e.key === 'r' || e.key === 'R')) loadPods();
  });
}

// ---------- timers ----------
setInterval(() => {
  if (document.hidden || !state.authed || !$('#autoRefresh').checked) return;
  loadPods(true);
  if (state.selected && state.tab === 'overview') loadDetail();
}, 5000);
setInterval(() => { if (!document.hidden && state.authed) refreshForwards(); }, 4000);
// Re-check the Google session every minute so expiry shows the sign-in screen promptly.
setInterval(async () => {
  if (!state.authed || document.hidden) return;
  try { const st = await api('/api/auth/status'); if (!st.authenticated && !st.loginInProgress) showLogin({ expired: true }); } catch { /* handled in api() */ }
}, 60000);

// ---------- boot ----------
(async function boot() {
  bind();
  try {
    const meta = await api('/api/meta');
    $('#demoTag').classList.toggle('hidden', !meta.demo);
    document.title = 'Clustoscope K3s' + (meta.demo ? ' (demo)' : '');
  } catch { return; }
  renderPods();
  try { await checkAuth(); } catch (e) { toast(e.message, true); }
  refreshForwards();
})();
