# Windows 发行说明（Windows 11 x64）

状态：**未验证**。
本机是 Linux x64，只能做**交叉编译**（产物 PE 头可校验）与**静态审查**（读代码 + 读平台差异）。
下面每一条“未验证”都写了原因和验收时该怎么查；**在真实 Windows 11 x64 上跑通之前，
不要在任何发布说明里把 Windows 标成已验收**（设计稿 §2 把 Windows 11 x64 列为首版验收目标，
这里只交付发行物与书面口径）。

## 1. 发行包内容

`scripts/build-release.sh` 产出 `ysmcloset-<version>-windows-amd64.zip`，解包后：

```text
ysmcloset-<version>-windows-amd64\
  bin\ysmcloset.exe            服务与运维 CLI
  bin\ysmcloset-worker.exe     解析 worker（**必须与 ysmcloset.exe 同目录**）
  web\                   前端静态目录（index.html + assets\）
  docs\operations\deployment.md, runbook.md
  VERSION.txt            版本号、git commit、构建时间、目标三元组
```

## 2. 交叉编译（在 Linux/macOS 上执行）

```bash
. scripts/env.sh

# 版本号写进二进制（与 build-release.sh 一致）
VERSION="$(git describe --tags --always 2>/dev/null || git rev-parse --short HEAD)"

GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=$VERSION" -o dist/win/bin/ysmcloset.exe ./cmd/ysmcloset
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w" -o dist/win/bin/ysmcloset-worker.exe ./cmd/ysmcloset-worker
```

`CGO_ENABLED=0` 是硬要求：SQLite 走纯 Go 的 `modernc.org/sqlite`、MariaDB 走纯 Go 驱动，
交叉编译不需要 mingw。产物校验（本机可做，见 §7）。

## 3. 前置：MariaDB

存储是 MariaDB（`docs/adr/0001-storage-mariadb.md`），Windows 上同样需要：

- MariaDB 10.11+（官方 MSI，装成 Windows 服务；或使用远端/容器实例）。
- 库与账号（在 MariaDB 里执行，口令换成自己的）：

```sql
CREATE DATABASE ysmcloset CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'ysmcloset'@'%' IDENTIFIED BY '<强口令>';
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, ALTER, INDEX, REFERENCES ON ysmcloset.* TO 'ysmcloset'@'%';
```

- 连接串必须走 TCP（Windows 没有 unix socket）：

```powershell
setx YSMCLOSET_DB_DSN "ysmcloset:<口令>@tcp(127.0.0.1:3306)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true"
```

  口令里的 `@ : / ?` 必须 percent-encode（DSN 是 URL 形态）。

## 4. 首次运行（手工）

```powershell
cd C:\ysmcloset
.\bin\ysmcloset.exe user-init --data-dir C:\ProgramData\ysmcloset --username admin
# ↑ 一次性口令只打印一次，立刻存进密码管理器

.\bin\ysmcloset.exe serve --addr 127.0.0.1:8080 --data-dir C:\ProgramData\ysmcloset --web-dir C:\ysmcloset\web
# 然后手工打开 http://127.0.0.1:8080
```

注意 `--open`：设计稿 §2 说桌面形态 `ysmcloset serve --open` 会打开系统浏览器，但**本版实现里
`--open` 是显式空操作**（`cmd/ysmcloset/main.go` 里 `_ = openBrowser`，注释写明“无头环境常见，且
打开浏览器属可选便利功能”）。发行说明不要宣称能自动开浏览器；桌面便利性请在快捷方式里
写成“先起服务再 `start http://127.0.0.1:8080`”。

`--data-dir` 只存预览缓存与暂存（数据库在 MariaDB 里）。**不要**放在网络盘/UNC 路径
（`\\server\share`）：设计稿 §2 明确禁止，且会破坏文件身份与性能预期。

## 5. 服务化（两种可选，均未验证）

### 5.1 NSSM（推荐：能配重启与 stdout 重定向）

