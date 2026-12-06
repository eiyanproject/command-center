'use strict';
// Homelab Command Center frontend: vanilla JS, no build step. All text goes in via
// textContent (command output is untrusted, T4); the CSP forbids inline scripts.
// Pages live in the URL hash (#/home, #/jobs/12, ...) so Back, Forward, reload,
// bookmarks and "open in new tab" work as in any website.

const $app = document.getElementById('app');
const S = { csrf: '', user: '', node: '', inv: null, invKey: '', actions: [], stepUntil: 0, killed: false, timer: null, termTarget: null };
let leave = [];        // cleanup for the page being left (sockets, timers)
let sheets = [];       // open dialogs, so navigation can close them
let term = null;       // the terminal session survives page switches

// ---- tiny DOM helper ----
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (v === true) el.setAttribute(k, '');
    else if (v !== false && v != null) el.setAttribute(k, v);
  }
  for (const c of kids.flat()) if (c != null && c !== false) el.append(c.nodeType ? c : document.createTextNode(String(c)));
  return el;
}
const button = (attrs, ...kids) => h('button', { type: 'button', ...attrs }, ...kids);
const ANSI = /\x1b\[[0-9;?]*[ -\/]*[@-~]|\x1b\][^\x07]*\x07/g;
const cap = s => s[0].toUpperCase() + s.slice(1);
const wsURL = path => `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}${path}`;
const ACTIVE = ['queued', 'running'];

// ---- API ----
async function api(method, path, body, retry = true) {
  const opt = { method, headers: {}, credentials: 'same-origin' };
  if (S.csrf && method !== 'GET') opt.headers['X-CSRF-Token'] = S.csrf;
  if (body !== undefined) { opt.headers['Content-Type'] = 'application/json'; opt.body = typeof body === 'string' ? body : JSON.stringify(body); }
  const r = await fetch(path, opt);
  const txt = await r.text();
  let data = null; try { data = JSON.parse(txt); } catch { data = txt; }
  if (r.ok) return data;
  const e = data && data.error ? data.error : { code: 'http_' + r.status, message: r.statusText };
  if (r.status === 401 && !path.startsWith('/api/v1/login') && path !== '/api/v1/stepup') { if (S.csrf) showLogin(); throw e; }
  if (e.code === 'stepup_required' && retry) { await askStepUp(); return api(method, path, body, false); }
  throw e;
}

function toast(msg) {
  document.querySelectorAll('.toast').forEach(t => t.remove());
  const t = h('div', { class: 'toast', role: 'status' }, msg);
  document.body.append(t); setTimeout(() => t.remove(), 4500);
}

// ---- dialog (bottom sheet on phones, centred on wide screens) ----
let dialogSeq = 0;
function sheet(build) {
  return new Promise(resolve => {
    const opener = document.activeElement;
    const openerKey = opener && opener.dataset ? opener.dataset.key : null;
    const bg = h('div', { class: 'sheet-bg' });
    const sh = h('div', { class: 'sheet', role: 'dialog', 'aria-modal': 'true', tabindex: '-1' });
    const close = v => {
      if (!bg.isConnected) return;
      bg.remove(); sheets = sheets.filter(s => s !== entry);
      const back = opener && opener.isConnected ? opener : openerKey && document.querySelector(`[data-key="${openerKey}"]`);
      if (back) back.focus();
      resolve(v);
    };
    const entry = { close };
    // close on a click that starts AND ends outside: dragging a text selection past the edge must not
    let downOutside = false;
    bg.addEventListener('mousedown', e => { downOutside = e.target === bg; });
    bg.addEventListener('click', e => { if (e.target === bg && downOutside) close(null); });
    bg.addEventListener('keydown', e => {
      if (e.key === 'Escape') { e.preventDefault(); close(null); return; }
      if (e.key !== 'Tab') return;
      const f = [...sh.querySelectorAll('button,input,select,textarea,a[href]')].filter(x => !x.disabled && x.offsetParent !== null);
      if (!f.length) return;
      const first = f[0], last = f[f.length - 1];
      if (e.shiftKey && (document.activeElement === first || document.activeElement === sh)) { e.preventDefault(); last.focus(); }
      else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
    });
    build(sh, close);
    const title = sh.querySelector('h3');
    if (title) { title.id = 'dlg' + (++dialogSeq); sh.setAttribute('aria-labelledby', title.id); }
    bg.append(sh); document.body.append(bg); sheets.push(entry);
    (sh.querySelector('input,select,textarea,button') || sh).focus();
  });
}

// buttons row: the primary action is the form's submit, so Enter works in any field
function dialogForm(onSubmit, ...kids) {
  return h('form', { novalidate: true, onsubmit: e => { e.preventDefault(); onSubmit(); } }, ...kids);
}

