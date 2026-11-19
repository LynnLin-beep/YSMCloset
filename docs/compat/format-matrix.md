# `.ysm` 版本矩阵（M3 分片：版本化探测与分桶）

- 归属：设计稿 §5.2「目标兼容范围」、§5.3、§9 M3；与 `docs/operations/release-notes.md` §2 口径一致。
- 代码：`internal/formats/ysm.go`（头部探测）、`internal/formats/ysm_consts.go`（常量）、
  `internal/formats/probe.go`（探测入口）、`internal/formats/container.go`（容器/分桶）、
  测试 `internal/formats/ysm_test.go`。
- 验收命令：`. scripts/env.sh && go build ./internal/formats/... && go test ./internal/formats/... -count=1`

## 1. 探测约定（本工具的，不是官方的）

> **重要**：下面这套头部口径是**本工具为了索引与降级判定自定的探测约定**，
> 不代表官方 `.ysm` 格式规范，也不构成"支持该格式"的声明。上游若发布正式规范，
> 以官方为准，本文件随之修订。

判定顺序（`ProbeYSMHeader`）：

1. 在头部**前 16 字节**（`YSMHeaderLen`）内查找 ASCII 魔数 `YSM`（`YSMMagic`）。
   找到即家族 `ysm`（`FamilyYSM`）。
   - 魔数之后若还有其他字节，该字节必须是 `0x00`（现有的 `YSM<ver>\x00` 终止符）
     或 `< 0x20` 的标记区字节；否则不算魔数（防止把 `YSMATH...` 这类普通文本当容器）。
2. **版本字节** = 紧跟魔数的那一字节（`YSM` 之后第 4 字节）：
   - `'1'` / `'2'` / `'3'` → 记录为已知版本 `1` / `2` / `3`；
   - 其它一切（`0`、`4`–`9`、字母、缺失）→ 版本为空、桶为 `version_unknown`。
   - **未知版本不是损坏**（设计稿 §5.1 第 3 条）：不报损坏、不猜内容、照常登记索引。
3. **受保护/加密标记**（`YSMFlagProtected = 0x01`）：在版本字节**之后**的头部窗口
   （偏移 `magic+4` 到 `magic+16`）内出现 `0x01` 即视为受保护容器。
   - 能力只能报 `indexed=ok / static=unavailable / wheel=unavailable`；
   - 诊断固定 `PROTECTED_PACKAGE`（`CodeProtectedPackage`），证据码 `protected_package`；
   - **不尝试解密、不猜内容、不导出、不恢复密钥**（设计稿 §5.2 末段）。
   - 该搜索是保守口径：区间内字节搜索，宁可误标受保护（只索引），也不冒险解密；
     与之配套的解释是「恰好含 `0x01` 的头部会被当作受保护」，代价只是更少的承诺。
4. **版本分桶**（`versionBucket`，见 §2）：`<4` / `4-15` / `16-25` / `26-31` / `>=32` /
   `version_unknown`。`.ysm` 家族的 `Probe` 结果一定带 `VersionBucket`。

其它已确认行为：

- 空文件 → 家族 `unknown`，**不报错**（不是损坏候选）。
- 只有魔数没有版本（`YSM` 三字节）→ 家族 `ysm` + `version_unknown`，不报错。
- 带 YSM 专有清单字段（`extra_animation` 等）的普通 ZIP → 家族 `ysm`，
  版本取自清单 `format_version`，因此能落到 §2 的各个数字桶（这是目前唯一
  能构造出 `4-15`/`16-25`/`26-31`/`>=32` 家族结果的路径）。
- 所有 `.ysm` 在容器打开阶段仍被拒绝（`YSM_DECODE_UNSUPPORTED`）；受保护容器换成
  「index-only, decryption is not attempted」的说明文字，错误码不变。

## 2. 样本矩阵

列口径：**"是否有样本"只允许写 `合成（本工具构造的字节流）` 或 `no fixture`**；
"当前能力"列在 M3 只能是 `仅索引`（解码属 M3 之后，且本机没有可用沙箱）。

