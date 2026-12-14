<script setup lang="ts">
import { onMounted, ref, computed, watch } from 'vue'
import axios from 'axios'
import DOMPurify from 'dompurify'
import hljs from 'highlight.js/lib/common'
import { ElMessage, ElMessageBox } from 'element-plus'
import { useI18n } from 'vue-i18n'
import { getLocale, setLocale, SUPPORTED_LOCALES, type AppLocale } from '@/i18n'

type SafetyDefaultAction = 'allow' | 'confirm' | 'block'
type LlmManagerDialogMode = 'create' | 'edit'

interface SettingsForm {
  safety_default_action: SafetyDefaultAction
  mcp_api_token: string
  demo_mode: boolean
  llm_api_base: string
  llm_api_key: string
  llm_model_id: string
  llm_extra_body: string
}

interface SettingsResponse {
  safety_default_action?: string
  mcp_api_token?: string
  demo_mode?: boolean
}

interface MainModelConfigResponse {
  llm_api_base?: string
  llm_api_key?: string
  llm_model_id?: string
  llm_extra_body?: string
  usage_key?: string
  usage_label?: string
  platform_id?: number | null
  model_id?: number | null
}

// 后端 GET /api/llm-status/manager 的真实返回形状：平台列表与模型映射分开、
// 用途绑定在 usage_slots。后端同时回 selected_platform_id / selected_model_id。
interface RawManagedModel {
  id: number
  platform_id: number
  model_name: string
  display_name?: string
  extra_body?: string
}

interface RawManagedPlatform {
  id: number
  name: string
  base_url: string
  has_api_key?: boolean
  api_key_set?: boolean
  model_count?: number
}

interface RawManagerSnapshot {
  platforms?: RawManagedPlatform[]
  models?: Record<string, RawManagedModel[]>
  usage_slots?: Array<{ usage_key: string; selected_platform_id?: number; selected_model_id?: number }>
  selected_platform_id?: number | null
  selected_model_id?: number | null
  platform?: RawManagedPlatform
  model?: RawManagedModel
  snapshot?: RawManagerSnapshot
}

// 前端内部统一形态：以平台为管理单位，模型嵌在平台下。
interface ManagedModel {
  model_id: number
  model_name: string
  display_name: string
  extra_body: string
}

interface ManagedPlatform {
  platform_id: number
  name: string
  base_url: string
  api_key_set: boolean
  models: ManagedModel[]
}

interface LLMManagerSnapshot {
  selected_platform_id: number | null
  selected_model_id: number | null
  platforms: ManagedPlatform[]
  usage_bindings?: MainModelConfigResponse[]
}

function normalizeManagerSnapshot(raw: RawManagerSnapshot | null | undefined): LLMManagerSnapshot | null {
  if (!raw || !Array.isArray(raw.platforms)) {
    return null
  }
  const modelsByPlatform = raw.models ?? {}
  const platforms: ManagedPlatform[] = raw.platforms.map((p) => ({
    platform_id: p.id,
    name: p.name,
    base_url: p.base_url,
    api_key_set: Boolean(p.has_api_key ?? p.api_key_set),
    models: (modelsByPlatform[String(p.id)] ?? []).map((m) => ({
      model_id: m.id,
      model_name: m.model_name,
      display_name: m.display_name || m.model_name,
      extra_body: m.extra_body ?? '{}',
    })),
  }))
  const mainSlot = raw.usage_slots?.find((s) => s.usage_key === 'main')
  const selectedPlatformId = raw.selected_platform_id ?? mainSlot?.selected_platform_id ?? null
  const selectedModelId = raw.selected_model_id ?? mainSlot?.selected_model_id ?? null
  return {
    selected_platform_id: selectedPlatformId && selectedPlatformId > 0 ? selectedPlatformId : null,
    selected_model_id: selectedModelId && selectedModelId > 0 ? selectedModelId : null,
    platforms,
    usage_bindings: raw.usage_slots?.map((s) => ({
      usage_key: s.usage_key,
      platform_id: s.selected_platform_id ?? null,
      model_id: s.selected_model_id ?? null,
    })),
  }
}

interface UsageTokenStats {
  usage_key: string
  tokens: number
  total_tokens: number
  prompt_tokens: number
  completion_tokens: number
  requests: number
  errors: number
}

interface UsageTokenSnapshot {
  usage_key: string
  usage_label: string
  last_24h: UsageTokenStats
  last_7d: UsageTokenStats
  total: UsageTokenStats
}

// 后端 GET /api/llm-status/usage 真实返回：{ usage: { main|reason: { last_24h, last_7d, total, config } } }，
// 其中 Totals 只有 tokens/requests/errors（不是 total_tokens）。
interface RawUsageResponse {
  usage?: Record<
    string,
    {
      last_24h?: { tokens?: number; requests?: number; errors?: number }
      last_7d?: { tokens?: number; requests?: number; errors?: number }
      total?: { tokens?: number; requests?: number; errors?: number }
    }
  >
}

function normalizeUsageSnapshots(raw: RawUsageResponse): UsageTokenSnapshot[] {
  const toStats = (usageKey: string, t?: { tokens?: number; requests?: number; errors?: number }): UsageTokenStats => ({
    usage_key: usageKey,
    tokens: t?.tokens ?? 0,
    total_tokens: t?.tokens ?? 0,
    prompt_tokens: 0,
    completion_tokens: 0,
    requests: t?.requests ?? 0,
    errors: t?.errors ?? 0,
  })
  return Object.entries(raw.usage ?? {}).map(([key, v]) => ({
    usage_key: key,
    usage_label: key,
    last_24h: toStats(key, v.last_24h),
    last_7d: toStats(key, v.last_7d),
    total: toStats(key, v.total),
  }))
}

interface PlatformProbeSyncResponse {
  snapshot?: RawManagerSnapshot
  probed?: number
  synced?: number
  created?: number
}

interface PlatformDialogForm {
  name: string
  base_url: string
  api_key: string
  clear_api_key: boolean
}

const settings = ref<SettingsForm>({
  safety_default_action: 'confirm',
  mcp_api_token: '',
  demo_mode: false,
  llm_api_base: '',
  llm_api_key: '',
  llm_model_id: '',
  llm_extra_body: '',
})
const { t } = useI18n()

const saving = ref(false)
const testing = ref(false)
const loading = ref(false)
const fetchingModels = ref(false)
const testStatus = ref<'success' | 'error' | null>(null)
const currentLocale = ref<AppLocale>(getLocale())

const llmKeyConfigured = ref(true)
const llmKeyDialogVisible = ref(false)
const llmKeyValue = ref('')
const llmKeySaving = ref(false)

const tokenSpeed = ref<number | null>(null)
const usageSnapshots = ref<UsageTokenSnapshot[]>([])
const reasonConfig = ref<MainModelConfigResponse>({
  usage_key: 'reason',
  usage_label: '',
  llm_api_base: '',
  llm_api_key: '',
  llm_model_id: '',
  llm_extra_body: '',
  platform_id: null,
  model_id: null,
})
const mainExtraBodyExpanded = ref<string[]>([])
const reasonExtraBodyExpanded = ref<string[]>([])

const managerLoading = ref(false)
const managerOperating = ref(false)
const managerSnapshot = ref<LLMManagerSnapshot>({
  selected_platform_id: null,
  selected_model_id: null,
  platforms: [],
})
const selectedPlatformId = ref<number | null>(null)
const reasonPlatformId = ref<number | null>(null)

const platformDialogVisible = ref(false)
const platformDialogMode = ref<LlmManagerDialogMode>('create')
const platformDialogSaving = ref(false)
const platformForm = ref<PlatformDialogForm>({
  name: '',
  base_url: '',
  api_key: '',
  clear_api_key: false,
})

let syncingPlatformSelection = false

const localeLabelKeyMap: Record<AppLocale, string> = {
  'zh-CN': 'language.options.zhCN',
  'en-US': 'language.options.enUS',
  'ja-JP': 'language.options.jaJP',
}

const localeOptions = computed(() =>
  SUPPORTED_LOCALES.map((code) => ({
    value: code,
    label: t(localeLabelKeyMap[code]),
  })),
)

