# 合成样本（fixtures/synthetic）

这些文件是**本项目自制**的合成样本，随 MIT 许可发布，不来自任何第三方模型包。

用途（设计稿 §5.2、§10）：格式与图形验收的基线资产。真实 `.ysm` 资产属于第三方版权内容，
默认不进仓库；需要时以授权样本单独登记（`fixtures/licensed/README.md` 记录来源与许可）。

## 目录

| 路径 | 内容 | 覆盖点 |
|---|---|---|
| `plain-dir/alpha/` | 旧版明文目录：`geometry.json`（format 1.12.0，2 骨骼，1 cube）、`animation.json`（1.8.0，1 通道旋转）、`texture.png`（1×1 RGBA） | 明文目录探测、骨骼 pivot、UV 起点、纹理引用 |
| `unknown/broken.zip` | 由测试运行时生成（仓库不放二进制） | 破损/未知容器只索引不播放 |
| `pathological/` | 由测试运行时生成（超深路径、大小写冲突、符号链接、10001 项 ZIP） | 不可信输入拒绝与上限 |

> 二进制归档在测试内用 `archive/zip` 现场生成，避免仓库出现不可审计的二进制。

## 期望值（与 golden 对齐）

`alpha` 的验收期望（模型单位，右手系 Y 向上；16 模型单位 = 1 显示单位）：

- 骨骼：`root`（pivot `[0,0,0]`，无父）、`arm`（parent `root`，pivot `[2,10,0]`）
- 网格：`arm` 归属，origin `[-4,8,-2]`，size `[8,8,4]`，UV 起点 `[0,0]`，纹理 64×64
- 动画：`animation.ymm_synthetic_alpha.idle`，时长 2.0 s，loop，`arm` 旋转关键帧
  `t=0 → (0,0,0)`、`t=1 → (0,45°,0)`、`t=2 → (0,0,0)`（IR 中以弧度存储）
- 能力期望：`indexed=ok`，`static=ok`（有几何与纹理），`wheel=unavailable`（无轮盘菜单）

## 许可

合成样本与仓库代码同许可（MIT）。不要在此目录放入任何来自 YSM 社区模型包、
官方默认模型或第三方作品的资产——那些资产有各自的许可（含 CC BY-NC-SA 等限制）。
