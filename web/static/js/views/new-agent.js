import { API } from '../api.js';
import { el, toast, modePicker, providerPicker, section, field } from '../components.js';
import { navigate } from '../router.js';

export async function render(container, params) {
  const wrap = el('div', { className: 'fade-in' });
  container.appendChild(wrap);

  const state = {
    // Default to opt-in channels for new Discord guilds.
    // Bot stays silent until channels are explicitly whitelisted.
    response_mode: 'none',
    provider: '',
  };

  wrap.appendChild(el('h2', { style: { marginBottom: 'var(--sp-6)' } }, 'New Agent'));

  const idInput = el('input', {
    className: 'input',
    type: 'text',
    placeholder: 'my-server',
  });
  const serverIdInput = el('input', {
    className: 'input',
    type: 'text',
    placeholder: '123456789',
  });

  const identitySection = section('IDENTITY',
    el('div', { className: 'form-grid' },
      field('ID (required)', idInput, 'Unique agent identifier.'),
      field('Server ID (required)', serverIdInput, 'Discord guild ID.'),
    ),
  );
  wrap.appendChild(identitySection);

  const tokenInput = el('input', {
    className: 'input',
    type: 'password',
    placeholder: 'Leave blank to use default bot token',
  });
  const connectionSection = section('CONNECTION',
    el('div', { className: 'form-grid' },
      field('Token (optional)', tokenInput, null, true),
    ),
  );
  wrap.appendChild(connectionSection);

  const providerPickerEl = providerPicker(state.provider, (val) => { state.provider = val; });
  const modelInput = el('input', {
    className: 'input',
    type: 'text',
    placeholder: 'e.g. gpt-4o, glm-4.7, kimi-k2.5',
  });

  const llmSection = section('LLM PROVIDER',
    el('div', { style: { display: 'flex', flexDirection: 'column', gap: 'var(--sp-4)' } },
      field('Provider', providerPickerEl),
      field('Model', modelInput),
    ),
  );
  wrap.appendChild(llmSection);

  const modePickerEl = modePicker(state.response_mode, '', (mode) => {
    state.response_mode = mode;
  });
  const languageInput = el('input', {
    className: 'input',
    type: 'text',
    placeholder: 'e.g. Czech, Spanish',
  });

  const behaviorSection = section('BEHAVIOR',
    el('div', { style: { display: 'flex', flexDirection: 'column', gap: 'var(--sp-4)' } },
      field('Response Mode', modePickerEl, 'Default is none: bot is silent until you whitelist channels.'),
      field('Language', languageInput),
    ),
  );
  wrap.appendChild(behaviorSection);

  const soulFileInput = el('input', {
    className: 'input',
    type: 'text',
    placeholder: '~/.config/vespra/soul.md',
  });
  const dbPathInput = el('input', {
    className: 'input',
    type: 'text',
    placeholder: 'auto',
  });

  const storageSection = section('FILES',
    el('div', { className: 'form-grid' },
      field('Soul File (optional)', soulFileInput),
      field('DB Path (optional)', dbPathInput),
    ),
  );
  wrap.appendChild(storageSection);

  const createBtn = el('button', {
    className: 'btn btn-primary btn-lg',
    type: 'button',
    onClick: async () => {
      const id = idInput.value.trim();
      const serverId = serverIdInput.value.trim();

      if (!id) {
        toast('Agent ID is required', 'error');
        idInput.focus();
        return;
      }
      if (!serverId) {
        toast('Server ID is required', 'error');
        serverIdInput.focus();
        return;
      }

      createBtn.disabled = true;
      try {
        await API.createAgent({
          id,
          server_id: serverId,
          token: tokenInput.value.trim(),
          soul_file: soulFileInput.value.trim(),
          db_path: dbPathInput.value.trim(),
          response_mode: state.response_mode,
          language: languageInput.value.trim(),
          provider: state.provider,
          model: modelInput.value.trim(),
        });
        toast('Agent created', 'success');
        navigate('/agents/' + encodeURIComponent(id));
      } catch (err) {
        toast('Failed to create agent: ' + err.message, 'error');
      } finally {
        createBtn.disabled = false;
      }
    },
  }, 'Create Agent');

  const actions = el('div', {
    style: {
      marginTop: 'var(--sp-4)',
      paddingTop: 'var(--sp-4)',
      borderTop: '1px solid var(--night-border)',
    },
  }, createBtn);

  wrap.appendChild(actions);
}
