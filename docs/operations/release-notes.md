# 发布说明（M0 + M1，2026-11-18）

> 本文件按设计稿 §10 的最低要求撰写：**逐格式标注**支持程度，并说明平台验证状态。
> 任何「已验收」字样都只对本文件列出的取证方式成立，不构成对第三方模型内容的许可证明。

## 1. 本版范围

- **M0（契约与可行性）**：工具链固定、IR/OpenAPI/worker 协议冻结、SQLite FTS5/WAL 实测、
  沙箱能力探测与 fail-closed 门控、三目标交叉编译、CI 脚本。
- **M1（库、搜索与授权）**：schema、用户与组、审计、可见性谓词、扫描对账、作业队列与恢复、
  检索/分面/游标、审核与批量操作、账户/组/策略/审计管理面、前端骨架与查看器数学。

未包含（原计划 M2–M4）：旧版/现代轮盘动画的真实解析与验收、`.ysm` 解密类路径、
受保护资产播放、集群、服务端 3D 渲染、模型编辑与导出。

## 2. 格式与能力矩阵（逐格式）

| 输入 | 探测 | 索引 | 静态预览 | 轮盘 | 状态 |
|---|---|---|---|---|---|
| 明文目录（Bedrock 风格几何/动画子集） | 已验收 | 已验收 | **未验收** | **未验收** | 索引路径已验；解码被门控关闭（见 §3） |
| 普通 ZIP（单层包装目录） | 已验收（含多候选根 `AMBIGUOUS_ROOT`） | 已验收 | **未验收** | **未验收** | 同上 |
| `.ysm` V1/V2/V3 | **未验收**（魔数识别返回 index-only） | 仅索引 | 未验收 | 未验收 | 需授权样本，M2/M3 处理 |
| 官方后续格式 / 未知版本 | 已验收（登记为 `unknown`，不判损坏） | 已验收 | 不适用 | 不适用 | 只索引 |
| 破损 / 超限候选 | 已验收（明确错误类与诊断码） | 部分 | 未验收 | 未验收 | 不发布半写入资产 |

「未验收」= 代码路径存在且有单元测试，但**没有经过真实资产与目标浏览器的端到端验证**，
因此本版不对外承诺可播放。

## 3. 不可信解码：默认关闭（重要）

本版**不启用**不可信模型解码，默认以 **index-only** 运行：

- `platform.Probe()` 会报告内核能力（本机：`userns=true`），但 `platform.DecodeAllowed()`
  恒返回 `false`，原因码 `UNTRUSTED_DECODE_DISABLED: sandboxed launcher not implemented in this milestone (index-only)`。
- 依据设计稿 §5.3 / §9 M0：「达不到目标隔离时停用该不可信解析路径」。
  内核支持 user namespace **不等于**本项目已实现并验证受限启动器。
- 因此本版的模型能力恒为 `indexed=ok / static=unavailable / wheel=unavailable`，
  预览接口返回 404，属**预期行为**而非缺陷。
- 放行条件（M2）：实现 userns+netns+rlimit 启动器 → 补真实越权测试（读宿主文件、建 socket、fork 逃逸）
  → 把 `internal/platform/sandbox.go` 的 `sandboxLauncherImplemented` 改为 `true` 并提供取证。

## 4. 平台验证状态

| 平台 | 状态 | 取证 |
|---|---|---|
| Linux x64（无桌面，HTTP 访问） | **已验收** | 集成测试 + 本机手工 `curl` 全链路 |
| Linux x64 桌面（真机浏览器 + WebGL2） | **未验证** | 本环境无浏览器/GPU；查看器数学有 golden 测试 |
| Windows 11 x64 | **未验证** | 仅交叉编译通过（`GOOS=windows`），未运行 |
| OCI 容器 | **未验证** | 本环境无 Docker；提供了 systemd 与容器口径文档 |
| Linux arm64 | **未验证** | 仅交叉编译通过 |

## 5. 已执行的验收（可复核）

命令：`go test ./... -count=1`（本机无 gcc，`-race` 由 CI 主机执行，见 §6）。

| 验收项 | 结果 | 方式 |
|---|---|---|
| 五种身份 + 禁用账户覆盖整条 API | 通过 | `tests/acceptance`（双受限标签矩阵） |
| 同一模型兼中两个限制标签 | 通过 | 无组/仅 A/仅 B/A+B/无组管理员 五组断言 |
| 列表/详情/联想/分面不可越权 | 通过 | 不可见一律 404，联想为空 |
| 并发编辑 `412` | 通过 | 过期 `row_version` 与缺失 `If-Match` |
| 游标 `409 CURSOR_STALE` | 通过 | 跨用户 / 跨策略代次 / 篡改 |
| 重扫不重复入库 | 通过 | 连续三次扫描后 models/revisions/sources 各 1 行 |
| 审核批准须绑定年龄分级 | 通过 | 缺分级 → 422 |
| 迁移幂等 / WAL / FTS5 / CJK | 通过 | `internal/persistence/sqlite` + `docs/compat/toolchain.md` |
| 路径穿越 / 解压炸弹 / 符号链接 | 通过 | `internal/scanner`、`internal/formats` 单测 |
| IR 校验负例（缺父/成环/NaN/越界资源） | 通过 | `internal/preview` |
| 路由与 OpenAPI 双向一致 | 通过 | `TestRoutesMatchOpenAPI`（33 操作） |
| 三目标交叉编译 | 通过 | `scripts/ci.sh` |

## 6. 已知限制与风险

1. **`-race` 未在本机运行**：沙箱无 C 编译器且项目要求 `CGO_ENABLED=0`。
   `scripts/ci.sh` 探测后退化并告警，CI（`.github/workflows/ci.yml`）在 ubuntu-latest 上强制 `-race`。
   **在 CI 首次跑通前，不应声称并发安全已验证**。
2. **受限自定义标签没有分配入口**：M1 只有「审核批准时绑定年龄分级」一条受控写入路径；
   受限自定义标签的分配界面属 M2。验收中该路径由测试夹具直接写库模拟。
3. **预览能力未验收**（见 §2/§3）：查看器仅有数学层 golden 测试（pivot/UV/欧拉顺序/包围盒/16:1 单位）。
4. **性能基线未测**：设计稿 §10 的 50k 模型 / p95 ≤ 300 ms 目标尚未压测；
   FTS5 前缀 + `LIKE` 在 CJK 大库上的表现未知，若不达标需引入 trigram 索引（不得放宽 ACL）。
5. **Windows 遍历安全**：junction/reparse 识别依赖 `ModeSymlink`，仅在 Linux 验证。
6. **备份/恢复**：`VACUUM INTO` 快照 + 文件复制已实现，`scripts/backup-restore-drill.sh` 演练通过（备份→破坏→恢复→计数校验→保留恢复前现场）；但「恢复后重新对账」仍只写在 runbook，
   未自动化。
7. **会话清理**：`serve` 内每 10 分钟清理过期会话；无独立审计告警。
8. **镜像 sha256 为 TOFU**：`docs/compat/toolchain.md` 记录了待与官方源交叉核对的摘要。

## 7. 运维要点

见 `docs/operations/runbook.md`：loopback 默认监听、数据目录禁止 SMB/NFS、
初始管理员用 `ymm user-init` 生成一次性口令、反代需精确配置可信 Origin。
