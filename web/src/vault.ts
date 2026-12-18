import { computed, onBeforeUnmount, onMounted, reactive, ref, shallowRef } from 'vue'
import { ApiError, api } from '@/api'
import { trackPendingWrite } from '@/assetRecovery'
import { copyText } from '@/clipboard'
import {
  categoryMatches,
  dayNumber,
  expiryBadgeKind,
  expiryHelpNote,
  familyStatuses,
  isFamilyCategory,
  shortDay,
  tierNotes,
  type ExpiryHelpNote,
  type FamilyCategory,
  type FamilyStatus,
  type GroupTier,
  type Tier,
  type TierNote,
} from '@/familyTier'
import { useI18n, type TranslationKey } from '@/i18n'
import type {
  Account,
  FamilyGroup,
  FamilyImportResult,
  ProfileImportResult,
  ProfileImportSource,
  TabID,
  VaultBackupInfo,
  VaultFileError,
  VaultLimits,
  VaultProfile,
} from '@/types'

// 账号资料（密码、辅助邮箱、2FA、备注）与家庭组的前端数据：资料页与账户页共用同一份。
// 约定：
// - 数据只经 GET /api/vault 拉取（不走 SSE）：页面挂载时、60 秒轮询（有页面在用且窗口可见时）、窗口回到前台、每次写操作之后；
//   另外 App 挂载时拉一次，之后每 15 分钟与窗口回到前台时在没有页面轮询时各问一次（侧栏的家庭组到期提示要用，见
//   startVaultBackgroundRefresh）。带 since，没变时服务端只回 unchanged
// - profiles、families 整体替换（shallowRef + Object.freeze），索引在 computed 里一次 O(n) 建 Map，组件里只做 O(1) 查找
// - 打码视图之外的明文（取出、导出的结果）不进这里：复制按钮拿到后立即复制、丢弃；手动复制框与“显示 30 秒”关掉即清空
// - 导入草稿（粘贴的文本、选的文件、预览）只在这个模块的内存里，不写本地存储；导入成功后清空

export const PALETTE_SIZE = 12
// VAULT_POLL_MS 为有页面在用时的轮询间隔
const VAULT_POLL_MS = 60_000
// REQUEST_BUDGET 为发送前按 JSON 转义后计的请求体上限（/api/ 的 8 MiB 减 64 KiB 余量）
export const REQUEST_BUDGET = 8 * 1024 * 1024 - 64 * 1024

// DEFAULT_LIMITS 为第一次拉取之前用的上限（与服务端常量相同）
export const DEFAULT_LIMITS: VaultLimits = {
  import_lines: 20000,
  import_bytes: 4 << 20,
  import_sources: 50,
  line_bytes: 4096,
  password_bytes: 512,
  note_bytes: 2048,
  profiles: 50000,
  groups: 20000,
  group_emails: 20,
  emails_per_request: 20000,
  request_bytes: 8 << 20,
  snapshots: 10,
}

// famClass 返回家庭组颜色的类名（fam-c0…fam-c11，定义在 style.css）；颜色只经类名取，不在组件里写色值
export function famClass(color: number | undefined): string {
  const index = Number.isInteger(color)
    ? (((color ?? 0) % PALETTE_SIZE) + PALETTE_SIZE) % PALETTE_SIZE
    : 0
  return `fam-c${index}`
}

// normEmail 为关联用的邮箱：去首尾空白、转小写（与服务端存的规范化邮箱一致；账户的 label 都是合法邮箱）
export function normEmail(value: string): string {
  return value.trim().toLowerCase()
}

// accountEmail 为账户关联资料与家庭组用的邮箱（账户 label；没有时用 ID）
export function accountEmail(account: Pick<Account, 'id' | 'label'>): string {
  return normEmail(account.label || account.id)
}

export interface VaultSnapshot {
  revision: string
  dir: string
  persistent: boolean
  profiles: readonly VaultProfile[]
  families: readonly FamilyGroup[]
  errors: readonly VaultFileError[]
  backups: readonly VaultBackupInfo[]
  limits: VaultLimits
}

// vaultData 为最近一次拉取到的资料与家庭组（还没拉取到时为 null）
export const vaultData = shallowRef<VaultSnapshot | null>(null)
// vaultStatus：loading 为第一次拉取进行中；error 为最近一次拉取失败的说明（成功后清空，旧数据照常显示）
export const vaultStatus = reactive({ loading: false, error: '' })