function askStepUp() {
  return sheet((sh, close) => {
    const code = h('input', { type: 'text', id: 'stepup-code', inputmode: 'numeric', autocomplete: 'one-time-code', maxlength: '6', placeholder: '123456' });
    const err = h('div', { class: 'err', role: 'alert' });
    const go = async () => {
      try { await api('POST', '/api/v1/stepup', { code: code.value }, false); S.stepUntil = Date.now() + 290000; close(true); }
      catch (e) { err.textContent = e.message; }
    };
    sh.append(h('h3', {}, 'Confirm it is you'), h('div', { class: 'sub' }, 'This action needs a fresh authenticator code.'),
      dialogForm(go, h('label', { for: 'stepup-code' }, 'Code'), code, err,
        h('div', { class: 'btns' }, button({ class: 'btn', onclick: () => close(null) }, 'Cancel'), h('button', { type: 'submit', class: 'btn pri' }, 'Verify'))));
  }).then(ok => { if (!ok) throw { code: 'cancelled', message: 'cancelled' }; });
}

// ---- login (a real <form> so desktop password managers can fill and save it) ----
function showLogin() {
  clearInterval(S.timer); S.csrf = '';
  runLeave(); endTerm(); sheets.slice().forEach(s => s.close(null));
  document.title = 'Sign in - Command Center';
  $app.className = '';
  const u = h('input', { type: 'text', id: 'user', name: 'username', autocomplete: 'username', autocapitalize: 'none', spellcheck: 'false', required: true });
  const p = h('input', { type: 'password', id: 'pass', name: 'password', autocomplete: 'current-password', required: true });
  const c = h('input', { type: 'text', id: 'code', name: 'otp', inputmode: 'numeric', autocomplete: 'one-time-code', maxlength: '6', placeholder: '6-digit code' });
  const err = h('div', { class: 'err', role: 'alert' });
  let ticket = '';
  const step1 = h('div', {}, h('label', { for: 'user' }, 'Username'), u, h('label', { for: 'pass' }, 'Password'), p);
  const step2 = h('div', { hidden: true }, h('label', { for: 'code' }, 'Authenticator code'), c);
  const btn = h('button', { type: 'submit', class: 'btn pri wide' }, 'Continue');
  const restart = () => { ticket = ''; step1.hidden = false; step2.hidden = true; btn.textContent = 'Continue'; c.value = ''; p.value = ''; p.focus(); };
  const go = async e => {
    e.preventDefault(); err.textContent = ''; btn.disabled = true;
    try {
      if (!ticket) {
        const r = await api('POST', '/api/v1/login', { username: u.value, password: p.value });
        ticket = r.ticket; step1.hidden = true; step2.hidden = false; btn.textContent = 'Sign in'; c.focus();
      } else {
        const r = await api('POST', '/api/v1/login/totp', { ticket, code: c.value });
        S.csrf = r.csrf; await boot();
      }
    } catch (x) {
      err.textContent = x.message || 'Sign-in failed';
      if (ticket) restart(); // a ticket allows one code attempt
    } finally { btn.disabled = false; }
  };
  $app.replaceChildren(h('main', { class: 'login' }, h('h1', {}, 'Command Center'), h('form', { novalidate: true, onsubmit: go }, step1, step2, btn, err)));
  u.focus();
}

// ---- boot + routing ----
async function boot() {
  const me = await api('GET', '/api/v1/me');
  Object.assign(S, { csrf: me.csrf, user: me.user, node: me.node, killed: me.kill_switch });
  S.stepUntil = me.stepup_until && new Date(me.stepup_until).getTime() > Date.now() ? new Date(me.stepup_until).getTime() : 0;
  S.actions = (await api('GET', '/api/v1/actions')).actions;
  await refresh().catch(() => {});
  render();
  clearInterval(S.timer);
  S.timer = setInterval(async () => {
    if (document.hidden || route().page !== 'home' || sheets.length) return;
    const before = S.invKey;
    await refresh().catch(() => {});
    if (S.csrf && route().page === 'home' && S.invKey !== before && !sheets.length) repaintMain();
  }, 15000);
}
async function refresh() {
  S.inv = await api('GET', '/api/v1/inventory');
  S.invKey = JSON.stringify({ ...S.inv, age_seconds: 0, fetched: 0 });
}

