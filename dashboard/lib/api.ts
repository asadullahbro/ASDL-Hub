// lib/api.ts
import {
  Node,
  Job,
  Stats,
  CreateJobInput,
  JobLogsResponse,
  User,
  LoginResponse,
  Project,
  NodeDetail,
  NodesUptime,
  AdviceReport,
  NodeSamples,
  NodeBalance,
  PlacementState,
  RebalanceMove,
  StatusReport,
  Migration,
  ProjectHealth,
  PaginatedResponse,
  Container,
  AllNodesHealthResponse,
  ClusterStatus,
  PermanentToken,
  MCPToken,
  MCPScope,
  TokenScope,
  NodeHealth,
  AllProjectsHealthResponse,
  EnrollmentToken,
  OIDCDeployment,
  AllowedRepo,
  GitHubToken,
  NodeConnection,
  MaintenanceResult,
  Plugin,
  ProjectPlugin,
  SnapshotOverview,
  NotificationType,
  NotificationEvent,
  NotificationChannel,
  NotificationChannelInput,
  SignInSession,
  Passkey,
  RemovedNode,
} from '@/types';

export const API_BASE = typeof window !== 'undefined'
    ? `${window.location.origin}/api/v1`
    : '/api/v1';

export interface SystemVersion {
  current: string;
  latest: string;
  update_available: boolean;
  release_url: string;
  notes: string;
  checked_at: string;
  check_error: string;
  can_update: boolean;
  upgrading: string;
  // Jobs the update is waiting on before it restarts the Hub.
  waiting_for_jobs?: number;
}

export class ApiError extends Error {
  constructor(public status: number, message: string) {
    super(message);
    this.name = 'ApiError';
  }
}

// Fired when the Hub refuses this browser's session; AuthProvider then shows
// the sign-in page.
export const SIGNED_OUT_EVENT = 'asdl:signed-out';

// Earlier versions kept the login token and user in localStorage, where any
// script on the page could read them. The session is now an HttpOnly cookie;
// this clears what an old visit left behind.
export function forgetLegacyLogin() {
  try {
    localStorage.removeItem('token');
    localStorage.removeItem('user');
  } catch {
    /* no storage: nothing to forget */
  }
}

export async function request<T>(
  endpoint: string,
  options?: RequestInit
): Promise<T> {
  const url = `${API_BASE}${endpoint}`;
  // The session rides in an HttpOnly cookie the browser sends itself;
  // X-Requested-With marks the request as the dashboard's own.
  const response = await fetch(url, {
    credentials: 'include',
    ...options,
    headers: {
      'Content-Type': 'application/json',
      'X-Requested-With': 'asdl',
      ...(options?.headers as Record<string, string> | undefined),
    },
  });

  if (response.status === 401) {
    const body = await response.json().catch(() => ({}));
    // The Hub marks the answer signed_out when the token itself is no good
    // (revoked, expired, ended elsewhere): go to the sign-in page, instead of
    // polling on with it. Other 401s, like a wrong password in a confirm box,
    // leave the session alone.
    if ((body.signed_out || endpoint === '/auth/me') && typeof window !== 'undefined') {
      window.dispatchEvent(new Event(SIGNED_OUT_EVENT));
    }
    throw new ApiError(401, body.error || 'Unauthorized');
  }

  if (!response.ok) {
    const error = await response.json().catch(() => ({ error: 'Unknown error' }));
    throw new ApiError(response.status, error.error || error.message || 'Request failed');
  }

  if (response.status === 204) {
    return {} as T;
  }

  return response.json();
}

