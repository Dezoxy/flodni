// Only literal registry entries supply asset names. The URL fragment is
// used solely to select an entry, never to construct a request.
function moduleView(id, title, group, refresh = 'Manual refresh') {
  let stylesheet;
  function loadStyles() {
    return new Promise((resolve, reject) => {
      const link = document.createElement('link');
      link.rel = 'stylesheet';
      link.href = '/' + id + '.css';
      link.onload = resolve;
      link.onerror = () => {
        stylesheet = undefined;
        link.remove();
        reject(new Error('View stylesheet unavailable'));
      };
      document.head.append(link);
    });
  }
  async function render(container, context) {
    stylesheet ??= loadStyles();
    const [{ view }] = await Promise.all([import('./' + id + '.mjs'), stylesheet]);
    if (!context.signal.aborted) return view.render(container, context);
  }
  return { id, title, group, icon: id, refresh, render };
}

const pollMs = 2000;
const coreRefresh = 'Core every ' + pollMs / 1000 + ' s';

// The shell awaits the first check. Subsequent checks update the same view.
// Each source has its own pending request, so slow history cannot block Core.
export function watchVisible(signal, visibility, { read, receive, pause, once = false }) {
  let interval, expiry, pending;
  function expire(callback, delay) {
    expiry = setTimeout(callback, delay);
  }
  async function poll(repeat = false) {
    if (pending || signal.aborted || visibility.hidden) return;
    const controller = new AbortController();
    pending = controller;
    const data = await read(controller.signal);
    if (controller.signal.aborted) return;
    pending = null;
    clearTimeout(expiry);
    if (once) visibility.removeEventListener('visibilitychange', resume);
    // Mobile WebKit can reset the viewport while a view replaces its rows.
    // Sample after the request so scrolling during a slow poll still counts.
    const viewport = repeat ? visibility.defaultView : null;
    const top = viewport?.scrollY;
    const result = receive(data, expire);
    if (top > 0 && viewport.scrollY !== top) viewport.scrollTo(viewport.scrollX, top);
    return result;
  }
  function stop() {
    clearInterval(interval);
    clearTimeout(expiry);
    pending?.abort();
    pending = null;
  }
  function resume() {
    stop();
    if (signal.aborted) return;
    if (visibility.hidden) return pause?.();
    if (!once) interval = setInterval(() => poll(true), pollMs);
    return poll();
  }
  signal.addEventListener('abort', stop, { once: true });
  visibility.addEventListener('visibilitychange', resume, { signal });
  return resume();
}

export const views = [
  moduleView('overview', 'Overview', 'Monitor', coreRefresh),
  moduleView('live-network', 'Live network', 'Monitor', coreRefresh),
  moduleView('playback', 'Playback', 'Monitor', coreRefresh),
  moduleView('cache', 'Cache', 'Monitor', coreRefresh),
  moduleView('usenet', 'Usenet', 'Monitor', coreRefresh),
  moduleView('trends', 'Import trends', 'Monitor'),
  moduleView('movies-tv', 'Movies and TV', 'Library'),
  moduleView('imports', 'Imports', 'Library'),
  { id: 'service-health', title: 'Service health', group: 'System', icon: 'service-health',
    refresh: 'Manual refresh', render: renderHealth },
];

