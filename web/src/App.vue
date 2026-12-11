<script setup>
// 页面导航、状态与任务都以 Go 接口返回的数据为准。
import { computed, onMounted, onUnmounted, ref, watch, nextTick } from 'vue'
import {
  AlertCircle, Archive, ArrowDownToLine, ChevronLeft, ChevronRight,
  CircleCheck, Clock3, Copy, Database, FolderClosed, HardDrive, LayoutDashboard,
  Plug, Plus, RefreshCw, Search, Server, X,
} from '@lucide/vue'
import { request } from './api.js'
import { bytes, number, policyBadge, replicaBadge, time } from './format.js'

const navigation = [
  { id: 'overview', label: '运行总览', icon: LayoutDashboard, detail: '数据库复制、文件归档与本地存储状态。' },
  { id: 'servers', label: '服务器', icon: Server, detail: '配置公网服务器的 SSH 和 MySQL 连接。' },
  { id: 'databases', label: '数据库', icon: Database, detail: '配置备份范围，查看复制延迟和只读连接。' },
  { id: 'files', label: '文件归档', icon: FolderClosed, detail: '配置拉取目录，查找已归档文件的本地路径。' },
]
function currentView() {
  const value = window.location.hash.slice(1)
  return navigation.some((entry) => entry.id === value) ? value : 'overview'
}
const view = ref(currentView())
const title = computed(() => navigation.find((entry) => entry.id === view.value))
const overview = ref({ disk: {}, servers: [], policies: [] })
const servers = computed(() => overview.value.servers ?? [])
const policies = computed(() => overview.value.policies ?? [])
const loaded = ref(false)
const loading = ref(false)
const overviewError = ref('')
const lastFetched = ref(null)
const toast = ref(null)
let toastTimer = 0
let polling = 0

