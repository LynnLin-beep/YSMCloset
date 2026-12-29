# YSMCloset Web（T13 前端与查看器）

Vite + React + TypeScript（strict）+ Three.js（WebGL2）。构建产物 `web/dist`，由 Go 服务同源嵌入。

## 命令

```bash
. scripts/env.sh          # 仓库根目录；缓存与临时目录都落在 .toolchain/
pnpm -C web install
pnpm -C web gen:api       # api/openapi.yaml -> web/src/api/schema.d.ts（openapi-typescript）
pnpm -C web build         # tsc --noEmit + vite build -> web/dist
pnpm -C web test          # vitest run
pnpm -C web dev           # 开发服务器；/api 代理到 http://127.0.0.1:8080
```

## 目录

- `src/api/schema.d.ts`：由冻结契约 `api/openapi.yaml` 生成，不手写重复 DTO。
- `src/api/client.ts`：同源 `/api/v1` 客户端、错误规约（401/403/404/409/412/422/429）、CSRF 双提交。
- `src/features/search/facets.ts`：分面选择（类型内 OR、类型间 AND）与游标分页状态机（含 `CURSOR_STALE` 重置）。
- `src/pages/`：登录、检索、详情、审核队列、账户与组、标签策略、审计。
- `src/viewer/math.ts`：纯数学（pivot、UV 镜像、ZYX 欧拉顺序、16:1 模型单位、包围盒与自动取景、关键帧采样），不依赖 WebGL。
- `src/viewer/scene.ts`：Three.js 场景；切换模型时 dispose geometry/material/texture/ImageBitmap；贴图只按资源 ID 同源获取。
- `src/viewer/roulette.ts`：轮盘状态机（play/submenu/back/setting/unsupported、有限槽位、禁用原因、深度上限）。
- `src/viewer/ModelViewer.tsx`：React 容器；Three.js 动态加载，无 WebGL2 时降级。

几何与贴图约定（供 S5 适配器对齐）：

- `mesh.positions` 视为**骨骼局部坐标**（相对该骨骼 pivot，模型单位）；渲染时统一除以 16。
- `mesh.uvs` 与顶点一一对应，V 轴向下（`texture.flipY = false`）；`material.uvMirrored` 只翻转 U。
- 骨骼旋转按 ZYX 欧拉顺序（弧度）；动画关键帧采样结果替换 bind pose 对应通道。

## 安全口径

- 模型文字一律走 React 文本节点，无 `dangerouslySetInnerHTML`/`innerHTML`。
- 不加载模型声明的任何 URL；IR 只带逻辑资源 ID，贴图经 `/api/v1/.../resources/{rid}` 同源获取。
- 不预取不可见资产；CSP 由服务端下发，前端不注入内联脚本（`assetsInlineLimit: 0`，仅外链资源）。
- 前端不复制授权规则：可见性、编辑权、审计裁剪全部由服务端判定；界面按角色隐藏导航仅是展示层。

## 与其它 shard 的契约假设（需要 httpapi 对齐）

1. **CSRF Cookie**：客户端从同源非 HttpOnly Cookie `ysmcloset_csrf` 读取令牌，写入 `X-CSRF-Token`。
   启动时会先 `GET /api/v1/me` 给服务端机会种 Cookie；如果 httpapi 采用其它名称/下发方式，需同步 `src/api/client.ts`。
2. **审核 `If-Match`**：httpapi 使用 `"r-<revisionId>-<generation>"`。`version` 来自 `GET /admin/reviews`
   响应的 `version` 字段（domain.ReviewItem 有该字段），但**冻结的 `api/openapi.yaml` 的 ReviewItem 未声明它**，
   属于契约漂移：建议 lead 在契约变更时补上 `version`（或返回 `etag`），否则前端只能依赖未声明字段。
   前端已实现 `reviewETag(revisionId, version)` 并在缺失时拒绝提交。
3. **审核资源路由缺失**：冻结 `api/openapi.yaml` 只有 `GET /admin/reviews/{rev}/preview`，没有审核 `/resources/{rid}`，
   因此审核预览只渲染几何、不加载贴图（library 预览贴图正常）。
4. **审核队列分页**：`GET /admin/reviews` 返回数组且无 `nextCursor`，前端单页请求 `limit=100`；
   需要翻页时应扩展响应为带游标的页对象（契约变更）。
5. **WebGL 真机验证**：本环境无法验证 GPU/浏览器渲染；pivot/UV/欧拉/包围盒/自动取景以纯数学 golden 测试覆盖，
   真实驱动验收仍需在目标浏览器人工确认。
