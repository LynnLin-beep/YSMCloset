# YSM Model Manager：技术设计与开发计划

日期：2026-11-18｜状态：设计候选稿，供审阅｜范围：独立本地模型管理器，不是 Minecraft 模组

> **变更记录（2026-11-20）**：存储后端已由 SQLite 改为 **MariaDB**，FTS5 检索改为应用侧词元表。
> 决策与后果见 [`docs/adr/0001-storage-mariadb.md`](../../adr/0001-storage-mariadb.md)。本文件中
> §2「SQLite（modernc.org/sqlite）」、§4.1「FTS5」与 §5.3「SQLite 一致性快照」的措辞已被该 ADR 取代，
> 其余设计（权限模型、扫描、IR、HTTP 契约）不变。

## 1. 产品目标与范围

一个站点只管理**一个共享模型库**，但可索引多个管理员配置的本地根目录。Windows 和 Linux 桌面与无头 Linux 使用相同的 Web UI 和服务；单人使用也走同一权限模型。管理器默认只读原始资产，标签和审核记录写入自己的数据库，不回写模型包。

| 使用者 | 核心流程 |
|---|---|
| 浏览者 | 登录 → 关键词或作者／作品／角色／年龄分级／自定义标签筛选 → 打开详情 → 旋转缩放、切换可用贴图、试播轮盘动画 |
| 编辑者 | 在可见模型中维护显示名和普通标签、批量打标；高风险变更提交管理员审核 |
| 管理员 | 配置来源目录、扫描、审核新模型及变更、管理账户和组、设置标签策略、查看受控审计与兼容诊断 |

“模型格式 all”是兼容目标，不是“所有文件都能完整播放”的承诺。各代 `.ysm`、模型目录和普通 ZIP 可登记；预览按容器、内部版本及功能分别验收。无法解析的候选模型仍能打标签和检索；普通无关文件不是模型。首版不做游戏联机、模型编辑、解包导出、原包下载、公共分享、写回源目录、集群和服务端 3D 渲染。浏览器已获得的预览数据无法被收回，不将 Web 预览宣传为 DRM。

## 2. 架构与部署

| 方案 | 利弊 | 决策 |
|---|---|---|
| Go Web 服务 + SQLite + 浏览器渲染 | 一套界面覆盖三个目标环境；运维简单；单实例写入上限 | 采用 |
| Tauri 原生壳 + 独立远程服务 | 本地集成更深；增加打包、远程登录及版本兼容成本 | 若桌面体验成为瓶颈，再加薄启动器 |
| PostgreSQL + 专用队列 + 多实例 | 扩容和并行写入更强；首版部署、权限和故障恢复成本高 | 不做；根据负载基线再决策 |

- 后端：Go、`net/http`、SQLite（候选 `modernc.org/sqlite`，M0 验证 FTS5、WAL 和三目标构建）；同进程提供 API 与嵌入式前端。数据库、队列及授权状态由单实例持有，数据库不得放在 SMB/NFS。任务协调用 DB 持久化；解码由受约束的本地工作进程执行，不访问数据库。
- 前端：TypeScript、React、Vite、Three.js（WebGL2）。SSE 仅作作业状态刷新，轮询可替代。浏览器无 WebGL2 时保留检索与详情，展示已有的授权缩略图或占位图；无 GPU 的服务器仍正常工作。缩略图不是首版发布依赖。
- 桌面：发行 ZIP/tar 包含服务及 worker，`ymm serve --open` 只监听 loopback 并打开系统浏览器。源目录以运行账号的文件权限为准。
- 无头：Linux systemd 或 OCI 容器，非特权用户，模型目录只读挂载，数据目录持久化。默认 loopback，通过同机 HTTPS 反代或 SSH 隧道访问；容器可在隔离网络监听，由反代作为唯一入口。反代精确配置可信代理与外部 Origin。初始管理员由本地 CLI 生成一次性初始化口令，不开放匿名注册、不设默认密码。健康检查只返回最小状态。
- 平台验收目标：Windows 11 x64、Linux x64 桌面、Linux x64 无桌面（systemd 和容器）；Linux arm64 是追加矩阵项，不在首版承诺内。无需安装 Minecraft、Java 或 X11。

