const API_BASE = document.querySelector('meta[name="mockway-api-base"]')?.content || '/_admin';

const state = {
  status: null,
  routes: [],
  scenarios: [],
  events: [],
  selectedEventId: null,
  layerFilter: '',
  modeFilter: '',
  eventTypeFilter: '',
  feedPaused: false,
  editingRouteId: null,
  editingOriginal: null,
  editingChain: [],
  activeSubtab: 'form',
  formDirty: false,
  sse: null,
};

const ROUTE_TEMPLATES = {
  json: {
    id: 'orders-create',
    name: 'Create order (JSON mock)',
    mode: 'mock',
    tags: ['orders'],
    match: { method: 'POST', path: '/v1/orders/:customerId', headers: { 'x-api-key': '*' } },
    response: {
      status: 201,
      delay: '50ms',
      headers: { 'content-type': 'application/json' },
      body_type: 'json',
      body: JSON.stringify({ order_id: 'ord_{{random_id}}', customer_id: '{{req.params.customerId}}', status: 'CREATED', created_at: '{{now}}' }, null, 2),
    },
  },
  contract: {
    id: 'orders-strict',
    name: 'Create order (strict contract)',
    mode: 'mock',
    tags: ['orders', 'contract'],
    match: { method: 'POST', path: '/v1/orders' },
    request: {
      validate: 'strict',
      error_status: 422,
      headers: { 'x-api-key': { type: 'string', required: true, min_length: 8 } },
      body: {
        amount: { type: 'integer', required: true, min: 1 },
        currency: { type: 'string', required: true, enum: ['USD', 'BRL', 'EUR'] },
        'customer.email': { type: 'string', required: true, format: 'email' },
      },
    },
    response: {
      status: 201,
      headers: { 'content-type': 'application/json' },
      body_type: 'json',
      body: JSON.stringify({ order_id: 'ord_{{random_id}}', amount: 0, status: 'VALIDATED' }, null, 2),
    },
  },
  chain: {
    id: 'payments-async-hook',
    name: 'Payment with async webhook chain',
    mode: 'mock',
    tags: ['payments', 'webhooks'],
    match: { method: 'POST', path: '/v1/payments' },
    response: {
      status: 202,
      headers: { 'content-type': 'application/json' },
      body_type: 'json',
      body: JSON.stringify({ payment_id: 'pay_{{random_id}}', status: 'PENDING' }, null, 2),
    },
    chain: [
      {
        id: 'notify',
        name: 'Send payment.approved webhook',
        delay: '500ms',
        method: 'POST',
        url: '{{default req.body.callback_url "http://localhost:8080/webhooks"}}',
        auth: { type: 'bearer', token: '{{env.WEBHOOK_TOKEN}}' },
        body_type: 'json',
        body: JSON.stringify({ event: 'payment.approved', payment_id: '{{res.body.payment_id}}', trace_id: '{{trace.id}}' }, null, 2),
      },
    ],
  },
  proxy: {
    id: 'legacy-proxy',
    name: 'Forward /legacy/* to upstream',
    mode: 'proxy',
    tags: ['proxy'],
    proxy: { target: 'https://api-dev.example.local', strip_prefix: '/legacy', preserve_host: false },
    match: { method: 'ANY', path: '/legacy/*' },
    response: { status: 200 },
  },
  sse: {
    id: 'events-stream-sse',
    name: 'Order status SSE stream',
    mode: 'sse',
    tags: ['sse', 'streaming'],
    match: { method: 'GET', path: '/v1/orders/:id/events' },
    stream: {
      heartbeat: '15s',
      loop: false,
      events: [
        { event: 'order.pending', id: '{{uuid}}', delay: '50ms', type: 'json', data: { order_id: '{{req.params.id}}', status: 'PENDING' } },
        { event: 'order.completed', id: '{{uuid}}', delay: '200ms', type: 'json', data: { order_id: '{{req.params.id}}', status: 'COMPLETED', at: '{{now}}' } },
      ],
    },
    response: { status: 200 },
  },
  ws: {
    id: 'realtime-room-ws',
    name: 'Realtime WebSocket room',
    mode: 'ws',
    tags: ['ws', 'streaming'],
    match: { method: 'GET', path: '/v1/ws/:room' },
    stream: {
      heartbeat: '20s',
      on_connect: [{ delay: '20ms', type: 'json', data: { event: 'joined', room: '{{req.params.room}}' } }],
      on_message: [
        { when: 'msg.body.type == "ping"', type: 'json', data: { type: 'pong', at: '{{now}}' } },
        { when: 'msg.raw startsWith "echo:"', echo: true },
      ],
    },
    response: { status: 101 },
  },
};

const $ = (sel) => document.querySelector(sel);
const $$ = (sel) => Array.from(document.querySelectorAll(sel));

function showAuthModal(msg = '') {
  if (state.sse) {
    state.sse.close();
    state.sse = null;
  }
  const badge = $('#sse-badge');
  badge.textContent = 'Locked';
  badge.className = 'pill pill-warn';
  const errEl = $('#auth-error');
  if (msg) {
    errEl.textContent = msg;
    errEl.classList.remove('hidden');
  } else {
    errEl.classList.add('hidden');
  }
  $('#auth-backdrop').classList.remove('hidden');
  setTimeout(() => $('#auth-token-input')?.focus(), 20);
}

function hideAuthModal() {
  $('#auth-backdrop').classList.add('hidden');
  $('#auth-error').classList.add('hidden');
  $('#auth-token-input').value = '';
}

async function api(path, opts = {}) {
  const res = await fetch(`${API_BASE}${path}`, { credentials: 'same-origin', ...opts });
  const ct = res.headers.get('content-type') || '';
  const data = ct.includes('application/json') ? await res.json() : await res.text();
  if (!res.ok) {
    const msg = data?.error?.message || (typeof data === 'string' ? data : res.statusText);
    const err = new Error(msg);
    err.status = res.status;
    err.details = data?.error?.details;
    if (res.status === 401 && path !== '/auth/login') {
      showAuthModal();
    }
    throw err;
  }
  return data;
}

function toast(msg) {
  const el = $('#toast');
  el.textContent = msg;
  el.classList.remove('hidden');
  clearTimeout(toast._t);
  toast._t = setTimeout(() => el.classList.add('hidden'), 2600);
}

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

function prettyBody(raw) {
  if (!raw) return '(empty)';
  try { return JSON.stringify(JSON.parse(raw), null, 2); } catch { return raw; }
}

function statusClass(code) {
  if (code >= 500) return 'status-5xx';
  if (code >= 400) return 'status-4xx';
  return 'status-2xx';
}

// --- Data Loading ---

async function refreshAll() {
  const [status, routesData, scenariosData, eventsData] = await Promise.all([
    api('/status'),
    api('/routes'),
    api('/scenarios'),
    api('/events?limit=200'),
  ]);
  state.status = status;
  state.routes = routesData.routes || [];
  state.scenarios = scenariosData.scenarios || [];
  state.events = eventsData.events || [];
  renderHeader();
  renderRoutes();
  renderScenarios();
  renderEvents();
}

