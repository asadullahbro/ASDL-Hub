import { request } from '@/lib/api';

export interface HubPluginField {
  key: string;
  label: string;
  placeholder?: string;
  help?: string;
  default?: string;
  secret?: boolean;
  required?: boolean;
}

// A plugin of the Hub itself: installed, or on offer in the catalog.
export interface HubPlugin {
  id: string;
  name: string;
  description: string;
  version: string;
  scopes: string[] | null;
  public?: boolean;
  setup?: string[];
  settings?: HubPluginField[];
  channel?: { description: string };
  installed: boolean;
  enabled: boolean;
  running: boolean;
  problem?: string;
  update?: string;
  new_scopes?: string[];
  values?: Record<string, string>;
  // Part of the Hub: nothing to download, and it updates with the Hub.
  builtin?: boolean;
  page?: string;
  remove_note?: string;
  info?: { ready: boolean; status: string; links: { label: string; url: string }[] | null };
}

export interface HubPluginList {
  plugins: HubPlugin[];
  catalog_error?: string;
}

// Fired when the menu may have to show other pages.
export const PAGES_CHANGED = 'hub-plugins-changed';

const on = (id: string, rest = '') => `/hub-plugins/${encodeURIComponent(id)}${rest}`;
const send = async (method: string, path: string, body?: unknown) => {
  const list = await request<HubPluginList>(path, { method, body: body === undefined ? undefined : JSON.stringify(body) });
  window.dispatchEvent(new Event(PAGES_CHANGED));
  return list;
};

// Saving settings fails with status 409 when the plugin has a question first; "confirmed" is the yes.
// Every change answers with the new list.
export const hubPluginApi = {
  list: (refresh = false) => request<HubPluginList>(`/hub-plugins${refresh ? '?refresh=1' : ''}`),
  pages: () => request<{ pages: string[] }>('/hub-plugins/pages'),
  install: (id: string) => send('POST', on(id, '/install')),
  update: (id: string) => send('POST', on(id, '/update')),
  setEnabled: (id: string, enabled: boolean) => send('PUT', on(id, '/enabled'), { enabled }),
  save: (id: string, settings: Record<string, string>, confirmed = false) => send('PUT', on(id, '/settings'), { settings, confirmed }),
  remove: (id: string) => send('DELETE', on(id)),
};