```text
浏览器 ── 同源 HTTP(S) ── 应用服务 ── SQLite / FTS5 / 持久任务
                              │
                              ├── 策略判定 → 目录、检索、资源、审计
                              ├── 扫描协调器 → 只读来源目录
                              └── 解析 worker → 暂存 → 校验发布 → 私有预览缓存
浏览器 ← 已授权的 IR / 预览资源；浏览器执行场景构建与动画运行时
```

## 3. 目录结构

以下为拟建目录，当前只交付设计，不创建应用骨架。

```text
cmd/
  ymm/                  # serve、scan、doctor、backup、restore、用户初始化
  ymm-worker/           # 独立解析入口；不监听网络
internal/
  platform/             # 文件句柄、进程限制、Windows / Linux 差异
  identity/             # 用户、组、密码与会话
  policy/               # 查询可见集、资源判定、管理操作授权
  catalog/              # 模型、来源、标签、审核、审计
  search/               # FTS、CJK 字面搜索、分面和游标
  scanner/              # 路径遍历、变更检测、全量对账
  formats/              # adapter registry、plain_dir、plain_zip、ysm_probe
  preview/              # IR 标准化、校验、私有缓存、资源映射
  jobs/                 # 租约、重试、去重、恢复与取消
  app/                  # 应用用例；事务、事件及适配器编排
  httpapi/              # REST/SSE、认证中间件、DTO 和错误映射
  persistence/sqlite/   # repository、迁移和查询构造
api/                    # openapi.yaml、preview-ir.schema.json、worker 协议
web/src/
  pages/                # 检索、详情、审核、用户及策略
  features/{library,tags,review,accounts}/
  viewer/{scene,geometry,animation,roulette,molang}/
  api/                  # 由 OpenAPI 生成客户端；不复制权限规则
configs/                # 默认限制和示例配置；不放用户凭据
packaging/               # Windows 发布包、systemd、OCI、反代样例
fixtures/{synthetic,licensed,golden}/
tests/{contract,integration,e2e,perf}/
docs/{adr,compat,operations,superpowers}/
```

依赖方向：`httpapi/CLI → app → catalog/policy/search/jobs/preview`；SQLite 实现仓储端口，worker 只依赖格式适配器与 IR。UI 不读库表；任何入口（包括 CLI）不得绕过应用用例执行用户可见查询。仅本机运维 CLI 可做备份/恢复等系统级操作。

## 4. 数据、搜索与权限

### 4.1 数据和索引

| 表 | 关键字段／约束 |
|---|---|
| `roots`、`sources` | 根 ID；`(root_id, rel_path)` 唯一；文件身份提示、输入代次、指纹、最后扫描代次、状态。路径不是模型 ID。 |
| `models`、`model_revisions` | 不透明模型 ID、已审版本、候选版本、`row_version`、状态；版本含输入摘要、格式线、探测证据、能力及诊断。首版一来源一模型，不自动合并标签和 ACL。 |
| `tags`、`tag_aliases`、`model_tags` | 标签类型 `author/work/character/rating/custom`；同类型规范名唯一；同类型别名不可指向不同标签。作者可多值；作品与角色可多值并可记录关联；发布时仅一个年龄分级。 |
| `users`、`groups`、`memberships`、`sessions` | 用户单一角色，多用户组；会话存随机令牌的摘要及期限。 |
| `tag_policies`、`tag_policy_groups` | 每个受限标签允许一组或多组；同一标签满足其中任意组，跨标签必须全部满足；空允许集合即任何人都不可读。其他条件已满足时，无策略标签不增加限制。 |
| `preview_artifacts`、`jobs`、`audit_events` | 衍生物与模型版本绑定；队列记录租约；审计记录操作者、动作、对象 ID 和最少必要信息。 |

年龄分级是管理员可维护的受控词表，不自动推断用户年龄，也不信任导入声明。缺失分级的新模型留在待审队列；模型元数据仅作为建议。可将成人向分级设为受限标签，再明确授权可信用户组。用户无权自行改组或年龄分级。