const PAGES = { home: ['🏠', 'Home'], actions: ['⚡', 'Actions'], jobs: ['📜', 'Jobs'], term: ['>_', 'Terminal'] };
function route() {
  const [page, arg] = location.hash.replace(/^#\/?/, '').split('/');
  return PAGES[page] ? { page, arg: arg ? Number(arg) : null } : { page: 'home', arg: null };
}
function go(hash) { if (location.hash === hash) render(); else location.hash = hash; }
function runLeave() { leave.forEach(f => f()); leave = []; }

function buildMain() {
  const { page, arg } = route();
  const main = h('main', { class: 'v-' + page + (arg ? ' v-job' : ''), tabindex: '-1' });
  if (page === 'jobs' && arg) viewJob(main, arg);
  else ({ home: viewHome, actions: viewActions, jobs: viewJobs, term: viewTerm })[page](main);
  return main;
}

function render() {
  if (!S.csrf) return;
  runLeave();
  const { page } = route();
  $app.className = 'shell';
  document.title = `${PAGES[page][1]} - ${S.node || 'Command Center'}`;
  $app.replaceChildren(
    h('header', {}, h('h1', {}, S.node || 'Command Center'), S.killed ? h('span', { class: 'badge warn' }, 'execution disabled') : null,
      button({ class: 'btn sm', onclick: async () => { await api('POST', '/api/v1/logout', {}).catch(() => {}); showLogin(); } }, 'Sign out')),
    buildMain(),
    h('nav', { class: 'tabs', 'aria-label': 'Pages' }, h('div', { class: 'brand' }, 'Command Center'),
      Object.entries(PAGES).map(([id, [ic, label]]) => h('a', { href: '#/' + id, class: page === id ? 'on' : '', 'aria-current': page === id ? 'page' : null }, h('span', { class: 'i', 'aria-hidden': 'true' }, ic), label))));
}

// refresh the page body in place, keeping keyboard focus and scroll position
function repaintMain() {
  const old = $app.querySelector('main');
  if (!old) return;
  const key = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
  const y = window.scrollY;
  old.replaceWith(buildMain());
  window.scrollTo(0, y);
  if (key) { const el = $app.querySelector(`[data-key="${key}"]`); if (el) el.focus({ preventScroll: true }); }
}

window.addEventListener('hashchange', () => { sheets.slice().forEach(s => s.close(null)); render(); window.scrollTo(0, 0); });

const pct = v => v == null ? '–' : Math.round(v * 100) + '%';
function bar(v) { return h('span', { class: 'bar', 'aria-hidden': 'true' }, h('i', { style: 'width:' + Math.min(100, (v || 0) * 100) + '%' })); }

// ---- home ----
function viewHome(main) {
  const inv = S.inv;
  if (!inv) { main.append(h('div', { class: 'empty' }, 'No inventory yet. Check that a Proxmox node is reachable, then reload.')); return; }
  if (inv.degraded) {
    const down = inv.nodes.filter(n => n.status !== 'online').map(n => n.name).join(', ');
    main.append(h('div', { class: 'banner', role: 'alert' }, h('b', {}, down ? `Node ${down} is not answering. ` : 'Cluster has lost quorum. '),
      'Guests there show as unknown. Writes may fail until quorum is back. ',
      button({ class: 'btn sm', onclick: () => runAction(S.actions.find(a => a.slug === 'expected-votes-1'), null) }, 'Set expected votes = 1')));
  }
  if (inv.inventory_error) main.append(h('div', { class: 'banner bad', role: 'alert' }, 'Inventory is stale: ' + inv.inventory_error));
  if (inv.status_error) main.append(h('div', { class: 'banner' }, 'Live metrics unavailable: ' + inv.status_error));
  const favs = loadFavs().map(s => S.actions.find(a => a.slug === s)).filter(Boolean);
  if (favs.length) main.append(h('h2', {}, 'Favourites'), h('div', { class: 'grid' }, favs.map(a => button({ class: 'btn', 'data-key': 'fav-' + a.slug, onclick: () => runAction(a, null) }, a.name))));
  main.append(h('div', { class: 'nodes' }, inv.nodes.map(n => {
    const gs = inv.guests.filter(g => g.node === n.name);
    const up = gs.filter(g => g.status === 'running').length;
    return h('section', { class: 'node', 'aria-label': 'Node ' + n.name },
      h('div', { class: 'node-head' }, h('h2', {}, n.name), h('span', { class: 'sub' }, (n.status === 'online' ? '' : n.status + ', ') + `${up} of ${gs.length} running`)),
      h('div', { class: 'strip', 'aria-hidden': 'true' }, gs.map(g => h('i', { class: g.status, title: `${g.name}: ${g.status}` }))),
      h('div', { class: 'card' }, gs.map(g => button({ class: 'row guest', 'data-key': 'g-' + g.vmid, onclick: () => guestSheet(g) },
        h('span', { class: 'dot ' + g.status, role: 'img', 'aria-label': g.status, title: g.status }),
        h('span', { class: 'grow' }, h('span', { class: 'name' }, g.name),
          h('span', { class: 'sub' }, `${g.kind.toUpperCase()} ${g.vmid}`, g.metrics ? h('span', { class: 'narrow' }, `, cpu ${pct(g.metrics.cpu)}, mem ${pct(g.metrics.mem_pct)}`) : null)),
        g.updates ? h('span', { class: 'badge warn', title: g.updates + ' updates pending' }, '⬆ ' + g.updates) : null,
        meter('cpu', usage(g).cpu), meter('mem', usage(g).mem_pct), meter('disk', usage(g).disk_pct)))));
  })));
}

// VictoriaMetrics first; Proxmox's own numbers if the store has nothing for this guest.
function usage(g) {
  if (g.metrics) return g.metrics;
  if (g.status !== 'running') return {};
  return { cpu: g.cpu, mem_pct: g.maxmem ? g.mem / g.maxmem : null, disk_pct: g.maxdisk ? g.disk / g.maxdisk : null };
}

function meter(label, v) {
  return h('span', { class: 'meter' }, h('span', { class: 'ml' }, label, ' ', h('b', {}, pct(v))), bar(v));
}

function guestSheet(g) {
  const applicable = S.actions.filter(a => allowedOn(a, g));
  sheet((sh, close) => {
    const u = usage(g);
    sh.append(h('h3', {}, g.name), h('div', { class: 'sub' }, `${g.kind.toUpperCase()} ${g.vmid} on ${g.node}, ${g.status}` + (g.metrics ? `, up ${Math.round(g.metrics.uptime / 3600)} h` : '')));
    if (g.status === 'running') sh.append(h('div', { class: 'sub' }, `CPU ${pct(u.cpu)}, memory ${pct(u.mem_pct)}, disk ${pct(u.disk_pct)}`));
    sh.append(h('h2', {}, 'Actions'), applicable.length
      ? h('div', { class: 'grid' }, applicable.map(a => button({ class: 'btn' + (a.danger === 'safe' ? '' : ' bad'), onclick: () => { close(); runAction(a, g); } }, a.name)))
      : h('div', { class: 'sub' }, 'No actions apply to this guest in its current state.'));
    sh.append(h('h2', {}, 'Power'), h('div', { class: 'grid' },
      ['start', 'shutdown', 'reboot', 'stop'].map(op => button({ class: 'btn' + (op === 'start' ? '' : ' bad'), disabled: g.status === 'unknown', onclick: () => { close(); power(g, op); } }, cap(op)))));
    sh.append(h('div', { class: 'btns' }, g.status === 'running' && g.kind === 'lxc' ? button({ class: 'btn pri', onclick: () => { close(); S.termTarget = String(g.vmid); go('#/term'); } }, 'Open terminal') : null,
      button({ class: 'btn', onclick: () => close() }, 'Close')));
  });
}

function allowedOn(a, g) {
  if (a.executor === 'host') return false;
  const r = a.targets || {};
  if (a.executor === 'pct_exec' && g.kind !== 'lxc') return false;
  if (a.executor === 'qm_guest' && g.kind !== 'vm') return false;
  if (r.kind && r.kind !== g.kind) return false;
  if (r.os && r.os !== g.os_family) return false;
  if (r.node && r.node !== g.node) return false;
  if (r.running && g.status !== 'running') return false;
  if (r.tag && !(g.tags || []).includes(r.tag)) return false;
  return true;
}

// "running Alpine LXCs on eiyan tagged web": what the action's target rule asks for
function describeTargets(a) {
  const r = a.targets || {};
  const os = { debian: 'Debian/Ubuntu', alpine: 'Alpine' }[r.os] || r.os;
  const kind = r.kind === 'vm' || a.executor === 'qm_guest' ? 'VMs' : r.kind === 'lxc' || a.executor === 'pct_exec' ? 'LXCs' : 'guests';
  return [r.running ? 'running' : '', os, kind].filter(Boolean).join(' ') + (r.node ? ' on ' + r.node : '') + (r.tag ? ' tagged ' + r.tag : '');
}

// ---- run an action (the confirm dialog shows the rendered command and the targets) ----
function renderArgv(a, params) {
  return a.command.map(el => el.replace(/\{\{\s*(\w+)\s*\}\}/g, (_, k) => params[k] ?? `{{${k}}}`)).join(' ');
}

function targetBox(boxes, value, label, node) {
  const b = h('input', { type: 'checkbox', value, 'data-node': node });
  boxes.push(b);
  return h('label', { class: 'chk' }, b, label);
}

async function runAction(a, g) {
  if (!a) { toast('That action is not defined in actions.yaml'); return; }
  if (!g) await refresh().catch(() => {}); // the list is only polled on Home; pick targets from fresh data
  const inv = S.inv;
  if (!inv) { toast('No inventory yet. Check that a Proxmox node is reachable, then try again.'); return; }
  const params = {};
  const res = await sheet((sh, close) => {
    const err = h('div', { class: 'err', role: 'alert' });
    const cmd = h('div', { class: 'cmd' });
    const upd = () => { cmd.textContent = renderArgv(a, params); };
    const form = [];
    for (const [i, p] of (a.params || []).entries()) {
      const id = 'param' + i;
      const inp = p.type === 'enum' ? h('select', { id }, p.options.map(o => h('option', { value: o }, o))) : h('input', { type: 'text', id, value: p.default || '', autocapitalize: 'none', spellcheck: 'false' });
      params[p.name] = inp.value; inp.addEventListener('input', () => { params[p.name] = inp.value; upd(); });
      form.push(h('label', { for: id }, p.name), inp);
    }
    const boxes = [];
    if (!g) {
      form.push(h('h2', {}, 'Targets'));
      if (a.executor === 'host') {
        const online = inv.nodes.filter(n => n.status === 'online');
        if (!online.length) form.push(h('p', { class: 'sub' }, 'No node is online, so there is nothing to run this on.'));
        online.forEach(n => form.push(targetBox(boxes, n.name, n.name)));
      } else {
        const ok = inv.guests.filter(x => allowedOn(a, x));
        if (!ok.length) form.push(h('p', { class: 'sub' }, `No ${describeTargets(a)} found, so there is nothing to run this on.`));
        // one "All on <node>" per node that has a target; a button that ticks nothing is not shown
        const nodes = inv.nodes.filter(n => ok.some(x => x.node === n.name));
        if (nodes.length) form.push(h('div', { class: 'picks' }, nodes.map(n => button({ class: 'btn sm', onclick: () => boxes.forEach(b => { b.checked = b.dataset.node === n.name; }) }, 'All on ' + n.name))));
        ok.forEach(x => form.push(targetBox(boxes, String(x.vmid), `${x.name} (${x.vmid}, ${x.node})`, x.node)));
      }
    }
    upd(); form.push(h('h2', {}, 'Command'), cmd);
    let typed = null;
    if (a.danger === 'type_to_confirm') {
      typed = h('input', { type: 'text', id: 'typed', autocapitalize: 'none', autocomplete: 'off', spellcheck: 'false' });
      form.push(h('label', { for: 'typed' }, g ? `Type "${g.name}" to confirm` : `Type "${a.slug}" to confirm`), typed);
    }
    const run = async () => {
      const t = g ? [String(g.vmid || g.name)] : boxes.filter(b => b.checked).map(b => b.value);
      if (!t.length) { err.textContent = 'Choose at least one target'; return; }
      try { close(await api('POST', `/api/v1/actions/${a.slug}/run`, { targets: t, params, confirm: typed ? typed.value : (a.danger === 'confirm' ? 'yes' : '') })); }
      catch (e) { err.textContent = e.message; }
    };
    sh.append(h('h3', {}, a.name), h('div', { class: 'sub' }, (a.category || '') + (g ? `, on ${g.name}` : '')),
      dialogForm(run, ...form, err, h('div', { class: 'btns' }, button({ class: 'btn', onclick: () => close(null) }, 'Cancel'), h('button', { type: 'submit', class: 'btn ' + (a.danger === 'safe' ? 'pri' : 'bad') }, 'Run'))));
  });
  if (res) go('#/jobs/' + res.job_id);
}

async function power(g, op) {
  const res = await sheet((sh, close) => {
    const err = h('div', { class: 'err', role: 'alert' });
    const typed = op === 'stop' ? h('input', { type: 'text', id: 'typed', autocapitalize: 'none', autocomplete: 'off', spellcheck: 'false' }) : null;
    const run = async () => {
      try { close(await api('POST', '/api/v1/power', { vmid: g.vmid, op, confirm: typed ? typed.value : (op === 'start' ? '' : 'yes') })); }
      catch (e) { err.textContent = e.message; }
    };
    sh.append(h('h3', {}, `${cap(op)} ${g.name}?`), h('div', { class: 'sub' }, `${g.kind.toUpperCase()} ${g.vmid} on ${g.node}`),
      dialogForm(run, typed ? [h('label', { for: 'typed' }, `Type "${g.name}" to confirm`), typed] : null, err,
        h('div', { class: 'btns' }, button({ class: 'btn', onclick: () => close(null) }, 'Cancel'), h('button', { type: 'submit', class: 'btn ' + (op === 'start' ? 'pri' : 'bad') }, cap(op)))));
  });
  if (res) go('#/jobs/' + res.job_id);
}

// ---- actions page ----
function loadFavs() { try { return JSON.parse(localStorage.getItem('cc.favs') || '[]'); } catch { return []; } }
function toggleFav(slug) {
  const f = new Set(loadFavs()); f.has(slug) ? f.delete(slug) : f.add(slug);
  try { localStorage.setItem('cc.favs', JSON.stringify([...f])); } catch { /* private window */ }
  repaintMain();
}
function viewActions(main) {
  const cats = {};
  S.actions.forEach(a => (cats[a.category || 'Other'] ||= []).push(a));
  const favs = loadFavs();
  main.append(h('div', { class: 'cats' }, Object.entries(cats).map(([c, list]) => h('section', {}, h('h2', {}, c),
    h('div', { class: 'card' }, list.map(a => h('div', { class: 'split' },
      button({ class: 'row', 'data-key': 'a-' + a.slug, onclick: () => runAction(a, null) },
        h('span', { class: 'grow' }, h('span', { class: 'name' }, a.name), h('span', { class: 'sub' }, a.danger === 'safe' ? 'runs straight away' : a.danger === 'confirm' ? 'asks to confirm' : 'type to confirm'))),
      button({ class: 'btn sm star', 'data-key': 'f-' + a.slug, 'aria-pressed': String(favs.includes(a.slug)), 'aria-label': 'Favourite ' + a.name, title: 'Favourite', onclick: () => toggleFav(a.slug) }, favs.includes(a.slug) ? '★' : '☆')))))),
    h('section', {}, h('h2', {}, 'Ad-hoc command'),
      h('div', { class: 'card pad' }, h('div', { class: 'sub' }, 'Runs sh -c on the chosen targets. Needs a fresh authenticator code.'),
        button({ class: 'btn', 'data-key': 'adhoc', onclick: adhoc }, 'Write a command')))));
}

async function adhoc() {
  const res = await sheet((sh, close) => {
    const err = h('div', { class: 'err', role: 'alert' });
    const cmd = h('textarea', { id: 'adhoc-cmd', autocapitalize: 'none', spellcheck: 'false' });
    const boxes = [];
    const run = async () => {
      try { close(await api('POST', '/api/v1/adhoc', { targets: boxes.filter(b => b.checked).map(b => b.value), command: cmd.value })); }
      catch (e) { err.textContent = e.message; }
    };
    cmd.addEventListener('keydown', e => { if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); run(); } });
    sh.append(h('h3', {}, 'Ad-hoc command'), dialogForm(run, h('label', { for: 'adhoc-cmd' }, 'Command (Ctrl+Enter runs it)'), cmd, h('h2', {}, 'Targets: LXCs only, or nodes only'),
      S.inv.nodes.map(n => targetBox(boxes, n.name, 'node ' + n.name)),
      S.inv.guests.filter(x => x.kind === 'lxc' && x.status === 'running').map(x => targetBox(boxes, String(x.vmid), `${x.name} (${x.vmid})`)),
      err, h('div', { class: 'btns' }, button({ class: 'btn', onclick: () => close(null) }, 'Cancel'), h('button', { type: 'submit', class: 'btn bad' }, 'Run'))));
  });
  if (res) go('#/jobs/' + res.job_id);
}

