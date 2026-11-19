# 预览能力子集清单（M3）

本文件回答一个具体问题：**本工具到底支持哪些模型语义**。
设计稿 §9 M3 要求"列出控制器/MoLang/音频子集"——本版对这三项的答案是：**都不支持**，
并且必须在诊断里显式标出，而不是悄悄当成空动画播放。

## 1. 几何与骨骼（已实现，合成样本验收）

| 能力 | 状态 | 说明 |
|---|---|---|
| Bedrock 风格 `geometry.*.json`（1.12.0 形态） | 支持 | `minecraft:geometry[].bones[].cubes`、`pivot`、`parent`、`uv`、`size`、`origin` |
| 骨骼层级 / pivot | 支持 | 父节点必须存在且无环，否则整包拒绝（IR 校验） |
| cube 的 `rotation` | **近似** | 绕立方体中心烘焙进顶点，并给诊断 `CUBE_ROTATION_APPROXIMATED` |
| `inflate` | 支持 | 顶点外扩 |
| UV 原点 / 绕序 | 支持（按本项目约定） | 左上原点；与自身 golden 对齐，**未与官方样本交叉验证** |
| UV 镜像 / 多材质 | 部分 | `uvMirrored` 透传到 IR；多材质按每 cube 材质分组 |
| 纹理格式 | PNG / JPEG | 其他格式（WebP/AVIF）不解码，按 `TEXTURE_UNSUPPORTED_TYPE` 记录诊断（不当作错误） |

## 2. 动画（已实现，合成样本验收）

| 能力 | 状态 | 说明 |
|---|---|---|
| `animations.*` 关键帧（position/rotation/scale） | 支持 | 仅接受数值三元组；非法值使该动画成为**破损动画** |
| `loop` 语义 | 支持 | `true`→`loop`、省略→`once`、`"hold_on_last_frame"`→`hold` |
| 未知骨骼的动画通道 | 忽略 + 诊断 | 不因此判整包损坏 |
| 动画控制器（`animation_controllers`） | **不支持** | 解码器不读取该字段（代码中无对应实现），因此不会误报为损坏；依赖控制器的片段只能按静态关键帧播放 |
| MoLang 表达式 | **不支持** | IR 预留受限 AST，本版不产出；含表达式的片段按静态关键帧播放或标 `partial` |
| 动画混合 / 权重 | **不支持** | 只做单片段播放；IR 无混合权重字段 |

## 3. 轮盘（M3 扩展后）

| 动作 | 状态 | 说明 |
|---|---|---|
| `play` | 支持 | 引用已解码片段；片段缺失 → `unsupported` + `MISSING_CLIP` |
| `submenu` | 支持 | 分组嵌套，深度上限 3；超限 `MENU_DEPTH_EXCEEDED`，成环 `MENU_CYCLE` |
| `back` | 支持 | `#return` 条目；在根菜单出现时丢弃并记 `RETURN_AT_ROOT` |
| `setting`（配置按钮） | 支持（bool / 有界 number） | 只改预览局部状态；缺 `key` → `MISSING_SETTING_KEY`，数值缺边界 → `INVALID_SETTING_BOUNDS`，类型未知 → `UNSUPPORTED_SETTING_TYPE` |
| `unsupported` | 支持（占位） | 保留槽位并显示原因码，不静默隐藏 |

## 4. 音频

**不支持。** IR 的 `previewEvent` 允许 `kind:"sound"`，但解码器不产出音频事件，
查看器也没有播放器；模型若声明音频，只会被忽略（不报错、不播放）。
设计稿 §6「音频默认静音、用户主动开启」属后续里程碑。

## 5. 已知差异（必须写进发布说明）

1. 以上"支持"全部以**本项目合成样本**验收，没有与真实社区模型或游戏内渲染做过对照。
2. 控制器 / MoLang / 音频三项的"不支持"是**明确的产品口径**，不是待修 bug；
   需要它们的模型应被标 `partial`，并提示"预览不完整"。
3. 受保护容器（加密 `.ysm`）不做解密尝试，只登记索引（`PROTECTED_PACKAGE`）。