const icons = {
  overview: 'M3 3h7v10H3ZM14 3h7v6h-7ZM3 17h7v4H3ZM14 13h7v8h-7Z',
  'live-network': 'M7 6a2.5 2.5 0 1 1-5 0 2.5 2.5 0 1 1 5 0 M22 12a2.5 2.5 0 1 1-5 0 2.5 2.5 0 1 1 5 0 M7 18a2.5 2.5 0 1 1-5 0 2.5 2.5 0 1 1 5 0 M7 7l10 4M7 17l10-4M4.5 8.5v7',
  playback: 'M22 12a10 10 0 1 1-20 0 10 10 0 1 1 20 0 M10 8l6 4-6 4Z',
  cache: 'M21 6a9 3.5 0 1 1-18 0 9 3.5 0 1 1 18 0 M3 6v12a9 3.5 0 0 0 18 0V6 M3 12a9 3.5 0 0 0 18 0',
  usenet: 'M3 5h14v14a2 2 0 0 0 4 0V9h-4 M3 5v14a2 2 0 0 0 2 2h14 M7 9h6M7 13h6M7 17h3',
  trends: 'M3 3v17h18M7 15l4-5 4 2 6-7M16 5h5v5',
  'movies-tv': 'M3 4h18v16H3Z M7 4v16M17 4v16M3 9h4M17 9h4M3 15h4M17 15h4M7 12h10',
  imports: 'M12 3v12m-5-5 5 5 5-5M4 13v6a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-6',
  'service-health': 'M2 12h5l3-9 5 18 2-9h5',
};

export function resolveView(hash, registry = views) {
  return registry.find(view => '#' + view.id === hash) ?? registry[0];
}

export function findViews(query, registry = views) {
  const term = query.trim().toLowerCase();
  return registry.filter(view => (view.group + ' ' + view.title).toLowerCase().includes(term));
}

export function themePreference(value) {
  return ['light', 'dark'].includes(value) ? value : 'auto';
}

const services = [
  { name: 'Dashboard', path: '/api/version', version: /^\d{4}\.([1-9]|1[0-2])\.\d{1,8}$/ },
  { name: 'Core', path: '/api/core', version: /^(dev|v?\d{4}\.([1-9]|1[0-2])\.\d{1,10})$/ },
  { name: 'Bridge', path: '/api/bridge', version: /^\d{4}\.([1-9]|1[0-2])\.\d{1,10}$/ },
];

export function checkVersion(signal, request = fetch) {
  return readVersion(services[0], signal, request);
}

