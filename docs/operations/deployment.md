# 部署指南（M4）

适用版本：M4 之前的最新提交｜存储后端：MariaDB 10.11+（备选 SQLite，见 runbook §11）
文档口径：设计稿 §2「架构与部署」、§9 M4「三种部署全量验收」、`docs/adr/0001-storage-mariadb.md`

> **这份文档的诚实边界**：本机是 Linux x64，**没有** docker / podman、**没有** systemd、
> **没有** zip 工具，也**没有** Windows。所以下面只有「桌面发行包（Linux x64）」这一形态是
> 真正跑过的；systemd、OCI、Windows 三种都**未验证**，只给了可复制步骤和复验命令。
> 凡是写「已验证」的地方，都能在本文里找到对应的命令输出或脚本；凡是写「未验证」的地方，
> 都写了原因。不要把这份文档当成四种形态都已验收的证明。

## 0. 验证状态总表（先看这张表）

| 形态 | 状态 | 证据 / 原因 |
|---|---|---|
| 桌面发行包（Linux x64，tar.gz） | **已验证** | `scripts/build-release.sh` 产出并解包实跑：`user-init` → `serve` → `/healthz` 200 → `SIGTERM` 退出码 0（§2） |
| 桌面发行包（Windows 11 x64，zip） | **未验证** | 只有交叉编译（PE32+ Machine=0x8664 已校验）；本机无 Windows，未实机运行。见 `packaging/windows/README.md` |
| systemd（无头 Linux） | **未验证** | 本机无 systemd（无 `systemctl`/`systemd-analyze`）；单元文件只做人工审查。它所依赖的应用行为（SIGTERM 优雅停止、数据目录唯一写入点、worker 同目录）已单独验证（§3.2） |
| OCI 容器（docker / compose） | **未验证** | 本机无 docker/podman/containerd，无法 `docker build`；Dockerfile 只做人工逐行审查（`packaging/docker/REVIEW.md`） |
| 升级（旧库 → 当前迁移） | **已验证** | `scripts/upgrade-rollback-drill.sh`（临时库，13 步全 PASS，见 §6.3 与脚本输出） |
| 回滚（→ 备份点） | **已验证** | 同一演练的「备份→破坏→恢复」步；同时确认**没有** down 迁移，回滚口径 = 恢复备份（§7） |
| 备份/恢复（MariaDB） | **已验证** | `scripts/backup-restore-drill.sh` + 升级演练里的同类步骤 |
| 负载与权限回归 | **不在本 shard 范围** | 由回归 shard 负责；本节只给运维侧验收口径（§8） |

## 1. 通用前置（三种形态都要满足）

### 1.1 MariaDB

- MariaDB **10.11+**（本机实测 `10.11.18-MariaDB-0+deb12u1`）。
- 库与账号（口令换成自己的；生产按最小权限给）：

```sql
CREATE DATABASE ysmcloset CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'ysmcloset'@'%' IDENTIFIED BY '<强口令>';
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, ALTER, INDEX, REFERENCES ON ysmcloset.* TO 'ysmcloset'@'%';
```

- **必须 `utf8mb4_bin`**：归一（NFKC + casefold）在应用层做，库层不得再做大小写/重音折叠。
- 迁移在服务启动时自动执行（`schema_migrations` 表），所以账号需要 `CREATE/ALTER/INDEX/REFERENCES`。
- DSN 通过 `--db-dsn` 或环境变量 `YSMCLOSET_DB_DSN` 提供，**没有隐式默认值**：

```text
ysmcloset:<口令>@tcp(127.0.0.1:3306)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true
```

  口令里的 `@ : / ?` 必须 percent-encode。容器内主机名写服务名（如 `mariadb`）而不是 `127.0.0.1`。

### 1.2 文件系统

| 路径 | 内容 | 要求 |
|---|---|---|
| `<data-dir>/data` | 运行期数据目录（`internal/wire` 启动时创建；当前版本没有实际写入，保留给后续运行期文件） | 可写、**不得**放 SMB/NFS（设计稿 §2） |
| `<data-dir>/cache` | 预览缓存（IR/贴图），可重建 | 可写、可清空 |
| `<data-dir>/cache/.staging` | 每次解码的暂存目录（worker 的 `TMPDIR`） | 可写 |
| `<web-dir>` | 前端静态目录（`index.html` + `assets/`） | **必须存在**，见 §9「已知问题 1」 |
| 源模型目录 | 扫描的根 | 默认**只读**；仅当该根显式开启 `filenameTags` 时会被重命名（ADR 0002） |

