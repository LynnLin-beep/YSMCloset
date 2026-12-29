# 发布说明（M0 + M1 + M2 部分，2026-11-19）

> 本文件按设计稿 §10 的最低要求撰写：**逐格式标注**支持程度，并说明平台验证状态。
> 任何「已验收」字样都只对本文件列出的取证方式成立，不构成对第三方模型内容的许可证明。

## 1. 本版范围

- **M0（契约与可行性）**：工具链固定、IR/OpenAPI/worker 协议冻结、SQLite FTS5/WAL 实测、
  沙箱能力实测（fork 验证）、三目标交叉编译、CI 脚本。
- **M1（库、搜索与授权）**：schema、用户与组、审计、可见性谓词、扫描对账、作业队列与恢复、
  检索/分面/游标、审核与批量操作、账户/组/策略/审计管理面、前端骨架与查看器。
- **M2（旧版静态与轮盘，部分）**：探测 → 解码 → IR → 原子发布 → 审核 → 预览服务的完整链路；
  旧版明文目录与普通 ZIP；骨骼/网格/纹理；extra animation 轮盘（play/submenu/back/setting/unsupported）。

未包含（M3/M4）：`.ysm` 魔数容器的解码（仍 index-only）、受保护资产、现代清单与
`extra_animation_classify` 之外的高级轮盘控件、控制器/MoLang 子集、集群、服务端 3D 渲染。

## 2. 格式与能力矩阵（逐格式）

| 输入 | 探测 | 索引 | 静态预览 | 轮盘 | 状态 |
|---|---|---|---|---|---|
| 明文目录（Bedrock 风格几何/动画子集） | 已验收 | 已验收 | **已验收（合成样本）** | **已验收（合成样本）** | 可信根路径；真实第三方样本未验证 |
| 普通 ZIP（单层包装目录） | 已验收 | 已验收 | **已验收（合成样本）** | **已验收（合成样本）** | 与同内容目录产生**完全等价** IR（DeepEqual） |
| `.ysm` V1/V2/V3 | 已验收（魔数识别） | 仅索引 | 未验收 | 未验收 | 解码属 M3；需授权样本 |
| 官方后续格式 / 未知版本 | 已验收（登记 `unknown`） | 已验收 | 不适用 | 不适用 | 只索引 |
| 破损 / 超限候选 | 已验收（明确错误类与诊断码） | 部分 | 静态仍可用 | 降级 `partial` + `BROKEN_ANIMATION` | 局部错误不隐藏为成功 |

「已验收（合成样本）」= 用 `fixtures/synthetic/**` 的自制资产跑通端到端并有断言；
**不等于**已对真实社区模型验证，也没有在目标浏览器里做过截图比对（见 §6）。

## 3. 解码开关：两条合法路径，一条默认关闭

### 3.1 不可信输入（默认关闭）

`platform.DecodeAllowed()` 按**实测**能力判断（fork 一次带 `CLONE_NEWUSER|CLONE_NEWNET`）。
本机实测：`CLONE_NEWUSER` 被容器安全策略拒绝（`operation not permitted`），
因此 `userns=false / canSandbox=false`，不可信解码保持关闭：

```
UNTRUSTED_DECODE_DISABLED: sandboxed launcher not implemented in this milestone (index-only)
```

> 注意：早期实现只读 `/proc/sys` 会**误报** `userns=true`；现已改为实测 fork，
> 见 `docs/compat/toolchain.md` 实测 3。

### 3.2 可信根（已实现）

管理员可以显式声明某个根目录可信：

```
PATCH /admin/roots/{id}      {"trusted": true}
```

- 该根下的模型允许在无沙箱环境解码（`formats.DecodeTrusted`）。
- 结果**强制**携带 `TRUSTED_DECODE_WITHOUT_SANDBOX` 诊断，并在审计表留下 `root.trust` 事件。
- 撤销（`trusted:false`）后，后续 ingest 立刻回到 index-only（已发布预览不受影响）。
- 语义是「操作员担保」，**不是隔离**：该根里的恶意模型等价于操作员自己执行它。

### 3.3 仍未达成

真正启用不可信解码需要：实现受限启动器（userns+netns+rlimit 的实际应用）→
补越权测试（读宿主文件、建 socket、fork 逃逸）→ 把 `sandboxLauncherImplemented` 改为 `true`。

## 4. 平台验证状态

| 平台 | 状态 | 取证 |
|---|---|---|
| Linux x64（无桌面，HTTP 访问） | **已验收** | 集成测试 + 本机手工 `curl` 全链路 |
| Linux x64 桌面（真机浏览器 + WebGL2） | **未验证** | 本环境无浏览器/GPU；查看器数学有 golden 测试 |
| Windows 11 x64 | **未验证** | 仅交叉编译通过（`GOOS=windows`），未运行 |
| OCI 容器 | **未验证** | 本环境无 Docker；提供 systemd 与容器口径文档 |
| Linux arm64 | **未验证** | 仅交叉编译通过 |

## 5. 已执行的验收（可复核）

命令：`go test ./... -count=1`（本机无 gcc，`-race` 由 CI 主机执行，见 §6）。

| 验收项 | 结果 | 方式 |
|---|---|---|
| 五种身份 + 禁用账户覆盖整条 API | 通过 | `tests/acceptance`（双受限标签矩阵） |
| 同一模型兼中两个限制标签 | 通过 | 无组/仅 A/仅 B/A+B/无组管理员 五组断言 |
| 列表/详情/联想/分面不可越权 | 通过 | 不可见一律 404，联想为空 |
| 并发编辑 `412` | 通过 | 过期 `row_version` 与缺失 `If-Match`；审核重复提交同样 412 |
| 游标 `409 CURSOR_STALE` | 通过 | 跨用户 / 跨策略代次 / 篡改 |
| 重扫不重复入库 | 通过 | 连续三次扫描后 models/revisions/sources 各 1 行 |
| 审核批准须绑定年龄分级 | 通过 | 缺分级 → 422 |
| **可信根解码 → IR → 预览** | 通过 | IR 200、资源 200、`Content-Type`/`nosniff` 正确 |
| **目录与 ZIP 的 IR 等价** | 通过 | `reflect.DeepEqual`（去 modelId/revisionId） |
| **循环语义 once/loop/hold** | 通过 | idle=loop、wave=once、sit=hold |
| **姿态快照** | 通过 | wave 在 t=0.5 的关键帧 = 1.047197551 rad（60°） |
| **破损动画降级** | 通过 | 静态 ok / 轮盘 partial + `BROKEN_ANIMATION` |
| 迁移幂等 / WAL / FTS5 / CJK | 通过 | `internal/persistence/sqlite` + `docs/compat/toolchain.md` |
| 路径穿越 / 解压炸弹 / 符号链接 | 通过 | `internal/scanner`、`internal/formats` 单测 |
| IR 校验负例（缺父/成环/NaN/越界资源） | 通过 | `internal/preview` |
| 路由与 OpenAPI 双向一致 | 通过 | `TestRoutesMatchOpenAPI`（34 操作） |
| 三目标交叉编译 | 通过 | `scripts/ci.sh` |

## 6. 已知限制与风险

1. **`-race` 未在本机运行**：沙箱无 C 编译器且项目要求 `CGO_ENABLED=0`。
   `scripts/ci.sh` 探测后退化并告警，CI 在 ubuntu-latest 上强制 `-race`。
   在 CI 首次跑通前，不应声称并发安全已验证。
2. **轮盘只覆盖旧版 extra animation 子集**：`play/submenu/back/setting/unsupported` 五类动作；
   菜单深度与槽位有上限（超限写 `MENU_TRUNCATED`）。现代清单的高级控件、控制器状态与
   游戏变量未实现，会如实标 `partial` 或禁用该槽位。
3. **真实第三方模型未验证**：所有「已验收」均基于自制合成样本。几何烘焙近似
   （`CUBE_ROTATION_APPROXIMATED`）、UV 原点与三角形绕序只与自身 golden 对齐，尚未与
   官方/社区样本做交叉验证。
4. **浏览器渲染未验证**：查看器只有数学层 golden（pivot/UV/欧拉顺序/包围盒/16:1 单位），
   没有真机 WebGL2 截图比对。
5. **受限自定义标签没有分配入口**：目前只有「审核批准时绑定年龄分级」一条受控写入路径；
   其余受限标签由测试夹具直接写库模拟，界面属后续里程碑。
6. **性能基线未测**：设计稿 §10 的 50k 模型 / p95 ≤ 300 ms 目标尚未压测。
7. **Windows 遍历安全**：junction/reparse 识别依赖 `ModeSymlink`，仅在 Linux 验证。
8. **备份/恢复**：`VACUUM INTO` 快照 + `scripts/backup-restore-drill.sh` 演练通过；
   「恢复后重新对账」仍只写在 runbook，未自动化。
9. **镜像 sha256 为 TOFU**：`docs/compat/toolchain.md` 记录了待与官方源交叉核对的摘要。

## 7. 运维要点

见 `docs/operations/runbook.md`：loopback 默认监听、数据目录禁止 SMB/NFS、
初始管理员用 `ysmcloset user-init` 生成一次性口令、反代需精确配置可信 Origin、
**可信根=操作员担保**（不是沙箱），变更可在 `GET /admin/audit` 的 `root.trust` 事件里追溯。

---

# M3 增量（2026-11-19）

本节只记录 M3 相对上一版新增/变化的部分；未在此提到的结论仍以前文为准。

## 8. M3 新增能力