export interface FamilyMembership {
  group: FamilyGroup
  role: 'primary' | 'member'
  // position 为在组里的位置：主邮箱 0，成员按录入顺序从 1 起
  position: number
}

export const profileByEmail = computed(() => {
  const map = new Map<string, VaultProfile>()
  for (const profile of vaultData.value?.profiles ?? []) map.set(profile.email, profile)
  return map
})

export const familyByEmail = computed(() => {
  const map = new Map<string, FamilyMembership>()
  for (const group of vaultData.value?.families ?? []) {
    map.set(group.primary, { group, role: 'primary', position: 0 })
    groupMembers(group).forEach((email, index) => {
      map.set(email, { group, role: 'member', position: index + 1 })
    })
  }
  return map
})

export const groupById = computed(() => {
  const map = new Map<string, FamilyGroup>()
  for (const group of vaultData.value?.families ?? []) map.set(group.id, group)
  return map
})

// familiesBySeq 为按创建顺序排列的家庭组（服务端已按 seq 排序，这里再排一次保证顺序）
export const familiesBySeq = computed(() =>
  [...(vaultData.value?.families ?? [])].sort((left, right) => left.seq - right.seq),
)

// fileError 为某个文件的错误状态（没有时为 undefined）
export function fileError(file: 'profiles' | 'families'): VaultFileError | undefined {
  return vaultData.value?.errors.find((entry) => entry.file === file)
}

// groupMembers 为组的成员（人工编辑文件造出的空成员组为空数组）
export function groupMembers(group: FamilyGroup): readonly string[] {
  return group.members ?? []
}

// groupEmails 为组里的全部邮箱：主邮箱在前
export function groupEmails(group: FamilyGroup): string[] {
  return [group.primary, ...groupMembers(group)]
}

// groupSize 为组的人数（主邮箱 + 成员）
export function groupSize(group: FamilyGroup): number {
  return 1 + groupMembers(group).length
}

// useAccountIndex 按关联邮箱索引账户：一个邮箱可能对应多个账户行（两个目录的 label 规范化后相同）；emailOf 为账户 ID → 关联邮箱
export function useAccountIndex(accounts: () => readonly Account[]) {
  return computed(() => {
    const byEmail = new Map<string, Account[]>()
    const emailOf = new Map<string, string>()
    for (const account of accounts()) {
      const email = accountEmail(account)
      emailOf.set(account.id, email)
      const list = byEmail.get(email)
      if (list === undefined) byEmail.set(email, [account])
      else list.push(account)
    }
    return { byEmail, emailOf }
  })
}

// ---------- 拉取与轮询 ----------

let inflight: Promise<void> | null = null
let again = false
let users = 0
let pollTimer: number | undefined

async function fetchOnce(): Promise<void> {
  const { errorText } = useI18n()
  const current = vaultData.value
  if (current === null) vaultStatus.loading = true
  try {
    const view = await api.vault(current?.revision ?? '')
    if (view.unchanged !== true || current === null) {
      vaultData.value = Object.freeze({
        revision: view.revision,
        dir: view.dir ?? '',
        persistent: view.persistent ?? false,
        profiles: Object.freeze(view.profiles ?? []),
        families: Object.freeze(view.families ?? []),
        errors: Object.freeze(view.errors ?? []),
        backups: Object.freeze(view.backups ?? []),
        limits: view.limits ?? DEFAULT_LIMITS,
      })
    }
    vaultStatus.error = ''
  } catch (error) {
    vaultStatus.error = vaultErrorText(error, errorText)
  } finally {
    vaultStatus.loading = false
  }
}

// refreshVault 重新拉取：已有请求在途时并入它，并在它结束后再拉一次（写操作之后的刷新不会拿到写之前的结果）。从不抛错
export function refreshVault(): Promise<void> {
  if (inflight !== null) {
    again = true
    return inflight
  }
  inflight = (async () => {
    try {
      do {
        again = false
        await fetchOnce()
      } while (again)
    } finally {
      inflight = null
    }
  })()
  return inflight
}

function onVisibility(): void {
  if (document.visibilityState === 'visible') void refreshVault()
}