function renderHeader() {
  const s = state.status;
  if (!s) return;

  const sel = $('#scenario-select');
  sel.innerHTML = `<option value="">Default</option>` +
    state.scenarios.map((sc) => `<option value="${esc(sc.name)}" ${sc.name === s.active_scenario ? 'selected' : ''}>${esc(sc.name)} (${esc(sc.source)})</option>`).join('');

  const fbBtn = $('#fallback-toggle');
  const enabled = !!s.fallback_proxy?.enabled;
  fbBtn.textContent = enabled ? 'ON' : 'OFF';
  fbBtn.classList.toggle('btn-active', enabled);
  if (document.activeElement !== $('#fallback-target')) {
    $('#fallback-target').value = s.fallback_proxy?.target || '';
  }

  const rtCount = (s.routes?.overridden || 0) + (s.routes?.runtime || 0);
  $('#runtime-badge').textContent = `${rtCount} runtime`;
  const sdb = $('#statedb-badge');
  if (sdb) {
    sdb.classList.toggle('hidden', !s.state_db?.enabled);
    if (s.state_db?.path) sdb.title = `SQLite state DB: ${s.state_db.path}`;
  }
  const gitBadge = $('#gitsync-badge');
  const reloadBtn = $('#btn-reload');
  if (gitBadge) {
    const gs = s.git_sync;
    const enabled = !!gs?.enabled;
    gitBadge.classList.toggle('hidden', !enabled);
    if (enabled) {
      const ref = gs.ref || 'HEAD';
      const sha = gs.commit ? `@${gs.commit.slice(0, 7)}` : '';
      gitBadge.textContent = `Git: ${ref}${sha}`;
      gitBadge.className = gs.last_error ? 'pill pill-warn' : 'pill pill-ok';
      gitBadge.title = gs.last_error
        ? `Git sync error: ${gs.last_error}`
        : `Repo: ${gs.repo}${gs.sub_path ? ' (' + gs.sub_path + ')' : ''}${gs.last_synced_at ? ' · Synced: ' + gs.last_synced_at : ''}`;
      if (reloadBtn) reloadBtn.textContent = 'Sync & Reload';
    } else if (reloadBtn) {
      reloadBtn.textContent = 'Reload .md';
    }
  }
  $('#btn-logout').classList.toggle('hidden', !s.auth_enabled);
  $('#tab-routes-count').textContent = state.routes.length;
  $('#tab-scenarios-count').textContent = state.scenarios.length;
  $('#tab-events-count').textContent = state.events.length;
}

// --- Routes Tab ---