| 能力 | 状态 | 说明 |
|---|---|---|
| 现代清单（`manifest.json`）轮盘 | 已实现 | `extra_animation` / `extra_animation_classify` / `extra_animation_buttons` 三处联合解析 |
| 配置按钮（`setting`） | 已实现 | `bool` 与**有界** `number`；缺 `key`→`MISSING_SETTING_KEY`，数值缺边界→`INVALID_SETTING_BOUNDS`，类型未知→`UNSUPPORTED_SETTING_TYPE`；只改预览局部状态，不播动画 |
| 子菜单嵌套 | 已实现 | 分组可引用其它分组；深度上限 3（根为 0），超限 `MENU_DEPTH_EXCEEDED`，成环 `MENU_CYCLE` |
| `#return`（`back`） | 已实现 | 子菜单内生成 `back`；根菜单出现时丢弃并记 `RETURN_AT_ROOT` |
| `.ysm` 版本分桶 | 已实现（探测） | `<4` / `4-15` / `16-25` / `26-31` / `>=32` / `version_unknown`，见 `docs/compat/format-matrix.md` |
| 受保护容器 | 已实现（仅索引） | 命中标记位 → `PROTECTED_PACKAGE`，静态/轮盘一律 `unavailable`，**不解密、不猜内容、不判损坏** |
| 作者预览绑定 | 已实现 | 把不可解码原包绑定到明文预览源，锁定原包摘要；原包内容变化自动失效（`PACKAGE_DIGEST_CHANGED`），可手工撤销（`REVOKED_BY_ADMIN`） |
| 查看器配置/返回交互 | 已实现（构建+单测） | 状态机支持 setting/back/深度上限；UI 有开关/数字输入/面包屑；真机未验证 |

## 9. M3 验收（已执行）

| 验收项 | 结果 | 方式 |
|---|---|---|
| 子菜单、返回、配置可用（服务端口径） | 通过 | 真实链路扫描→解码→发布→审核→IR：根菜单含 `submenu`/`setting`/`play`/`unsupported`，子菜单含 `back`，深度 ≤3 |
| 配置动作是局部状态 | 通过 | `setting` 必须带 `settingId` 且不得携带 `clipId` |
| 各桶有样本或明确 `no fixture` | 通过 | `docs/compat/format-matrix.md`：全部合成样本；真实 `.ysm` 标 `no fixture` |
| 受保护/未知版本按仅索引验收 | 通过 | 三个容器（受保护/未知版本/仅魔数）均 `indexed=ok`、静态与轮盘 `unavailable`、无 `PROTECTED_PACKAGE` 以外的损坏判定 |
| 受保护容器批准后预览仍 404 | 通过 | 可见可检索，`PREVIEW_UNAVAILABLE`，不 500 |
| 绑定生命周期 | 通过 | 建立(201)→重复(412)→自绑(422)→列表/审计→原包变更自动失效→手工撤销幂等 204→不存在 404 |
| 路由与 OpenAPI 一致 | 通过 | 37 个操作双向比对 |
| 前端构建与单测 | 通过 | `pnpm -C web build` + 53 个测试（含轮盘 19） |

## 10. M3 未验证 / 已知限制

1. **所有 `.ysm` 结论都只对合成字节流成立**：仓库里没有任何真实 `.ysm` 资产，
   `docs/compat/format-matrix.md` 把真实样本列标为 `no fixture`。不要把「某桶被识别」
   读成「该版本的真实文件可识别」。
2. **`.ysm` 头部约定是本工具的口径**（魔数 + 版本字节 + 标记位），不代表官方格式；
   误判方向是「更少承诺」（只索引、不解密）。
3. **非魔数桶（4–15 / 16–25 / 26–31 / ≥32）只能靠清单 `format_version` 识别**，
   魔数只认 1/2/3。
4. **仍无沙箱**：`CLONE_NEWUSER` 在本机被拒，不可信解码继续关闭；
   `.ysm` 解码（即使是明文容器）也在关闭范围内。
5. **预览绑定不替代审核**：绑定只登记「哪个明文源可作该原包的预览来源」；
   预览源仍需自身可见性通过、自身经审核；绑定不提升原包的静态/轮盘能力。
6. **查看器真机未验证**：配置控件与面包屑只有构建与状态机单测，没有浏览器/读屏实测。
7. **控制器 / MoLang / 音频仍不支持**，口径见 `docs/compat/preview-subsets.md`。

---

# 存储后端变更：MariaDB（2026-11-20）

## 11. 变更内容

按用户要求，存储后端由 SQLite 改为 **MariaDB 10.11（InnoDB）**。
决策与后果见 [`docs/adr/0001-storage-mariadb.md`](../adr/0001-storage-mariadb.md)。要点：

| 方面 | 旧（SQLite） | 新（MariaDB） |
|---|---|---|
| 驱动 | `modernc.org/sqlite` | `github.com/go-sql-driver/mysql` v1.10.2 |
| 部署 | 单文件、零运维 | 需数据库实例与账号（`--db-dsn` / `YSMCLOSET_DB_DSN`，**必填**） |
| 并发 | 连接池 1（单写） | 连接池 16（InnoDB REPEATABLE READ） |
| 检索 | FTS5 前缀 + CJK `LIKE` | `model_terms` 词元表：ASCII 整词前缀 + CJK 二元组 |
| 作业去重 | 部分唯一索引 | 生成列 `dedupe_active` + 唯一索引 |
| 备份 | `VACUUM INTO` | `mariadb-dump --single-transaction` |
| 迁移 | 内嵌 SQL（SQLite 语法） | 内嵌 SQL（MariaDB 语法，代码内逐条切分执行） |

## 12. 新增与修改的代码

- 新增适配器 `internal/persistence/mariadb`（19 个实现文件 + 10 个测试文件）：
  与 SQLite 版实现**同一组**端口（`app.Store` / `app.Tx` / `app.BindingRepo`），
  `internal/app`、`internal/domain`、HTTP 契约未改动。
- `internal/wire`：`Options.DSN` 必填；`Runtime.DB` 类型改为 `*mariadb.DB`。
- `cmd/ysmcloset`：`serve/scan/user-init/doctor` 增加 `--db-dsn`；`backup/restore` 改为
  `mariadb-dump` / 客户端导入，恢复前默认先 dump 一份现场。
- `scripts/bootstrap-mariadb.sh`：从 Debian 镜像取 16 个 `.deb` 解压到 `.toolchain/mariadb`
  （15MB，无需 root、不写系统目录）；`scripts/mariadb.sh` 提供 start/stop/status/initdb/sql/dsn/testdb。

## 13. 迁移的正确性证据

1. **跨适配器等价性测试** `tests/parity`：同一批数据（5 个模型、2 个受限标签、3 条审计）
   分别灌入 SQLite 与 MariaDB，跑同一组操作（8 个关键词/分面组合、3 个联想前缀、待审列表、
   可见集计数、`row_version` 412、`Publish` 代次 CAS、作业去重与租约、审计顺序），
   断言两者快照**完全一致**。
2. **独立期望值测试** `TestScenarioHasExpectedSemantics`：不依赖实现，直接断言设计稿语义
   （4 个已发布模型可见、`mik` 前缀命中 1、CJK/单字命中、分面自忽略、`412` 等），
   防止「两个后端都算错成一样」的假通过。
3. **验收套件**：17 个端到端用例全部迁到 MariaDB（每个测试一个独立库 + 独立 GRANT + 用完 DROP）。
4. **备份恢复演练** `scripts/backup-restore-drill.sh`：备份 → 写入额外数据 → 恢复 →
   计数回到备份时点，并保留恢复前现场。
5. **真实服务链路**：`ysmcloset serve --db-dsn …` → 登录 → 建根 → 扫描 → ingest → 待审 →
   批准 → IR 预览，全部走 MariaDB（含 `model_terms` 落库）。

## 14. 已知限制与风险

1. **SQLite 适配器暂时保留**（`internal/persistence/sqlite`，含 38 个测试）但已不被 `wire` 使用，
   标注为弃用。删除属破坏性变更，需另行确认；保留期内两套 SQL 可能漂移，靠 `tests/parity` 兜住语义。
2. **没有数据迁移工具**：从旧 SQLite 库导入 MariaDB 的 `ysmcloset migrate-from-sqlite` 尚未实现。
   当前若已有 SQLite 生产数据，需要人工导出/导入（列与表名有差异，见 ADR §后果）。
3. **词元检索的已知偏差**：模型含「一二」「二三」两个词时查询「一二三」会误命中
   （二元组跨词拼接），已在代码注释与 `TestKnownDeviationCrossWordBigram` 中钉住。
4. **连接串必填**：不再有隐式默认值；`ysmcloset` 任何子命令缺 `--db-dsn`/`YSMCLOSET_DB_DSN` 都会直接报错。
5. **备份依赖客户端工具**：需要 `mariadb-dump` 与 `mariadb`（或用 `YSMCLOSET_MARIADB_DUMP` /
   `YSMCLOSET_MARIADB_CLIENT` 指定路径），仓库自带版本在 `.toolchain/mariadb/root/usr/bin`。
6. **MariaDB 版本口径**：本机实测 10.11.18；`utf8mb4_bin` 是硬要求（归一在应用层做）。

## 15. 后端可选与旧数据迁移（2026-11-20 追加）

