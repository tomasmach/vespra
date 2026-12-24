import { el, esc, emptyState, timeAgo } from '../components.js';

export function initMonitor(container) {
  container.innerHTML = '';

  const header = el('div', { className: 'monitor-header' },
    el('span', { style: { fontFamily: 'var(--font-display)', fontSize: 'var(--text-lg)' } }, 'Live Monitor'),
    el('button', {
      className: 'btn btn-ghost btn-sm',
      type: 'button',
      onClick: () => {
        document.getElementById('monitor-overlay').classList.remove('open');
      },
    }, 'Close'),
  );
  container.appendChild(header);

  const content = el('div', { className: 'monitor-content' });
  content.appendChild(emptyState('~', 'Waiting for status', 'No status events received yet.'));
  container.appendChild(content);

  function handleStatus(e) {
    const channels = e.detail;
    content.innerHTML = '';

    if (!channels.length) {
      content.appendChild(emptyState('~', 'No active agents', 'No agents are currently running.'));
      return;
    }

    const grouped = {};
    for (const ch of channels.toSorted((a, b) => a.channel_id.localeCompare(b.channel_id))) {
      (grouped[ch.server_id] ??= []).push(ch);
    }

    for (const [serverId, serverChannels] of Object.entries(grouped).sort()) {
      const card = el('div', { className: 'monitor-agent' },
        el('div', { className: 'monitor-agent-header' },
          el('span', {
            style: { fontFamily: 'var(--font-mono)', fontSize: 'var(--text-sm)' },
          }, esc(serverId)),
          el('span', { className: 'badge badge-lavender' }, String(serverChannels.length) + ' channels'),
        ),
      );

      for (const ch of serverChannels) {
        const depth = ch.queue_depth;
        const maxDepth = 5;
        const fillPct = Math.min(100, (depth / maxDepth) * 100);
        let barColor;
        if (depth === 0) barColor = 'var(--success)';
        else if (depth <= 2) barColor = 'var(--warning)';
        else barColor = 'var(--danger)';

        card.appendChild(el('div', { className: 'monitor-channel' },
          el('span', {
            style: { fontFamily: 'var(--font-mono)', minWidth: '120px' },
          }, esc(ch.channel_id)),
          el('span', {}, timeAgo(ch.last_active)),
          el('div', { className: 'queue-bar' },
            el('div', {
              className: 'queue-bar-fill',
              style: { width: fillPct + '%', background: barColor },
            }),
          ),
        ));
      }

      content.appendChild(card);
    }
  }

  document.addEventListener('vespra:status', handleStatus);
}
