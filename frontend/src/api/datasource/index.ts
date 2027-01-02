import { get, post, put, del } from '../../utils/request'

// --- Types ---

export interface DataSource {
  id: string
  tenant_id: number
  knowledge_base_id: string
  name: string
  type: string
  config: any
  sync_schedule: string
  sync_mode: 'incremental' | 'full'
  status: 'active' | 'paused' | 'error'
  conflict_strategy: 'overwrite' | 'skip'
  sync_deletions: boolean
  last_sync_at: string | null
  git_alerts?: string[]
  last_sync_result: any
  error_message: string
  // Single-field "credentials" map from the main response — DataSource
  // credentials are a per-connector atomic set.
  credentials?: { credentials: { configured: boolean } }
  created_at: string
  updated_at: string
  latest_sync_log?: SyncLog
}

/**
 * One user-facing failure sample. The backend sends a stable i18n `code`
 * (+ interpolation `params`) so the UI localises it to the viewer's language;
 * `message` is a fallback when no i18n key exists (old logs decode into it).
 */
export interface SyncItemError {
  title?: string
  code?: string
  params?: Record<string, string>
  message?: string
}

export interface SyncDeletedItem {
  external_id?: string
  source_resource_id?: string
  title?: string
}

export interface SyncResultDetail {
  total?: number
  created?: number
  updated?: number
  deleted?: number
  skipped?: number
  failed?: number
  /** Per-item failure samples (capped); localised in the sync-log drawer. */
  errors?: SyncItemError[]
  /** Per-item source-deletion samples (capped); shown in the sync-log drawer. */
  deleted_items?: SyncDeletedItem[]
}

export interface SyncLog {
  id: string
  data_source_id: string
  status: 'running' | 'success' | 'partial' | 'failed' | 'canceled'
  started_at: string
  finished_at: string | null
  items_total: number
  items_created: number
  items_updated: number
  items_deleted: number
  items_skipped: number
  items_failed: number
  error_message: string
  result?: SyncResultDetail
}

export interface ConnectorMeta {
  type: string
  name: string
  description: string
  icon: string
  priority: number
  auth_type: string
  capabilities: string[]
}

export interface Resource {
  external_id: string
  name: string
  type: string
  description: string
  url: string
  parent_id?: string
  has_children?: boolean
  /** Connector-specific hints, e.g. Confluence Cloud's top-level-container limitation. */
  metadata?: Record<string, any>
}

// --- API calls ---

export function getConnectorTypes() {
  return get('/api/v1/datasource/types')
}

export function listDataSources(kbId: string) {
  return get(`/api/v1/datasource?kb_id=${encodeURIComponent(kbId)}`)
}

export function getDataSource(id: string) {
  return get(`/api/v1/datasource/${id}`)
}

// Validation can wait for WeCom rate-limit retries, including on draft writes.
function validationRequestConfig(type?: string) {
  return type === 'wecom_drive' ? { timeout: 120000 } : undefined
}

export function createDataSource(data: Partial<DataSource>) {
  return post('/api/v1/datasource', data, validationRequestConfig(data.type))
}

export function updateDataSource(id: string, data: Partial<DataSource>) {
  return put(`/api/v1/datasource/${id}`, data, validationRequestConfig(data.type))
}

export function deleteDataSource(id: string) {
  return del(`/api/v1/datasource/${id}`)
}

export function validateConnection(id: string, type?: string) {
  return post(`/api/v1/datasource/${id}/validate`, {}, validationRequestConfig(type))
}

// Validate credentials without persisting (during creation or credential replacement).
export function validateCredentials(
  type: string,
  credentials: Record<string, any>,
  target?: { knowledge_base_id: string; settings: Record<string, unknown> },
) {
  return post('/api/v1/datasource/validate-credentials', { type, credentials, ...target }, validationRequestConfig(type))
}

// listResources lists selectable resources for a data source. Pass parentId to
// lazily load the direct children of a resource (e.g. expanding a Feishu wiki
// space/node), which avoids traversing the whole tree up front.
export function listResources(id: string, parentId?: string) {
  const query = parentId ? `?parent_id=${encodeURIComponent(parentId)}` : ''
  return get(`/api/v1/datasource/${id}/resources${query}`, { timeout: 120000 })
}

