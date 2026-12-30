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
  info?: { ready: boolean; status: string; links: { label: string; url: string }[] | null };
}

export interface HubPluginList {
  plugins: HubPlugin[];
  catalog_error?: string;
}

const on = (id: string, rest = '') => `/hub-plugins/${encodeURIComponent(id)}${rest}`;
const send = (method: string, path: string, body?: unknown) =>
  request<HubPluginList>(path, { method, body: body === undefined ? undefined : JSON.stringify(body) });

// Every change answers with the new list.
export const hubPluginApi = {
  list: (refresh = false) => request<HubPluginList>(`/hub-plugins${refresh ? '?refresh=1' : ''}`),
  install: (id: string) => send('POST', on(id, '/install')),
  update: (id: string) => send('POST', on(id, '/update')),
  setEnabled: (id: string, enabled: boolean) => send('PUT', on(id, '/enabled'), { enabled }),
  save: (id: string, settings: Record<string, string>) => send('PUT', on(id, '/settings'), { settings }),
  remove: (id: string) => send('DELETE', on(id)),
};
