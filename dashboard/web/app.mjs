export const views = [
  { id: 'service-health', title: 'Service health', group: 'System', icon: 'service-health', render: renderHealth },
];

const icons = {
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

export async function checkVersion(signal, request = fetch) {
  try {
    const response = await request('/api/version', {
      mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
    });
    if (response.status === 401) return { status: 'Sign-in required' };
    if (response.status === 403) return { status: 'Access denied' };
    if (!response.ok) return { status: 'Unavailable' };
    const data = await response.json();
    if (typeof data?.version !== 'string' || !/^\d{4}\.([1-9]|1[0-2])\.\d{1,8}$/.test(data.version)) {
      return { status: 'Invalid response' };
    }
    return { status: 'Online', version: data.version };
  } catch (error) {
    if (error.name === 'TimeoutError') return { status: 'Timed out' };
    if (error.name === 'SyntaxError') return { status: 'Invalid response' };
    return { status: 'Unavailable' };
  }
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
  'Invalid response': 'Check that the proxy routes /api/version to Dashboard.',
  'Timed out': 'No response within 8 seconds. Refresh to try again.',
  'Unavailable': 'Check the Dashboard connection and refresh to try again.',
};

export function healthAnnouncement(result) {
  return result.version ? 'Dashboard online.' : 'Dashboard. ' + result.status + '. ' + help[result.status];
}

let checks = [];

function state(node, result, text) {
  node.textContent = text;
  node.dataset.state = result.version ? 'online' : 'error';
}

async function renderHealth(container, { signal }) {
  container.append(element('p', 'panel panel-head muted', 'Checking Dashboard…'));
  const start = performance.now();
  const result = await checkVersion(signal);
  if (signal.aborted) return;
  const duration = Math.round(performance.now() - start) + ' ms';
  const time = new Date().toLocaleTimeString([], { hourCycle: 'h23' });
  checks = rememberCheck(checks, { ...result, duration, time });

  const connection = byId('connection');
  state(connection, result, 'Dashboard ' + (result.version ? 'online' : 'unavailable'));
  connection.hidden = false;
  const service = element('section', 'panel');
  const top = element('header', 'panel-head');
  const status = element('span', 'state');
  state(status, result, result.status);
  top.append(element('h2', '', 'Dashboard'), status);
  const metrics = element('dl', 'metrics');
  for (const [label, value] of [
    ['Version', result.version ?? '—'],
    ['Response time', duration],
    ['Last checked', time],
  ]) {
    const metric = element('div');
    metric.append(element('dt', '', label), element('dd', '', value));
    metrics.append(metric);
  }
  service.append(top, metrics);
  if (!result.version) service.append(element('p', 'issue', help[result.status]));

  const history = element('section', 'panel');
  const heading = element('header', 'panel-head');
  heading.append(element('h2', '', 'Recent checks'), element('span', 'muted', 'This tab'));
  const table = element('table', 'checks');
  table.setAttribute('aria-label', 'Recent Dashboard checks');
  const header = table.createTHead().insertRow();
  for (const title of ['Time', 'Request', 'Result', 'Duration']) {
    header.append(element('th', '', title));
  }
  const body = table.createTBody();
  for (const row of checks) {
    const tr = body.insertRow();
    const outcome = element('span', 'state');
    state(outcome, row, row.status);
    tr.insertCell().textContent = row.time;
    tr.insertCell().textContent = 'GET /api/version';
    tr.insertCell().append(outcome);
    tr.insertCell().textContent = row.duration;
  }
  history.append(heading, table);
  container.replaceChildren(service, history);
  return healthAnnouncement(result);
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
