<script setup>
// 页面导航、状态与任务都以 Go 接口返回的数据为准。
import { computed, onMounted, onUnmounted, ref, watch, nextTick } from 'vue'
import {
  AlertCircle, Archive, ArrowDownToLine, ArrowRight, ChevronLeft, ChevronRight,
  CircleCheck, Clock3, Copy, Database, FolderClosed, HardDrive, LayoutDashboard,
  Layers, LogOut, Monitor, Pencil, Plug, Plus, RefreshCw, Search, Server, X,
} from '@lucide/vue'
import { request } from './api.js'
import { bytes, number, policyBadge, replicaBadge, time } from './format.js'

defineProps({ account: String, version: String })
const emit = defineEmits(['signed-out'])
const navigation = [
  { id: 'overview', label: '运行总览', icon: LayoutDashboard },
  { id: 'servers', label: '服务器', icon: Server },
  { id: 'databases', label: '数据库', icon: Database },
  { id: 'files', label: '文件归档', icon: FolderClosed },
]
function currentView() {
  const value = window.location.hash.slice(1)
  return navigation.some((entry) => entry.id === value) ? value : 'overview'
}
const view = ref(currentView())
const title = computed(() => navigation.find((entry) => entry.id === view.value))
const overview = ref({ disk: {}, servers: [], policies: [] })
const sources = computed(() => overview.value.servers ?? [])
const servers = computed(() => sources.value.filter((source) => source.platform !== 'mysql'))
const databaseSources = computed(() => sources.value.filter((source) => source.mysql_host))
const selectedServer = computed(() => servers.value.find((server) => server.id === form.value.server_id))
const policies = computed(() => overview.value.policies ?? [])
const loaded = ref(false)
const loading = ref(false)
const overviewError = ref('')
const lastFetched = ref(null)
const toast = ref(null)
let toastTimer = 0
let polling = 0

const healthyCount = computed(() => databaseSources.value.filter((server) => server.lag_state === 'ok' && server.active_databases?.length).length)
const trackedCount = computed(() => databaseSources.value.filter((server) => server.active_databases?.length || server.databases?.length).length)
const activeCount = computed(() => databaseSources.value.reduce((count, server) => count + (server.active_databases?.length || 0), 0))
const scheduledPolicies = computed(() => [...policies.value].sort((first, second) =>
  Number(second.state === 'running') - Number(first.state === 'running') || Date.parse(first.next_run_at) - Date.parse(second.next_run_at)))
const fileCount = computed(() => policies.value.reduce((total, policy) => total + Number(policy.archived_count ?? 0), 0))
const disk = computed(() => overview.value.disk ?? {})
const usedPercentage = computed(() => {
  const { free_bytes: free, total_bytes: total } = disk.value
  if (!(total > 0) || free === null || free === undefined) return null
  return Math.min(100, Math.max(0, Math.round((1 - free / total) * 100)))
})
const issues = computed(() => {
  const dbIssues = databaseSources.value
    .filter((server) => server.last_error || server.lag_state === 'degraded')
    .map((server) => ({ name: server.name, message: server.last_error || '复制延迟超过目标或复制线程中断', view: 'databases' }))
  const fileIssues = policies.value
    .filter((policy) => policy.last_error && policy.state !== 'paused')
    .map((policy) => ({ name: policy.name, message: policy.last_error, view: 'files' }))
  return [...dbIssues, ...fileIssues]
})

// 搜索结果按页拉取，较早返回的请求不会覆盖新搜索。
const query = ref('')
const policyFilter = ref('')
const page = ref(1)
const fileResults = ref({ items: [], page: 1, has_more: false })
const filesLoading = ref(false)
const filesError = ref('')
let searchVersion = 0
async function searchFiles(nextPage = 1) {
  const version = ++searchVersion
  const params = new URLSearchParams({ q: query.value.trim(), page: String(nextPage) })
  if (policyFilter.value !== '') params.set('policy_id', String(policyFilter.value))
  filesLoading.value = true
  filesError.value = ''
  try {
    const result = await request(`/files?${params}`)
    if (version === searchVersion) {
      fileResults.value = result
      page.value = nextPage
    }
  } catch (error) {
    if (version === searchVersion) filesError.value = error.message
  } finally {
    if (version === searchVersion) filesLoading.value = false
  }
}
function findPolicyFiles(policy) {
  policyFilter.value = policy.id
  query.value = ''
  if (view.value === 'files') {
    searchFiles()
    document.getElementById('file-search-heading')?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  } else {
    window.location.hash = 'files'
  }
}

