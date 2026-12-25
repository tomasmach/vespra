import { initRouter } from './router.js';
import { API } from './api.js';
import { el, toast } from './components.js';
import { initMonitor } from './views/monitor.js';

let agents = [];
let currentAgentId;
let activeServers = new Set();
export let sseConnected = false;

function agentPath(id) {
  return '/agents/' + encodeURIComponent(id);
}

async function loadAgents() {
  try {
    agents = await API.listAgents();
  } catch (e) {
    agents = [];
  }
  renderSidebar();
}

function renderSidebar() {
  const list = document.getElementById('agent-list');
  list.innerHTML = '';
  for (const a of agents) {
    const item = el('a', {
      className: 'sidebar-item' + (a.id === currentAgentId ? ' active' : ''),
      href: agentPath(a.id),
    },
      el('span', { className: 'status-dot' + (activeServers.has(a.server_id) ? ' online' : '') }),
      el('span', {}, a.id),
    );
    list.appendChild(item);
  }
}

function connectSSE() {
  const dot = document.getElementById('sse-status');
  const sseSource = new EventSource('/api/events');

  sseSource.addEventListener('status', (e) => {
    const data = JSON.parse(e.data);
    document.dispatchEvent(new CustomEvent('vespra:status', { detail: data }));
    updateSidebarStatus(data);
  });

  sseSource.addEventListener('config_reloaded', () => {
    loadAgents();
    document.dispatchEvent(new CustomEvent('vespra:config-changed'));
    toast('Config reloaded', 'info');
  });

  sseSource.onopen = () => {
    sseConnected = true;
    dot.className = 'status-dot-sm online';
    document.dispatchEvent(new CustomEvent('vespra:connection'));
    document.dispatchEvent(new CustomEvent('vespra:config-changed'));
  };
  sseSource.onerror = () => {
    sseConnected = false;
    dot.className = 'status-dot-sm error';
    document.dispatchEvent(new CustomEvent('vespra:connection'));
  };
  window.addEventListener('pagehide', () => sseSource.close(), { once: true });
}

function updateSidebarStatus(statuses) {
  const items = document.querySelectorAll('#agent-list .sidebar-item');
  activeServers = new Set(statuses.map(s => s.server_id));
  items.forEach(item => {
    const dot = item.querySelector('.status-dot');
    const agent = agents.find(a => agentPath(a.id) === item.getAttribute('href'));
    if (agent && activeServers.has(agent.server_id)) {
      dot.classList.add('online');
    } else {
      dot.classList.remove('online');
    }
  });
}

const agentTabs = [
  { id: 'overview', label: 'Overview', path: '' },
  { id: 'config', label: 'Config', path: '/config' },
  { id: 'soul', label: 'Soul', path: '/soul' },
  { id: 'channels', label: 'Channels', path: '/channels' },
  { id: 'memories', label: 'Memories', path: '/memories' },
  { id: 'logs', label: 'Logs', path: '/logs' },
  { id: 'conversations', label: 'Conversations', path: '/conversations' },
];

function renderTabs(agentId, activeTab) {
  const container = document.getElementById('tab-nav-container');
  container.innerHTML = '';
  const nav = el('div', { className: 'tab-nav' });
  for (const tab of agentTabs) {
    const a = el('a', {
      className: 'tab-item' + (tab.id === activeTab ? ' active' : ''),
      href: agentPath(agentId) + tab.path,
    }, tab.label);
    nav.appendChild(a);
  }
  container.appendChild(nav);
}

function clearTabs() {
  document.getElementById('tab-nav-container').innerHTML = '';
}

function setBreadcrumb(parts) {
  const bc = document.getElementById('breadcrumb');
  bc.innerHTML = '';
  for (let i = 0; i < parts.length; i++) {
    if (i > 0) bc.appendChild(document.createTextNode(' / '));
    if (parts[i].href) {
      bc.appendChild(el('a', { href: parts[i].href }, parts[i].label));
    } else {
      bc.appendChild(el('span', {}, parts[i].label));
    }
  }
}

// A removed image keeps downloading and holds one of the browser's six
// connections, so the next page would wait for it.
function stopImageDownloads(container) {
  for (const img of container.querySelectorAll('img')) img.removeAttribute('src');
}

async function handleView(view, params) {
  const page = el('div');
  const content = document.getElementById('content');
  stopImageDownloads(content);
  content.replaceChildren(page);

  currentAgentId = params.id;
  renderSidebar();

  const home = { label: 'Dashboard', href: '/' };
  const [file, breadcrumb] = {
    'dashboard': ['dashboard', [{ label: 'Dashboard' }]],
    'new-agent': ['new-agent', [home, { label: 'New Agent' }]],
    'settings': ['settings', [home, { label: 'Settings' }]],
    'agent-overview': ['agent-overview', [home, { label: params.id }]],
    'agent-tab': [`agent-${params.tab}`, [home, { label: params.id, href: agentPath(params.id) }, { label: params.tab }]],
  }[view];

  if (params.id) renderTabs(params.id, params.tab || 'overview');
  else clearTabs();
  setBreadcrumb(breadcrumb);

  const mod = await import(`./views/${file}.js`);
  await mod.render(page, params);
}

function setupMonitor() {
  const overlay = document.getElementById('monitor-overlay');
  initMonitor(document.getElementById('monitor-content'));
  document.getElementById('monitor-btn').addEventListener('click', () => overlay.classList.toggle('open'));
}

document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape') {
    document.getElementById('monitor-overlay').classList.remove('open');
  }
});

function init() {
  loadAgents();
  connectSSE();
  window.addEventListener('pageshow', (e) => { if (e.persisted) connectSSE(); });
  setupMonitor();
  initRouter(handleView);
}

init();
