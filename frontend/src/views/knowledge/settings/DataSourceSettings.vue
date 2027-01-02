<script setup lang="ts">
import { ref, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import { MessagePlugin } from 'tdesign-vue-next'
import { useI18n } from 'vue-i18n'
import { useConnectorLabel } from '@/composables/useConnectorLabel'
import {
  listDataSources,
  deleteDataSource,
  triggerSync,
  syncGitNow,
  pauseDataSource,
  resumeDataSource,
  type DataSource,
} from '@/api/datasource'
import { humanizeCron, relativeTime } from '@/utils/cronHumanize'
import DataSourceEditorDialog from './DataSourceEditorDialog.vue'
import DataSourceGitPreview from './DataSourceGitPreview.vue'
import { useGitSession } from './useGitSession'
import DataSourceSyncLogs from './DataSourceSyncLogs.vue'
import DataSourceTypeIcon from './DataSourceTypeIcon.vue'
import { useAuthStore } from '@/stores/auth'
import { useAssistantDataChange } from '@/utils/assistantDataChange'

const props = defineProps<{ kbId: string }>()
const emit = defineEmits<{ (e: 'count', value: number): void }>()
const { t } = useI18n()
const authStore = useAuthStore()

// 后端 /datasource 的 list/logs 是 Viewer+，但所有写操作（POST/PUT/DELETE
// 以及 sync/pause/resume/validate）都是 Admin+。低权限用户保留只读视图，
// 增删改和触发同步全部隐藏，而不是按下去再撞 403。
const canManageDataSource = computed(() => authStore.hasRole('admin'))

const dataSources = ref<DataSource[]>([])
const loading = ref(false)
const editorVisible = ref(false)
const editingDs = ref<DataSource | null>(null)
const previewId = ref('')
const generatedPreview = ref('')
const initialAction = ref('')
const { available: gitAvailable, checkSession, sessionGuard } = useGitSession()
const syncingGit = ref(new Set<string>())
function needsGitAuthorization(ds: DataSource) {
  return ds.type === 'git_repo' && ds.error_message === 'git_authorization_failed'
}

async function runGit(ds: DataSource) {
  if (!checkSession() || syncingGit.value.has(ds.id)) return
  const current = sessionGuard()
  syncingGit.value.add(ds.id)
  try {
    const result = await syncGitNow(ds.id, current)
    if (!current()) return
    if (result.status === 'unchanged') MessagePlugin.info(t('datasource.gitRepo.noChanges'))
    else if (result.status === 'queued' && !result.id) MessagePlugin.info(t('datasource.gitRepo.queued'))
    else openGitPreview(ds.id, result.status === 'preview' ? result.preview_id : '')
    await loadList(true)
  } catch (cause) {
    if (current()) {
      const code = (cause as { error?: string })?.error
      MessagePlugin.error(t(code === 'git_authorization_failed' ? 'datasource.gitRepo.authFailed' : 'datasource.syncFailed'))
      await loadList(true)
    }
  } finally {
    syncingGit.value.delete(ds.id)
  }
}
const gitAlertLabels: Record<string, string> = {
  git_retry_exhausted: 'datasource.gitRepo.retryExhausted',
  git_authorization_failed: 'datasource.gitRepo.authFailed',
  approval_required: 'datasource.gitRepo.approval_required',
  conflict: 'datasource.gitRepo.conflict',
  git_check_failed: 'datasource.syncFailed',
  git_paused: 'datasource.gitRepo.abnormalPause',
}

function gitAlerts(ds: DataSource) {
  const codes = new Set([...(ds.git_alerts ?? []), ds.error_message ?? ''])
  return [...codes].filter(code => Object.hasOwn(gitAlertLabels, code))
}

function handleGitAlert(ds: DataSource, code: string) {
  if (!checkSession()) return
  if (needsGitAuthorization(ds) || code === 'git_paused') return openEdit(ds)
  openGitPreview(ds.id, '', code === 'approval_required' ? code : 'history')
}

function openGitPreview(id: string, generated = '', action = '') {
  if (!checkSession()) return
  initialAction.value = action
  generatedPreview.value = generated
  previewId.value = id
}
const previewSource = computed(() => dataSources.value.find(ds =>
  ds.id === previewId.value && ds.type === 'git_repo' && ds.knowledge_base_id === props.kbId && gitAvailable.value,
))
watch(previewSource, source => {
  if (!source) previewId.value = ''
})
const logsVisible = ref(false)
const logsDsId = ref('')
const logsDsName = ref('')
const pollTimer = ref<number | null>(null)

function stopPolling() {
  if (pollTimer.value !== null) {
    window.clearTimeout(pollTimer.value)
    pollTimer.value = null
  }
}

function schedulePolling() {
  stopPolling()
  pollTimer.value = window.setTimeout(() => {
    loadList(true)
  }, 3000)
}

let listVersion = 0
async function loadList(silent = false) {
  const version = ++listVersion
  if (!silent) loading.value = true
  try {
    const res = await listDataSources(props.kbId)
    if (version !== listVersion) return
    dataSources.value = res?.data || res || []
    if (editingDs.value) {
      const updated = dataSources.value.find(d => d.id === editingDs.value?.id)
      if (updated) editingDs.value = updated
    }
    emit('count', dataSources.value.length)

    const hasRunningSync = dataSources.value.some(ds => ds.latest_sync_log?.status === 'running' ||
      (ds.type === 'git_repo' && (ds.last_sync_result?.retry || ds.last_sync_result?.pending || ['checking', 'publishing'].includes(ds.last_sync_result?.status))))
    if (hasRunningSync) {
      schedulePolling()
    } else {
      stopPolling()
    }
  } catch (e: any) {
    console.error(e)
  } finally {
    if (version === listVersion) loading.value = false
  }
}

function openCreate() {
  editingDs.value = null
  editorVisible.value = true
}

function openEdit(ds: DataSource) {
  editingDs.value = ds
  editorVisible.value = true
}

function openLogs(ds: DataSource) {
  logsDsId.value = ds.id
  logsDsName.value = ds.name
  logsVisible.value = true
}

async function removeDataSource(ds: DataSource) {
  try {
    await deleteDataSource(ds.id)
    MessagePlugin.success(t('datasource.deleteSuccess'))
    await loadList()
  } catch (e: any) {
    MessagePlugin.error(e?.message || e?.error || t('datasource.deleteFailed'))
  }
}

async function handleSync(ds: DataSource) {
  if (ds.type === 'git_repo') return
  try {
    await triggerSync(ds.id)
    MessagePlugin.success(t('datasource.syncTriggered'))
    await loadList(true)
  } catch (e: any) {
    MessagePlugin.error(e?.message || e?.error || t('datasource.syncFailed'))
  }
}

async function handlePause(ds: DataSource) {
  try {
    await pauseDataSource(ds.id)
    MessagePlugin.success(t('datasource.paused'))
    loadList()
  } catch (e: any) {
    MessagePlugin.error(e?.message || e?.error || t('datasource.pauseFailed'))
  }
}

async function handleResume(ds: DataSource) {
  try {
    await resumeDataSource(ds.id, ds.type)
    MessagePlugin.success(t('datasource.resumed'))
    loadList()
  } catch (e: any) {
    MessagePlugin.error(ds.type === 'wecom_drive' && e?.$httpStatus === 429
      ? t('datasource.wecomDrive.rateLimited')
      : e?.message || e?.error || t('datasource.resumeFailed'))
  }
}

function statusLabel(status: string) {
  return t(`datasource.status.${status}`)
}

// Shared with DataSourceTypeIcon: the icon's alt text and this subtitle have to
// name a connector the same way. The helper moved to a composable because the
// inline `t(key) || type` it replaced never fell back — vue-i18n echoes the key
// back for a missing message — so a connector with no translation (the registry
// ships several) rendered as "datasource.connector.github".
const { connectorLabel } = useConnectorLabel()

function syncModeLabel(mode: string) {
  return t(`datasource.syncMode.${mode}`)
}

function scheduleLabel(cron: string) {
  return humanizeCron(cron, t)
}

function lastSyncTime(ds: DataSource) {
  return relativeTime(ds.last_sync_at, t)
}

function lastSyncFullTime(ds: DataSource) {
  if (!ds.last_sync_at) return ''
  return new Date(ds.last_sync_at).toLocaleString()
}

function syncResultPills(ds: DataSource) {
  const log = ds.latest_sync_log
  if (!log) return []
  const pills: { text: string; cls: string }[] = []
  if (log.items_created > 0) pills.push({ text: `+${log.items_created}`, cls: 'created' })
  if (log.items_updated > 0) pills.push({ text: `~${log.items_updated}`, cls: 'updated' })
  if (log.items_deleted > 0) pills.push({ text: `-${log.items_deleted}`, cls: 'deleted' })
  if (log.items_failed > 0) pills.push({ text: `${log.items_failed} ${t('datasource.logMetric.failed')}`, cls: 'failed' })
  if (log.items_skipped > 0) pills.push({ text: `${log.items_skipped} ${t('datasource.logMetric.skipped')}`, cls: 'skipped' })
  return pills
}

function lastSyncStatusLabel(ds: DataSource) {
  const log = ds.latest_sync_log
  if (!log) return '--'
  return t(`datasource.logStatus.${log.status}`)
}

function isSyncRunning(ds: DataSource) {
  return ds.latest_sync_log?.status === 'running'
}

function onEditorSaved() {
  editorVisible.value = false
  loadList()
}

onMounted(loadList)
watch([() => props.kbId, () => authStore.currentUserId, () => authStore.effectiveTenantId], () => {
  previewId.value = ''
  dataSources.value = []
  stopPolling()
  void loadList()
})
watch(logsVisible, (open, wasOpen) => {
  if (!open && wasOpen) void loadList(true)
})
useAssistantDataChange(() => { void loadList(true) }, { areas: ['data_source'] })
onBeforeUnmount(() => {
  listVersion++
  stopPolling()
})
</script>

<template>
  <div class="ds-settings">
    <div class="section-header">
      <h2>{{ t('datasource.title') }}</h2>
      <p class="section-description">{{ t('datasource.description') }}</p>
    </div>

    <t-loading :loading="loading" size="small" class="ds-list-loading">
      <div
        v-if="!loading && dataSources.length === 0 && !canManageDataSource"
        class="empty-state"
      >
        <t-empty :description="t('datasource.empty')" />
      </div>

      <div v-else-if="!loading" class="ds-grid">
        <component
          :is="canManageDataSource && ds.type !== 'git_repo' ? 'button' : 'div'"
          v-for="ds in dataSources"
          :key="ds.id"
          :type="canManageDataSource && ds.type !== 'git_repo' ? 'button' : undefined"
          :class="['ds-card', `ds-card--${ds.type}`, { 'ds-card--clickable': canManageDataSource }]"
          @click="canManageDataSource ? openEdit(ds) : undefined"
        >
          <div class="ds-card__badge">
            <DataSourceTypeIcon :type="ds.type" variant="badge" />
          </div>
          <div class="ds-card__body">
            <div class="ds-card__header">
              <h3 class="ds-card__title" :title="ds.name">{{ ds.name }}</h3>
              <div class="ds-card__actions" @click.stop>
                <t-dropdown trigger="click" :min-column-width="140" attach="body">
                  <t-button
                    variant="text"
                    shape="square"
                    size="small"
                    class="ds-card__action-btn"
                    @click.stop
                  >
                    <template #icon><t-icon name="ellipsis" /></template>
                  </t-button>
                  <template #dropdown>
                    <t-dropdown-menu>
                      <t-dropdown-item v-if="canManageDataSource" @click="openEdit(ds)">
                        <t-icon name="edit" /> {{ t(needsGitAuthorization(ds) ? 'datasource.gitRepo.reauthorize' : 'datasource.edit') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="gitAvailable && ds.type === 'git_repo'"
                        @click="openGitPreview(ds.id, ds.last_sync_result?.status === 'preview' ? ds.last_sync_result.preview_id : '')"
                      >
                        <t-icon name="browse" /> {{ t('datasource.gitRepo.openPreview') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="gitAvailable && ds.type === 'git_repo' && !needsGitAuthorization(ds)"
                        :disabled="syncingGit.has(ds.id)"
                        @click="runGit(ds)"
                      >
                        <t-icon name="refresh" /> {{ t('datasource.syncNow') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-else-if="canManageDataSource && ds.type !== 'git_repo'"
                        :disabled="isSyncRunning(ds)"
                        @click="handleSync(ds)"
                      >
                        <t-icon name="refresh" :class="{ 'ds-icon-spin': isSyncRunning(ds) }" />
                        {{ isSyncRunning(ds) ? t('datasource.logStatus.running') : t('datasource.syncNow') }}
                      </t-dropdown-item>
                      <t-dropdown-item v-if="ds.type === 'git_repo' && gitAvailable" @click="openGitPreview(ds.id, '', 'history')">
                        <t-icon name="root-list" /> {{ t('datasource.gitRepo.history') }}
                      </t-dropdown-item>
                      <t-dropdown-item v-else-if="ds.type !== 'git_repo'" @click="openLogs(ds)">
                        <t-icon name="root-list" /> {{ t('datasource.logs') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource && ds.status === 'active'"
                        @click="handlePause(ds)"
                      >
                        <t-icon name="pause-circle" /> {{ t('datasource.pause') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-else-if="canManageDataSource && ds.status === 'paused' && !needsGitAuthorization(ds)"
                        @click="handleResume(ds)"
                      >
                        <t-icon name="play-circle" /> {{ t('datasource.resume') }}
                      </t-dropdown-item>
                      <t-dropdown-item
                        v-if="canManageDataSource"
                        theme="error"
                        class="ds-dropdown-delete-item"
                      >
                        <t-popconfirm
                          :content="t('datasource.deleteConfirm')"
                          :confirm-btn="{ content: t('datasource.delete'), theme: 'danger' }"
                          :cancel-btn="{ content: t('common.cancel') }"
                          placement="left"
                          attach="body"
                          @confirm="removeDataSource(ds)"
                        >
                          <span class="ds-dropdown-delete-trigger" @click.stop>
                            <t-icon name="delete" />
                            <span>{{ t('datasource.delete') }}</span>
                          </span>
                        </t-popconfirm>
                      </t-dropdown-item>
                    </t-dropdown-menu>
                  </template>
                </t-dropdown>
              </div>
            </div>
            <p class="ds-card__subtitle">
              {{ connectorLabel(ds.type) }} · {{ ds.type === 'git_repo' ? t(ds.config?.git_sync?.mode === 'automatic' ? 'datasource.gitRepo.automatic' : 'datasource.gitRepo.manual') : syncModeLabel(ds.sync_mode) }}
              <span class="ds-card__sep">·</span>
              <span class="ds-card__status" :class="`ds-card__status--${ds.status}`">
                <span class="ds-status-dot" aria-hidden="true" />
                {{ statusLabel(ds.status) }}
              </span>
            </p>
            <p v-if="ds.type === 'git_repo' && ds.config?.git_sync" class="ds-card__detail ds-card__detail--git">
              {{ scheduleLabel(ds.config.git_sync.schedule) }}
              <span v-if="ds.last_sync_result?.pending"> · {{ t('datasource.gitRepo.queued') }}</span>
              <span v-else-if="ds.last_sync_result?.status === 'checking'"> · {{ t('datasource.gitRepo.checking') }}</span>
              <span v-else-if="ds.last_sync_result?.status === 'publishing'"> · {{ t('datasource.gitRepo.processing') }}</span>
              <span v-else-if="ds.last_sync_result?.status === 'failed'"> · {{ t('datasource.gitRepo.taskFailed') }}</span>
              <br>{{ t('datasource.gitRepo.lastCheck') }} {{ ds.last_sync_result?.checked_at ? new Date(ds.last_sync_result.checked_at).toLocaleString() : '—' }}
              <br>{{ t('datasource.gitRepo.lastSuccessTime') }} {{ lastSyncFullTime(ds) || '—' }}
            </p>
            <p v-else-if="ds.type === 'git_repo'" class="ds-card__detail" :title="t('datasource.gitRepo.preview')">
              {{ t('datasource.gitRepo.preview') }}
              <br>{{ t('datasource.gitRepo.lastCheck') }} {{ ds.last_sync_result?.checked_at ? new Date(ds.last_sync_result.checked_at).toLocaleString() : '—' }}
              <br>{{ t('datasource.gitRepo.lastSuccessTime') }} {{ lastSyncFullTime(ds) || '—' }}
            </p>
            <p v-else class="ds-card__detail">
              {{ scheduleLabel(ds.sync_schedule) }}
              <span class="ds-card__sep">·</span>
              <t-tooltip :content="lastSyncFullTime(ds)" :disabled="!lastSyncFullTime(ds)">
                <span>{{ lastSyncTime(ds) || '--' }}</span>
              </t-tooltip>
              <template v-if="ds.latest_sync_log">
                <span class="ds-card__sep">·</span>
                <span
                  class="ds-card__sync-result"
                  :class="`ds-card__sync-result--${ds.latest_sync_log.status}`"
                >
                  {{ lastSyncStatusLabel(ds) }}
                </span>
                <span
                  v-for="pill in syncResultPills(ds)"
                  :key="pill.cls"
                  class="ds-card__metric"
                >{{ pill.text }}</span>
              </template>
            </p>
            <template v-if="ds.type === 'git_repo'">
              <div v-if="ds.error_message === 'git_retry_pending' && ds.last_sync_result?.retry" class="ds-card__detail">
                {{ t('datasource.gitRepo.nextRetry') }} ({{ ds.last_sync_result.retry.count }}/3) {{ new Date(ds.last_sync_result.retry.at).toLocaleString() }}
              </div>
              <template v-if="gitAvailable">
                <button v-for="code in gitAlerts(ds)" :key="code" type="button" class="ds-card__error git-alert"
                  @click.stop="handleGitAlert(ds, code)">
                  <t-icon name="error-circle-filled" size="14px" /> {{ t(gitAlertLabels[code]) }}
                </button>
              </template>
            </template>
            <div v-else-if="ds.error_message" class="ds-card__error">
              <t-icon name="error-circle-filled" size="14px" /> {{ ds.error_message }}
            </div>
          </div>
        </component>

        <button
          v-if="canManageDataSource"
          type="button"
          class="ds-card ds-card--add"
          @click="openCreate"
        >
          <span class="ds-card--add__icon" aria-hidden="true">
            <t-icon name="add" />
          </span>
          <span class="ds-card--add__label">{{ t('datasource.add') }}</span>
        </button>
      </div>
    </t-loading>

    <DataSourceEditorDialog
      v-model:visible="editorVisible"
      :kb-id="kbId"
      :data-source="editingDs"
      :git-session-guard="sessionGuard"
      @refresh="loadList(true)"
      @saved="onEditorSaved"
    />

    <t-drawer
      :visible="!!previewSource"
      size="min(680px, 100vw)"
      :header="`${t('datasource.gitRepo.openPreview')} · ${previewSource?.name || ''}`"
      :footer="false"
      destroy-on-close
      @close="previewId = ''; loadList(true)"
    >
      <DataSourceGitPreview
        v-if="previewSource"
        :key="`${previewSource.id}:${previewSource.updated_at}`"
        :source-id="previewSource.id"
        :policy="previewSource.config?.git_sync"
        :generated-preview="generatedPreview"
        :initial-action="initialAction"
      />
    </t-drawer>

    <DataSourceSyncLogs
      v-model:visible="logsVisible"
      :data-source-id="logsDsId"
      :data-source-name="logsDsName"
    />
  </div>
</template>

<style scoped lang="less">
.git-alert { padding: 0; background: none; border: none; text-align: start; cursor: pointer; }
.git-alert:hover { text-decoration: underline; }

@import './datasource-surface.less';
.ds-settings {
  width: 100%;
}

.section-header {
  margin-bottom: 28px;

  h2 {
    font-size: var(--app-text-3xl);
    font-weight: 600;
    color: var(--td-text-color-primary);
    margin: 0 0 8px 0;
  }

  .section-description {
    font-size: var(--app-text-base);
    color: var(--td-text-color-secondary);
    margin: 0;
    line-height: 1.6;
  }
}

.ds-list-loading {
  min-height: 120px;
}

.empty-state {
  padding: 32px 0;
}

.ds-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 12px;

  .ds-card--add {
    width: 100%;
    height: 100%;
  }
}

.ds-card {
  position: relative;
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 14px 16px;
  .ds-surface-card();
  text-align: left;
  font: inherit;
  color: inherit;
  min-width: 0;

  &--clickable {
    cursor: pointer;
    width: 100%;
    .ds-surface-card--interactive();
  }

  &--add {
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 68px;
    border-style: dashed;
    background: transparent;
    color: var(--td-text-color-placeholder);
    cursor: pointer;
    width: 100%;

    &:hover,
    &:focus-visible {
      color: var(--td-brand-color);
      border-color: var(--td-brand-color);
      background: color-mix(in srgb, var(--td-brand-color) 6%, transparent);
      box-shadow: none;
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color);
      outline-offset: 2px;
    }

    &__icon {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 32px;
      height: 32px;
      border-radius: var(--app-radius-md);
      background: color-mix(in srgb, var(--td-brand-color) 10%, transparent);
      color: var(--td-brand-color);
      font-size: var(--app-text-2xl);
    }

    &__label {
      font-size: var(--app-text-md);
      font-weight: 500;
      line-height: 1.4;
    }
  }

  &__badge {
    flex-shrink: 0;
    width: 36px;
    height: 36px;
    border-radius: 9px;
    display: flex;
    align-items: center;
    justify-content: center;
    margin-top: 1px;
    font-size: var(--app-text-lg);
    font-weight: 600;
    letter-spacing: 0.02em;
    background: color-mix(in srgb, var(--td-brand-color) 12%, transparent);
    color: #07c05f;
    overflow: hidden;
  }

  &--feishu .ds-card__badge,
  &--notion .ds-card__badge,
  &--yuque .ds-card__badge,
  &--ima .ds-card__badge,
  &--rss .ds-card__badge {
    background: var(--td-bg-color-container);
    box-shadow: inset 0 0 0 1px var(--td-component-stroke);
  }

  &__body {
    flex: 1;
    min-width: 0;
  }

  &__header {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  &__title {
    flex: 1;
    min-width: 0;
    margin: 0;
    font-size: var(--app-text-base);
    font-weight: 600;
    line-height: 1.4;
    color: var(--td-text-color-primary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__subtitle {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px;
    margin: 2px 0 0;
    font-size: var(--app-text-sm);
    line-height: 1.5;
    color: var(--td-text-color-secondary);
    min-width: 0;
  }

  &__status {
    display: inline-flex;
    align-items: center;
    gap: 4px;

    &--active {
      color: var(--td-success-color);
    }

    &--paused {
      color: var(--td-warning-color);
    }

    &--error {
      color: var(--td-error-color);
    }
  }

  &__detail {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px;
    margin: 4px 0 0;
    font-size: var(--app-text-sm);
    line-height: 1.45;
    color: var(--td-text-color-placeholder);
    min-width: 0;
  }

  &__detail--git {
    display: block;
  }

  &__sync-result {
    font-weight: 500;
    color: var(--td-text-color-secondary);

    &--success {
      color: var(--td-success-color);
    }

    &--failed {
      color: var(--td-error-color);
    }

    &--running {
      color: var(--td-brand-color);
    }

    &--partial {
      color: var(--td-warning-color);
    }
  }

  &__metric {
    font-size: var(--app-text-xs);
    font-variant-numeric: tabular-nums;
    color: var(--td-text-color-disabled);
  }

  &__sep {
    color: var(--td-text-color-disabled);
    user-select: none;
  }

  &__error {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    margin-top: 8px;
    padding: 8px 10px;
    border-radius: var(--app-radius-sm);
    background: var(--td-error-color-1);
    color: var(--td-error-color);
    font-size: var(--app-text-sm);
    line-height: 1.45;
    text-align: left;
  }

  &__actions {
    flex-shrink: 0;
    display: flex;
    align-items: center;
    gap: 2px;
    margin-left: auto;
  }

  &__action-btn {
    flex-shrink: 0;
    padding: 2px;
    opacity: 0;
    color: var(--td-text-color-placeholder);
    transition: opacity var(--app-motion-fast) ease, color var(--app-motion-fast) ease;

    &:hover,
    &:focus-visible {
      background: var(--td-bg-color-secondarycontainer);
      color: var(--td-text-color-primary);
    }
  }

  &:hover .ds-card__action-btn,
  &:focus-within .ds-card__action-btn,
  &__actions:focus-within .ds-card__action-btn {
    opacity: 1;
  }
}

.ds-status-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
  flex-shrink: 0;
}

.ds-icon-spin {
  animation: wk-spin 1s linear infinite;
}

:deep(.t-dropdown__item.ds-dropdown-delete-item) {
  border-top: 1px solid var(--td-component-stroke);
  margin-top: 4px;
  padding-top: 4px;

  .t-popup__reference {
    display: block;
    width: 100%;
  }
}

.ds-dropdown-delete-trigger {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  cursor: pointer;
  line-height: 22px;
}
</style>