const platformOptions = computed(() => managerSnapshot.value.platforms)
const selectedPlatform = computed(() =>
  platformOptions.value.find((platform) => platform.platform_id === selectedPlatformId.value) ?? null,
)
const reasonSelectedPlatform = computed(() =>
  platformOptions.value.find((platform) => platform.platform_id === reasonPlatformId.value) ?? null,
)
const reasonModelOptions = computed(() => reasonSelectedPlatform.value?.models ?? [])
const mainUsageSnapshot = computed(() => usageSnapshots.value.find((item) => item.usage_key === 'main'))
const reasonUsageSnapshot = computed(() => usageSnapshots.value.find((item) => item.usage_key === 'reason'))

// 当前选中平台下的模型（主模型选择的目标数据源）
const mainModelOptions = computed(() => selectedPlatform.value?.models ?? [])

// 主模型当前的数值 ID（绑定在选中平台时才有效），供选择框双向绑定
const mainSelectedModelId = computed<number | null>(() => {
  if (!selectedPlatform.value || !settings.value.llm_model_id) {
    return null
  }
  const hit = selectedPlatform.value.models.find(
    (m) => m.model_name === settings.value.llm_model_id,
  )
  return hit?.model_id ?? null
})

const platformDialogTitle = computed(() => {
  if (platformDialogMode.value === 'create') {
    return t('settings.llm.platformDialogCreateTitle')
  }
  return t('settings.llm.platformDialogEditTitle')
})

watch(selectedPlatformId, (nextPlatformId) => {
  if (syncingPlatformSelection) {
    return
  }
  if (nextPlatformId === null || nextPlatformId === managerSnapshot.value.selected_platform_id) {
    return
  }

  void switchPlatformAsMain(nextPlatformId)
})

function getErrorMessage(error: unknown, fallback: string): string {
  if (axios.isAxiosError(error)) {
    const data = error.response?.data as { detail?: unknown; error?: unknown } | undefined
    const detail = data?.detail
    if (typeof detail === 'string' && detail.trim()) {
      return detail
    }
    const backendError = data?.error
    if (typeof backendError === 'string' && backendError.trim()) {
      return backendError
    }
    if (typeof error.message === 'string' && error.message.trim()) {
      return error.message
    }
    return fallback
  }

  if (error instanceof Error && error.message.trim()) {
    return error.message
  }
  return fallback
}

function normalizeSafetyAction(value: string | undefined): SafetyDefaultAction {
  if (value === 'allow' || value === 'block') {
    return value
  }
  return 'confirm'
}

function applyMainModelConfig(config: MainModelConfigResponse) {
  settings.value.llm_api_base = config.llm_api_base || ''
  settings.value.llm_api_key = config.llm_api_key || ''
  settings.value.llm_model_id = config.llm_model_id || ''
  settings.value.llm_extra_body = config.llm_extra_body || ''
}

function applyReasonModelConfig(config: MainModelConfigResponse) {
  // 后端未绑定时返回 platform_id/model_id=0（不是 null）；归一为 null 避免下拉显示 "0"
  const pid = config.platform_id && config.platform_id > 0 ? config.platform_id : null
  const mid = config.model_id && config.model_id > 0 ? config.model_id : null
  reasonConfig.value = {
    ...reasonConfig.value,
    ...config,
    usage_key: 'reason',
    llm_api_base: config.llm_api_base || '',
    llm_api_key: '',
    llm_model_id: config.llm_model_id || '',
    llm_extra_body: config.llm_extra_body || '',
    platform_id: pid,
    model_id: mid,
  }
  reasonPlatformId.value = pid
}

// 统一入口：接受后端原始快照（平台+模型映射+用途槽位），归一化后再应用。
// 这样首次加载与增删改后的刷新走同一逻辑，不会两处字段理解不一致。
// preservePlatformId：探测/刷新后保留用户当前选中的平台上下文；快照里的
// selected_platform_id 只代表 main 用途绑定，未绑定时后端回退首个平台，
// 若无条件套用会把用户刚选的平台（如 cmd）切走，看起来像探测无反应。
function applyManagerSnapshot(raw: RawManagerSnapshot, preservePlatformId?: number | null) {
  const snapshot = normalizeManagerSnapshot(raw)
  if (!snapshot) {
    return
  }
  managerSnapshot.value = snapshot
  syncingPlatformSelection = true
  const fallbackId = snapshot.selected_platform_id ?? snapshot.platforms[0]?.platform_id ?? null
  const keepId =
    preservePlatformId !== undefined && preservePlatformId !== null
      ? preservePlatformId
      : selectedPlatformId.value
  selectedPlatformId.value =
    keepId !== null && snapshot.platforms.some((p) => p.platform_id === keepId) ? keepId : fallbackId
  const reasonBinding = snapshot.usage_bindings?.find((item) => item.usage_key === 'reason')
  if (reasonBinding) {
    reasonPlatformId.value =
      reasonBinding.platform_id && reasonBinding.platform_id > 0 ? reasonBinding.platform_id : null
    reasonConfig.value.model_id =
      reasonBinding.model_id && reasonBinding.model_id > 0 ? reasonBinding.model_id : null
    reasonConfig.value.llm_model_id = reasonBinding.llm_model_id || ''
  }
  syncingPlatformSelection = false
}

function handleLocaleChange(nextLocale: string | number | boolean) {
  const locale = nextLocale as AppLocale
  setLocale(locale)
  currentLocale.value = locale
  ElMessage.success(t('settings.messages.languageUpdated', { label: t(localeLabelKeyMap[locale]) }))
}

async function handleDemoModeChange(nextValue: string | number | boolean) {
  const enabled = Boolean(nextValue)
  if (enabled) {
    try {
      await ElMessageBox.confirm(
        t('settings.demo.confirmMessage'),
        t('settings.demo.confirmTitle'),
        {
          type: 'warning',
          confirmButtonText: t('settings.demo.confirmButton'),
          cancelButtonText: t('common.cancel'),
        },
      )
    } catch {
      settings.value.demo_mode = false
      return
    }
  }
  await saveSettings(false)
}

async function loadMainModelConfig(showError = true) {
  try {
    const response = await axios.get<MainModelConfigResponse>('/api/llm-status/main')
    applyMainModelConfig(response.data)
  } catch (error: unknown) {
    if (showError) {
      ElMessage.error(getErrorMessage(error, t('settings.messages.loadFailed')))
    }
  }
}

async function loadReasonModelConfig(showError = true) {
  try {
    const response = await axios.get<MainModelConfigResponse>('/api/llm-status/usage/reason')
    applyReasonModelConfig(response.data)
  } catch (error: unknown) {
    if (showError) {
      ElMessage.error(getErrorMessage(error, t('settings.messages.loadFailed')))
    }
  }
}

async function loadUsageSnapshots(showError = true) {
  try {
    const response = await axios.get<RawUsageResponse>('/api/llm-status/usage')
    usageSnapshots.value = normalizeUsageSnapshots(response.data)
  } catch (error: unknown) {
    if (showError) {
      ElMessage.error(getErrorMessage(error, t('settings.messages.usageLoadFailed')))
    }
  }
}

async function refreshManagerSnapshot(showError = true) {
  managerLoading.value = true
  try {
    const response = await axios.get<RawManagerSnapshot>('/api/llm-status/manager')
    applyManagerSnapshot(response.data)
    return true
  } catch (error: unknown) {
    if (showError) {
      ElMessage.error(getErrorMessage(error, t('settings.messages.managerLoadFailed')))
    }
    return false
  } finally {
    managerLoading.value = false
  }
}

function getMainModelPayload() {
  return {
    llm_api_base: settings.value.llm_api_base,
    llm_api_key: settings.value.llm_api_key,
    llm_model_id: settings.value.llm_model_id,
    llm_extra_body: settings.value.llm_extra_body,
  }
}

async function persistMainModelConfig() {
  await axios.put('/api/llm-status/main', getMainModelPayload())
  await refreshManagerSnapshot(false)
}

async function loadSettings() {
  loading.value = true
  try {
    const [settingsRes, llmRes, reasonRes, managerRes, usageRes] = await Promise.all([
      axios.get<SettingsResponse>('/api/settings'),
      axios.get<MainModelConfigResponse>('/api/llm-status/main'),
      axios.get<MainModelConfigResponse>('/api/llm-status/usage/reason'),
      axios.get<RawManagerSnapshot>('/api/llm-status/manager'),
      axios.get<RawUsageResponse>('/api/llm-status/usage'),
    ])

    settings.value.safety_default_action = normalizeSafetyAction(settingsRes.data.safety_default_action)
    settings.value.mcp_api_token = settingsRes.data.mcp_api_token || ''
    settings.value.demo_mode = settingsRes.data.demo_mode ?? false
    applyMainModelConfig(llmRes.data)
    applyReasonModelConfig(reasonRes.data)
    applyManagerSnapshot(managerRes.data)
    usageSnapshots.value = normalizeUsageSnapshots(usageRes.data)
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.loadFailed')))
  } finally {
    loading.value = false
  }
}