```powershell
# 以管理员身份；nssm.exe 需自行下载
nssm install ysmcloset "C:\ysmcloset\bin\ysmcloset.exe" serve --addr 127.0.0.1:8080 --data-dir C:\ProgramData\ysmcloset --web-dir C:\ysmcloset\web
nssm set ysmcloset AppDirectory "C:\ysmcloset"
nssm set ysmcloset AppEnvironmentExtra "YSMCLOSET_DB_DSN=ysmcloset:<口令>@tcp(127.0.0.1:3306)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true"
nssm set ysmcloset Start SERVICE_AUTO_START
nssm set ysmcloset AppExit Default Restart      # 对应 systemd 的 Restart=on-failure
nssm set ysmcloset AppStopMethodConsole 15000   # 给 SIGTERM 等价的优雅停止 15s（ysmcloset 内部等 10s）
nssm set ysmcloset AppStdout C:\ProgramData\ysmcloset\logs\ysmcloset.out.log
nssm set ysmcloset AppStderr C:\ProgramData\ysmcloset\logs\ysmcloset.err.log
nssm start ysmcloset
```

要点：

- NSSM 的“停止”在 Windows 上没有 SIGTERM，它先发 `WM_CLOSE`/Ctrl 事件，控制台程序收不到时
  会退化为 TerminateProcess。ysmcloset 只监听 `os.Interrupt` 与 `SIGTERM`，因此 **NSSM 正常停止
  是否走优雅路径未验证**；`AppStopMethodConsole` 的毫秒数要给足，否则可能在事务中被强杀。
- worker 子进程：NSSM 只跟踪主进程；主进程被强杀时 worker 可能残留。停服后请检查
  `Get-Process ysmcloset-worker` 并回收。

### 5.2 计划任务（不引入第三方工具）

```powershell
$action  = New-ScheduledTaskAction -Execute "C:\ysmcloset\bin\ysmcloset.exe" `
  -Argument 'serve --addr 127.0.0.1:8080 --data-dir C:\ProgramData\ysmcloset --web-dir C:\ysmcloset\web' `
  -WorkingDirectory "C:\ysmcloset"
$trigger = New-ScheduledTaskTrigger -AtStartup
$settings = New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
  -ExecutionTimeLimit (New-TimeSpan -Days 0) -MultipleInstances IgnoreNew
Register-ScheduledTask -TaskName ysmcloset -Action $action -Trigger $trigger -Settings $settings `
  -User "NT AUTHORITY\LocalService" -RunLevel Limited