数据库不在 `<data-dir>` 里。**权威状态在 MariaDB**，`<data-dir>` 只有可重建的缓存。

### 1.3 一次性管理员

三形态通用（口令只打印一次）：

```bash
ysmcloset user-init --data-dir <data-dir> --username admin     # 需要 YSMCLOSET_DB_DSN
```

### 1.4 监听与入口

- 默认只监听 `127.0.0.1:8080`。对外一律走同机 HTTPS 反代或 SSH 隧道；反代必须精确配置
  可信代理与外部 Origin（`--allowed-origins`），生产必须加 `--secure-cookie`。
- 健康检查 `GET /healthz` 只返回 `{"status":"ok","version":...}`，不暴露库存量。

## 2. 形态一：桌面发行包（ZIP / tar.gz）——**已验证（Linux x64）**

### 2.1 生成发行物

```bash
. scripts/env.sh
scripts/build-release.sh                     # 版本号默认取 git describe
# 产物：dist/release/ysmcloset-<version>-{linux-amd64.tar.gz,linux-arm64.tar.gz,windows-amd64.zip}
#       dist/release/{SHA256SUMS,VERSION.txt}
```

实测输出（2026-11-20，本机）：

```text
== 2) 交叉编译（linux/amd64、windows/amd64、linux/arm64） ==
   PASS linux/amd64：13877410 + 3403938 字节
   PASS windows/amd64：14064640 + 3044352 字节
   PASS linux/arm64：13041826 + 3276962 字节
== 6) 校验产物（归档条目 / ELF 与 PE 头 / 解包后实跑） ==
   PASS linux/amd64：ELF e_machine=0x3e
   PASS windows/amd64：两个 PE32+ 都是 0x8664（x86-64）
   PASS linux/arm64：ELF e_machine=0xb7（AArch64）
   PASS zip 回读：32 entries, 18034809 bytes uncompressed
   PASS tar.gz 回读：33 个条目
   PASS 解包后实跑：bin/ysmcloset version → 4688f48-dirty
```

发行包结构：

```text
ysmcloset-<version>-<os>-<arch>/
  bin/ysmcloset[.exe]          服务与运维 CLI
  bin/ysmcloset-worker[.exe]   解析 worker（必须与 ysmcloset 同目录）
  web/                   前端静态目录
  docs/operations/{deployment,runbook}.md
  packaging/             systemd 单元、Dockerfile/compose、Windows 说明
  VERSION.txt            版本 / commit / 构建时间 / 已验收与未验收的目标
```

### 2.2 首次部署（Linux x64，实测流程）

```bash
tar -xzf ysmcloset-<version>-linux-amd64.tar.gz
cd ysmcloset-<version>-linux-amd64

export YSMCLOSET_DB_DSN='ysmcloset:<口令>@tcp(127.0.0.1:3306)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true'

bin/ysmcloset user-init --data-dir ~/.local/share/ysmcloset --username admin
bin/ysmcloset serve --data-dir ~/.local/share/ysmcloset --web-dir ./web --addr 127.0.0.1:8080
# 浏览器打开 http://127.0.0.1:8080
```

实测（同一份 tar.gz 解包后执行）：

```text
已创建账户 admin（角色 admin）
一次性口令（只显示这一次，请立即保存）：
    ZVce82fiqTONHHM_Ec5ngW_P

healthz: {"status":"ok","version":"4688f48-dirty"}
/ (SPA): 200
SIGTERM exit=0
level=INFO msg=listening addr=127.0.0.1:18799
level=INFO msg="shutting down"
```

要点：

- `--open` **不生效**：本版实现里它是显式空操作（`cmd/ysmcloset/main.go` 的 `_ = openBrowser`）。
  桌面便利性请自己写快捷方式（先起服务再打开 `http://127.0.0.1:8080`）。
- `Ctrl-C` / `kill -TERM` 会走优雅停止（内部最多等 10s），退出码 0。
- 数据目录会自建 `data/`、`cache/`、`cache/.staging`；不需要手工建。

### 2.3 Windows

