import { API } from './api.js';
import { esc, toast, loading, emptyState } from './components.js';

export async function loadAgent(container, id) {
  container.appendChild(loading());
  let agent;
  try {
    agent = (await API.listAgents()).find(a => a.id === id);
  } catch (err) {
    toast('Failed to load agents: ' + err.message, 'error');
    container.innerHTML = '';
    container.appendChild(emptyState('!', 'Failed to load', 'Could not fetch agent data.'));
    return null;
  }
  container.innerHTML = '';
  if (!agent) container.appendChild(emptyState('?', 'Agent not found', 'No agent with ID "' + esc(id) + '".'));
  return agent;
}
