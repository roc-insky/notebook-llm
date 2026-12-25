# 部署

notebook 是一个单机服务：一个 Go 二进制、一个数据目录、一个由 systemd 用户级
unit 拉起的 Web 服务，以及同一台机器上的 PostgreSQL 17（Docker 容器，只监听
`127.0.0.1:5432`）。密码用 argon2id 校验，数据库里的 session token 只存 SHA-256。
没有 nginx，没有对外端口。

## 服务器上的目录

| 路径 | 属主 / 权限 | 内容 |
| --- | --- | --- |
| `/opt/notebook/notebook` | root 0755 | 交叉编译出的 linux/amd64 二进制 |
| `/opt/notebook/chrome/` | root，`a+rX` | 整份 chrome-headless-shell（含 `icudtl.dat` 与 `.so`） |
| `/opt/notebook/notebook-backup.sh` | root 0755 | 备份包装脚本（见下文） |
| `/home/ubuntu/.config/notebook/env` | ubuntu 0600 | `NOTEBOOK_DATABASE_URL` 与可选的 `NOTEBOOK_PG_*` 工具路径 |
| `/home/ubuntu/notebook-data/` | ubuntu 0700 | 数据目录：notes/、trash/、backups/、notebook.lock（运行时没有 SQLite） |
| `/home/ubuntu/.config/systemd/user/` | ubuntu | 三个 unit 文件 |
| `/root/notebook-admin-password` | root 0600 | 首次部署时 `user add` 打印的临时密码 |

服务以 unprivileged 用户 `ubuntu`（uid 1001，无 sudo、无 ssh）运行。`/opt/notebook`
归 root 所有，因此部署和升级都由 root 通过 ssh 完成，运行期 ubuntu 只需要读二进制、
chrome 和环境文件。PostgreSQL 的数据放在 Docker 管理的 volume 里，不从 notebook
的数据目录里直接访问。

**环境文件放在数据目录之外**，原因是 `restore` 会重命名并替换整个数据目录（原目录
非空时保留为同级的 `<dataDir>.bak-<时间戳>`，生产为
`/home/ubuntu/notebook-data.bak-<时间戳>`），放在里面的 `NOTEBOOK_DATABASE_URL` 会和被替换的树一起
被搬走。`notebook.service` 和 `notebook-backup.service` 都通过
`EnvironmentFile=/home/ubuntu/.config/notebook/env` 读取它。目录 0700、文件 0600，
属主 ubuntu。

## PostgreSQL 17

生产使用运行在 Docker 里的 PostgreSQL 17，端口只绑定 `127.0.0.1:5432`。数据库服务
不由 `scripts/deploy.sh` 管理，也不由它创建角色或数据库。

### 角色和数据库

以 PostgreSQL 超级用户（例如容器里的 `postgres`）执行：

```sql
CREATE ROLE notebook LOGIN PASSWORD '<强密码>';
CREATE DATABASE notebook OWNER notebook;
```