function renderRoutes() {
  const q = ($('#route-search').value || '').toLowerCase();
  const filtered = state.routes.filter((r) => {
    if (state.layerFilter && r.layer !== state.layerFilter) return false;
    if (state.modeFilter && r.mode !== state.modeFilter) return false;
    if (q) {
      const hay = `${r.id} ${r.name} ${r.match?.path || ''} ${(r.tags || []).join(' ')}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });

  const list = $('#routes-list');
  if (filtered.length === 0) {
    if (state.routes.length === 0) {
      list.innerHTML = `
        <div class="empty-onboarding">
          <h3>No mock routes loaded yet</h3>
          <p class="muted">You are running in pure runtime mode (no <code>--mocks</code> directory). Pick a quick start below:</p>
          <div class="empty-onboarding-actions">
            <button class="btn btn-primary btn-sm" data-onboard="new-json">+ Create JSON Mock</button>
            <button class="btn btn-sm" data-onboard="new-chain">+ Create Webhook Chain</button>
            <button class="btn btn-sm" data-onboard="upload-scenario">Upload Scenario (.md / .zip)</button>
            <button class="btn btn-sm" data-onboard="help">? Open DSL Cheat Sheet</button>
          </div>
        </div>`;
      return;
    }
    list.innerHTML = `<div class="empty-state">No routes match the current filter. Click <b>+ New Route</b> to add one at runtime.</div>`;
    return;
  }

  list.innerHTML = filtered.map((r) => {
    const method = r.match?.method || 'GET';
    const badges = [];
    badges.push(`<span class="badge badge-${esc(r.layer)}">${esc(r.layer)}${r.scenario ? ': ' + esc(r.scenario) : ''}</span>`);
    if (r.mode === 'mock') badges.push(`<span class="badge badge-default">${r.response_status || 200}${r.response_delay ? ' · ' + esc(r.response_delay) : ''}</span>`);
    if (r.mode === 'sse') badges.push(`<span class="badge badge-stream">SSE</span>`);
    if (r.mode === 'ws') badges.push(`<span class="badge badge-stream">WS</span>`);
    if (r.has_request_contract) badges.push(`<span class="badge ${r.validate_mode === 'strict' ? 'badge-overridden' : 'badge-default'}">contract:${esc(r.validate_mode || 'warn')}</span>`);
    if (r.has_chain) badges.push(`<span class="badge badge-runtime">Chain (${r.chain_steps})</span>`);
    if (r.remaining_times > 0) badges.push(`<span class="badge badge-overridden">times: ${r.remaining_times}</span>`);
    if (r.ttl) badges.push(`<span class="badge badge-overridden">ttl: ${esc(r.ttl)}</span>`);

    const sub = [];
    if (r.name && r.name !== r.id) sub.push(esc(r.name));
    if (r.priority) sub.push(`prio ${r.priority}`);
    if (r.match?.when) sub.push(`<code>when: ${esc(r.match.when)}</code>`);

    return `
      <div class="route-row" data-id="${esc(r.id)}">
        <div class="route-main">
          <div class="route-top">
            <span class="method m-${esc(method)}">${esc(method)}</span>
            <span class="route-path">${esc(r.match?.path || '')}</span>
            ${badges.join('')}
          </div>
          <div class="route-meta">
            <span><code>${esc(r.id)}</code></span>
            ${sub.length ? '<span>·</span>' + sub.join(' <span>·</span> ') : ''}
          </div>
        </div>
        <div class="route-controls">
          <div class="mode-switch">
            <button data-act="mode" data-mode="mock" class="${r.mode === 'mock' ? 'active-mock' : ''}">Mock</button>
            <button data-act="mode" data-mode="proxy" class="${r.mode === 'proxy' ? 'active-proxy' : ''}">Proxy</button>
            <button data-act="mode" data-mode="off" class="${r.mode === 'off' ? 'active-off' : ''}">Off</button>
          </div>
          <button class="btn btn-xs" data-act="edit">Edit</button>
          <button class="btn btn-xs" data-act="flow">Flow</button>
          ${r.has_chain ? '<button class="btn btn-xs" data-act="trigger">Trigger</button>' : ''}
          ${r.layer === 'overridden' ? '<button class="btn btn-xs btn-danger" data-act="revert">Revert</button>' : ''}
          ${r.layer === 'runtime' ? '<button class="btn btn-xs btn-danger" data-act="delete">Delete</button>' : ''}
          <button class="btn btn-xs" data-act="copy-curl">Copy curl</button>
          <button class="btn btn-xs" data-act="export">Copy .md</button>
          <button class="btn btn-xs" data-act="export-hurl">Copy .hurl</button>
        </div>
      </div>`;
  }).join('');
}

// --- Scenarios Tab ---

function renderScenarios() {
  const grid = $('#scenarios-grid');
  if (state.scenarios.length === 0) {
    grid.innerHTML = `<div class="empty-state">No scenarios loaded yet. Create runtime overrides and save them as a scenario, or add subfolders under <code>mocks/scenarios/</code>.</div>`;
    return;
  }

  grid.innerHTML = state.scenarios.map((sc) => `
    <div class="scenario-card ${sc.active ? 'active-card' : ''}" data-scenario="${esc(sc.name)}">
      <div class="scenario-card-head">
        <span class="scenario-title">${esc(sc.name)}</span>
        <div>
          <span class="badge ${sc.source === 'disk' ? 'badge-default' : 'badge-runtime'}">${sc.source === 'disk' ? 'repo' : 'runtime'}</span>
          ${sc.active ? '<span class="badge badge-scenario">ACTIVE</span>' : ''}
        </div>
      </div>
      <div class="muted">${sc.routes_count} route(s): ${(sc.route_ids || []).map((id) => `<code>${esc(id)}</code>`).join(', ') || 'none'}</div>
      <div class="code-copy">
        <span>X-Mock-Scenario: ${esc(sc.name)}</span>
        <button class="btn btn-xs" data-sc-act="copy-hdr">Copy</button>
      </div>
      <div class="route-controls">
        ${sc.active
          ? '<button class="btn btn-sm" data-sc-act="deactivate">Deactivate</button>'
          : '<button class="btn btn-primary btn-sm" data-sc-act="activate">Activate Globally</button>'}
        <button class="btn btn-sm" data-sc-act="export-zip">Download .zip</button>
        <button class="btn btn-sm" data-sc-act="export">Copy .md</button>
        ${sc.source === 'runtime' ? '<button class="btn btn-sm btn-danger" data-sc-act="delete">Delete</button>' : ''}
      </div>
    </div>
  `).join('');
}

// --- Inspector & Logs Tab ---

function renderEvents() {
  const q = ($('#event-search').value || '').toLowerCase();
  const statusFilter = $('#event-status-filter').value;

  const filtered = state.events.filter((ev) => {
    if (state.eventTypeFilter && ev.type !== state.eventTypeFilter) return false;
    if (ev.type === 'traffic') {
      if (statusFilter) {
        const c = ev.response?.status || 0;
        if (statusFilter === '2xx' && (c < 200 || c >= 300)) return false;
        if (statusFilter === '4xx' && (c < 400 || c >= 500)) return false;
        if (statusFilter === '5xx' && (c < 500 || c >= 600)) return false;
      }
      if (q) {
        const hay = `${ev.request?.path || ''} ${ev.route_id || ''} ${ev.trace_id || ''} ${ev.id || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
    } else if (ev.type === 'audit') {
      if (statusFilter) return false;
      if (q) {
        const hay = `${ev.action || ''} ${ev.target_id || ''} ${ev.summary || ''} ${ev.trace_id || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
    }
    return true;
  });

  const feed = $('#events-feed');
  if (filtered.length === 0) {
    feed.innerHTML = `<div class="empty-state">Waiting for traffic or audit events...</div>`;
    return;
  }

  feed.innerHTML = filtered.map((ev) => {
    const t = new Date(ev.timestamp).toLocaleTimeString('en-US', { hour12: false });
    const sel = ev.id === state.selectedEventId ? 'selected' : '';
    if (ev.type === 'audit') {
      return `
        <div class="event-row ${sel}" data-ev-id="${esc(ev.id)}">
          <div class="event-row-top">
            <span><span class="badge badge-audit">AUDIT</span> <strong>${esc(ev.action)}</strong></span>
            <span class="muted">${t}</span>
          </div>
          <div class="muted">${esc(ev.summary)}</div>
        </div>`;
    }
    const status = ev.response?.status || 0;
    const valBadge = ev.validation
      ? `<span class="badge ${ev.validation.valid ? 'badge-stream' : (ev.validation.mode === 'strict' ? 'badge-invalid' : 'badge-overridden')}">${ev.validation.valid ? 'valid' : `${esc(ev.validation.mode)}:${(ev.validation.violations || []).length}`}</span>`
      : '';
    const chainBadge = ev.chain_run_id
      ? `<span class="badge ${ev.chain_run?.status === 'failed' ? 'badge-overridden' : 'badge-runtime'}">chain:${esc(ev.chain_run?.status || 'run')}</span>`
      : '';
    return `
      <div class="event-row ${sel}" data-ev-id="${esc(ev.id)}">
        <div class="event-row-top">
          <span>
            <span class="method m-${esc(ev.request?.method)}">${esc(ev.request?.method)}</span>
            <span class="${statusClass(status)}">${status}</span>
            <span class="mono">${esc(ev.request?.path)}</span>
          </span>
          <span class="muted">${ev.latency_ms}ms · ${t}</span>
        </div>
        <div class="route-meta">
          <span class="badge badge-${ev.mode === 'proxy' || ev.mode === 'bypass' ? 'proxy' : (ev.mode === 'sse' || ev.mode === 'ws' ? 'stream' : esc(ev.layer))}">${esc(ev.mode)} · ${esc(ev.layer)}</span>
          ${valBadge}
          ${chainBadge}
          ${ev.trace_id ? `<span class="mono muted">trace:${esc(ev.trace_id.slice(0, 12))}</span>` : ''}
        </div>
      </div>`;
  }).join('');

  if (state.selectedEventId) renderEventDetail(state.selectedEventId);
}

function renderEventDetail(id) {
  const ev = state.events.find((e) => e.id === id);
  const pane = $('#event-detail');
  if (!ev) {
    pane.innerHTML = `<div class="empty-state">Select an event to inspect details.</div>`;
    return;
  }

  if (ev.type === 'audit') {
    pane.innerHTML = `
      <div class="route-top">
        <span class="badge badge-audit">AUDIT</span>
        <strong>${esc(ev.action)}</strong>
      </div>
      <p class="muted">${esc(ev.summary)}</p>
      <div class="route-meta">
        <span>Actor: <code>${esc(ev.actor || 'system')}</code></span>
        ${ev.trace_id ? `<span>Trace: <span class="trace-link" data-filter-trace="${esc(ev.trace_id)}">${esc(ev.trace_id)}</span></span>` : ''}
      </div>
      <h4>Details</h4>
      <pre class="detail-block">${esc(JSON.stringify(ev.details || {}, null, 2))}</pre>`;
    return;
  }

  const stepBadgeClass = (status) => {
    if (status === 'succeeded') return 'badge-scenario';
    if (status === 'reused') return 'badge-reused';
    if (status === 'skipped') return 'badge-default';
    return 'badge-overridden';
  };

  const replayMeta = ev.chain_run?.replayed_from
    ? `<div class="muted" style="margin-bottom:8px">Replayed from <code>${esc(ev.chain_run.replayed_from)}</code>${ev.chain_run.replayed_from_step ? ` starting at step <code>${esc(ev.chain_run.replayed_from_step)}</code>` : ''}</div>`
    : '';

  const chainHtml = ev.chain_run ? `
    <div class="section-header">
      <h4>Chain Timeline (<code>${esc(ev.chain_run.id)}</code> · ${esc(ev.chain_run.status)})</h4>
      <button class="btn btn-xs btn-primary" data-replay-chain="${esc(ev.chain_run.id)}">Replay Chain</button>
    </div>
    ${replayMeta}
    ${(ev.chain_run.steps || []).map((st) => `
      <div class="step-card">
        <div class="step-card-head">
          <span><strong>#${st.index} ${esc(st.name)}</strong> <code>(${esc(st.id)})</code></span>
          <span>
            <span class="badge ${stepBadgeClass(st.status)}">${esc(st.status)}</span>
            ${st.response?.status ? `<span class="${statusClass(st.response.status)}">${st.response.status}</span>` : ''}
            <span class="muted">${st.latency_ms || 0}ms${st.delay_ms ? ` (+${st.delay_ms}ms delay)` : ''}</span>
            <button class="btn btn-xs" data-replay-chain="${esc(ev.chain_run.id)}" data-from-step="${esc(st.id)}" title="Replay chain starting from step #${st.index} (${esc(st.id)}), reusing prior step outputs">Replay from here</button>
          </span>
        </div>
        ${st.span_id ? `<div class="muted mono">span_id: ${esc(st.span_id)} · attempts: ${st.attempts || 0}</div>` : ''}
        ${st.request ? `<div class="muted mono">${esc(st.request.method)} ${esc(st.request.url)}</div>` : ''}
        ${st.error ? `<div class="alert-error" style="margin:6px 0 0">${esc(st.error)}</div>` : ''}
        ${st.request?.body ? `<details><summary class="muted">Request Body</summary><pre class="detail-block">${esc(prettyBody(st.request.body))}</pre></details>` : ''}
        ${st.response?.body ? `<details><summary class="muted">Response Body</summary><pre class="detail-block">${esc(prettyBody(st.response.body))}</pre></details>` : ''}
      </div>`).join('')}
  ` : '';

  pane.innerHTML = `
    <div class="route-row" style="margin-bottom:12px">
      <div>
        <div class="route-top">
          <span class="method m-${esc(ev.request?.method)}">${esc(ev.request?.method)}</span>
          <span class="route-path">${esc(ev.request?.path)}</span>
          <span class="${statusClass(ev.response?.status)}">${ev.response?.status}</span>
          <span class="muted">${ev.latency_ms}ms</span>
        </div>
        <div class="route-meta" style="margin-top:4px">
          <span>event: <code>${esc(ev.id)}</code></span>
          <span>layer: <code>${esc(ev.layer)}</code></span>
          ${ev.route_id ? `<span>route: <code>${esc(ev.route_id)}</code></span>` : ''}
          ${ev.upstream_url ? `<span>upstream: <code>${esc(ev.upstream_url)}</code></span>` : ''}
        </div>
        ${ev.trace_id ? `<div class="route-meta" style="margin-top:4px">
          <span>trace_id: <span class="trace-link" data-filter-trace="${esc(ev.trace_id)}">${esc(ev.trace_id)}</span></span>
          <span>span_id: <code>${esc(ev.span_id)}</code></span>
        </div>` : ''}
      </div>
      <button class="btn btn-primary btn-sm" data-promote-event="${esc(ev.id)}">Save as Mock</button>
    </div>

    <h4>Request Headers</h4>
    <pre class="detail-block">${esc(JSON.stringify(ev.request?.headers || {}, null, 2))}</pre>
    <h4>Request Body ${ev.request?.truncated ? '<span class="badge badge-overridden">truncated</span>' : ''}</h4>
    <pre class="detail-block">${esc(prettyBody(ev.request?.body))}</pre>
    ${ev.validation ? `
      <h4>Contract Validation <span class="badge ${ev.validation.valid ? 'badge-stream' : (ev.validation.mode === 'strict' ? 'badge-invalid' : 'badge-overridden')}">${esc(ev.validation.mode)} · ${ev.validation.valid ? 'passed' : `${(ev.validation.violations || []).length} violation(s)`}</span></h4>
      ${(ev.validation.violations || []).length ? `<pre class="detail-block">${esc(JSON.stringify(ev.validation.violations, null, 2))}</pre>` : '<div class="muted" style="margin-bottom:8px">All ## Request rules satisfied.</div>'}
    ` : ''}

    <h4>Response Headers</h4>
    <pre class="detail-block">${esc(JSON.stringify(ev.response?.headers || {}, null, 2))}</pre>
    <h4>${ev.mode === 'sse' || ev.mode === 'ws' ? 'Stream Transcript' : 'Response Body'} ${ev.response?.truncated ? '<span class="badge badge-overridden">truncated</span>' : ''}</h4>
    <pre class="detail-block">${esc(ev.mode === 'sse' || ev.mode === 'ws' ? (ev.response?.body || '(empty)') : prettyBody(ev.response?.body))}</pre>

    ${chainHtml}
  `;
}

// --- Route Editor Drawer & Visual Flow Diagram ---

function populateFormFromRoute(route, markdown) {
  state.editingChain = JSON.parse(JSON.stringify(route?.chain || []));
  $('#f-id').value = route?.id || '';
  $('#f-name').value = route?.name || '';
  $('#f-mode').value = route?.mode || 'mock';
  $('#f-priority').value = route?.priority || 0;
  $('#f-times').value = route?.times || 0;
  $('#f-ttl').value = route?.ttl || '';
  $('#f-tags').value = (route?.tags || []).join(', ');
  $('#f-method').value = route?.match?.method || 'GET';
  $('#f-path').value = route?.match?.path || '/';
  $('#f-when').value = route?.match?.when || '';
  $('#f-match-headers').value = route?.match?.headers ? JSON.stringify(route.match.headers, null, 2) : '';
  $('#f-req-validate').value = route?.request?.validate || '';
  $('#f-req-error-status').value = route?.request?.error_status || '';
  $('#f-req-headers').value = route?.request?.headers ? JSON.stringify(route.request.headers, null, 2) : '';
  $('#f-req-query').value = route?.request?.query ? JSON.stringify(route.request.query, null, 2) : '';
  $('#f-req-body').value = route?.request?.body ? JSON.stringify(route.request.body, null, 2) : '';
  $('#sec-request-contract').open = !!route?.request;
  $('#f-stream-json').value = route?.stream ? JSON.stringify(route.stream, null, 2) : '';
  $('#sec-stream').open = !!route?.stream || route?.mode === 'sse' || route?.mode === 'ws';
  $('#f-proxy-target').value = route?.proxy?.target || '';
  $('#f-proxy-strip').value = route?.proxy?.strip_prefix || '';
  $('#f-proxy-rewrite').value = route?.proxy?.rewrite_path || '';
  $('#f-proxy-preserve').checked = !!route?.proxy?.preserve_host;
  $('#f-status').value = route?.response?.status || 200;
  $('#f-delay').value = route?.response?.delay || '';
  $('#f-body-type').value = route?.response?.body_type || 'json';
  $('#f-resp-headers').value = route?.response?.headers ? JSON.stringify(route.response.headers, null, 2) : '';
  $('#f-resp-body').value = route?.response?.body || '';
  $('#f-markdown').value = markdown || '';
  renderChainStepsEditor();
}

function openDrawer(route, markdown, original, startSubtab = 'form') {
  state.editingRouteId = route?.id || null;
  state.editingOriginal = original || null;
  state.formDirty = !markdown;

  $('#drawer-title').textContent = route ? `Edit Route: ${route.id}` : 'New Runtime Route';
  $('#drawer-subtitle').textContent = route ? `Layer: ${route.layer} · Source: ${route.source_file || 'runtime'}` : 'Will be created in the Runtime layer — pick a template above or fill the form';
  $('#btn-view-original').classList.toggle('hidden', !original);
  $('#template-bar').classList.toggle('hidden', !!route);
  $('#editor-error').classList.add('hidden');

  populateFormFromRoute(route, markdown);
  switchSubtab(startSubtab);
  $('#drawer-backdrop').classList.remove('hidden');
}

async function syncMarkdownFromForm(force = false) {
  if (!force && !state.formDirty) return;
  try {
    const rt = collectRouteFromForm();
    if (!rt.id) rt.id = 'new-route';
    const res = await api('/routes/preview-markdown', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(rt),
    });
    $('#f-markdown').value = res.markdown || '';
    state.formDirty = false;
  } catch (err) {
    if (force) toast(err.message);
  }
}

function buildCurlCommand(rt) {
  const isSinglePort = API_BASE.includes('/api');
  const dataOrigin = isSinglePort ? window.location.origin : `${window.location.protocol}//${window.location.hostname}:4000`;
  const method = (rt.match?.method || 'GET').toUpperCase() === 'ANY' ? 'GET' : (rt.match?.method || 'GET').toUpperCase();
  const samplePath = (rt.match?.path || '/').replace(/:([a-zA-Z0-9_]+)/g, '$1-demo').replace(/\*$/, 'example');

  const queryParts = [];
  for (const [k, v] of Object.entries(rt.match?.query || {})) {
    queryParts.push(`${encodeURIComponent(k)}=${encodeURIComponent(v === '*' ? 'demo' : v)}`);
  }
  for (const [k, rule] of Object.entries(rt.request?.query || {})) {
    if (!(rt.match?.query && k in rt.match.query)) {
      const val = rule.default ?? (Array.isArray(rule.enum) && rule.enum[0]) ?? 'demo';
      queryParts.push(`${encodeURIComponent(k)}=${encodeURIComponent(String(val))}`);
    }
  }
  const qs = queryParts.length ? `?${queryParts.join('&')}` : '';

  const parts = ['curl'];
  if (rt.mode === 'sse') parts.push('-N');
  parts.push('-X', method, `'${dataOrigin}${samplePath}${qs}'`);

  const headers = {};
  for (const [k, v] of Object.entries(rt.match?.headers || {})) {
    headers[k] = v === '*' ? 'demo-value' : v;
  }
  for (const [k, rule] of Object.entries(rt.request?.headers || {})) {
    if (!(k in headers)) headers[k] = rule.default ? String(rule.default) : 'demo-key-1234';
  }
  if (rt.scenario) headers['X-Mock-Scenario'] = rt.scenario;

  const sampleBody = {};
  for (const [dotPath, rule] of Object.entries(rt.request?.body || {})) {
    const segs = dotPath.split('.');
    let cur = sampleBody;
    for (let i = 0; i < segs.length - 1; i++) {
      if (!cur[segs[i]] || typeof cur[segs[i]] !== 'object') cur[segs[i]] = {};
      cur = cur[segs[i]];
    }
    let val = rule.default ?? (Array.isArray(rule.enum) && rule.enum[0]);
    if (val === undefined) {
      if (rule.type === 'integer') val = rule.min ?? 100;
      else if (rule.type === 'number') val = rule.min ?? 1.5;
      else if (rule.type === 'boolean') val = true;
      else if (rule.type === 'array') val = ['item'];
      else if (rule.type === 'object') val = {};
      else if (rule.format === 'email') val = 'user@example.com';
      else if (rule.format === 'uri') val = 'https://example.com/callback';
      else if (rule.format === 'uuid') val = '550e8400-e29b-41d4-a716-446655440000';
      else val = 'example';
    }
    cur[segs[segs.length - 1]] = val;
  }
  for (const [k, v] of Object.entries(rt.match?.body_json || {})) {
    sampleBody[k] = v;
  }

  if (Object.keys(sampleBody).length > 0 && !Object.keys(headers).some((k) => k.toLowerCase() === 'content-type')) {
    headers['Content-Type'] = 'application/json';
  }
  for (const [k, v] of Object.entries(headers)) {
    parts.push('-H', `'${k}: ${v}'`);
  }
  if (Object.keys(sampleBody).length > 0) {
    parts.push('-d', `'${JSON.stringify(sampleBody)}'`);
  }
  return parts.join(' ');
}

function closeDrawer() {
  $('#drawer-backdrop').classList.add('hidden');
}

function renderChainStepsEditor() {
  const wrap = $('#chain-steps-editor');
  if (state.editingChain.length === 0) {
    wrap.innerHTML = `<div class="muted">No chain steps configured.</div>`;
    return;
  }
  wrap.innerHTML = state.editingChain.map((st, idx) => `
    <div class="chain-step-form" data-step-idx="${idx}">
      <div class="step-card-head">
        <strong>Step #${idx + 1}</strong>
        <button type="button" class="btn btn-xs btn-danger" data-rm-step="${idx}">Remove</button>
      </div>
      <div class="form-grid">
        <label>Step ID <input data-sf="id" value="${esc(st.id || '')}" placeholder="auth" /></label>
        <label class="span-2">Step Name <input data-sf="name" value="${esc(st.name || '')}" placeholder="Fetch OAuth token" /></label>
        <label>Method
          <select data-sf="method">
            ${['POST','GET','PUT','PATCH','DELETE'].map((m) => `<option ${st.method === m ? 'selected' : ''}>${m}</option>`).join('')}
          </select>
        </label>
        <label class="span-2">URL <input data-sf="url" value="${esc(st.url || '')}" placeholder="https://app.local/webhook" /></label>
        <label>Delay <input data-sf="delay" value="${esc(st.delay || '')}" placeholder="500ms" /></label>
        <label class="span-2">When <input data-sf="when" value="${esc(st.when || '')}" placeholder="steps.auth.status == 200" /></label>
        <label>Auth Type
          <select data-sf="auth_type">
            ${['none','bearer','basic','api-key','hmac-sha256','preset'].map((t) => `<option ${(st.auth?.type || 'none') === t ? 'selected' : ''}>${t}</option>`).join('')}
          </select>
        </label>
        <label class="span-2">Auth Token / Preset / Secret <input data-sf="auth_val" value="${esc(st.auth?.token || st.auth?.name || st.auth?.secret || st.auth?.value || '')}" placeholder="{{steps.auth.body.access_token}} or preset name" /></label>
        <label class="checkbox-label span-3"><input type="checkbox" data-sf="continue_on_error" ${st.continue_on_error ? 'checked' : ''} /> Continue chain on error</label>
        <label class="span-3">Body <textarea rows="3" class="mono" data-sf="body">${esc(st.body || '')}</textarea></label>
      </div>
    </div>
  `).join('');
}

function collectRouteFromForm() {
  const parseObj = (txt, label) => {
    const t = (txt || '').trim();
    if (!t) return undefined;
    try { return JSON.parse(t); } catch (e) { throw new Error(`${label} must be valid JSON: ${e.message}`); }
  };

  const steps = $$('.chain-step-form').map((el, idx) => {
    const get = (f) => el.querySelector(`[data-sf="${f}"]`);
    const authType = get('auth_type').value;
    const authVal = get('auth_val').value.trim();
    let auth;
    if (authType === 'bearer') auth = { type: 'bearer', token: authVal };
    else if (authType === 'preset') auth = { type: 'preset', name: authVal };
    else if (authType === 'hmac-sha256') auth = { type: 'hmac-sha256', header: 'X-Webhook-Signature', secret: authVal };
    else if (authType === 'api-key') auth = { type: 'api-key', header: 'X-Api-Key', value: authVal };
    else if (authType === 'basic') auth = { type: 'basic', username: authVal, password: '' };

    return {
      id: get('id').value.trim() || String(idx + 1),
      name: get('name').value.trim(),
      method: get('method').value,
      url: get('url').value.trim(),
      delay: get('delay').value.trim(),
      when: get('when').value.trim(),
      continue_on_error: get('continue_on_error').checked,
      auth,
      body_type: 'json',
      body: get('body').value,
    };
  });

  const proxyTarget = $('#f-proxy-target').value.trim();
  const proxy = proxyTarget || $('#f-proxy-strip').value.trim() || $('#f-proxy-rewrite').value.trim()
    ? {
        target: proxyTarget,
        strip_prefix: $('#f-proxy-strip').value.trim(),
        rewrite_path: $('#f-proxy-rewrite').value.trim(),
        preserve_host: $('#f-proxy-preserve').checked,
      }
    : undefined;

  const reqValidate = $('#f-req-validate').value.trim();
  const reqErrStatus = Number($('#f-req-error-status').value || 0);
  const reqHeaders = parseObj($('#f-req-headers').value, 'Request Header Rules');
  const reqQuery = parseObj($('#f-req-query').value, 'Request Query Rules');
  const reqBody = parseObj($('#f-req-body').value, 'Request Body Rules');
  const request = reqValidate || reqErrStatus || reqHeaders || reqQuery || reqBody
    ? {
        validate: reqValidate || undefined,
        error_status: reqErrStatus || undefined,
        headers: reqHeaders,
        query: reqQuery,
        body: reqBody,
      }
    : undefined;

  const stream = parseObj($('#f-stream-json').value, 'Stream Spec');

  return {
    id: $('#f-id').value.trim(),
    name: $('#f-name').value.trim(),
    mode: $('#f-mode').value,
    priority: Number($('#f-priority').value || 0),
    times: Number($('#f-times').value || 0),
    ttl: $('#f-ttl').value.trim(),
    tags: $('#f-tags').value.split(',').map((t) => t.trim()).filter(Boolean),
    proxy,
    match: {
      method: $('#f-method').value,
      path: $('#f-path').value.trim(),
      headers: parseObj($('#f-match-headers').value, 'Match Headers'),
      when: $('#f-when').value.trim(),
    },
    request,
    response: {
      status: Number($('#f-status').value || 200),
      delay: $('#f-delay').value.trim(),
      headers: parseObj($('#f-resp-headers').value, 'Response Headers'),
      body_type: $('#f-body-type').value,
      body: $('#f-resp-body').value,
    },
    stream,
    chain: steps,
  };
}

function renderFlowDiagram() {
  const el = $('#flow-diagram');
  let rt;
  try { rt = collectRouteFromForm(); } catch (e) {
    el.innerHTML = `<div class="alert-error">${esc(e.message)}</div>`;
    return;
  }

  let html = `
    <div class="flow-node flow-node-req">
      <div class="flow-node-title">
        <span>REQUEST · ${esc(rt.match.method)} ${esc(rt.match.path)}</span>
        <span class="badge badge-default">prio ${rt.priority || 0}</span>
      </div>
      ${rt.match.when ? `<div class="flow-node-sub">when: ${esc(rt.match.when)}</div>` : ''}
      ${rt.match.headers ? `<div class="flow-node-sub">headers: ${esc(JSON.stringify(rt.match.headers))}</div>` : ''}
    </div>`;

  if (rt.request) {
    const ruleCount = Object.keys(rt.request.headers || {}).length + Object.keys(rt.request.query || {}).length + Object.keys(rt.request.body || {}).length;
    html += `
      <div class="flow-edge"><span>contract validation</span><span class="flow-arrow">▼</span></div>
      <div class="flow-node flow-node-contract">
        <div class="flow-node-title">
          <span>CONTRACT · validate=${esc(rt.request.validate || 'warn')}</span>
          <span class="badge badge-overridden">${ruleCount} rule(s)</span>
        </div>
        <div class="flow-node-sub">on strict failure: HTTP ${rt.request.error_status || 400}</div>
      </div>`;
  }

  if (rt.mode === 'sse' || rt.mode === 'ws') {
    const summary = rt.mode === 'sse'
      ? `${(rt.stream?.events || []).length} SSE event(s)${rt.stream?.loop ? ' · loop' : ''}`
      : `${(rt.stream?.on_connect || []).length} on_connect · ${(rt.stream?.on_message || []).length} on_message rule(s)`;
    html += `
      <div class="flow-edge"><span>${rt.mode === 'sse' ? 'text/event-stream' : 'HTTP 101 WebSocket'}</span><span class="flow-arrow">▼</span></div>
      <div class="flow-node flow-node-stream">
        <div class="flow-node-title">
          <span>${rt.mode === 'sse' ? 'SSE STREAM' : 'WEBSOCKET STREAM'}</span>
          ${rt.stream?.heartbeat ? `<span class="badge badge-stream">hb ${esc(rt.stream.heartbeat)}</span>` : ''}
        </div>
        <div class="flow-node-sub">${esc(summary)}</div>
      </div>`;
    el.innerHTML = html;
    return;
  }

  if (rt.mode === 'proxy') {
    html += `
      <div class="flow-edge"><span>reverse proxy + OTEL traceparent</span><span class="flow-arrow">▼</span></div>
      <div class="flow-node flow-node-proxy">
        <div class="flow-node-title"><span>UPSTREAM PROXY</span></div>
        <div class="flow-node-sub">${esc(rt.proxy?.target || state.status?.fallback_proxy?.target || '(no target)')}</div>
      </div>`;
    el.innerHTML = html;
    return;
  }

  html += `
    <div class="flow-edge"><span>${rt.response.delay ? 'delay: ' + esc(rt.response.delay) : 'immediate'}</span><span class="flow-arrow">▼</span></div>
    <div class="flow-node flow-node-res">
      <div class="flow-node-title">
        <span>RESPONSE · HTTP ${rt.response.status}</span>
        <span class="badge badge-default">${esc(rt.response.body_type || 'text')}</span>
      </div>
      <div class="flow-node-sub">${esc((rt.response.body || '(empty)').slice(0, 140))}</div>
    </div>`;

  // Group consecutive steps referencing the same upstream step in `when` as side-by-side branches
  const steps = rt.chain || [];
  let i = 0;
  while (i < steps.length) {
    const refOf = (st) => {
      const m = (st.when || '').match(/\bsteps\.([a-zA-Z0-9_]+)\b/);
      return m ? m[1] : null;
    };
    const r0 = refOf(steps[i]);
    const group = [steps[i]];
    if (r0) {
      while (i + 1 < steps.length && refOf(steps[i + 1]) === r0) {
        i++;
        group.push(steps[i]);
      }
    }

    if (group.length > 1) {
      html += `<div class="flow-edge"><span>conditional branches on steps.${esc(r0)}</span></div>`;
      html += `<div class="flow-branches">` + group.map((st) => `
        <div class="flow-branch-col">
          <div class="flow-edge">
            <span>${st.delay ? '+' + esc(st.delay) + ' · ' : ''}when: ${esc(st.when)}</span>
            <span class="flow-arrow">▼</span>
          </div>
          <div class="flow-node flow-node-step">
            <div class="flow-node-title">
              <span>${esc(st.id || '')} · ${esc(st.name || 'Step')}</span>
              ${st.auth?.type && st.auth.type !== 'none' ? `<span class="badge badge-scenario">${esc(st.auth.type)}</span>` : ''}
            </div>
            <div class="flow-node-sub">${esc(st.method)} ${esc(st.url)}</div>
          </div>
        </div>`).join('') + `</div>`;
    } else {
      const st = group[0];
      const edgeParts = ['async'];
      if (st.delay) edgeParts.push('delay: ' + st.delay);
      if (st.when) edgeParts.push('when: ' + st.when);
      html += `
        <div class="flow-edge"><span>${esc(edgeParts.join(' · '))}</span><span class="flow-arrow">▼</span></div>
        <div class="flow-node flow-node-step">
          <div class="flow-node-title">
            <span>${esc(st.id || '')} · ${esc(st.name || 'Step')}</span>
            ${st.auth?.type && st.auth.type !== 'none' ? `<span class="badge badge-scenario">${esc(st.auth.type)}</span>` : ''}
          </div>
          <div class="flow-node-sub">${esc(st.method)} ${esc(st.url)}</div>
          ${st.continue_on_error ? '<div class="flow-node-sub">continue_on_error: true</div>' : ''}
        </div>`;
    }
    i++;
  }

  el.innerHTML = html;
}

function switchSubtab(name) {
  state.activeSubtab = name;
  $$('.subtab').forEach((b) => b.classList.toggle('active', b.dataset.subtab === name));
  $$('.subpanel').forEach((p) => p.classList.toggle('active', p.id === `subpanel-${name}`));
  if (name === 'flow') renderFlowDiagram();
  if (name === 'markdown') syncMarkdownFromForm(false);
}

// --- SSE Live Stream ---

function connectSSE() {
  if (state.sse) {
    state.sse.close();
    state.sse = null;
  }
  const es = new EventSource(`${API_BASE}/events/stream`, { withCredentials: true });
  state.sse = es;
  const badge = $('#sse-badge');

  es.onopen = () => {
    badge.textContent = 'SSE Live';
    badge.className = 'pill pill-ok';
  };
  es.onerror = () => {
    badge.textContent = 'Reconnecting...';
    badge.className = 'pill pill-warn';
  };

  const pushEvent = (ev) => {
    if (state.feedPaused) return;
    state.events.unshift(ev);
    if (state.events.length > 500) state.events.pop();
    $('#tab-events-count').textContent = state.events.length;
    renderEvents();
  };

  es.addEventListener('traffic', (e) => pushEvent(JSON.parse(e.data)));
  es.addEventListener('audit', (e) => {
    pushEvent(JSON.parse(e.data));
    refreshAll().catch(() => {});
  });

  const handleChainUpdate = (e) => {
    const run = JSON.parse(e.data);
    const parent = state.events.find((ev) => ev.type === 'traffic' && (ev.id === run.event_id || ev.chain_run_id === run.id));
    if (parent) {
      parent.chain_run_id = run.id;
      parent.chain_run = run;
      renderEvents();
    }
  };
  es.addEventListener('chain.step', handleChainUpdate);
  es.addEventListener('chain.run', handleChainUpdate);
}

// --- Event Listeners ---

$$('.tab').forEach((btn) => btn.addEventListener('click', () => {
  $$('.tab').forEach((t) => t.classList.toggle('active', t === btn));
  $$('.panel').forEach((p) => p.classList.toggle('active', p.id === `panel-${btn.dataset.tab}`));
}));

$$('.subtab').forEach((btn) => btn.addEventListener('click', () => switchSubtab(btn.dataset.subtab)));

$('#layer-chips').addEventListener('click', (e) => {
  const btn = e.target.closest('.chip');
  if (!btn) return;
  state.layerFilter = btn.dataset.layer;
  $$('#layer-chips .chip').forEach((c) => c.classList.toggle('active', c === btn));
  renderRoutes();
});

$('#mode-chips').addEventListener('click', (e) => {
  const btn = e.target.closest('.chip');
  if (!btn) return;
  state.modeFilter = btn.dataset.mode;
  $$('#mode-chips .chip').forEach((c) => c.classList.toggle('active', c === btn));
  renderRoutes();
});

$('#event-type-chips').addEventListener('click', (e) => {
  const btn = e.target.closest('.chip');
  if (!btn) return;
  state.eventTypeFilter = btn.dataset.etype;
  $$('#event-type-chips .chip').forEach((c) => c.classList.toggle('active', c === btn));
  renderEvents();
});

$('#route-search').addEventListener('input', renderRoutes);
$('#event-search').addEventListener('input', renderEvents);
$('#event-status-filter').addEventListener('change', renderEvents);

$('#scenario-select').addEventListener('change', async (e) => {
  const name = e.target.value;
  try {
    if (!name) await api('/scenarios/deactivate', { method: 'POST' });
    else await api(`/scenarios/${encodeURIComponent(name)}/activate`, { method: 'POST' });
    toast(name ? `Scenario "${name}" activated` : 'Returned to Default');
    await refreshAll();
  } catch (err) { toast(err.message); }
});

$('#fallback-toggle').addEventListener('click', async () => {
  const next = !state.status?.fallback_proxy?.enabled;
  try {
    await api('/config/fallback-proxy', {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ enabled: next, target: $('#fallback-target').value.trim() }),
    });
    toast(`Fallback proxy ${next ? 'enabled' : 'disabled'}`);
    await refreshAll();
  } catch (err) { toast(err.message); }
});

$('#fallback-save').addEventListener('click', async () => {
  try {
    await api('/config/fallback-proxy', {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ target: $('#fallback-target').value.trim() }),
    });
    toast('Fallback proxy target updated');
    await refreshAll();
  } catch (err) { toast(err.message); }
});

$('#btn-reset').addEventListener('click', async () => {
  if (!confirm('Reset all runtime overrides and return to repository defaults?')) return;
  try {
    await api('/runtime/reset', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ deactivate_scenario: true }) });
    toast('Runtime state reset');
    await refreshAll();
  } catch (err) { toast(err.message); }
});