名称保留原文；检索键做 NFKC、Unicode case fold 和空白归一。首版用 FTS5 做词前缀检索，中文、日文及短词走规范化字面子串分支；词法由服务解析，SQL 参数绑定，限制关键词长度和筛选条件数。同一类型多选为 OR，类型间为 AND；自定义标签同一分面也为 OR。分面计数保留其他分面筛选与关键词，忽略自身分面筛选；模型、联想词和分面数一律从当前用户可见集合计算。稳定排序 `updated_at DESC, model_id ASC`；游标绑定筛选条件和用户，包含目录及策略代次，变化后返回 `CURSOR_STALE` 并重新查询。

### 4.2 授权规则与防泄漏

```text
可读(u,m) = 已认证且账户有效 AND 已发布且来源当前有效
            AND 对模型每个受限标签 t：用户组 ∩ t 的允许组 ≠ ∅
可编辑普通字段 = 可读 AND 角色为 editor/admin AND 不改变受控标签
审核与策略管理 = admin；管理权限本身不授予受限资产读取权限
```

- 新来源进入待审；内容变化或来源失效时停止发布旧预览，重新审核后切换到新版本。管理员审核页是独立管理面：可看待审元数据及操作所需字段（若模型已有受限标签，仍需相应组；无权限时仅显示不透明任务 ID 和状态）。待审资产只允许有相应组的管理员通过专用审核资源路由读取。无分级、无已验证来源的候选先评定分级再授权预览。管理员可管理全局标签定义和组，但不经数据接口批量读取受限资产。策略、成员和角色变更写审计；访问控制针对浏览者和编辑者，不防有权重配策略的恶意管理员。管理员需要先经显式策略或组变更才能看到原本不可见的模型，不能用管理路由直接绕过。
- 策略变更、标签增删、分级、发布及索引更新在同一事务提交；编辑受控标签或修改其别名/合并关系只允许管理员审核操作。批量编辑原子成功或失败；`If-Match` 阻止并发覆盖。管理员修改标签策略前先显示受影响模型数（仅显示其有权读取的部分），禁止删除仍被模型引用的受限标签。
- 列表、详情、搜索计数、自动补全、SSE 订阅和资源必须经过服务器统一判定。不可见资源与不存在资源统一 `404`；无角色权限的一般操作返回 `403`。资源路由使用模型 ID、版本和不透明资源 ID，不能用哈希猜测或跨模型引用；每次请求重新检查授权。禁用公共 CDN/缓存：`Cache-Control: private, no-store`；不预取不可见资产。切换会话或收到策略代次变化时前端释放已加载纹理、动画、音频和 URL；已传输的数据仍不可撤回。
- 会话 Cookie 设置 `HttpOnly`、`SameSite=Lax`，生产 HTTPS 使用 `Secure`；仅 loopback 明文模式例外。写请求验证 CSRF token 与 Origin；登录限速，密码使用 Argon2id 并随硬件校准。前端对模型文字按纯文本渲染，CSP 限制脚本和资源来源，不加载模型报出的远程 URL。审计写入不含 token、完整本机路径、资产正文或敏感预览。运维能直接访问源数据目录，其权限由操作系统另行管理。

## 5. 扫描、解析和兼容矩阵

### 5.1 流程与失败降级

1. 管理员配置可信根目录；初次全量扫描，后续 watcher 作为提示并周期全量对账。按根加锁；只有扫描完整成功才能对未见来源标记 `missing`。包目录命中结构后不对其子资产重复登记。目录移动只在同根且文件 ID／唯一指纹提供无歧义证据时保留模型 ID，否则创建待审来源并保留旧记录；绝不因重复内容自动继承标签或权限。
2. 快速比较类型、大小、mtime；发现变化后生成输入版本，用包 SHA-256 或按规范相对路径排序的目录条目摘要。解析前后检查输入快照；版本已变则丢弃结果并重排。watcher 溢出和网络挂载断连安排对账；临时不可读取不等于删除。
3. 按实际签名和结构依次探测；扩展名只是候选线索。探测返回 `family/version?/confidence/evidence`，不猜缺失版本，不把未知新版本当损坏。`Decode` 仅对允许的读取能力启动沙箱工作进程，然后将结果正规化、校验并原子登记资源索引。环境不支持沙箱或许可不明时仅探测可公开信息。
4. 持久队列状态 `queued/running/succeeded/failed/canceled`；键 `(source_id,generation,adapter_version,ir_version)` 去重；租约过期可重领，发布按代次 CAS，不重复发布。暂态错误最多重试三次；不支持、损坏、超配额不自动重复；升级适配器后可重新入队。模型能力字段分别报告 `indexed/static/wheel`；`partial` 带诊断，不把局部错误隐藏为成功。

