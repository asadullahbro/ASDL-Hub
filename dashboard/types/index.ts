// types/index.ts
export interface Node {
  id: string;
  hostname: string;
  vpn_ip: string;
  os: string;
  architecture: string;
  agent_version: string | null;
  maintenance?: boolean;
  maintenance_since?: string | null;
  maintenance_by?: string;
  // What the node's agent last reported running.
  containers?: NodeContainer[] | null;
  // How many jobs the node may run at once (1: one after another), and what its hardware suggests.
  parallel_jobs?: number;
  recommended_parallel_jobs?: number;
  cpu: number;
  cpu_cores?: number;
  memory_total: number;
  memory_used?: number;
  disk_total: number;
  disk_used?: number;
  online: boolean;
  last_heartbeat: string;
  capabilities: string[];
  uptime: number;
  status?: string;
  health_score?: number;
  health_details?: any;
  ping_latency?: number;
  wifi_signal?: number;
  load_avg_1?: number;
  load_avg_5?: number;
  load_avg_15?: number;
  failure_count?: number;
  max_failures?: number;
  last_check?: string;
  created_at: string;
  updated_at: string;
}

export interface JobPayload {
  image: string;
  container_name: string;
  source_node_ip: string;
  repository: string;
  branch: string;
  build_command: string;
  start_command: string;
  install_cmd: string;
  last_deployed: string;
  ports: string[] | null;
  volumes: string[] | null;
  env_vars: { key: string; value: string }[] | null;
  operation: string;
  migration_id: string;
}

export interface Job {
  id: string;
  node_id: string;
  type: string;
  status: 'pending' | 'running' | 'completed' | 'failed' | 'cancelled';
  command: string;
  payload: JobPayload | null;
  working_dir: string;
  environment: string[];
  logs: string;
  exit_code: number;
  retries: number;
  max_retries: number;
  timeout: number;
  created_at: string;
  started_at: string | null;
  completed_at: string | null;
}

export interface Stats {
  nodes: number;
  onlineNodes: number;
  jobs: number;
  success: number;
  failed: number;
  pending: number;
  running: number;
  projects: number;
  healthyProjects: number;
  unhealthyProjects: number;
}

export interface ClusterStatus {
  nodes: {
    hostname: string;
    online: boolean;
    ping_latency: number;
  }[];
  online: number;
  total: number;
}

export interface CreateJobInput {
  node_id: string;
  type: string;
  command: string;
  working_dir?: string;
  environment?: string[];
}

export interface JobLogsResponse {
  logs: string;
}

export interface User {
  id: string;
  username: string;
  email: string;
  role: string;
  created_at: string;
  totp_enabled?: boolean;
}

// A signed-in browser or command line (Settings → Security).
export interface SignInSession {
  id: string;
  device: string;
  method: 'password' | 'passkey' | 'cli' | '';
  remember: boolean;
  ip: string;
  last_ip: string;
  created_at: string;
  last_used_at: string;
  expires_at: string;
  current: boolean;
}

export interface Passkey {
  id: string;
  name: string;
  rp_id: string;
  created_at: string;
  last_used_at: string | null;
}

// The password step either signs in, or says a two-factor code is still needed.
export type LoginResponse =
  | { mfa_required?: false; user: User }
  | { mfa_required: true; mfa_token: string };

export interface Project {
  id: string;
  name: string;
  description: string;
  domain: string;
  // Serves the project under this path of its domain ("/api/"); "" = whole domain.
  route_path?: string;
  repository: string;
  node_id: string;
  status: string;
  health_status: string;
  image: string;
  ports: string[];
  auto_port?: boolean;
  // Stays on its node: failover and maintenance never move it elsewhere.
  pinned?: boolean;
  // Platforms the image is built for ("linux/amd64"); empty when not known yet.
  platforms?: string[] | null;
  // Allow running an image of another architecture under emulation.
  emulate?: boolean;
  // Values come back masked; sending a masked value back keeps it.
  env_vars?: { key: string; value: string }[] | null;
  uptime: number;
  last_deployed: string;
  created_at: string;
  updated_at: string;
}

export interface NodeDetail {
  node: Node;
  projects: Project[];
  containers: Container[];
  project_count: number;
  container_count: number;
  // Added with outage tracking; absent when talking to an older Hub.
  uptime?: NodeUptime;
  outages?: NodeOutage[];
  tracked_since?: string;
}

// One stretch during which a node sent no heartbeats.
export interface NodeOutage {
  id: number;
  node_id: string;
  started_at: string;
  ended_at: string | null; // null while the node is still offline
  seconds: number;
  // Guessed when the node returned; empty for outages from before causes were recorded.
  cause?: 'reboot' | 'weak_link' | 'connection' | '';
  wifi_at_start?: number; // last WiFi signal (0-100) before it went quiet; 0 when wired or unknown
  ping_at_start?: number; // last ping in ms before it went quiet
  // The agent said it was stopping on purpose just before; planned outages don't count against the node.
  planned?: boolean;
}