见 `packaging/windows/README.md`（**未验证**）：交叉编译命令、NSSM / 计划任务服务化、
以及 10 条已知未验证项（worker 同目录不带 `.exe`、junction、路径大小写、长路径、无沙箱等）。

## 3. 形态二：systemd（无头 Linux）——**未验证（本机无 systemd）**

### 3.1 单元文件

见 `packaging/systemd/ysmcloset.service`。它的关键约束：

| 指令 | 值 | 为什么 |
|---|---|---|
| `User` / `Group` | `ysmcloset` / `ysmcloset` | 非特权账号；数据目录属主 |
| `EnvironmentFile` | `/etc/ysmcloset/ysmcloset.env` | `YSMCLOSET_DB_DSN` 只在这一处配置，`ExecStart` 不重复 `--db-dsn` |
| `ExecStart` | `/opt/ysmcloset/ysmcloset serve --addr 127.0.0.1:8080 --data-dir /var/lib/ysmcloset --web-dir /opt/ysmcloset/web` | 默认只监听 loopback |
| `ExecStartPre` | 检查 `/opt/ysmcloset/web/index.html` 存在 | `--web-dir` 不存在时 `serve` 会 panic（§9 问题 1），先把它变成可读的启动失败 |
| `NoNewPrivileges` | `yes` | 禁止 setuid 提权 |
| `ProtectSystem` | `strict` | 整棵树只读，只留 `ReadWritePaths` |
| `ReadWritePaths` | `/var/lib/ysmcloset` | 服务唯一需要写的路径（`data/`、`cache/`、`cache/.staging`） |
| `StateDirectory` | `ysmcloset` | 由 systemd 建 `/var/lib/ysmcloset` 并 chown，省掉手工 mkdir |
| `Restart` / `RestartSec` | `on-failure` / `5s` | 数据库不可用时退避重试，不做无限紧循环 |
| `KillSignal` | `SIGTERM` | `ysmcloset` 只监听 `SIGTERM`/`os.Interrupt` |
| `TimeoutStopSec` | `30s` | 必须 > 应用内部 10s 停机超时，否则优雅停止会被 SIGKILL 打断 |
| `KillMode` | `mixed` | SIGTERM 只给主进程；超时后再整组 SIGKILL，避免 worker 变孤儿 |

**`ysmcloset-worker` 不需要单独的单元**：它不是常驻进程，而是 `ysmcloset serve` 的作业循环在每次解码时
按任务拉起（`internal/formats/worker.go` 的 `ProcessRunner`），完成后退出；生命周期归服务单元管。
给它单独建常驻单元只会造出「没有任务却常驻」或「停服漏杀」的问题。

**系统级限制有行为副作用**：`RestrictNamespaces=yes` 会拒掉 `unshare(CLONE_NEWUSER)`，而
`internal/platform` 的沙箱能力探测正是用它试探（`ysmcloset doctor` 里的 `userns`/`decodeAllowed`）。
副作用是：未标记可信的根一律「只索引、不产预览」。要保留沙箱内解码就把这一行改成
`RestrictNamespaces=~user`，并用 `ysmcloset doctor` 复核 `decodeAllowed`——这一步本环境无法实测。

### 3.2 哪些部分其实已经验证过（但仍不足以标“已验证”）

| 应用侧行为 | 怎么验的 | 结果 |
|---|---|---|
| `SIGTERM` → 优雅停止、退出码 0 | 解包发行物后 `kill -TERM`，`wait` 取退出码 | 退出码 0，日志 `shutting down` |
| 内部停机超时 10s | 读 `cmd/ysmcloset/main.go`（`Shutdown` 用 `10*time.Second`） | 因此 `TimeoutStopSec=30s` |
| 只写 `<data-dir>` | 实测数据目录内容 + 读 `internal/wire`（只 `MkdirAll(<data>/data)`、`<data>/cache`、`<data>/cache/.staging`） | 唯一写入点 |
| worker 必须与 `ysmcloset` 同目录 | 读 `internal/wire` 的 `workerPath()` | 先同目录、再 `PATH` |

### 3.3 安装步骤（**未验证，逐条执行后请回填结果**）