// Only connectors with cursor support opt into the paginated response.
export function listResourcePage(id: string, parentId: string, cursor?: string, signal?: AbortSignal) {
  return get<{ resources: Resource[]; next_cursor?: string }>(`/api/v1/datasource/${id}/resources`, {
    params: { parent_id: parentId, page_size: 100, cursor },
    signal,
    timeout: 120000,
  })
}

// resolveResourceAncestors returns the ExternalIDs of every parent that must be
// expanded to reveal the given (possibly deeply nested) selections in a lazily
// loaded picker. Used when editing a data source to restore an existing selection.
export function resolveResourceAncestors(id: string, resourceIds: string[]) {
  return post(`/api/v1/datasource/${id}/resource-ancestors`, { resource_ids: resourceIds }, { timeout: 120000 })
}

export type GitChangeKind = 'renamed' | 'added' | 'updated' | 'restore' | 'unchanged' | 'pending_disable' | 'conflict' | 'skipped'

export interface GitChange {
  previous_path?: string
  path: string
  kind: GitChangeKind
  reason?: string
  blob_id?: string
  file_hash?: string
  size: number
  binding_version?: number
  create_separate?: boolean
}

export interface GitPreview {
  guarded?: boolean
  scope_removed?: string[]
  id: string
  expires_at: string
  rules_digest: string
  sha: string
  include: string[]
  exclude: string[] | null
  unmatched_include: string[] | null
  unmatched_exclude: string[] | null
  can_disable: boolean
  zero_matches: boolean
  confirmable: boolean
  counts: Partial<Record<GitChangeKind, number>>
  changes: GitChange[]
  page: number
  page_size: number
  total: number
}

export interface GitPreviewTask {
  id: string
  preview_id: string
  status: 'pending' | 'queued' | 'running' | 'processing' | 'completed' | 'partial' | 'failed'
  confirm_removal: boolean
  created_at: string
}

export interface GitHistory {
  tasks: Array<Pick<GitPreviewTask, 'id' | 'preview_id' | 'status' | 'created_at'> & {
    trigger: string
    authorized_by: string
    from_sha: string
    sha: string
    finished_at: string | null
    rewritten_from?: string
    results: Record<string, number>
    counts: Record<string, number>
  }>
  total: number
  alerts: string[]
}

export function getGitHistory(id: string, page: number): Promise<GitHistory> {
  return get<GitHistory>(`/api/v1/datasource/${encodeURIComponent(id)}/git/tasks?page=${page}&page_size=10`)
}

export interface GitTaskResult extends GitChange {
  ordinal: number
  retryable: boolean
  retrieval_interrupted: boolean
  status: 'queued' | 'submitted' | 'processing' | 'completed' | 'disabled' | 'restored' | 'skipped' | 'uncertain' | 'failed'
  knowledge_id?: string
  attempt?: number
  source_url?: string
  published_sha?: string
}

export interface GitTaskView extends GitPreviewTask {
  previous_failed_preview_id?: string
  generation: number
  sha: string
  page: number
  page_size: number
  total: number
  results: GitTaskResult[]
}

export function disableGit(id: string, previewID: string, paths: string[] | 'all_guarded', isSessionCurrent: () => boolean): Promise<GitPreviewTask> {
  return post<GitPreviewTask>(`${gitPreviewsPath(id)}/${encodeURIComponent(previewID)}/disable`,
    paths === 'all_guarded' ? { all_guarded: true } : { paths }, { timeout: 120000, isSessionCurrent })
}

export function retryGitTask(id: string, previewID: string, ordinal: number, generation: number, isSessionCurrent: () => boolean): Promise<GitPreviewTask> {
  return post<GitPreviewTask>(`${gitPreviewsPath(id)}/${encodeURIComponent(previewID)}/task/retry`, { ordinal, generation }, { isSessionCurrent })
}

export function getLatestGitTask(id: string, page: number): Promise<GitTaskView> {
  return get<GitTaskView>(`/api/v1/datasource/${encodeURIComponent(id)}/git/tasks/latest?page=${page}&page_size=50`)
}