// ---- jobs ----
const seconds = ms => ms == null ? '' : `, ${(ms / 1000).toFixed(1)} s`;
const dot = status => h('span', { class: 'dot ' + status + (status === 'running' ? ' pulse' : ''), role: 'img', 'aria-label': status });

function viewJobs(main) {
  main.append(h('div', { class: 'empty' }, 'Loading…'));
  let alive = true;
  leave.push(() => { alive = false; });
  api('GET', '/api/v1/jobs?limit=100').then(d => {
    if (!alive) return;
    const list = d.jobs.filter(j => !j.parent_id);
    main.replaceChildren(list.length ? h('div', { class: 'card' }, list.map(j => h('a', { class: 'row', href: '#/jobs/' + j.id },
      dot(j.status),
      h('span', { class: 'grow' }, h('span', { class: 'name' }, j.action + (j.target_name ? ' on ' + j.target_name : ' on several targets')),
        h('span', { class: 'sub' }, `#${j.id}, ${new Date(j.created_at).toLocaleString()}${seconds(j.duration_ms)}`)),
      h('span', { class: 'badge' + (j.status === 'success' ? '' : ' warn') }, j.exit_code ? 'exit ' + j.exit_code : j.status))))
      : h('div', { class: 'empty' }, 'No jobs yet. Run one from Home or Actions.'));
  }).catch(e => { if (alive) main.replaceChildren(h('div', { class: 'banner bad', role: 'alert' }, 'Could not load jobs: ' + e.message)); });
}