async function saveSettings(silent = false) {
  if (loading.value) return

  saving.value = true
  try {
    formatExtraBody()

    await Promise.all([
      axios.put('/api/settings', {
        safety_default_action: settings.value.safety_default_action,
        mcp_api_token: settings.value.mcp_api_token,
        demo_mode: settings.value.demo_mode,
      }),
      persistMainModelConfig(),
    ])

    if (!silent) {
      ElMessage.success(t('settings.messages.saved'))
    }
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
  } finally {
    saving.value = false
  }
}

async function saveReasonModelConfig(silent = false) {
  if (loading.value) return

  saving.value = true
  try {
    formatReasonExtraBody()
    const response = await axios.put<MainModelConfigResponse>('/api/llm-status/usage/reason', {
      llm_api_base: reasonConfig.value.llm_api_base || '',
      llm_api_key: '',
      llm_model_id: reasonConfig.value.llm_model_id || '',
      llm_extra_body: reasonConfig.value.llm_extra_body || '',
    })
    applyReasonModelConfig(response.data)
    if (!silent) {
      ElMessage.success(t('settings.messages.mappingModelSaved'))
    }
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
  } finally {
    saving.value = false
  }
}

async function saveUsageSelection(usageKey: 'main' | 'reason', platformId: number, modelId: number) {
  managerOperating.value = true
  try {
    const response = await axios.post<RawManagerSnapshot>('/api/llm-status/manager/usage-selection', {
      usage_key: usageKey,
      platform_id: platformId,
      model_id: modelId,
    })
    applyManagerSnapshot(response.data)
    if (usageKey === 'reason') {
      await loadReasonModelConfig(false)
    } else {
      await loadMainModelConfig(false)
    }
    ElMessage.success(
      usageKey === 'reason'
        ? t('settings.messages.mappingSelectionSaved')
        : t('settings.messages.mainSelectionSaved'),
    )
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
  } finally {
    managerOperating.value = false
  }
}

async function handleReasonModelChange(modelId: number | null) {
  if (modelId === null || reasonPlatformId.value === null) {
    return
  }
  await saveUsageSelection('reason', reasonPlatformId.value, modelId)
}

async function handleReasonPlatformChange(platformId: number | null) {
  if (platformId === null) {
    return
  }
  const platform = platformOptions.value.find((item) => item.platform_id === platformId)
  const firstModel = platform?.models[0]
  if (!firstModel) {
    ElMessage.warning(t('settings.llm.noModelsHint'))
    return
  }
  await saveUsageSelection('reason', platformId, firstModel.model_id)
}

async function saveMcpToken(silent = false) {
  if (loading.value) return

  saving.value = true
  try {
    await axios.put('/api/settings', {
      safety_default_action: settings.value.safety_default_action,
      mcp_api_token: settings.value.mcp_api_token,
      demo_mode: settings.value.demo_mode,
    })

    if (!silent) {
      ElMessage.success(t('settings.messages.saved'))
    }
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
  } finally {
    saving.value = false
  }
}

function formatExtraBody() {
  let body = settings.value.llm_extra_body.trim()
  if (!body) return
  if (!body.startsWith('{')) body = `{${body}`
  if (!body.endsWith('}')) body = `${body}}`
  try {
    const parsed = JSON.parse(body)
    settings.value.llm_extra_body = JSON.stringify(parsed, null, 2)
  } catch {
    ElMessage.warning(t('settings.messages.formatJsonWarning'))
    settings.value.llm_extra_body = body
  }
}

function formatReasonExtraBody() {
  let body = (reasonConfig.value.llm_extra_body || '').trim()
  if (!body) {
    reasonConfig.value.llm_extra_body = ''
    return
  }
  if (!body.startsWith('{')) body = `{${body}`
  if (!body.endsWith('}')) body = `${body}}`
  try {
    const parsed = JSON.parse(body)
    reasonConfig.value.llm_extra_body = JSON.stringify(parsed, null, 2)
  } catch {
    ElMessage.warning(t('settings.messages.formatJsonWarning'))
    reasonConfig.value.llm_extra_body = body
  }
}

// OpenAI Chat Completions 协议的 reasoning_effort 档位（从低到高）
const REASONING_EFFORT_LEVELS = ['minimal', 'low', 'medium', 'high', 'xhigh', 'max'] as const
type ReasoningEffortLevel = (typeof REASONING_EFFORT_LEVELS)[number]

// 解析附加参数为对象：空 / {} / 非法 JSON 时返回 {}；非法时弹警告并返回 null，
// 交由调用方决定是否中止，避免快捷按钮悄悄覆盖用户手写内容。
function parseExtraBodyObject(raw: string): Record<string, unknown> | null {
  const text = (raw || '').trim()
  if (!text || text === '{}') {
    return {}
  }
  try {
    const parsed: unknown = JSON.parse(text)
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>
    }
    ElMessage.warning(t('settings.messages.formatJsonWarning'))
    return null
  } catch {
    ElMessage.warning(t('settings.messages.formatJsonWarning'))
    return null
  }
}

function currentReasoningEffort(raw: string): ReasoningEffortLevel | '' {
  const obj = parseExtraBodyObject(raw)
  if (!obj) {
    return ''
  }
  const v = obj['reasoning_effort']
  return typeof v === 'string' && (REASONING_EFFORT_LEVELS as readonly string[]).includes(v)
    ? (v as ReasoningEffortLevel)
    : ''
}

const mainReasoningEffort = computed(() => currentReasoningEffort(settings.value.llm_extra_body))
const reasonReasoningEffort = computed(() => currentReasoningEffort(reasonConfig.value.llm_extra_body || ''))

// 快捷设置 reasoning_effort：合并进现有 JSON（保留其它字段）；
// level 为空字符串时移除该字段。写回后立即持久化对应用途的配置。
async function applyReasoningEffort(target: 'main' | 'reason', level: ReasoningEffortLevel | '') {
  const raw = target === 'main' ? settings.value.llm_extra_body : reasonConfig.value.llm_extra_body || ''
  const obj = parseExtraBodyObject(raw)
  if (!obj) {
    return
  }
  if (level) {
    obj['reasoning_effort'] = level
  } else {
    delete obj['reasoning_effort']
  }
  const next = JSON.stringify(obj)
  if (target === 'main') {
    settings.value.llm_extra_body = next
    formatExtraBody()
    await persistMainModelConfig()
  } else {
    reasonConfig.value.llm_extra_body = next
    formatReasonExtraBody()
    await saveReasonModelConfig(false)
  }
}

function formatPlatformLabel(platform: ManagedPlatform): string {
  const keyStatus = platform.api_key_set
    ? t('settings.llm.apiKeyConfigured')
    : t('settings.llm.apiKeyMissing')
  return `${platform.name} · ${keyStatus}`
}

function openCreatePlatformDialog() {
  platformDialogMode.value = 'create'
  platformForm.value = {
    name: '',
    base_url: '',
    api_key: '',
    clear_api_key: false,
  }
  platformDialogVisible.value = true
}

function openEditPlatformDialog() {
  if (!selectedPlatform.value) {
    ElMessage.warning(t('settings.messages.platformRequired'))
    return
  }

  platformDialogMode.value = 'edit'
  platformForm.value = {
    name: selectedPlatform.value.name,
    base_url: selectedPlatform.value.base_url,
    api_key: '',
    clear_api_key: false,
  }
  platformDialogVisible.value = true
}

