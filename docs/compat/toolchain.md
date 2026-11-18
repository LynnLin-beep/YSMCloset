# 工具链与实测基线（M0 证据）

本文件记录**实际执行过**的验证，不记录计划或推断。取证日期：2026-11-18。

## 固定版本

| 组件 | 版本 | 来源 | 校验 |
|---|---|---|---|
| Go | 1.26.11 linux/amd64 | `https://mirrors.aliyun.com/golang/go1.26.11.linux-amd64.tar.gz` | `sha256 9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec` |
| SQLite 驱动 | `modernc.org/sqlite v1.62.0` | Go 模块代理 `https://goproxy.cn` | `go.sum` 锁定 |
| 内嵌 SQLite | 3.54.1 | 运行时 `select sqlite_version()` | 见下方实测 |
| JSON Schema | `github.com/santhosh-tekuri/jsonschema/v6 v6.0.3` | 同上 | `go.sum` 锁定 |
| 口令哈希 | `golang.org/x/crypto v0.59.0` | 同上 | `go.sum` 锁定 |
| 归一 / casefold | `golang.org/x/text v0.44.0` | 同上 | `go.sum` 锁定 |
| Node | v24.22.3 | 宿主预装 | — |
| pnpm | 11.7.0 | 宿主预装 | — |

> 摘要取自镜像下载结果的首次落盘（TOFU）。**待办**：在能访问 `https://go.dev/dl/?mode=json`
> 的机器上用官方公布的 sha256 交叉核对，并把结果补记在本文件。

## 本机环境约束（影响所有构建）

| 事实 | 后果 |
|---|---|
| `$HOME=/data/dsh/home` 不可写 | `GOPATH`/`GOCACHE` 必须重定向到仓库 `.toolchain/` |
| `/tmp` 为 noexec | 构建临时目录 `TMPDIR`/`GOTMPDIR` 必须落在仓库 `.toolchain/tmp` |
| 无 gcc / 无 CGO | 必须用 `modernc.org/sqlite`（纯 Go），不得引入 cgo 依赖 |
| 无 Windows / 无 Docker | Windows 11 x64 与 OCI 验收**未验证**，见 `docs/operations/release-notes.md` |

`scripts/env.sh` 已把这些约束固化为环境变量；所有命令前执行 `. scripts/env.sh`。

## 实测 1：SQLite FTS5 + WAL + CJK

命令（在 Go 1.26.11 + `modernc.org/sqlite v1.62.0` 下执行）：

```
CREATE VIRTUAL TABLE ft USING fts5(name, author, tokenize='unicode61 remove_diacritics 2');
INSERT ... ('初音未来 Miku','酒狐'), ('Kitsune Fox','sakura');
SELECT count(*) FROM ft WHERE ft MATCH 'mik*';      -- 前缀检索
SELECT count(*) FROM ft WHERE name LIKE '%未来%';   -- CJK 字面子串分支
PRAGMA journal_mode;
select sqlite_version();
```

真实输出：

```
prefix match rows: 1
journal_mode: wal
sqlite_version: 3.54.1
cjk like rows: 1
```

结论：设计稿 §4.1 的检索方案（FTS5 词前缀 + CJK 字面子串）在固定驱动上**可行**；
`unicode61` 不切分 CJK，因此中文/日文必须走 `LIKE` 分支，与计划 T3 一致。

## 实测 2：三目标交叉编译

```
GOOS=linux   GOARCH=amd64 go build ./...   # 通过
GOOS=windows GOARCH=amd64 go build ./internal/platform/   # 通过
GOOS=linux   GOARCH=arm64 go build ./internal/platform/   # 通过
```

结论：纯 Go 代码可交叉编译；但**编译通过不等于运行验收通过**，Windows 运行验收仍为未验证。

## 实测 3：沙箱能力探测（实测 fork，fail-closed）

第一次实现只读 `/proc/sys` 判断，得到**错误结论**（userns=true）。实测 fork 一次后真相是：

```
$ /proc/sys/user/max_user_namespaces        → 15000（内核声称支持）
$ fork CLONE_NEWUSER|CLONE_NEWNET           → operation not permitted（容器安全策略拒绝）

$ .toolchain/go/bin/ymm doctor
sandbox: goos=linux userns=false identityDrop=false netIsolation=false rlimits=true treeKill=true jobObject=false canSandbox=false
decodeAllowed: false
decodeReason: UNTRUSTED_DECODE_DISABLED: sandboxed launcher not implemented in this milestone (index-only)
```

结论与影响：

1. 本机**无法**创建用户/网络命名空间，因此不可信解码仍然是关闭的（fail-closed）。
2. `platform.VerifyIsolation()` 现在是唯一判据：fork 自身带 `CLONE_NEWUSER|CLONE_NEWNET`，
   子进程验证新 netns 无外网后以退出码回传；`Probe()` 把「能力层」与「实测层」分开，
   任一失败即 `userns=false`。诊断保留具体失败原因（`operation not permitted`）。
3. 有测试锁定该行为：内核说支持但实测被拒 → 全 false；实测成功时 `DecodeAllowed` 仍为 false
   （受限启动器未实现）。

放行不可信解码的条件（仍未达成）：实现受限启动器 → 补真实越权测试（读宿主文件、建 socket、fork 逃逸）
→ 把 `sandboxLauncherImplemented` 改为 `true` 并在此记录取证。

### 替代路径：可信根（已实现，见 release notes §3）

沙箱不可用时，管理员可显式把某个根标记为可信（`PATCH /admin/roots/{id}` `{"trusted":true}`）。
该根的模型允许解码，但结果强制带 `TRUSTED_DECODE_WITHOUT_SANDBOX` 诊断并写审计
（`root.trust`）。这是「操作员担保」，不是隔离；未标记的根保持 index-only。
## 实测 4：`-race` 在本机不可用

```
$ go test -race ./internal/identity/...
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
$ CGO_ENABLED=1 go test -race ./internal/identity/...
cgo: C compiler "gcc" not found
```

结论：本沙箱无 C 编译器且全局约束 `CGO_ENABLED=0`，**本机不能跑 `-race`**。
`scripts/ci.sh` 用 `scripts/_race_support.sh` 探测：探测失败时退化为普通 `go test`
并在 stderr 明确提示；`-race` 由 CI 主机（ubuntu-latest，有 gcc）强制执行。
风险：并发问题（尤其 SQLite 单连接池与 SSE 订阅）在本机只能靠代码审查与串行测试覆盖，
首次接入 CI 前不得声称并发安全已验证。

## 已知风险

- FTS5 词前缀 + `LIKE` 组合在 50k 模型规模下的 p95 尚未压测（M1 性能基线目标 300 ms）；
  若不达标，按设计稿引入 trigram/字词索引，但不得放宽 ACL。
- 镜像 sha256 未经官方源交叉核对。


