import { defineConfig } from 'vitest/config';

// Vite + Vitest 共用配置。
// - 构建产物固定为 web/dist（服务端嵌入式前端从这里读取）。
// - 开发代理把 /api 转发到本机 Go 服务（127.0.0.1:8080），浏览器始终同源。
// - 测试只覆盖纯逻辑（viewer/math、roulette、分面状态机），不依赖 WebGL / DOM。
export default defineConfig({
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    // 资源来源全部同源；不生成 base64 内联脚本，便于服务端下发严格 CSP。
    assetsInlineLimit: 0,
    sourcemap: false,
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:8080',
        changeOrigin: false,
      },
    },
  },
  test: {
    environment: 'node',
    include: ['src/**/*.test.ts'],
    reporters: ['default'],
  },
});