const healthyCount = computed(() => servers.value.filter((server) => server.lag_state === 'ok' && server.active_databases?.length).length)
const trackedCount = computed(() => servers.value.filter((server) => server.active_databases?.length || server.databases?.length).length)
const fileCount = computed(() => policies.value.reduce((total, policy) => total + Number(policy.archived_count ?? 0), 0))
const disk = computed(() => overview.value.disk ?? {})
const usedPercentage = computed(() => {
  const { free_bytes: free, total_bytes: total } = disk.value
  if (!(total > 0) || free === null || free === undefined) return null
  return Math.min(100, Math.max(0, Math.round((1 - free / total) * 100)))
})
const issues = computed(() => {
  const dbIssues = servers.value
    .filter((server) => server.last_error || server.lag_state === 'degraded')
    .map((server) => ({ name: server.name, message: server.last_error || '复制延迟超过目标或复制线程中断', view: 'databases' }))
  const fileIssues = policies.value
    .filter((policy) => policy.last_error)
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
  if (nextView === 'files') searchFiles()
})
onMounted(() => {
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
const catalogLoading = ref(false)
const catalog = ref([])
const actionKey = ref('')
const modalTitle = computed(() => {
  switch (modal.value?.type) {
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
  if (type === 'server') {
    form.value = {
      name: item?.name ?? '',
      ssh_host: item?.ssh_host ?? '',
      ssh_port: item?.ssh_port ?? 22,
      ssh_user: item?.ssh_user ?? '',
      ssh_fingerprint: item?.ssh_fingerprint ?? '',
      ssh_key: '',
      ssh_password: '',
      mysql_host: item?.mysql_host ?? '127.0.0.1',
      mysql_port: item?.mysql_port ?? 3306,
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
  dialog.value?.showModal()
  if (type === 'database') await loadDatabases(item)
}
function closeModal() {
  if (!busy.value && !catalogLoading.value) dialog.value?.close()
}
function dialogClosed() {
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
    if (type === 'server') {
      const values = { ...form.value }
      if (!item && !values.ssh_key.trim() && !values.ssh_password) throw new Error('请输入 SSH 私钥或密码')
      await request(item ? `/servers/${item.id}` : '/servers', item ? 'PUT' : 'POST', values)
      notify(item ? '服务器配置已保存' : '服务器已添加')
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
  return runAction(`test-${server.id}`, `/servers/${server.id}/test`, (result) =>
    `SSH 和 MySQL 连接正常 · 发现 ${number.format(result.databases?.length ?? 0)} 个可选数据库`)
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
</script>

<template>
  <!-- 左侧导航和顶部操作栏。 -->
  <div class="shell">
    <aside class="sidebar">
      <a class="brand" href="#overview">
        <span class="brand-icon"><Archive :size="21" :stroke-width="2.4" /></span>
        <span>备份中心</span>
      </a>
      <nav aria-label="主要导航">
        <a v-for="entry in navigation" :key="entry.id" :href="`#${entry.id}`" :aria-current="view === entry.id ? 'page' : undefined">
          <component :is="entry.icon" :size="19" :stroke-width="1.85" />
          <span>{{ entry.label }}</span>
        </a>
      </nav>
      <div class="sidebar-footer"><Clock3 :size="15" /> 北京时间 · UTC+8</div>
    </aside>

    <main class="main">
      <header class="toolbar">
        <div class="breadcrumb">备份中心 <ChevronRight :size="14" /> <strong>{{ title.label }}</strong></div>
        <button class="button secondary small" type="button" :disabled="loading" @click="refresh(); if (view === 'files') searchFiles(page)">
          <RefreshCw :size="15" :class="{ spinning: loading }" /> 刷新
        </button>
      </header>
      <div class="content">
        <div class="page-heading">
          <div><h1>{{ title.label }}</h1><p>{{ title.detail }}</p></div>
          <button v-if="view === 'servers'" class="button primary" type="button" @click="showModal('server')"><Plus :size="17" /> 添加服务器</button>
          <button v-if="view === 'files'" class="button primary" type="button" :disabled="!servers.length" @click="showModal('policy')"><Plus :size="17" /> 添加目录策略</button>
        </div>

        <div v-if="overviewError" class="notice danger-surface" role="alert"><AlertCircle :size="18" /> {{ overviewError }}</div>
        <div v-if="!loaded && !overviewError" class="empty loading-state" role="status"><RefreshCw :size="20" class="spinning" /> 正在读取备份状态</div>

        <!-- 总览聚合运行数字、异常和数据库当前状态。 -->
        <template v-if="loaded && view === 'overview'">
          <div class="metrics">
            <article class="metric">
              <div class="metric-label"><Server :size="18" /><span>已接入服务器</span></div>
              <strong>{{ number.format(servers.length) }}</strong>
              <a href="#servers">管理服务器 <ChevronRight :size="13" /></a>
            </article>
            <article class="metric">
              <div class="metric-label"><Database :size="18" /><span>复制正常</span></div>
              <strong>{{ healthyCount }} <span class="unit">/ {{ trackedCount }} 台</span></strong>
              <span class="metric-detail">延迟目标 60 秒</span>
            </article>
            <article class="metric">
              <div class="metric-label"><Archive :size="18" /><span>已归档文件</span></div>
              <strong>{{ number.format(fileCount) }}</strong>
              <a href="#files">查找文件 <ChevronRight :size="13" /></a>
            </article>
            <article class="metric">
              <div class="metric-label"><HardDrive :size="18" /><span>本地剩余空间</span></div>
              <strong>{{ bytes(disk.free_bytes) }}</strong>
              <div v-if="usedPercentage !== null" class="disk-bar" role="progressbar" aria-label="本地磁盘已用比例" :aria-valuenow="usedPercentage" :aria-valuemin="0" :aria-valuemax="100">
                <span :style="{ width: `${usedPercentage}%` }"></span>
              </div>
              <span class="metric-detail">总容量 {{ bytes(disk.total_bytes) }}</span>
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
            <div class="panel-heading"><h2>数据库复制</h2><a class="text-action" href="#databases">管理数据库 <ChevronRight :size="15" /></a></div>
            <div v-if="servers.length" class="table-scroll">
              <table class="overview-table">
                <thead><tr><th>服务器</th><th>状态</th><th>执行延迟</th><th>上次检测</th></tr></thead>
                <tbody>
                  <tr v-for="server in servers" :key="server.id">
                    <td class="table-name">{{ server.name }}</td><td><span class="badge" :class="replicaBadge(server)[1]">{{ replicaBadge(server)[0] }}</span></td>
                    <td class="numeric">{{ server.lag_seconds == null ? '—' : `${server.lag_seconds} 秒` }}</td>
                    <td class="numeric muted">{{ time(server.last_checked_at) }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
            <div v-else class="empty"><Server :size="24" /><strong>暂无服务器</strong><span>添加公网服务器后即可配置备份。</span><button class="button primary small" type="button" @click="showModal('server')"><Plus :size="16" /> 添加服务器</button></div>
          </section>
          <div v-if="lastFetched" class="status-note"><span class="status-dot"></span> 最近刷新于 {{ time(lastFetched) }}</div>
        </template>

        <!-- 服务器页面仅展示连接元数据，凭据不回显。 -->
        <section v-if="loaded && view === 'servers'" class="panel">
          <div class="panel-heading"><h2>服务器列表 <span class="count">{{ servers.length }}</span></h2></div>
          <div v-if="servers.length" class="table-scroll">
            <table>
              <thead><tr><th>名称</th><th>SSH</th><th>MySQL</th><th class="align-right">操作</th></tr></thead>
              <tbody>
                <tr v-for="server in servers" :key="server.id">
                  <td class="table-name">{{ server.name }}</td>
                  <td><code>{{ server.ssh_user }}@{{ server.ssh_host }}:{{ server.ssh_port }}</code></td>
                  <td><code>{{ server.mysql_user }}@{{ server.mysql_host }}:{{ server.mysql_port }}</code></td>
                  <td><div class="row-actions">
                    <button class="button ghost small" type="button" :disabled="!!actionKey" @click="testServer(server)">
                      <Plug :size="15" /> {{ actionKey === `test-${server.id}` ? '检测中' : '测试连接' }}
                    </button>
                    <button class="button secondary small" type="button" @click="showModal('server', server)">编辑</button>
                  </div></td>
                </tr>
              </tbody>
            </table>
          </div>
          <div v-else class="empty"><Server :size="25" /><strong>暂无服务器</strong><span>添加公网服务器，填写 SSH 指纹和连接凭据。</span></div>
        </section>

        <!-- 每个源实例显示实际复制范围和只读地址。 -->
        <template v-if="loaded && view === 'databases'">
          <section v-if="!servers.length" class="panel">
            <div class="empty"><Database :size="27" /><strong>暂无可配置的数据库</strong><span>添加公网服务器后可选择要备份的数据库。</span><a class="button primary small" href="#servers">前往服务器</a></div>
          </section>
          <section v-for="server in servers" :key="server.id" class="panel replica-panel">
            <div class="panel-heading replica-heading">
              <h2><Database :size="20" /> {{ server.name }} <span class="badge" :class="replicaBadge(server)[1]">{{ replicaBadge(server)[0] }}</span></h2>
              <div class="row-actions">
                <button v-if="server.databases?.length && server.state !== 'initializing'" class="button secondary small" type="button" @click="showModal('run', server)"><ArrowDownToLine :size="15" /> 立即初始化</button>
                <button class="button primary small" type="button" @click="showModal('database', server)"><Plus :size="16" /> 选择数据库</button>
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
                    <td><div class="table-name">{{ policy.name }}</div><div class="subline">{{ serverName(policy.server_id) }} · <code>{{ policy.remote_root }}</code></div></td>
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
          <template v-if="modal.type === 'server'">
            <label class="field">名称<input v-model.trim="form.name" required maxlength="128" placeholder="例如 业务服务器 A" /></label>
            <fieldset>
              <legend>SSH 连接</legend>
              <div class="form-grid endpoint">
                <label class="field">主机<input v-model.trim="form.ssh_host" required placeholder="server.example.com" autocapitalize="off" /></label>
                <label class="field">端口<input v-model.number="form.ssh_port" required type="number" min="1" max="65535" /></label>
                <label class="field">账号<input v-model.trim="form.ssh_user" required autocapitalize="off" /></label>
              </div>
              <label class="field">主机指纹<input v-model.trim="form.ssh_fingerprint" required placeholder="SHA256:…" autocapitalize="off" spellcheck="false" /></label>
              <label class="field">SSH 私钥<textarea v-model="form.ssh_key" rows="3" :placeholder="modal.item ? '留空保留原私钥' : '粘贴私钥全文，或填写下方密码'" autocomplete="off" spellcheck="false"></textarea></label>
              <label class="field">SSH 密码<input v-model="form.ssh_password" type="password" :placeholder="modal.item ? '留空保留原密码' : '仅使用密码时填写'" autocomplete="new-password" /></label>
            </fieldset>
            <fieldset>
              <legend>MySQL 连接 · 公网机端视角</legend>
              <div class="form-grid endpoint">
                <label class="field">主机<input v-model.trim="form.mysql_host" required autocapitalize="off" /></label>
                <label class="field">端口<input v-model.number="form.mysql_port" type="number" required min="1" max="65535" /></label>
                <label class="field">账号<input v-model.trim="form.mysql_user" required autocapitalize="off" /></label>
              </div>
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
              <label class="field">目录名称<input v-model.trim="form.name" required maxlength="128" placeholder="例如 业务附件" /></label>
            </div>
            <label class="field">远程目录<input v-model.trim="form.remote_root" required :readonly="!!modal.item" placeholder="/var/www/uploads" autocapitalize="off" spellcheck="false" /><span v-if="modal.item" class="hint">备份其他源目录时可新建策略。</span></label>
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
          <button class="button primary" type="submit" :disabled="busy || catalogLoading || (modal.type === 'database' && !form.databases?.length)">{{ busy ? '提交中' : modal.type === 'run' ? '加入队列' : '保存' }}</button>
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