function viewJob(main, id) {
  const out = h('pre', { class: 'out', tabindex: '0', role: 'log', 'aria-label': 'Job output' });
  const head = h('div', { class: 'card' }), kids = h('div', { class: 'card kids', hidden: true });
  const cancel = button({ class: 'btn bad sm', onclick: async () => { try { await api('POST', `/api/v1/jobs/${id}/cancel`, {}); } catch (e) { toast(e.message); } } }, 'Cancel job');
  main.append(h('a', { class: 'btn sm back', href: '#/jobs' }, 'Back to jobs'), head, kids, out);
  let alive = true, ws = null, poll = null, lastSeq = 0;
  leave.push(() => { alive = false; clearInterval(poll); if (ws) ws.close(); });
  const add = (seq, stream, chunk) => {
    if (seq <= lastSeq) return;
    lastSeq = seq;
    const atEnd = out.scrollHeight - out.scrollTop - out.clientHeight < 40; // don't yank a reader back down
    const s = h('span', { class: stream === 'stderr' ? 'e' : stream === 'system' ? 's' : '' }); s.textContent = chunk.replace(ANSI, ''); out.append(s);
    if (atEnd) out.scrollTop = out.scrollHeight;
  };
  const paint = async () => {
    const d = await api('GET', '/api/v1/jobs/' + id);
    if (!alive) return null;
    const j = d.job;
    head.replaceChildren(h('div', { class: 'row static' }, dot(j.status),
      h('span', { class: 'grow' }, h('span', { class: 'name' }, `#${j.id} ${j.action}${j.target_name ? ' on ' + j.target_name : ''}`),
        h('span', { class: 'sub', role: 'status' }, j.status + (j.exit_code != null ? `, exit ${j.exit_code}` : '') + seconds(j.duration_ms))),
      ACTIVE.includes(j.status) ? cancel : null));
    const c = d.children || [];
    kids.hidden = !c.length;
    kids.replaceChildren(...c.map(k => h('a', { class: 'row', href: '#/jobs/' + k.id }, dot(k.status), h('span', { class: 'grow' }, k.target_name || String(k.target_vmid)),
      h('span', { class: 'sub' }, k.status + (k.exit_code ? ', exit ' + k.exit_code : '')))));
    out.hidden = c.length > 0 && !d.output.length;
    d.output.forEach(o => add(o.seq, o.stream, o.chunk));
    if (!ACTIVE.includes(j.status)) clearInterval(poll);
    return d;
  };
  paint().then(async d => {
    if (!d || !ACTIVE.includes(d.job.status)) return;
    poll = setInterval(() => paint().catch(() => {}), 3000);
    const { ticket } = await api('POST', '/api/v1/ws-ticket', {});
    if (!alive) return;
    ws = new WebSocket(wsURL(`/ws/jobs/${id}?ticket=${ticket}&after=${lastSeq}`));
    ws.onmessage = ev => { const m = JSON.parse(ev.data); if (m.done) paint().catch(() => {}); else if (m.chunk != null) add(m.seq, m.stream, m.chunk); };
  }).catch(e => { if (alive) head.replaceChildren(h('div', { class: 'banner bad', role: 'alert' }, 'Could not load this job: ' + e.message)); });
}