### 5.2 目标兼容范围（均待本项目样本验收）

| 输入 | 索引策略 | 静态和轮盘目标 |
|---|---|---|
| 明文目录（旧版、现代清单） | 路径/结构/声明元数据 | 首批支持；几何/骨骼/贴图先于轮盘，旧版与新版分别验收 |
| 普通 ZIP（支持平铺或一层单包装目录） | 先验证容器清单及包根；多候选根返回 `AMBIGUOUS_ROOT` | 与目录共享解析管道；其他压缩容器只有通过格式扩展和样本验收才新增承诺 |
| `.ysm` V1、V2 | 保留文件属性，若可确认则记录家族 | 经许可审核的授权读取接口或作者提供的预览资产；否则仅索引 |
| `.ysm` V3 | 矩阵按 `<4`、`4–15`、`16–25`、`26–31`、`≥32` 分桶，另列 `version_unknown`；每桶记录具体样本版本 | 同上；不能从社区 README 的重叠区间推断整个区间已支持 |
| 官方后续格式／未知包 | 对明确候选登记 `unknown`，保留公开元数据及来源证据 | 上游标准冻结或样本通过后追加适配器；默认仅索引 |
| 破损或超限候选 | 保留文件记录与错误码独立显示 | 不发布半写入资产；若只有个别动画出错可单独禁用该槽 |

经授权的伴随预览由管理员把明文模型绑定到原包的确切摘要和版本，作为独立来源验权并共同审核；原包内容变化令绑定失效。项目不提供保护绕过、密钥处理或解包恢复流程。不能从作品名、同目录文件名或相似骨架推断授权绑定。

### 5.3 不可信输入与缓存

- 根解析以受信目录句柄为锚；拒绝目录逃逸、符号链接、junction/reparse 转跳、UNC/绝对路径、条目穿越和规范化冲突（包含大小写）。限制 ZIP 项数和实际解压量，不递归解开嵌套归档；校验长度、数据类型和索引边界。模型不接受任意脚本、网络访问或系统路径引用。
- 建议起始上限：目录深 16、ZIP 10,000 项、单包输入 512 MiB、实际解压 1 GiB、单项 128 MiB、解码纹理 4096²/张且总像素 ≤ 64M、骨骼 1024、单 worker 512 MiB/30 秒、默认 2 个 worker。逐层校验，达到上限有明确诊断；M0 样本校准，不做无界回退。首版优先 PNG/JPEG；WebP、AVIF 由平台和合法样本验证后分列，动画贴图不自动支持。
- worker 默认无外部网络；仅授予输入快照和专用暂存目录，限制进程树、内存和时间。Linux 验证 systemd/容器沙箱；Windows 验证受限身份和 Job Object（后者只约束资源，不等同于文件与网络隔离）。达不到目标隔离时停用该不可信解析路径。信任边界由服务端重新验证 worker 输出。
- 私有缓存键由输入摘要、adapter/IR 版本、预览参数计算；先写同卷暂存并校验，再原子移动、最后事务登记；未登记文件不可获取。发布视图只引用完成态；后台回收孤儿和过期资源，不回收正在读取的文件。不将用户可访问 URL 设计为可直接命中全局对象哈希。备份使用 SQLite 一致性快照和配置/标签；预览缓存可重建，源模型由运维另备。恢复时对账源目录、失效旧会话并重新校验绑定。

## 6. 预览 IR 与轮盘

`ModelIR v1` 是服务与浏览器共同校验的模型契约。校验 JSON Schema 后再检查骨骼拓扑、唯一 ID、资源引用、数值有限和范围。统一右手坐标、Y 向上、16 个模型单位转 1 个显示单位，角度弧度、时间秒；适配器负责原坐标/pivot/轴变换，旋转顺序和 UV 镜像用 golden 锁定。需要保留 MoLang 表达式时只传受限 AST，不通过 JS `eval`。