async function submitPlatformDialog() {
  const name = platformForm.value.name.trim()
  const baseUrl = platformForm.value.base_url.trim()

  if (!name) {
    ElMessage.warning(t('settings.llm.platformNameLabel'))
    return
  }
  if (!baseUrl) {
    ElMessage.warning(t('settings.llm.platformBaseUrlLabel'))
    return
  }

  platformDialogSaving.value = true
  try {
    let response
    if (platformDialogMode.value === 'create') {
      response = await axios.post<RawManagerSnapshot>('/api/llm-status/manager/platforms', {
        name,
        base_url: baseUrl,
        api_key: platformForm.value.api_key.trim(),
      })
      ElMessage.success(t('settings.messages.platformCreated'))
    } else {
      if (selectedPlatformId.value === null) {
        throw new Error(t('settings.messages.platformRequired'))
      }

      const shouldUpdateApiKey =
        platformForm.value.clear_api_key || platformForm.value.api_key.trim().length > 0

      const updatePayload: {
        name: string
        base_url: string
        update_api_key: boolean
        api_key?: string
      } = {
        name,
        base_url: baseUrl,
        update_api_key: shouldUpdateApiKey,
      }

      if (shouldUpdateApiKey) {
        updatePayload.api_key = platformForm.value.clear_api_key ? '' : platformForm.value.api_key.trim()
      }

      response = await axios.put<RawManagerSnapshot>(
        `/api/llm-status/manager/platforms/${selectedPlatformId.value}`,
        updatePayload,
      )
      ElMessage.success(t('settings.messages.platformUpdated'))
    }

    applyManagerSnapshot(response.data)
    platformDialogVisible.value = false
    await loadMainModelConfig(false)
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
  } finally {
    platformDialogSaving.value = false
  }
}

async function deleteCurrentPlatform() {
  if (!selectedPlatform.value) {
    ElMessage.warning(t('settings.messages.platformRequired'))
    return
  }

  try {
    await ElMessageBox.confirm(
      t('settings.messages.confirmDeletePlatform', { name: selectedPlatform.value.name }),
      t('settings.llm.deletePlatform'),
      {
        type: 'warning',
        confirmButtonText: t('common.delete'),
        cancelButtonText: t('common.cancel'),
      },
    )

    managerOperating.value = true
    const response = await axios.delete<RawManagerSnapshot>(
      `/api/llm-status/manager/platforms/${selectedPlatform.value.platform_id}`,
    )
    applyManagerSnapshot(response.data)
    await loadMainModelConfig(false)
    ElMessage.success(t('settings.messages.platformDeleted'))
  } catch (error: unknown) {
    if (error !== 'cancel' && error !== 'close') {
      ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
    }
  } finally {
    managerOperating.value = false
  }
}

// 以平台为管理单位：选中平台只更新当前平台上下文，不自动改主模型绑定。
// 主模型 = 当前平台 + 明确选中的模型（见 handleMainModelChange）。
async function switchPlatformAsMain(platformId: number) {
  syncingPlatformSelection = true
  selectedPlatformId.value = platformId
  syncingPlatformSelection = false
  // 切平台后主模型选择应跟随新平台：若当前主模型不属于新平台则清空，
  // 由用户在主模型下拉中明确选择；有已绑定模型时该下拉默认回显它。
  const platform = platformOptions.value.find((item) => item.platform_id === platformId)
  const stillValid = platform?.models.some((m) => m.model_name === settings.value.llm_model_id)
  if (!stillValid) {
    settings.value.llm_model_id = ''
  }
}

// 主模型选择：平台上下文已确定，这里仅把选中的模型（数值 ID）绑为 main 用途。
async function handleMainModelChange(modelId: number | null) {
  if (modelId === null || selectedPlatformId.value === null) {
    return
  }
  const platform = selectedPlatform.value
  const model = platform?.models.find((m) => m.model_id === modelId)
  if (!model) {
    return
  }
  settings.value.llm_model_id = model.model_name
  settings.value.llm_api_base = platform?.base_url ?? ''
  await saveUsageSelection('main', selectedPlatformId.value, modelId)
}

async function testConnection() {
  formatExtraBody()
  testing.value = true
  testStatus.value = null
  try {
    const platform = selectedPlatform.value
    const response = await axios.post<{ ok?: boolean; detail?: string; reply?: string; speed?: number | null; result?: { content?: string } }>('/api/llm-status/test', {
      llm_api_base: platform?.base_url ?? settings.value.llm_api_base,
      llm_api_key: '',
      llm_model_id: settings.value.llm_model_id,
      llm_extra_body: settings.value.llm_extra_body,
    })
    if (response.data.ok === false) {
      throw new Error(response.data.detail || t('settings.messages.testFailed'))
    }
    tokenSpeed.value = typeof response.data.speed === 'number' ? response.data.speed : null
    ElMessage.success(t('settings.messages.testSuccess', { reply: response.data.reply || response.data.result?.content || '' }))
    testStatus.value = 'success'
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.testFailed')))
    testStatus.value = 'error'
  } finally {
    testing.value = false
  }
}

// 探测当前选中平台：用 probe-and-sync 把 /models 同步进平台模型库，
// 同步结果直接刷新平台快照，主模型下拉随即出现新模型。无需也无处再填地址/Key。
async function fetchModels() {
  if (selectedPlatformId.value === null || !selectedPlatform.value) {
    ElMessage.warning(t('settings.messages.platformRequired'))
    return
  }
  const probedPlatformId = selectedPlatformId.value
  fetchingModels.value = true
  try {
    const response = await axios.post<PlatformProbeSyncResponse>(
      `/api/llm-status/manager/platforms/${probedPlatformId}/probe-and-sync`,
    )
    if (response.data.snapshot) {
      applyManagerSnapshot(response.data.snapshot, probedPlatformId)
    } else {
      await refreshManagerSnapshot(false)
    }
    const probed =
      response.data.probed ?? managerSnapshot.value.platforms.find((p) => p.platform_id === selectedPlatformId.value)?.models.length ?? 0
    if (probed === 0) {
      ElMessage.warning(t('settings.messages.modelsEmpty'))
    } else {
      ElMessage.success(t('settings.messages.modelsProbed', { count: probed }))
    }
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.probeFailed')))
  } finally {
    fetchingModels.value = false
  }
}

async function generateMcpToken() {
  settings.value.mcp_api_token = crypto.randomUUID().replace(/-/g, '')
  await saveMcpToken(true)
  ElMessage.success(t('settings.messages.tokenGenerated'))
}

async function copyBearerToken() {
  const token = settings.value.mcp_api_token
  if (!token) {
    ElMessage.warning(t('settings.mcp.tokenFillHint'))
    return
  }
  try {
    await navigator.clipboard.writeText(`Bearer ${token}`)
    ElMessage.success(t('settings.messages.tokenCopied'))
  } catch {
    ElMessage.error(t('settings.messages.copyFailed'))
  }
}

async function handleSafetyActionChange(val: string) {
  if (val === 'allow') {
    try {
      await ElMessageBox.confirm(t('settings.dialogs.allowConfirmMessage'), t('settings.dialogs.allowConfirmTitle'), {
        type: 'warning',
        confirmButtonText: t('settings.dialogs.allowConfirmButton'),
        cancelButtonText: t('common.cancel'),
      })
      await ElMessageBox.confirm(t('settings.dialogs.finalConfirmMessage'), t('settings.dialogs.finalConfirmTitle'), {
        type: 'error',
        confirmButtonText: t('settings.dialogs.finalConfirmButton'),
        cancelButtonText: t('settings.dialogs.finalCancelButton'),
      })
    } catch {
      settings.value.safety_default_action = 'confirm'
    }
  }
  await saveSettings(false)
}

function resolveMcpGatewayOrigin(): string {
  const isViteDevServer = import.meta.env.DEV && window.location.port === '5173'
  if (isViteDevServer) {
    const devBackend = import.meta.env.VITE_BACKEND_PROXY_TARGET || 'http://localhost:6689'
    return devBackend.replace(/\/+$/, '')
  }
  return `${window.location.protocol}//${window.location.host}`.replace(/\/+$/, '')
}

const mcpGatewayOrigin = computed(() => resolveMcpGatewayOrigin())
const mcpGatewayUrl = computed(() => `${mcpGatewayOrigin.value}/mcp/`)
const mcpSseUrl = computed(() => `${mcpGatewayOrigin.value}/mcp/sse`)
const mcpJsonExample = computed(() => {
  const token = settings.value.mcp_api_token || t('settings.mcp.tokenFillHint')
  const url = mcpGatewayUrl.value

  return JSON.stringify(
    {
      mcpServers: {
        'lui-for-all-remote': {
          type: 'streamable-http',
          url,
          headers: {
            Authorization: `Bearer ${token}`,
          },
        },
      },
    },
    null,
    2,
  )
})