// One reading of a node's load, taken about once a minute (kept for two weeks).
export interface NodeSample {
  at: string;
  cpu_percent: number;
  memory_percent: number;
  disk_percent: number;
  load_1: number;
  ping_ms: number;
  wifi_signal: number; // 0 when the node is wired or does not report it
}

export interface NodeSamples {
  hours: number;
  samples: NodeSample[];
}

export interface NodeUptime {
  node_id: string;
  uptime_7d: number | null; // null for a node that never reported
  uptime_30d: number | null;
  outages_7d: number;
  last_outage: NodeOutage | null;
}

export interface NodesUptime {
  tracked_since: string; // outages before this were never recorded
  nodes: NodeUptime[];
}

export interface Migration {
  id: string;
  project_id: string;
  container_id: string;
  source_node_id: string;
  target_node_id: string;
  status: string;
  job_id: string;
  logs: string;
  created_at: string;
  completed_at: string | null;
}

export interface NodeHealthDetails {
  cpu_score: number;
  memory_score: number;
  disk_score: number;
  load_score: number;
  ping_score: number;
  wifi_score: number;
  heartbeat_score: number;
}

export interface ProjectHealth {
  project_id: string;
  name: string;
  status: string;
  health: string;
  node_id: string;
  last_check: string;
}

export interface NodeHealth {
  node_id: string;
  hostname: string;
  status: 'healthy' | 'degraded' | 'offline';
  health_score: number;
  online: boolean;
  last_heartbeat: string;
  health_details?: NodeHealthDetails;
}

export interface PaginatedResponse<T> {
  data: T[];
  pagination: {
    page: number;
    limit: number;
    total: number;
    pages: number;
  };
}

export interface Deployment {
  id: string;
  repository: string;
  branch: string;
  node_id: string;
  status: string;
  type: string;
  image_name: string;
  container_name: string;
  ports: string[];
  env_vars: any[];
  logs: string;
  job_id: string;
  created_at: string;
  started_at: string | null;
  completed_at: string | null;
}

export interface Container {
  id: string;
  node_id: string;
  name: string;
  image: string;
  status: string;
  ports?: string[];
}

export interface AllNodesHealthResponse {
  nodes: Array<{
    node_id: string;
    hostname: string;
    status: 'healthy' | 'degraded' | 'offline';
    health_score: number;
    online: boolean;
  }>;
  total: number;
}

export interface AllProjectsHealthResponse {
  projects: ProjectHealth[];
  total: number;
  healthy: number;
  unhealthy: number;
}
export type TokenScope = 'read' | 'operate' | 'admin';

// A token for an AI assistant's MCP connection.
export interface MCPScope { name: string; gives: string; risk: string }
export interface MCPToken {
  id: string;
  name: string;
  scopes: string[];
  apps: string[];
  expires_at: string | null;
  created_by: string;
  created_at: string;
  last_used_at: string | null;
  calls: number;
  revoked_at: string | null;
}

export interface PermanentToken {
  id: string;
  name: string;
  token_hint: string;
  scope: TokenScope;
  created_by: string;
  created_at: string;
}

export interface SettingsUser extends User {
  role: 'admin' | 'operator' | 'viewer';
}

export interface EnrollmentToken {
  id: string;
  token: string;
  label: string;
  used: boolean;
  used_by: string;
  created_by: string;
  expires_at: string;
  created_at: string;
  used_at: string | null;
}

export interface OIDCDeployment {
  id: string;
  repository: string;
  environment: string;
  project_id: string;
  node_id: string;
  sha: string;
  ref: string;
  workflow: string;
  run_id: string;
  image: string;
  status: string;
  error?: string;
  created_at: string;
}

