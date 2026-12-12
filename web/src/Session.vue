<script setup>
import { onMounted, onUnmounted, ref } from 'vue'
import { AlertCircle, ArrowRight, Eye, EyeOff, Layers, LockKeyhole, RefreshCw, UserRound } from '@lucide/vue'
import { version } from '../package.json'
import App from './App.vue'
import { request } from './api.js'

const account = ref('')
const checking = ref(true)
const username = ref('')
const password = ref('')
const reveal = ref(false)
const busy = ref(false)
const error = ref('')

async function checkSession() {
  try {
    account.value = (await request('/session')).username
    if (!account.value) document.title = '登录 · ulam_backup'
  } catch (failure) {
    error.value = failure.message
  } finally {
    checking.value = false
  }
}

async function login() {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    const result = await request('/login', 'POST', { username: username.value, password: password.value })
    account.value = result.username
    password.value = ''
    reveal.value = false
  } catch (failure) {
    error.value = failure.message
  } finally {
    busy.value = false
  }
}

function signedOut() {
  username.value = ''
  account.value = ''
  error.value = ''
  document.title = '登录 · ulam_backup'
}

function expired() {
  signedOut()
  error.value = '会话已过期，请重新登录'
}

onMounted(() => {
  window.addEventListener('session-expired', expired)
  checkSession()
})
onUnmounted(() => window.removeEventListener('session-expired', expired))
</script>

<template>
  <App v-if="account" :account="account" :version="version" @signed-out="signedOut" />
  <main v-else class="login-view">
    <header class="login-brand"><span class="brand-icon"><Layers :size="23" /></span>ulam_backup</header>
    <div v-if="checking" class="login-form loading-line" role="status"><RefreshCw class="spinning" :size="18" /> 正在验证登录状态</div>
    <form v-else class="login-form" @submit.prevent="login">
      <h1>登录备份中心</h1>
      <label for="login-user">管理员账号</label>
      <div class="login-input">
        <UserRound :size="18" />
        <input id="login-user" v-model="username" name="username" type="text" placeholder="请输入账号" autocomplete="username" autocapitalize="off" spellcheck="false" required />
      </div>
      <label for="login-pass">密码</label>
      <div class="login-input">
        <LockKeyhole :size="18" />
        <input id="login-pass" v-model="password" name="password" :type="reveal ? 'text' : 'password'" autocomplete="current-password" placeholder="请输入密码" required />
        <button type="button" class="icon-button" :aria-label="reveal ? '隐藏密码' : '显示密码'" :title="reveal ? '隐藏密码' : '显示密码'" @click="reveal = !reveal">
          <component :is="reveal ? EyeOff : Eye" :size="18" />
        </button>
      </div>
      <div class="login-error" role="alert"><template v-if="error"><AlertCircle :size="15" />{{ error }}</template></div>
      <button type="submit" class="button primary login-submit" :disabled="busy">
        {{ busy ? '正在登录' : '登录' }} <component :is="busy ? RefreshCw : ArrowRight" :class="{ spinning: busy }" :size="18" />
      </button>
    </form>
    <footer class="login-version">ulam_backup &nbsp; v{{ version }}</footer>
  </main>
</template>