async function copyMcpJson() {
  try {
    await navigator.clipboard.writeText(mcpJsonExample.value)
    ElMessage.success(t('settings.messages.jsonCopied'))
  } catch {
    ElMessage.error(t('settings.messages.copyFailed'))
  }
}

function highlightJson(code: string) {
  let html = code
  html = hljs.highlight(code, { language: 'json' }).value
  return DOMPurify.sanitize(html, {
    ALLOWED_TAGS: ['span'],
    ALLOWED_ATTR: ['class', 'style'],
  })
}

async function checkLlmKeyStatus() {
  try {
    // 后端真实返回 { has_active_key, ... }，不是 { configured }；兼容两种字段避免误报未配置。
    const resp = await axios.get<{ configured?: boolean; has_active_key?: boolean }>('/api/llm-status/llm-key-status')
    llmKeyConfigured.value = Boolean(resp.data.has_active_key ?? resp.data.configured)
  } catch {
    llmKeyConfigured.value = false
  }
}

function openLlmKeyDialog() {
  llmKeyValue.value = ''
  llmKeyDialogVisible.value = true
}

async function submitLlmKey() {
  const key = llmKeyValue.value.trim()
  if (!key) {
    ElMessage.warning(t('settings.llm.llmKeyEmptyHint'))
    return
  }
  if (key.length < 8) {
    ElMessage.warning(t('settings.llm.llmKeyTooShort'))
    return
  }
  llmKeySaving.value = true
  try {
    await axios.post('/api/llm-status/set-llm-key', { key })
    llmKeyConfigured.value = true
    llmKeyDialogVisible.value = false
    ElMessage.success(t('settings.llm.llmKeySetSuccess'))
  } catch (error: unknown) {
    ElMessage.error(getErrorMessage(error, t('settings.messages.saveFailed')))
  } finally {
    llmKeySaving.value = false
  }
}

onMounted(async () => {
  await loadSettings()
  await checkLlmKeyStatus()
})
</script>