$('#btn-reload').addEventListener('click', async () => {
  try {
    const res = await api('/reload', { method: 'POST' });
    toast(`Reloaded ${res.default_routes} default routes`);
    await refreshAll();
  } catch (err) { toast(`Reload failed: ${err.message}`); }
});

$('#btn-export-openapi')?.addEventListener('click', async () => {
  try {
    const res = await fetch(`${API_BASE}/export/openapi?format=yaml&include_scenarios=true`, { credentials: 'same-origin' });
    if (res.status === 401) {
      showAuthModal();
      return;
    }
    if (!res.ok) throw new Error(`Export failed (${res.status})`);
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = 'mockway-openapi-3.1.yaml';
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
    toast('Downloaded mockway-openapi-3.1.yaml');
  } catch (err) { toast(err.message); }
});

$('#btn-new-route').addEventListener('click', () => openDrawer(null, '', null, 'form'));
$('#btn-close-drawer').addEventListener('click', closeDrawer);

$('#btn-help')?.addEventListener('click', () => $('#help-backdrop').classList.remove('hidden'));
$('#btn-close-help')?.addEventListener('click', () => $('#help-backdrop').classList.add('hidden'));

$('#subpanel-form')?.addEventListener('input', () => { state.formDirty = true; });
$('#subpanel-form')?.addEventListener('change', () => { state.formDirty = true; });
$('#btn-sync-md')?.addEventListener('click', () => syncMarkdownFromForm(true));