```bash
# 1) 账号与目录
sudo useradd --system --home-dir /var/lib/ysmcloset --shell /usr/sbin/nologin ysmcloset
sudo install -d -o root -g ysmcloset -m 0750 /etc/ysmcloset
sudo install -d -o ysmcloset -g ysmcloset -m 0750 /opt/ysmcloset /opt/ysmcloset/web
sudo install -d -o ysmcloset -g ysmcloset -m 0750 /var/lib/ysmcloset

# 2) 二进制、前端与文档（把发行包内容放进去）
sudo install -m 0755 bin/ysmcloset bin/ysmcloset-worker /opt/ysmcloset/
sudo cp -R web/. /opt/ysmcloset/web/
sudo install -d /opt/ysmcloset/docs/operations
sudo install -m 0644 docs/operations/*.md /opt/ysmcloset/docs/operations/   # 供 Documentation= 指向
sudo chown -R root:root /opt/ysmcloset/bin /opt/ysmcloset/web /opt/ysmcloset/docs   # 只读，属主 root

# 3) 数据库连接串（0640 root:ysmcloset；systemd 以 root 读 EnvironmentFile，服务进程再降权到 ysmcloset）
sudo install -m 0640 -o root -g ysmcloset /dev/null /etc/ysmcloset/ysmcloset.env
sudo tee /etc/ysmcloset/ysmcloset.env >/dev/null <<'EOF'
YSMCLOSET_DB_DSN=ysmcloset:<口令>@tcp(127.0.0.1:3306)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true
EOF

# 4) 单元
sudo install -m 0644 packaging/systemd/ysmcloset.service /etc/systemd/system/ysmcloset.service
sudo systemd-analyze verify /etc/systemd/system/ysmcloset.service
sudo systemctl daemon-reload
sudo systemctl enable --now ysmcloset

# 5) 首次初始化管理员（停服做，避免与运行中的迁移/作业并发）
sudo systemctl stop ysmcloset
sudo -u ysmcloset sh -c 'set -a; . /etc/ysmcloset/ysmcloset.env; set +a; \
  exec /opt/ysmcloset/ysmcloset user-init --data-dir /var/lib/ysmcloset --username admin'
sudo systemctl start ysmcloset

# 6) 验收
curl -s localhost:8080/healthz
systemctl status ysmcloset --no-pager
journalctl -u ysmcloset -n 50
systemd-analyze security ysmcloset            # 记录 exposure 分数
time sudo systemctl stop ysmcloset           # 应远小于 30s，且 journal 有 shutting down
pgrep -a ysmcloset-worker                    # 停服后应为空
```

`ReadWritePaths` 只给 `/var/lib/ysmcloset`。若 DSN 走 unix socket 且连接被拒，先把
`ReadWritePaths=/run/mysqld` 放开再试（单元文件里已留注释，本环境无法实测）。

## 4. 形态三：OCI 容器——**未验证（本机无 docker）**

### 4.1 物料

- `packaging/docker/Dockerfile`：多阶段（前端 → Go → distroless 运行；没有用 scratch，因为要 ca-certificates/tzdata 与 nonroot 用户），两个运行目标：
  - `runtime`（默认，distroless static + nonroot）：最小攻击面，**不含 mariadb 客户端**，
    因此容器内**不能**跑 `ysmcloset backup/restore`；
  - `runtime-debian`：debian-slim + `mariadb-client` + `curl` + `tini`，可在容器内备份/恢复。
- `packaging/docker/compose.yaml`：`mariadb:10.11`（utf8mb4/utf8mb4_bin）+ 应用 + 两个卷。
- `packaging/docker/.dockerignore`：排除 `.toolchain/`（**4.2 GB**）、`.git`、`bin/`、`tests/`、`fixtures/`。
- 逐行审查与离线可验证项：`packaging/docker/REVIEW.md`。

### 4.2 构建与运行

```bash
# .dockerignore 只在构建上下文根生效；本文件放在 packaging/docker/ 下，二选一：
cp packaging/docker/.dockerignore .dockerignore   # 或：docker buildx build --ignorefile packaging/docker/.dockerignore ...

docker build -f packaging/docker/Dockerfile -t ysmcloset:dev .
docker build -f packaging/docker/Dockerfile --target runtime-debian -t ysmcloset:dev-debian .

export YSMCLOSET_DB_PASSWORD='<强口令>' YSMCLOSET_DB_ROOT_PASSWORD='<更强口令>'
docker compose -f packaging/docker/compose.yaml up -d --build
curl -s localhost:8080/healthz

# 首次管理员（distroless 无 shell，用 run --rm 调 ENTRYPOINT 子命令）
docker compose -f packaging/docker/compose.yaml run --rm --no-deps ysmcloset \
  user-init --data-dir /var/lib/ysmcloset --username admin
```