export interface AllowedRepo {
  id: string;
  repository: string;
  environment: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface GitHubToken {
  id: string;
  label: string;
  token: string;
  created_at: string;
}
export interface NodeContainer {
  name: string;
  image: string;
  state: string;
  status: string;
  ports: string;
  managed: boolean;
  project_id?: string;
}

export interface NodeConnection {
  online: boolean;
  last_heartbeat: string;
  ping_latency: number;
  agent_version: string;
  wg_handshake?: string;
  wg_error?: string;
}

export interface MaintenanceResult {
  node: Node;
  moving: string[];
  stays: string[];
}

// A companion container attached to a project: runs next to it on its node,
// moves with it, and hands it environment variables (e.g. REDIS_URL).
export interface PluginVar {
  key: string;
  label: string;
  default?: string;
  secret?: boolean;
  required?: boolean;
  generate?: number;
}

export interface Plugin {
  id: string;
  name: string;
  description: string;
  image: string;
  port: number;
  command?: string[];
  env?: Record<string, string>;
  files?: { path: string; content: string }[];
  vars?: PluginVar[];
  provides: Record<string, string>;
  // Public plugins are served by the Hub at a domain+path chosen on attach.
  public?: boolean;
  builtin?: boolean;
  attached_to: string[];
}

// Copies of a plugin's data (e.g. Redis) kept on the Hub, so it survives a node failing or a move.
export interface PluginSnapshot {
  id: string;
  project_id: string;
  plugin_id: string;
  node_id: string;
  generation: number;
  trigger: 'scheduled' | 'move' | 'manual' | 'restore';
  size_bytes: number;
  sha256: string;
  created_at: string;
}

export interface SnapshotPlugin {
  plugin_id: string;
  persist: boolean;
  snapshots: boolean;
  interval_minutes: number;
  last_snapshot_at: string | null;
  age_seconds: number | null;
  healthy: boolean;
  items: PluginSnapshot[];
}

export interface SnapshotOverview {
  enabled: boolean;
  keep: number;
  max_mb: number;
  plugins: SnapshotPlugin[];
}

export interface ProjectPlugin {
  id: string;
  project_id: string;
  plugin_id: string;
  vars: { key: string; value: string }[];
  domain: string;
  route_path: string;
  host_port: number;
  created_at: string;
}

// Where the Hub sends alerts (Discord, Slack, Telegram, ntfy, email, webhook).
export interface NotificationField {
  key: string;
  label: string;
  placeholder?: string;
  help?: string;
  default?: string;
  secret?: boolean;
  required?: boolean;
}

export interface NotificationType {
  id: string;
  name: string;
  description: string;
  fields: NotificationField[];
  builtin?: boolean;
  // Custom plugins: the HTTP request they send (Go templates).
  request?: { method?: string; url: string; headers?: Record<string, string>; body?: string };
}

export interface NotificationEvent {
  id: string;
  label: string;
  description: string;
}

export interface NotificationChannel {
  id: string;
  name: string;
  type: string;
  // Secret values come back masked; sending them back unchanged keeps them.
  config: { key: string; value: string }[];
  events: string[];
  // Limits app events to these project IDs; empty = all projects.
  projects: string[];
  enabled: boolean;
  last_sent_at: string | null;
  last_error: string;
  created_at: string;
}

export interface NotificationChannelInput {
  name?: string;
  type?: string;
  config?: { key: string; value: string }[];
  events?: string[];
  projects?: string[];
  enabled?: boolean;
}

// The status page (GET /status/apps): what visitors see, never where an app runs.
export type AppState = 'operational' | 'degraded' | 'down';

export interface StatusApp {
  name: string;
  status: AppState;
  uptime_7d: number | null;
  uptime_30d: number | null;
}

export interface StatusIncident {
  app: string;
  started_at: string;
  ended_at: string | null; // null while it is still down
  seconds: number;
}

export interface StatusReport {
  updated_at: string;
  overall: AppState;
  apps: StatusApp[];
  incidents: StatusIncident[];
  tracked_since: string; // availability is counted from here
}

export interface NodeBalance {
  node_id: string;
  hostname: string;
  apps: number;
  memory_gb: number;
  apps_per_gb: number;
}

export interface RebalanceMove {
  project_id: string;
  project: string;
  from_node_id: string;
  from: string;
  to_node_id: string;
  to: string;
}

export interface PlacementState {
  mode: 'default' | 'balanced';
  nodes: NodeBalance[];
}

export interface ProcessUse {
  name: string;
  count: number;
  rss: number; // bytes
  swap: number; // bytes
}

export interface NodeResources {
  swap_total: number;
  swap_used: number;
  mem_pressure: number; // % of the last 10 s tasks waited for memory; -1 unknown
  io_pressure: number; // % of the last 10 s tasks waited for disk; -1 unknown
  top_procs: ProcessUse[];
  at: string;
}

export interface AdviceItem {
  severity: 'critical' | 'warn' | 'info';
  code: string;
  title: string;
  detail: string;
  action?: string;
}

export interface MachineAdvice {
  node_id?: string; // absent for the Hub server
  name: string;
  online: boolean;
  advice: AdviceItem[];
  resources?: NodeResources;
}

export interface HubServerStats {
  hostname: string;
  cpu_cores: number;
  memory_total: number;
  memory_used: number;
  disk_total: number;
  disk_used: number;
  load_1: number;
  uptime: number;
  resources: NodeResources;
}

export interface AdviceReport {
  generated_at: string;
  hub: { stats: HubServerStats; advice: AdviceItem[] };
  nodes: MachineAdvice[];
}

// A node that was removed; its history is kept until it is deleted or given to the same machine added again.
export interface RemovedNode {
  id: string;
  hostname: string;
  added_at: string;
  removed_at: string;
  jobs: number;
  outages: number;
  node_id?: string; // the node that looks like the same machine
}