```ts
// 设计契约：实际 JSON Schema 为 M0 产物
interface ModelIR {
  schema: 'ymm.preview/1'; modelId: string; revisionId: string;
  scene: { skeletons: Skeleton[]; meshes: Mesh[]; materials: Material[] };
  resources: { id: string; mediaType: string; size: number }[];
  clips: { id: string; durationSec: number; loop: 'once' | 'loop' | 'hold';
           tracks: BoneTrack[]; events: PreviewEvent[] }[];
  roulette: { rootId: string; menus: Menu[] } | null;
  warnings: { code: string; scopeId?: string }[];
}
type WheelAction =
  | { kind: 'play'; clipId: string }
  | { kind: 'submenu'; menuId: string }
  | { kind: 'back' }
  | { kind: 'setting'; settingId: string; valueType: 'bool' | 'number'; min?: number; max?: number }
  | { kind: 'unsupported'; reasonCode: string };
```

- `Skeleton` 包含骨骼 ID、父 ID、bind pose/pivot；`Mesh` 保留骨骼归属、三角面和 UV；`Material` 指向资源和透明模式；`BoneTrack` 指到骨骼、位置/旋转/缩放关键帧，保留曲线类型；`Menu` 按源顺序列标签和 `WheelAction`。首版纹理变体按实际索引切换，视角支持旋转、缩放、重置及自动取景；切换模型释放旧 GPU 资源。
- 旧版从可验证的 extra 动画条目及其顺序生成菜单。新版读取清单的 `extra_animation`，关联 `extra_animation_classify`、`extra_animation_buttons` 与相应动画集合，处理 `#return`、无效引用和菜单深度；不能把普通 idle、选择界面 `preview_animation` 或所有 clips 当成轮盘项目。配置按钮只改预览局部状态；对未知控件保留禁用槽，给出原因。每页有限槽数，键盘可访问列表始终可用。
- 点击动作从 `t=0` 开始，默认在单一轮盘层上替换之前的动作；支持暂停、逐时间跳转、速度、循环和停在末帧。静态预览不加载 Minecraft 的默认动画；无外部游戏状态时不模拟移动打断。提供确定性的 `preview idle` 查询上下文；未支持的游戏变量、控制器状态或兼容模组事件标记 `partial` 或禁用该动作，不静默伪装。后续实现受限表达式与控制器子集，设 AST/步数限制；音频默认静音、用户主动开启，并与播放头同步，模型切换立即停止。
- 对照公开文档和有许可的样本，捕获固定时间点骨骼变换及轮盘连线，必要时用相同样本和声明的游戏版本作为人工对照；避免把同一解析器的输出当作独立正确性依据。

## 7. 模块接口与 HTTP 契约

### 7.1 进程内接口和 worker 边界

下列为接口签名草图；`ctx` 含取消/超时；主体只来自认证中间件，不能由请求体指定。

| 模块 | 主要接口 | 输入、输出及不变量 |
|---|---|---|
| `scanner` | `Reconcile(ctx, RootID, Mode) → ScanReport` | 输出候选、缺失和错误计数；成功的完整对账才更新缺失状态，不解析资产。 |
| `formats` | `Probe(ctx, BoundedSource) → FormatMatch`；`Decode(ctx, SourceSnapshot, Limits) → DecodeResult` | 探测可表达未知；解码返回中间模型、资源清单和结构化诊断，不接收任意目标路径。 |
| `preview` | `Normalize(ctx, DecodeResult) → ModelIR`；`Publish(ctx, ModelRevisionID, ExpectedGeneration, ValidatedBundle) → ArtifactSet` | 版本和快照不符即拒绝；全量 IR 校验后才登记。 |
| `policy` | `VisibleModels(ctx, Principal, ReadScope) → VisibilityScope`；`Check(ctx, Principal, Action, ResourceRef) → Decision` | 查询谓词与单条判定共享规则、同一读事务快照；无判定即拒绝。 |
| `search` | `Search(ctx, VisibilityScope, Query) → SearchPage` | 返回 `items/facets/nextCursor/policyEpoch`；禁止接受未构造的可见集。 |
| `catalog` | `PatchMetadata(ctx, Principal, ModelID, Version, Patch) → ModelSummary`；`Review(ctx, Principal, RevisionID, Version, Decision) → ModelSummary` | 普通字段改动与审查走独立用例；模型与索引事务更新。 |
| `jobs` | `Enqueue(ctx, JobSpec) → JobID`；`Claim/Renew/Finish(ctx, Lease)` | 作业幂等、可恢复、旧租约不得完成任务。 |