| 能力 | 状态 | 说明 |
|---|---|---|
| 后端可选 | 已实现 | `--db-dsn`（MariaDB，默认）或 `--sqlite`（备选）；显式参数优先于环境变量；两者互斥 |
| `ysmcloset doctor` 后端识别 | 已实现 | 打印 `dbBackend`（mariadb/sqlite）与 `dbVersion` |
| `ysmcloset migrate-from-sqlite` | 已实现 | 表→表映射 + 词元回填 + 校验；`--dry-run` / `--force` / `--include-sessions` |
| 迁移测试 | 通过 | 3 个用例：主链路、非空目标拒绝、dry-run 不写库 |

迁移工具的关键取舍（详见 ADR 0001 补充决定）：
**默认不迁移会话**（旧登录态继续有效等于越权），**迁移后必须重建词元索引**，
**校验失败即整批失败**（不静默"成功"）。

仍未提供：
- 反向迁移（MariaDB → SQLite）——当前没有需求，且两套 schema 语义不完全对等；
- 增量/在线迁移（现在是离线一次性搬，大库需停机窗口）。

---

# 真实浏览器验收与 M4 增量（2026-11-20 追加）

## 16. 浏览器 WebGL 验收：从「未验证」变为「已验收」

之前所有预览相关的结论都缺最后一环：没有在真浏览器里渲染过。现在补上了：

- `scripts/install-chrome.sh`：把 chrome-headless-shell 装进 `.toolchain/chrome`
  （Debian 包解压方案补齐 20+ 运行库，无需 root）；
- `web/verify.html` + `web/src/verify/main.ts`：加载后端真实产出的 ModelIR 与贴图，
  用真实 WebGL2 渲染并做四项断言；
- `web/scripts/verify-webgl.mjs`：puppeteer-core 驱动（复用上面的 Chrome，不下载浏览器），
  等 `window.__verify` 就绪后取结果，并导出页面内 2D 快照作为人工复核图；
- `web/src/viewer/scene.ts`：新增 `captureFrame()`（同步 render + readPixels），
  为缩略图与自动化验收提供确定性路径。

实测（本机 Linux x64，ANGLE + SwiftShader 软件渲染）：

```
WEBGL2:ok  RENDERER=ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero)), SwiftShader driver)
BIND_COLORED=672  POSE_CHANGED=yes  WARNINGS=0  ERRORS=none
截图：docs/evidence/webgl-verify.png（可见渲染结果）
```

**顺带发现一个真问题**：合成样本原来的 1×1 贴图是全透明的，配合 `cutout` 材质
会让所有片元被 alphaTest 丢弃——浏览器里什么都看不到，而单测只校验 IR 结构，
完全发现不了。现已换成 8×8 不透明贴图，并用像素断言锁死。

## 17. M4：打包、升级与回滚

| 项 | 状态 | 证据 |
|---|---|---|
| 发行包（tar.gz + zip + SHA256SUMS + VERSION.txt） | 已验收 | `scripts/build-release.sh` 真跑；解包后 `ysmcloset version` 可用 |
| 升级（0001 → 0002 真跨版本迁移） | 已验收 | `scripts/upgrade-rollback-drill.sh` 13 步全 PASS |
| 回滚（= 备份恢复，没有 down 迁移） | 已验收 | 同上：破坏后恢复到备份点，逐表计数一致 |
| systemd 单元 | **未验证** | 本机无 systemd；单元文件与文档标注复验命令 |
| OCI 镜像 | **未验证** | 本机无 docker/podman；只做人工审查（`packaging/docker/REVIEW.md`） |
| Windows 运行 | **未验证** | 只有交叉编译；`packaging/windows/README.md` 列了 10 条未验证项 |

打包过程中发现并修掉的问题：

1. **`--web-dir` 不存在时 `serve` 启动即 panic**（`GET /` 与 `/api/v1/` 路由冲突）——
   已改为用不带方法的 `/` 注册并在处理器里判定，前端未构建时正常降级为 API-only。
2. **Windows 同目录找不到 worker**：`workerPath()` 只 stat `ysmcloset-worker`，不补 `.exe`，
   表现为"服务能起、预览全部 404"——已同时尝试两个文件名并有测试锁定。
3. `pnpm -C web build` 在干净检出上因遗留的 `allowBuilds: puppeteer` 占位退出 1——
   已清空白名单（`puppeteer-core` 不需要安装脚本）并固定版本。
4. 容器内 `ysmcloset backup` 不可用：distroless 没有 `mariadb-dump`，已提供 `runtime-debian` target。
5. 迁移不可回退且只做 create/add：升级窗口依赖备份恢复，已写进部署文档的硬约束。

## 18. 迁移工具补齐（回滚与可恢复）

- 新增 `ysmcloset migrate-to-sqlite`（MariaDB → SQLite 回滚路径），校验含
  「FTS 行数 == models 行数」（证明触发器把检索索引建起来了）；
- 正向迁移支持 `--checkpoint`（按表提交、中断续跑）与 `--since`（仅 `audit_events` 增量追加，
  **不是 CDC**）；
- 修掉两个会静默丢数据的 bug：迁移丢 `roots.trusted`；MySQL 驱动把文本读成 `[]byte`
  导致 SQLite 里落成 BLOB、主键约束失效。

---

# 文件名 ↔ 自定义标签双向同步（2026-11-21）

## 19. 新能力

用户要求：扫描文件名自动补标签；给模型加标签后自动重命名源文件。
这**覆盖**了设计稿"源目录只读"的原则，决策与边界见
[`docs/adr/0002-filename-tag-sync.md`](../adr/0002-filename-tag-sync.md)。

| 方向 | 触发 | 行为 |
|---|---|---|
| 文件名 → 标签 | `ysmcloset tags-sync`（整根扫描） | `aa_bb.ysm` → 补 custom 标签 `aa`、`bb`；已存在的跳过 |
| 标签 → 文件名 | 模型标签变更（PATCH / 批量打标） | 加 `cc` → `aa_bb.ysm` 改名成 `aa_bb_cc.ysm`；移除则改回 |

安全边界：

- **逐根 opt-in**（`roots.filename_tags`，默认 0）：未开启的根绝不改名；
- **默认预演**：CLI 必须 `--apply`、HTTP 必须 `apply=true` 才动文件；
- 目标名已存在 → 拒绝覆盖并报告 `TARGET_EXISTS`；
- 数据库更新失败 → **把文件改回原名**，不留"文件改了库没改"的悬空状态；
- 改名写审计 `source.rename`（old → new），开关写 `root.filename_tags`；
- 受限标签（年龄分级等）不参与，只同步 custom。

## 20. 实现与证据

- 新增 `internal/filenametags`（解析/构建/策略，80 条纯逻辑用例 + 幂等网格）；
- 持久层：`roots.filename_tags` 列（MariaDB 0003 / SQLite 0005）+ `Sources.Rename`
  （冲突 → `ErrPreconditionFailed`，不改 ID/CreatedAt）；
- `internal/scanner/filenames.go`：与对账共用按根锁；先改文件、再改库、失败回滚文件；
- 应用层：`SetRootFilenameTags` / `SyncFilenames` 用例 + 标签变更后自动改名钩子；
- CLI `ysmcloset tags-sync`（默认预演）、HTTP `POST /admin/roots/{id}/filename-sync`、
  `PATCH /admin/roots/{id}` 支持 `filenameTags`；
- 验收（`tests/acceptance`，真文件 + 真 HTTP + 真改名）：
  - 预演不写库不改文件 → 应用后补标签并把 `bb_aa` 规范成 `aa_bb` → 二次同步零改动；
  - 加 `cc` → 目录改名 `aa_bb_cc`、显示名跟随、审计可查；移除 `cc` → 改回 `aa_bb`；
  - 目标名冲突 → 拒绝并报告，文件保持不变；
  - 根未开启 → `DISABLED`、文件不变；
  - CLI 实测：`zz_yy`（预演显示 TAGGED）→ `--apply` 后目录变成 `yy_zz`。

## 21. 已知限制

1. **首次同步会规范化词元顺序**（`zz_yy` → `yy_zz`），可能改动用户原来的词序；
2. 模型没有任何 custom 标签时，文件名保持不动（不会只剩扩展名）；
3. 改名只在同目录内；跨目录移动、按标签分目录归档不在本次范围；
4. 不做大小写不敏感文件系统的压力测试（仅按小写规范化比较冲突）；
5. Web 管理界面尚未提供"开关 + 同步"按钮，目前用 CLI 或 HTTP（`/admin/roots/{id}/filename-sync`）；
6. 两个实例同时开同一根会互相抢着改名（与设计稿"单实例持有源目录"的限制一致）。

---

# 模型版本组与原包下载（2026-11-21 追加）

## 22. 语义变化（升级前必读）

1. **列表条数语义变了：默认按组收敛，每组一条。**
   - 同一模型的 1.0 / 2.0 / 3.0 现在在 `GET /models` 里只占**一行**（代表版本），
     条目上的 `versionCount` 显示"共 N 个版本"。
   - `totalEstimate` 与五个分面计数**同为"组数"口径**，不再是"版本数"。
   - 兼容开关：`GET /models?grouped=false` 逐版本返回（老客户端、导出、排障用）。
   - 游标绑定模式：默认模式与逐版本模式的游标**互不通用**，切换后旧游标一律
     `CURSOR_STALE`（含升级前签发的、不带模式前缀的游标），客户端需要重新拉第一页。
   - **库里没有任何 `group_id` 非空的行**时，默认模式与 `grouped=false` 的结果
     **逐字段相同**（每行自成一组、`versionCount` 恒 1）：实现上直接走快路径，不付收敛成本。
     注意：扫描/导入会为**任何带版本词元的模型**建组（单版本也会得到 size=1 的组），
     所以"回填"不是进入快路径的前置条件——决定快路径的是"有没有组"，不是"回填跑没跑"。