<template>
  <div class="settings-page">
    <div class="header-section">
      <div class="header-titles">
        <h2>{{ t('settings.pageTitle') }}</h2>
        <p class="subtitle">{{ t('settings.subtitle') }}</p>
      </div>
    </div>

    <div class="content-scroll" v-loading="loading">
      <el-form :model="settings" label-position="top" class="settings-form" autocomplete="off">
        <div class="cards-grid">

          <!-- Language Config Card -->
          <el-card class="setting-card language-card fade-in-up" shadow="never" style="animation-delay: 0s;">
            <template #header>
              <div class="card-header">
                <Icon icon="lucide:languages" class="card-icon" />
                <div>
                  <div class="card-title">{{ t('settings.language.cardTitle') }}</div>
                  <div class="card-desc">{{ t('settings.language.cardDesc') }}</div>
                </div>
              </div>
            </template>

            <el-form-item :label="t('settings.language.sectionLabel')">
              <el-radio-group v-model="currentLocale" class="language-radio-group" size="large" @change="handleLocaleChange">
                <el-radio-button
                  v-for="option in localeOptions"
                  :key="option.value"
                  :label="option.value"
                  :value="option.value"
                >
                  {{ option.label }}
                </el-radio-button>
              </el-radio-group>
              <div class="language-hint">
                {{ t('settings.language.hint') }}
              </div>
            </el-form-item>
          </el-card>

          <!-- 演示模式配置 -->
          <el-card class="setting-card demo-mode-card fade-in-up" shadow="never" style="animation-delay: 0.03s;">
            <template #header>
              <div class="card-header">
                <Icon icon="lucide:monitor-play" class="card-icon" />
                <div>
                  <div class="card-title">{{ t('settings.demo.cardTitle') }}</div>
                  <div class="card-desc">{{ t('settings.demo.cardDesc') }}</div>
                </div>
              </div>
            </template>

            <div class="demo-mode-row">
              <div class="demo-mode-copy">
                <div class="demo-mode-label">{{ t('settings.demo.toggleLabel') }}</div>
                <div class="demo-mode-hint">{{ t('settings.demo.toggleHint') }}</div>
              </div>
              <el-switch
                v-model="settings.demo_mode"
                :active-text="t('settings.demo.enabled')"
                :inactive-text="t('settings.demo.disabled')"
                :aria-label="t('settings.demo.toggleLabel')"
                @change="handleDemoModeChange"
              />
            </div>

            <el-alert
              v-if="settings.demo_mode"
              :title="t('settings.demo.warningTitle')"
              type="warning"
              show-icon
              :closable="false"
              class="demo-mode-alert"
            >
              <template #default>{{ t('settings.demo.warningBody') }}</template>
            </el-alert>
          </el-card>

          <!-- LLM Key Warning Banner -->
          <transition name="el-zoom-in-top">
            <el-alert
              v-if="!llmKeyConfigured"
              :title="t('settings.llm.llmKeyNotConfigured')"
              type="warning"
              show-icon
              :closable="false"
              class="llm-key-alert fade-in-up"
              style="animation-delay: 0.03s;"
            >
              <template #default>
                <div class="llm-key-alert-content">
                  <span>{{ t('settings.llm.llmKeyRequiredHint') }}</span>
                  <el-button type="primary" size="small" @click="openLlmKeyDialog" plain>
                    <Icon icon="lucide:key-round" style="margin-right: 4px;" />
                    {{ t('settings.llm.setLlmKey') }}
                  </el-button>
                </div>
              </template>
            </el-alert>
          </transition>
          
          <!-- LLM Config Card -->
          <el-card class="setting-card fade-in-up llm-card" shadow="never" style="animation-delay: 0.05s;">
            <template #header>
              <div class="card-header">
                <Icon icon="lucide:cpu" class="card-icon" />
                <div style="flex: 1;">
                  <div class="card-title">{{ t('settings.llm.cardTitle') }}</div>
                  <div class="card-desc">{{ t('settings.llm.cardDesc') }}</div>
                </div>
                
                <div class="llm-actions">
                  <transition name="el-fade-in">
                    <div v-if="tokenSpeed !== null" class="token-speed-indicator">
                      <Icon icon="lucide:gauge" />
                      <span>{{ tokenSpeed.toFixed(1) }} {{ t('settings.llm.speedTestUnit') }}</span>
                    </div>
                  </transition>
                  <transition name="el-fade-in">
                    <div v-if="testStatus === 'success'" class="status-indicator success">
                      <Icon icon="lucide:check-circle-2" /> <span>{{ t('settings.llm.statusConnected') }}</span>
                    </div>
                  </transition>
                  <transition name="el-fade-in">
                    <div v-if="testStatus === 'error'" class="status-indicator error">
                      <Icon icon="lucide:x-circle" /> <span>{{ t('settings.llm.statusFailed') }}</span>
                    </div>
                  </transition>
                  <el-button @click="testConnection" :loading="testing" plain round size="default" class="test-btn">
                    <Icon icon="lucide:zap" class="btn-icon" /> {{ t('settings.llm.testConnection') }}
                  </el-button>
                </div>
              </div>
            </template>
            
            <!-- 平台为管理单位：先选平台（置顶，与增删按钮同行），再选该平台下的主模型 -->
            <div class="manager-panel platform-top-panel" v-loading="managerLoading || managerOperating">
              <el-form-item :label="t('settings.llm.platformLabel')" class="manager-form-item platform-form-item">
                <div class="platform-row">
                  <el-select
                    v-model="selectedPlatformId"
                    class="platform-select"
                    :placeholder="t('settings.llm.platformPlaceholder')"
                    :disabled="platformOptions.length === 0"
                  >
                    <el-option
                      v-for="platform in platformOptions"
                      :key="platform.platform_id"
                      :label="formatPlatformLabel(platform)"
                      :value="platform.platform_id"
                    />
                  </el-select>
                  <div class="manager-actions">
                    <el-button plain @click="openCreatePlatformDialog">
                      <Icon icon="lucide:plus-circle" class="btn-icon" />
                      {{ t('settings.llm.addPlatform') }}
                    </el-button>
                    <el-button plain :disabled="!selectedPlatform" @click="openEditPlatformDialog">
                      <Icon icon="lucide:pen-square" class="btn-icon" />
                      {{ t('settings.llm.editPlatform') }}
                    </el-button>
                    <el-button plain type="danger" :disabled="!selectedPlatform" @click="deleteCurrentPlatform">
                      <Icon icon="lucide:trash-2" class="btn-icon" />
                      {{ t('settings.llm.deletePlatform') }}
                    </el-button>
                  </div>
                </div>
              </el-form-item>
            </div>

            <el-row :gutter="24" class="model-config-grid">
              <el-col :span="24" :lg="12">
                <div class="model-config-column">
                  <div class="model-config-heading">
                    <Icon icon="lucide:bot" />
                    <div>
                      <strong>{{ t('settings.llm.primaryModelTitle') }}</strong>
                      <span>{{ t('settings.llm.primaryModelDesc') }}</span>
                    </div>
                  </div>

                  <el-form-item :label="t('settings.llm.modelIdLabel')">
                    <div class="model-select-wrap">
                      <el-select
                        :model-value="mainSelectedModelId"
                        :placeholder="t('settings.llm.modelIdPlaceholder')"
                        filterable
                        default-first-option
                        :loading="fetchingModels"
                        :disabled="!selectedPlatform || mainModelOptions.length === 0"
                        @change="handleMainModelChange"
                        class="model-select"
                      >
                        <template #prefix><Icon icon="lucide:bot" /></template>
                        <el-option v-for="model in mainModelOptions" :key="model.model_id" :label="model.model_name" :value="model.model_id" />
                      </el-select>
                      <el-button @click="fetchModels" :loading="fetchingModels" :disabled="!selectedPlatform" plain>
                        <Icon icon="lucide:radar" /> {{ t('settings.llm.probeModels') }}
                      </el-button>
                    </div>
                    <div v-if="selectedPlatform && mainModelOptions.length === 0" class="manager-empty-hint">
                      {{ t('settings.llm.noModelsHint') }}
                    </div>
                  </el-form-item>
                  <el-collapse v-model="mainExtraBodyExpanded" class="extra-body-collapse">
                    <el-collapse-item name="main">
                      <template #title><Icon icon="lucide:braces" /> {{ t('settings.llm.extraBodyLabel') }}</template>
                      <div class="reasoning-effort-row">
                        <span>{{ t('settings.llm.reasoningEffortLabel') }}</span>
                        <el-select
                          :model-value="mainReasoningEffort"
                          :placeholder="t('settings.llm.reasoningEffortPlaceholder')"
                          clearable
                          class="reasoning-effort-select"
                          @change="(v: string) => applyReasoningEffort('main', (v || '') as ReasoningEffortLevel | '')"
                        >
                          <el-option v-for="level in REASONING_EFFORT_LEVELS" :key="level" :label="level" :value="level" />
                        </el-select>
                      </div>
                      <el-input
                        v-model="settings.llm_extra_body"
                        type="textarea"
                        :rows="4"
                        :placeholder="t('settings.llm.extraBodyPlaceholder')"
                        @blur="formatExtraBody"
                        @change="() => saveSettings(false)"
                      />
                    </el-collapse-item>
                  </el-collapse>
                </div>
              </el-col>

              <el-col :span="24" :lg="12">
                <div class="model-config-column mapping-model-column">
                  <div class="model-config-heading">
                    <Icon icon="lucide:workflow" />
                    <div>
                      <strong>{{ t('settings.llm.mappingModelTitle') }}</strong>
                      <span>{{ t('settings.llm.mappingModelDesc') }}</span>
                    </div>
                  </div>

                  <el-form-item :label="t('settings.llm.mappingPlatformLabel')">
                    <el-select
                      v-model="reasonPlatformId"
                      class="manager-select"
                      :placeholder="t('settings.llm.platformPlaceholder')"
                      :disabled="platformOptions.length === 0"
                      @change="handleReasonPlatformChange"
                    >
                      <el-option v-for="platform in platformOptions" :key="platform.platform_id" :label="formatPlatformLabel(platform)" :value="platform.platform_id" />
                    </el-select>
                  </el-form-item>
                  <el-form-item :label="t('settings.llm.mappingModelLabel')">
                    <el-select
                      :model-value="reasonConfig.model_id"
                      class="manager-select"
                      :placeholder="t('settings.llm.modelPlaceholder')"
                      :disabled="reasonModelOptions.length === 0"
                      @change="handleReasonModelChange"
                    >
                      <el-option
                        v-for="model in reasonModelOptions"
                        :key="model.model_id"
                        :label="model.display_name || model.model_name"
                        :value="model.model_id"
                      />
                    </el-select>
                  </el-form-item>
                  <el-collapse v-model="reasonExtraBodyExpanded" class="extra-body-collapse">
                    <el-collapse-item name="reason">
                      <template #title><Icon icon="lucide:braces" /> {{ t('settings.llm.extraBodyLabel') }}</template>
                      <div class="reasoning-effort-row">
                        <span>{{ t('settings.llm.reasoningEffortLabel') }}</span>
                        <el-select
                          :model-value="reasonReasoningEffort"
                          :placeholder="t('settings.llm.reasoningEffortPlaceholder')"
                          clearable
                          class="reasoning-effort-select"
                          @change="(v: string) => applyReasoningEffort('reason', (v || '') as ReasoningEffortLevel | '')"
                        >
                          <el-option v-for="level in REASONING_EFFORT_LEVELS" :key="level" :label="level" :value="level" />
                        </el-select>
                      </div>
                      <el-input
                        v-model="reasonConfig.llm_extra_body"
                        type="textarea"
                        :rows="4"
                        :placeholder="t('settings.llm.extraBodyPlaceholder')"
                        @blur="saveReasonModelConfig(false)"
                      />
                    </el-collapse-item>
                  </el-collapse>
                </div>
              </el-col>
            </el-row>

            <div class="usage-summary">
              <div class="usage-summary-heading">
                <div>
                  <strong>{{ t('settings.llm.tokenUsageTitle') }}</strong>
                  <span>{{ t('settings.llm.tokenUsageDesc') }}</span>
                </div>
                <el-button text @click="loadUsageSnapshots(false)"><Icon icon="lucide:refresh-cw" /></el-button>
              </div>
              <div class="usage-summary-grid">
                <div class="usage-summary-item">
                  <span>{{ t('settings.llm.primaryModelTitle') }}</span>
                  <strong>{{ mainUsageSnapshot?.last_24h.total_tokens?.toLocaleString() || '0' }}</strong>
                  <small>{{ t('settings.llm.tokenUsage24h') }}</small>
                </div>
                <div class="usage-summary-item">
                  <span>{{ t('settings.llm.mappingModelTitle') }}</span>
                  <strong>{{ reasonUsageSnapshot?.last_24h.total_tokens?.toLocaleString() || '0' }}</strong>
                  <small>{{ t('settings.llm.tokenUsage24h') }}</small>
                </div>
                <div class="usage-summary-item">
                  <span>{{ t('settings.llm.tokenUsageTotal') }}</span>
                  <strong>{{ ((mainUsageSnapshot?.total.total_tokens || 0) + (reasonUsageSnapshot?.total.total_tokens || 0)).toLocaleString() }}</strong>
                  <small>{{ t('settings.llm.tokenUsageAllTime') }}</small>
                </div>
              </div>
            </div>

          </el-card>

          <!-- Safety Config Card -->
          <el-card class="setting-card fade-in-up" shadow="never" style="animation-delay: 0.15s;">
            <template #header>
              <div class="card-header">
                <Icon icon="lucide:shield-alert" class="card-icon" />
                <div>
                  <div class="card-title">{{ t('settings.safety.cardTitle') }}</div>
                  <div class="card-desc">{{ t('settings.safety.cardDesc') }}</div>
                </div>
              </div>
            </template>
            
            <el-form-item :label="t('settings.safety.defaultAction')">
              <el-select v-model="settings.safety_default_action" @change="handleSafetyActionChange" style="width: 100%;">
                <el-option :label="t('settings.safety.allow')" value="allow">
                  <div class="flex-option">
                    <Icon icon="lucide:unlock" class="text-danger" />
                    <span class="text-danger">{{ t('settings.safety.allow') }}</span>
                  </div>
                </el-option>
                <el-option :label="t('settings.safety.confirm')" value="confirm">
                  <div class="flex-option">
                    <Icon icon="lucide:user-check" class="text-success" />
                    <span>{{ t('settings.safety.confirm') }}</span>
                  </div>
                </el-option>
                <el-option :label="t('settings.safety.block')" value="block">
                  <div class="flex-option">
                    <Icon icon="lucide:ban" />
                    <span>{{ t('settings.safety.block') }}</span>
                  </div>
                </el-option>
              </el-select>
              
              <transition name="el-zoom-in-top">
                <div v-if="settings.safety_default_action === 'allow'" class="allow-warning">
                  <Icon icon="lucide:flame" class="warning-icon" />
                  <div class="warning-text">
                    {{ t('settings.safety.allowWarning') }}
                  </div>
                </div>
              </transition>
            </el-form-item>
          </el-card>

          <!-- MCP Config Card -->
          <el-card class="setting-card fade-in-up" shadow="never" style="animation-delay: 0.25s;">
            <template #header>
              <div class="card-header">
                <Icon icon="lucide:network" class="card-icon" />
                <div>
                  <div class="card-title">{{ t('settings.mcp.cardTitle') }}</div>
                  <div class="card-desc">{{ t('settings.mcp.cardDesc') }}</div>
                </div>
              </div>
            </template>

            <el-alert
              :title="t('settings.mcp.warningTitle')"
              type="error"
              show-icon
              :closable="false"
              style="margin-bottom: 24px;"
            >
              <template #title>{{ t('settings.mcp.warningBody') }}</template>
            </el-alert>

            <el-form-item :label="t('settings.mcp.tokenLabel')">
              <el-input
                :model-value="settings.mcp_api_token ? `Bearer ${settings.mcp_api_token}` : ''"
                readonly
                autocomplete="off"
                :placeholder="t('settings.mcp.tokenPlaceholder')"
              >
                <template #prefix>
                  <Icon icon="lucide:key" />
                </template>
                <template #append>
                  <div class="mcp-token-btns">
                    <el-button @click="copyBearerToken" :disabled="!settings.mcp_api_token">
                      <Icon icon="lucide:copy" /> {{ t('settings.mcp.copyToken') }}
                    </el-button>
                    <el-button @click="generateMcpToken">
                      <Icon icon="lucide:dices" /> {{ t('settings.mcp.generateToken') }}
                    </el-button>
                  </div>
                </template>
              </el-input>
            </el-form-item>

            <el-form-item :label="t('settings.mcp.clientConfigLabel')">
              <div class="mcp-instructions">
                <div class="instruction-box">
                  <div style="display: flex; justify-content: space-between; align-items: center; margin-bottom: 10px;">
                    <h4>
                      <Icon icon="lucide:terminal" />
                      {{ t('settings.mcp.clientConfigTitle') }}
                    </h4>
                    <el-button size="small" @click="copyMcpJson" plain round>
                      <Icon icon="lucide:copy" style="margin-right: 4px;" /> {{ t('settings.mcp.copyJson') }}
                    </el-button>
                  </div>
                  <p>{{ t('settings.mcp.instructions') }}</p>
                  <p class="instruction-note">
                    <Icon icon="lucide:shield-check" /> {{ t('settings.mcp.transportMode') }}
                  </p>
                  <ul class="manual-fields">
                    <li>{{ t('settings.mcp.manualFieldType') }}<code>Stream HTTP / streamable-http</code></li>
                    <li>{{ t('settings.mcp.manualFieldUrl') }}<code>{{ mcpGatewayUrl }}</code></li>
                    <li>{{ t('settings.mcp.manualFieldHeaderName') }}<code>Authorization</code></li>
                    <li>
                      {{ t('settings.mcp.manualFieldHeaderValue') }}
                      <code>Bearer {{ settings.mcp_api_token || t('settings.mcp.tokenFillHint') }}</code>
                    </li>
                    <li>{{ t('settings.mcp.manualFieldSse') }}<code>{{ mcpSseUrl }}</code></li>
                  </ul>
                  <p class="instruction-note">
                    <Icon icon="lucide:server" /> {{ t('settings.mcp.gatewayAddress') }}<code>{{ mcpGatewayUrl }}</code>
                  </p>
                  <div class="code-block" v-html="highlightJson(mcpJsonExample)"></div>
                  <p class="instruction-note">
                    <Icon icon="lucide:info" /> {{ t('settings.mcp.gatewayNote') }}
                  </p>
                </div>
              </div>
            </el-form-item>
          </el-card>
        </div>
      </el-form>

      <el-dialog v-model="platformDialogVisible" :title="platformDialogTitle" width="560px" destroy-on-close>
        <el-form :model="platformForm" label-position="top" class="dialog-form" @submit.prevent>
          <el-form-item :label="t('settings.llm.platformNameLabel')" required>
            <el-input
              v-model="platformForm.name"
              :placeholder="t('settings.llm.platformNamePlaceholder')"
              autocomplete="off"
            />
          </el-form-item>
          <el-form-item :label="t('settings.llm.platformBaseUrlLabel')" required>
            <el-input
              v-model="platformForm.base_url"
              :placeholder="t('settings.llm.platformBaseUrlPlaceholder')"
              autocomplete="off"
            />
          </el-form-item>
          <el-form-item :label="t('settings.llm.platformApiKeyLabel')">
            <el-input
              v-model="platformForm.api_key"
              type="password"
              show-password
              :placeholder="t('settings.llm.platformApiKeyPlaceholder')"
              autocomplete="off"
            />
            <el-checkbox v-model="platformForm.clear_api_key" class="dialog-checkbox">
              {{ t('settings.llm.clearPlatformApiKey') }}
            </el-checkbox>
          </el-form-item>
        </el-form>

        <template #footer>
          <div class="dialog-footer">
            <el-button @click="platformDialogVisible = false">{{ t('common.cancel') }}</el-button>
            <el-button type="primary" :loading="platformDialogSaving" @click="submitPlatformDialog">
              {{ t('common.submit') }}
            </el-button>
          </div>
        </template>
      </el-dialog>

      <!-- LLM Key Dialog -->
      <el-dialog v-model="llmKeyDialogVisible" :title="t('settings.llm.setLlmKey')" width="480px" destroy-on-close>
        <el-form label-position="top" @submit.prevent>
          <el-form-item :label="t('settings.llm.llmKeyLabel')">
            <el-input
              v-model="llmKeyValue"
              type="password"
              show-password
              :placeholder="t('settings.llm.llmKeyPlaceholder')"
              autocomplete="off"
              @keyup.enter="submitLlmKey"
            />
            <div class="llm-key-hint">{{ t('settings.llm.llmKeyDesc') }}</div>
          </el-form-item>
        </el-form>
        <template #footer>
          <div class="dialog-footer">
            <el-button @click="llmKeyDialogVisible = false">{{ t('common.cancel') }}</el-button>
            <el-button type="primary" :loading="llmKeySaving" @click="submitLlmKey">
              {{ t('common.submit') }}
            </el-button>
          </div>
        </template>
      </el-dialog>

    </div>
  </div>
