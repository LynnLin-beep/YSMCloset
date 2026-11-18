# 合成样本（fixtures/synthetic）

这些文件是**本项目自制**的合成样本，随 MIT 许可发布，不来自任何第三方模型包。

用途（设计稿 §5.2、§10）：格式与图形验收的基线资产。真实 `.ysm` 资产属于第三方版权内容，
默认不进仓库；需要时以授权样本单独登记（`fixtures/licensed/README.md` 记录来源与许可）。

## 目录

| 路径 | 内容 | 覆盖点 |
|---|---|---|
| `plain-dir/alpha/` | 旧版明文目录：`geometry.json`（1.12.0，2 骨骼，1 cube）、`animation.json`（1.8.0，1 通道旋转）、`texture.png`（1×1 RGBA） | 明文目录探测、骨骼 pivot、UV 起点、纹理引用 |
| `roulette/rt/` | 在 alpha 基础上加 `extra_animation.json`（2 个额外动画 + 1 个分组）与 3 个片段（idle/wave/sit） | 轮盘菜单（play + submenu）、once/loop/hold 语义、ZIP 等价性 |
| `broken-anim/br/` | 关键帧含非法值、引用不存在的骨骼与不存在片段的轮盘条目 | 破损动画降级：静态仍 ok、轮盘 partial + `BROKEN_ANIMATION` |
| `unknown/`、`pathological/` | 由测试运行时生成（仓库不放二进制） | 破损容器、超深路径、1000+ 项 ZIP、解压炸弹 |

> 说明：仓库根的每个 `<name>/` 是**根目录**，其下的 `alpha|rt|br/` 才是候选模型包
> （扫描器把根下的子目录/文件当候选，根本身是容器）。

## 期望值（与 golden 对齐）

`plain-dir/alpha`（模型单位，右手系 Y 向上；16 模型单位 = 1 显示单位）：

- 骨骼：`root`（pivot `[0,0,0]`，无父）、`arm`（parent `root`，pivot `[2,10,0]`）
- 网格：`arm` 归属，origin `[-4,8,-2]`，size `[8,8,4]`，UV 起点 `[0,0]`，纹理 64×64
- 动画：`animation.ymm_synthetic_alpha.idle`，时长 2.0 s，loop，`arm` 旋转关键帧
  `t=0 → (0,0,0)`、`t=1 → (0,45°,0)`、`t=2 → (0,0,0)`（IR 以弧度存储）
- 能力：`indexed=ok`，`static=ok`，`wheel=unavailable`（无轮盘条目）

`roulette/rt`：

- 片段：`idle`（loop，2.0 s）、`wave`（once，1.0 s，t=0.5 时 arm Y=+60°）、`sit`（hold，0.5 s）
- 轮盘：根菜单含 1 个 `submenu`（"动作"）与 1 个直接 `play`（"坐下"）；子菜单含 `play`（"挥手"）
- 能力：`indexed=ok`、`static=ok`、`wheel=ok`

`broken-anim/br`：

- 能力：`static=ok`、`wheel=partial`；诊断含 `BROKEN_ANIMATION`

## 许可

合成样本与仓库代码同许可（MIT）。不要在此目录放入任何来自 YSM 社区模型包、
官方默认模型或第三方作品的资产——那些资产有各自的许可（含 CC BY-NC-SA 等限制）。