2. **`versionCount` 在逐版本模式恒为 1**：它不表示"这个模型没有版本"，只表示逐版本视图
   不提供收敛信息（为它多扫一遍全量可见集不值得）。
3. **分面只统计代表版本**：同一组的多个版本只计一次。否则列表 1 条、分面数 3，
   两个数字自相矛盾（ADR 0003 §3）。
4. `versionLabel` 为空串表示"该模型没有版本词元"；**空版本号不参与**"同组重复版本号"判定
   （同组多个未标版本是正常形态）。版本排序用数值键：`1.10` 排在 `1.9` 之后。
5. **原包下载默认关闭**：必须**两处都允许**才放行——全局 `YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD`
   （默认关）与每根的 `roots.download_enabled`（默认 `true` = 不额外限制；可经
   `PATCH /admin/roots/{id}` 收紧）。关闭时 403 `DOWNLOAD_DISABLED`；
   未发布/来源不可用 **HTTP 一律 404**（不可见=不存在）——`409 SOURCE_UNAVAILABLE`
   只存在于用例层契约，真实适配器上不可达（可见性谓词已包含发布状态与来源状态）。
   需要运维动作时靠扫描/作业日志与审计发现，客户端错误码不会告诉你原因。
6. 新增 CLI：`ysmcloset groups list|merge|split|rename` 与 `ysmcloset backfill-groups`
   （见 README 的 CLI 表、runbook §20–§23）。

### 升级到带版本组的版本

```bash
bin/ysmcloset backup --out /backup/ysmcloset-$(date +%F).sql   # 1) 备份
bin/ysmcloset backfill-groups --dry-run                  # 2) 预演
bin/ysmcloset backfill-groups                            # 3) 回填（幂等）
bin/ysmcloset groups list | head                         # 4) 复核
```

回填**不会**在启动时自动执行（对无版本号的模型"待回填"条件永远成立，自动跑会每次启动全表重写）。
它对 `group_locked=1` 的行不动作，因此人工拆并过的东西不会被覆盖。细节见 runbook §22。

## 23. 性能影响（实测）

同一台机器（2 vCPU / 3.83 GiB，低于 4 vCPU/8 GiB 的设计目标）、MariaDB 后端，默认（收敛）与
`grouped=false` 的对照（`facet_only` = 无关键词、5 个分面全算；两个数都是"整页请求含分面"的 p50，
2k/20k 各 3 次重复取中位）：

| 数据集 | 默认（收敛）p50 | `grouped=false` p50 | 倍数 |
|---|---:|---:|---:|
| 2k，**库里没有任何 `group_id` 非空的行**（回填与扫描都会建组，故这是"从未分组"而非"未回填"） | 14.4 ms | 13.9 ms | 1.0× |
| 2k，有版本组（1,000 组 × 2 版本） | 24.2 ms | 13.2 ms | 1.8× |
| 20k，**库里没有任何版本组** | 113.5 ms | 110.9 ms | 1.0× |
| 20k，有版本组（10,000 组 × 2 版本） | 215.4 ms | 112.5 ms | 1.9× |

结论：

1. **一个组都没有的库已经走快路径**（`f1e4a13` / `db030e9` 之后）：默认模式与 `grouped=false`
   数值同档、结果逐字段相同，刚升级还没回填的大库不再承担收敛成本。
2. **有版本组的库仍付收敛成本**：2k +11 ms、20k +103 ms（p50），因为一次列表请求要把分组派生表
   算三次（列表/分面/总数）。20k 有版本组的 p95 实测 228.8 ms（`ysmcloset-bench` N=100，最差用例 246.9 ms），
   仍在 300 ms 预算内，但余量最小：以最差用例 246.9 ms 计余量约 18%（以 p95 228.8 ms 计约 24%）。
3. 完整表格、`ysmcloset-bench` 权威数字、修复前后对照与口径说明见 `docs/compat/perf-baseline.md` §11。

## 24. 已知限制

1. **下载按钮刷新后重新出现**：详情页不做"能不能下载"的能力预判（否则详情多一个与守卫重复的真相），
   按钮先显示、命中 403 后隐藏，刷新页面会再次出现。
2. **非 ASCII 文件名未验证**：`Content-Disposition` 已按 RFC 6266 下发
   `filename*=UTF-8''…`，但中文文件名的保存行为**只在代码与单测层面验证过**，
   在 headless / 真实浏览器下的落盘名**未验证**。
3. **Windows 包内非法名已拒绝（整包拒绝）**：条目名含 Windows 非法字符或保留名（`CON`、`a:b` 等）时
   整个下载返回 404/拒绝，不会"跳过坏条目继续打包"。因此存在"扫描器登记成功、下载被拒"的单向差异，
   这是有意的（下载侧产出跨平台可解压的 zip）。
4. **有版本组的大库上默认模式仍比逐版本慢约 1.9×**（20k：p50 215 ms vs 113 ms，p95 229 ms）。
   目前仍在 300 ms 预算内，但余量最小：以最差用例 246.9 ms 计余量约 18%（以 p95 229 ms 计约 24%），
   是本版最接近预算的一档。根因与三条改进建议见
   perf-baseline §11.7（本版未实施）。**"库里没有任何版本组"的库不受影响**（见 §23 第 1 条）。
5. **`group_locked=1` 没有撤销命令**：人工并入/拆出后，自动分组不再改动这些行；
   要交回自动分组，本版只能由管理员在库中把 `group_locked` 置 0 后重新对账。
6. **组管理只有 CLI 与 HTTP**：前端尚未提供组管理页面（`/admin/model-groups` 四个端点已可用）。
7. **`ysmcloset groups` 没有撤销**：误操作靠再一次 `merge`/`split` 复原；没有事务级 undo。
8. `ysmcloset groups` 是**运维工具**，不是权限模型的一部分：它以库里真实管理员身份执行，
   审计可追溯，但受限标签的可见性仍按该账户的 ACL 判定（管理员≠可读受限资产）。
9. **编辑备注会更新 `updated_at`**：因此可能改变列表排序，并在 `version_sort` 平局时
   翻转代表版本（同号取 `updated_at` 最新）。需要稳定顺序时以版本号为准。

## 25. 第 12 轮收尾（终审延后项）

以下都是终审留下的非阻塞项，本轮集中处理：

| 项 | 结果 |
|---|---|
| 下载语义文档 | 未发布/来源不活跃**一律 404**；409 仅存在于用例层（规格 §5.3 已同步） |
| 备注编辑副作用 | 改备注会更新 `updated_at`，**可能改变列表顺序、并在版本号平局时翻转代表版本**（runbook 与规格 §9.2 已写明） |
| 引擎版本解析 | `min_engine_version` 数组里的 `null`/小数/嵌套视为非法，返回空串（不再产出 `1..0`） |
| 回填输出 | 非 `--json`：人读统计写 stdout（中断时标题为「回填统计（部分）」）、中断说明写 stderr；`--json`：成功与中断都是 **stdout 上的一条** JSON（`interrupted=true`）；stderr 是诊断流（main 的错误行与 slog warning） |
| PATCH 权限谓词 | 403 判定改用 `p.IsEditor()`（与 `catalog.Patch` 同一谓词），并补 `nil` 守卫 |
| 死锁重试 | 从"事务内单语句重试"（无效，InnoDB 死锁回滚整个事务）改为**事务边界整段重跑**（最多 3 次、10/20ms 退避、仅最外层）；`Store.WithTx` 的注释写明"回调必须可安全重跑"。注意：**回调里累加统计数字会在重跑后重复**，回填/扫描的报告计数已改为回调内局部累加、成功后一次性赋值 |
| 联想与分面口径 | 联想改为与分面共用同一份收敛集：**在"无关键词、无分面筛选"的检索下，同一标签的数字必然相等**（联想端口不接受关键词/分面，只跟随默认收敛模式）；只挂在非代表版本上的标签不再出现在联想里（与分面一致的有意收窄） |
| SQLite 前缀归一 | 改用 `textnorm.Normalize`，全半角/非 ASCII 前缀与 MariaDB 一致 |
| 空组可见性 | `GroupRepo.List` 与 `ysmcloset groups list`/管理端 API **不再列出 0 成员组**（行仍在库里，本版无删除命令） |
| 前端组件测试 | 引入 jsdom + Testing Library（仅 devDependency），新增 6 条组件测试：保存备注后版本面板保留、迟到响应不覆盖新版本、下载 403 只影响当前版本等 |
| 编译期与注释 | `AssignGroup` 的字符串参数用具名变量传入；`MemberCount` 字段注释写明两种口径；多处测试注释与断言订正 |

仍未做（明确留待后续）：`SuggestVisible` 端口不接受 `grouped`（联想只能跟随默认检索）、SQLite 侧 `tags(canonical)` 前缀索引缺失、`ysmcloset groups prune` 之类空组清理命令、Windows/OCI/arm64 实机验证、真实授权 `.ysm` 素材。

## 26. 50k 规模实测与一次回退（2026-11-22）

**新增工具**：`ysmcloset-bench gen -group-size N` 可复现生成"有组库"（文件名带版本词元 → 生产 `modelversion.Parse` → `AssignGroup`），`run/explain -grouped=false` 做逐版本对照。

**50k 实测结论（2 vCPU / 128 MiB buffer pool，单并发，N=50）**：

