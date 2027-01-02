<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { gitSyncNotice } from './gitSyncResult'
import { MessagePlugin } from 'tdesign-vue-next'
import { useGitSession } from './useGitSession'
import {
  getGitHistory, type GitHistory, confirmGit, reconcileGit, disableGit, getGitPreview, getGitTask, getLatestGitTask, previewGit, retryGitTask,
  type GitSyncPolicy, type GitChange, type GitPreview, type GitPreviewTask, type GitTaskResult, type GitTaskView,
} from '@/api/datasource'

const props = defineProps<{ sourceId: string; policy?: GitSyncPolicy; generatedPreview?: string; initialAction?: string }>()
const { t } = useI18n()
const { available, identity, checkSession, sessionGuard } = useGitSession()
const include = ref('')
const exclude = ref('')
const preview = ref<GitPreview>()
const task = ref<GitPreviewTask>()
const taskLabels = {
  pending: 'pendingTask', queued: 'queued', running: 'running', processing: 'processing',
  completed: 'taskCompleted', partial: 'partial', failed: 'taskFailed',
}
const historyPreviewId = ref<string>()
const details = ref<GitTaskView>()
const loadingTask = ref(false)
const verifyingPage = ref<number>()
const retryOrdinal = ref<number>()
const retryPage = ref<number>()
let poll: ReturnType<typeof setTimeout> | undefined
const selected = ref(new Set<string>())
const reviewing = ref(false)
const disableMode = computed(() => preview.value?.can_disable === true)
const removal = ref(false)
const separate = ref<string[]>([])
const pendingConfirmation = ref<string>()
const busy = ref<'preview' | 'page' | 'confirm'>()
const error = ref('')
const taskError = ref('')
const expired = ref(false)
const blocked = computed(() => {
  if (expired.value) return 'expired'
  if (preview.value?.zero_matches) return 'zeroMatches'
  return preview.value?.confirmable ? '' : 'invalidPreview'
})
const encoder = new TextEncoder()
function exceedsRequestLimit(body: object) {
  return encoder.encode(JSON.stringify(body)).byteLength > 128 * 1024
}

const rules = computed(() => ({
  include: include.value.split(/\r?\n/),
  exclude: exclude.value === '' ? [] : exclude.value.split(/\r?\n/),
}))
const previewTooLarge = computed(() => exceedsRequestLimit(rules.value))
const disableTooLarge = computed(() => exceedsRequestLimit({ paths: [...selected.value] }))
const canSubmit = computed(() => verifyingPage.value === undefined && retryOrdinal.value === undefined && !busy.value && !!preview.value)
const disableCount = computed(() => preview.value?.guarded ? preview.value.counts.pending_disable || 0 : selected.value.size)
const canDisable = computed(() => canSubmit.value && disableMode.value && !expired.value && disableCount.value > 0 && !disableTooLarge.value)
const canConfirm = computed(() => canSubmit.value && !disableMode.value && !blocked.value &&
  (!preview.value?.counts.pending_disable || removal.value))
let generation = 0
let taskGeneration = 0

function isExpired(snapshot: GitPreview) {
  return !(Date.parse(snapshot.expires_at) > Date.now())
}

watch(preview, (snapshot, _, onCleanup) => {
  expired.value = !!snapshot && isExpired(snapshot)
  if (!snapshot || expired.value) return
  const timer = setTimeout(() => { expired.value = true }, Date.parse(snapshot.expires_at) - Date.now())
  onCleanup(() => clearTimeout(timer))
}, { flush: 'sync' })

function resetTask() {
  taskGeneration++
  historyPreviewId.value = undefined
  verifyingPage.value = undefined
  retryOrdinal.value = undefined
  task.value = undefined
  taskError.value = ''
  clearTimeout(poll)
  loadingTask.value = false
  retryPage.value = undefined
  details.value = undefined
}

function resetPreview() {
  generation++
  error.value = ''
  preview.value = undefined
  pendingConfirmation.value = undefined
  selected.value.clear()
  reviewing.value = false
  removal.value = false
  separate.value = []
  busy.value = undefined
}

const confirming = computed(() => busy.value === 'confirm' || !!pendingConfirmation.value)

