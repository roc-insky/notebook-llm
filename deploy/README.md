# 部署

notebook 是一个单机服务：一个 Go 二进制、一个数据目录、一个由 systemd 用户级
unit 拉起的 Web 服务。密码用 argon2id 校验，数据库里的 session token 只存 SHA-256。
没有 nginx，没有数据库服务，没有对外端口。

## 服务器上的目录

| 路径 | 属主 / 权限 | 内容 |
| --- | --- | --- |
| `/opt/notebook/notebook` | root 0755 | 交叉编译出的 linux/amd64 二进制 |
| `/opt/notebook/chrome/` | root，`a+rX` | 整份 chrome-headless-shell（含 `icudtl.dat` 与 `.so`） |
| `/opt/notebook/notebook-backup.sh` | root 0755 | 备份包装脚本（见下文） |
| `/home/ubuntu/notebook-data/` | ubuntu 0700 | 数据目录：SQLite、notes/、trash/、backups/、notebook.lock |
| `/home/ubuntu/.config/systemd/user/` | ubuntu | 三个 unit 文件 |
| `/root/notebook-admin-password` | root 0600 | 首次部署时 `user add` 打印的临时密码 |

服务以 unprivileged 用户 `ubuntu`（uid 1001，无 sudo、无 ssh）运行。`/opt/notebook`
归 root 所有，因此部署和升级都由 root 通过 ssh 完成，运行期 ubuntu 只需要读二进制
和 chrome。

## 首次部署与升级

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

首次部署后需要创建管理员（服务必须先停，数据目录的 flock 是排它的）：

```sh
# root 在服务器上。所有 user / reindex / backup / restore 命令都要对数据目录加
# 排它 flock，所以必须先停服务；这也是部署脚本启动服务后 user add 会报
# "another notebook process holds the data directory" 的原因。
uid=$(id -u ubuntu)
svc() { runuser -u ubuntu -- env XDG_RUNTIME_DIR="/run/user/$uid" \
  DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user "$@"; }

svc stop notebook.service
pw=$(runuser -u ubuntu -- /opt/notebook/notebook user add \
  -data /home/ubuntu/notebook-data -username admin -admin)
printf '%s' "$pw" > /root/notebook-admin-password   # 0600；不要打印、不要进 git
chmod 0600 /root/notebook-admin-password
unset pw
svc start notebook.service
```

登录后第一件事是改密码（界面里的账号设置），临时密码随即作废。日常的建号、重置密码、
停用/启用在 `/admin/users` 页面里做，不需要停服务；CLI 的 `user` 动词仍然要独占数据目录，
所以只在服务停止时使用。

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

## 访问日志与分享 token

每个数据目录只运行一个 `notebook serve` 实例。启动时取得目录级排他锁；不要让多个实例通过不同数据目录共享同一个 SQLite 库或笔记目录。公开范围确认和笔记写入在单进程内串行。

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
`notebook-backup.service`。因为
`notebook backup` 和 `notebook serve` 都要对数据目录加排它 flock，包装脚本
`/opt/notebook/notebook-backup.sh` 的做法是：停服务 → 备份 → 若之前是 active 则
重启。停机窗口通常只有几秒。

快照在 `/home/ubuntu/notebook-data/backups/<UTC 时间戳>/`：

```
20261214T030000Z/
  notebook.db     # VACUUM INTO，一致的 SQLite 副本
  notes.tar.zst   # notes/ 的 zstd tar（不含 trash/）
  manifest.json   # 时间、版本、计数、每个成员的 size + sha256
```

保留最近 14 份（按 mtime 清理，`keepSnapshots = 14`）。

手动触发一次并检查：

```sh
runuser -u ubuntu -- env XDG_RUNTIME_DIR=/run/user/1001 \
  DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus \
  systemctl --user start notebook-backup.service
journalctl --user -u notebook-backup -n 50
ls -lt /home/ubuntu/notebook-data/backups | head
```

**这不是异地备份。** 快照和原始数据在同一块磁盘上，磁盘损坏或误删目录时会一起
丢失。`notebook backup -offsite DIR` 只在真的存在第二块盘/另一台机器时才应该
接上；当前部署没有配置异地副本。

## 从备份恢复

恢复同样要求服务停止（数据目录锁，以及 `restore` 会把旧目录改名）。

```sh
# root 在服务器上
runuser -u ubuntu -- env XDG_RUNTIME_DIR=/run/user/1001 \
  DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus \
  systemctl --user stop notebook.service

snap=/home/ubuntu/notebook-data/backups/20261214T030000Z
runuser -u ubuntu -- /opt/notebook/notebook restore "$snap" \
  -data /home/ubuntu/notebook-data -force
# restore 会校验 manifest 里的 sha256，把现有数据目录改名为
# data.bak-<时间戳>，再放入恢复的数据；确认无误后再删旧目录。

runuser -u ubuntu -- /opt/notebook/notebook reindex -data /home/ubuntu/notebook-data
runuser -u ubuntu -- env XDG_RUNTIME_DIR=/run/user/1001 \
  DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus \
  systemctl --user start notebook.service
```

恢复后打开一条含 mermaid 的笔记，确认渲染正常。`notebook render -all` 只是把所有
笔记重新排入队列，重启服务后才由 worker 逐个重渲；停机窗口内不会发生渲染。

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
- 回滚：用上一个 commit 重新 `scripts/deploy.sh`，或在服务器上把
  `/opt/notebook/notebook` 换回旧文件，然后以 ubuntu 身份用 `runuser` + `XDG_RUNTIME_DIR`
  `systemctl --user restart notebook`。
  数据模式变更时回滚二进制前先从 `backups/` 恢复对应快照。