export const api = {
  // Hub version and updates
  getSystemVersion: (refresh = false): Promise<SystemVersion> =>
    request<SystemVersion>(`/system/version${refresh ? '?refresh=1' : ''}`),

  // Plugins
  getPlugins: (): Promise<Plugin[]> => request<Plugin[]>('/plugins'),

  // Admin: add a custom plugin from its JSON description.
  addCustomPlugin: (manifest: unknown): Promise<Plugin> =>
    request<Plugin>('/plugins/custom', { method: 'POST', body: JSON.stringify(manifest) }),

  getProjectPlugins: (projectId: string): Promise<ProjectPlugin[]> =>
    request<ProjectPlugin[]>(`/projects/${projectId}/plugins`),

  // Both redeploy the project so the change takes effect.
  attachPlugin: (
    projectId: string,
    pluginId: string,
    vars: { key: string; value: string }[] = [],
    route: { domain?: string; route_path?: string } = {},
  ): Promise<{ redeploying: boolean }> =>
    request<{ redeploying: boolean }>(`/projects/${projectId}/plugins`, {
      method: 'POST',
      body: JSON.stringify({ plugin_id: pluginId, vars, ...route }),
    }),

  detachPlugin: (projectId: string, pluginId: string): Promise<{ redeploying: boolean }> =>
    request<{ redeploying: boolean }>(`/projects/${projectId}/plugins/${pluginId}`, { method: 'DELETE' }),

  // Change an attached plugin's settings (only the ones sent); the project redeploys.
  updatePluginVars: (projectId: string, pluginId: string, vars: { key: string; value: string }[]): Promise<{ redeploying?: boolean }> =>
    request<{ redeploying?: boolean }>(`/projects/${projectId}/plugins/${pluginId}`, { method: 'PUT', body: JSON.stringify({ vars }) }),

  // Plugin snapshots (data kept on the Hub)
  getSnapshots: (projectId: string): Promise<SnapshotOverview> =>
    request<SnapshotOverview>(`/projects/${projectId}/snapshots`),
  takeSnapshot: (projectId: string, pluginId: string): Promise<{ job_id: string }> =>
    request<{ job_id: string }>(`/projects/${projectId}/snapshots`, { method: 'POST', body: JSON.stringify({ plugin_id: pluginId }) }),
  restoreSnapshot: (projectId: string, snapshotId: string): Promise<{ generation: number; redeploying: boolean }> =>
    request<{ generation: number; redeploying: boolean }>(`/projects/${projectId}/snapshots/${snapshotId}/restore`, { method: 'POST', body: '{}' }),
  deleteSnapshot: (projectId: string, snapshotId: string): Promise<void> =>
    request<void>(`/projects/${projectId}/snapshots/${snapshotId}`, { method: 'DELETE' }),
  deleteSnapshots: (projectId: string, pluginId: string): Promise<{ deleted: number }> =>
    request<{ deleted: number }>(`/projects/${projectId}/snapshots?plugin_id=${encodeURIComponent(pluginId)}`, { method: 'DELETE' }),
  snapshotDownloadUrl: (projectId: string, snapshotId: string): string =>
    `${API_BASE}/projects/${projectId}/snapshots/${snapshotId}/download`,

  removeCustomPlugin: (id: string): Promise<void> =>
    request<void>(`/plugins/custom/${id}`, { method: 'DELETE' }),

  // Notifications (admin)
  getNotificationTypes: (): Promise<{ types: NotificationType[]; events: NotificationEvent[] }> =>
    request<{ types: NotificationType[]; events: NotificationEvent[] }>('/notifications/types'),

  // Admin: add (or replace) a custom notification plugin from its JSON.
  addNotificationPlugin: (manifest: unknown): Promise<NotificationType> =>
    request<NotificationType>('/notifications/types', { method: 'POST', body: JSON.stringify(manifest) }),

  removeNotificationPlugin: (id: string): Promise<void> =>
    request<void>(`/notifications/types/${id}`, { method: 'DELETE' }),

  getNotificationChannels: (): Promise<NotificationChannel[]> =>
    request<NotificationChannel[]>('/notifications'),

  createNotificationChannel: (input: NotificationChannelInput): Promise<NotificationChannel> =>
    request<NotificationChannel>('/notifications', { method: 'POST', body: JSON.stringify(input) }),

  updateNotificationChannel: (id: string, input: NotificationChannelInput): Promise<NotificationChannel> =>
    request<NotificationChannel>(`/notifications/${id}`, { method: 'PUT', body: JSON.stringify(input) }),

  deleteNotificationChannel: (id: string): Promise<void> =>
    request<void>(`/notifications/${id}`, { method: 'DELETE' }),

  // Sends a test message now; rejects with what the service answered.
  testNotificationChannel: (id: string): Promise<{ sent: boolean }> =>
    request<{ sent: boolean }>(`/notifications/${id}/test`, { method: 'POST' }),

  // Node operations
  getNodeConnection: (id: string): Promise<NodeConnection> =>
    request<NodeConnection>(`/nodes/${id}/connection`),

  // Admin: forget a node (its apps must have moved off it first). With uninstall, the Hub waits up to 45 seconds
  // for the node's agent to uninstall itself first.
  removeNode: (id: string, uninstall: boolean): Promise<{ removed: string; uninstalled?: boolean; uninstall_note?: string }> =>
    request(`/nodes/${id}?uninstall=${uninstall}`, { method: 'DELETE' }),

  getRemovedNodes: (): Promise<RemovedNode[]> => request<RemovedNode[]>('/nodes/removed'),
  // Hostnames by node ID, also of removed nodes: their jobs are still listed.
  getNodeNames: async (): Promise<Record<string, string>> => {
    const [nodes, removed] = await Promise.all([api.getNodes(), api.getRemovedNodes().catch((): RemovedNode[] => [])]);
    return Object.fromEntries([...removed.map(r => [r.id, `${r.hostname} (removed)`]), ...nodes.map(n => [n.id, n.hostname])]);
  },
  restoreNodeHistory: (id: string, removedId: string): Promise<{ restored: string }> =>
    request(`/nodes/${id}/restore-history`, { method: 'POST', body: JSON.stringify({ removed_id: removedId }) }),
  deleteRemovedNode: (removedId: string): Promise<{ status: string }> =>
    request(`/nodes/removed/${removedId}`, { method: 'DELETE' }),

  setNodeMaintenance: (id: string, enabled: boolean): Promise<MaintenanceResult> =>
    request<MaintenanceResult>(`/nodes/${id}/maintenance`, {
      method: 'PUT',
      body: JSON.stringify({ enabled }),
    }),

  setNodeParallelJobs: (id: string, parallelJobs: number): Promise<{ parallel_jobs: number }> =>
    request<{ parallel_jobs: number }>(`/nodes/${id}/parallel-jobs`, {
      method: 'PUT',
      body: JSON.stringify({ parallel_jobs: parallelJobs }),
    }),

  // Both return a job; follow it with getJob / getJobLogs.
  requestContainerLogs: (nodeId: string, name: string, lines = 200): Promise<{ job_id: string }> =>
    request<{ job_id: string }>(`/nodes/${nodeId}/containers/${encodeURIComponent(name)}/logs?lines=${lines}`, { method: 'POST' }),

  restartNodeContainer: (nodeId: string, name: string): Promise<{ job_id: string }> =>
    request<{ job_id: string }>(`/nodes/${nodeId}/containers/${encodeURIComponent(name)}/restart`, { method: 'POST' }),

  startSystemUpdate: (): Promise<{ upgrading: string; waiting_for_jobs?: number }> =>
    request<{ upgrading: string; waiting_for_jobs?: number }>('/system/update', { method: 'POST' }),

  // Auth
  // remember: stay signed in for 30 days instead of one.
  login: (username: string, password: string, remember = false): Promise<LoginResponse> =>
    request<LoginResponse>('/auth/login', {
      method: 'POST',
      body: JSON.stringify({ username, password, remember }),
    }),

  loginTwoFactor: (mfaToken: string, code: string, remember = false): Promise<{ user: User }> =>
    request('/auth/2fa/login', {
      method: 'POST',
      body: JSON.stringify({ mfa_token: mfaToken, code, remember }),
    }),

  logout: (): Promise<{ message: string }> =>
    request('/auth/logout', { method: 'POST' }),

  // Passkey sign-in: the options go to navigator.credentials.get.
  beginPasskeyLogin: (): Promise<{ ceremony: string; options: unknown }> =>
    request('/auth/passkey/login/begin', { method: 'POST' }),

  finishPasskeyLogin: (ceremony: string, credential: unknown, remember = false): Promise<{ user: User }> =>
    request('/auth/passkey/login/finish', {
      method: 'POST',
      body: JSON.stringify({ ceremony, credential, remember }),
    }),

  // Passkeys of the signed-in user
  listPasskeys: (): Promise<Passkey[]> => request('/auth/passkeys'),

  beginPasskeyRegistration: (password: string, code: string): Promise<{ ceremony: string; options: unknown }> =>
    request('/auth/passkeys/register/begin', { method: 'POST', body: JSON.stringify({ password, code }) }),

  finishPasskeyRegistration: (ceremony: string, name: string, credential: unknown): Promise<Passkey> =>
    request('/auth/passkeys/register/finish', { method: 'POST', body: JSON.stringify({ ceremony, name, credential }) }),

  deletePasskey: (id: string): Promise<{ message: string }> =>
    request(`/auth/passkeys/${id}`, { method: 'DELETE' }),

  // Where the signed-in user is signed in
  listSessions: (): Promise<SignInSession[]> => request('/auth/sessions'),

  revokeSession: (id: string): Promise<{ message: string }> =>
    request(`/auth/sessions/${id}`, { method: 'DELETE' }),

  revokeOtherSessions: (): Promise<{ signed_out: number }> =>
    request('/auth/sessions/revoke-others', { method: 'POST' }),

  getMe: (): Promise<User> =>
    request<User>('/auth/me'),

  // Signing the command line in through the browser
  getCLIRequest: (code: string): Promise<{ machine: string; ip: string; created_at: string; expires_at: string; status: string }> =>
    request(`/auth/cli/request?code=${encodeURIComponent(code)}`),

  approveCLI: (code: string): Promise<{ message: string }> =>
    request('/auth/cli/approve', { method: 'POST', body: JSON.stringify({ code }) }),

  denyCLI: (code: string): Promise<{ message: string }> =>
    request('/auth/cli/deny', { method: 'POST', body: JSON.stringify({ code }) }),

  // Two-factor sign-in
  setupTwoFactor: (): Promise<{ secret: string; uri: string }> =>
    request('/auth/2fa/setup', { method: 'POST' }),

  enableTwoFactor: (code: string): Promise<{ recovery_codes: string[] }> =>
    request('/auth/2fa/enable', { method: 'POST', body: JSON.stringify({ code }) }),

  disableTwoFactor: (password: string, code: string): Promise<{ message: string }> =>
    request('/auth/2fa/disable', { method: 'POST', body: JSON.stringify({ password, code }) }),

  resetUserTwoFactor: (userId: string): Promise<{ message: string }> =>
    request(`/settings/users/${userId}/2fa`, { method: 'DELETE' }),

  // Nodes
  getNodes: (): Promise<Node[]> =>
    request<Node[]>('/nodes'),

  getNode: (id: string): Promise<Node> =>
    request<Node>(`/nodes/${id}`),

  getNodeDetails: (id: string): Promise<NodeDetail> =>
    request<NodeDetail>(`/nodes/${id}`),

  // Availability of every node, and one node's outage history (Hubs from v0.17.0)
  getNodesUptime: (): Promise<NodesUptime> =>
    request<NodesUptime>('/nodes/uptime'),

  // What each machine, the Hub server included, should be told about its resources.
  getAdvice: (): Promise<AdviceReport> =>
    request<AdviceReport>('/advice'),

  getNodeOutages: (id: string): Promise<NodeDetail> =>
    request<NodeDetail>(`/nodes/${id}/details`),

  // Load readings for a node's graphs, oldest first (Hubs from the release that added them)
  getNodeSamples: (id: string, hours: number): Promise<NodeSamples> =>
    request<NodeSamples>(`/nodes/${id}/samples?hours=${hours}`),

  // The status page: the public one (404 until an admin makes it public), and the logged-in one with every app
  getPublicStatus: (): Promise<StatusReport> =>
    request<StatusReport>('/status/apps'),

  getInternalStatus: (): Promise<StatusReport> =>
    request<StatusReport>('/status/apps/internal'),

  getProjectsByNode: (nodeId: string): Promise<Project[]> =>
    request<Project[]>(`/nodes/${nodeId}/projects`),

  getNodeHealth: (nodeId: string): Promise<NodeHealth> =>
    request<NodeHealth>(`/nodes/${nodeId}/health`),

  checkAllNodesHealth: (): Promise<AllNodesHealthResponse> =>
    request<AllNodesHealthResponse>('/nodes/health/check-all', { method: 'POST' }),

  // Cluster
  getStatus: (): Promise<ClusterStatus> =>
    request<ClusterStatus>('/status'),

  forceUpdateAgents: (): Promise<any> =>
    request('/agents/deploy', { method: 'POST' }),

  // Jobs
  getJobs: (page?: number, limit?: number): Promise<PaginatedResponse<Job>> => {
    const params = new URLSearchParams();
    if (page) params.append('page', page.toString());
    if (limit) params.append('limit', limit.toString());
    return request<PaginatedResponse<Job>>(`/jobs?${params.toString()}`);
  },

  getJob: (id: string): Promise<Job> =>
    request<Job>(`/jobs/${id}`),

  getJobLogs: (id: string): Promise<JobLogsResponse> =>
    request<JobLogsResponse>(`/jobs/${id}/logs`),

  createJob: (data: CreateJobInput): Promise<Job> =>
    request<Job>('/jobs', {
      method: 'POST',
      body: JSON.stringify(data),
    }),

  // Projects
  getProjects: (page?: number, limit?: number): Promise<PaginatedResponse<Project>> => {
    const params = new URLSearchParams();
    if (page) params.append('page', page.toString());
    if (limit) params.append('limit', limit.toString());
    return request<PaginatedResponse<Project>>(`/projects?${params.toString()}`);
  },

  getProject: (id: string): Promise<Project> =>
    request<Project>(`/projects/${id}`),

  getProjectHealth: (projectId: string): Promise<ProjectHealth> =>
    request<ProjectHealth>(`/projects/${projectId}/health`),

  getAllProjectHealth: (): Promise<AllProjectsHealthResponse> =>
    request<AllProjectsHealthResponse>('/projects/health/all'),

  checkProjectHealth: (projectId?: string): Promise<any> =>
    request('/projects/health/check', {
      method: 'POST',
      body: JSON.stringify(projectId ? { project_id: projectId } : {}),
    }),

  updateProject: (id: string, data: Partial<Project>): Promise<Project> =>
    request<Project>(`/projects/${id}`, {
      method: 'PUT',
      body: JSON.stringify(data),
    }),

  deleteProject: (id: string): Promise<void> =>
    request<void>(`/projects/${id}`, { method: 'DELETE' }),

  redeployProject: (id: string): Promise<{ job_id: string; node_id: string }> =>
    request<{ job_id: string; node_id: string }>(`/projects/${id}/redeploy`, { method: 'POST' }),

  // Migrations
  getMigrations: (page?: number, limit?: number): Promise<PaginatedResponse<Migration>> => {
    const params = new URLSearchParams();
    if (page) params.append('page', page.toString());
    if (limit) params.append('limit', limit.toString());
    return request<PaginatedResponse<Migration>>(`/migrations?${params.toString()}`);
  },

  getMigration: (id: string): Promise<Migration> =>
    request<Migration>(`/migrations/${id}`),

  triggerMigration: (projectId: string, targetNodeId: string): Promise<any> =>
    request('/migrations', {
      method: 'POST',
      body: JSON.stringify({
        project_id: projectId,
        target_node_id: targetNodeId,
      }),
    }),

  // Containers
  getContainers: (nodeId?: string): Promise<Container[]> => {
    const params = new URLSearchParams();
    if (nodeId) params.append('node_id', nodeId);
    const qs = params.toString();
    return request<Container[]>(`/containers${qs ? `?${qs}` : ''}`);
  },

  stopContainer: (id: string): Promise<any> =>
    request(`/containers/${id}/stop`, { method: 'POST' }),

  startContainer: (id: string): Promise<any> =>
    request(`/containers/${id}/start`, { method: 'POST' }),

  restartContainer: (id: string): Promise<any> =>
    request(`/containers/${id}/restart`, { method: 'POST' }),

  // Stats
  // Job totals count from the viewer's local midnight.
  getStats: (): Promise<Stats> => {
    const midnight = new Date();
    midnight.setHours(0, 0, 0, 0);
    return request<Stats>(`/stats?since=${encodeURIComponent(midnight.toISOString())}`);
  },
  //settings
  // Settings — add these inside the `api` object, after getStats

// Sudo verify
verifyPassword: (password: string): Promise<{ verified: boolean }> =>
  request('/settings/verify-password', {
    method: 'POST',
    body: JSON.stringify({ password }),
  }),

// Permanent tokens
listTokens: (): Promise<PermanentToken[]> =>
  request<PermanentToken[]>('/settings/tokens'),

generateToken: (name: string, scope: TokenScope, password: string): Promise<{ token: string; meta: PermanentToken }> =>
  request('/settings/tokens', {
    method: 'POST',
    body: JSON.stringify({ name, scope, password }),
  }),

revokeToken: (id: string): Promise<{ revoked: boolean }> =>
  request(`/settings/tokens/${id}`, { method: 'DELETE' }),

// MCP tokens (for AI)
listMCPTokens: (): Promise<{ tokens: MCPToken[]; scopes: MCPScope[] }> =>
  request('/mcp/tokens'),

createMCPToken: (body: { name: string; scopes: string[]; apps: string[]; expires_days: number; acknowledge_exec?: boolean }): Promise<{ token: string }> =>
  request('/mcp/tokens', { method: 'POST', body: JSON.stringify(body) }),

revokeMCPToken: (id: string): Promise<{ revoked: boolean }> =>
  request(`/mcp/tokens/${id}`, { method: 'DELETE' }),

// GitHub token
getGitHubToken: (): Promise<{ token: string; set: boolean }> =>
  request('/settings/github-token'),

setGitHubToken: (token: string, password: string): Promise<{ set: boolean }> =>
  request('/settings/github-token', {
    method: 'POST',
    body: JSON.stringify({ token, password }),
  }),

// Master node
getMasterNode: (): Promise<{ master_node: Node | null }> =>
  request('/settings/master-node'),

setMasterNode: (node_id: string): Promise<{ set: boolean }> =>
  request('/settings/master-node', {
    method: 'POST',
    body: JSON.stringify({ node_id }),
  }),

clearMasterNode: (): Promise<{ cleared: boolean }> =>
  request('/settings/master-node', { method: 'DELETE' }),

// Placement: default (master, then healthiest) or balanced (spread by RAM)
getPlacement: (): Promise<PlacementState> => request('/settings/placement'),

setPlacementMode: (mode: 'default' | 'balanced'): Promise<{ mode: string }> =>
  request('/settings/placement', { method: 'PUT', body: JSON.stringify({ mode }) }),

previewRebalance: (): Promise<{ moves: RebalanceMove[]; nodes: NodeBalance[] }> =>
  request('/settings/placement/rebalance'),

runRebalance: (): Promise<{ moves: RebalanceMove[] }> =>
  request('/settings/placement/rebalance', { method: 'POST' }),

// Users
listUsers: (): Promise<User[]> =>
  request<User[]>('/settings/users'),

createUser: (data: {
  username: string;
  email: string;
  password: string;
  role: string;
}): Promise<User> =>
  request<User>('/settings/users', {
    method: 'POST',
    body: JSON.stringify(data),
  }),

changePassword: (userId: string, password: string): Promise<{ updated: boolean }> =>
  request(`/settings/users/${userId}/password`, {
    method: 'PUT',
    body: JSON.stringify({ password }),
  }),

changeRole: (userId: string, role: string): Promise<{ updated: boolean }> =>
  request(`/settings/users/${userId}/role`, {
    method: 'PUT',
    body: JSON.stringify({ role }),
  }),

deleteUser: (userId: string): Promise<{ deleted: boolean }> =>
  request(`/settings/users/${userId}`, { method: 'DELETE' }),

// The public status page: whether visitors who aren't signed in can see it
getStatusPageSetting: (): Promise<{ public: boolean }> =>
  request('/settings/status-page'),

setStatusPageSetting: (isPublic: boolean): Promise<{ public: boolean }> =>
  request('/settings/status-page', { method: 'PUT', body: JSON.stringify({ public: isPublic }) }),

// Nginx
updateNginx: (): Promise<{ message: string }> =>
  request('/nginx/update', { method: 'POST' }),

// Agent deploy
deployAgents: (): Promise<{ message: string; dispatched: number; total: number }> =>
  request('/agents/deploy', { method: 'POST' }),
// Enrollment
listEnrollmentTokens: (): Promise<EnrollmentToken[]> =>
  request<EnrollmentToken[]>('/enrollment/tokens'),

createEnrollmentToken: (label: string): Promise<EnrollmentToken> =>
  request<EnrollmentToken>('/enrollment/tokens', {
    method: 'POST',
    body: JSON.stringify({ label }),
  }),

revokeEnrollmentToken: (id: string): Promise<{ revoked: boolean }> =>
  request(`/enrollment/tokens/${id}`, { method: 'DELETE' }),

//github
listAllowed: (): Promise<AllowedRepo[]> =>
  request<AllowedRepo[]>('/deploy/allowed'),

addAllowed: (data: { repository: string; environment: string }): Promise<AllowedRepo> =>
  request<AllowedRepo>('/deploy/allowed', {
    method: 'POST',
    body: JSON.stringify(data),
  }),

removeAllowed: (id: string): Promise<{ deleted: boolean }> =>
  request(`/deploy/allowed/${id}`, { method: 'DELETE' }),

listDeployHistory: (): Promise<OIDCDeployment[]> =>
  request<OIDCDeployment[]>('/deploy/history'),

listGitHubTokens: (): Promise<GitHubToken[]> =>
  request<GitHubToken[]>('/deploy/tokens'),

addGitHubToken: (data: { label: string; token: string }): Promise<GitHubToken> =>
  request<GitHubToken>('/deploy/tokens', {
    method: 'POST',
    body: JSON.stringify(data),
  }),

removeGitHubToken: (id: string): Promise<{ deleted: boolean }> =>
  request(`/deploy/tokens/${id}`, { method: 'DELETE' }),
};