// useVaultData 在组件存续期间保持数据新鲜：挂载时拉取一次；有组件在用时每 60 秒（窗口可见时）与窗口回到前台时刷新
export function useVaultData(): void {
  onMounted(() => {
    users += 1
    if (users === 1) {
      pollTimer = window.setInterval(() => {
        if (document.visibilityState === 'visible') void refreshVault()
      }, VAULT_POLL_MS)
      document.addEventListener('visibilitychange', onVisibility)
    }
    void refreshVault()
  })
  onBeforeUnmount(() => {
    users -= 1
    if (users > 0) return
    window.clearInterval(pollTimer)
    pollTimer = undefined
    document.removeEventListener('visibilitychange', onVisibility)
  })
}

// VAULT_BACKGROUND_MS 为没有页面在轮询时的后台刷新间隔（侧栏的家庭组到期提示用；只走本机管理接口，不涉及 Google）
const VAULT_BACKGROUND_MS = 15 * 60_000
// FAMILY_TODAY_CHECK_MS 为检查“今天”是否已过零点的间隔
const FAMILY_TODAY_CHECK_MS = 60_000

// familyToday 为本地的今天（家庭组到期的“剩 N 天”与颜色按它算）：computed 里直接 new Date() 过了零点不会重算，所以由
// startVaultBackgroundRefresh 每分钟与窗口回到前台时看一次日期，变了才换（只换日期变了的那一次，不会每分钟触发重算）
export const familyToday = shallowRef(new Date())

function checkFamilyToday(): void {
  const now = new Date()
  if (dayNumber(now) !== dayNumber(familyToday.value)) familyToday.value = now
}

// startVaultBackgroundRefresh 由 App 在挂载时调用一次：立即拉一次资料与家庭组；之后每 15 分钟、窗口回到前台时各问一次“有没有变”，
// 只在窗口可见、且没有账户页或资料页在做 60 秒轮询时才问（它们在用时由 useVaultData 负责，免得重复）；每分钟检查一次日期。
// 返回停止函数
export function startVaultBackgroundRefresh(): () => void {
  void refreshVault()
  const idle = () => document.visibilityState === 'visible' && users === 0
  const refreshTimer = window.setInterval(() => {
    if (idle()) void refreshVault()
  }, VAULT_BACKGROUND_MS)
  const todayTimer = window.setInterval(checkFamilyToday, FAMILY_TODAY_CHECK_MS)
  const onVisible = () => {
    if (document.visibilityState !== 'visible') return
    checkFamilyToday()
    if (idle()) void refreshVault()
  }
  document.addEventListener('visibilitychange', onVisible)
  return () => {
    window.clearInterval(refreshTimer)
    window.clearInterval(todayTimer)
    document.removeEventListener('visibilitychange', onVisible)
  }
}

// vaultWrite 执行一次写操作（登记为在途写操作），成功后刷新数据；失败照常抛给调用方
export async function vaultWrite<T>(work: Promise<T>): Promise<T> {
  const result = await trackPendingWrite(work)
  await refreshVault()
  return result
}

// ---------- 错误文案 ----------

const VAULT_ERROR_KEYS: Record<string, TranslationKey> = {
  invalid_request: 'vault.err.invalid_request',
  vault_invalid_email: 'vault.err.vault_invalid_email',
  vault_invalid_field: 'vault.err.vault_invalid_field',
  vault_family_empty: 'vault.err.vault_family_empty',
  vault_too_large: 'vault.err.vault_too_large',
  vault_unreadable: 'vault.err.vault_unreadable',
  vault_full: 'vault.err.vault_full',
  vault_conflict: 'vault.err.vault_conflict',
  vault_suspect_unacked: 'vault.err.vault_suspect_unacked',
  vault_not_found: 'vault.err.vault_not_found',
  vault_family_not_found: 'vault.err.vault_family_not_found',
  vault_totp_missing: 'vault.err.vault_totp_missing',
  vault_totp_invalid: 'vault.err.vault_totp_invalid',
  vault_busy: 'vault.err.vault_busy',
  vault_write_failed: 'vault.err.vault_write_failed',
  vault_unsupported: 'vault.err.vault_unsupported',
}