// ---- terminal ----
function viewTerm(main) {
  if (term) {
    main.append(term.el);
    requestAnimationFrame(() => { if (term) { term.fit(); if (term.active) term.x.focus(); } });
    return;
  }
  const inv = S.inv; if (!inv) { main.append(h('div', { class: 'empty' }, 'No inventory yet.')); return; }
  const sel = h('select', { id: 'term-target', required: true }, h('option', { value: '' }, 'Choose a target'),
    inv.nodes.map(n => h('option', { value: n.name }, 'node ' + n.name)),
    inv.guests.filter(g => g.kind === 'lxc' && g.status === 'running').map(g => h('option', { value: String(g.vmid) }, `${g.name} (CT ${g.vmid})`)));
  if (S.termTarget) { sel.value = S.termTarget; S.termTarget = null; }
  main.append(h('form', { class: 'term-pick', novalidate: true, onsubmit: e => { e.preventDefault(); if (sel.value) openTerm(sel.value, sel.options[sel.selectedIndex].text); else sel.focus(); } },
    h('label', { for: 'term-target' }, 'Open a terminal on'), sel, h('button', { type: 'submit', class: 'btn pri wide' }, 'Connect'),
    h('div', { class: 'sub' }, 'Needs a fresh authenticator code. Sessions end after 15 minutes idle. Everything is audited. Copy with Ctrl+Shift+C, paste with Ctrl+Shift+V.')));
}