$('#template-bar')?.addEventListener('click', async (e) => {
  const btn = e.target.closest('[data-tpl]');
  if (!btn) return;
  const tpl = ROUTE_TEMPLATES[btn.dataset.tpl];
  if (!tpl) return;
  populateFormFromRoute(tpl, '');
  state.formDirty = true;
  await syncMarkdownFromForm(true);
  if (state.activeSubtab === 'flow') renderFlowDiagram();
  toast(`Loaded "${btn.textContent.trim()}" template`);
});

$('#btn-add-step').addEventListener('click', () => {
  state.editingChain.push({ id: `step_${state.editingChain.length + 1}`, name: 'Webhook step', method: 'POST', url: '', delay: '', when: '' });
  renderChainStepsEditor();
});

$('#chain-steps-editor').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-rm-step]');
  if (!btn) return;
  state.editingChain.splice(Number(btn.dataset.rmStep), 1);
  renderChainStepsEditor();
});

$('#btn-format-json').addEventListener('click', () => {
  const ta = $('#f-resp-body');
  try { ta.value = JSON.stringify(JSON.parse(ta.value), null, 2); }
  catch { toast('Body contains templates or invalid JSON — could not auto-format'); }
});

$('#btn-view-original').addEventListener('click', () => {
  if (!state.editingOriginal) return;
  alert(JSON.stringify(state.editingOriginal, null, 2));
});