// vaultErrorText 返回接口错误的界面文案：中文界面用服务端的固定中文说明（更具体，例如哪个字段格式不对）；
// 其他语言按错误码换成本地化文案；连不上服务时为服务离线
export function vaultErrorText(error: unknown, fallback?: (error: unknown) => string): string {
  const { t, locale, errorText } = useI18n()
  if (error instanceof ApiError && error.code !== '') {
    const key = VAULT_ERROR_KEYS[error.code]
    if (locale.value !== 'zh-CN' && key !== undefined) return t(key)
    if (error.message !== '') return error.message
    if (key !== undefined) return t(key)
  }
  return (fallback ?? errorText)(error)
}

// ---------- 跨页跳转（账户页、资料页都会在切页时卸载，靠这里的请求在挂载时消费） ----------

export type VaultSubTab = 'profiles' | 'families' | 'import' | 'familyImport'
export type ProfileListFilter = 'all' | 'exists' | 'missing' | 'totp'

// FamilyCardFilter 为家庭组卡片的筛选：全部、有未存在成员、超过 6 人，以及按权益、要处理、付费未填日期（familyTier.ts 的 FamilyCategory）
export type FamilyCardFilter = 'all' | 'missing' | 'over' | FamilyCategory

export interface VaultViewRequest {
  sub: VaultSubTab
  filter?: ProfileListFilter
  // family 为资料列表按这个家庭组筛选（组编号）
  family?: string
  // familyFilter 为家庭组卡片的筛选（侧栏提示条“去查看”打开卡片并筛“要处理”）
  familyFilter?: FamilyCardFilter
}

export const vaultNav = reactive({
  // tab 为请求 App 切到的页签（App 切换后清空）
  tab: null as TabID | null,
  vault: null as VaultViewRequest | null,
  accounts: null as { family: string } | null,
})

export function openVaultView(request: VaultViewRequest): void {
  vaultNav.vault = request
  vaultNav.tab = 'vault'
}

export function openAccountsView(request: { family: string }): void {
  vaultNav.accounts = request
  vaultNav.tab = 'accounts'
}

// ---------- 导入草稿（只在内存） ----------

export interface ImportFile {
  id: number
  name: string
  size: number
  text: string
  lines: number
  // bytes 为解码后文本的 UTF-8 字节数（计量用，与服务端的上限同口径）
  bytes: number
  // error：not_text 为不像文本文件（二进制或编码不对），read 为读不出来；有错误的文件不参与导入
  error: '' | 'not_text' | 'read'
}

export const profileDraft = reactive({
  text: '',
  files: [] as ImportFile[],
  mode: 'merge' as 'merge' | 'fill_empty',
  ack: false,
  // version 每次改动文本、文件或导入选项时加一（见 ProfilePreview）
  version: 0,
})

// ProfilePreview 为一次预览：version 为预览时草稿的版本（文本、文件、导入选项每改一次加一，预览之后再改即作废）；
// sources 为预览时发送的来源（确认时原样再发一次，保证确认的内容就是预览的内容）
export interface ProfilePreview {
  result: ProfileImportResult
  version: number
  sources: ProfileImportSource[]
}

export const profilePreview = shallowRef<ProfilePreview | null>(null)
// profileImportDone 为最近一次确认导入的结果（结果卡用）；profileImportKept 为导入后留在输入框里的无法识别的粘贴行数
export const profileImportDone = shallowRef<ProfileImportResult | null>(null)
export const profileImportKept = ref(0)

export const familyDraft = reactive({ text: '', lines: false, ack: false, version: 0 })
// familyPreview 为一次录入预览：text、lines 为预览时的内容与开关（确认时原样再发一次），version 同 ProfilePreview
export const familyPreview = shallowRef<{
  result: FamilyImportResult
  version: number
  text: string
  lines: boolean
} | null>(null)
export const familyImportDone = shallowRef<FamilyImportResult | null>(null)

// vaultDraftDirty 为有没导入的草稿（App 登记为未保存的输入：页面文件更新后不自动刷新）
export function vaultDraftDirty(): boolean {
  return (
    profileDraft.text.trim() !== '' ||
    profileDraft.files.length > 0 ||
    familyDraft.text.trim() !== ''
  )
}

// ---------- 复制 ----------

// manualCopy 为手动复制对话框（复制失败时弹出，只读文本框里放要复制的内容；关闭即清空，2 分钟无操作自动关闭）
export const manualCopy = reactive({ open: false, text: '', title: '' })

export function openManualCopy(text: string, title = ''): void {
  Object.assign(manualCopy, { open: true, text, title })
}