function editRule(rule: 'include' | 'exclude', value: string) {
  const target = rule === 'include' ? include : exclude
  if (confirming.value || target.value === value) return
  target.value = value
  resetPreview()
}

const history = ref<GitHistory>()
const historyPage = ref(1)
const loadingHistory = ref(false)
const historyFailed = ref(false)
let historyRequest = 0

async function loadHistory(page: number) {
  if (!checkSession()) return
  const request = ++historyRequest
  const current = sessionGuard()
  loadingHistory.value = true
  historyFailed.value = false
  try {
    const result = await getGitHistory(props.sourceId, page)
    if (request !== historyRequest || !current()) return
    history.value = result
    historyPage.value = page
  } catch (cause) {
    if (request !== historyRequest || !current()) return
    history.value = undefined
    if (accessLost((cause as { $httpStatus?: number })?.$httpStatus)) clearSource()
    historyFailed.value = true
  } finally {
    if (request === historyRequest) loadingHistory.value = false
  }
}

function clearSource() {
  historyRequest++
  history.value = undefined
  historyFailed.value = false
  loadingHistory.value = false
  include.value = ''
  exclude.value = ''
  resetPreview()
  resetTask()
}
watch([() => props.sourceId, identity, available], ([id, , allowed]) => {
  clearSource()
  if (id && allowed) {
    include.value = props.policy?.include?.join('\n') || ''
    exclude.value = props.policy?.exclude?.join('\n') || ''
    if (props.initialAction === 'history') void loadHistory(1)
    else if (props.initialAction === 'approval_required') createPreview([])
    else if (props.generatedPreview) {
      include.value = '**'
      void run('preview', () => getGitPreview(id, props.generatedPreview!, 1), showPreview)
    } else loadTask(1)
  }
}, { flush: 'sync', immediate: true })
onBeforeUnmount(clearSource)

function accessLost(status?: number, code?: string) {
  return status === 401 || status === 403 || status === 404 || code === 'git_preview_not_found'
}

const navigationDisabled = computed(() => loadingTask.value || confirming.value ||
  retryOrdinal.value !== undefined || verifyingPage.value !== undefined)

function switchTask(previewId?: string) {
  if (navigationDisabled.value || !checkSession()) return
  resetTask()
  history.value = undefined
  historyPreviewId.value = previewId
  return loadTask(1)
}

async function loadTask(page: number) {
  if (verifyingPage.value !== undefined && verifyingPage.value !== page) return
  if (loadingTask.value || retryOrdinal.value !== undefined || !checkSession()) return
  clearTimeout(poll)
  const current = taskGeneration
  const previewId = pendingConfirmation.value ?? task.value?.preview_id ?? historyPreviewId.value
  loadingTask.value = true
  retryPage.value = undefined
  taskError.value = ''
  try {
    const view = previewId ? await getGitTask(props.sourceId, previewId, page) : await getLatestGitTask(props.sourceId, page)
    if (current !== taskGeneration || !checkSession()) return
    if (previewId && view.preview_id !== previewId) throw new Error('Unexpected Git task')
    pendingConfirmation.value = undefined
    verifyingPage.value = undefined
    task.value = view
    details.value = view
    if (['queued', 'running', 'processing'].includes(view.status)) {
      poll = setTimeout(() => loadTask(view.page), 3000)
    }
  } catch (cause) {
    if (current !== taskGeneration || !checkSession()) return
    const { $httpStatus, error: code } = (cause ?? {}) as { $httpStatus?: number; error?: string }
    if (!previewId && $httpStatus === 404) return
    if (accessLost($httpStatus, code)) {
      clearSource()
      taskError.value = 'unavailable'
      return
    }
    if (pendingConfirmation.value && $httpStatus === 409) {
      clearSource()
      taskError.value = 'invalidPreview'
      return
    }
    retryPage.value = page
    taskError.value = pendingConfirmation.value ? 'confirmationUnknown' : 'failed'
  } finally {
    if (current === taskGeneration) loadingTask.value = false
  }
}