</template>

<style scoped>
.settings-page {
  height: 100%;
  display: flex;
  flex-direction: column;
  background-color: var(--el-bg-color-page);
}

.header-section {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 24px 40px;
  background: var(--el-bg-color);
  border-bottom: 1px solid var(--el-border-color-lighter);
  z-index: 10;
}

.header-titles h2 {
  margin: 0;
  font-size: 22px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}

.subtitle {
  margin: 6px 0 0;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}

/* .global-actions 已移除，无全局保存按钮 */

.status-indicator {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 14px;
  font-weight: 500;
  animation: fadeIn 0.3s ease;
}
.status-indicator.success { color: var(--el-color-success); }
.status-indicator.error { color: var(--el-color-danger); }

.btn-icon {
  margin-right: 6px;
  font-size: 1.1em;
}

.content-scroll {
  flex: 1;
  overflow-y: auto;
  padding: 32px 40px;
}

.settings-form {
  max-width: 1400px;
  margin: 0 auto;
}

.cards-grid {
  display: flex;
  flex-direction: column;
  gap: 24px;
}

.setting-card {
  border-radius: 12px;
  border: 1px solid var(--el-border-color-light);
  background: var(--el-bg-color);
}

.language-card {
  border: 1px solid var(--el-color-primary-light-5);
  background: linear-gradient(180deg, #fafafa 0%, #ffffff 100%);
}

.language-radio-group {
  width: 100%;
  display: flex;
}

.language-radio-group :deep(.el-radio-button) {
  flex: 1;
}

.language-radio-group :deep(.el-radio-button__inner) {
  width: 100%;
  font-weight: 600;
}

.language-hint {
  margin-top: 12px;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}

.demo-mode-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 24px;
}

.demo-mode-copy {
  min-width: 0;
}

.demo-mode-label {
  font-size: 15px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}