export function getGitTask(id: string, previewID: string, page: number): Promise<GitTaskView> {
  return get<GitTaskView>(`${gitPreviewsPath(id)}/${encodeURIComponent(previewID)}/task?page=${page}&page_size=50`)
}

function gitPreviewsPath(id: string) {
  return `/api/v1/datasource/${encodeURIComponent(id)}/git/previews`
}

export interface GitSyncPolicy {
  mode: 'automatic' | 'manual'
  schedule: string
  sync_deletions: boolean
  include: string[]
  exclude: string[]
  authorized_by?: string
}

interface GitSyncSettings {
  name?: string
  branch: string
  snapshot_authorized: boolean
  policy: GitSyncPolicy
  preview_id?: string
}

export function configureGitSync(id: string, settings: GitSyncSettings, isSessionCurrent: () => boolean) {
  return put(`/api/v1/datasource/${encodeURIComponent(id)}/git/sync-settings`, settings, { timeout: 360000, isSessionCurrent })
}

export function previewGitSettings(id: string, settings: GitSyncSettings, isSessionCurrent: () => boolean) {
  return post<GitPreview>(`/api/v1/datasource/${encodeURIComponent(id)}/git/sync-settings/preview`, settings, { timeout: 120000, isSessionCurrent })
}

export function reconcileGit(id: string, isSessionCurrent: () => boolean) {
  return post<GitPreviewTask | GitPreview>(`/api/v1/datasource/${encodeURIComponent(id)}/git/reconcile`, {}, { timeout: 240000, isSessionCurrent })
}

export function syncGitNow(id: string, isSessionCurrent: () => boolean) {
  return post<GitPreviewTask | { status: 'preview' | 'unchanged'; preview_id: string }>(`/api/v1/datasource/${encodeURIComponent(id)}/git/sync`, {}, { timeout: 240000, isSessionCurrent })
}

export function previewGit(id: string, include: string[], exclude: string[], createSeparate: string[] | undefined, isSessionCurrent: () => boolean): Promise<GitPreview> {
  return post<GitPreview>(gitPreviewsPath(id), { include, exclude, create_separate: createSeparate }, { timeout: 120000, isSessionCurrent })
}

export function getGitPreview(id: string, previewID: string, page: number): Promise<GitPreview> {
  return get<GitPreview>(`${gitPreviewsPath(id)}/${encodeURIComponent(previewID)}?page=${page}`)
}

export function confirmGit(id: string, previewID: string, confirmRemoval: boolean, confirmPublish: true, isSessionCurrent: () => boolean): Promise<GitPreviewTask> {
  return post<GitPreviewTask>(`${gitPreviewsPath(id)}/${encodeURIComponent(previewID)}/confirm`,
    { confirm_publish: confirmPublish, confirm_removal: confirmRemoval }, { timeout: 120000, isSessionCurrent })
}

export function triggerSync(id: string) {
  return post(`/api/v1/datasource/${id}/sync`, {})
}

export function pauseDataSource(id: string) {
  return post(`/api/v1/datasource/${id}/pause`, {})
}

export function resumeDataSource(id: string, type?: string) {
  return post(`/api/v1/datasource/${id}/resume`, {}, validationRequestConfig(type))
}

export function getSyncLogs(id: string, limit = 20, offset = 0) {
  return get(`/api/v1/datasource/${id}/logs?limit=${limit}&offset=${offset}`)
}

// ----------------------------------------------------------------------------
// Data source credential subresource. Unlike the other three resources,
// DataSource exposes a single logical field "credentials" because connector
// auth is a per-connector atomic map. See internal/handler/dto/datasource.go.
// ----------------------------------------------------------------------------

export interface DataSourceCredentialsResponse {
  fields: {
    credentials: { configured: boolean }
  }
}

export async function putDataSourceCredentials(
  id: string,
  credentials: Record<string, unknown>,
  type?: string,
): Promise<DataSourceCredentialsResponse> {
  const response: any = await put(`/api/v1/datasource/${id}/credentials`, { credentials }, validationRequestConfig(type))
  return (response.data ?? response) as DataSourceCredentialsResponse
}

export async function deleteDataSourceCredentials(id: string): Promise<void> {
  await del(`/api/v1/datasource/${id}/credentials/credentials`)
}
