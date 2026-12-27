<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { confirmGit, getGitPreview, previewGit, type GitPreview, type GitPreviewTask } from '@/api/datasource'

const props = defineProps<{ sourceId: string }>()
const { t } = useI18n()
const include = ref('')
const exclude = ref('')
const preview = ref<GitPreview>()
const task = ref<GitPreviewTask>()
const removal = ref(false)
const pendingConfirmation = ref<{ sourceId: string; previewId: string; removal: boolean }>()
const busy = ref<'preview' | 'page' | 'confirm'>()
const error = ref('')
const expired = ref(false)
const blocked = computed(() => {
  if (pendingConfirmation.value) return ''
  if (expired.value) return 'expired'
  if (preview.value?.zero_matches) return 'zeroMatches'
  return preview.value?.confirmable ? '' : 'invalidPreview'
})
const canConfirm = computed(() => !blocked.value && !busy.value && !task.value && !!preview.value &&
  (!preview.value.counts.pending_disable || removal.value))
let generation = 0

function isExpired(snapshot: GitPreview) {
  return !(Date.parse(snapshot.expires_at) > Date.now())
}

watch(preview, (snapshot, _, onCleanup) => {
  expired.value = !!snapshot && isExpired(snapshot)
  if (!snapshot || expired.value) return
  const timer = setTimeout(() => { expired.value = true }, Date.parse(snapshot.expires_at) - Date.now())
  onCleanup(() => clearTimeout(timer))
}, { flush: 'sync' })

function reset() {
  generation++
  error.value = ''
  preview.value = undefined
  task.value = undefined
  pendingConfirmation.value = undefined
  removal.value = false
  busy.value = undefined
}
watch([include, exclude], reset, { flush: 'sync' })

watch(() => props.sourceId, () => {
  include.value = ''
  exclude.value = ''
  reset()
}, { flush: 'sync' })
onBeforeUnmount(reset)

function createPreview() {
  if (busy.value || pendingConfirmation.value) return
  reset()
  const included = include.value.split(/\r?\n/)
  const excluded = exclude.value === '' ? [] : exclude.value.split(/\r?\n/)
  if ([...included, ...excluded].some(line => !line.trim())) {
    error.value = 'emptyRule'
    return
  }
  return run('preview', () => previewGit(props.sourceId, included, excluded), showPreview)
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
  return run('confirm', () => confirmGit(attempt.sourceId, attempt.previewId, attempt.removal), result => {
    pendingConfirmation.value = undefined
    task.value = result
  })
}

function showPreview(result: GitPreview) {
  preview.value = result
}

async function run<T>(operation: NonNullable<typeof busy.value>, request: () => Promise<T>, accept: (result: T) => void) {
  const current = generation
  busy.value = operation
  error.value = ''
  try {
    const result = await request()
    if (current === generation) accept(result)
  } catch (cause) {
    if (current !== generation) return
    const { $httpStatus, error: code } = (cause ?? {}) as { $httpStatus?: number; error?: string }
    if ($httpStatus === 403 || $httpStatus === 404 || code === 'git_preview_not_found') {
      reset()
      error.value = 'unavailable'
    } else if ($httpStatus === 409 || code === 'git_preview_invalid') {
      reset()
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
  <section class="git-preview">
    <div class="hint">{{ t('datasource.gitRepo.hint') }}</div>
    <div class="patterns">
      <label>
        {{ t('datasource.gitRepo.include') }}
        <t-textarea v-model="include" placeholder="docs/**" :autosize="{ minRows: 2, maxRows: 5 }" />
      </label>
      <label>
        {{ t('datasource.gitRepo.exclude') }}
        <t-textarea v-model="exclude" placeholder="docs/tmp/**" :autosize="{ minRows: 2, maxRows: 5 }" />
      </label>
    </div>
    <t-button variant="outline" :disabled="!!busy || !!pendingConfirmation" :loading="busy === 'preview'" @click="createPreview">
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
          <span v-if="change.reason">{{ t(`datasource.gitRepo.${change.reason}`) }}</span>
        </div>
      </div>
      <t-pagination v-if="preview.total > preview.page_size" :current="preview.page" :page-size="preview.page_size"
        :total="preview.total" :show-page-size="false" :disabled="!!busy" theme="simple" @current-change="changePage" />
      <div v-if="task" role="status">{{ t('datasource.gitRepo.pendingTask') }} <code>{{ task.id }}</code></div>
      <template v-else>
        <div v-if="pendingConfirmation && busy !== 'confirm'" role="status">
          {{ t('datasource.gitRepo.confirmationUnknown') }}
        </div>
        <div v-else-if="blocked" role="alert">{{ t(`datasource.gitRepo.${blocked}`) }}</div>
        <t-checkbox v-else-if="!pendingConfirmation && preview.counts.pending_disable" v-model="removal" :disabled="!!busy">
          {{ t('datasource.gitRepo.confirmRemoval', { count: preview.counts.pending_disable }) }}
        </t-checkbox>
        <div v-if="!pendingConfirmation" class="hint">{{ t('datasource.gitRepo.preview') }}</div>
        <t-button theme="primary" :loading="busy === 'confirm'" :disabled="!canConfirm" @click="confirm">
          {{ t(pendingConfirmation && busy !== 'confirm' ? 'datasource.gitRepo.retryConfirmation' : 'datasource.gitRepo.confirm') }}
        </t-button>
      </template>
    </template>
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
.change code { white-space: pre-wrap; }
[role="alert"] { color: var(--td-error-color); }
[role="status"] {
  padding: 12px;
  border-radius: var(--td-radius-medium);
  background: var(--td-bg-color-secondarycontainer);
}
</style>