### 4.3 三个必须知道的点

1. **worker 同目录**：镜像把 `ysmcloset` 与 `ysmcloset-worker` 都装到 `/usr/local/bin/`。分开放会导致
   “能启动、能检索、预览永远失败”（`WORKER_START`）。
2. **容器内备份**：默认镜像没有 `mariadb-dump`，`ysmcloset backup` 会以“找不到 mariadb-dump”失败。
   要么用 `runtime-debian` target，要么在宿主机/独立备份作业里跑（§5）。
3. **健康检查语义**：distroless 版 HEALTHCHECK 调的是 `ysmcloset doctor`（只校验数据库连通），
   不是 HTTP 就绪。HTTP 就绪请让反代探 `/healthz`。

## 5. 备份策略

### 5.1 备份什么

| 对象 | 是否在 `ysmcloset backup` 里 | 说明 |
|---|---|---|
| 标签、审核、账户、策略、作业、审计、`schema_migrations` | ✅ | 权威状态，逻辑备份 |
| 预览缓存（IR/贴图） | ❌ | 可重建 |
| 源模型资产 | ❌ | 由运维另行备份（通常已有独立策略） |

备份文件里有**口令哈希与会话摘要**，按敏感数据管理：`chmod 600`、纳入加密与访问审计，
不要放公开对象存储桶。

### 5.2 命令

```bash
# 应用自带（推荐：走 --single-transaction，不锁表）
YSMCLOSET_DB_DSN='...' ysmcloset backup --out /backup/ysmcloset-$(date +%F).sql

# 或直接用数据库工具（不依赖 ysmcloset 二进制；容器/托管库场景更方便）
mariadb-dump --single-transaction --databases ysmcloset > /backup/ysmcloset-$(date +%F).sql
```

### 5.3 建议口径（**策略是建议，不是已验证的自动化**）

- 频率：每日一次全量 + 升级/迁移前必须手工再备一次；保留 30 天，周备份异地一份。
- 校验：备份后立刻 `test -s` 且每月跑一次恢复演练（§5.4）。
- RPO ≈ 24h（取决于备份频率）；RTO：中小库恢复在分钟级（本机 22 KB 级库约 0.5 s，不代表生产）。
- 恢复**之后**必须：重新对账源目录（标记 missing）、失效全部旧会话、重新校验授权绑定。

### 5.4 恢复演练

```bash
scripts/backup-restore-drill.sh        # 临时库：备份 → 写脏数据 → 恢复 → 计数比对
scripts/upgrade-rollback-drill.sh      # 临时库：旧形态升级 → 备份 → 破坏 → 恢复
```

两个脚本都**不碰真实数据**（临时库 + `trap` 清理），可重复运行。

## 6. 升级步骤

### 6.1 升级前

```bash
# 1) 记录现场
ysmcloset doctor --json > /tmp/ysmcloset-doctor-before.json           # 看 migrations / models / users 计数
mysql -N -B -e "SELECT version FROM schema_migrations ORDER BY version"   # 记录 schema 版本

# 2) 备份（必须；不能接受“等升级失败再找备份”）
YSMCLOSET_DB_DSN='...' ysmcloset backup --out /backup/ysmcloset-pre-upgrade-$(date +%F).sql
test -s /backup/ysmcloset-pre-upgrade-$(date +%F).sql

# 3) 记录当前二进制版本（回滚时要拿回同一个）
ysmcloset version
```

### 6.2 三种形态的替换动作

| 形态 | 动作 |
|---|---|
| 桌面包 | 停进程 → 覆盖 `bin/` 与 `web/`（保留 `<data-dir>` 与配置）→ 启动 |
| systemd | `systemctl stop ysmcloset` → 覆盖 `/opt/ysmcloset/{bin,web}` → `systemctl start ysmcloset` |
| OCI | `docker compose pull`/`--build` → `docker compose up -d`（数据卷与数据库不动） |

**替换后首次启动会自动应用未执行的迁移**（`schema_migrations` 里没有的版本）。
迁移可以是 **create 型**（`CREATE TABLE IF NOT EXISTS`）或 **alter 型**（`ALTER TABLE … ADD COLUMN`）：