| 桶 | 家族 | 是否有样本 | 样本性质 | 当前能力 | 验收结论 |
|---|---|---|---|---|---|
| `<4` | `ysm` | `合成（本工具构造的字节流）` | 头部 `YSM1\x00` / `YSM2\x00` / `YSM3\x00` + 占位载荷；受保护变体 `YSM3\x00\x01`。由 `internal/formats/ysm_test.go` 在代码里构造，仓库不含二进制 | `仅索引` | 仅按索引口径验收，不声称可播放 |
| `4-15` | `ysm` | `合成（本工具构造的字节流）` | 带 `extra_animation` 的 `manifest.json`（`format_version=4.0/1.2`）打成普通 ZIP，按 `ysm` 家族登记 | `仅索引` | 仅按索引口径验收，不声称可播放 |
| `16-25` | `ysm` | `合成（本工具构造的字节流）` | 同上，`format_version=16.2` | `仅索引` | 仅按索引口径验收，不声称可播放 |
| `26-31` | `ysm` | `合成（本工具构造的字节流）` | 同上，`format_version=31` | `仅索引` | 仅按索引口径验收，不声称可播放 |
| `>=32` | `ysm` | `合成（本工具构造的字节流）` | 同上，`format_version=32.0` | `仅索引` | 仅按索引口径验收，不声称可播放 |
| `version_unknown` | `ysm` | `合成（本工具构造的字节流）` | `YSM0\x00`、`YSMZ\x00`、`YSM9\x00`、只有魔数的 `YSM`，以及**无 `format_version`** 的 YSM 专有清单 ZIP | `仅索引` | 仅按索引口径验收，不声称可播放；**未知版本不当损坏** |
| `受保护容器`（`YSM_FLAG_PROTECTED`，不单列桶，可与任意桶组合） | `ysm` | `合成（本工具构造的字节流）` | `YSM3\x00\x01…`、`YSM1\x01…`、标记位落在窗口第 15 字节的变体 | `仅索引` | 仅按索引口径验收，不声称可播放；诊断 `PROTECTED_PACKAGE`，不解密、不猜内容 |
| 真实 `.ysm` 资产 | 未知 | `no fixture` | 本项目**没有任何**真实 `.ysm` 文件；不伪造、不收录第三方二进制 | `仅索引` | 未验证：不得据此声称任何真实模型可索引或可播放 |

设计稿 §5.2 的分桶表（`<4`、`4–15`、`16–25`、`26–31`、`≥32`，另列 `version_unknown`）
与本表一致；每桶的"具体样本版本"就是上面"样本性质"列写死的版本号，
**不从社区 README 的重叠区间推断整个区间已支持**。

## 3. 与发布说明的一致性

`docs/operations/release-notes.md` §2 的 `.ysm` 行写的是「探测 已验收（魔数识别）／
索引 仅索引／静态 未验收／轮盘 未验收」，本文件不超越该口径：

- 家族识别、版本字节解析、受保护标记、分桶：已实现并有单测。
- 解码（静态/轮盘）：**未实现**，`YSM_DECODE_UNSUPPORTED` 仍然生效。
- 受保护容器的 `PROTECTED_PACKAGE` 只在本包内产出（`formats.ProbeYSMHeader`），
  **尚未接线到 ingest/revision 的持久化字段**（见 §4）。

## 4. 已知偏差与未验证项

1. **能力/诊断尚未落库**：`Probe` 返回的冻结契约 `FormatMatch` 没有能力与诊断字段，
   受保护容器口径通过新导出 API `formats.ProbeYSMHeader` 给出（`YSMHeader.Capabilities` /
   `Diagnostics`），`FormatMatch.Evidence` 里只留 `protected_package` 证据码。
   把它写进 `domain.RevisionSummary` 需要改 `internal/ingest`（不在本分片写作用域）。
2. **分桶与家族判定全部基于合成字节流**：没有任何真实样本做过交叉验证，
   因此「某桶被识别」不等于「该桶真实文件能被正确识别」，属于**未验证**。
3. **头部窗口的启发式**：`0x01` 的窗口内字节搜索与「魔数后必须是 `0x00`/`<0x20`」
   两条规则都是本工具的保守约定，对真实文件可能产生误标（误标方向是"更少承诺"）。
4. **没有沙箱**：本机 `CLONE_NEWUSER` 不可用，不可信解码整体关闭；
   `.ysm` 的静态/轮盘能力即使以后实现解码，也要先解决隔离问题才允许启用。
5. **版本字节只认 1/2/3**：`YSM4…YSM9`、字母与 `0` 一律 `version_unknown`；
   这是"不夸大"的选择，等有授权样本再逐个登记。
