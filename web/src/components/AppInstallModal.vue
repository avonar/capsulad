<script setup>
import { computed, nextTick, onMounted, onUnmounted, ref, useTemplateRef } from 'vue'
import { useI18n } from 'vue-i18n'
import ModalDialog from '../components/ModalDialog.vue'
import Icon from '../components/Icon.vue'
import { formatBytes } from '../lib/format.js'
import { dismissToast, notify } from '../lib/toast.js'
import {
  appStorage,
  installPackage,
  installPackageFromURL,
  officialApps,
  installOfficialApp,
  MAX_PACKAGE_BYTES,
  packageFileError,
  packageURLError
} from '../lib/apps.js'

// The install dialog owns the pre-flight facts (applications filesystem
// capacity), the two package sources (a local archive or an http(s) URL) and
// the cancellation contract. The daemon still validates every archive; this
// component only refuses obviously unusable input before a transfer starts.

const emit = defineEmits(['close', 'installed'])
defineProps({ runs: { type: Array, default: () => [] }, selectedProviders: { type: Object, default: () => ({}) } })
const { t } = useI18n()

const storage = ref(null)
const storageError = ref('')
const storageLoading = ref(true)
const storageController = new AbortController()

const url = ref('')
const dragging = ref(false)
const error = ref('')
const fileBusy = ref(false)
const urlBusy = ref(false)
const progress = ref(0)
const catalog = ref([])
const catalogLoading = ref(true)
const catalogError = ref('')
const catalogBusy = ref(false)
const fileInput = useTemplateRef('fileInput')

// The daemon may refuse a native package that has no GitHub build evidence.
// The consent dialog keeps the exact source that produced the challenge, so
// "Install anyway" retries those bytes (or that URL/offer) with the validated
// digest; a changed source is refused by the daemon instead of inheriting the
// approval.
const provenance = ref(null)
const provenanceBusy = ref(false)
const provenanceCancel = useTemplateRef('provenanceCancel')
const collapseCatalog = ref(true)

let activeController = null
let attemptSerial = 0

// Catalog installation runs as a daemon-side download with no byte progress,
// so its feedback is one sticky notification card with a circular indicator
// rather than an in-dialog paragraph. The fixed id updates that card in place
// and lets cancellation and completion remove exactly this attempt's card.
const PROGRESS_TOAST_ID = 'catalog-install-progress'

function nextAttempt() {
  attemptSerial += 1
  return attemptSerial
}

function currentAttempt(generation) {
  return generation === attemptSerial
}

const busy = computed(() => fileBusy.value || urlBusy.value || catalogBusy.value || provenanceBusy.value)

const storagePercent = computed(() => {
  if (!storage.value?.available) return null
  const total = Number(storage.value.totalBytes) || 0
  const used = Number(storage.value.usedBytes) || 0
  if (total <= 0) return null
  return Math.max(0, Math.min(100, Math.round((used / total) * 100)))
})

// <75% is healthy, 75–90% is worth watching, and at 90% or above the next
// package may not fit. The number is the same fact; only the colour changes.
const storageTone = computed(() => {
  const percent = storagePercent.value
  if (percent === null) return ''
  if (percent < 75) return 'text-success'
  if (percent < 90) return 'text-warning'
  return 'text-error'
})

const freeText = computed(() =>
  storage.value?.available ? formatBytes(storage.value.freeBytes) : t('common.unavailable'))

const usedText = computed(() => {
  if (!storage.value?.available || storagePercent.value === null) return t('common.unavailable')
  return `${formatBytes(storage.value.usedBytes)} (${storagePercent.value}%)`
})

const catalogItems = computed(() =>
  collapseCatalog.value ? catalog.value.slice(0, 2) : catalog.value
)

async function loadStorage() {
  storageLoading.value = true
  storageError.value = ''
  try {
    storage.value = await appStorage({ signal: storageController.signal })
  } catch (err) {
    if (err?.name === 'AbortError') return
    storage.value = { available: false, totalBytes: 0, freeBytes: 0, usedBytes: 0 }
    storageError.value = t('install.storageReadFailed')
  } finally {
    storageLoading.value = false
  }
}

onMounted(() => { loadStorage(); loadCatalog() })
onUnmounted(() => {
  attemptSerial += 1
  storageController.abort()
  activeController?.abort()
  dismissToast(PROGRESS_TOAST_ID)
})


async function loadCatalog() {
  try {
    catalog.value = await officialApps({ signal: storageController.signal })
  } catch (err) {
    if (err?.name !== 'AbortError') catalogError.value = err?.message || t('install.catalogFailed')
  } finally { catalogLoading.value = false }
}

function catalogName(id, name) {
  return String(name || '').trim() || id
}