$('#btn-save-route').addEventListener('click', async () => {
  const errBox = $('#editor-error');
  errBox.classList.add('hidden');
  try {
    if (state.activeSubtab === 'markdown') {
      const md = $('#f-markdown').value;
      const target = state.editingRouteId ? `/routes/${state.editingRouteId}` : '/routes';
      const method = state.editingRouteId ? 'PUT' : 'POST';
      await api(target, { method, headers: { 'Content-Type': 'text/markdown' }, body: md });
    } else {
      const rt = collectRouteFromForm();
      const target = state.editingRouteId ? `/routes/${state.editingRouteId}` : '/routes';
      const method = state.editingRouteId ? 'PUT' : 'POST';
      await api(target, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(rt) });
    }
    closeDrawer();
    toast('Route saved to runtime');
    await refreshAll();
  } catch (err) {
    errBox.textContent = err.message;
    errBox.classList.remove('hidden');
  }
});

$('#routes-list').addEventListener('click', async (e) => {
  const ob = e.target.closest('[data-onboard]');
  if (ob) {
    const act = ob.dataset.onboard;
    if (act === 'new-json') {
      openDrawer(null, '', null, 'form');
      populateFormFromRoute(ROUTE_TEMPLATES.json, '');
      state.formDirty = true;
      await syncMarkdownFromForm(true);
    } else if (act === 'new-chain') {
      openDrawer(null, '', null, 'form');
      populateFormFromRoute(ROUTE_TEMPLATES.chain, '');
      state.formDirty = true;
      await syncMarkdownFromForm(true);
    } else if (act === 'upload-scenario') {
      $('#btn-upload-scenario').click();
    } else if (act === 'help') {
      $('#help-backdrop').classList.remove('hidden');
    }
    return;
  }

  const btn = e.target.closest('[data-act]');
  if (!btn) return;
  const row = btn.closest('.route-row');
  const id = row.dataset.id;
  const act = btn.dataset.act;

  try {
    if (act === 'mode') {
      await api(`/routes/${id}/mode`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ mode: btn.dataset.mode }),
      });
      toast(`Route "${id}" switched to ${btn.dataset.mode}`);
      await refreshAll();
    } else if (act === 'edit' || act === 'flow') {
      const detail = await api(`/routes/${id}`);
      openDrawer(detail.route, detail.markdown, detail.original, act === 'flow' ? 'flow' : 'form');
    } else if (act === 'revert') {
      await api(`/routes/${id}/revert`, { method: 'POST' });
      toast(`Reverted "${id}" to baseline`);
      await refreshAll();
    } else if (act === 'delete') {
      await api(`/routes/${id}`, { method: 'DELETE' });
      toast(`Deleted runtime route "${id}"`);
      await refreshAll();
    } else if (act === 'copy-curl') {
      const detail = await api(`/routes/${id}`);
      const cmd = buildCurlCommand(detail.route);
      await navigator.clipboard.writeText(cmd);
      toast(`Copied curl for "${id}" to clipboard`);
    } else if (act === 'export') {
      const md = await api(`/routes/${id}/export`);
      await navigator.clipboard.writeText(md);
      toast(`Copied "${id}.md" to clipboard`);
    } else if (act === 'export-hurl') {
      const txt = await api(`/export/hurl?route=${encodeURIComponent(id)}`);
      await navigator.clipboard.writeText(txt);
      toast(`Copied "${id}.hurl" to clipboard`);
    } else if (act === 'trigger') {
      const res = await api(`/routes/${id}/trigger-chain`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
      toast(`Chain triggered (${res.chain_run_id})`);
    }
  } catch (err) { toast(err.message); }
});