```

计划任务方式没有日志重定向、没有依赖数据库服务顺序（请自行设置“延迟启动”或
依赖 MariaDB 服务）；生产更推荐 NSSM 或改成 Windows 服务包装器（WinSW）。

## 6. 已知未验证项（逐条写清原因与验收方法）

| # | 项 | 原因 / 静态审查发现 | 验收时怎么查 |
|---|---|---|---|
| 1 | **worker 同目录查找不带 `.exe`** | `internal/wire` 的 `workerPath()` 只 stat 同目录下的 `ysmcloset-worker`（无扩展名），Windows 上 `os.Stat("...\ysmcloset-worker")` 不会自动补 `.exe`，因此**同目录查找必然失败**；兜底是 `exec.LookPath("ysmcloset-worker")`，它按 `PATHEXT` 补全，要求该目录在 `PATH` 里。 | 设 `YSMCLOSET_WORKER_PATH=C:\ysmcloset\bin\ysmcloset-worker.exe`（最稳），或把 `C:\ysmcloset\bin` 加进系统 `PATH`；随后对一个可信根触发解码，确认无 `WORKER_START` 诊断 |
| 2 | junction / reparse point | 扫描器的循环与逃逸检测按 POSIX 语义写（`internal/scanner`），对 Windows junction/symlink 的行为未验证 | `dir /AL` 列出根下所有重解析点；对含 junction 的根做一次扫描，确认不重复计数、不越出根 |
| 3 | 路径大小写不敏感 | `sources.rel_path` 唯一性靠 `SHA2(rel_path)`，`C:\Models\A.ysm` 与 `c:\models\a.ysm` 是同一文件但哈希不同；若根路径登记大小写变化，可能产生重复来源行 | 同一根分别用两种大小写登记/扫描（预期被拒绝或复用，需要实测确认），检查 `sources` 行数 |
| 4 | 超长路径（>260） | 未使用 `\\?\` 前缀，是否受 MAX_PATH 限制取决于系统 `LongPathsEnabled` 与 Go 运行时行为 | `reg query HKLM\SYSTEM\CurrentControlSet\Control\FileSystem /v LongPathsEnabled`；构造 300 字符深路径模型做扫描 |
| 5 | 无沙箱 | `platform.Probe()` 在 Windows 上给 `canSandbox=false`（无 user namespace、无 job object 之外的隔离），与 Linux 同口径：未标记可信的根**只索引、不产预览** | `ysmcloset.exe doctor` 看 `decodeAllowed=false`；预览只在 `trusted:true` 的根上出现 |
| 6 | 服务停止的优雅性 | 见 §5.1：Windows 无 SIGTERM 语义 | 停服时看日志是否出现 `shutting down` 且无数据损坏；对比 NSSM `AppStopMethodConsole` 取值 |
| 7 | 杀毒/EDR 干扰 | 每次解码都会拉起 `ysmcloset-worker.exe` 子进程，可能被 AV 拦截或大幅拖慢 | 在目标机装好 AV 后跑一次全量扫描+解码，记录耗时与拦截日志 |
| 8 | 时间戳精度 | NTFS 100 ns vs `mtime_ns` 语义；变更检测（mtime+size+digest）是否会抖动未验证 | 连续两次扫描同一未变更目录，确认第二次没有产生“变更”来源 |
| 9 | 控制台中文 | `cmd.exe` 默认代码页不是 UTF-8，CLI 日志/一次性口令可能出现乱码（数据库侧不受影响） | `chcp 65001` 后再看；或把输出重定向到文件用 UTF-8 编辑器看 |
| 10 | 未在 Windows 上跑的测试 | 本仓库 CI 只跑 Linux；Windows 专属路径（盘符、UNC 拒绝、服务化）没有测试覆盖 | 至少人工执行 `user-init → serve → 登录 → 扫码 → 预览 → backup/restore` 全流程并留档 |

## 7. 本机能做的校验（已做）

- 交叉编译成功，产物是合法 PE32+：
  前两字节 `MZ`，`e_lfanew` 处为 `PE\0\0`，`Machine = 0x8664`（x86-64）。
  校验方式（不依赖 `file`）：

```bash
head -c 2 dist/win/bin/ysmcloset.exe                      # MZ
od -An -tx1 -j 60 -N 4 dist/win/bin/ysmcloset.exe         # e_lfanew（小端）
od -An -tx1 -j $(( $(od -An -tu4 -j 60 -N 4 dist/win/bin/ysmcloset.exe) )) -N 6 dist/win/bin/ysmcloset.exe
# 期望：50 45 00 00 64 86   → "PE\0\0" + Machine=0x8664
```

- `sha256sum` 写进 `SHA256SUMS`（`scripts/build-release.sh` 自动生成）。

**这些只证明“编出了 Windows 可执行文件”，不证明它在 Windows 上能跑。**

## 8. 升级与回滚（Windows）

```powershell
# 1) 升级前备份（在装了 mariadb-client 的机器上，或 MariaDB 服务器本机）
& "C:\Program Files\MariaDB 10.11\bin\mariadb-dump.exe" --single-transaction --databases ysmcloset > C:\backup\ysmcloset-2026-11-20.sql

# 2) 停服，替换 bin\ 与 web\（保留 data 目录与配置）
nssm stop ysmcloset
# 覆盖 C:\ysmcloset\bin\*.exe、C:\ysmcloset\web\
nssm start ysmcloset
.\bin\ysmcloset.exe doctor        # 看 migrations / models 计数

# 3) 回滚：本项目**没有** down 迁移，回滚 = 恢复备份
nssm stop ysmcloset
& "C:\Program Files\MariaDB 10.11\bin\mariadb.exe" ysmcloset < C:\backup\ysmcloset-2026-11-20.sql
nssm start ysmcloset
```

回滚口径与 Linux 完全一致（证据见 `scripts/upgrade-rollback-drill.sh` 的演练输出）：
**没有 down 迁移；回滚只能恢复备份；旧二进制 + 新 schema 不会被自动检测**。
