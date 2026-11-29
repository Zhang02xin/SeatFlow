import { defineConfig, type Plugin } from 'vite'
import vue from '@vitejs/plugin-vue'

const apiPort = process.env.SEATFLOW_API_PORT ?? '8080'
if (!/^[1-9][0-9]{0,4}$/.test(apiPort) || Number(apiPort) > 65535) {
  throw new Error('SEATFLOW_API_PORT 必须是有效的本地 TCP 端口')
}

function localOnly(): Plugin {
  return {
    name: 'seatflow-local-only',
    configureServer(server) {
      if (server.config.server.host !== '127.0.0.1') throw new Error('开发服务必须绑定 127.0.0.1')
    },
    configurePreviewServer(server) {
      if (server.config.preview.host !== '127.0.0.1') throw new Error('预览服务必须绑定 127.0.0.1')
    },
  }
}

export default defineConfig({
  plugins: [vue(), localOnly()],
  server: {
    host: '127.0.0.1', port: 5173, strictPort: true,
    cors: false,
    proxy: { '/api/v1': { target: 'http://127.0.0.1:' + apiPort } },
  },
  preview: { host: '127.0.0.1', cors: false },
})
