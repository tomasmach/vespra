import { API } from '../api.js';
import { el, toast, loading, emptyState, pagination, timeAgo, optionPicker } from '../components.js';

const LEVELS = ['all', 'debug', 'info', 'warn', 'error'];
const LEVEL_BADGES = {
  debug: 'badge badge-muted',
  info:  'badge badge-lavender',
  warn:  'badge badge-warning',
  error: 'badge badge-danger',
};
const PAGE_LIMIT = 100;
const POLL_INTERVAL = 3000;
const POLL_LIMIT = 20;

export async function render(container, params) {
  const agentId = params.id;
  const wrap = el('div', { className: 'fade-in' });
  container.appendChild(wrap);

  let currentLevel = 'all';
  let currentOffset = 0;
  let liveTail = false;
  let pollTimer = null;
  let lastSeenAt = null;

  const controls = el('div', { className: 'log-controls' });

  controls.appendChild(optionPicker(LEVELS.map(l => [l, l]), currentLevel, (lvl) => {
    currentLevel = lvl;
    currentOffset = 0;
    fetchLogs();
  }));

  const liveBtn = el('button', {
    className: 'btn btn-ghost btn-sm',
    type: 'button',
    onClick: () => {
      liveTail = !liveTail;
      updateLiveBtn();
      if (liveTail) {
        currentOffset = 0;
        startPolling();
      } else {
        stopPolling();
        fetchLogs();
      }
    },
  });
  const liveIndicator = el('span', { className: 'live-indicator', style: { display: 'none' } },
    el('span', { className: 'pulse' }),
    'LIVE',
  );
  controls.appendChild(liveBtn);
  controls.appendChild(liveIndicator);

  function updateLiveBtn() {
    liveBtn.textContent = liveTail ? 'Stop' : 'Live Tail';
    liveIndicator.style.display = liveTail ? 'inline-flex' : 'none';
  }
  updateLiveBtn();

  const refreshBtn = el('button', {
    className: 'btn btn-ghost btn-sm',
    type: 'button',
    onClick: () => fetchLogs(),
  }, 'Refresh');
  controls.appendChild(refreshBtn);

  wrap.appendChild(controls);

  const tableWrap = el('div');
  wrap.appendChild(tableWrap);

  const pageWrap = el('div');
  wrap.appendChild(pageWrap);

  function buildTable(logs) {
    const table = el('table', { style: { width: '100%', borderCollapse: 'collapse' } });

    const thead = el('thead', {},
      el('tr', {},
        el('th', {}, 'Time'),
        el('th', {}, 'Level'),
        el('th', {}, 'Message'),
        el('th', {}, 'Channel'),
      ),
    );
    table.appendChild(thead);

    const tbody = el('tbody');
    for (const log of logs) {
      tbody.appendChild(buildLogRow(log));
    }
    table.appendChild(tbody);
    return table;
  }

  async function fetchLogs() {
    tableWrap.innerHTML = '';
    tableWrap.appendChild(loading());
    pageWrap.innerHTML = '';

    const apiParams = { limit: PAGE_LIMIT, offset: currentOffset };
    if (currentLevel !== 'all') apiParams.level = currentLevel;

    try {
      const data = await API.getLogs(agentId, apiParams);
      const logs = data.logs || [];
      const total = data.total || 0;

      tableWrap.innerHTML = '';

      if (!logs.length) {
        tableWrap.appendChild(emptyState('~', 'No logs', 'No log entries found for this agent.'));
        return;
      }

      lastSeenAt = logs.reduce((max, l) => (l.created_at > max ? l.created_at : max), '');
      tableWrap.appendChild(buildTable(logs));

      // Pagination (only when not in live tail mode)
      pageWrap.innerHTML = '';
      if (!liveTail) {
        pageWrap.appendChild(pagination(total, currentOffset, PAGE_LIMIT, (newOffset) => {
          currentOffset = newOffset;
          fetchLogs();
        }));
      }
    } catch (err) {
      tableWrap.innerHTML = '';
      tableWrap.appendChild(emptyState('!', 'Failed to load logs', err.message));
      toast('Failed to load logs: ' + err.message, 'error');
    }
  }

  function startPolling() {
    stopPolling();
    fetchLogs();
    pollTimer = setInterval(pollNewLogs, POLL_INTERVAL);
  }

  function stopPolling() {
    if (pollTimer) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  async function pollNewLogs() {
    if (!liveTail) return;

    const apiParams = { limit: POLL_LIMIT, offset: 0 };
    if (currentLevel !== 'all') apiParams.level = currentLevel;

    try {
      const data = await API.getLogs(agentId, apiParams);
      const logs = data.logs || [];

      const newLogs = logs.filter(l => !lastSeenAt || l.created_at > lastSeenAt);
      if (!newLogs.length) return;

      const maxNewAt = newLogs.reduce((max, l) => (l.created_at > max ? l.created_at : max), lastSeenAt || '');
      lastSeenAt = maxNewAt;

      const tbody = tableWrap.querySelector('tbody');
      if (!tbody) {
        tableWrap.innerHTML = '';
        lastSeenAt = logs.reduce((max, l) => (l.created_at > max ? l.created_at : max), '');
        tableWrap.appendChild(buildTable(logs));
        return;
      }

      const fragment = document.createDocumentFragment();
      for (const log of newLogs) {
        const row = buildLogRow(log);
        fragment.appendChild(row);
      }
      tbody.insertBefore(fragment, tbody.firstChild);
    } catch (err) {
      // Silently ignore polling errors
    }
  }

  function buildLogRow(log) {
    const lvl = log.level.toLowerCase();
    const badgeClass = LEVEL_BADGES[lvl] || 'badge badge-muted';
    const attrs = log.attrs ? JSON.parse(log.attrs) : null;

    const row = el('tr', { style: { borderBottom: '1px solid var(--night-border)' } });

    row.appendChild(el('td', {
      style: { padding: 'var(--sp-2)', fontFamily: 'var(--font-mono)', fontSize: 'var(--text-xs)', whiteSpace: 'nowrap' },
      title: log.ts,
    }, timeAgo(log.ts)));

    row.appendChild(el('td', { style: { padding: 'var(--sp-2)' } },
      el('span', { className: badgeClass }, lvl),
    ));

    const msgCell = el('td', { style: { padding: 'var(--sp-2)', maxWidth: '400px' } });
    msgCell.appendChild(el('div', {
      style: { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', maxWidth: '400px', fontSize: 'var(--text-sm)' },
      title: log.msg,
    }, log.msg));

    if (attrs && Object.keys(attrs).length > 0) {
      const attrsToggle = el('div', {
        style: { fontFamily: 'var(--font-mono)', fontSize: 'var(--text-xs)', color: 'var(--cream-muted)', cursor: 'pointer', marginTop: 'var(--sp-1)' },
      }, '+ attrs');
      const attrsContent = el('pre', {
        style: { display: 'none', fontFamily: 'var(--font-mono)', fontSize: 'var(--text-xs)', color: 'var(--cream-muted)', marginTop: 'var(--sp-1)', whiteSpace: 'pre-wrap', wordBreak: 'break-all' },
      }, JSON.stringify(attrs, null, 2));

      attrsToggle.addEventListener('click', () => {
        const visible = attrsContent.style.display !== 'none';
        attrsContent.style.display = visible ? 'none' : 'block';
        attrsToggle.textContent = visible ? '+ attrs' : '- attrs';
      });

      msgCell.appendChild(attrsToggle);
      msgCell.appendChild(attrsContent);
    }
    row.appendChild(msgCell);

    row.appendChild(el('td', {
      style: { padding: 'var(--sp-2)', fontFamily: 'var(--font-mono)', fontSize: 'var(--text-xs)', color: 'var(--cream-muted)' },
    }, log.channel_id || ''));

    return row;
  }

  // ── Cleanup on navigation ──
  const observer = new MutationObserver(() => {
    if (!container.contains(wrap)) {
      stopPolling();
      observer.disconnect();
    }
  });
  observer.observe(container, { childList: true });

  await fetchLogs();
}
