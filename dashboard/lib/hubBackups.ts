import { API_BASE, request } from '@/lib/api';

export interface BackupCopy {
  node_id: string;
  job_id: string;
  status: 'sending' | 'stored' | 'failed';
  error?: string;
  at: string;
}

export interface HubBackup {
  name: string;
  created_at: string;
  size_bytes: number;
  key_id: string;
  hub_version: string;
  copies: BackupCopy[] | null;
}

export interface HubBackupState {
  on: boolean;
  running: boolean;
  error: string;
  folder: string;
  keep_daily: number;
  keep_weekly: number;
  run_hour: number; // UTC
  key_id?: string;
  key_at?: string;
  local?: string; // the one backup the Hub itself has
  restored_at: string | null;
  nodes: { id: string; hostname: string; online: boolean; chosen: boolean; waiting: boolean }[];
  backups: HubBackup[];
}

const send = <T>(method: string, path: string, body?: unknown) =>
  request<T>(`/hub-backups${path}`, { method, body: body === undefined ? undefined : JSON.stringify(body) });

export const hubBackupApi = {
  get: () => request<HubBackupState>('/hub-backups'),
  setNodes: (nodes: string[]) => send<HubBackupState>('PUT', '/nodes', { nodes }),
  newKey: () => send<{ recovery_key: string; key_id: string }>('POST', '/key'),
  confirmKey: (tail: string) => send<HubBackupState>('POST', '/key/confirm', { tail }),
  run: () => send<HubBackupState>('POST', '/run'),
  stopWaiting: () => send<HubBackupState>('POST', '/stop-waiting'),
  downloadUrl: (name: string) => `${API_BASE}/hub-backups/${encodeURIComponent(name)}/download`,
};
