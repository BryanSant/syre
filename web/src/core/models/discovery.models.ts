export interface DiscoveredWorkspaceRoot {
  path: string;
  repos: number;
  worker_ids: string[];
  configured?: boolean;
}

export interface DiscoveredRepoProposal {
  key: string;
  suggested_name: string;
  summary?: string;
  remote_url: string;
  default_branch?: string;
  paths: string[];
  worker_ids: string[];
}

export interface IgnoredRepo {
  key: string;
  remote_url?: string;
  path?: string;
  created_at: string;
}

export interface ProjectDiscoveryResponse {
  workspace_roots: DiscoveredWorkspaceRoot[];
  saved_workspace_roots: string[];
  proposals: DiscoveredRepoProposal[];
  ignored: IgnoredRepo[];
  onboarding_recommended: boolean;
}

export interface DiscoveryApplyItem {
  project_id?: string;
  project_name?: string;
  repo_name?: string;
  remote_url: string;
  default_branch?: string;
  path?: string;
}

export interface DiscoveryIgnoreItem {
  key?: string;
  remote_url?: string;
  path?: string;
}

export interface DiscoveryApplyRequest {
  workspace_roots?: string[];
  items?: DiscoveryApplyItem[];
  ignore?: DiscoveryIgnoreItem[];
}

export interface DiscoveryApplyResponse {
  projects: import('./syre.models').Project[];
  repos: import('./syre.models').Repo[];
  ignored: number;
  workspace_roots: string[];
}

export interface ClassifiedProjectGroup {
  project_name: string;
  existing_project_id?: string;
  rationale?: string;
  repos: DiscoveredRepoProposal[];
}

export interface ProjectDiscoveryClassifyResponse {
  mode: 'ai' | 'deterministic';
  model?: string;
  effort?: string;
  fallback_reason?: string;
  groups: ClassifiedProjectGroup[];
}

export interface SharedRepoDisambiguateRequest {
  repo_id?: string;
  remote_url?: string;
  candidate_project_ids?: string[];
  prompt?: string;
  branch?: string;
  touched_repos?: string[];
}

export interface SharedRepoDisambiguateResponse {
  mode: 'ai' | 'deterministic';
  project_id?: string;
  project_name?: string;
  confidence?: 'high' | 'medium' | 'low';
  rationale?: string;
  model?: string;
  effort?: string;
  fallback_reason?: string;
}