async function refresh() {
  if (loading.value) return
  loading.value = true
  try {
    overview.value = await request('/status')
    overviewError.value = ''
    loaded.value = true
    lastFetched.value = new Date().toISOString()
  } catch (error) {
    overviewError.value = error.message
  } finally {
    loading.value = false
  }
}
function onHashChange() {
  view.value = currentView()
}
watch(view, (nextView) => {
  toast.value = null
  document.title = `${title.value.label} · ulam_backup`
  if (nextView === 'files') searchFiles()
})
onMounted(() => {
  document.title = `${title.value.label} · ulam_backup`
  refresh()
  if (view.value === 'files') searchFiles()
  window.addEventListener('hashchange', onHashChange)
  polling = window.setInterval(refresh, 10000)
})
onUnmounted(() => {
  window.removeEventListener('hashchange', onHashChange)
  window.clearInterval(polling)
  window.clearTimeout(toastTimer)
})

// 所有编辑通过原生对话框完成，密码和私钥只用于提交。
const dialog = ref(null)
const modal = ref(null)
const form = ref({})
const dialogError = ref('')
const busy = ref(false)
const withMySQL = ref(false)
const signingOut = ref(false)
const catalogLoading = ref(false)
const catalog = ref([])
const actionKey = ref('')
const modalTitle = computed(() => {
  switch (modal.value?.type) {
    case 'mysql':
      return modal.value.item ? '编辑 MySQL 连接' : '添加 MySQL 直连'
    case 'server':
      return modal.value.item ? '编辑服务器' : '添加服务器'
    case 'policy':
      return modal.value.item ? '编辑目录策略' : '添加目录策略'
    case 'database':
      return '选择备份数据库'
    case 'run':
      return '立即初始化数据库'
    default:
      return ''
  }
})
async function showModal(type, item = null) {
  modal.value = { type, item }
  dialogError.value = ''
  if (type === 'server' || type === 'mysql') {
    withMySQL.value = type === 'mysql' || (item ? !!item.mysql_host : false)
    form.value = {
      name: item?.name ?? '',
      platform: type === 'mysql' ? 'mysql' : (item?.platform || 'linux'),
      ssh_host: item?.ssh_host ?? '',
      ssh_port: item?.ssh_port ?? 22,
      ssh_user: item?.ssh_user ?? '',
      ssh_fingerprint: item?.ssh_fingerprint ?? '',
      ssh_key: '',
      ssh_password: '',
      mysql_host: item?.mysql_host || (type === 'mysql' ? '' : '127.0.0.1'),
      mysql_port: item?.mysql_port || 3306,
      mysql_user: item?.mysql_user ?? '',
      mysql_password: '',
    }
  }
  if (type === 'policy') {
    form.value = {
      server_id: item?.server_id ?? servers.value[0]?.id ?? '',
      name: item?.name ?? '',
      remote_root: item?.remote_root ?? '',
      mode: item?.mode ?? 'night',
      speed_kib: item?.speed_kib || 1024,
      interval_minutes: item?.interval_minutes || 15,
    }
  }
  if (type === 'database') {
    catalog.value = []
    form.value = { databases: [...(item.databases ?? [])], start: 'midnight' }
  }
  await nextTick()
  if (!dialog.value?.open) dialog.value?.showModal()
  if (type === 'database') await loadDatabases(item)
}
function closeModal() {
  if (!busy.value && !catalogLoading.value) dialog.value?.close()
}
function dialogClosed() {
  if (dialog.value?.open) return
  modal.value = null
  form.value = {}
  catalog.value = []
  dialogError.value = ''
}
function notify(message, isError = false) {
  window.clearTimeout(toastTimer)
  toast.value = { message, isError }
  toastTimer = window.setTimeout(() => { toast.value = null }, isError ? 8000 : 4000)
}
async function loadDatabases(server) {
  catalogLoading.value = true
  dialogError.value = ''
  try {
    const result = await request(`/servers/${server.id}/test`, 'POST', {})
    catalog.value = [...new Set([...(result.databases ?? []), ...form.value.databases])].sort((a, b) => a.localeCompare(b))
  } catch (error) {
    dialogError.value = error.message
  } finally {
    catalogLoading.value = false
  }
}
async function submitModal() {
  const { type, item } = modal.value
  busy.value = true
  dialogError.value = ''
  try {
    if (type === 'server' || type === 'mysql') {
      const values = { ...form.value }
      if (type === 'server' && !item && !values.ssh_key.trim() && !values.ssh_password) throw new Error('请输入 SSH 私钥或密码')
      if (!withMySQL.value) {
        Object.assign(values, { mysql_host: '', mysql_port: 0, mysql_user: '', mysql_password: '' })
      }
      const result = await request(item ? `/servers/${item.id}` : '/servers', item ? 'PUT' : 'POST', values)
      if (type === 'mysql' && !item) {
        await refresh()
        const connection = { id: result.id, name: values.name, databases: [] }
        await showModal('database', connection)
        return
      }
      notify(type === 'mysql' ? 'MySQL 连接已保存' : (item ? '服务器配置已保存' : '服务器已添加'))
    }
    if (type === 'policy') {
      const values = { ...form.value }
      await request(item ? `/policies/${item.id}` : '/policies', item ? 'PUT' : 'POST', values)
      notify(item ? '目录策略已保存' : '目录策略已添加')
    }
    if (type === 'database') {
      if (!form.value.databases.length) throw new Error('请至少选择一个数据库')
      await request(`/servers/${item.id}/databases`, 'PUT', form.value)
      notify(form.value.start === 'now' ? '已加入初始化队列' : '已保存首轮备份计划')
    }
    if (type === 'run') {
      await request(`/servers/${item.id}/run`, 'POST', {})
      notify('已加入初始化队列')
    }
    dialog.value?.close()
    await refresh()
  } catch (error) {
    dialogError.value = error.message
  } finally {
    busy.value = false
  }
}
async function runAction(key, path, onSuccess) {
  if (actionKey.value) return
  actionKey.value = key
  try {
    const result = await request(path, 'POST', {})
    notify(onSuccess(result))
    await refresh()
  } catch (error) {
    notify(error.message, true)
  } finally {
    actionKey.value = ''
  }
}
function testServer(server) {
  const transport = server.platform === 'mysql' ? 'MySQL' : 'SSH 和 MySQL'
  return runAction(`test-${server.id}`, `/servers/${server.id}/test`, (result) =>
    server.mysql_host ? `${transport} 连接正常 · 发现 ${number.format(result.databases?.length ?? 0)} 个可选数据库` : 'SSH 和 SFTP 连接正常')
}
async function logout() {
  signingOut.value = true
  try {
    await request('/logout', 'POST', {})
    emit('signed-out')
  } catch (failure) {
    notify(failure.message, true)
  } finally {
    signingOut.value = false
  }
}
function runFilePolicy(policy) {
  return runAction(`policy-${policy.id}`, `/policies/${policy.id}/run`, () =>
    policy.mode === 'night' ? '已提交夜间拉取计划' : '已加入文件拉取队列')
}
async function copy(value) {
  try {
    await navigator.clipboard.writeText(value)
    notify('已复制')
  } catch {
    notify('浏览器无法访问剪贴板，请选中文本后手动复制', true)
  }
}
function serverName(id) {
  return servers.value.find((server) => server.id === id)?.name ?? `服务器 ${id}`
}
function readerAddress(server) {
  const host = server.reader_host.includes(':') ? `[${server.reader_host}]` : server.reader_host
  return `${host}:${server.reader_port}`
}
function pathLabel(policy) {
  if (/^\/[A-Za-z]:\//.test(policy.remote_root)) return policy.remote_root.slice(1).replaceAll('/', '\\')
  return policy.remote_root
}
</script>

<template>
  <!-- 左侧导航和顶部操作栏。 -->
  <div class="shell">
    <aside class="sidebar">
      <a class="brand" href="#overview">
        <span class="brand-icon"><Layers :size="22" :stroke-width="2.2" /></span>
        <span>ulam_backup</span>
      </a>
      <nav aria-label="主要导航">
        <a v-for="entry in navigation" :key="entry.id" :href="`#${entry.id}`" :aria-current="view === entry.id ? 'page' : undefined">
          <component :is="entry.icon" :size="19" :stroke-width="1.85" />
          <span>{{ entry.label }}</span>
        </a>
      </nav>
      <div class="sidebar-footer">
        <span class="avatar">{{ account.slice(0, 1).toUpperCase() }}</span>
        <div><strong>{{ account }}</strong><small>管理员</small></div>
        <button class="icon-button" type="button" aria-label="退出登录" title="退出登录" :disabled="signingOut" @click="logout"><LogOut :size="17" /></button>
      </div>
    </aside>

    <main class="main">
      <header class="toolbar">
        <div class="breadcrumb">备份中心 <span class="build-version">v{{ version }}</span></div>
        <div class="toolbar-actions">
          <span v-if="lastFetched" class="status-note"><Clock3 :size="14" /> 北京时间 {{ time(lastFetched).slice(-8) }}</span>
          <button class="icon-button" title="刷新状态" aria-label="刷新状态" type="button" :disabled="loading" @click="refresh(); if (view === 'files') searchFiles(page)">
            <RefreshCw :size="16" :class="{ spinning: loading }" />
          </button>
          <button class="icon-button mobile-logout" type="button" aria-label="退出登录" title="退出登录" :disabled="signingOut" @click="logout"><LogOut :size="17" /></button>
        </div>
      </header>
      <div class="content">
        <div class="page-heading">
          <h1>{{ title.label }}</h1>
          <div v-if="view === 'overview'" class="page-actions">
            <button class="button secondary" type="button" @click="showModal('server')"><Plus :size="16" />添加服务器</button>
            <button class="button primary" type="button" @click="showModal('mysql')"><Database :size="16" />直连 MySQL</button>
          </div>
          <button v-if="view === 'servers'" class="button primary" type="button" @click="showModal('server')"><Plus :size="17" /> 添加服务器</button>
          <button v-if="view === 'databases'" class="button primary" type="button" @click="showModal('mysql')"><Plus :size="17" /> 添加 MySQL 直连</button>
          <button v-if="view === 'files'" class="button primary" type="button" :disabled="!servers.length" @click="showModal('policy')"><Plus :size="17" /> 添加目录策略</button>
        </div>

        <div v-if="overviewError" class="notice danger-surface" role="alert"><AlertCircle :size="18" /> {{ overviewError }}</div>
        <div v-if="!loaded && !overviewError" class="empty loading-state" role="status"><RefreshCw :size="20" class="spinning" /> 正在读取备份状态</div>

        <!-- 总览聚合运行数字、异常和数据库当前状态。 -->
        <template v-if="loaded && view === 'overview'">
          <div class="metrics">
            <article class="metric">
              <div class="metric-label"><Server :size="18" /><span>文件服务器</span></div>
              <strong>{{ number.format(servers.length) }}</strong>
              <a href="#servers">管理服务器 <ChevronRight :size="13" /></a>
            </article>
            <article class="metric">
              <div class="metric-label"><Database :size="18" /><span>正常复制的实例</span></div>
              <strong>{{ healthyCount }} <span class="unit">/ {{ trackedCount }} 台</span></strong>
              <a href="#databases">{{ activeCount }} 个库可查询 <ChevronRight :size="13" /></a>
            </article>
            <article class="metric">
              <div class="metric-label"><Archive :size="18" /><span>已归档文件</span></div>
              <strong>{{ number.format(fileCount) }}</strong>
              <a href="#files">查找文件 <ChevronRight :size="13" /></a>
            </article>
            <article class="metric storage">
              <div class="metric-label"><HardDrive :size="18" /><span>归档盘可用空间</span></div>
              <strong>{{ bytes(disk.free_bytes) }}</strong>
              <span class="metric-detail">共 {{ bytes(disk.total_bytes) }}<template v-if="usedPercentage !== null"> · 已用 {{ usedPercentage }}%</template></span>
              <div v-if="usedPercentage !== null" class="disk-gauge" :style="{ '--used': `${usedPercentage}%` }" role="progressbar" aria-label="归档盘已用比例" :aria-valuenow="usedPercentage" :aria-valuemin="0" :aria-valuemax="100"><span><HardDrive :size="19" /></span></div>
            </article>
          </div>

          <section v-if="issues.length" class="panel">
            <div class="panel-heading"><h2><AlertCircle :size="19" /> 待处理异常</h2></div>
            <ul class="issue-list">
              <li v-for="(issue, index) in issues" :key="index">
                <strong>{{ issue.name }}</strong><span>{{ issue.message }}</span><a :href="`#${issue.view}`">查看 <ChevronRight :size="14" /></a>
              </li>
            </ul>
          </section>
          <section class="panel">
            <div class="panel-heading"><h2>数据库复制 <span class="count">{{ databaseSources.length }}</span></h2><a class="text-action" href="#databases">管理数据库 <ArrowRight :size="15" /></a></div>
            <div v-if="databaseSources.length" class="table-scroll">
              <table class="overview-table">
                <thead><tr><th>连接名称</th><th>同步状态</th><th>执行延迟</th><th>可查询库</th><th>上次检测</th></tr></thead>
                <tbody>
                  <tr v-for="server in databaseSources" :key="server.id">
                    <td><a class="source-name" href="#databases"><Database :size="16" />{{ server.name }}</a></td><td><span class="badge" :class="replicaBadge(server)[1]">{{ replicaBadge(server)[0] }}</span></td>
                    <td class="numeric">{{ server.lag_seconds == null ? '—' : `${server.lag_seconds} 秒` }}</td>
                    <td>{{ server.active_databases?.length ?? 0 }}</td>
                    <td class="numeric muted">{{ time(server.last_checked_at) }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
            <div v-else class="empty"><Database :size="24" /><strong>还没有 MySQL 连接</strong><button class="button secondary small" type="button" @click="showModal('mysql')"><Plus :size="16" /> 添加 MySQL 直连</button></div>
          </section>
          <section class="panel">
            <div class="panel-heading"><h2>文件拉取计划 <span class="count">{{ policies.length }}</span></h2><a class="text-action" href="#files">文件归档 <ArrowRight :size="15" /></a></div>
            <div v-if="policies.length" class="table-scroll">
              <table class="overview-table">
                <thead><tr><th>目录</th><th>任务状态</th><th>已归档</th><th>来源服务器</th><th>下次拉取</th></tr></thead>
                <tbody><tr v-for="policy in scheduledPolicies" :key="policy.id">
                  <td><button class="source-name" type="button" @click="findPolicyFiles(policy)"><FolderClosed :size="16" />{{ policy.name }}</button></td>
                  <td><span class="badge" :class="policyBadge(policy)[1]">{{ policyBadge(policy)[0] }}</span></td>
                  <td class="numeric">{{ number.format(policy.archived_count) }}</td>
                  <td>{{ serverName(policy.server_id) }}</td>
                  <td class="numeric muted">{{ policy.state === 'running' ? '正在拉取' : time(policy.next_run_at) }}</td>
                </tr></tbody>
              </table>
            </div>
            <div v-else class="empty"><FolderClosed :size="24" /><strong>还没有文件拉取计划</strong>
              <button class="button secondary small" type="button" @click="showModal(servers.length ? 'policy' : 'server')"><Plus :size="16" />{{ servers.length ? '添加目录策略' : '添加文件服务器' }}</button>
            </div>
          </section>
        </template>

        <!-- 服务器页面仅展示连接元数据，凭据不回显。 -->
        <section v-if="loaded && view === 'servers'" class="panel">
          <div class="panel-heading"><h2>服务器列表 <span class="count">{{ servers.length }}</span></h2></div>
          <div v-if="servers.length" class="table-scroll">
            <table>
              <thead><tr><th>名称</th><th>SSH</th><th>MySQL</th><th class="align-right">操作</th></tr></thead>
              <tbody>
                <tr v-for="server in servers" :key="server.id">
                  <td><div class="source-name"><component :is="server.platform === 'windows' ? Monitor : Server" :size="16" />{{ server.name }}</div><div class="subline">{{ server.platform === 'windows' ? 'Windows' : 'Linux' }}</div></td>
                  <td><code>{{ server.ssh_user }}@{{ server.ssh_host }}:{{ server.ssh_port }}</code></td>
                  <td><code v-if="server.mysql_host">{{ server.mysql_user }}@{{ server.mysql_host }}:{{ server.mysql_port }}</code><span v-else class="muted">仅文件</span></td>
                  <td><div class="row-actions">
                    <button class="button ghost small" type="button" :disabled="!!actionKey" @click="testServer(server)">
                      <Plug :size="15" /> {{ actionKey === `test-${server.id}` ? '检测中' : '测试连接' }}
                    </button>
                    <button class="button secondary small" type="button" @click="showModal('server', server)"><Pencil :size="13" />编辑</button>
                  </div></td>
                </tr>
              </tbody>
            </table>
          </div>
          <div v-else class="empty"><Server :size="25" /><strong>暂无 Linux 或 Windows 服务器</strong></div>
        </section>

        <!-- 每个源实例显示实际复制范围和只读地址。 -->
        <template v-if="loaded && view === 'databases'">
          <section v-if="!databaseSources.length" class="panel">
            <div class="empty"><Database :size="27" /><strong>暂无 MySQL 连接</strong><a class="text-action" href="#servers">通过 SSH 服务器接入 <ArrowRight :size="14" /></a></div>
          </section>
          <section v-for="server in databaseSources" :key="server.id" class="panel replica-panel">
            <div class="panel-heading replica-heading">
              <h2><Database :size="20" /> {{ server.name }} <span class="badge" :class="replicaBadge(server)[1]">{{ replicaBadge(server)[0] }}</span></h2>
              <div class="row-actions">
                <button class="icon-button" type="button" title="测试连接" aria-label="测试连接" :disabled="!!actionKey" @click="testServer(server)"><component :is="actionKey === `test-${server.id}` ? RefreshCw : Plug" :class="{ spinning: actionKey === `test-${server.id}` }" :size="16" /></button>
                <button class="icon-button" type="button" title="编辑连接" aria-label="编辑连接" @click="showModal(server.platform === 'mysql' ? 'mysql' : 'server', server)"><Pencil :size="15" /></button>
                <button v-if="server.databases?.length && server.state !== 'initializing'" class="button secondary small" type="button" @click="showModal('run', server)"><ArrowDownToLine :size="15" /> 立即初始化</button>
                <button class="button primary small" type="button" :disabled="server.state === 'initializing'" @click="showModal('database', server)"><Plus :size="16" /> 选择数据库</button>
              </div>
            </div>
            <div class="replica-body">
              <dl class="replica-grid">
                <div><dt>执行延迟</dt><dd :class="{ 'danger-text': server.lag_state === 'degraded' }">{{ server.lag_seconds == null ? '—' : `${server.lag_seconds} 秒` }}</dd></div>
                <div><dt>接收线程</dt><dd>{{ server.last_checked_at ? (server.receiver_running ? '运行中' : '已停止') : '—' }}</dd></div>
                <div><dt>执行线程</dt><dd>{{ server.last_checked_at ? (server.applier_running ? '运行中' : '已停止') : '—' }}</dd></div>
                <div><dt>上次检测</dt><dd class="numeric">{{ time(server.last_checked_at) }}</dd></div>
              </dl>
              <div class="replica-detail">
                <div><span class="field-caption">{{ server.platform === 'mysql' ? 'MySQL 直连' : 'SSH 隧道' }}</span><code>{{ server.mysql_host }}:{{ server.mysql_port }}</code></div>
                <div><span class="field-caption">计划备份</span><span v-for="name in server.databases ?? []" :key="name" class="chip">{{ name }}</span><span v-if="!server.databases?.length" class="muted">待选择</span></div>
                <div><span class="field-caption">当前可查询</span><span v-for="name in server.active_databases ?? []" :key="name" class="chip">{{ name }}</span><span v-if="!server.active_databases?.length" class="muted">待初始化</span></div>
                <div v-if="server.scheduled_at && ['queued', 'retry'].includes(server.state)"><span class="field-caption">下次初始化</span><span class="numeric">{{ time(server.scheduled_at) }}</span></div>
                <div v-if="server.reader_host && server.reader_port && server.active_databases?.length">
                  <span class="field-caption">只读连接</span>
                  <code>{{ readerAddress(server) }}</code>
                  <button class="icon-button" type="button" aria-label="复制只读连接地址" @click="copy(readerAddress(server))"><Copy :size="15" /></button>
                  <span v-if="server.reader_user" class="muted">账号 <code>{{ server.reader_user }}</code></span>
                </div>
              </div>
              <p v-if="server.last_error" class="notice danger-surface"><AlertCircle :size="17" />{{ server.last_error }}</p>
            </div>
          </section>
        </template>

        <!-- 文件页面包含拉取规则和本地归档索引。 -->
        <template v-if="loaded && view === 'files'">
          <section class="panel">
            <div class="panel-heading"><h2>目录策略 <span class="count">{{ policies.length }}</span></h2></div>
            <div v-if="policies.length" class="table-scroll">
              <table>
                <thead><tr><th>目录 / 来源</th><th>拉取方式</th><th>下次拉取</th><th>上次扫描</th><th>归档文件</th><th class="align-right">操作</th></tr></thead>
                <tbody>
                  <tr v-for="policy in policies" :key="policy.id">
                    <td><div class="table-name">{{ policy.name }}</div><div class="subline">{{ serverName(policy.server_id) }} · <code>{{ pathLabel(policy) }}</code></div><div v-if="policy.last_error" class="subline breakable" :class="{ 'danger-text': policy.state === 'retry' }">{{ policy.last_error }}</div></td>
                    <td>
                      <div>{{ policy.mode === 'night' ? '夜间不限速' : '全天限速' }}</div>
                      <div class="subline">{{ policy.mode === 'night' ? '00:00–04:00' : `${policy.speed_kib} KiB/s · 每 ${policy.interval_minutes} 分钟` }}</div>
                    </td>
                    <td><span class="badge" :class="policyBadge(policy)[1]">{{ policyBadge(policy)[0] }}</span><div class="subline numeric">{{ time(policy.next_run_at) }}</div></td>
                    <td class="numeric muted">{{ time(policy.last_scan_at) }}</td>
                    <td><button class="button ghost small" type="button" @click="findPolicyFiles(policy)">{{ number.format(policy.archived_count ?? 0) }} <ChevronRight :size="14" /></button></td>
                    <td><div class="row-actions">
                      <button class="button ghost small" type="button" :disabled="policy.state === 'running' || !!actionKey" @click="runFilePolicy(policy)">{{ actionKey === `policy-${policy.id}` ? '提交中' : '触发拉取' }}</button>
                      <button class="button secondary small" type="button" @click="showModal('policy', policy)">编辑</button>
                    </div></td>
                  </tr>
                </tbody>
              </table>
            </div>
            <div v-else class="empty">
              <FolderClosed :size="25" /><strong>暂无目录策略</strong>
              <span v-if="servers.length">添加远程目录，选择全天限速或夜间拉取。</span>
              <a v-else class="button secondary small" href="#servers">前往添加服务器</a>
            </div>
          </section>
          <section class="panel" aria-labelledby="file-search-heading">
            <div class="panel-heading"><h2 id="file-search-heading">文件查找</h2></div>
            <form class="filter-bar" @submit.prevent="searchFiles()">
              <label class="search-input"><Search :size="18" /><input v-model="query" aria-label="文件名或相对路径" placeholder="文件名或相对路径" maxlength="255" type="search" /></label>
              <select v-model="policyFilter" aria-label="按目录筛选"><option value="">全部目录</option><option v-for="policy in policies" :key="policy.id" :value="policy.id">{{ policy.name }} · {{ serverName(policy.server_id) }}</option></select>
              <button class="button primary" type="submit" :disabled="filesLoading">搜索</button>
            </form>
            <div v-if="filesError" class="notice danger-surface" role="alert"><AlertCircle :size="18" />{{ filesError }}</div>
            <div v-else-if="filesLoading && !fileResults.items?.length" class="empty" role="status"><RefreshCw :size="20" class="spinning" /> 正在读取归档索引</div>
            <div v-else-if="fileResults.items?.length" class="table-scroll">
              <table class="archive-table">
                <thead><tr><th>文件 / 本地路径</th><th>来源</th><th>大小</th><th>归档时间</th><th class="align-right">操作</th></tr></thead>
                <tbody>
                  <tr v-for="file in fileResults.items" :key="`${file.policy_id}:${file.relative_path}`">
                    <td><div class="table-name breakable">{{ file.relative_path }}</div><div class="subline breakable"><code>{{ file.local_path }}</code></div></td>
                    <td>{{ file.policy_name }}<div class="subline">{{ file.server_name }}</div></td>
                    <td class="numeric">{{ bytes(file.size) }}</td><td class="numeric muted">{{ time(file.archived_at) }}</td>
                    <td><div class="row-actions">
                      <span v-if="!file.present" class="badge warning">已清理</span>
                      <button v-else class="button secondary small" type="button" @click="copy(file.local_path)"><Copy :size="14" /> 复制路径</button>
                    </div></td>
                  </tr>
                </tbody>
              </table>
            </div>
            <div v-else class="empty"><Search :size="25" /><strong>暂无匹配文件</strong></div>
            <div v-if="page > 1 || fileResults.has_more" class="pagination">
              <button class="button secondary small" type="button" :disabled="page <= 1 || filesLoading" @click="searchFiles(page - 1)"><ChevronLeft :size="15" /> 上一页</button>
              <span>第 {{ page }} 页</span>
              <button class="button secondary small" type="button" :disabled="!fileResults.has_more || filesLoading" @click="searchFiles(page + 1)">下一页 <ChevronRight :size="15" /></button>
            </div>
          </section>
        </template>
      </div>
    </main>

    <!-- 表单支持键盘操作，并保留失败时的输入。 -->
    <dialog ref="dialog" class="editor" aria-labelledby="dialog-title" @close="dialogClosed" @cancel.prevent="closeModal">
      <form v-if="modal" @submit.prevent="submitModal">
        <div class="dialog-heading"><h2 id="dialog-title">{{ modalTitle }}</h2><button class="icon-button" type="button" aria-label="关闭" :disabled="busy || catalogLoading" @click="closeModal"><X :size="21" /></button></div>
        <div class="dialog-body">
          <template v-if="modal.type === 'server' || modal.type === 'mysql'">
            <div v-if="modal.type === 'server'" class="platform-control" role="radiogroup" aria-label="操作系统">
              <label><input v-model="form.platform" type="radio" value="linux" :disabled="!!modal.item" /><Server :size="16" /> Linux</label>
              <label><input v-model="form.platform" type="radio" value="windows" :disabled="!!modal.item" /><Monitor :size="16" /> Windows</label>
            </div>
            <label class="field">名称<input v-model.trim="form.name" required maxlength="100" :placeholder="modal.type === 'mysql' ? '例如 订单主库' : '例如 业务服务器 A'" /></label>
            <fieldset v-if="modal.type === 'server'">
              <legend>SSH 连接</legend>
              <div class="form-grid endpoint">
                <label class="field">主机<input v-model.trim="form.ssh_host" required placeholder="server.example.com" autocapitalize="off" /></label>
                <label class="field">端口<input v-model.number="form.ssh_port" required type="number" min="1" max="65535" /></label>
                <label class="field">账号<input v-model.trim="form.ssh_user" required autocapitalize="off" /></label>
              </div>
              <label class="field">主机指纹<input v-model.trim="form.ssh_fingerprint" required placeholder="SHA256:…" autocapitalize="off" spellcheck="false" /></label>
              <details class="fingerprint-help">
                <summary>查看 {{ form.platform === 'windows' ? 'Windows PowerShell' : 'Linux' }} 指纹命令</summary>
                <code v-if="form.platform === 'windows'">Get-ChildItem "$env:ProgramData\ssh\ssh_host_*_key.pub" | ForEach-Object { ssh-keygen -E sha256 -lf $_.FullName }</code>
                <code v-else>for key in /etc/ssh/ssh_host_*_key.pub; do ssh-keygen -E sha256 -lf "$key"; done</code>
              </details>
              <label class="field">SSH 密码<input v-model="form.ssh_password" type="password" :placeholder="modal.item ? '留空保留原密码' : '登录密码或加密私钥口令'" autocomplete="new-password" /></label>
              <details class="fingerprint-help"><summary>SSH 私钥（可选）</summary>
                <textarea v-model="form.ssh_key" aria-label="SSH 私钥" rows="4" :placeholder="modal.item ? '留空保留原私钥' : '粘贴 OpenSSH 私钥全文'" autocomplete="off" spellcheck="false"></textarea>
              </details>
            </fieldset>
            <label v-if="modal.type === 'server'" class="choice connection-option">
              <input v-model="withMySQL" type="checkbox" :disabled="!!modal.item?.databases?.length" /> 通过 SSH 隧道连接 MySQL
            </label>
            <fieldset v-if="withMySQL">
              <legend>{{ modal.type === 'mysql' ? 'MySQL 直连' : '服务器上的 MySQL' }}</legend>
              <div class="form-grid endpoint">
                <label class="field">主机<input v-model.trim="form.mysql_host" required autocapitalize="off" placeholder="地址或域名" /></label>
                <label class="field">端口<input v-model.number="form.mysql_port" type="number" required min="1" max="65535" /></label>
                <label class="field">账号<input v-model.trim="form.mysql_user" required autocapitalize="off" /></label>
              </div>
              <span v-if="modal.type === 'mysql'" class="hint">Win10 宿主机地址为 <code>host.docker.internal</code></span>
              <label class="field">MySQL 密码<input v-model="form.mysql_password" type="password" :required="!modal.item" :placeholder="modal.item ? '留空保留原密码' : ''" autocomplete="new-password" /></label>
            </fieldset>
          </template>

          <template v-if="modal.type === 'database'">
            <p class="dialog-description">{{ modal.item.name }} · 复制勾选数据库的既有数据，并接收后续变更。</p>
            <p v-if="catalogLoading" class="loading-line" role="status"><RefreshCw :size="17" class="spinning" /> 正在检测连接并读取数据库</p>
            <fieldset v-else-if="catalog.length" class="compact-fieldset">
              <legend>可选数据库</legend>
              <div class="database-list">
                <label v-for="name in catalog" :key="name" class="choice"><input v-model="form.databases" type="checkbox" :value="name" /><code>{{ name }}</code></label>
              </div>
            </fieldset>
            <p v-else-if="!dialogError" class="muted">没有可用的业务数据库。</p>
            <button v-if="dialogError && !catalog.length" class="button secondary small" type="button" @click="loadDatabases(modal.item)"><RefreshCw :size="15" /> 重新读取</button>
            <label class="field">初始化时间
              <select v-model="form.start"><option value="midnight">下一次北京时间 00:00</option><option value="now">立即加入队列</option></select>
              <span v-if="form.start === 'midnight' && overview.first_midnight" class="hint">计划时间 {{ time(overview.first_midnight) }}</span>
            </label>
          </template>

          <template v-if="modal.type === 'run'">
            <p class="dialog-description">立即为 <strong>{{ modal.item.name }}</strong> 重新执行所选数据库的一致性全量初始化。</p>
            <div class="chips"><span v-for="name in modal.item.databases ?? []" :key="name" class="chip">{{ name }}</span></div>
          </template>

          <template v-if="modal.type === 'policy'">
            <div class="form-grid two">
              <label class="field">来源服务器<select v-model="form.server_id" required :disabled="!!modal.item"><option v-for="server in servers" :key="server.id" :value="server.id">{{ server.name }}</option></select></label>
              <label class="field">目录名称<input v-model.trim="form.name" required maxlength="100" placeholder="例如 业务附件" /></label>
            </div>
            <label class="field">远程目录<input v-model.trim="form.remote_root" required :readonly="!!modal.item" :placeholder="selectedServer?.platform === 'windows' ? 'D:\\uploads' : '/var/www/uploads'" autocapitalize="off" spellcheck="false" /></label>
            <label class="field">拉取方式
              <select v-model="form.mode"><option value="night">夜间不限速 · 北京时间 00:00–04:00</option><option value="limited">全天限速</option></select>
            </label>
            <div v-if="form.mode === 'limited'" class="form-grid two">
              <label class="field">速度上限（KiB/s）<input v-model.number="form.speed_kib" required type="number" min="1" max="1048576" /></label>
              <label class="field">扫描间隔（分钟）<input v-model.number="form.interval_minutes" required type="number" min="1" max="1440" /></label>
            </div>
            <p v-if="!modal.item && overview.first_midnight" class="hint">首次计划执行于 {{ time(overview.first_midnight) }}</p>
            <label v-if="modal.item?.local_path" class="field">本地归档目录<input :value="modal.item.local_path" readonly /></label>
          </template>
          <p v-if="dialogError" class="notice danger-surface" role="alert"><AlertCircle :size="17" />{{ dialogError }}</p>
        </div>
        <div class="dialog-actions">
          <button class="button secondary" type="button" :disabled="busy || catalogLoading" @click="closeModal">取消</button>
          <button class="button primary" type="submit" :disabled="busy || catalogLoading || (modal.type === 'database' && (!form.databases?.length || !catalog.length))">{{ busy ? '提交中' : modal.type === 'run' ? '加入队列' : modal.type === 'mysql' && !modal.item ? '保存并选库' : '保存' }}</button>
        </div>
      </form>
    </dialog>

    <Transition>
      <div v-if="toast" class="toast" :class="{ 'toast-error': toast.isError }" role="status">
        <component :is="toast.isError ? AlertCircle : CircleCheck" :size="19" />
        <span>{{ toast.message }}</span>
        <button class="icon-button" type="button" aria-label="关闭提示" @click="toast = null"><X :size="16" /></button>
      </div>
    </Transition>
  </div>
</template>