- alter 型迁移会修改已存在的表（例如 `0003_roots_filename_tags.sql` 给 `roots` 补列），
  既有行取 DDL 默认值（该列默认 0，行为不变）；
- MariaDB 的 DDL 隐式提交，因此 alter 型迁移一律写 `ADD COLUMN IF NOT EXISTS`，
  让「ALTER 成功但版本记录失败」的重跑收敛；SQLite 侧迁移与版本记录同事务提交，天然原子；
- 升级/回滚演练（`scripts/upgrade-rollback-drill.sh`）会自动把新迁移算进已应用版本，
  并在旧库上验证「列补齐 + 旧数据仍可读」。

### 6.3 升级后

```bash
ysmcloset doctor --json                     # migrations 计数、models/users 计数、database: ok
curl -s localhost:8080/healthz
```

升级演练的实测输出（`scripts/upgrade-rollback-drill.sh`，临时库，2026-11-20；此时仓库里有
两个迁移：`0001_init.sql` 与 `0002_sources_relpath_index.sql`）：

```text
== 1) 建旧库：只应用第一个迁移文件 0001_init.sql（版本 1） ==
   NOTE 旧库已就绪：0001_init.sql 的表/索引齐全，版本记录只有 1
== 3) 体检旧库：确认后续迁移引入的对象还不存在（否则演练没意义） ==
   NOTE 旧库：20 张表、版本 1；待补索引 idx_sources_root_relpath 均不存在
== 4) 升级：当前二进制启动，应用待执行的迁移（版本 1 → 2） ==
   NOTE serve(upgrade) 端口 18800，healthz={"status":"ok","version":"dev"}，SIGTERM 退出码 0
== 5) 校验升级结果（旧数据可读 / 待补对象已建 / 版本记录齐全） ==
   NOTE 升级后 20 张表、版本 2；doctor: models=1 revisions=1 users=1 migrations=2
== 8) 备份（一致性快照） ==
   NOTE 备份 22683 字节；users,tags,models,revisions,model_tags,jobs,audit=2,2,1,1,1,1,1
== 10) 回滚 = 从备份恢复（本项目没有 down 迁移，这是唯一的回滚路径） ==
   NOTE 恢复后 users,tags,models,revisions,model_tags,jobs,audit=2,2,1,1,1,1,1；已另存恢复前现场
   合计                                            4115 ms（同机在并发负载下实测波动在 2–5 s）
   演练通过：升级未丢数据、备份恢复回到备份点
```

演练具体校验了（13 步全 PASS）：

1. **旧库是真的旧库**：`0001_init.sql` 用 mariadb 客户端**原样**执行（不是手抄 DDL），
   `schema_migrations` 只记版本 1；体检确认 `0002` 的索引 `idx_sources_root_relpath` 还不存在。
2. **升级只补该补的**：启动后版本 1 → 2、索引被建出来、表数量不变（0002 只加索引）、
   二次启动不重复应用。
3. **旧数据一条不丢**：模型/版本/标签/标签关联/审计/作业/用户行仍在，`row_version`（3 与 7）、
   `published_revision_id` 指针、生成列 `jobs.dedupe_active` 的取值都不变，外键无孤儿。
4. **备份→破坏→恢复**：写入脏标签/脏用户、把显示名改成 `DIRTY`、清空审计后，
   `restore` 让 7 张表的计数完全回到备份点，脏数据消失，且自动另存了 `backup.pre-restore.*.sql`。
5. **回滚口径**：没有 down 迁移；并且「旧二进制 + 未来 schema 版本」不会被检测（记为 NOTE 风险）。

脚本会**动态读取** `migrations/` 目录：以后新增 `0003`，演练自动把版本 3 纳入
「旧库缺少 → 升级后存在」的断言，不需要改脚本；只剩一个迁移时它会直接报错而不是假装通过。

## 7. 回滚

**本项目没有 down 迁移**（二进制里没有 `migrate down/rollback` 子命令）。因此：

```text
回滚 = 停服 → 用升级前的备份恢复 → 启动旧二进制 → 对账源目录 → 失效旧会话
```