worker 使用版本化 stdin/stdout JSON 控制消息（日志只走 stderr）：`requestId, protocolVersion, operation, snapshotHandle, limits → status, manifest, diagnostics`。二进制资产保存在每任务暂存区，清单仅含逻辑 ID、相对路径、类型、长度、摘要。主进程核对路径、长度和校验和后接管，不信任 worker 声明；stdout 有长度上限，超时结束进程树。

### 7.2 REST `/api/v1`

| 路由 | 输入／响应 | 许可 |
|---|---|---|
| `POST /sessions`、`DELETE /sessions/current`、`GET /me` | 凭据、Cookie、角色、组和策略代次 | 登录限速；注销及会话刷新可追踪 |
| `GET /models`、`GET /tags/suggest` | `q, author[], work[], character[], rating[], tag[], cursor, limit`；返回列表、分面、游标或联想 | 当前可见集合 |
| `GET /models/{id}`、`PATCH /models/{id}` | 元数据与能力；PATCH 传 `If-Match` 和可编辑字段 | 读取可见，编辑 `editor/admin` 且字段受控 |
| `POST /models/bulk-tag` | 模型 ID、各项版本、增删标签；原子批次，默认上限 100 | 每个对象均可编辑，策略标签不允许通过此接口修改 |
| `GET /models/{id}/revisions/{rev}/preview`、`GET /models/{id}/revisions/{rev}/resources/{rid}` | 已审 IR、版本限定资源 | 当前发布版本且当前用户可见；IR 不包含物理路径 |
| `GET /admin/reviews`、`PATCH /admin/reviews/{rev}` | 待审信息、`If-Match`、标签政策审核和批准/拒绝 | `admin`；专用审核预览 `GET /admin/reviews/{rev}/preview` 及其 `/resources/{rid}` 子资源额外检查受限标签与分级 |
| `POST /admin/roots`、`POST /admin/roots/{id}/scans` | 根配置或重扫请求，返回 ID / `202` 作业 ID | `admin`；不提供任意路径浏览器 |
| `GET /admin/jobs/{id}`、`GET /admin/jobs/{id}/events` | 作业状态，SSE 发送状态变更及授权范围内诊断 | `admin`，按模型可见性裁剪；会话或权限变化时关闭订阅 |
| `/admin/users`、`/admin/groups`、`/admin/tags`、`/admin/tag-policies`、`GET /admin/audit` | 管理列表、新建和带版本变更，带分页；审计内容裁剪 | `admin`；高风险操作留痕 |

统一错误体 `{code,message,requestId,details?}`，不回显输入文件原始路径。`401` 未认证、`403` 无操作权、`404` 不存在或不可见、`409` 如 `CURSOR_STALE` 或版本输入代次冲突、`412` `If-Match` 冲突、`413` 请求体过大、`422` 验证失败、`429` 超速。可读模型但无预览时，详情仍 `200` 携带能力与 `PREVIEW_UNAVAILABLE` 原因；访问未生成的预览资源返回 `404`。二进制资源类型白名单、固定 `Content-Type` 和 `nosniff`。SSE 断线重连必须重新授权且不能通过全局事件流观察隐藏模型活动。

## 8. 上游证据与选用策略

下表是截至 2026-11-18 对公开资料的核对，不代表运行过解析器或模型。依赖接入前锁版本/提交、审阅许可证及传递依赖，记录 SPDX 和 NOTICE；样本与代码许可分开管理。