export function closeManualCopy(): void {
  Object.assign(manualCopy, { open: false, text: '', title: '' })
}

// copyOrManual 复制文本：浏览器复制失败（HTTP 页面上取出等得太久时必然如此）时打开手动复制框，返回 manual
export async function copyOrManual(text: string, title = ''): Promise<'copied' | 'manual'> {
  if (await copyText(text)) return 'copied'
  openManualCopy(text, title)
  return 'manual'
}

// downloadText 把文本下载为 txt（文件名为 prefix 加本地时间到秒），1 秒后释放
export function downloadText(text: string, prefix: string): void {
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain;charset=utf-8' }))
  const now = new Date()
  const pad = (value: number) => String(value).padStart(2, '0')
  const stamp = `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}`
  const link = document.createElement('a')
  link.href = url
  link.download = `${prefix}-${stamp}.txt`
  document.body.appendChild(link)
  link.click()
  link.remove()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

// ---------- 小工具 ----------

// jsonBytes 为请求体按 JSON 转义之后的字节数（/api/ 的 8 MiB 上限按这个口径）
export function jsonBytes(value: unknown): number {
  return new TextEncoder().encode(JSON.stringify(value)).length
}

// formatBytes 以 KB/MB 显示字节数
export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / 1024 / 1024).toFixed(bytes >= 10 * 1024 * 1024 ? 0 : 1)} MB`
}

// formatShortTime 以本地时间显示“月-日 时:分”
export function formatShortTime(value: string | undefined): string {
  if (value === undefined || value === '') return ''
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  const pad = (part: number) => String(part).padStart(2, '0')
  return `${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`
}

// lettersOnlyTOTP 判断输入的 2FA 是否是没有数字 2–7 的 Base32（编辑框里的提示，不拦）
export function lettersOnlyTOTP(value: string): boolean {
  const text = value.replace(/\s+/g, '').replace(/=+$/, '')
  if (text.length < 16 || /^otpauth:/i.test(text)) return false
  return /^[A-Za-z]+$/.test(text)
}

// hasControl 判断文本里有没有 Tab 或控制字符（资料的字段都不能有，导入时 Tab 是分隔符）
export function hasControl(value: string, allowNewline = false): boolean {
  for (const char of value) {
    const code = char.codePointAt(0) ?? 0
    if (allowNewline && (code === 10 || code === 13)) continue
    if (code < 32 || code === 127 || code === 0x2028 || code === 0x2029) return true
  }
  return false
}

// ---------- 家庭组筛选（账户页与资料页共用） ----------

// FamilyFilter 为家庭组下拉的取值：grouped 为按家庭组显示（不筛选，按组排列），in 为仅家庭组账户（分组显示），
// primary、member 为仅主邮箱、仅子成员，none 为非家庭组，group:<编号> 为只看这一组（分组显示），
// tier:<权益> 为只看这一类家庭组（“按权益”小块），expiry:attention、expiry:unset 为要处理、付费未填日期的组（“按到期”小块；
// 分组显示，组按到期日排列）。后两类见 familyTier.ts 的 FamilyCategory
export type FamilyFilter =
  'all' | 'grouped' | 'in' | 'primary' | 'member' | 'none' | `group:${string}` | FamilyCategory

// familyFilterGroup 返回“按组选择”选中的组编号，其他取值为空字符串
export function familyFilterGroup(filter: FamilyFilter): string {
  return filter.startsWith('group:') ? filter.slice('group:'.length) : ''
}

// familyFilterMatches 判断一个邮箱的家庭组身份是否符合筛选（all、grouped 不筛选）。statuses 为各组的分类与到期状态（useFamilyStatus），
// 只有按权益、按到期筛选（tier:*、expiry:*）时用到：在 familyTier.ts 的 categoryMatches 里判断；不传时这类筛选一个都不匹配，
// 其他取值的行为不变
export function familyFilterMatches(
  filter: FamilyFilter,
  membership: FamilyMembership | undefined,
  statuses?: ReadonlyMap<string, FamilyStatus>,
): boolean {
  // 必须在 switch 之前：default 分支把不认识的取值都当组编号
  if (isFamilyCategory(filter))
    return membership !== undefined && categoryMatches(filter, statuses?.get(membership.group.id))
  switch (filter) {
    case 'all':
    case 'grouped':
      return true
    case 'in':
      return membership !== undefined
    case 'primary':
      return membership?.role === 'primary'
    case 'member':
      return membership?.role === 'member'
    case 'none':
      return membership === undefined
    default:
      return membership?.group.id === familyFilterGroup(filter)
  }
}

// matchFamilyIds 返回按搜索词整组匹配的家庭组：搜索词是组名的子串，或与主邮箱完全相同（规范化后）。
// 不用主邮箱子串：否则搜 example.com 之类会把所有家庭组整组带出来。term 为已去首尾空白、转小写的搜索词
export function matchFamilyIds(term: string): Set<string> {
  const ids = new Set<string>()
  if (term === '') return ids
  for (const group of vaultData.value?.families ?? []) {
    if (group.primary === term || (group.name ?? '').toLowerCase().includes(term)) ids.add(group.id)
  }
  return ids
}

// groupTitle 为家庭组的显示名：有名称时“名称 · 主邮箱”，没有时只写主邮箱
export function groupTitle(group: Pick<FamilyGroup, 'name' | 'primary'>): string {
  return group.name ? `${group.name} · ${group.primary}` : group.primary
}

// ---------- 家庭组权益分类与到期（判断都在 familyTier.ts，这里只转调与出显示文字） ----------

// useFamilyStatus 为每个家庭组的权益分类与到期状态（组编号 → 状态），App、账户页、资料页共用同一份算法。byEmail 为账户索引
// （useAccountIndex 的 byEmail），ready 为账户列表已知（载入中、或载入失败且一个账户都没有时为假）。
// 账户列表不知道、家庭组还没拉到或家庭组文件出错时为空：不显示分类与到期提醒，免得闪一下“未知”（判断在 familyTier.ts 的
// familyStatuses）。没有家庭组时不碰账户索引（App 一直挂着，不为空数据建索引）。今天取 familyToday，过了零点跟着重算
export function useFamilyStatus(
  byEmail: () => ReadonlyMap<string, readonly Account[]>,
  ready: () => boolean,
) {
  return computed<ReadonlyMap<string, FamilyStatus>>(() => {
    const data = vaultData.value
    if (data === null || data.families.length === 0) return new Map()
    return familyStatuses(
      data.families,
      byEmail(),
      ready(),
      data.errors.some((entry) => entry.file === 'families'),
      familyToday.value,
    )
  })
}

// familyTierName 为权益档的显示名：Ultra、Pro、Plus、Free 原样，unknown 为“未知”
export function familyTierName(tier: Tier): string {
  const { t } = useI18n()
  return tier === 'unknown' ? t('family.tierUnknown') : tier
}

// familyTierClass 为家庭组权益标签的样式：Ultra、Pro 沿用号池标记的配色，Plus、Free、未知另有样式（style.css）
export function familyTierClass(tier: Tier): string {
  switch (tier) {
    case 'Ultra':
      return 'tag-ultra'
    case 'Pro':
      return 'tag-pro'
    case 'Plus':
      return 'tag-plus'
    case 'Free':
      return 'tag-free'
    default:
      return 'tag-tier-unknown'
  }
}

const TIER_NOTE_KEYS: Record<TierNote, TranslationKey> = {
  stale: 'family.tierStale',
}

// familyTierNotes 为权益标签旁的灰色小字（选哪几条在 familyTier.ts 的 tierNotes）：主邮箱只有旧值时“权益可能过时”
export function familyTierNotes(info: GroupTier): string[] {
  const { t } = useI18n()
  return tierNotes(info).map((note) => t(TIER_NOTE_KEYS[note]))
}

// familyTierHelp 为权益标签的悬停说明：依据（只按主邮箱）、未知或可能过时的原因、疑似刚掉档，以及已读到权益、与整组不同的邮箱
// （逐个列出邮箱和档）
export function familyTierHelp(info: GroupTier): string {
  const { t, tf } = useI18n()
  const tier = familyTierName(info.tier)
  const parts: string[] = []
  if (info.tier === 'unknown')
    parts.push(
      t(
        info.primary === 'missing'
          ? 'family.tierHelpPrimaryMissing'
          : 'family.tierHelpPrimaryUnread',
      ),
    )
  else if (!info.fresh) parts.push(tf('family.tierHelpStale', { tier }))
  else parts.push(tf('family.tierHelpPrimary', { tier }))
  if (info.primary === 'stale') parts.push(t('family.tierHelpPrimaryStale'))
  if (info.suspectDrop !== null)
    parts.push(tf('family.suspectDropHelp', { tier, members: familyTierName(info.suspectDrop) }))
  if (info.differ.length > 0) {
    const list = info.differ
      .map(
        (entry) =>
          `${entry.email} ${familyTierName(entry.tier)}${entry.fresh ? '' : t('family.tierHelpStaleMark')}`,
      )
      .join(t('common.listSep'))
    parts.push(tf('family.tierHelpDiffer', { list }))
  }
  if (info.unknown > 0) parts.push(tf('family.tierHelpNotRead', { count: info.unknown }))
  return parts.join(' ')
}

// familyTierLine 为“主/子”徽标悬停说明里追加的一句：家庭组权益与依据（不加徽标外观，账户行本来就有权益列），有到期日时再接
// “到期 2027-01-15，剩 28 天”
export function familyTierLine(status: FamilyStatus, expiresOn?: string): string {
  const { t, tf } = useI18n()
  const info = status.info
  let line: string
  if (info.tier === 'unknown') line = t('family.tooltipTierUnknown')
  else {
    const notes = [
      t('family.basisPrimary'),
      ...familyTierNotes(info),
      ...(info.suspectDrop !== null ? [t('family.suspectDrop')] : []),
    ]
    line = tf('family.tooltipTier', { tier: info.tier, notes: notes.join(' · ') })
  }
  if (status.alert.days === null || expiresOn === undefined || expiresOn === '') return line
  return (
    line + tf('family.tooltipExpiry', { date: expiresOn, days: familyDaysText(status.alert.days) })
  )
}

// ---------- 家庭组到期的显示文字（状态在 familyTier.ts 的 groupAlert） ----------

// familyShortDay 为到期日的短写法（familyTier.ts 的 shortDay，按 familyToday 算）
export function familyShortDay(value: string): string {
  return shortDay(value, familyToday.value)
}

// familyDaysText 为“剩 N 天 / 今天到期 / 已过 N 天”
export function familyDaysText(days: number): string {
  const { t, tf } = useI18n()
  if (days === 0) return t('family.expiryToday')
  return days > 0
    ? tf('family.expiryDaysLeft', { count: days })
    : tf('family.expiryDaysAgo', { count: -days })
}

// FamilyExpiryView 为到期徽标的样子：text 为徽标上的字，help 为悬停说明，tone 为颜色（red 已掉档、yellow 要核对、gray 正常、faint 未填）
export interface FamilyExpiryView {
  text: string
  help: string
  tone: 'red' | 'yellow' | 'gray' | 'faint'
}

// EXPIRY_HELP_NOTE_KEYS 为“正常”“快到期”悬停说明后面另起的一句（选哪一句在 familyTier.ts 的 expiryHelpNote）：每句自带句号，
// 与前一句用空格连接（与 familyTierHelp 一样），不用分句的“；”
const EXPIRY_HELP_NOTE_KEYS: Record<ExpiryHelpNote, TranslationKey> = {
  stale: 'family.expiryHelpStale',
  missing: 'family.expiryHelpPrimaryMissing',
  unknown: 'family.expiryHelpPrimaryUnread',
}

// familyExpiryView 为一组的到期徽标（设计 4.2 的状态表；按哪种状态显示见 familyTier.ts 的 expiryBadgeKind）；不需要徽标时为 null
// （没填日期的非付费组、疑似刚掉档而没填日期的非付费组：疑似刚掉档由权益标签旁的黄字显示）。疑似刚掉档的付费组没填日期时
// 显示淡灰的“未填到期日”
export function familyExpiryView(
  status: FamilyStatus,
  expiresOn: string | undefined,
): FamilyExpiryView | null {
  const { t, tf } = useI18n()
  const { alert, info } = status
  const tier = familyTierName(info.tier)
  const date = expiresOn ?? ''
  const short = familyShortDay(date)
  const days = alert.days ?? 0
  const dated = () => tf('family.expiryBadge', { date: short, days: familyDaysText(days) })
  const note = expiryHelpNote(info)
  const withNote = (help: string) =>
    note === null ? help : [help, t(EXPIRY_HELP_NOTE_KEYS[note])].join(' ')
  switch (expiryBadgeKind(status)) {
    case 'unset_paid':
      return { text: t('family.expiryUnset'), help: t('family.expiryUnsetHelp'), tone: 'faint' }
    case 'ok':
      return { text: dated(), help: withNote(tf('family.expiryHelpOk', { date })), tone: 'gray' }
    case 'soon':
      return {
        text: dated(),
        help: withNote(tf('family.expiryHelpSoon', { date })),
        tone: 'yellow',
      }
    case 'suspect_drop':
      return { text: dated(), help: tf('family.expiryHelpOk', { date }), tone: 'gray' }
    case 'expired_paid':
      return {
        text: tf('family.expiryExpiredPaid', { date: short, tier }),
        help: tf('family.expiryHelpExpiredPaid', { date, tier }),
        tone: 'yellow',
      }
    case 'expired_unsure':
      return {
        text: tf('family.expiryExpiredUnsure', { date: short }),
        help: tf('family.expiryHelpExpiredUnsure', { date }),
        tone: 'yellow',
      }
    case 'expired_dropped':
      return {
        text: tf('family.expiryExpiredDropped', { date: short }),
        help: tf('family.expiryHelpExpiredDropped', { date }),
        tone: 'red',
      }
    case 'dropped_early':
      return {
        text: tf('family.expiryDroppedEarly', { date: short }),
        help: tf('family.expiryHelpDroppedEarly', { date }),
        tone: 'red',
      }
    default:
      return null
  }
}

// ---------- 编辑框、提示 ----------

// profileEditor 为资料编辑框（App 里挂一次，资料页与账户页都经 openProfileEditor 打开）：add 为新增（邮箱可改，账户页从没有资料的
// 账户打开时预填账户邮箱），edit 为编辑已有资料（邮箱不可改）
export const profileEditor = reactive({ open: false, email: '', mode: 'add' as 'add' | 'edit' })

export function openProfileEditor(email: string, mode: 'add' | 'edit'): void {
  Object.assign(profileEditor, { open: true, email, mode })
}

export function closeProfileEditor(): void {
  Object.assign(profileEditor, { open: false, email: '' })
}

type NoticeHandler = (message: string, tone: 'success' | 'error') => void
let noticeHandler: NoticeHandler | null = null

// setVaultNoticeHandler 由 App 登记提示的显示函数；vaultNotice 在资料页、账户页、复制菜单、编辑框里显示一次操作结果。
// 提示里只写个数、字段名与邮箱，从不写密码、2FA、验证码、备注
export function setVaultNoticeHandler(handler: NoticeHandler | null): void {
  noticeHandler = handler
}

export function vaultNotice(message: string, tone: 'success' | 'error' = 'success'): void {
  noticeHandler?.(message, tone)
}

// formatCode 把 6 位验证码显示成“287 082”
export function formatCode(code: string): string {
  return code.length === 6 ? `${code.slice(0, 3)} ${code.slice(3)}` : code
}

// SECRET_INPUT_ATTRS 为输入密码、2FA、备注与导入文本的框共用的属性：关拼写检查（增强拼写检查会把文字发给服务商）、自动填充与
// 自动更正，并让 1Password、LastPass、Bitwarden 等扩展忽略它们（不抓取第三方密码）。配合不用 <form> 与 type=password
export const SECRET_INPUT_ATTRS = {
  autocomplete: 'off',
  spellcheck: 'false',
  autocapitalize: 'off',
  autocorrect: 'off',
  translate: 'no',
  'data-1p-ignore': '',
  'data-lpignore': 'true',
  'data-bwignore': '',
  'data-form-type': 'other',
  'data-gramm': 'false',
} as const

// passwordNeedsTab 判断密码会让整行改用 Tab 分隔：含 4 个单位以上的破折号串，或首尾是破折号类字符（与导入的分隔规则一致）
export function passwordNeedsTab(value: string): boolean {
  if (value === '') return false
  if (/^[-‐‑‒–−﹣－—―﹘]|[-‐‑‒–−﹣－—―﹘]$/.test(value)) return true
  let units = 0
  for (const char of value) {
    if ('—―﹘'.includes(char)) units += 2
    else if ('-‐‑‒–−﹣－'.includes(char)) units += 1
    else units = 0
    if (units >= 4) return true
  }
  return false
}
