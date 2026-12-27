import { defineConfig } from 'vitest/config';

// Vite + Vitest 共用配置。
// - 构建产物固定为 web/dist（服务端从这里读前端）。
// - 两个入口：index.html（应用）与 verify.html（浏览器真机验收，见 scripts/verify-webgl.sh）。
// - 开发代理把 /api 转发到本机 Go 服务（127.0.0.1:8080），浏览器始终同源。
// - 单测默认只覆盖纯逻辑（viewer/math、roulette、分面状态机），不依赖 WebGL/DOM；
//   WebGL 由 verify.html + 真浏览器验证。详情页这类"接线型"回归（迟到响应、
//   响应缺字段）纯逻辑测不到，因此另有一小组按文件切 jsdom 的组件测试。
export default defineConfig({
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    // 资源来源全部同源；不生成 base64 内联脚本，便于服务端下发严格 CSP。
    assetsInlineLimit: 0,
    sourcemap: false,
    // Three.js 单体核心约 520 kB（已拆为独立按需缓存的 vendor chunk），放宽告警阈值消除误报。
    chunkSizeWarningLimit: 600,
    rollupOptions: {
      input: {
        main: 'index.html',
        verify: 'verify.html',
      },
      output: {
        manualChunks(id: string) {
          if (id.includes('node_modules/three/')) {
            return 'three';
          }
          return undefined;
        },
      },
    },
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
    // 默认 node 环境：既有单测只覆盖纯逻辑，不为它们引入 DOM/浏览器语义。
    // 组件级测试在文件首行用 `// @vitest-environment jsdom` 按文件覆盖，
    // 只让那一撮测试付 DOM 的代价（见 src/pages/DetailPage.test.tsx）。
    include: ['src/**/*.test.ts', 'src/**/*.test.tsx'],
    reporters: ['default'],
  },
});