$('#scenarios-grid').addEventListener('click', async (e) => {
  const btn = e.target.closest('[data-sc-act]');
  if (!btn) return;
  const name = btn.closest('.scenario-card').dataset.scenario;
  const act = btn.dataset.scAct;
  try {
    if (act === 'activate') {
      await api(`/scenarios/${encodeURIComponent(name)}/activate`, { method: 'POST' });
      toast(`Scenario "${name}" activated`);
      await refreshAll();
    } else if (act === 'deactivate') {
      await api('/scenarios/deactivate', { method: 'POST' });
      toast('Returned to Default');
      await refreshAll();
    } else if (act === 'copy-hdr') {
      await navigator.clipboard.writeText(`X-Mock-Scenario: ${name}`);
      toast('Header copied');
    } else if (act === 'export-zip') {
      const res = await fetch(`${API_BASE}/scenarios/${encodeURIComponent(name)}/export?format=zip`, { credentials: 'same-origin' });
      if (res.status === 401) {
        showAuthModal();
        return;
      }
      if (!res.ok) throw new Error(`Export failed (${res.status})`);
      const blob = await res.blob();
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `${name}.zip`;
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);
      toast(`Downloaded "${name}.zip"`);
    } else if (act === 'export') {
      const exp = await api(`/scenarios/${encodeURIComponent(name)}/export`);
      await navigator.clipboard.writeText(JSON.stringify(exp.files, null, 2));
      toast(`Copied "${name}" markdown files to clipboard`);
    } else if (act === 'delete') {
      await api(`/scenarios/${encodeURIComponent(name)}`, { method: 'DELETE' });
      toast(`Deleted runtime scenario "${name}"`);
      await refreshAll();
    }
  } catch (err) { toast(err.message); }
});