| 场景 | 浏览（默认收敛）p95 | 关键词 p95 | 判定 |
|---|---:|---:|---|
| 50k 无组 | 297–302 ms | ≤ 85 ms | 浏览**压线** |
| 50k 有组 16,667×3 | **775–787 ms** | ≤ 106 ms | 浏览 **❌ 2.7×** |
| 50k 有组 25,000×2 | **908–926 ms** | ≤ 79 ms | 浏览 **❌ 3.1×** |

瓶颈是"每个浏览请求把 50k 可见集扫三遍"（分面 + 列表 + 总数），不是收敛本身。

**已落地的优化**：列表与总数合并为一次扫描（省 54.6 ms @20k、≈139 ms @50k 估算），深翻页无退化。

**被实测否决并已回退的方案**：把分面/联想改成"按组键计数"，以消除"只挂旧版本的标签在徽标里显示 0"的显示不一致。该口径要求每请求知道"哪些组含不可见版本"（否则会泄露不可见版本上的标签，parity 会立刻红），而这批组在 50k 真实形状下必然超过 1024 条上限 → 索引路径整条禁用，联想从 98 ms 退化到 470–510 ms，浏览超预算不变。**已回退**，分面/联想维持"数代表版本"口径。

**仍未做**：50k 有组浏览达标需要**计数/分面缓存**（按 `policyEpoch + catalogEpoch + 可见组集合哈希 + 筛选` 做键），本轮不引入新组件，留作后续；在此之前，大库首次浏览的超预算属已知限制。

## 27. 计数/分面缓存（2026-11-22）

**做了什么**：缓存 `TotalEstimate + Facets`（**不含 Items**），键含两次代次 + 组签名 + 归一关键词 + 筛选；命中时只查列表。配置：`YSMCLOSET_CACHE_DISABLED`、`YSMCLOSET_CACHE_TTL`（默认 30s）、`YSMCLOSET_CACHE_SIZE`（512 条）、`YSMCLOSET_CACHE_MAX_BYTES`（32 MiB）。`ysmcloset doctor` 输出 `hits/misses/evictions/bytes`。

**顺带补的缺口**：扫描对账成功后递增 `catalogEpoch`（审核侧原本已由 catalog 层覆盖）。

**50k 实测（稳态命中）**：无组浏览 p95 3 ms；16,667×3 组 249 ms（**达标，余量 17%**）；25,000×2 组 **340 ms（仍超 1.13×）**——剩余成本在列表那一遍（`GROUP BY gk` + 回表，随组数线性），属下一步优化。

**TTL 结论**：5s vs 300s 的 p95 无可比改善（尾部来自环境），但 5s 会带来每 5s 一次 ≈470 ms 的回源尖峰；**维持 30s**。要压尖峰应做 stale-while-revalidate，而不是加长 TTL。

**已知限制**：回源请求仍是 470–743 ms（代次一变，第一个请求就整查）；联想不进缓存；25,000×2 规模浏览未达标。

## 28. 代表 id 快照缓存（2026-11-22）

在 §27 的"分面/总数缓存"之上，再缓存**有序代表 id 列表 + 每行 versionCount**（规格 §11）：

- 命中路径 = 按游标定位下标 → 取 51 个 id → `WHERE id IN (…) AND <可见性>` 回表 + 标签回填；
  **不做 `GROUP BY`、不排序**；`TotalEstimate = len(ids)`；
- **只缓存 id 与计数，不缓存行**：行永远实时取且带可见性谓词；取回行数不足即视为快照失效、回源重查
  （端到端用例覆盖"代表版本被挡但代次没变"的漏 bump 场景）；
- 容量独立：`YSMCLOSET_ID_SNAPSHOT_SIZE`（默认 8 份）/ `YSMCLOSET_ID_SNAPSHOT_MAX_BYTES`（默认 16 MiB，
  实测单份 25k 组 ≈ 1.3 MiB）；
- miss 路径改为"先建快照 → 从快照出页"，不再重复跑列表/窗口计数。

**50k×2 组（最坏形状）**：命中 p95 **3.6 ms**（原 340 ms）；miss 443 ms（原 647 ms；快照缓存刚上线时一度 838 ms）。
**50k 无组**：命中 2.1–2.7 ms。深翻页与页码无关（`page_100` p50 2.4 ms）。

**已知限制**：变更后第一个请求仍是 443 ms（>300）；多键淘汰与 10 并发未压测；
要抹平冷启动尖峰应做 stale-while-revalidate。

## 29. stale-while-revalidate（2026-11-23）

缓存过期时**先返回旧快照、后台重建**（规格 §12）：

- 只对"**同键过期**"生效：两个代次都没变，快照里的 id 仍是合法可见集；行内容仍实时取、带可见性，
  取回行数不足仍判失效回源；
- **写操作后不走 SWR**：代次在缓存键里，写后第一个请求仍是同步重建（≈493 ms @50k×2）——这是有意的；
- 陈旧上限 `TTL × 5`（默认 30 s ⇒ 150 s），超过即强制同步；
- 后台重建：独立 ctx（30 s 超时）、按**条目代际认领**（一个过期代际至多 1 次重建）、panic 兜底；
- 配置 `YSMCLOSET_CACHE_SWR=0` 可关；`ysmcloset doctor` 输出 `staleServed/refreshes/errors`（并拆 `facet/snapshot` 两个来源）。

**50k×2 实测（TTL=2 s，60 样本）**：SWR 开 → **0 个 >300 ms 样本、max 15.1 ms**；
关 SWR → **7 个 >300 ms 样本、max 511.3 ms**。TTL=30 s / 75 s 窗口同样 0 个慢样本。

**已知限制**：同代际刷新失败不重试（靠陈旧上限兜底，最坏陈旧 150 s）；`storedAt` 取刷新开始时刻，
故刷新率有 10–20% 的计数偏差（不影响正确性）；10 并发与多键淘汰仍未压测。

## 30. 单遍重建与容量验证（2026-11-23）

- **单遍重建**（规格 §13）：无分面筛选时，重建 = 快照聚合 + 分批在库里聚合分面（1000 个代表/批）；
  50k×2 重建 **407 → 317 ms**（−22%），分面内存 28.8 MB → 2.8 MB。**仍高于 300 ms 目标 5.7%**。
- **10 并发**（50k×2）：浏览 p95 **26.4–28.9 ms**、p99 ≤39.7 ms，仍在预算内（相对单并发 ≈7×）。
- **多键淘汰**：LRU 按 8 份淘汰；重访会再 miss 但结果一致；14 键 × 3 遍 + 并发混合下 `evictions=6`、`errors=0`，无抖动。
- **内存**：25k 组一份快照 ≈1.3 MiB，8 份 ≈10.5 MiB < 16 MiB 预算 ⇒ **约束是条数不是字节**。

**已知限制**：写后第一个请求 317–443 ms（仍 >300）；`hits/misses` 在并发下会把"单飞等待者"记成 miss，
**不能用来算命中率**（要用 `refreshes` 与请求数的比例）；bench 的字节口径与代码估算不一致，待修。

## 31. 物化组头（2026-11-24）

`models` 增 `is_group_head` / `group_version_count` 两列（+ `(is_group_head, updated_at, id)` 索引、`sources(status)` 索引），
由写路径在既有事务内维护；读路径改为"索引序扫头 + 回退集 H"。

**50k×2 实测**：写后重建 **443.5 → 207.8 ms**（快照聚合 202 → 19.6 ms）；命中 2.4 ms；10 并发 p95 30.4 ms。
**旧库可升级**：`schema_migrations` 5 → 6，回填 50k 行 ≈3.6 s，`doctor` 的 `groupHeadMismatch=0`。

**安全边界（评审抓到的 Critical，已修）**：回退集 H 的分支曾用 `LIMIT k+1` 却不感知截断，
导致"不匹配行数 > 上限但组数 < 上限"时 43 个不可见头混进快照与分面（实测 `SecretDraft=43`）。
现在**任一分支读满上限即判定 H 不完整并整条退回现算**，并补了三类用例（截断形状、游标+H 非空、state/source 分支）
与四条变异。`groupHeadCorrectionLimit` 默认 **4096**（`YSMCLOSET_GROUP_HEAD_LIMIT` 可调）。

**已知限制**：写后重建 207.8 ms 比 200 ms 目标高 3.9%（2 vCPU 机器，最快一次 194.7 已达标；**4 vCPU 目标机未验证**）；
分面是现在的最大单项（≈122 ms）；迁移回填是 50k 行 3.6 s 的全扫，大库升级窗口未测。

## 32. 写路径与重建路径的性能收口（2026-11-30 → 12-02）

五个提交、六份 ADR（0004–0009），全部是本轮性能工作的产物。**对运维有影响的只有两条**：
新增迁移 `0007`（降序索引，升级即自动应用）、以及环境变量 `YSMCLOSET_GROUP_HEAD_LIMIT`
**改名为** `YSMCLOSET_GROUP_HEAD_RATIO`（语义也变了，见下）。

### 32.1 灌库死锁（ADR 0004）——`fix`，无运维动作

灌 50k 基准库（4 写手 × 200 模型/事务）稳定在 2,600 模型处 1213 死锁，`WithTx` 三次重试全撞死。
根因不是事务太大，而是**词元表写放大**：`recomputeTerms` 无条件「整段删 + 整段插」，
而这段重写在词元根本没变的场合也在跑（只改标签/备注、`reindexTagModels`、名字没变的重扫）。
改成「读出现有 → 求差集 → 只写差集，相同则零写零锁」后，同一配置连跑 50k 两次全通
（249 秒，200 模型/秒）。顺带把事务重试从 3 次提到 **5 次 + 10 ms 抖动**（实测 960 事务：
3 次/无抖动有 1.67% 整事务失败，5 次/抖动 0 次，墙钟不变）。