async function installCatalog(offer) {
  if (busy.value) return
  error.value = ''
  catalogBusy.value = true
  const generation = nextAttempt()
  const controller = new AbortController()
  activeController = controller
  notify.progress(t('install.installingNotification', { name: catalogName(offer.id, offer.name) }), { id: PROGRESS_TOAST_ID })
  try {
    const result = await installOfficialApp(offer.id, offer.version, offer.token, { signal: controller.signal })
    if (!currentAttempt(generation)) return
    emit('installed', result)
    emit('close')
  } catch (err) {
    if (!currentAttempt(generation)) return
    if (openProvenance(err, { kind: 'catalog', offer })) return
    reportFailure(err)
  } finally {
    if (activeController === controller) activeController = null
    if (currentAttempt(generation)) {
      catalogBusy.value = false
      dismissToast(PROGRESS_TOAST_ID)
    }
  }
}
function cancelled(err) {
  return err?.name === 'AbortError' || err?.message === t('errors.installCancelled')
}

function beforeClose() {
  // Closing while an install is in flight would hide progress without stopping
  // the transfer; the Cancel button aborts first.
  return !busy.value
}

function cancelInstall() {
  if (!busy.value) return
  attemptSerial += 1
  activeController?.abort()
  activeController = null
  // The superseded attempt's handlers ignore their late result, so the dialog
  // must release its own busy state here instead of waiting for that finally.
  fileBusy.value = false
  urlBusy.value = false
  catalogBusy.value = false
  provenanceBusy.value = false
  provenance.value = null
  dismissToast(PROGRESS_TOAST_ID)
}

function reportFailure(err) {
  if (cancelled(err)) {
    notify.info(t('install.cancelled'))
    return
  }
  error.value = err?.message || t('install.failed')
  notify.error(error.value)
}

// openProvenance shows the consent dialog only for the daemon's structured
// challenge with a real digest. A malformed or incomplete refusal stays an
// ordinary error, so there is no path to "Install anyway" without the bytes
// that refusal identified.
function openProvenance(err, source) {
  if (!err?.confirmationRequired || !err.artifactSha256) return false
  error.value = ''
  provenance.value = {
    appName: String(err.appName || '').trim() || t('install.thisApplication'),
    artifactSha256: String(err.artifactSha256),
    source
  }
  provenanceBusy.value = false
  nextTick(() => provenanceCancel.value?.focus())
  return true
}

// Cancelling the consent prompt changes nothing: the challenge response is
// already finished, and no pending upload, staging tree or URL fetch remains.
function dismissProvenance() {
  attemptSerial += 1
  activeController?.abort()
  activeController = null
  provenanceBusy.value = false
  provenance.value = null
}

// confirmProvenanceInstall retries the exact source with the digest the daemon
// validated. The daemon compares it with the freshly staged bytes, so a file
// or URL that changed since the challenge is refused instead of installed.
async function confirmProvenanceInstall() {
  const challenge = provenance.value
  if (!challenge || provenanceBusy.value) return
  provenanceBusy.value = true
  const generation = nextAttempt()
  const controller = new AbortController()
  activeController = controller
  try {
    let result
    if (challenge.source.kind === 'file') {
      progress.value = 0
      result = await installPackage(challenge.source.file, {
        signal: controller.signal,
        confirmedUnattestedSha256: challenge.artifactSha256,
        onProgress(value) {
          progress.value = value
        }
      })
      progress.value = 1
    } else if (challenge.source.kind === 'url') {
      result = await installPackageFromURL(challenge.source.url, {
        signal: controller.signal,
        confirmedUnattestedSha256: challenge.artifactSha256
      })
    } else {
      result = await installOfficialApp(
        challenge.source.offer.id,
        challenge.source.offer.version,
        challenge.source.offer.token,
        { signal: controller.signal, confirmedUnattestedSha256: challenge.artifactSha256 }
      )
    }
    if (!currentAttempt(generation)) return
    provenance.value = null
    emit('installed', result)
    emit('close')
  } catch (err) {
    if (!currentAttempt(generation)) return
    provenance.value = null
    reportFailure(err)
  } finally {
    if (activeController === controller) activeController = null
    if (currentAttempt(generation)) provenanceBusy.value = false
  }
}

async function installFile(file) {
  if (busy.value) return
  const problem = packageFileError(file)
  if (problem) {
    error.value = problem
    notify.error(problem)
    return
  }
  error.value = ''
  progress.value = 0
  fileBusy.value = true
  const generation = nextAttempt()
  const controller = new AbortController()
  activeController = controller
  try {
    const result = await installPackage(file, {
      signal: controller.signal,
      onProgress(value) {
        progress.value = value
      }
    })
    if (!currentAttempt(generation)) return
    progress.value = 1
    emit('installed', result)
    emit('close')
  } catch (err) {
    if (!currentAttempt(generation)) return
    if (openProvenance(err, { kind: 'file', file })) return
    reportFailure(err)
  } finally {
    if (activeController === controller) activeController = null
    if (currentAttempt(generation)) fileBusy.value = false
  }
}