function canRetry(row: GitTaskResult) {
  const view = details.value
  return view && ['partial', 'failed'].includes(view.status) && Number.isSafeInteger(view.generation) && view.generation > 0 &&
    Number.isSafeInteger(row.ordinal) && row.ordinal >= 0 && row.retryable === true &&
    (row.status === 'failed' || (row.status === 'uncertain' && row.reason === 'completion_unverified')) &&
    !retryPage.value && !pendingConfirmation.value && !['manually_modified', 'preview_required'].includes(row.reason ?? '')
}

async function retryFile(row: GitTaskResult) {
  const view = details.value
  if (!view || !canRetry(row) || retryOrdinal.value !== undefined || loadingTask.value || confirming.value || !checkSession()) return
  const current = taskGeneration
  const sameSession = sessionGuard()
  const currentRequest = () => current === taskGeneration && sameSession()
  verifyingPage.value = view.page
  retryOrdinal.value = row.ordinal
  taskError.value = ''
  try {
    const result = await retryGitTask(props.sourceId, view.preview_id, row.ordinal, view.generation, currentRequest)
    if (!currentRequest()) return
    if (result?.preview_id === view.preview_id && result.id === view.id) task.value = result
    details.value = undefined
    retryOrdinal.value = undefined
    await loadTask(view.page)
  } catch (cause) {
    if (!currentRequest()) return
    const { $httpStatus, error: code } = (cause ?? {}) as { $httpStatus?: number; error?: string }
    if (accessLost($httpStatus, code)) {
      clearSource()
      taskError.value = 'unavailable'
      return
    }
    retryPage.value = view.page
    taskError.value = $httpStatus === 409 ? 'retryStale' : 'retryUnknown'
  } finally {
    if (current === taskGeneration) retryOrdinal.value = undefined
  }
}

function changeReason(change: GitChange) {
  if (change.kind === 'renamed') return undefined
  if (change.reason !== 'restore') return change.reason
  return change.kind === 'updated' ? 'restoreUpdated' : undefined
}

function resultStatus(row: GitTaskResult) {
  if (row.status === 'completed' && (row.kind === 'restore' || row.reason === 'restore')) return 'restored'
  if (row.status === 'skipped' && ['conflict', 'added', 'updated'].includes(row.kind)) return 'conflict'
  if (row.status === 'failed') return 'taskFailed'
  return row.status
}

const pageCounts = computed(() => {
  const counts = { queued: 0, processing: 0, completed: 0, disabled: 0, restored: 0, conflict: 0, skipped: 0, taskFailed: 0 }
  for (const row of details.value?.results ?? []) {
    const status = resultStatus(row)
    const key = status === 'uncertain' ? 'taskFailed' : status === 'submitted' ? 'processing' : status
    counts[key]++
  }
  return counts
})