### 32.2 分面并行与独立连接池（ADR 0005）——`perf`，新增 `YSMCLOSET_FACET_PARALLEL`

写后重建的最大单项是分面（267 ms / 68%）：25 批、每批 1000 个代表、每批一次覆盖索引点查，
批之间没有依赖却串行跑。切批**下沉到适配器**并并行（默认 4）：

- 分面段 **267 → 84 ms**；写后重建 395 → 197 ms（同日基线）；
- **独立分面连接池**（容量 = 并发上限）：并行批在调用方持有事务时发出，与事务池共用会成环
  （每个重建攥着一条事务连接、又都在等空闲连接）⇒ 连接池无超时 ⇒ **挂死**。
  用例把主池压到 1 条连接来钉住这个性质；
- `YSMCLOSET_FACET_PARALLEL`（默认 4，1 = 串行，与旧版逐字节相同）。

### 32.3 组头定序改降序索引（ADR 0006）——`perf`，**新增迁移 0007**

`ORDER BY updated_at DESC, id ASC` 是混合方向，`(is_group_head, updated_at, id, ...)` 是
`(ASC, ASC)` ⇒ 为了取 251 行而 filesort 25k 行（18.5–32.8 ms）。加 `(is_group_head,
updated_at DESC, id ASC, group_version_count)` 后 **0.33–0.47 ms**，写后重建 197 → 173 ms。

升级：`ysmcloset serve` 启动时自动应用，`ADD KEY IF NOT EXISTS` 幂等；50k 行建索引 < 1 s。

### 32.4 回退集上限：从绝对行数到比例制（ADR 0007/0008）——`fix`，**环境变量改名**

原上限是**绝对行数**（`YSMCLOSET_GROUP_HEAD_LIMIT`，默认 8192），而「不匹配行数 ≈ 受限比例 ×
模型数」随库线性增长 ⇒ **50 万模型 + 3% 不可读标签 = 15,000 行，每条请求永久退回现算**
（正确但慢 1.6–3 倍，且不报错）。同时把数字调大又会拖慢关键词请求（+82%）。

现在：

- 分支分两类：结构分支（状态/来源/受限标签）预算**随组数放大**；可剪枝分支（关键词/分面筛选）
  预算固定（现算能用同一索引剪枝，尽早退才对）；
- 两阶段：第一轮用「小 H」预算 8192 行、不查总组数（热路径零额外查询）；只有结构分支读满
  才付一次头数计数，把预算放大到 `组数+1`，再按**比例阈值**收口；
- **`YSMCLOSET_GROUP_HEAD_RATIO`**（百分比，默认 **50**）：需要补正的组超过总组数一半就退回现算。
  50% 的依据：占比 6% / 26% / 35% / 52% 时快路径相对现算的比值是 0.40 / 0.48 / 0.75 / 0.90
  ——阈值卡在优势消失前；
- **旧变量 `YSMCLOSET_GROUP_HEAD_LIMIT` 不再读取**，请改配 `YSMCLOSET_GROUP_HEAD_RATIO`；
- 新增 `HeadFallbackCount()`（`doctor` 之外的进程内计数，`ysmcloset-bench cachewatch` 会打印）
  ——「组头有没有真的生效」从此有信号，不必靠怀疑再量一次。

实测量级（50k×2，安静窗口）：3% 受限 174.6 ms、6% 209.5、15% 300.7、20% 350 量级、
30% 517.3（按设计退回现算）。

### 32.5 已知边界（本轮没做的）

- **50 万模型的绝对数字未测**：生成速度随表增长掉到 12 模型/秒（50 万需 11 小时）。
  规模不变性由机制与 `TestCorrectionPolicyIsScaleInvariant`（纯算术用例）保证，不是实测。
  若将来要验证，先看 `docs/compat/perf-baseline.md` §11.15 的说明。
- **受限标签很多的库**（>30% 模型带不可读标签）：按设计退回现算，写后首个请求 ≈517 ms。
  想压下去可以调大 `YSMCLOSET_GROUP_HEAD_RATIO`（实测到 52% 时快路径仍略快），但会稀释收益。
- **逐组补正那条 SQL 已到地板**（ADR 0009）：五种形状实测 104/116/98/106/120 ms，
  100 ms 就是 6,500 次索引探测本身（≈15 µs/组）；临时表、切块、覆盖索引都试过且更慢。

## §33 2026-12-03：独立评审修复轮（8 个提交）

一位独立评审把整个版本管理功能重读了一遍（持久化 / 应用层与安全 / 需求一致性与前端
三个不重叠的角度）。这一节只写**用户与运维能感知的**变化；技术决定见
[ADR 0010](../adr/0010-policy-write-version.md)、[ADR 0011](../adr/0011-migration-data-completeness.md)。

### 33.1 数据完整性

- **`ysmcloset migrate-from-sqlite` 不再丢版本组/备注/逐根同步开关**。此前 `model_groups` 整表、
  `models` 的 5 个组内列、`roots.filename_tags` 都不在映射里，迁移会"成功"却没有它们。
- **未映射的表/列默认让迁移失败**并逐项点名；确认可丢弃时加 `--allow-unmapped`
  （两个方向都有）。这是有意的摩擦：静默丢数据比迁移失败难查得多。
- 物化组头（`is_group_head` / `group_version_count`）改为迁移后在目标侧重算，并由校验
  断言"组头 == 现算"。新增运维入口：`mariadb.RecomputeGroupHeads` / `sqlite.RecomputeGroupHeads`。
- **迁移正文可重放**：`0002` 的 `ADD KEY` 补上 `IF NOT EXISTS`。此前"正文成功 + 版本记录
  失败"之后重启会重放正文、报 `1061 Duplicate key name`，服务**永久起不来**。

### 33.2 授权与审计

- **审核预览的两条管理路由此前恒 404**（用例层拿空模型 ID 查库）：管理员看不到待审资产，
  只能盲批；`previewAccess` 里"管理权不带来读取权"那条规则在生产路径上从未被执行。
  现在正常返回，并且**两条路由都**校验"revision 属于路径上的模型"（此前普通路由只靠
  `publishedRevisionId == rev` 隐含绑定）。
- **`PUT /admin/tag-policies/{tagId}` 的 `If-Match` 现在真的生效**（条件写 + 412）。
  此前契约写着 412、实现从不校验：两个管理员先后保存时，撤销授权会被陈旧页面静默回滚。
  响应里新增 `version`（微秒整数）供客户端拼 ETag——不能用 `updatedAt`，浏览器
  `Date` 只有毫秒精度。
- **登录限速补了第二层**（键只有远端地址，默认 12 次/分钟、突发 10）。此前唯一的桶键是
  「用户名|远端」，换一个用户名就得到满桶 ⇒ 单 IP 可用随机用户名无限调用登录，每次都付
  一次完整 Argon2id（m=64 MiB）。新环境变量：
  `YSMCLOSET_LOGIN_RATE` / `YSMCLOSET_LOGIN_BURST` / `YSMCLOSET_LOGIN_IP_RATE` / `YSMCLOSET_LOGIN_IP_BURST`
  （0 或不设 = 用默认值）。桶数量上限改为硬上限（满了拒绝新键，fail-closed）。
- **`HEAD /models/{id}/package` 现在返回 405**（`Allow: GET`）。此前 HEAD 会完整打包
  （大目录 = 数十秒 CPU + 一份临时 zip）却不写 `model.package_download` 审计——
  等于零痕迹地消耗资源。**如果有脚本用 HEAD 探活，请改成 GET**（或直接省掉探活）。

### 33.3 版本组与文件名同步

- **文件名同步不再吃掉版本组**：末尾版本词元（`模型_1.0.ysm` 的 `1.0`）此前会被建成
  custom 标签并被排序搬到名字前面（`1.0_模型`），下次扫描解析不出组键 ⇒ 一个模型的多版本
  被拆成多个独立模型。现在它不建标签、固定留在末尾。
- **重复版本号的响应不再区分"可见/不可见成员"**（此前 `409 CONFLICT` 就是"组里有个
  你看不见的成员占了这个号"的精确 1 bit）。统一为一个 409，错误串不含版本号。
- 已知残留（写进 ADR 0002 §B3）：**任何改名都会改变组键**（组键 = 显示名），单版本模型会
  留下空壳组、多版本模型若被改成不同名字会被拆开。缓解：人工分组（`group_locked`）与
  `ysmcloset backfill-groups`。

### 33.4 界面

- **轮盘第 2 页的点击此前全部失效**（面板传全局槽位号，状态机按页内下标取槽）：动画超过
  8 个的模型翻页后点什么都不播。已修；键盘路径本来是对的。
- **审核预览现在会加载贴图**。此前以"冻结契约没有审核资源路由"为由只渲染灰模，而后端
  路由与权限一直都在——而审核要判的恰恰是贴图缺失/串色/UV 错。
- 标签策略页保存时带 `If-Match`；收到 412 时提示"策略已被别人修改"，不再当成保存成功。

### 33.5 运维注意

- 迁移新增 `--allow-unmapped`；遇到它请**先看**报错里列出的表/列，再决定是否真的可以丢。
- 若曾在运行期调用 `SetFacetParallelism`，现在与查询并发安全（快照整体替换）。
- `HEAD` 不再能用来探活下载端点（见 33.2）。