`notebook` 角色只拥有 `notebook` 这一个库，**不要**授予 `CREATEDB`、
`CREATEROLE` 或 `SUPERUSER`。应用用这个角色连接、建表、跑 schema 迁移；测试需要
临时 schema，但不需要 `CREATEDB`（测试用数据库的 owner 能建 schema 即可，见
[README.md](../README.md#测试)）。

应用连接串：

```
postgres://notebook:<URL编码后的密码>@127.0.0.1:5432/notebook?sslmode=disable
```

端口和地址是服务器上的环回连接；密码里若有 `@`、`:`、`/` 等字符，先做 URL 编码。
`-db` 优先于 `NOTEBOOK_DATABASE_URL`。

### 环境文件

```sh
install -d -m 0700 -o ubuntu -g ubuntu /home/ubuntu/.config/notebook
cat > /home/ubuntu/.config/notebook/env <<'EOF'
NOTEBOOK_DATABASE_URL=postgres://notebook:<URL编码后的密码>@127.0.0.1:5432/notebook?sslmode=disable
# 可选：PG 工具不在 PATH 或机器上有多版本时
# NOTEBOOK_PG_DUMP=/usr/lib/postgresql/17/bin/pg_dump
# NOTEBOOK_PG_RESTORE=/usr/lib/postgresql/17/bin/pg_restore
# NOTEBOOK_PSQL=/usr/lib/postgresql/17/bin/psql
EOF
chown -R ubuntu:ubuntu /home/ubuntu/.config/notebook
chmod 0600 /home/ubuntu/.config/notebook/env
```

**权限必须是 0600，属主 ubuntu。** 不要把密码或完整连接串写进 unit 文件、命令行
参数、日志或 git。改完环境文件后重启 `notebook.service` 即可；`notebook-backup.service`
是 oneshot，下次触发时由 systemd 重新读取。

在服务器上以 ubuntu 身份跑需要数据库的命令时，可以定义一个加载环境文件的函数：

```sh
nb() {
  runuser -u ubuntu -- bash -c \
    'set -a; . /home/ubuntu/.config/notebook/env; set +a; exec /opt/notebook/notebook "$@"' \
    _ "$@"
}
```

### PostgreSQL 17 客户端工具

备份和恢复直接调用宿主机上的客户端二进制，以 root 安装（Ubuntu 仓库自带的版本
通常不是 17，需要 PGDG 源）：

```sh
apt-get install -y postgresql-client-17
pg_dump --version     # 必须是 17.x
pg_restore --version  # 必须是 17.x
psql --version        # 必须是 17.x
```

- 备份只需要 `pg_dump`；**恢复需要 `pg_restore` 和 `psql`，`psql` 是硬依赖**，只装
  `pg_restore` 不够。
- 三者的主版本必须等于服务器主版本（当前 17）。版本不符或找不到时，`backup` 在写快照
  前失败（打开数据库时仍可能先升级旧 schema），`restore` 在暂存笔记树或改动数据库前
  失败。
- 二进制不在 `PATH`、或机器上有多个版本时，在环境文件里设置
  `NOTEBOOK_PG_DUMP`、`NOTEBOOK_PG_RESTORE`、`NOTEBOOK_PSQL`（只有环境变量，没有对应
  的 `-pg-*` 命令行开关）。

## 首次部署与升级

先完成上面的 PostgreSQL 角色/库、环境文件和 PG 17 客户端工具，再部署二进制。
**顺序很重要**：`scripts/deploy.sh` 只安装二进制、chrome、三个 unit 和备份脚本，
不会创建数据库角色、数据库或环境文件，也不会安装 PostgreSQL 工具；环境文件缺失或
数据库连不上时，服务起不来，脚本会以非 0 退出。

在仓库根目录执行：

```sh
scripts/deploy.sh                 # 编译 + 安装二进制/chrome/units + 重启
scripts/deploy.sh --skip-chrome   # 只升级二进制和 units
```

脚本是幂等的：交叉编译 `dist/notebook`，scp 到 `/opt/notebook/notebook`，chrome
只在缺失或版本变化时重拷（262 MB，见 `CHROME_VERSION` / `CHROME_SRC` 变量），
刷新三个 unit，`loginctl enable-linger ubuntu`，以 ubuntu 身份 `daemon-reload`、
`enable`、`restart`，最后等 `/healthz` 并打印一行状态。失败时退出码非 0。

可覆盖的环境变量：`SSH_HOST`（默认 `root@45.145.229.23`）、`SSH_PORT`（默认
`28858`）、`SSH_KEY`（默认 `~/.ssh/id_ed25519`）、`CHROME_SRC`、`CHROME_VERSION`。

首次部署后需要创建管理员（服务必须先停，数据目录的 flock 是排它的；`user add`
还需要数据库 URL）：

```sh
# root 在服务器上。user / reindex / render / backup / restore / purge /
# migrate-sqlite 等命令都要对数据目录加排它 flock（reindex -dry-run 只读例外），
# 所以必须先停服务；这也是部署脚本启动服务后 user add 会报
# "another notebook process holds the data directory" 的原因。
uid=$(id -u ubuntu)
svc() { runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" \
  DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user "$@"; }
nb() { runuser -u ubuntu -- bash -c \
  'set -a; . /home/ubuntu/.config/notebook/env; set +a; exec /opt/notebook/notebook "$@"' _ "$@"; }

svc stop notebook.service
pw=$(nb user add -data /home/ubuntu/notebook-data -username admin -admin)
printf '%s' "$pw" > /root/notebook-admin-password   # 0600；不要打印、不要进 git
chmod 0600 /root/notebook-admin-password
unset pw
svc start notebook.service
```

登录后第一件事是改密码（界面里的账号设置），临时密码随即作废。日常的建号、重置密码、
停用/启用在 `/admin/users` 页面里做，不需要停服务；CLI 的 `user` 动词仍然要独占数据目录，
所以只在服务停止时使用。

## 从 SQLite 迁移到 PostgreSQL

这是一次性、单向的迁移。旧版本的数据目录里有 `notebook.db`；新版本运行时不再读它，
只把笔记文件作为正文真相，关系数据全部进 PostgreSQL。迁移命令：

```
notebook migrate-sqlite -data /home/ubuntu/notebook-data -db "$NOTEBOOK_DATABASE_URL"
```

它要求目标 PostgreSQL 数据库**为空**（10 张业务表 `users`、`sessions`、`api_tokens`、
`audit_log`、`notes`、`share_links`、`tags`、`note_tags`、`tag_share_links`、`settings`
都没有数据；另有 `schema_migrations` 记录 schema 版本），在一个事务里写入全部表、
校验计数和关键字段；提交之后，再把 `notes/` 与 `trash/` 里 `note.md` 的旧 `tagIds`
去掉（不改 revision、标题和正文），最后把旧库和它的 SQLite sidecar 一起改名为
`notebook.db.migrated-<UTC 时间戳>`（`-wal`/`-shm` 分别改名为
`notebook.db.migrated-<UTC 时间戳>-wal` 和 `-shm`，不会删除）。`-wal` 可能包含尚未
checkpoint 进主库的已提交数据，归档时必须和主库放在一起；三个文件保持同一前缀才能在
回滚时被 SQLite 一致地打开。目标非空（任一业务表有行）
时直接拒绝，不改笔记文件、不改旧库；数据库 schema 比当前二进制新时也会拒绝，旧的
空 schema 会先由命令升级到当前版本再迁移。

### 迁移前

1. 确认 PostgreSQL 17 角色/库、环境文件和 PG 17 客户端工具已经就绪，目标库刚创建、
   为空。
2. 在本机编译新二进制并**暂存到另一个路径**，不要覆盖生产正在用的
   `/opt/notebook/notebook`（可以用和 `scripts/deploy.sh` 相同的方式交叉编译后
   `scp` 到 `/opt/notebook/notebook-pg`，再 `chmod 0755`；SSH 主机/端口/密钥按
   `SSH_HOST`/`SSH_PORT`/`SSH_KEY` 的实际值调整）。
3. 迁移期间服务和备份定时器必须停止/停用；先把旧数据和新数据都留一份可回滚的副本。

### 步骤

```sh
# root 在服务器上
uid=$(id -u ubuntu)
svc() { runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" \
  DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user "$@"; }

# 1. 停用备份定时器（防止迁移期间触发备份脚本并重启服务），再停服务
svc disable --now notebook-backup.timer
svc stop notebook.service

# 2. 保留旧二进制（回滚用），再让旧二进制做一份迁移前完整快照。
#    旧版本的快照是 v1：包含 notebook.db、notes.tar.zst、manifest.json。
cp -a /opt/notebook/notebook /opt/notebook/notebook-pre-pg
runuser -u ubuntu -- /opt/notebook/notebook backup -data /home/ubuntu/notebook-data

# 3. 把这份快照拷出 backups/，避免以后被保留策略（14 份旧快照 + 新快照）清掉。
ts=$(ls -1t /home/ubuntu/notebook-data/backups | head -n 1)
install -d -o ubuntu -g ubuntu -m 0700 /home/ubuntu/notebook-pre-pg
cp -a "/home/ubuntu/notebook-data/backups/$ts" /home/ubuntu/notebook-pre-pg/
echo "$ts"

# 4. 用暂存的新二进制迁移（目标是空库；DSN 从环境文件读，也可用 -db 显式传入）。
runuser -u ubuntu -- bash -c \
  'set -a; . /home/ubuntu/.config/notebook/env; set +a; \
   exec /opt/notebook/notebook-pg migrate-sqlite \
     -data /home/ubuntu/notebook-data -db "$NOTEBOOK_DATABASE_URL"'
```

迁移会打印一份摘要，逐项核对后再继续：

- `tables: ...`：每张表的行数，应和迁移前的量级一致；
- `associations=...`：按笔记文件重建的标签关联数；`ignored_unknown` 是文件里的 `tagIds`
  引用了旧库里不存在的标签，`ignored_foreign` 是引用了属于其他账号的标签；`file_only`
  是文件里有、旧库没有的关联；`dropped_db_only`/`dropped:` 是旧库有而文件里没有、因此
  被丢弃的关联；
- `missing_note_files`：旧库里有 `notes` 行、且至少有一条旧 `note_tags` 关联，但数据目录里找不到 `note.md` 的笔记；没有旧关联的缺失笔记不会出现在摘要里；
- `stripped_files`：清掉了 `tagIds` 的笔记文件数；
- `archive:`：旧库被改名后的主库路径（没有可归档的库时可能显示 `-`）；同目录下
  同前缀的 `-wal`/`-shm` 是随主库一起归档的 sidecar。

**不要忽略 `dropped:` 或 `missing_note:` 行。** 摘要不会列出没有旧关联的缺失笔记，迁移前应另行核对旧库 `notes` 行与数据目录里的 `note.md`。迁移失败时先不要启动新服务，也不要
删除旧二进制和迁移前快照。如果失败发生在数据库提交之前，PostgreSQL 事务回滚，SQLite
库和笔记文件保持原样；修正目标库/环境后可以重新运行（目标库仍需为空）。如果摘要已经
打印、但命令仍因提交后的去 `tagIds` 或归档旧库失败而返回非零，那么数据库其实已经提交，
不能直接重跑 `migrate-sqlite`（目标不再为空）：按错误修正文件权限或残留的旧库，必要时
从迁移前快照回滚；新二进制读取时会忽略残留的 `tagIds`。

迁移成功后安装新二进制和带 `EnvironmentFile` 的 unit 并启动服务（服务当前是停止的，
`restart` 会直接启动它）：

```sh
# 在仓库根目录（本机）
scripts/deploy.sh --skip-chrome
```

`scripts/deploy.sh` 末尾会执行 `systemctl --user enable --now notebook-backup.timer`，把定时器重新启用；为了不让备份在验证期间停/重启服务，部署完成后先再次执行 `svc stop notebook-backup.timer`，全部验证通过后再 `svc enable --now notebook-backup.timer`（等价于 `systemctl --user enable --now notebook-backup.timer`）。

### 验证清单

- [ ] `systemctl --user status notebook.service` 是 active，`/healthz` 返回 200；
      `journalctl --user -u notebook -n 100` 没有启动、数据库或迁移相关错误。
- [ ] 能登录；笔记总数、回收站条目与迁移摘要一致。
- [ ] 打开一篇带标签的笔记，标签显示正确；标签页的标签目录和每个标签下的笔记数与
      迁移前一致；按标签过滤、搜索、分页正常。
- [ ] 新建笔记、编辑并保存、移动到回收站/恢复、删除标签、标签改名；确认 `note.md`
      不再写 `tagIds`，`notes` 表和 `note_tags` 表同步变化。
- [ ] 单篇分享 `/s/` 和标签合集 `/collections/` 链接可以打开；重新生成一次合集链接
      并访问。
- [ ] 上传图片、渲染含 mermaid 的笔记、`force=1` 保存（412 冲突）正常。
- [ ] 手动触发一次备份，确认新快照是 v2 格式（见下文「备份」），并能用 `pg_restore`
      读取 `notebook.dump`。
- [ ] 测试一次恢复流程（可在非生产库/副本上），确认恢复日志和 `<dataDir>.bak-*` 行为符合
      预期。
- [ ] 全部验证通过后重新启用备份定时器：`svc enable --now notebook-backup.timer`；
      `systemctl --user list-timers` 能看到下一次触发时间。

全部验证通过后再删除多余的 staging 文件，但**保留 `/opt/notebook/notebook-pre-pg`
和 `/home/ubuntu/notebook-pre-pg/` 下的 v1 快照**，直到确定不再需要回滚。

### 回滚

回滚到迁移前的 SQLite 版本必须用旧二进制和迁移前快照；新二进制拒绝 v1 快照：

```sh
# root 在服务器上
uid=$(id -u ubuntu)
svc() { runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" \
  DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user "$@"; }

# 迁移时已停用备份定时器；回滚期间保持停用
svc disable --now notebook-backup.timer
svc stop notebook.service

# 用步骤 3 打印的时间戳；不要留空
ts=<步骤 3 打印的时间戳>
snap="/home/ubuntu/notebook-pre-pg/$ts"
runuser -u ubuntu -- /opt/notebook/notebook-pre-pg restore \
  "$snap" -data /home/ubuntu/notebook-data -force
```

然后换回旧二进制和旧 unit：最简单是在迁移前的 commit 上重新运行
`scripts/deploy.sh`（先停服务、完成上面的恢复），或手工把
`/opt/notebook/notebook-pre-pg` 安装回 `/opt/notebook/notebook` 并恢复旧 unit 后
`svc start notebook.service`。旧 unit 没有 `EnvironmentFile`；即使新 unit 还在，
多出来的环境变量对旧二进制也无影响，但建议一起换回以免混淆。

回滚完成、旧服务确认正常后，重新启用备份定时器：`svc enable --now notebook-backup.timer`（等价于 `systemctl --user enable --now notebook-backup.timer`）。

如果不用迁移前快照、而是直接用 `notebook.db.migrated-<UTC 时间戳>` 归档恢复旧版本，
必须把主库和同前缀的 `-wal`/`-shm` **三个文件一起**复制回数据目录并恢复为
`notebook.db`、`notebook.db-wal`、`notebook.db-shm` 的名称；只拷主库会丢掉只在 WAL
里的已提交数据。

回滚**不会**清理已经写进 PostgreSQL 的数据。下次重试迁移时，目标库必须重新变空：
删掉并重建数据库（`DROP DATABASE notebook; CREATE DATABASE notebook OWNER notebook;`），
或者恢复到迁移前的状态。

## 查看状态与日志

```sh
runuser -u ubuntu -- env XDG_RUNTIME_DIR=/run/user/1001 \
  DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus \
  systemctl --user status notebook.service
```

ubuntu 用户登录后（或 root 用上面的 `runuser` 包装）也可以直接用：

```sh
journalctl --user -u notebook -f          # 实时日志
journalctl --user -u notebook --since today
journalctl --user -u notebook-backup      # 备份任务的日志
systemctl --user list-timers              # 下次备份时间
```

unit 用 journald 收集输出（`StandardOutput=journal`），不写文件日志。

## 访问方式：ssh 隧道

服务只监听 `127.0.0.1:8087`，不对外网开放。从本机建隧道：

```sh
ssh -i ~/.ssh/id_ed25519 -N -L 8087:127.0.0.1:8087 root@45.145.229.23 -p 28858
```

然后浏览器打开 <http://127.0.0.1:8087>。本机的 8087 被占用时改隧道左侧端口，
例如 `-L 9087:127.0.0.1:8087`，访问 <http://127.0.0.1:9087>。端口 28858 是这台
机器的 ssh 端口，不是 notebook 的端口。

```sh
ss -ltnp | grep 8087     # 确认只有 127.0.0.1:8087，没有 0.0.0.0
```

PostgreSQL 的 5432 也只应绑定在 `127.0.0.1`，不要对外网开放。

## 访问日志与分享 token

每个数据目录只运行一个 `notebook serve` 实例。启动时取得目录级排他锁；不要让多个实例通过不同数据目录共享同一个 PostgreSQL 数据库或笔记目录。公开范围确认和笔记写入在单进程内串行。

单篇分享 `/s/<token>/` 与标签合集 `/collections/<token>/` 都是能力链接：token 在 URL
路径里，谁拿到完整链接谁就能读对应内容。应用自身不写访问日志，错误日志和渲染页面也
不包含完整 token（数据库只存 token 的 SHA-256），但**任何位于 notebook 前面的入口**
（nginx、Caddy、隧道网关、负载均衡、WAF、CDN 等）默认都会把完整请求路径写进访问日志、
错误日志或分析日志。上线或变更入口前，逐项完成：

- [ ] 列出实际承载流量的每一个入口（含临时隧道/预览网关）；确认当前部署是否真的没有
      入口代理（现状是 SSH 隧道直连 `127.0.0.1:8087`，没有代理）。
- [ ] 对每个入口关闭 `/collections/` 与 `/s/` 的访问日志，或在写入前把路径中的 token
      脱敏（只保留可识别的前缀/哈希）。例如 nginx：
      `location ^~ /collections/ { access_log off; }` 与
      `location ^~ /s/ { access_log off; }`；Caddy 等按各自的日志过滤/脱敏语法配置。
      代理配置改动由运维单独评审，不在本仓库的部署脚本里。
- [ ] 同时检查该入口的错误日志、上游访问日志、缓存/分析日志与请求追踪（trace）不会记录
      完整路径；下游 notebook 的 journald 日志本身不含访问行。
- [ ] 逐入口验证：在每个入口上生成一条新的测试合集链接和单篇分享链接，请求页面、单篇
      与资源后，用 token 的完整值或 `/collections/`、`/s/` 前缀搜索该入口及其下游的所有
      日志文件/采集系统，确认没有完整 token；验证完撤销测试链接。
- [ ] 不要把含 token 的完整 URL 贴进工单、聊天或 commit；截图前遮住 token。

浏览器历史、Referer（合集响应已带 `Referrer-Policy: no-referrer`，页面 meta 同样设置）、
转发给他人仍可能泄露链接；这是能力链接的固有风险，撤销/替换链接是唯一的止损手段。

## 备份

每天 03:00（服务器本地时区，这台机器当前是 UTC）由 `notebook-backup.timer` 触发
`notebook-backup.service`。`notebook backup` 和 `notebook serve` 都要对数据目录加排它
flock，所以包装脚本 `/opt/notebook/notebook-backup.sh` 的做法仍然是：停服务 → 备份 →
若之前是 active 则重启。停机窗口通常只有几秒。备份服务通过
`EnvironmentFile` 读取同一个数据库 URL 和 PG 工具路径。

快照格式是 v2，在 `/home/ubuntu/notebook-data/backups/<UTC 时间戳>/`：

```
20261224T030000Z/
  notebook.dump   # pg_dump 自定义格式，整个数据库（含 users/tags/notes/关联/分享/settings）
  notes.tar.zst   # notes/ 的 zstd tar（不含 trash/）
  manifest.json   # 格式版本、schema 版本、时间、版本、计数、每个成员的 size + sha256
```

保留最近 14 份旧快照，加上刚生成的快照（稳定状态共 15 份；`keepSnapshots = 14` 是旧快照数，按 mtime 清理）。备份需要 `pg_dump`，主版本必须
和服务器一致；缺失或版本不符时备份在写快照前失败，写到一半失败会清理本次快照目录。
**只备份笔记目录（或只拷
`notes/`、`trash/`）不再足够**：账号、会话、API token、审计、标签目录、笔记-标签关联、
单篇/合集分享链接、设置都只存在 PostgreSQL 里，必须和 `notebook.dump` 一起才算完整。

手动触发一次并检查：

```sh
runuser -u ubuntu -- env XDG_RUNTIME_DIR=/run/user/1001 \
  DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus \
  systemctl --user start notebook-backup.service
journalctl --user -u notebook-backup -n 50
ls -lt /home/ubuntu/notebook-data/backups | head
```

**这不是异地备份。** 快照和原始数据（以及 PostgreSQL 的 Docker volume）在同一台机器
上，磁盘损坏或误删目录时会一起丢失。`notebook backup -offsite DIR` 只在真的存在第二
块盘/另一台机器时才应该接上；当前部署没有配置异地副本。

## 从备份恢复

恢复要求服务停止（数据目录锁，以及 `restore` 会把旧目录改名），并先停用备份定时器
（否则定时任务可能在恢复窗口启动/停止服务）。新二进制可以恢复 v2 快照；v1 快照（含
`notebook.db`）只能由旧二进制恢复。

```sh
# root 在服务器上
uid=$(id -u ubuntu)
svc() { runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" \
  DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user "$@"; }
nb() { runuser -u ubuntu -- bash -c \
  'set -a; . /home/ubuntu/.config/notebook/env; set +a; exec /opt/notebook/notebook "$@"' _ "$@"; }

svc disable --now notebook-backup.timer
svc stop notebook.service

snap=/home/ubuntu/notebook-data/backups/20261224T030000Z
nb restore "$snap" -data /home/ubuntu/notebook-data -force
```

恢复的数据库连接来自环境文件（或 `-db`）。`restore` 会：

1. 校验 `manifest.json` 和每个成员的 size/sha256；
2. 把笔记树解到数据目录旁的暂存目录；
3. 用 `pg_restore --clean --if-exists` 生成 SQL，再用 `psql --single-transaction` 在
   单个事务里应用到 `NOTEBOOK_DATABASE_URL` 指定的库，并在同一事务末尾把
   `tag_share_links` 全部标记为已撤销。**所以 `pg_restore` 和 `psql` 都需要，且主版本
   必须等于服务器主版本（17）；只装 `pg_restore` 不够。**
4. 如果快照的 schema 版本比当前支持的旧，在激活新笔记树前把数据库迁移到当前版本；
   如果比当前二进制支持的版本新，直接拒绝；
5. 最后用目录改名替换 `/home/ubuntu/notebook-data`；原目录非空时保留为同级的
   `<dataDir>.bak-<时间戳>`（生产为 `/home/ubuntu/notebook-data.bak-<时间戳>`，确认无误后
   手工删除）。空目录或不存在的数据目录不会留下 `.bak-*`。

数据库提交和目录改名不是一个原子事务。`restore` 会在数据目录旁写恢复日志
`/home/ubuntu/notebook-data.restore.json`：

- 在数据库提交前失败：`psql` 事务回滚，旧数据目录不动，暂存目录和日志会被清理；
- 数据库已提交、目录替换完成前中断：日志保留；下一次 `serve` 或任何访问数据目录的
  命令（`user`、`reindex`、`render`、`backup`、`restore`、`purge`、`migrate-sqlite`）会先自动
  完成这次恢复，再继续执行。日志存在期间不要再启动第二个实例，也不要手工删除日志或
  数据目录旁的暂存目录。

恢复完成后（如果启动命令没有自动完成，按提示处理）确认数据目录和数据库就绪：

```sh
nb reindex -data /home/ubuntu/notebook-data
svc start notebook.service

# 恢复完成、服务确认正常后重新启用备份定时器
svc enable --now notebook-backup.timer
```

`reindex` 只重建 `notes` 索引，不重建账号、标签目录、关联、分享链接或设置；这些来自
恢复出的数据库 dump。恢复后打开一条含 mermaid 的笔记，确认渲染正常。
`notebook render -all` 只是把所有笔记重新排入队列，重启服务后才由 worker 逐个重渲；
停机窗口内不会发生渲染。

**恢复会让全部标签合集链接失效。** `restore` 在激活恢复后的数据库之前会撤销其中所有
合集分享链接（`tag_share_links` 全部标记为已撤销；单篇 `/s/` 链接保持原有行为），所以
恢复完成后旧合集地址一律 404，需要在「标签」页重新生成并把新链接发给收件人。标签、
笔记与标签的关联本身会随备份恢复。

## 冒烟测试

服务运行中，在服务器上执行（密码从 0600 文件读，不出现在 argv 里）：

```sh
NOTEBOOK_PASSWORD_FILE=/root/notebook-admin-password \
  BASE=http://127.0.0.1:8087 scripts/smoke.sh
```

它依次验证：`/healthz`、登录、创建含 mermaid 的笔记、产物出现 `<svg` 且没有
`<script`、PNG 上传后按 `image/png` 取回、旧 revision 被 412 拒绝、`force=1`
覆盖、删除进回收站再恢复。全部通过时最后一行是 `SMOKE OK`。

## 更新与回滚

- 更新：`scripts/deploy.sh`（只改二进制时加 `--skip-chrome`）。
- 同代 PostgreSQL 版本内回滚二进制：用上一个 commit 重新 `scripts/deploy.sh`，或在服务器
  上把 `/opt/notebook/notebook` 换回旧文件，然后以 ubuntu 身份用 `runuser` +
  `XDG_RUNTIME_DIR` `systemctl --user restart notebook`。如果旧二进制支持的 schema 版本
  比当前数据库旧，启动会被拒绝；这时需要从 schema 版本兼容的快照恢复，或先用旧二进制
  完成数据恢复。不要只换二进制而保留不兼容的 schema。
- 回滚到 PostgreSQL 之前的版本：见「从 SQLite 迁移到 PostgreSQL」的「回滚」，必须使用
  `/opt/notebook/notebook-pre-pg` 和迁移前的 v1 快照。
- 数据模式/快照格式变更时，回滚二进制前先从 `backups/` 恢复对应快照；注意 v1 快照只
  能用旧二进制恢复。
