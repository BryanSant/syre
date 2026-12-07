export type AgentSetupMode = 'managed' | 'layered' | 'host_specific';

export interface AgentProfileSkill {
  name: string;
  tags?: string[];
  skill_md: string;
  supporting_files?: Record<string, string>;
}

/** How an agent reaches an MCP server (Go protocol.MCPTransport). */
export type MCPTransport = 'stdio' | 'http' | 'sse';

export interface AgentProfileMCPServer {
  transport?: MCPTransport;
  command?: string;
  args?: string[];
  url?: string;
  env?: Record<string, string>;
  secret_env_keys?: string[];
  headers?: Record<string, string>;
}

export interface AgentProfilePlugin {
  id: string;
  source?: string;
  config?: Record<string, unknown>;
}

export interface AgentProfile {
  id: string;
  name: string;
  content_hash: string;
  directives_md: string;
  skills: AgentProfileSkill[];
  mcp_servers: Record<string, AgentProfileMCPServer>;
  plugins: Record<string, AgentProfilePlugin[]>;
  created_at: string;
  updated_at: string;
}

export interface UpsertAgentProfileRequest {
  name: string;
  directives_md: string;
  skills?: AgentProfileSkill[];
  mcp_servers?: Record<string, AgentProfileMCPServer>;
  mcp_secrets?: Record<string, string>;
  plugins?: Record<string, AgentProfilePlugin[]>;
}

/** The level an agent setup binding applies at (Go store.SetupScope). */
export type SetupScope = 'global' | 'machine' | 'project' | 'issue';

export interface AgentSetupBinding {
  scope_type: SetupScope;
  scope_id: string;
  setup_mode?: AgentSetupMode;
  profile_id?: string;
  updated_at?: string;
}