```bash
sudo systemctl stop ysmcloset                                        # 或 nssm stop ysmcloset / compose stop ysmcloset
YSMCLOSET_DB_DSN='...' ysmcloset restore --in /backup/ysmcloset-pre-upgrade-2026-11-20.sql
# ↑ restore 会自动把“恢复前现场”另存为 <备份名>.pre-restore.<时间戳>.sql
sudo systemctl start ysmcloset
ysmcloset doctor --json
```

演练已证明（§6.3 第 8–10 步）：备份时点 `users,tags,models,revisions,model_tags,jobs,audit=2,2,1,1,1,1,1`；
写入脏数据后变成 `3,3,...`、显示名被改成 `DIRTY`、审计被清空；`restore` 后**完全回到**
`2,2,1,1,1,1,1`、显示名回到 `旧模型一`、`row_version` 回到 3、脏标签/脏用户消失，且
`backup.pre-restore.*.sql` 确实被另存。

补充一条容易混淆的：**数据库后端的反向迁移**（MariaDB → SQLite）是另一回事，而且当前**不可用**。
`cmd/ysmcloset/migrate_to_sqlite.go` 里写了 `migrate-to-sqlite --to <file>` 子命令、`internal/migrate.RunToSQLite`
也实现了、`tests/migration/reverse_test.go` 还覆盖了往返，但 `cmd/ysmcloset/main.go` 的子命令分派里**没有**
`migrate-to-sqlite` 分支，实测：

```text
$ bin/ysmcloset migrate-to-sqlite --help
未知子命令 "migrate-to-sqlite"      # 退出码 2
```

所以「后端回退」暂时也走不通（同理，`usage()` 里也没有列 `migrate-from-sqlite`）。
即便它接通了，它回退的是**存储后端**，不是 schema 版本——schema 版本的回退仍然只有“恢复备份”。

**回滚必须注意两条（演练中探测到的现状，不是“已解决”）**：

1. **旧二进制 + 新 schema 不会被检测**。把 `schema_migrations` 写进一个未来版本号（如 999）
   后，当前二进制仍能正常启动（它只跳过自己认识的版本）。所以“版本对不上”不会被程序发现，
   必须靠发布记录人工控制：升级前记下 `ysmcloset version` 与 `schema_migrations` 版本，回滚时按记录操作。
2. 恢复只还原数据库。`<data-dir>` 的缓存可以留着（可重建），但如果升级改过缓存布局，
   建议同时清空 `<data-dir>/cache`（不影响权威状态）。

## 8. 负载与权限回归（运维侧口径）

本 shard 不负责压测与权限回归矩阵（由回归 shard 交付）。运维侧只给出验收顺序：

1. `scripts/ci.sh --quick` 全绿（构建、vet、单测、交叉编译）；
2. 权限回归：无组 / 仅 A / 仅 B / A+B / 管理员 / 禁用账号 六种身份，对检索、详情、资源、
   SSE、联想词、分面、待审队列逐个确认无越权（回归 shard 的脚本）；
3. 负载基线：4 vCPU / 8 GiB / 50k 模型 / 250k 标签关联 / 10 并发，预热后关键词+分面 p95 ≤ 300 ms
   （设计稿 §10 的目标值，**不是**已验证数据）。

## 9. 已知问题与发现（本次打包过程中真实遇到的）

### 问题 1（阻断级，未修）：`--web-dir` 不存在时 `serve` 直接 panic

```text
panic: pattern "GET /" (registered at cmd/ysmcloset/main.go:161) conflicts with pattern "/api/v1/" (registered at cmd/ysmcloset/main.go:155):
	GET / matches fewer methods than /api/v1/, but has a more general path pattern
```

`cmd/ysmcloset/main.go` 在 `webDir` 不存在时注册 `mux.HandleFunc("GET /", ...)`，与 `mux.Handle("/api/v1/", api)`
在 Go 1.22+ 的 mux 语义下冲突，进程启动即 panic（**不是**“只提供 API”的降级路径）。

影响：OCI 镜像漏拷前端、systemd 的 `--web-dir` 写错、桌面包只解压了 `bin/`，都会变成“服务起不来”。
缓解（已落地）：systemd 单元加了 `ExecStartPre` 检查；Dockerfile 必然 COPY 前端产物；本文所有启动命令都带 `--web-dir`。
根因修复（不改，属 `cmd/**` 写作用域之外）：把兜底路由改成 `mux.HandleFunc("/", ...)` 并显式判定 `r.URL.Path != "/"`，
或在 `webDir` 缺失时**不注册**根路由而是直接返回带说明的 503。