.demo-mode-hint {
  margin-top: 6px;
  color: var(--el-text-color-secondary);
  font-size: 13px;
  line-height: 1.6;
}

.demo-mode-alert {
  margin-top: 18px;
}

.card-header {
  display: flex;
  align-items: center;
  gap: 12px;
}

.llm-actions {
  display: flex;
  align-items: center;
  gap: 16px;
  flex-wrap: wrap;
  justify-content: flex-end;
}

.token-speed-indicator {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  color: var(--el-color-primary);
  font-size: 13px;
  font-variant-numeric: tabular-nums;
}

.status-indicator {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 14px;
  font-weight: 500;
}
.status-indicator.success { color: var(--el-color-success); }
.status-indicator.error { color: var(--el-color-danger); }

.test-btn {
  margin-left: 8px;
}

.card-icon {
  font-size: 20px;
  margin-right: 4px;
  color: var(--el-color-primary);
}

.card-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  line-height: 1.2;
}

.card-desc {
  font-size: 12px;
  color: var(--el-text-color-placeholder);
  font-weight: normal;
  margin-top: 4px;
}

.model-select-wrap {
  display: flex;
  width: 100%;
  gap: 12px;
}

.model-select {
  flex-grow: 1;
}

.model-config-grid {
  align-items: stretch;
}

.model-config-column {
  height: 100%;
  padding: 18px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 10px;
  background: var(--el-fill-color-extra-light);
}

.mapping-model-column {
  background: var(--el-bg-color);
}

.model-config-heading {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  margin-bottom: 18px;
  color: var(--el-color-primary);
}

.model-config-heading > svg {
  flex: 0 0 auto;
  margin-top: 2px;
  font-size: 18px;
}

.model-config-heading strong,
.model-config-heading span {
  display: block;
}

.model-config-heading strong {
  color: var(--el-text-color-primary);
  font-size: 15px;
}

.model-config-heading span {
  margin-top: 4px;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  line-height: 1.5;
}

.extra-body-collapse {
  border-top: 1px solid var(--el-border-color-lighter);
  border-bottom: 0;
}

.extra-body-collapse :deep(.el-collapse-item__header) {
  gap: 8px;
  color: var(--el-text-color-secondary);
  font-size: 13px;
}

.extra-body-collapse :deep(.el-collapse-item__wrap) {
  background: transparent;
}

/* reasoning_effort 快捷档位：与附加参数文本框同处折叠区 */
.reasoning-effort-row {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 10px;
  font-size: 12px;
  color: var(--el-text-color-regular);
}

.reasoning-effort-select {
  width: 180px;
}

.usage-summary {
  margin-top: 24px;
  padding: 16px 18px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 10px;
  background: var(--el-bg-color);
}

.usage-summary-heading {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
}

.usage-summary-heading strong,
.usage-summary-heading span {
  display: block;
}

.usage-summary-heading strong {
  color: var(--el-text-color-primary);
  font-size: 14px;
}

.usage-summary-heading span {
  margin-top: 4px;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.usage-summary-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
  margin-top: 14px;
}

.usage-summary-item {
  min-width: 0;
  padding: 12px;
  border-left: 2px solid var(--el-color-primary-light-5);
  background: var(--el-fill-color-extra-light);
}

.usage-summary-item span,
.usage-summary-item small,
.usage-summary-item strong {
  display: block;
}

.usage-summary-item span,
.usage-summary-item small {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.usage-summary-item strong {
  margin: 6px 0 3px;
  color: var(--el-text-color-primary);
  font-size: 20px;
  font-variant-numeric: tabular-nums;
}

.manager-divider {
  margin: 8px 0 12px;
}

.manager-hint {
  margin: 0 0 12px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}

.manager-panel {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 10px;
  padding: 16px;
  background: linear-gradient(180deg, #fcfcfc 0%, #ffffff 100%);
}

/* 平台置顶面板：位于主/建图模型配置之上，先选平台再选模型；下拉与增删按钮同行 */
.platform-top-panel {
  margin-bottom: 20px;
}

.platform-form-item {
  margin-bottom: 0;
}

.platform-row {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
}

/* 平台下拉占剩余宽度，三个按钮紧贴其右侧同一行 */
.platform-select {
  flex: 1;
  min-width: 0;
}

.manager-form-item {
  margin-bottom: 12px;
}

.manager-select {
  width: 100%;
}

.manager-actions {
  display: flex;
  flex-wrap: nowrap;
  align-items: center;
  gap: 10px;
  flex: none;
}

.manager-empty-hint {
  margin-top: 10px;
  font-size: 12px;
  color: var(--el-color-warning);
}

.dialog-form {
  padding-top: 4px;
}

.dialog-checkbox {
  margin-top: 10px;
}

.llm-key-alert {
  margin-bottom: 0;
}
.llm-key-alert-content {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.llm-key-hint {
  margin-top: 8px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
  line-height: 1.5;
}

.dialog-footer {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
}

.flex-option {
  display: flex;
  align-items: center;
  gap: 8px;
}
.text-danger { color: var(--el-color-danger) !important; }
.text-success { color: var(--el-color-success) !important; }

/* 警示区动效与样式 */
.allow-warning {
  display: flex;
  gap: 12px;
  margin-top: 16px;
  padding: 14px 16px;
  border-radius: 8px;
  background: #fff0f0;
  border: 1px solid #ffcccc;
}
.warning-icon {
  font-size: 20px;
  color: #c9302c;
  line-height: 1;
}
.warning-text {
  font-size: 13px;
  color: #c9302c;
  line-height: 1.6;
}

.mcp-token-btns {
  display: flex;
  gap: 8px;
}

.mcp-instructions {
  display: flex;
  flex-direction: column;
  gap: 20px;
  margin-top: 8px;
  width: 100%;
}
.instruction-box {
  background: var(--el-fill-color-light);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  padding: 16px;
}
.instruction-box h4 {
  margin: 0 0 10px 0;
  font-size: 14px;
  color: var(--el-text-color-regular);
  display: flex;
  align-items: center;
  gap: 6px;
}
.instruction-box p {
  margin: 0 0 12px 0;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.instruction-note {
  font-size: 12px !important;
  color: var(--el-text-color-placeholder) !important;
  margin-top: 12px !important;
  margin-bottom: 0 !important;
}
.manual-fields {
  margin: 10px 0 0 0;
  padding-left: 18px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
  line-height: 1.7;
}
.manual-fields li {
  margin: 4px 0;
}
.manual-fields code {
  margin-left: 6px;
}
.code-block {
  background: #f8f9fa;
  color: #24292e;
  padding: 14px;
  border-radius: 6px;
  font-family: ui-monospace, SFMono-Regular, Consolas, "Liberation Mono", Menlo, monospace;
  font-size: 13px;
  line-height: 1.5;
  overflow-x: auto;
  white-space: pre-wrap;
  border: 1px solid var(--el-border-color-lighter);
}

/* 入场动画 */
.fade-in-up {
  opacity: 0;
  animation: fadeInUp 0.5s cubic-bezier(0.16, 1, 0.3, 1) forwards;
}

@keyframes fadeInUp {
  0% { opacity: 0; transform: translateY(15px); }
  100% { opacity: 1; transform: translateY(0); }
}
@keyframes fadeIn {
  0% { opacity: 0; }
  100% { opacity: 1; }
}

:deep(.el-form-item__label) {
  font-weight: 500;
  color: var(--el-text-color-regular);
}

/* ================= 移动端适配 (断点 768px) ================= */
@media (max-width: 768px) {
  .header-section {
    padding: 16px 5%;
  }

  .content-scroll {
    padding: 16px 5%; /* 使用百分比适配窄屏幕 */
  }

  .settings-form {
    width: 100%;
  }

  .cards-grid {
    gap: 16px;
  }

  .card-header {
    flex-direction: column;
    align-items: flex-start;
  }

  .demo-mode-row {
    align-items: flex-start;
    flex-direction: column;
  }

  .llm-actions {
    margin-top: 12px;
    width: 100%;
    justify-content: flex-start;
  }

  .model-select-wrap {
    flex-direction: column;
  }

  /* 窄屏：平台下拉与按钮上下排布，避免挤压 */
  .platform-row {
    flex-direction: column;
    align-items: stretch;
  }

  .manager-actions {
    flex-wrap: wrap;
  }

  .usage-summary-grid {
    grid-template-columns: 1fr;
  }
}
</style>