async function readVersion(service, signal, request) {
  try {
    const response = await request(service.path, {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 401) return { status: 'Sign-in required' };
    if (response.status === 403) return { status: 'Access denied' };
    if (response.status === 404 && service.name !== 'Dashboard') return { status: 'Not configured' };
    if (!response.ok) return { status: 'Unavailable' };
    const data = await response.json();
    if (typeof data?.version !== 'string' || !service.version.test(data.version)) {
      return { status: 'Invalid response' };
    }
    return { status: 'Online', version: data.version };
  } catch (error) {
    if (error.name === 'TimeoutError') return { status: 'Timed out' };
    if (error.name === 'SyntaxError') return { status: 'Invalid response' };
    return { status: 'Unavailable' };
  }
}

export function checkServices(signal, receive, request = fetch) {
  return Promise.all(services.map(async service => {
    const start = performance.now();
    const result = await readVersion(service, signal, request);
    const check = {
      name: service.name, ...result,
      duration: Math.round(performance.now() - start) + ' ms',
      time: new Date().toLocaleTimeString([], { hourCycle: 'h23' }),
    };
    if (!signal.aborted) receive(check);
    return check;
  }));
}

export function rememberCheck(rows, result) {
  return [result, ...rows.slice(0, 9)];
}

const byId = id => document.getElementById(id);

function element(tag, className = '', text = '') {
  const node = document.createElement(tag);
  node.className = className;
  node.textContent = text;
  return node;
}

const help = {
  'Sign-in required': 'Reload the page and sign in as viewer.',
  'Access denied': 'Check the Dashboard proxy and origin settings.',
  'Not configured': 'Set the optional source URL and token file to enable checks.',
  'Invalid response': 'Check that the proxy and service versions support this endpoint.',
  'Timed out': 'No response within 8 seconds. Refresh to try again.',
  'Unavailable': 'Check the service connection and refresh to try again.',
};

export function healthAnnouncement(result) {
  const name = result.name || 'Dashboard';
  return result.version ? name + ' online.' : name + '. ' + result.status + '. ' + help[result.status];
}

let checks = [];

function state(node, result, text) {
  node.textContent = text;
  node.dataset.state = result.version ? 'online' : result.status === 'Not configured' ? 'off' : 'error';
}

function healthCard(result) {
  const service = element('section', 'panel');
  const top = element('header', 'panel-head');
  const status = element('span', 'state');
  state(status, result, result.status);
  top.append(element('h2', '', result.name), status);
  const metrics = element('dl', 'metrics');
  for (const [label, value] of [
    ['Version', result.version ?? '—'],
    ['Response time', result.duration],
    ['Last checked', result.time],
  ]) {
    const metric = element('div');
    metric.append(element('dt', '', label), element('dd', '', value));
    metrics.append(metric);
  }
  service.append(top, metrics);
  if (!result.version) {
    const cls = result.status === 'Not configured' ? 'health-note muted' : 'health-note issue';
    service.append(element('p', cls, help[result.status]));
  }
  return service;
}

function healthHistory() {
  const history = element('section', 'panel');
  const heading = element('header', 'panel-head');
  heading.append(element('h2', '', 'Recent checks'), element('span', 'muted', 'This tab'));
  const table = element('table', 'checks');
  table.setAttribute('aria-label', 'Recent service checks');
  const header = table.createTHead().insertRow();
  for (const title of ['Service', 'Time', 'Result', 'Duration']) {
    header.append(element('th', '', title));
  }
  const body = table.createTBody();
  for (const row of checks) {
    const tr = body.insertRow();
    const outcome = element('span', 'state');
    state(outcome, row, row.status);
    tr.insertCell().textContent = row.name;
    tr.insertCell().textContent = row.time;
    tr.insertCell().append(outcome);
    tr.insertCell().textContent = row.duration;
  }
  history.append(heading, table);
  return history;
}

async function renderHealth(container, { signal }) {
  const cards = element('div', 'health-cards');
  const pending = new Map();
  for (const { name } of services) {
    const slot = element('p', 'panel panel-head muted', 'Checking ' + name + '…');
    pending.set(name, slot);
    cards.append(slot);
  }
  container.append(cards);
  const results = await checkServices(signal, result => {
    pending.get(result.name).replaceWith(healthCard(result));
    checks = rememberCheck(checks, result);
    if (result.name === 'Dashboard') {
      const connection = byId('connection');
      state(connection, result, 'Dashboard ' + (result.version ? 'online' : 'unavailable'));
      connection.hidden = false;
    }
  });
  if (signal.aborted) return;
  container.append(healthHistory());
  return results.map(healthAnnouncement).join(' ');
}

function viewLink(view) {
  const link = element('a', 'view-link', view.title);
  link.href = '#' + view.id;
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS(svg.namespaceURI, 'path');
  path.setAttribute('d', icons[view.icon]);
  svg.append(path);
  link.prepend(svg);
  return link;
}

function navigation() {
  const sidebar = byId('sidebar');
  const drawer = byId('drawer');
  const menu = byId('views');
  const mobile = matchMedia('(max-width: 760px)');
  const open = byId('open');
  const close = byId('close');
  for (const group of new Set(views.map(view => view.group))) {
    menu.append(element('h2', '', group));
    for (const view of views.filter(view => view.group === group)) menu.append(viewLink(view));
  }

  function restore() {
    if (drawer.open) drawer.close();
    drawer.before(sidebar);
    sidebar.hidden = mobile.matches;
    open.hidden = !sidebar.hidden;
  }
  restore();
  mobile.addEventListener('change', restore);
  open.onclick = () => {
    sidebar.hidden = false;
    if (mobile.matches) {
      drawer.append(sidebar);
      drawer.showModal();
    } else {
      open.hidden = true;
    }
    close.focus();
  };
  close.onclick = () => {
    if (drawer.open) restore();
    sidebar.hidden = true;
    open.hidden = false;
    open.focus();
  };
  drawer.oncancel = restore;
  drawer.onclick = event => {
    if (event.target === drawer) restore();
  };
  menu.onclick = event => {
    if (!event.target.closest('a')) return;
    if (drawer.open) restore();
    byId('content').focus();
  };
}

export function search(input = byId('find'), results = byId('results')) {
  const field = input.closest('search');
  function show() {
    const matches = findViews(input.value);
    results.replaceChildren(...matches.map(viewLink));
    if (!matches.length) results.append(element('p', 'muted', 'No matching views'));
    results.hidden = false;
  }
  function hide() {
    results.hidden = true;
    input.value = '';
  }
  input.onfocus = input.oninput = show;
  input.onclick = show;
  field.addEventListener('focusout', event => {
    if (!field.contains(event.relatedTarget)) hide();
  });
  results.onclick = event => {
    if (!event.target.closest('a')) return;
    hide();
    byId('content').focus();
  };
  field.onkeydown = event => {
    if (event.key === 'Escape') {
      event.preventDefault();
      input.focus();
      hide();
    } else if (event.key === 'Enter' && event.target === input && !results.hidden) {
      results.querySelector('a')?.click();
    } else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault();
      if (results.hidden) show();
      const links = [input, ...results.querySelectorAll('a')];
      const delta = event.key === 'ArrowDown' ? 1 : -1;
      links[(links.indexOf(event.target) + delta + links.length) % links.length].focus();
    }
  };
}