## §34 2026-12-03：补齐"入库与编辑"两条产品主流程 + 三处接口缺半边

上一轮是修缺陷，这一轮补的是"后端全就绪、前端零调用方"的那一半产品。技术决定见
[ADR 0012](../adr/0012-cursor-round-trip-and-read-back.md)。

### 34.1 新增两个界面入口（之前只能用 curl）

- **来源目录**（管理员）：新建目录（路径 + 标签 + 是否信任）、三个开关（可信 / 文件名同步 /
  下载）、触发扫描并轮询到终态、文件名同步的**预演与二次确认应用**（这是唯一会重命名
  用户文件的操作，报告逐条列出原名/新名/结果）。
  路径是**服务端**文件系统上的路径：故意不提供路径浏览器，也不接受模型声明的路径。
- **显示名与标签**（编辑者，在详情页）：一次 PATCH 改显示名 + 加/删标签；受控标签（年龄分级）
  的移除按钮禁用并说明"只能经审核修改"；没有实际改动时不发请求（每保存一次都会推进
  `row_version`，让别人的 `If-Match` 失效）；412 = 并发保护生效，提示并刷新。
- **批量打标**（编辑者，在检索页）：行复选框 + 本页全选 + 加/删一个标签；每项带**选中
  那一刻**的 `rowVersion`；超过 100 项自动切批（服务端超限是整批 422）。

### 34.2 三处"接口缺半边"

- `GET /admin/reviews` 与 `GET /admin/audit` 之前接受 `cursor` 却**从不回传**续页游标：
  队列是最新优先、审计是最新在前，超过一页后更早的条目在界面上根本翻不到（审核队列看起来
  像"没人提交过"，审计事后追责断链）。现在满页响应带 `X-Next-Cursor`，两个页面都有
  "加载更早/加载更多"，并显示"已加载全部 N 条"。
- `PUT /admin/groups/{id}/members` 是整体替换，之前**没有读接口**：界面只有一个"逗号分隔的
  用户 ID"输入框，清空后保存就等于把该组的受限读取权限一次性撤光。新增
  `GET /admin/groups/{id}/members`，界面改为回显成员 + 移除时二次确认并点名。

### 34.3 两处规范要求

- **策略代次变化时释放已加载资产**（§4.2）：前端此前只把 `policyEpoch` 存起来打印。现在
  代次一变就弹说明、重取详情并**重建 3D 视图**（卸载即 dispose 纹理/几何）。
- **requestId 可观测**（§10）：错误横幅显示服务端给的请求 ID（可复制），不用再按时间窗捞日志。

### 34.4 文件名同步：标签名里的 `_` 不再自我复制

标签 `black_rock` 之前会原样写进文件名，下次扫描按 `_` 切成 `black` + `rock` 两个词元，
于是同步再建出两个标签、名字变成 `black_black_rock_rock`——每跑一次多两段，而报告项
仍显示"已补标签/已改名"。现在词元的规范形式把分隔符也归一成 `-`（`black-rock` 是单个
词元），并且"已有该词元"的判断也改用同一口径，往返稳定、二次同步零改动。

### 34.5 运维/API 注意

- 契约操作数 44 → 45（新增 `GET /admin/groups/{id}/members`）。
- `ReviewItem` 多了 `updatedAt`（队列排序键，不等于 `submittedAt`）。
- 详情页从检索返回时**保留**关键词、分面与已加载的多页（检索页改为常驻挂载）。
- 标签变更后的派生改名不再继承请求上下文：客户端断开不会让"库里标签已改、文件名没改"
  的偏斜留下来（独立 5 s 期限）。

## §35 2026-12-04：调试轮（fuzz + 复现）

这一轮没有加功能，全部时间用在"找真 bug 并复现"。手段是可执行的：给四个纯函数/边界
加 fuzz 目标，再对两个已怀疑的故障做端到端复现。

### 35.1 一个 GBK 文件名会让**整根目录**扫不进去（已修，已复现）

复现步骤（修复前）：根目录里放一个 GBK 编码的文件名（`初音` 在 GBK 下是
`0xb3 0xf5 0xd2 0xf4`，在 UTF-8 下非法），扫描作业直接 `failed`：

```
mariadb: upsert source: Error 1366 (22007): Incorrect string value:
  '\xB3\xF5\xD2\xF4_2...' for column `sources`.`rel_path`
```

危害不是"那个文件进不来"，而是**整笔扫描事务回滚**：`sources=0`，同目录下合法文件
一条都进不了库，用户看到的是驱动层的字节转义报错。中文用户从老站点下载的 GBK 命名
资源并不罕见。

修法（在**表示能力的边界**上，不是症状）：

- 扫描器拒绝非 UTF-8 的条目名（`DiagNameNotUTF8`），逐条跳过并**用字节转义点出文件名**
  （`\xb3\xf5...`；若折成 U+FFFD，多个不同的 GBK 名字会变得一模一样，运维根本找不到是哪个）；
- 这种跳过**不**降级 `complete`：目录里每一条我们都看到了，只是有一条表示不了；降级会让
  该根永远不再把已删来源标成 missing；
- 纵深防御：`modelversion.Parse` 对非法 UTF-8 返回"无版本、无组键"（此前
  `widthNormalize` 会把非法字节折成 U+FFFD，**不同**的 GBK 名字因此可能折成同一个组键、
  被误并成"同一模型的两个版本"——SQLite 后端可复现）；`filenametags.Parse` 直接判非法。

验证：`TestScanSurvivesNonUTF8Filename`（真库真 HTTP；变异验证：把两处校验都绕过后，
用例以**一模一样的 1366 报错**失败）、`TestScanSkipsNamesThatAreNotUTF8`、
`TestValidNameRejectsInvalidUTF8`、两个解析器的 `TestParseRejectsInvalidUTF8`。

### 35.2 If-Match 接受过"本服务从未签发过"的 ETag（已收紧）

fuzz 发现 `"m-mdl-1-007"` 能被解析成版本 7：数值相等就算匹配。强 ETag 的语义是按字节
比较，"客户端必须原样回传"这条纪律因此被悄悄放宽（将来若在 ETag 里编入分片/变体信息，
这种宽容会静默放行错误的前置条件）。现在只接受**规范形式**（无前导零），其余一律 412。

### 35.3 fuzz 落地的目标（常驻）

`FuzzParse`（版本解析：不 panic、非法 UTF-8 不产生分组凭据、分解可复现）、
`FuzzParseBuild`（文件名往返：词元不含分隔符、`Build→Parse→Build` 幂等）、
`FuzzCodecDecode`（游标：敌意输入只回 `CURSOR_STALE`，合法往返精确）、
`FuzzParseIfMatch`（If-Match：非法必 412，成功必能重建原串）、
`FuzzParserParse`（检索语法：错误一律是带字段名的校验错误）、
`FuzzLoadModelGeometry` / `FuzzLoadModelAnimation`（解码：geometry/animation 的每个字节）、
`FuzzNormalizePipeline`（**端到端**：解析 → IR 归一的组合，两侧上限的接缝在这里）、
`FuzzSafeRelPath`（zip 条目路径：**接受即安全**——不含 `..`、不是绝对路径、与根拼接后
逃不出去，覆盖 zip-slip 的所有变体）。

累计执行约 550 万次输入：除 35.2 外没有别的失败。日常 `go test ./...` 只跑种子语料，
耗时无感。

### 35.4 顺带验证"没有中招"的三处（结论也是证据）

- **zip bomb**：压缩包条目在解压**前**就按头部的 `UncompressedSize64` 与聚合上限
  `MaxExtractBytes`（1 GiB）拦，实际读取再用 `io.LimitReader(MaxEntryBytes+1)`（128 MiB）
  兜底，且只按**已知文件名**读（geometry/animation/texture/manifest），未列出的条目根本
  不解压。→ 单个恶意包最多让一个条目解到 128 MiB，不会扩散成"小包解出几百 GB"。
- **SSE 撤权**：订阅前用 Cookie 重新换主体，心跳（默认 15 s）时重新校验账户启用状态与
  策略代次，任一变化即关流；作业级订阅且只要管理员。→ 撤销后最多再推一个心跳周期的旧流
  （设计已声明），不会无限推送。
- **嵌套压缩包 / zip-slip**：`zip.NewReader` 全包只有一处调用（只打开快照本身），
  包内的 `.zip` 不会被递归解压 ⇒ 不存在嵌套炸弹；条目路径全部经 `safeRelPath` 规范化，
  1.1M 次 fuzz 没有出现一次"接受后能逃出根"的输入。
- **测试顺序无关性**：`go test ./internal/... ./tests/... -shuffle=on` 全绿；
  最快的六个包 `-count=3`、acceptance `-count=2` 全绿（上一轮修的 10 s 作业等待
  是当时唯一的 flake）。

### 35.5 已知限制（这轮没改）

- **作业没有独立超时**：解码一个"合法但巨大"的包会一直占着 worker（租约会续期），
  期间其它扫描/入库排队。要修需要先定"多久算异常"与"超时后如何重排"，属于产品决定。
- `NAME_NOT_UTF8` 诊断受 `maxDiagnostics`（64 条）截断：一个目录里有上百个 GBK 名字时
  只列前 63 个 + 一条 `DIAGNOSTICS_TRUNCATED`。运维按第一次报告改名后重扫即可推进。

### 35.6 一个**不是** bug 的发现（写进用例以免下次重查）