function endTerm() {
  if (!term) return;
  term.observer.disconnect();
  if (term.ws) term.ws.close();
  term.x.dispose();
  term = null;
}

async function openTerm(target, label) {
  try { if (Date.now() > S.stepUntil) await askStepUp(); } catch { return; }
  endTerm();
  const box = h('div', { id: 'term' });
  const x = new Terminal({ fontSize: 14, fontFamily: 'Consolas, "Cascadia Mono", Menlo, "DejaVu Sans Mono", monospace', cursorBlink: true, scrollback: 5000, theme: { background: '#000' } });
  const fitter = new FitAddon.FitAddon(); x.loadAddon(fitter);
  let ctrl = false;
  const t = { x, ws: null, active: true };
  const send = s => { if (t.ws && t.ws.readyState === 1) t.ws.send(new TextEncoder().encode(s)); };
  const keys = [['Esc', '\x1b'], ['Tab', '\t'], ['Ctrl', null], ['↑', '\x1b[A'], ['↓', '\x1b[B'], ['←', '\x1b[D'], ['→', '\x1b[C'], ['|', '|'], ['~', '~'], ['/', '/'], ['-', '-']];
  const keybar = h('div', { class: 'keys' }, keys.map(([l, s]) => { const b = button({ onclick: () => { if (s === null) { ctrl = !ctrl; b.classList.toggle('on', ctrl); } else send(s); x.focus(); } }, l); return b; }));
  const state = h('span', { class: 'sub', role: 'status' }, 'connecting');
  const action = button({ class: 'btn sm bad', onclick: () => { if (t.active) t.ws && t.ws.close(); else { endTerm(); render(); } } }, 'Disconnect');
  t.el = h('div', {}, h('div', { class: 'term-head' }, h('b', {}, label), state, action), box, keybar);
  t.fit = () => {
    if (!box.isConnected || !box.clientWidth) return;
    fitter.fit();
    if (t.ws && t.ws.readyState === 1) t.ws.send(JSON.stringify({ type: 'resize', cols: x.cols, rows: x.rows }));
  };
  t.observer = new ResizeObserver(() => t.fit()); // window resize, zoom, returning to this page
  term = t;
  go('#/term');
  await new Promise(r => requestAnimationFrame(r));
  if (term !== t) return;
  if (!box.isConnected) render();
  x.open(box); t.observer.observe(box); fitter.fit();
  // PC shortcuts. Ctrl+C still interrupts unless text is selected. Native copy/paste events
  // are used, so this works over plain http where navigator.clipboard does not exist.
  x.attachCustomKeyEventHandler(e => {
    if (e.type !== 'keydown' || !(e.ctrlKey || e.metaKey)) return true;
    const k = e.key.toLowerCase();
    if (k === 'c' && e.shiftKey) { e.preventDefault(); document.execCommand('copy'); return false; }
    if (k === 'c' && x.hasSelection()) return false;
    if (k === 'v') return false;
    return true;
  });
  x.onData(d => { if (ctrl && d.length === 1) { d = String.fromCharCode(d.toUpperCase().charCodeAt(0) & 31); ctrl = false; keybar.querySelectorAll('.on').forEach(b => b.classList.remove('on')); } send(d); });
  const ended = why => { t.active = false; state.textContent = why; action.textContent = 'New session'; action.className = 'btn sm pri'; };
  try {
    const { ticket } = await api('POST', '/api/v1/ws-ticket', {});
    if (term !== t) return;
    t.ws = new WebSocket(wsURL(`/ws/terminal?target=${encodeURIComponent(target)}&ticket=${ticket}&cols=${x.cols}&rows=${x.rows}`));
  } catch (e) { ended('could not connect: ' + e.message); return; }
  t.ws.binaryType = 'arraybuffer';
  t.ws.onopen = () => { state.textContent = 'connected'; t.fit(); x.focus(); };
  t.ws.onmessage = ev => x.write(new Uint8Array(ev.data));
  t.ws.onclose = () => { if (term === t) { x.write('\r\n\x1b[33m[disconnected]\x1b[0m\r\n'); ended('disconnected'); } };
}

// Ctrl+W and friends cannot be intercepted: warn before a live shell is closed with the tab.
window.addEventListener('beforeunload', e => { if (term && term.active) { e.preventDefault(); e.returnValue = ''; } });

// ---- start ----
if ('serviceWorker' in navigator) navigator.serviceWorker.register('/sw.js').catch(() => {});
boot().catch(() => showLogin());
