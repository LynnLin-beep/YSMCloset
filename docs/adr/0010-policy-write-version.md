# ADR 0010：授权策略的写入用版本条件（If-Match 的语义落点）

- 状态：已采纳
- 日期：2026-12-03
- 影响范围：`app.PolicyRepo.SetIfMatch`（新端口方法）、`app.SetPolicy`（签名改为 `*int64`）、
  `httpapi` 的 tag-policy DTO（新增 `version`）、两后端 `policyRepo`、前端 `TagPolicyPage`
- 关联：设计稿 §4.2（`If-Match` 阻止并发覆盖）、ADR 0003（版本组的 `If-Match` 先例）

## 背景

`PUT /admin/tag-policies/{tagId}` 的契约里写着 `If-Match` 与 `412`，handler 也确实解析了
请求头并把版本号传进用例层——但 `app.SetPolicy` 的函数体**从未使用**那个参数，
`Policies().Set` 也没有版本入参。也就是说：

- `412` 永远不会出现；
- 两个管理员各自打开策略页，后保存的人**静默覆盖**前一个人的修改；
- 被覆盖的是"哪个组可以读受限标签下的模型"，即**授权范围**。

这类缺陷的危险之处在于测试全是绿的：handler 用例的假件只断言"参数被透传"，
而没人验证"透传之后语义是否成立"。

## 决定

### 1. 条件写必须发生在 SQL 里，不能靠"用例层先读后写"

在 `REPEATABLE READ` 下，"先读当前版本、比较、再写"挡不住丢失更新：两个事务都能读到
同一个旧版本，然后都写成功。因此端口新增：

```go
SetIfMatch(ctx, tagID, groupIDs, expected *int64, now) (applied bool, err error)
```

语义：

| `expected` | 含义 | 实现 |
|---|---|---|
| `nil` | 调用方没带 `If-Match` | 无条件覆盖（等价旧的 `Set`） |
| `0` | "我认为这条策略还不存在" | `INSERT`（无 `ON DUPLICATE`）；撞主键 ⇒ `applied=false` |
| `n>0` | "我认为当前版本是 n" | `UPDATE … WHERE updated_at = n`；0 行 ⇒ `applied=false` |

`applied=false` 时**什么都不写**（含审计与代次递增），用例层回 `domain.ErrPreconditionFailed`（412）。

`nil` 与 `0` 必须区分：前者是"没有并发保护"，后者是"我有并发保护，而且我认为现在是空的"。
把两者都塌成 0 会让"首次创建"永远无法被并发保护，也让"策略已存在时带 0"变成静默覆盖。

### 2. 成功的写入必须**换**版本号

版本号取 `tag_policies.updated_at` 的微秒值。写入时用
`updated_at = GREATEST(now, updated_at + 1)`（SQLite：`MAX(...)`）：

- 保证每次成功写入都产生**不同**的版本号。若直接写 `now`，同一微秒内的第二次写会得到
  同一个版本号，CAS 因而永远通过（"看起来有保护、实际没有"）。
- `GREATEST` 也顺手防住时钟回拨。

`MariaDB` 的 `RowsAffected` 在"值没变"时可能返回 0，这是上面这条的另一个理由。

### 3. 版本号必须显式下发，不能从 `updatedAt` 反推

`TagPolicy` schema 新增 `version: int64`。为什么不用 `updatedAt` 拼 ETag：浏览器端
`Date` 只有毫秒精度，微秒会在 JSON 往返中被截断，拼出来的 ETag 永远对不上 ⇒ 每次写都 412。

### 4. 前端必须真的带条件

`TagPolicyPage` 在保存时带上 `"p-<tagId>-<version>"`；策略不存在时带 `-0`
（"我认为还不存在"，这样"首次创建"也受保护）。收到 412 时提示"策略已被别人修改"并刷新，
而不是当成保存成功。

## 后果

- **正面**：撤销授权不再能被陈旧页面静默回滚；`412` 这条契约第一次有了运行时证据
  （`TestTagPolicyIfMatchPreventsLostUpdate` 走真 HTTP + 真库，并做了变异验证）。
- **负面**：策略写入多一次条件 `UPDATE` 与一次版本读取；前端多一次 412 处理分支。
- **兼容性**：`SetPolicy` 的签名从 `int64` 改为 `*int64`（内部接口，无外部调用方）；
  `TagPolicy` 增加字段属于**向后兼容**的加法（`version` 进 `required`，但只影响响应）。

## 残留风险

- `expected == nil` 仍是无条件覆盖：任何**不带** `If-Match` 的客户端都不受保护。
  这是有意的兼容口径（脚本/curl），OpenAPI 里 `If-Match` 仍是可选头。
- 版本号是时间戳而不是单调计数器：跨库拷贝（备份恢复）可能带来"版本回退"，
  此时 CAS 会以 `applied=false` 拒绝而不是静默接受——方向是 fail-closed。
