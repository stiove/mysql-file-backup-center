// 将 Vue 单文件组件编译为 Go 服务可直接托管的静态页面。
import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

export default defineConfig({
  plugins: [vue()],
})