| 参考 | 公开证据与用途 |
|---|---|
| [OpenYSM/YSMParser](https://github.com/OpenYSM/YSMParser#格式支持) | README 自称 V1/V2 及多个重叠 V3 区间；[v0.3.6](https://github.com/OpenYSM/YSMParser/releases/tag/v0.3.6) 有多平台/WASM 构建；[MIT](https://github.com/OpenYSM/YSMParser/blob/main/LICENSE.txt)。README 承认复杂模型会错位，[未合并 PR #43](https://github.com/OpenYSM/YSMParser/pull/43) 报告部分 V3 问题。用于版本矩阵与诊断参考，不是首版运行时依赖。 |
| [OpenYSMDev/ModernYSM](https://github.com/OpenYSMDev/ModernYSM) | 基于旧版、使用 GeckoLib 的已停更模组；[MIT](https://raw.githubusercontent.com/OpenYSMDev/ModernYSM/1.20.1-forge/LICENSE.txt)。用于对照旧运行时结构，不作为现代轮盘规范。 |
| [OpenYSM/ImageStream](https://github.com/OpenYSM/ImageStream) | [ImageIO SPI](https://raw.githubusercontent.com/OpenYSM/ImageStream/master/src/main/resources/META-INF/services/javax.imageio.spi.ImageReaderSpi) 声明 AVIF/WebP/JPEG 读取器，不能据此视为动图支持；仓库级许可未确认，不引入或分发。 |
| [OpenYSMDev/openysm.cpp](https://github.com/OpenYSMDev/openysm.cpp) | 描述为 C++ GPU/SIMD 渲染器，[MIT](https://github.com/OpenYSMDev/openysm.cpp/blob/master/LICENSE)；未确认独立包加载与动画语义覆盖。用于渲染参考，不绑定原生库。 |
| [YesSteveModel/LgeacyYSM](https://github.com/YesSteveModel/LgeacyYSM) | URL 确为 `LgeacyYSM`；历史分支覆盖 YSM 1.1.5 hotfix2 及以前，源码 BSD-3-Clause；README 单列默认模型 CC0、酒狐 CC BY-NC-SA 4.0。回归优先自制或明确 CC0 资产。 |
| [官方 Wiki](https://yesstevemodel.github.io/wiki/type/) | 区分三类容器；GeckoLib 兼容基岩几何 1.12.0+、动画 1.8.0，YSM 2.3.0 起支持动画控制器和音频。[轮盘动画](https://yesstevemodel.github.io/wiki/animation/extra/)、[自定义轮盘](https://yesstevemodel.github.io/wiki/roulette/)及[选择界面动画](https://yesstevemodel.github.io/wiki/animation/gui/)用于确定映射，不等同于独立预览器兼容。 |
| [官方开发标准](https://github.com/YesSteveModel/YesSteveModel/tree/dev/1.20/docs/standards) | 在开发中；[上游状态](https://github.com/YesSteveModel/YesSteveModel/blob/dev/1.20/docs/status/known-issues/format-and-schema.md)记载自身 Windows x64 真实旧版导入与重开验证，不证明本工具或其他平台、游戏渲染通过。跟踪版本并固定 fixture 来源。 |

## 9. 开发计划与放行门槛

估算单人全职约 **9–14 周**，不含等待授权样本、Windows 隔离方案或上游标准冻结的时间。模型格式没有单独的“全部通过”开关，每次发版生成兼容报告。阶段验收后再扩大读包功能。

| 阶段 | 依赖、工期 | 工作与产物 | 阶段验收 |
|---|---|---|---|
| M0：契约和可行性 | 1–2 周 | 固定工具链；确定 IR/OpenAPI/worker schema，登记授权样本；验证 Go SQLite FTS5、两平台进程限制、Three.js 骨骼和 UV；搭建 CI | Windows/Linux 运行空服务；无桌面 Linux 能被远程浏览器访问；合成目录样本显示正确 pivot/UV；没有沙箱则锁住不可信解码路径，记录替代验证计划 |
| M1：库、搜索与授权 | M0；2–3 周 | schema、用户与组、审计、授权谓词、扫描和任务恢复；查询 UI、标签、审核和批量操作 | 用至少五种身份覆盖整条 API；同一模型兼中两个限制；搜索/分面/预览对拒绝用户均不可见；并发编辑 `412`；重扫和中断恢复不重复入库 |
| M2：旧版静态与轮盘 | M1；2–3 周 | 明文目录／ZIP、安全解析、纹理骨骼、旧版轮盘、查看器 | 同一资产目录/ZIP IR 语义一致；旧轮盘 once/loop/hold 与骨骼快照吻合；破损动画不使可用静态预览崩溃 |
| M3：现代轮盘及多格式矩阵 | M2；2–3 周 | 现代清单、子菜单和配置；版本化探测；官方允许的适配或作者预览绑定；列出控制器/MoLang/音频子集 | 子菜单、返回和配置可用；各桶至少有授权索引样本或明确标 `no fixture`；受保护或未知版本按 index-only 口径验收，不声称能播放 |
| M4：发布与运维 | M3；2–3 周 | 包装 systemd/OCI/Windows 发行物，备份恢复、升级与回滚演练、负载与权限回归 | 三种部署全量验收；干净环境离线启动；旧库升级并成功演练回退到备份；发布文档列清已通过/部分/仅索引/未验证 |

M1 的目录和安全策略必须先于功能发布；M2/M3 可以并行准备样本和 golden，但不可在 M0 的格式契约冻结前并行改接口。扩展版本时，先以新 fixture 复现缺口，再按 adapter 升级；IR 变更只通过版本升级并让旧缓存失效。M3 即使无获批读取后端仍可发布索引能力，而非绕过验收门槛。

## 10. 验证计划、观测与主要风险

- **格式与图形**：每族样本记录 `fixture_id / 来源许可 / container / format / 预期能力 / adapter build / 平台 / 实际状态`。覆盖旧版、现代、无版本、损坏、复杂骨骼、透明和镜像 UV、无贴图、错误 clip、循环和控制器缺省，分离 IR golden、固定时间姿态和浏览器截图用例；截图设容差、姿态数值核对更加严格。官方 protected 样本若仅获准索引，不进入可公开仓库。
- **权限**：两受限标签分别有组 A/B，测试无组、仅 A、仅 B、A+B、无组管理员与禁用账号；验证解授权后新请求立即不可见，审计、批量、搜索联想、分面、资源 ID、SSE 和待审路由均无越权。按角色和 `row_version` 测并发撤权与编辑，防止先判定后跨事务泄漏。
- **输入与恢复**：合成异常归档、超限模型、Unicode 与 Windows 路径、链接、重复根、目录断开与移动；测试任务中止和重启后重领、旧代次无法发布、预览资源不可枚举。执行备份恢复、失败迁移、缓存回收与源目录只读检查。
- **性能基线（验收目标，不是当前数据）**：SSD、4 vCPU、8 GiB、50,000 模型/250,000 标签关联、10 并发用户；预热后关键词＋分面 p95 ≤ 300 ms；局域网缓存命中模型首个交互帧 ≤ 2 秒（10 MiB 以内预览、支持 WebGL2 的参考浏览器）。输出测速语料、工具、冷/热缓存条件及基准报告；CJK 子串若不达标再引入经验证的 trigram/字词索引，不放宽 ACL。
- **观测**：结构化日志关联 `requestId/jobId/adapterVersion`；内部指标包含索引耗时、队列滞留、失败分类、缓存命中、搜索延迟；对普通用户不暴露全库指标。任务失败提供可操作提示：切换授权预览资产、复核根、补全标签或等待适配器升级。
- **主要风险**：真实模型许可与可获得性（合成/CC0 优先，禁止拿宣传覆盖率代替样本）；轮盘与游戏状态差异（限定预览上下文并标记降级）；标签误配暴露（待审、受控字段、默认拒绝和权限回归）；不可信解析（限制进程、失败关闭）；SQLite 单写与 CJK 查询（压测及事务预算，达不到目标先优化索引和作业并发）。

发布说明的最低要求：每个格式明示 `仅索引 / 静态 / 轮盘部分 / 轮盘已验收 / 未验证`，注明浏览器和模型版本范围。设计文档本身不构成对任何模型内容、平台或第三方资产的测试或许可证明。