function sourceLink(value?: string) {
  if (!value || !/^https:\/\//i.test(value) || /[\s\\?#]/.test(value)) return
  try {
    const url = new URL(value)
    if (!url.username && !url.password && url.protocol === 'https:') return url.href
  } catch {
    return
  }
}

const rows = computed(() => details.value?.results.map(row => ({ ...row, link: sourceLink(row.source_url) })))

function createPreview(paths: string[]) {
  if (busy.value || pendingConfirmation.value || previewTooLarge.value) return
  if (paths.length && exceedsRequestLimit({ ...rules.value, create_separate: paths })) {
    error.value = 'previewTooLarge'
    return
  }
  resetPreview()
  const { include: included, exclude: excluded } = rules.value
  if ([...included, ...excluded].some(line => !line.trim())) {
    error.value = 'emptyRule'
    return
  }
  return run('preview', current => previewGit(props.sourceId, included, excluded, paths.length ? paths : undefined, current), result => {
    separate.value = paths
    showPreview(result)
  })
}

function reconcile() {
  if (busy.value || pendingConfirmation.value || !checkSession()) return
  resetPreview()
  return run('preview', current => reconcileGit(props.sourceId, current), result => {
    if ('preview_id' in result) {
      resetTask()
      const notice = gitSyncNotice(result)
      if (notice) {
        MessagePlugin.info(t(notice))
        return
      }
      task.value = result
      loadTask(1)
      return
    }
    include.value = result.include.join('\n')
    exclude.value = (result.exclude || []).join('\n')
    showPreview(result)
  })
}

function selectPath(path: string, checked: boolean) {
  if (!disableMode.value || expired.value || busy.value || reviewing.value || !checkSession()) return
  if (checked) selected.value.add(path)
  else selected.value.delete(path)
}

function changePage(page: number) {
  const snapshot = preview.value
  if (!snapshot || busy.value || reviewing.value) return
  return run('page', () => getGitPreview(props.sourceId, snapshot.id, page), showPreview)
}

function reviewDisable() {
  if (canDisable.value && checkSession()) reviewing.value = true
}

function confirm() {
  const snapshot = preview.value
  if (!snapshot || !(reviewing.value ? canDisable.value : canConfirm.value)) return
  if (isExpired(snapshot)) {
    expired.value = true
    return
  }
  const paths = reviewing.value ? (snapshot.guarded ? 'all_guarded' : [...selected.value]) : undefined
  return run('confirm', current => paths
    ? disableGit(props.sourceId, snapshot.id, paths, current)
    : confirmGit(props.sourceId, snapshot.id, removal.value, true, current), result => {
    if (result?.preview_id !== snapshot.id || !result.id) throw new Error('Unexpected Git confirmation')
    resetPreview()
    resetTask()
    task.value = result
    if (result.status !== 'pending') loadTask(1)
  })
}

function showPreview(result: GitPreview) {
  if (preview.value && (preview.value.id !== result.id || preview.value.can_disable !== result.can_disable)) {
    selected.value.clear()
    reviewing.value = false
    removal.value = false
  }
  preview.value = result
}

async function run<T>(operation: NonNullable<typeof busy.value>, request: (current: () => boolean) => Promise<T>, accept: (result: T) => void) {
  if (!checkSession()) return
  const current = generation
  busy.value = operation
  error.value = ''
  try {
    const sameSession = sessionGuard()
    const result = await request(() => current === generation && sameSession())
    if (current === generation && checkSession()) accept(result)
  } catch (cause) {
    if (current !== generation || !checkSession()) return
    const { $httpStatus, error: code } = (cause ?? {}) as { $httpStatus?: number; error?: string }
    if (accessLost($httpStatus, code)) {
      clearSource()
      error.value = 'unavailable'
    } else if (code === 'git_authorization_failed') {
      resetPreview()
      error.value = 'authFailed'
    } else if ($httpStatus === 409 || code === 'git_preview_invalid') {
      resetPreview()
      error.value = 'invalidPreview'
    } else if ($httpStatus === 400) {
      error.value = 'invalidRules'
    } else if (operation === 'confirm' && preview.value) {
      const id = preview.value.id
      resetPreview()
      resetTask()
      pendingConfirmation.value = id
      verifyingPage.value = 1
      await loadTask(1)
    } else {
      error.value = 'failed'
    }
  } finally {
    if (current === generation) busy.value = undefined
  }
}
</script>

<template>
  <section v-if="available" class="git-preview">
    <div class="hint">{{ t('datasource.gitRepo.hint') }}</div>
    <div class="patterns">
      <label>
        {{ t('datasource.gitRepo.include') }}
        <t-textarea :modelValue="include" :disabled="confirming" @update:modelValue="editRule('include', $event)"
          placeholder="docs/**" :autosize="{ minRows: 2, maxRows: 5 }" />
      </label>
      <label>
        {{ t('datasource.gitRepo.exclude') }}
        <t-textarea :modelValue="exclude" :disabled="confirming" @update:modelValue="editRule('exclude', $event)"
          placeholder="docs/tmp/**" :autosize="{ minRows: 2, maxRows: 5 }" />
      </label>
    </div>
    <t-button variant="outline" :disabled="!!busy || !!pendingConfirmation || previewTooLarge" :loading="busy === 'preview'" @click="createPreview([])">
      {{ t('datasource.gitRepo.generate') }}
    </t-button>
    <div v-if="previewTooLarge" role="alert">{{ t('datasource.gitRepo.previewTooLarge') }}</div>
    <div v-else-if="error" role="alert">{{ t(`datasource.gitRepo.${error}`) }}</div>
    <template v-if="preview">
      <div>
        <code>SHA {{ preview.sha }}</code>
        <div class="hint">{{ t('datasource.gitRepo.expires') }} {{ new Date(preview.expires_at).toLocaleString() }}</div>
      </div>
      <div class="counts">
        <t-tag v-for="(count, kind) in preview.counts" :key="kind" :theme="kind === 'pending_disable' && count ? 'warning' : 'default'">
          {{ t(`datasource.gitRepo.${kind}`) }} {{ count }}
        </t-tag>
      </div>
      <div v-if="preview.unmatched_include?.length">{{ t('datasource.gitRepo.unmatchedInclude') }} {{ preview.unmatched_include.join(', ') }}</div>
      <div v-if="preview.unmatched_exclude?.length">{{ t('datasource.gitRepo.unmatchedExclude') }} {{ preview.unmatched_exclude.join(', ') }}</div>
      <div :key="preview.page" class="changes">
        <div v-for="change in preview.changes" :key="change.path" class="change">
          <t-checkbox v-if="disableMode && !preview.guarded && change.kind === 'pending_disable' && change.reason === 'outside_selection'"
            :modelValue="selected.has(change.path)" :disabled="!!busy || expired || reviewing"
            @update:modelValue="selectPath(change.path, $event === true)">
            <code dir="auto">{{ change.path }}</code>
          </t-checkbox>
          <code v-else dir="auto">{{ change.path }}</code>
          <span>{{ t(`datasource.gitRepo.${change.kind}`) }}</span>
          <span>
            <template v-if="changeReason(change)">{{ t(`datasource.gitRepo.${changeReason(change)}`) }}</template>
            <template v-if="change.create_separate">{{ t('datasource.gitRepo.separateSelected') }}</template>
            <t-button v-if="change.kind === 'conflict' && change.reason === 'manual_name'"
              class="separate" variant="text" theme="primary" size="small" :disabled="!!busy" @click="createPreview([...separate, change.path])">
              {{ t('datasource.gitRepo.createSeparate') }}
            </t-button>
          </span>
        </div>
      </div>
      <t-pagination v-if="preview.total > preview.page_size" :current="preview.page" :page-size="preview.page_size"
        :total="preview.total" :show-page-size="false" :disabled="!!busy || reviewing" theme="simple" @current-change="changePage" />

      <template v-if="disableMode">
        <div v-if="preview.guarded" role="alert">{{ t('datasource.gitRepo.approval_required') }}</div>
        <div v-if="expired" role="alert">{{ t('datasource.gitRepo.expired') }}</div>
        <div v-if="disableTooLarge" role="alert">{{ t('datasource.gitRepo.disableTooLarge') }}</div>
        <div class="hint">{{ t('datasource.gitRepo.disableSelection', { count: disableCount }) }}</div>
        <t-button v-if="!reviewing" theme="danger" variant="outline" :disabled="!canDisable" @click="reviewDisable">
          {{ t('datasource.gitRepo.reviewDisable') }}
        </t-button>
        <div v-else role="status">
          {{ t('datasource.gitRepo.disableWarning', { count: disableCount }) }}
          <ul class="changes">
            <li v-for="path in selected" :key="path"><code dir="auto">{{ path }}</code></li>
          </ul>
          <div class="counts">
            <t-button variant="outline" @click="reviewing = false">{{ t('datasource.gitRepo.backToSelection') }}</t-button>
            <t-button theme="danger" :disabled="!canDisable" @click="confirm">{{ t('datasource.gitRepo.confirmDisable') }}</t-button>
          </div>
        </div>
      </template>
      <template v-else>
        <div v-if="preview.counts.pending_disable" class="hint">{{ t('datasource.gitRepo.disableBlocked') }}</div>
        <div v-if="blocked" role="alert">{{ t(`datasource.gitRepo.${blocked}`) }}</div>
        <t-checkbox v-else-if="preview.counts.pending_disable" v-model="removal" :disabled="!!busy">
          {{ t('datasource.gitRepo.confirmRemoval', { count: preview.counts.pending_disable }) }}
        </t-checkbox>
        <div class="hint">
          {{ t('datasource.gitRepo.preview') }}
          <div v-if="separate.length">{{ t('datasource.gitRepo.separateSelected') }} · {{ separate.join(', ') }}</div>
        </div>
        <t-button theme="primary" :loading="confirming" :disabled="!canConfirm" @click="confirm">
          {{ t('datasource.gitRepo.confirm') }}
        </t-button>
      </template>
    </template>
    <div v-if="historyFailed" role="alert">{{ t('datasource.gitRepo.failed') }}</div>
    <section v-if="history" class="history">
      <div v-if="!history.total" class="hint">{{ t('datasource.gitRepo.noHistory') }}</div>
      <article v-for="entry in history.tasks" :key="entry.id">
        <strong>{{ t(`datasource.gitRepo.${taskLabels[entry.status]}`) }}</strong>
        · {{ entry.trigger ? t(entry.trigger === 'system' ? 'datasource.gitRepo.systemTrigger' : 'datasource.gitRepo.manualTrigger') : '—' }}
        · {{ t('datasource.gitRepo.authorizedBy') }} {{ entry.authorized_by }}
        <div>{{ new Date(entry.created_at).toLocaleString() }} → {{ entry.finished_at ? new Date(entry.finished_at).toLocaleString() : '—' }}
          <span v-if="entry.finished_at"> · {{ Math.max(0, Date.parse(entry.finished_at) - Date.parse(entry.created_at)) / 1000 }} s</span>
        </div>
        <code>{{ entry.from_sha || '—' }} → {{ entry.sha }}</code>
        <div v-if="entry.rewritten_from">{{ t('datasource.gitRepo.rewritten') }} {{ entry.rewritten_from }}</div>
        <div class="counts">
          <template v-for="(count, kind) in entry.counts" :key="kind">
            <t-tag v-if="count">{{ t(`datasource.gitRepo.${kind}`) }} {{ count }}</t-tag>
          </template>
        </div>
        <div class="counts">
          <t-tag v-for="(count, status) in entry.results" :key="status" :theme="status === 'failed' ? 'danger' : 'default'">
            {{ t(`datasource.gitRepo.${status === 'failed' ? 'taskFailed' : status}`) }} {{ count }}
          </t-tag>
          <t-button size="small" variant="outline" :disabled="navigationDisabled || loadingHistory" @click="switchTask(entry.preview_id)">
            {{ t('datasource.gitRepo.viewTask') }}
          </t-button>
        </div>
      </article>
      <t-pagination v-if="history.total > 10" :current="historyPage" :total="history.total" :page-size="10"
        :show-page-size="false" theme="simple" :disabled="loadingHistory" @current-change="loadHistory" />
    </section>
    <template v-if="task">
      <div role="status">
        {{ t(`datasource.gitRepo.${taskLabels[task.status]}`) }}
        · <code>{{ task.id }}</code>
        <div v-if="details"><code>SHA {{ details.sha }}</code></div>
      </div>
      <template v-if="details && task.status !== 'pending'">
        <div class="counts">
          {{ t('datasource.gitRepo.pageCounts') }}
          <t-tag v-for="(count, state) in pageCounts" :key="state"
            :theme="count && state === 'taskFailed' ? 'danger' : count && state === 'conflict' ? 'warning' : 'default'">
            {{ t(`datasource.gitRepo.${state}`) }} {{ count }}
          </t-tag>
        </div>
        <div :key="details.page" class="changes">
          <div v-for="row in rows" :key="row.path" class="change">
            <code dir="auto"><template v-if="row.previous_path">{{ row.previous_path }} → </template>{{ row.path }}</code>
            <span>{{ t(`datasource.gitRepo.${row.kind}`) }} · {{ t(`datasource.gitRepo.${resultStatus(row)}`) }}</span>
            <span v-if="changeReason(row)">{{ t(`datasource.gitRepo.${changeReason(row)}`) }}</span>
            <div v-if="row.kind === 'pending_disable' && row.status === 'failed' && !row.retryable" class="recovery">
              {{ t('datasource.gitRepo.disableReselect') }}
            </div>
            <div v-if="row.knowledge_id || row.published_sha || row.link" class="source">
              <code v-if="row.knowledge_id">{{ t('datasource.gitRepo.documentId') }} {{ row.knowledge_id }}</code>
              <code v-if="row.published_sha">{{ t('datasource.gitRepo.lastSuccess') }} SHA {{ row.published_sha }}</code>
              <a v-if="row.link" :href="row.link" target="_blank" rel="noopener noreferrer">{{ t('datasource.gitRepo.source') }}</a>
            </div>
            <div v-if="row.retrieval_interrupted || canRetry(row)" class="recovery">
              <span v-if="row.retrieval_interrupted" role="alert">{{ t('datasource.gitRepo.retrievalInterrupted') }}</span>
              <t-button v-if="canRetry(row)" size="small" variant="outline" :loading="retryOrdinal === row.ordinal"
                :disabled="retryOrdinal !== undefined || loadingTask || confirming" @click="retryFile(row)">
                {{ t('datasource.gitRepo.retryFile') }}
              </t-button>
            </div>
          </div>
        </div>
        <t-pagination v-if="details.total > details.page_size" :current="details.page" :page-size="details.page_size"
          :total="details.total" :show-page-size="false" :disabled="loadingTask || verifyingPage !== undefined" theme="simple" @current-change="loadTask" />
      </template>
    </template>
    <t-button v-if="details?.previous_failed_preview_id" size="small" variant="outline" :disabled="navigationDisabled"
      @click="switchTask(details.previous_failed_preview_id)">{{ t('datasource.gitRepo.previousFailedTask') }}</t-button>
    <t-button v-if="historyPreviewId" size="small" variant="outline" :disabled="navigationDisabled"
      @click="switchTask()">{{ t('datasource.gitRepo.latestTask') }}</t-button>
    <div v-if="taskError" role="alert">{{ t(`datasource.gitRepo.${taskError}`) }}</div>
    <t-button v-if="retryPage" variant="outline" @click="loadTask(retryPage)">{{ t('datasource.gitRepo.reloadTask') }}</t-button>
    <t-button variant="outline" :disabled="!!busy || !!pendingConfirmation || loadingTask" @click="reconcile">
      {{ t('datasource.gitRepo.reconcile') }}
    </t-button>
    <div class="hint">{{ t(policy?.mode === 'automatic' ? 'datasource.gitRepo.reconcileAuto' : 'datasource.gitRepo.reconcileManual') }}</div>
    <t-button variant="outline" :loading="loadingHistory" :disabled="navigationDisabled" @click="loadHistory(1)">
      {{ t('datasource.gitRepo.history') }}
    </t-button>
  </section>
</template>

<style scoped>
.git-preview {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 16px;
  overflow-wrap: anywhere;
}
.git-preview > .t-button { justify-self: start; }
.history article { padding: 12px 0; border-bottom: 1px solid var(--td-component-stroke); line-height: 1.7; }
.history .counts { margin-top: 6px; }
.patterns {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(220px, 100%), 1fr));
  gap: 12px;
}
.patterns label { display: grid; gap: 6px; }
.hint, .change span:nth-child(3) { color: var(--td-text-color-secondary); }
.counts { display: flex; flex-wrap: wrap; gap: 8px; }
.changes { max-height: 34vh; overflow: auto; }
.change {
  display: grid;
  grid-template-columns: 2fr 1fr 1fr;
  gap: 12px;
  padding: 8px 0;
  border-bottom: 1px solid var(--td-component-stroke);
}
.change > * { min-width: 0; }
.separate { display: flex; height: auto; max-width: 100%; white-space: normal; }
.recovery { grid-column: 1 / -1; display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
.recovery span { color: var(--td-warning-color); }
.source { grid-column: 1 / -1; display: flex; flex-wrap: wrap; gap: 8px; }
.source a { color: var(--td-brand-color); }
.change code { white-space: pre-wrap; }
@media (max-width: 600px) {
  .change { grid-template-columns: minmax(0, 1fr); gap: 4px; }
}
[role="alert"] { color: var(--td-error-color); }
[role="status"] {
  padding: 12px;
  border-radius: var(--td-radius-medium);
  background: var(--td-bg-color-secondarycontainer);
}
</style>