async function installFromURL() {
  if (busy.value) return
  const problem = packageURLError(url.value)
  if (problem) {
    error.value = problem
    notify.error(problem)
    return
  }
  error.value = ''
  urlBusy.value = true
  const source = url.value.trim()
  const generation = nextAttempt()
  const controller = new AbortController()
  activeController = controller
  try {
    const result = await installPackageFromURL(source, { signal: controller.signal })
    if (!currentAttempt(generation)) return
    emit('installed', result)
    emit('close')
  } catch (err) {
    if (!currentAttempt(generation)) return
    if (openProvenance(err, { kind: 'url', url: source })) return
    reportFailure(err)
  } finally {
    if (activeController === controller) activeController = null
    if (currentAttempt(generation)) urlBusy.value = false
  }
}

function pickFile() {
  if (busy.value) return
  fileInput.value?.click()
}

function onPick(event) {
  const file = event.target?.files?.[0]
  // Allow re-picking the same file after a failed install.
  if (event.target) event.target.value = ''
  installFile(file)
}

function startDrag() {
  if (!busy.value) dragging.value = true
}

function onDrop(event) {
  dragging.value = false
  if (busy.value) return
  installFile(event.dataTransfer?.files?.[0])
}
</script>

<template>
  <ModalDialog
    max-width="max-w-xl"
    :title="$t('install.title')"
    :before-close="beforeClose"
    @close="emit('close')"
  >
    <div class="flex flex-wrap items-center justify-between gap-4 rounded border border-base-300 p-3">
      <dl class="flex flex-col justify-between gap-2">
        <div>
          <dt class="text-xs uppercase tracking-wide text-base-content/60">{{ $t('install.diskFree') }}</dt>
          <dd class="data-value">{{ freeText }}</dd>
        </div>
        <div>
          <dt class="text-xs uppercase tracking-wide text-base-content/60">{{ $t('install.diskUsed') }}</dt>
          <dd class="data-value">{{ usedText }}</dd>
        </div>
      </dl>

      <div
        v-if="storagePercent !== null"
        class="radial-progress"
        :class="storageTone"
        :style="{ '--value': storagePercent }"
        :aria-valuenow="storagePercent"
        role="progressbar"
        :aria-label="$t('install.percentUsedAria', { percent: storagePercent })"
      >
        {{ storagePercent }}%<br/>
        <span class="text-xs uppercase tracking-wide text-base-content/60">{{ $t('install.usedLabel') }}</span>
      </div>
      <div v-else class="text-sm text-base-content/60" role="status">{{ $t('common.unavailable') }}</div>
    </div>

    <p v-if="storageLoading" class="mt-1 text-xs text-base-content/60">{{ $t('install.checkingFilesystem') }}</p>
    <p v-else-if="storageError" class="mt-1 text-xs text-warning">{{ storageError }}</p>

    <section class="mt-4" aria-labelledby="official-apps-title">
      <h3 id="official-apps-title" class="font-semibold">{{ $t('install.catalogTitle') }}</h3>
      <p v-if="catalogLoading" role="status" class="text-sm">{{ $t('install.catalogLoading') }}</p>
      <p v-else-if="catalogError" role="alert" class="text-sm text-warning">{{ catalogError }}</p>
      <p v-else-if="!catalog.length" class="text-sm">{{ $t('install.catalogEmpty') }}</p>
      <div v-for="offer in catalogItems" :key="offer.id" class="mt-2 rounded border border-base-300 p-3">
        <div class="flex items-center justify-between gap-2">
          <div>
            <div class="font-medium">{{ catalogName(offer.id, offer.name) }}</div>
            <div class="text-xs text-base-content/60">
              {{ $t('install.catalogVersion', { version: offer.version }) }}
              <template v-if="offer.state !== 'available'">
                · {{ $t('install.catalogState.' + offer.state) }}
              </template>
              <template v-if="offer.installed">
                · {{ $t('install.installedVersion', { version: offer.installed }) }}
              </template>
          </div>
          </div>
          <button type="button" class="btn btn-primary btn-sm" :disabled="busy || offer.state === 'installed' || runs.some(run => run.appId === offer.id)" @click="installCatalog(offer)">
            {{ $t(offer.state === 'update' ? 'install.update' : 'install.install') }}
          </button>
        </div>
        <p v-if="runs.some(run => run.appId === offer.id)" class="mt-2 text-xs text-warning">{{ $t('install.stopFirst') }}</p>
        <p v-if="selectedProviders[offer.id]" class="mt-2 text-xs text-warning">{{ $t('install.selectedProvider') }}</p>
      </div>

      <a v-if="catalog.length" class="btn btn-xs btn-outline mt-2" @click="() => collapseCatalog = !collapseCatalog">
        <template v-if="collapseCatalog">
          Показать все ({{ catalog.length }}) <Icon size="1rem">keyboard_arrow_down</Icon>
        </template>
        <template v-else>
          Свернуть <Icon size="1rem">keyboard_arrow_up</Icon>
        </template>
      </a>

    </section>

    <p class="mt-3 text-sm">
      {{ $t('install.choosePackage') }}
    </p>

    <input
      ref="fileInput"
      type="file"
      class="hidden"
      accept=".tar.gz,application/gzip"
      :disabled="busy"
      @change="onPick"
    />

    <button
      type="button"
      class="mt-2 flex w-full flex-col items-center gap-1 rounded-box border-2 border-dashed p-6 text-center transition-colors disabled:opacity-50"
      :class="dragging ? 'border-primary bg-base-200' : 'border-base-300 hover:border-primary'"
      :disabled="busy"
      :aria-label="$t('install.chooseFileAria')"
      @click="pickFile"
      @dragenter.prevent="startDrag"
      @dragover.prevent="startDrag"
      @dragleave.prevent="dragging = false"
      @drop.prevent="onDrop"
    >
      <Icon size="32px" class="text-primary">cloud_upload</Icon>
      <span class="text-sm font-medium">
        {{ dragging ? $t('install.dropPackage') : $t('install.dropOrChoose') }}
      </span>
      <span class="text-xs text-base-content/60">
        {{ $t('install.maxPerPackage', { size: formatBytes(MAX_PACKAGE_BYTES) }) }}
      </span>
    </button>

    <div v-if="fileBusy" class="mt-2 flex items-center gap-3" role="status">
      <progress
        class="progress progress-primary flex-1"
        :value="Math.round(progress * 100)"
        max="100"
        :aria-label="$t('install.uploadProgress')"
      />
      <span class="text-sm font-mono">{{ Math.round(progress * 100) }}%</span>
    </div>

    <form class="mt-4 flex flex-col gap-2" @submit.prevent="installFromURL">
      <label for="app-package-url" class="text-sm font-medium">{{ $t('install.installFromUrl') }}</label>
      <div class="flex flex-wrap gap-2">
        <input
          id="app-package-url"
          v-model="url"
          type="url"
          inputmode="url"
          autocomplete="off"
          spellcheck="false"
          placeholder="https://example.com/app-1.0.0.tar.gz"
          class="input input-bordered input-sm min-w-0 flex-1"
          :disabled="busy"
        />
        <button type="submit" class="btn btn-primary btn-sm" :disabled="busy">
          <Icon size="16px">download</Icon>
          {{ $t('install.install') }}
        </button>
      </div>
      <p class="text-xs text-base-content/60">
        {{ $t('install.urlHint') }}
      </p>
    </form>

    <div v-if="urlBusy" class="mt-2 flex items-center gap-2 text-sm" role="status">
      <span class="loading loading-spinner loading-sm"></span>
      <span>{{ $t('install.downloading') }}</span>
    </div>

    <div v-if="error" class="alert alert-error mt-3 py-2 text-sm" role="alert">
      <span>{{ error }}</span>
    </div>

    <div v-if="busy" class="mt-3 flex justify-end">
      <button type="button" class="btn btn-ghost btn-sm" @click="cancelInstall">
        {{ $t('install.cancelInstall') }}
      </button>
    </div>
  </ModalDialog>

  <!-- The daemon has already discarded the staging tree and released the
       upload slot. This prompt only decides whether the same validated bytes
       may be installed; Cancel leaves the device unchanged. -->
  <ModalDialog
    v-if="provenance"
    :title="$t('install.provenanceTitle')"
    max-width="max-w-lg"
    :before-close="() => !provenanceBusy"
    @close="dismissProvenance"
  >
    <p class="text-sm">{{ $t('install.provenanceWarning') }}</p>
    <p class="mt-3 text-sm">{{ $t('install.provenanceQuestion', { application_name: provenance.appName }) }}</p>
    <template #footer>
      <button
        ref="provenanceCancel"
        type="button"
        class="btn btn-ghost"
        autofocus
        data-provenance-cancel
        @click="dismissProvenance"
      >
        {{ $t('common.cancel') }}
      </button>
      <button
        type="button"
        class="btn btn-warning"
        :disabled="provenanceBusy"
        :aria-busy="provenanceBusy"
        @click="confirmProvenanceInstall"
      >
        {{ $t('install.installAnyway') }}
      </button>
    </template>
  </ModalDialog>
</template>
