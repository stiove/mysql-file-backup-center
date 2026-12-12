// 字体与样式随构建产物提供，内网客户端无需加载外部资源。
import '@fontsource-variable/inter'
import { createApp } from 'vue'
import Session from './Session.vue'
import './style.css'

createApp(Session).mount('#app')
