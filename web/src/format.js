// 所有计划与运行时间使用北京时间。
const beijingTime = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
})
export function time(value) {
  if (!value || Number.isNaN(Date.parse(value))) return '—'
  return beijingTime.format(new Date(value))
}

// 统一使用二进制容量单位和本地数字分组。
export function bytes(value) {
  if (value === null || value === undefined || !Number.isFinite(Number(value))) return '—'
  if (Number(value) < 1024) return `${value} B`
  const units = ['KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let index = 0
  let size = Number(value) / 1024
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024
    index += 1
  }
  return `${new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 1 }).format(size)} ${units[index]}`
}
export const number = new Intl.NumberFormat('zh-CN')

// 展示任务阶段和数据库实际延迟。
const replicaStates = {
  idle: ['待配置', 'neutral'],
  queued: ['已排队', 'info'],
  initializing: ['初始化中', 'info'],
  retry: ['待重试', 'warning'],
  running: ['复制中', 'healthy'],
}
const fileStates = {
  idle: ['待扫描', 'neutral'],
  running: ['拉取中', 'info'],
  retry: ['待重试', 'warning'],
  paused: ['窗口外暂停', 'warning'],
  scheduled: ['已排期', 'info'],
}
export function replicaBadge(server) {
  if (server.lag_state === 'degraded' && (server.state === 'running' || server.active_databases?.length)) {
    return ['复制异常', 'danger']
  }
  if (server.state === 'running' && server.lag_state === 'unknown') return ['等待监测', 'neutral']
  if (server.state === 'running' && server.lag_state === 'ok') return ['复制正常', 'healthy']
  return replicaStates[server.state] ?? ['未知', 'neutral']
}
export function policyBadge(policy) {
  return fileStates[policy.state] ?? ['未知', 'neutral']
}
