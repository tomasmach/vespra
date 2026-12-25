import { API } from '../api.js';
import { el, toast, modePicker, loading, emptyState, section, safetyToggle, field } from '../components.js';

export async function render(container, params) {
  const wrap = el('div', { className: 'fade-in' });
  container.appendChild(wrap);
  wrap.appendChild(loading());

  let status;
  let soulData;
  let configData;
  let imageConfig;

  try {
    [status, soulData, configData, imageConfig] = await Promise.all([
      API.getStatus().catch(() => null),
      API.getGlobalSoul().catch((err) => {
        toast('Failed to load global soul: ' + err.message, 'error');
        return null;
      }),
      API.getConfig().catch(() => null),
      API.getImageConfig().catch(() => null),
    ]);
  } catch (err) {
    toast('Failed to load settings: ' + err.message, 'error');
    wrap.innerHTML = '';
    wrap.appendChild(emptyState('!', 'Failed to load', 'Could not fetch settings data.'));
    return;
  }

  wrap.innerHTML = '';

  const modeSection = el('div', { className: 'settings-section' });
  modeSection.appendChild(el('span', { className: 'mono-label' }, 'DEFAULT RESPONSE MODE'));

  function readOnlyModePicker(mode) {
    const picker = modePicker(mode, '', () => {});
    for (const btn of picker.children) btn.disabled = true;
    return picker;
  }
  let picker = readOnlyModePicker(status?.config.Response.DefaultMode);
  modeSection.appendChild(picker);

  async function refreshDefaultMode() {
    if (!wrap.isConnected) {
      document.removeEventListener('vespra:config-changed', refreshDefaultMode);
      return;
    }
    const latest = await API.getStatus().catch(() => null);
    if (!latest) return;
    const updated = readOnlyModePicker(latest.config.Response.DefaultMode);
    picker.replaceWith(updated);
    picker = updated;
  }
  document.addEventListener('vespra:config-changed', refreshDefaultMode);

  modeSection.appendChild(
    el('div', {
      style: { marginTop: 'var(--sp-3)', fontSize: 'var(--text-xs)', color: 'var(--cream-muted)' },
    }, 'This reflects the current global default mode. To change it, edit the raw config below.'),
  );

  wrap.appendChild(modeSection);

  const soulSection = el('div', { className: 'settings-section' });
  soulSection.appendChild(el('span', { className: 'mono-label' }, 'GLOBAL SOUL'));

  const soulTextarea = el('textarea', {
    className: 'code-editor',
    style: { width: '100%', minHeight: '200px' },
  });
  soulTextarea.value = soulData?.content || '';
  soulTextarea.disabled = !soulData;
  soulSection.appendChild(soulTextarea);

  if (soulData && soulData.path) {
    soulSection.appendChild(
      el('div', {
        style: { marginTop: 'var(--sp-2)', fontFamily: 'var(--font-mono)', fontSize: 'var(--text-xs)', color: 'var(--cream-muted)' },
      }, 'Path: ' + soulData.path),
    );
  }

  const soulSaveBtn = el('button', {
    className: 'btn btn-sm',
    type: 'button',
    style: { marginTop: 'var(--sp-3)' },
    onClick: async () => {
      soulSaveBtn.disabled = true;
      soulSaveBtn.textContent = 'Saving...';
      try {
        await API.setGlobalSoul({ content: soulTextarea.value });
        toast('Global soul saved', 'success');
      } catch (err) {
        toast('Failed to save soul: ' + err.message, 'error');
      } finally {
        soulSaveBtn.disabled = false;
        soulSaveBtn.textContent = 'Save Soul';
      }
    },
  }, 'Save Soul');
  soulSaveBtn.disabled = !soulData;
  soulSection.appendChild(soulSaveBtn);

  wrap.appendChild(soulSection);

  const imgApiKeyInput = el('input', {
    className: 'input',
    type: 'password',
    placeholder: imageConfig && imageConfig.has_api_key ? '••••••••••••••••' : 'fal_...',
  });
  const imgModelInput = el('input', {
    className: 'input',
    type: 'text',
    value: (imageConfig && imageConfig.model) || '',
    placeholder: 'fal-ai/flux/schnell',
  });
  const imgEditModelInput = el('input', {
    className: 'input',
    type: 'text',
    value: (imageConfig && imageConfig.edit_model) || '',
    placeholder: 'fal-ai/nano-banana-2/edit',
  });

  let imgSafety = imageConfig?.enable_safety_checker ?? null;
  const imgSafetyBtn = safetyToggle(imgSafety, 'Default', (v) => { imgSafety = v; });

  const imgTimeoutInput = el('input', {
    className: 'input',
    type: 'number',
    value: (imageConfig && imageConfig.timeout_seconds) || 120,
    min: '10',
    max: '300',
    style: { width: '100px' },
  });

  const imgSaveBtn = el('button', {
    className: 'btn btn-sm',
    type: 'button',
    style: { marginTop: 'var(--sp-3)' },
    onClick: async () => {
      imgSaveBtn.disabled = true;
      imgSaveBtn.textContent = 'Saving...';
      try {
        const data = {};
        const keyVal = imgApiKeyInput.value.trim();
        if (keyVal) data.api_key = keyVal;
        const modelVal = imgModelInput.value.trim();
        if (modelVal) data.model = modelVal;
        const editModelVal = imgEditModelInput.value.trim();
        if (editModelVal) data.edit_model = editModelVal;
        // Always send enable_safety_checker: null means clear, true/false means set
        data.enable_safety_checker = imgSafety;
        const timeoutVal = parseInt(imgTimeoutInput.value, 10);
        if (timeoutVal > 0) data.timeout_seconds = timeoutVal;
        await API.setImageConfig(data);
        if (keyVal) imgApiKeyInput.value = '';
        toast('Image config saved', 'success');
      } catch (err) {
        toast('Failed to save image config: ' + err.message, 'error');
      } finally {
        imgSaveBtn.disabled = false;
        imgSaveBtn.textContent = 'Save';
      }
    },
  }, 'Save');

  const imgSection = section('IMAGE GENERATION',
    el('div', { style: { display: 'flex', flexDirection: 'column', gap: 'var(--sp-4)' } },
      el('div', { className: 'input-group' },
        el('label', { className: 'input-label' }, 'API Key (fal.ai)'),
        imgApiKeyInput,
        el('span', { className: 'input-hint' },
          imageConfig && imageConfig.has_api_key
            ? 'A key is configured. Enter a new value to replace it.'
            : 'Enter your fal.ai API key to enable image generation.'),
      ),
      field('Model', imgModelInput, 'Default: fal-ai/flux/schnell'),
      field('Edit Model', imgEditModelInput, 'Default: fal-ai/nano-banana-2/edit'),
      el('div', { style: { display: 'flex', gap: 'var(--sp-6)', alignItems: 'flex-start' } },
        field('Safety Checker', imgSafetyBtn),
        field('Timeout (seconds)', imgTimeoutInput),
      ),
      imgSaveBtn,
    ),
  );
  wrap.appendChild(imgSection);

  const configDetails = el('details', { className: 'settings-section', style: { marginTop: 'var(--sp-4)' } });
  const configSummary = el('summary', {
    className: 'mono-label',
    style: { cursor: 'pointer', userSelect: 'none' },
  }, 'RAW CONFIG');
  configDetails.appendChild(configSummary);

  configDetails.appendChild(
    el('div', {
      style: { marginBottom: 'var(--sp-3)', fontSize: 'var(--text-xs)', color: 'var(--cream-muted)' },
    }, 'Advanced: edit the raw TOML configuration file.'),
  );

  const configTextarea = el('textarea', {
    className: 'code-editor',
    style: { width: '100%', minHeight: '300px' },
  });
  configTextarea.value = configData || '';
  let loadedConfig = configTextarea.value;
  configDetails.appendChild(configTextarea);

  async function refreshUneditedConfig() {
    if (!wrap.isConnected) {
      document.removeEventListener('vespra:config-changed', refreshUneditedConfig);
      return;
    }
    const latest = await API.getConfig().catch(() => null);
    if (latest === null || configTextarea.value !== loadedConfig) return;
    configTextarea.value = latest;
    loadedConfig = configTextarea.value;
  }
  document.addEventListener('vespra:config-changed', refreshUneditedConfig);

  const configSaveBtn = el('button', {
    className: 'btn btn-sm',
    type: 'button',
    style: { marginTop: 'var(--sp-3)' },
    onClick: async () => {
      configSaveBtn.disabled = true;
      configSaveBtn.textContent = 'Saving...';
      try {
        const latest = await API.getConfig();
        if (latest.replace(/\r\n?/g, '\n') !== loadedConfig) {
          throw new Error('the file changed while you were editing. Copy your edits, reload the page and add them again.');
        }
        const saved = configTextarea.value;
        await API.setConfig(saved);
        loadedConfig = saved;
        toast('Config saved and reloaded', 'success');
      } catch (err) {
        toast('Failed to save config: ' + err.message, 'error');
      } finally {
        configSaveBtn.disabled = false;
        configSaveBtn.textContent = 'Save Config';
      }
    },
  }, 'Save Config');
  configDetails.appendChild(configSaveBtn);

  wrap.appendChild(configDetails);
}