`modelversion.Parse` 只剥**一个**末尾版本词元，所以 `Parse("0 v0 v0")` 的 Title `"0 v0"`
再解析还会得到 `v0`。这曾被 fuzz 判为"不幂等"，但生产上没有把 Title 再解析的路径，
且 filename-sync 重建文件名时正是"Title + `_` + Label"，分解可复现（`FuzzParse` 现在钉的是
这条更强的性质）。把它当成 bug 去"修"会改变真实用户的组键，属于误伤。

## §36 2026-12-06：浏览器侧 IR 校验补父子环；单作业上限

### 36.1 浏览器侧 IR 校验漏掉一整类"会破坏渲染循环"的形状（已补）

`viewer/ir.ts` 的职责是"在渲染前拒绝病态 IR，不信任服务端"（自建部署、老版本、反代
篡改都在威胁模型里）。它校验了骨骼 id/pivot，却**没校验父子关系**：

- **悬空 `parentId`**：骨骼被静默挂到根，层级悄悄错了（用户只看到"模型歪了"，没人会
  想到是 IR 错了）；
- **自引用 / 环**：渲染器按 `parentId` 挂节点，而 three.js 的 `Object3D.add` 只挡
  "把自己加给自己"，挡不住 A→B→C→A —— 环会进到 `updateMatrixWorld` 的递归里，
  浏览器给的是 RangeError（栈溢出），viewer 永远停在"加载中"。

现在两遍校验：先收 id 与 pivot，再查 parentId 是否指向已知骨骼、并沿父链检测环
（步数超过骨骼总数即为环，不需要额外内存，也不会误伤深链）。5 条用例、变异验证过
（关掉环检测后正好是环相关用例失败）。

### 36.2 单作业上限（`YSMCLOSET_JOB_TIMEOUT`，默认 30m）

队列在单进程里是**一个** worker 串行执行；一条"合法但巨大"的输入（例如 512 MiB 的包）
会长时间占住它，而心跳一直续租 —— 别的 worker 也抢不走，扫描与入库一起排队（队头阻塞）。

现在每个作业有独立上限：到点用**合作式**取消中止，按 `quota` 类失败并**不**自动重排
（输入本身决定了它会再超时一次，重排只会把队头再堵一个周期）。错误文案点名上限并提示
`YSMCLOSET_JOB_TIMEOUT`；`ysmcloset doctor` 新增 `jobTimeout` 一栏。

- 写法：`30s` / `10m` / 纯秒数 `600`；`0`/`off`/`none` = 不设上限；
- **非法值回落默认 30m**（一个手误不该把队列变成无上限）；
- 若你的合法扫描确实超过 30 分钟，请调大它——判据是"这条作业值不值得占着队列那么久"。

## §37 2026-12-06：仅大小写改名不再自锁（Windows）

`renameSource` 的目标冲突检查用的是 `os.Stat(目标)`：在**大小写不敏感**的文件系统
（Windows NTFS 默认）上，"把 `AA_BB` 规范化成 `aa_bb`"这一步里 `Stat("aa_bb")` 命中的
正是**源文件自己**，于是永远报 `TARGET_EXISTS`——用户看到"目标文件名已存在"却在目录里
找不到任何冲突文件，而这个文件从此再也无法被同步（文件名规范化对它永久失效）。

现在用 `os.SameFile` 判断"目标是不是同一份文件"：是同一份才允许这次改名，其余情况照旧
一律拒绝、绝不覆盖。判定抽成了纯函数 `renameTargetAllowed`，四条分支各有用例（目标不存在 /
目标就是源自己 / 目标是别的文件 / 检查目标时出错），其中"目标就是源自己"用**硬链接**在
Linux 上构造出同 inode 的形状——Windows 上才出现的那个形状因此有了可执行的回归。

已知残窗（未改）：`Lstat(目标)` 与 `os.Rename` 之间若第三方**恰好**在该瞬间创建了目标，
POSIX 的 `rename(2)` 会原子地把它替换掉。这个窗口需要"人工在磁盘上操作"与"同步"撞车
（同步本身有按根互斥锁），概率极低；彻底关闭需要 `renameat2(RENAME_NOREPLACE)`
（Linux-only 系统调用），代价大于收益，记在这里。

## §38 2026-12-06：账户列表也能翻页；坏游标不再静默回首页

- `GET /admin/users` 与审核队列、审计同构：接受 `cursor` 却从不回传续页游标。界面只能
  显示第一页、而且**没有任何"还有更多"的提示**——账户较多的部署里，后创建的管理员在
  界面上根本不存在（用户只会以为"没建成功"，然后在命令行再建一个同名账户）。
  现在满页响应带 `X-Next-Cursor`（本页最后一个账户 ID），账户页有"加载更多"并显示
  "已加载全部 N 个账户"。
- 顺带修掉一个 write-up 里没有的同类缺陷：**坏游标会静默返回第一页**。
  `WHERE id > ?` 对不存在的 ID 没有任何约束效果，于是随便写一个游标就能拿到首页——
  客户端因此会"翻页翻回第一页"并无限循环，或者把同一批账户重复追加两遍。
  现在非空游标必须指向真实账户，否则 `ErrNotFound`（对外 404），与审计/审核队列
  同一裁决。
- `ADR 0012` 的"未做"里那条（`GET /admin/users` 不翻页）已随之作废。

## §39 2026-12-06：预览支持逐时间跳转（规格 §6 的最后一项）

规格 §6 要求"支持暂停、**逐时间跳转**、速度、循环和停在末帧"。此前只有播放/暂停/停止/
速度——审核要判"某一帧的姿势对不对"时做不到。

现在详情页/审核页的预览多了一行 **播放位置**：

- 拖动滑杆即 `seek`，**暂停时也生效**（`applyClipPose` 立刻摆出该时刻的姿势）；
- 读数显示 `当前 / 总长 秒`，同时是"停在末帧"的可观测证据（`hold` 模式到点后 time ≈ duration）；
- 滑杆的 `value` 与文案都由纯函数 `clampPosition` / `formatPosition` 算（时间夹在
  `[0, duration]`，非法值一律 0）——越界的 `value` 会让浏览器把滑杆画在最右端，看起来像"卡住"；
- 播放头按 10 Hz 轮询 `Viewer.currentTime()`，**值不变时不 setState**（否则整个面板含
  材质下拉/轮盘每秒重渲 10 次）；后台标签页被节流也只影响顺滑度，不影响正确性；
- 动画下拉里补上时长；轮盘点播现在也会同步"动画"下拉与滑杆（此前界面说"未选择"、
  滑杆是灰的，而模型其实已经在播了）。

### 39.1 音频：为什么这一项不能在界面里补（写清契约边界）

规格 §6 还要求"音频默认静音、用户主动开启"。查证后确认**这不是 UI 缺口**：

- 预览 IR 的资源白名单是 `mediaType: { enum: ["image/png", "image/jpeg"] }`
  （`api/preview-ir.schema.json`），客户端 `ir.ts` 同样只接受这两种；
- 也就是说音频资源**不会被传输**，`sound` 事件在浏览器里永远播不出来。

要做真播放，必须先改契约（新增 audio mediaType + 传输 + 大小/时长上限 + 解码管线 +
浏览器侧白名单），属于 schema 变更而不是界面工作。在此之前，界面不再**静默忽略**：
模型里声明了音频事件时，预览会明说"声明了 N 个音频事件，本版不播放"，并解释是契约边界。

## §40 2026-12-11：检索读路径不再重复推导"可见代表集合"（冷路径 2.6–15×）

一次检索要三样东西：列表页、总数、分面。三者的定义都落在同一份"可见代表集合"上，但实现上
它被各自推导了 **三遍**（列表走物化组头，分面与联想仍各自跑一遍 `collapsedGroupsSQL`）。
50k 模型实测：一次收敛 407 ms、分面 542 ms、联想 596 ms —— 而物化代表集合只要 30 ms。

改动（ADR 0013）：

- **分面**：改用代表 id 单遍聚合（`facetsFromRepresentatives` → `FacetCountsForModels` →
  `MergeFacetCounts`），与 app 层 `facetsFor` 同一形状。542 → 108 ms。只在"无关键词、
  无筛选"时启用——关键词查询下可见集本来就小，硬套单遍反而把 `kw_*` 从 62 拖到 82 ms
  （实测，已按此收窄）。
- **联想**：改为"可见头 + 被挡头的组代表"，并且只补正**前缀命中的标签挂在其中的组**
  （先用一条轻查询收窄：735 组 → 命中组）。596 → 40 ms，且扫描量与库规模脱钩。
  数字口径不变——`TestSuggestMaterializedMatchesCollapsed` 拿现算当预言机逐字段比较。
- `ysmcloset-bench run` 每用例新增 `退现算=N`（物化路径是否静默退回现算）；新增 `ysmcloset-bench sql`
  （跑一条只读 SQL 并给耗时，替代本机跑不起来的 mysql 客户端）与 `-cpuprofile/-memprofile`；
  新增 `BenchmarkSearchVisible50k` / `BenchmarkFacets50k`。

**没有做到 100×，也没有假装做到**：精确分面的地板是 47 ms（扫 256,561 条 `model_tags`
的纯索引扫描），联想前缀计数的地板是 15.8 ms（四跳、1.5k 命中行，`NOT IN`/`NOT EXISTS`
同价）。要进 10 ms 只能预计算计数，而计数依赖主体可见性 ⇒ 全局预计算不精确、按主体预计算
是另一套物化与漂移检测，收益只落在"每代次首个请求"。判断与数字都在 ADR 0013 / perf-baseline §12。