### 问题 2：`--open` 是空操作

设计稿 §2 说桌面形态 `ysmcloset serve --open` 会打开系统浏览器，实现里是 `_ = openBrowser`（有意不实现）。
发布说明与桌面快捷方式不要依赖它。

### 问题 3：Windows 上同目录找不到 worker

`internal/wire` 的 `workerPath()` 只 `os.Stat(<exe 目录>/ysmcloset-worker)`（**不带 `.exe`**），Windows 上该
查找必然失败；兜底是 `exec.LookPath("ysmcloset-worker")`（按 `PATHEXT` 补全，要求目录在 `PATH` 里）。
发行说明里要求设 `YSMCLOSET_WORKER_PATH=C:\ysmcloset\bin\ysmcloset-worker.exe` 或把 bin 加入 `PATH`（`packaging/windows/README.md` §6）。

### 问题 4：迁移可建表/加索引/补列，但不可回退，且分批执行不是事务

`0001_init.sql` 是 `CREATE TABLE IF NOT EXISTS` / `ADD CONSTRAINT`，`0002` 是 `ADD KEY`，
`0003_roots_filename_tags.sql` 是**第一条 alter 型补列**迁移（`ADD COLUMN IF NOT EXISTS`）。
- 补列对已存在表有效，既有行取 DDL 默认值（`filename_tags` 默认 0，行为不变）；
- MariaDB DDL 隐式提交，所以 alter 型迁移必须写成可重跑的 `IF NOT EXISTS` 形式；
- **没有 down 迁移**：回滚只能靠备份恢复（`ysmcloset restore` 会先另存现场）；
- 演练脚本会自动把新迁移计入「已应用版本」，并在旧库上验证补列后旧数据仍可读
  （`scripts/upgrade-rollback-drill.sh` 第 5 步）。

### 问题 5：distroless 镜像里没有数据库客户端

`ysmcloset backup` / `ysmcloset restore` 依赖 `mariadb-dump` / `mariadb`（`cmd/ysmcloset/dbadmin.go` 的 `findTool`），
distroless 镜像里没有，容器内备份会失败。已提供 `runtime-debian` target 作为出路，文档也给了宿主机备份命令。

### 问题 6：`.dockerignore` 只在构建上下文根生效

本仓库把它放在 `packaging/docker/`（写作用域限制），因此构建时必须 `--ignorefile` 或先复制到仓库根，
否则 4.2 GB 的 `.toolchain/` 会进构建上下文。文件头与 `REVIEW.md` 都写了。

### 问题 7：`pnpm -C web build` 在干净检出上可能因策略检查失败

```text
[ERR_PNPM_IGNORED_BUILDS] Ignored build scripts: puppeteer@25.18.1
[ERROR] Command failed with exit code 1: pnpm install
```

`pnpm run build` 前的依赖校验会以退出码 1 中止。`scripts/build-release.sh` 因此带自动回退
（显式 `tsc` + `vite`），Dockerfile 也用显式调用并加 `--ignore-scripts`。

### 问题 8：`doctor` 里两个平台字段是硬编码

`tlsVerified: false`、`windowsVerified: false` 是写死的（`cmd/ysmcloset/main.go`），不代表真实检测结果；
运维看到 `false` 不要当成“本机 TLS/Windows 有问题”，也不要把它当验收证据。

### 问题 9：systemd 的 `RestrictNamespaces=yes` 会连带关掉沙箱解码

`internal/platform` 用 `unshare(CLONE_NEWUSER)` 探测沙箱能力；`RestrictNamespaces=yes` 把
namespace 创建全部拒掉，探测因此返回 `userns=false`/`decodeAllowed=false`，未标记可信的根
退回「只索引」。安全上更紧，功能上更少——这不是 bug，但**必须在运维文档里说清楚**，
否则会被误报成“预览坏了”。要沙箱解码就改成 `RestrictNamespaces=~user` 并用 `ysmcloset doctor` 复核。
（本环境无 systemd，实际行为未验证；`ysmcloset doctor` 在本机的输出确实是 `userns=false`，
因为容器的 seccomp 已经拒了它——两种拒绝看起来一样。）
