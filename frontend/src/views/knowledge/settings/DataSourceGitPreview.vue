<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useGitSession } from './useGitSession'
import {
  confirmGit, getGitPreview, getGitTask, getLatestGitTask, previewGit, retryGitTask,
  type GitPreview, type GitPreviewTask, type GitTaskResult, type GitTaskView,
} from '@/api/datasource'

const props = defineProps<{ sourceId: string }>()
const { t } = useI18n()
const { available, checkSession, sessionGuard } = useGitSession()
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
const removal = ref(false)
const separate = ref<string[]>([])
const pendingConfirmation = ref<{ sourceId: string; previewId: string; removal: boolean }>()
const busy = ref<'preview' | 'page' | 'confirm'>()
const error = ref('')
const taskError = ref('')
const expired = ref(false)
const blocked = computed(() => {
  if (pendingConfirmation.value) return ''
  if (expired.value) return 'expired'
  if (preview.value?.zero_matches) return 'zeroMatches'
  return preview.value?.confirmable ? '' : 'invalidPreview'
})
const canConfirm = computed(() => !blocked.value && verifyingPage.value === undefined && retryOrdinal.value === undefined && !busy.value && !!preview.value &&
  (!preview.value.counts.pending_disable || removal.value))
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
  removal.value = false
  separate.value = []
  busy.value = undefined
}

const confirming = computed(() => busy.value === 'confirm')

function editRule(rule: 'include' | 'exclude', value: string) {
  const target = rule === 'include' ? include : exclude
  if (confirming.value || target.value === value) return
  target.value = value
  resetPreview()
}

function clearSource() {
  include.value = ''
  exclude.value = ''
  resetPreview()
  resetTask()
}
watch(available, allowed => { if (!allowed) clearSource() }, { flush: 'sync' })
watch(() => props.sourceId, id => {
  clearSource()
  if (id) loadTask(1)
}, { flush: 'sync', immediate: true })
onBeforeUnmount(clearSource)

function accessLost(status?: number, code?: string) {
  return status === 401 || status === 403 || status === 404 || code === 'git_preview_not_found'
}

const navigationDisabled = computed(() => loadingTask.value || confirming.value || !!pendingConfirmation.value ||
  retryOrdinal.value !== undefined || verifyingPage.value !== undefined)

function switchTask(previewId?: string) {
  if (navigationDisabled.value || !checkSession()) return
  resetTask()
  historyPreviewId.value = previewId
  return loadTask(1)
}

async function loadTask(page: number) {
  if (verifyingPage.value !== undefined && verifyingPage.value !== page) return
  if (loadingTask.value || retryOrdinal.value !== undefined || !checkSession()) return
  clearTimeout(poll)
  const current = taskGeneration
  const previewId = task.value?.preview_id ?? historyPreviewId.value
  loadingTask.value = true
  retryPage.value = undefined
  taskError.value = ''
  try {
    const view = previewId ? await getGitTask(props.sourceId, previewId, page) : await getLatestGitTask(props.sourceId, page)
    if (current !== taskGeneration || !checkSession()) return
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
    retryPage.value = page
    taskError.value = 'failed'
  } finally {
    if (current === taskGeneration) loadingTask.value = false
  }
}

