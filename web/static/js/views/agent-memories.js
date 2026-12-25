import { API } from '../api.js';
import { el, toast, confirmDialog, loading, emptyState, pagination, timeAgo, field } from '../components.js';

const LIMIT = 25;

export async function render(container, params) {
  const agentId = params.id;
  container.innerHTML = '';
  container.appendChild(loading());

  let agent;
  try {
    agent = (await API.listAgents()).find(a => a.id === agentId || a.server_id === agentId);
    if (!agent) throw new Error('Agent not found');
  } catch (err) {
    container.innerHTML = '';
    toast('Failed to load agent: ' + err.message, 'error');
    container.appendChild(emptyState('!', 'Failed to load agent', err.message));
    return;
  }
  const serverId = agent.server_id;

  let searchQuery = '';
  let searchUserId = '';
  let offset = 0;
  let memories = [];
  let total = 0;
  let visualMemories = [];
  let visualTotal = 0;

  await fetchMemories();

  function renderView() {
    container.innerHTML = '';
    const wrap = el('div', { className: 'fade-in' });

    const searchBar = el('div', { style: { display: 'flex', gap: 'var(--sp-3)', marginBottom: 'var(--sp-6)', alignItems: 'flex-end', flexWrap: 'wrap' } });

    const userInput = el('input', {
      className: 'input',
      placeholder: 'Filter by user',
      type: 'text',
      value: searchUserId,
    });
    const userGroup = field('User ID', userInput);

    const queryInput = el('input', {
      className: 'input',
      placeholder: 'Search memories...',
      type: 'text',
      value: searchQuery,
    });
    const queryGroup = el('div', { className: 'input-group', style: { flex: '1', minWidth: '200px' } },
      el('label', { className: 'input-label' }, 'Search'),
      queryInput,
    );

    const searchBtn = el('button', { className: 'btn btn-primary', onClick: () => handleSearch() }, 'Search');

    searchBar.append(userGroup, queryGroup, searchBtn);
    wrap.appendChild(searchBar);

    if (visualMemories.length > 0) {
      wrap.appendChild(el('h2', { className: 'section-title' }, 'Visual References'));
      const visualGrid = el('div', { className: 'card-grid', style: { marginBottom: 'var(--sp-6)' } });
      for (const visual of visualMemories) {
        const card = el('div', { className: 'card memory-card visual-memory-card' });
        const img = el('img', {
          className: 'visual-memory-thumb',
          src: API.visualMemoryImageURL(visual.id, serverId),
          alt: `Reference image for ${visual.label}`,
          loading: 'lazy',
        });
        card.appendChild(img);

        card.appendChild(el('div', { className: 'memory-content' }, visual.label));
        if (visual.description) {
          card.appendChild(el('div', { className: 'memory-meta' }, el('span', {}, visual.description)));
        }

        const meta = el('div', { className: 'memory-meta' });
        if (visual.user_id) meta.appendChild(el('span', {}, 'user: ' + visual.user_id));
        meta.appendChild(el('span', { title: new Date(visual.created_at).toLocaleString() }, timeAgo(visual.created_at)));
        card.appendChild(meta);

        const actions = el('div', { className: 'memory-actions' },
          el('button', {
            className: 'btn btn-ghost btn-sm btn-danger',
            onClick: () => handleVisualDelete(visual),
          }, 'Delete'),
        );
        card.appendChild(actions);
        visualGrid.appendChild(card);
      }
      wrap.appendChild(visualGrid);
    }

    if (memories.length > 0 || total === 0) {
      wrap.appendChild(el('h2', { className: 'section-title' }, 'Text Memories'));
    }
    if (total === 0) {
      wrap.appendChild(emptyState('~', 'No memories found', searchQuery || searchUserId ? 'Try a different search.' : 'This agent has no stored memories yet.'));
    } else {
      const grid = el('div', { className: 'card-grid' });

      for (const mem of memories) {
        const card = el('div', { className: 'card memory-card' });

        const isLong = mem.Content.split('\n').length > 3 || mem.Content.length > 200;
        const contentDiv = el('div', { className: 'memory-content expandable' + (isLong ? ' collapsed' : '') });
        contentDiv.textContent = mem.Content;
        card.appendChild(contentDiv);

        if (isLong) {
          const toggle = el('div', { className: 'expand-toggle', onClick: () => {
            const collapsed = contentDiv.classList.toggle('collapsed');
            toggle.textContent = collapsed ? 'Show more' : 'Show less';
          } }, 'Show more');
          card.appendChild(toggle);
        }

        const meta = el('div', { className: 'memory-meta' });
        if (mem.UserID) {
          meta.appendChild(el('span', {}, 'user: ' + mem.UserID));
        }
        meta.appendChild(el('span', { title: new Date(mem.CreatedAt).toLocaleString() }, timeAgo(mem.CreatedAt)));
        const pct = Math.round(mem.Importance * 100);
        let importanceClass;
        if (mem.Importance >= 0.7) importanceClass = 'badge-amber';
        else if (mem.Importance >= 0.4) importanceClass = 'badge-warning';
        else importanceClass = 'badge-muted';
        meta.appendChild(el('span', { className: 'badge ' + importanceClass }, pct + '% importance'));
        card.appendChild(meta);

        const actions = el('div', { className: 'memory-actions' });

        const editBtn = el('button', {
          className: 'btn btn-ghost btn-sm',
          onClick: () => openEditDialog(mem),
        }, 'Edit');

        const deleteBtn = el('button', {
          className: 'btn btn-ghost btn-sm btn-danger',
          onClick: () => handleDelete(mem),
        }, 'Delete');

        actions.append(editBtn, deleteBtn);
        card.appendChild(actions);

        grid.appendChild(card);
      }

      wrap.appendChild(grid);
    }

    wrap.appendChild(pagination(Math.max(total, visualTotal), offset, LIMIT, (newOffset) => {
      offset = newOffset;
      fetchMemories();
    }));

    container.appendChild(wrap);

    queryInput.addEventListener('keydown', (e) => { if (e.key === 'Enter') handleSearch(); });
    userInput.addEventListener('keydown', (e) => { if (e.key === 'Enter') handleSearch(); });

    function handleSearch() {
      searchQuery = queryInput.value.trim();
      searchUserId = userInput.value.trim();
      offset = 0;
      fetchMemories();
    }
  }

  async function fetchMemories() {
    try {
      const params = { server_id: serverId, limit: LIMIT, offset };
      if (searchQuery) params.q = searchQuery;
      if (searchUserId) params.user_id = searchUserId;

      const [data, visualData] = await Promise.all([
        API.listMemories(params),
        API.listVisualMemories(params),
      ]);
      memories = data.memories || [];
      total = data.total || 0;
      visualMemories = visualData.visual_memories || [];
      visualTotal = visualData.total || 0;

      if (offset > 0 && memories.length === 0 && visualMemories.length === 0) {
        offset -= LIMIT;
        return fetchMemories();
      }
    } catch (err) {
      toast('Failed to load memories: ' + err.message, 'error');
      memories = [];
      total = 0;
      visualMemories = [];
      visualTotal = 0;
    }
    renderView();
  }

  function openEditDialog(mem) {
    const textarea = el('textarea', {
      className: 'textarea',
      style: { minHeight: '120px' },
    });
    textarea.value = mem.Content;

    const dialog = el('dialog', {},
      el('div', { className: 'dialog-title' }, 'Edit Memory'),
      el('div', { style: { marginBottom: 'var(--sp-4)' } }, textarea),
      el('div', { className: 'dialog-actions' },
        el('button', {
          className: 'btn btn-secondary',
          onClick: () => { dialog.close(); dialog.remove(); },
        }, 'Cancel'),
        el('button', {
          className: 'btn btn-primary',
          onClick: async () => {
            try {
              await API.patchMemory(mem.ID, serverId, { content: textarea.value });
              toast('Memory updated', 'success');
              dialog.close();
              dialog.remove();
              await fetchMemories();
            } catch (err) {
              toast('Failed to update memory: ' + err.message, 'error');
            }
          },
        }, 'Save'),
      ),
    );

    document.body.appendChild(dialog);
    dialog.showModal();
    dialog.addEventListener('close', () => dialog.remove());
  }

  async function handleDelete(mem) {
    const preview = mem.Content.slice(0, 80);
    if (!await confirmDialog('Delete Memory', `Delete this memory? "${preview}..."`)) return;
    try {
      await API.deleteMemory(mem.ID, serverId);
      toast('Memory deleted', 'success');
      await fetchMemories();
    } catch (err) {
      toast('Failed to delete memory: ' + err.message, 'error');
    }
  }

  async function handleVisualDelete(visual) {
    if (!await confirmDialog('Delete Visual Reference', `Delete the visual reference "${visual.label}"?`)) return;
    try {
      await API.deleteVisualMemory(visual.id, serverId);
      toast('Visual reference deleted', 'success');
      await fetchMemories();
    } catch (err) {
      toast('Failed to delete visual reference: ' + err.message, 'error');
    }
  }
}