$('#btn-save-scenario').addEventListener('click', async () => {
  const name = prompt('Scenario name (e.g. installment-12x-bug):');
  if (!name) return;
  try {
    await api('/scenarios', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: name.trim(), from_runtime: true }),
    });
    toast(`Saved runtime scenario "${name.trim()}"`);
    await refreshAll();
  } catch (err) { toast(err.message); }
});

$('#btn-upload-scenario').addEventListener('click', () => {
  $('#import-scenario-error').classList.add('hidden');
  $('#import-scenario-form').reset();
  $('#import-scenario-backdrop').classList.remove('hidden');
  setTimeout(() => $('#import-scenario-name')?.focus(), 20);
});

$('#btn-cancel-upload-scenario').addEventListener('click', () => {
  $('#import-scenario-backdrop').classList.add('hidden');
});

$('#import-scenario-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const errEl = $('#import-scenario-error');
  errEl.classList.add('hidden');
  const filesInput = $('#import-scenario-files');
  if (!filesInput.files || filesInput.files.length === 0) {
    errEl.textContent = 'Select at least one .md or .zip file.';
    errEl.classList.remove('hidden');
    return;
  }
  const fd = new FormData();
  const name = $('#import-scenario-name').value.trim();
  if (name) fd.append('name', name);
  if ($('#import-scenario-activate').checked) fd.append('activate', 'true');
  for (const f of filesInput.files) {
    fd.append('files', f, f.name);
  }
  try {
    const res = await api('/scenarios/import', { method: 'POST', body: fd });
    $('#import-scenario-backdrop').classList.add('hidden');
    const names = (res.imported || []).map((s) => s.name).join(', ');
    toast(`Imported scenario(s): ${names}`);
    await refreshAll();
  } catch (err) {
    errEl.textContent = err.message || 'Upload failed';
    errEl.classList.remove('hidden');
  }
});

$('#events-feed').addEventListener('click', (e) => {
  const row = e.target.closest('.event-row');
  if (!row) return;
  state.selectedEventId = row.dataset.evId;
  renderEvents();
});

$('#event-detail').addEventListener('click', async (e) => {
  const traceEl = e.target.closest('[data-filter-trace]');
  if (traceEl) {
    $('#event-search').value = traceEl.dataset.filterTrace;
    renderEvents();
    return;
  }
  const promoteBtn = e.target.closest('[data-promote-event]');
  if (promoteBtn) {
    try {
      const res = await api(`/events/${promoteBtn.dataset.promoteEvent}/promote`, { method: 'POST' });
      toast(`Promoted to runtime mock "${res.route.id}"`);
      await refreshAll();
      openDrawer(res.route, res.markdown, null, 'form');
    } catch (err) { toast(err.message); }
    return;
  }
  const replayBtn = e.target.closest('[data-replay-chain]');
  if (replayBtn) {
    try {
      const fromStep = replayBtn.dataset.fromStep || '';
      const body = fromStep ? { from_step: fromStep } : {};
      const res = await api(`/chains/${replayBtn.dataset.replayChain}/replay`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      toast(fromStep
        ? `Partially replayed from "${fromStep}" (${res.chain_run_id})`
        : `Replayed chain (${res.chain_run_id})`);
    } catch (err) { toast(err.message); }
  }
});

$('#auth-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const token = $('#auth-token-input').value.trim();
  if (!token) return;
  try {
    await api('/auth/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token }),
    });
    hideAuthModal();
    toast('Signed in');
    await refreshAll();
    connectSSE();
  } catch (err) {
    const errEl = $('#auth-error');
    errEl.textContent = err.message || 'Invalid admin token';
    errEl.classList.remove('hidden');
  }
});

$('#btn-logout').addEventListener('click', async () => {
  try {
    await api('/auth/logout', { method: 'POST' });
  } catch { /* ignore */ }
  state.routes = [];
  state.scenarios = [];
  state.events = [];
  renderRoutes();
  renderScenarios();
  renderEvents();
  showAuthModal();
  toast('Signed out');
});

$('#btn-pause-feed').addEventListener('click', () => {
  state.feedPaused = !state.feedPaused;
  $('#btn-pause-feed').textContent = state.feedPaused ? 'Resume' : 'Pause';
  $('#btn-pause-feed').classList.toggle('btn-active', state.feedPaused);
});

$('#btn-clear-events').addEventListener('click', async () => {
  await api('/events', { method: 'DELETE' });
  state.events = [];
  state.selectedEventId = null;
  renderEvents();
  $('#event-detail').innerHTML = `<div class="empty-state">Events cleared.</div>`;
});

function selectTab(tabName) {
  $$('.tab').forEach((t) => t.classList.toggle('active', t.dataset.tab === tabName));
  $$('.panel').forEach((p) => p.classList.toggle('active', p.id === `panel-${tabName}`));
}

async function applyHashView() {
  const raw = (window.location.hash || '').replace(/^#/, '');
  if (!raw) return;
  const params = new URLSearchParams(raw);
  if (params.get('tab')) {
    selectTab(params.get('tab'));
    if (params.get('tab') === 'inspector' && state.events.length > 0 && !state.selectedEventId) {
      state.selectedEventId = state.events[0].id;
      renderEvents();
    }
  }
  if (params.get('flow')) {
    const detail = await api(`/routes/${params.get('flow')}`);
    openDrawer(detail.route, detail.markdown, detail.original, 'flow');
  } else if (params.get('edit')) {
    const detail = await api(`/routes/${params.get('edit')}`);
    openDrawer(detail.route, detail.markdown, detail.original, params.get('subtab') || 'form');
  } else if (params.get('new')) {
    const tplKey = params.get('new');
    openDrawer(null, '', null, params.get('subtab') || 'form');
    if (ROUTE_TEMPLATES[tplKey]) {
      populateFormFromRoute(ROUTE_TEMPLATES[tplKey], '');
      state.formDirty = true;
      await syncMarkdownFromForm(true);
    }
  } else if (params.get('help') === '1') {
    $('#help-backdrop').classList.remove('hidden');
  } else if (params.get('upload') === '1') {
    selectTab('scenarios');
    $('#import-scenario-backdrop').classList.remove('hidden');
  }
}

refreshAll()
  .then(() => applyHashView().catch(() => {}))
  .then(connectSSE)
  .catch((err) => {
    if (err.status !== 401) toast(`Init error: ${err.message}`);
  });
