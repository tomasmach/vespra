function esc(str) {
  const d = document.createElement('div');
  d.textContent = str ?? '';
  return d.innerHTML;
}

export function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === 'className') e.className = v;
    else if (k === 'style' && typeof v === 'object') Object.assign(e.style, v);
    else if (k.startsWith('on') && typeof v === 'function') e.addEventListener(k.slice(2).toLowerCase(), v);
    else if (v != null) e.setAttribute(k, v);
  }
  for (const c of children) {
    if (c == null) continue;
    if (typeof c === 'string') e.appendChild(document.createTextNode(c));
    else e.appendChild(c);
  }
  return e;
}

const TOAST_DURATION = 4000;

export function toast(message, type = 'info') {
  const container = document.getElementById('toasts');
  const t = el('div', { className: `toast ${type}` }, message);
  container.appendChild(t);
  setTimeout(() => {
    t.style.opacity = '0';
    t.style.transform = 'translateY(8px)';
    t.style.transition = 'all 0.25s';
    setTimeout(() => t.remove(), 250);
  }, TOAST_DURATION);
}

export function optionPicker(options, current, onChange, inherited) {
  const wrap = el('div', { className: 'mode-picker' });

  function render() {
    wrap.innerHTML = '';
    for (const [value, label] of options) {
      let cls = 'mode-picker-btn';
      if (current === value) cls += ' active';
      if (!current && inherited === value) cls += ' inherited';
      wrap.appendChild(el('button', {
        className: cls,
        type: 'button',
        onClick: () => {
          current = value;
          onChange(value);
          render();
        },
      }, label));
    }
  }

  render();
  return wrap;
}

export function modePicker(current, inherited, onChange) {
  return optionPicker(['smart', 'mention', 'all', 'none'].map(m => [m, m]), current, onChange, inherited);
}

export function safetyToggle(value, unsetLabel, onChange) {
  const btn = el('button', { className: 'btn btn-sm btn-secondary', type: 'button', style: { minWidth: '100px' } });

  function update() {
    btn.textContent = value == null ? unsetLabel : value ? 'Enabled' : 'Disabled';
    btn.style.opacity = value == null ? '0.6' : value ? '1' : '0.5';
  }

  btn.addEventListener('click', () => {
    value = value == null ? true : value ? false : null;
    onChange(value);
    update();
  });
  update();
  return btn;
}

export function confirmDialog(title, message) {
  return new Promise((resolve) => {
    const dialog = el('dialog');
    dialog.innerHTML = `
      <div class="dialog-title">${esc(title)}</div>
      <div class="dialog-body">${esc(message)}</div>
      <div class="dialog-actions">
        <button class="btn btn-secondary" data-action="cancel">Cancel</button>
        <button class="btn btn-danger" data-action="confirm">Confirm</button>
      </div>
    `;
    document.body.appendChild(dialog);
    dialog.showModal();

    dialog.addEventListener('click', (e) => {
      const action = e.target.dataset.action;
      if (action === 'confirm') { dialog.close(); dialog.remove(); resolve(true); }
      if (action === 'cancel') { dialog.close(); dialog.remove(); resolve(false); }
    });

    dialog.addEventListener('close', () => { dialog.remove(); resolve(false); });
  });
}

export function pagination(total, offset, limit, onPage) {
  const pages = Math.ceil(total / limit);
  const current = Math.floor(offset / limit) + 1;
  if (pages <= 1) return el('div');

  const wrap = el('div', { className: 'pagination' });

  const prev = el('button', {
    className: 'btn btn-ghost btn-sm',
    disabled: current <= 1 ? '' : undefined,
    onClick: () => onPage((current - 2) * limit),
  }, 'Prev');

  const info = el('span', {}, `Page ${current} of ${pages}`);

  const next = el('button', {
    className: 'btn btn-ghost btn-sm',
    disabled: current >= pages ? '' : undefined,
    onClick: () => onPage(current * limit),
  }, 'Next');

  wrap.append(prev, info, next);
  return wrap;
}

export function section(label, ...children) {
  return el('div', { className: 'section' },
    el('div', { className: 'section-header' },
      el('span', { className: 'mono-label' }, label),
    ),
    ...children,
  );
}

export function field(label, control, hint, full) {
  return el('div', { className: 'input-group' + (full ? ' full' : '') },
    el('label', { className: 'input-label' }, label),
    control,
    hint ? el('span', { className: 'input-hint' }, hint) : null,
  );
}

export function loading() {
  return el('div', { className: 'empty-state fade-in' },
    el('div', { className: 'empty-state-icon' }, '...'),
    el('div', { className: 'empty-state-title' }, 'Loading'),
  );
}

export function emptyState(icon, title, subtitle) {
  return el('div', { className: 'empty-state fade-in' },
    el('div', { className: 'empty-state-icon' }, icon),
    el('div', { className: 'empty-state-title' }, title),
    subtitle ? el('div', { style: { marginTop: '8px' } }, subtitle) : null,
  );
}

export function providerPicker(current, onChange) {
  return optionPicker([['', 'inherit'], ['explabs', 'explabs'], ['openrouter', 'openrouter'], ['glm', 'glm'], ['fireworks', 'fireworks']], current, onChange);
}

export function timeAgo(dateStr) {
  if (!dateStr) return '';
  const d = new Date(dateStr);
  const diff = (Date.now() - d.getTime()) / 1000;
  if (diff < 60) return 'just now';
  if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
  if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
  return `${Math.floor(diff / 86400)}d ago`;
}