function canRetry(row: GitTaskResult) {
  const view = details.value
  return view && ['partial', 'failed'].includes(view.status) && Number.isSafeInteger(view.generation) && view.generation > 0 &&
    Number.isSafeInteger(row.ordinal) && row.ordinal >= 0 && row.status === 'failed' && row.retryable === true &&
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
    task.value = result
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

function resultStatus(row: GitTaskResult) {
  if (row.status === 'skipped' && ['conflict', 'added', 'updated'].includes(row.kind)) return 'conflict'
  if (row.status === 'failed') return 'taskFailed'
  return row.status
}

const pageCounts = computed(() => {
  const counts = { queued: 0, processing: 0, completed: 0, conflict: 0, skipped: 0, taskFailed: 0 }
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
  if (busy.value || pendingConfirmation.value) return
  resetPreview()
  const included = include.value.split(/\r?\n/)
  const excluded = exclude.value === '' ? [] : exclude.value.split(/\r?\n/)
  if ([...included, ...excluded].some(line => !line.trim())) {
    error.value = 'emptyRule'
    return
  }
  return run('preview', () => previewGit(props.sourceId, included, excluded, paths.length ? paths : undefined), result => {
    separate.value = paths
    showPreview(result)
  })
}

function changePage(page: number) {
  const snapshot = preview.value
  if (!snapshot || busy.value) return
  return run('page', () => getGitPreview(props.sourceId, snapshot.id, page), showPreview)
}

function confirm() {
  const snapshot = preview.value
  if (!snapshot || !canConfirm.value) return
  if (!pendingConfirmation.value && isExpired(snapshot)) {
    expired.value = true
    return
  }
  pendingConfirmation.value ??= { sourceId: props.sourceId, previewId: snapshot.id, removal: removal.value }
  const attempt = pendingConfirmation.value
  return run('confirm', () => confirmGit(attempt.sourceId, attempt.previewId, attempt.removal, true), result => {
    pendingConfirmation.value = undefined
    resetTask()
    task.value = result
    preview.value = undefined
    if (result.status !== 'pending') loadTask(1)
  })
}

function showPreview(result: GitPreview) {
  preview.value = result
}

async function run<T>(operation: NonNullable<typeof busy.value>, request: () => Promise<T>, accept: (result: T) => void) {
  if (!checkSession()) return
  const current = generation
  busy.value = operation
  error.value = ''
  try {
    const result = await request()
    if (current === generation && checkSession()) accept(result)
  } catch (cause) {
    if (current !== generation || !checkSession()) return
    const { $httpStatus, error: code } = (cause ?? {}) as { $httpStatus?: number; error?: string }
    if (accessLost($httpStatus, code)) {
      clearSource()
      error.value = 'unavailable'
    } else if ($httpStatus === 409 || code === 'git_preview_invalid') {
      resetPreview()
      error.value = 'invalidPreview'
    } else if ($httpStatus === 400) {
      if (operation === 'confirm') pendingConfirmation.value = undefined
      error.value = 'invalidRules'
    } else if (operation !== 'confirm') {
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
    <t-button variant="outline" :disabled="!!busy || !!pendingConfirmation" :loading="busy === 'preview'" @click="createPreview([])">
      {{ t('datasource.gitRepo.generate') }}
    </t-button>
    <div v-if="error" role="alert">{{ t(`datasource.gitRepo.${error}`) }}</div>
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
          <code dir="auto">{{ change.path }}</code>
          <span>{{ t(`datasource.gitRepo.${change.kind}`) }}</span>
          <span>
            <template v-if="change.reason">{{ t(`datasource.gitRepo.${change.reason}`) }}</template>
            <template v-if="change.create_separate">{{ t('datasource.gitRepo.separateSelected') }}</template>
            <t-button v-if="change.kind === 'conflict' && change.reason === 'manual_name' && !pendingConfirmation"
              class="separate" variant="text" theme="primary" size="small" :disabled="!!busy" @click="createPreview([...separate, change.path])">
              {{ t('datasource.gitRepo.createSeparate') }}
            </t-button>
          </span>
        </div>
      </div>
      <t-pagination v-if="preview.total > preview.page_size" :current="preview.page" :page-size="preview.page_size"
        :total="preview.total" :show-page-size="false" :disabled="!!busy" theme="simple" @current-change="changePage" />

      <div v-if="pendingConfirmation && !confirming" role="status">
        {{ t('datasource.gitRepo.confirmationUnknown') }}
      </div>
      <div v-else-if="blocked" role="alert">{{ t(`datasource.gitRepo.${blocked}`) }}</div>
      <t-checkbox v-else-if="!pendingConfirmation && preview.counts.pending_disable" v-model="removal" :disabled="!!busy">
        {{ t('datasource.gitRepo.confirmRemoval', { count: preview.counts.pending_disable }) }}
      </t-checkbox>
      <div v-if="!pendingConfirmation" class="hint">
        {{ t('datasource.gitRepo.preview') }}
        <div v-if="separate.length">{{ t('datasource.gitRepo.separateSelected') }} · {{ separate.join(', ') }}</div>
      </div>
      <t-button theme="primary" :loading="confirming" :disabled="!canConfirm" @click="confirm">
        {{ t(pendingConfirmation && !confirming ? 'datasource.gitRepo.retryConfirmation' : 'datasource.gitRepo.confirm') }}
      </t-button>
    </template>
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
            <code dir="auto">{{ row.path }}</code>
            <span>{{ t(`datasource.gitRepo.${row.kind}`) }} · {{ t(`datasource.gitRepo.${resultStatus(row)}`) }}</span>
            <span v-if="row.reason">{{ t(`datasource.gitRepo.${row.reason}`) }}</span>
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