function appearance() {
  const key = 'flodni-dashboard-theme';
  const root = document.documentElement;
  try {
    root.dataset.theme = themePreference(localStorage.getItem(key));
  } catch { /* Storage can be disabled. Keep the system default. */ }
  for (const button of document.querySelectorAll('input[name=theme]')) {
    button.checked = button.value === root.dataset.theme;
    button.onchange = () => {
      root.dataset.theme = button.value;
      try {
        localStorage.setItem(key, button.value);
      } catch { /* The preference still applies in this document. */ }
    };
  }
}

function start() {
  appearance();
  navigation();
  search();
  const content = byId('content');
  const refresh = byId('refresh');
  const announcement = byId('announcement');
  let active;
  async function render() {
    const view = resolveView(location.hash);
    active?.abort();
    active = new AbortController();
    const { signal } = active;
    document.title = view.title + ' · Flodni Dashboard';
    byId('group').textContent = view.group;
    byId('title').textContent = view.title;
    const update = byId('update');
    update.textContent = view.refresh;
    const connection = byId('connection');
    connection.hidden = true;
    connection.textContent = '';
    delete connection.dataset.state;
    for (const link of byId('views').querySelectorAll('a')) {
      if (link.hash === '#' + view.id) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    }
    refresh.setAttribute('aria-disabled', 'true');
    content.setAttribute('aria-busy', 'true');
    announcement.textContent = 'Refreshing ' + view.title + '…';
    const container = element('div', 'view');
    content.replaceChildren(container);
    try {
      const message = await view.render(container, { signal });
      if (!signal.aborted) announcement.textContent = message || view.title + ' refreshed.';
    } catch {
      if (!signal.aborted) {
        update.textContent = 'Manual refresh';
        announcement.textContent = view.title + ' unavailable. Refresh to try again.';
        container.replaceChildren(element('p', 'issue', 'Unable to load this view. Refresh to try again.'));
      }
    } finally {
      if (!signal.aborted) {
        refresh.removeAttribute('aria-disabled');
        content.setAttribute('aria-busy', 'false');
      }
    }
  }
  refresh.onclick = () => {
    if (!refresh.hasAttribute('aria-disabled')) render();
  };
  document.querySelector('.skip').onclick = event => {
    event.preventDefault();
    content.focus();
  };
  window.addEventListener('hashchange', render);
  render();
}

if (typeof document !== 'undefined') start();
