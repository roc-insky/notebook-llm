# 笔记服务迁至 PostgreSQL：标签关系入库并移除 SQLite

日期：2026-12-24 · 状态：待确认

## 意图与原因

运维上已有一台运行 PostgreSQL 17（Docker，监听 `127.0.0.1:5432`）的 VPS，希望把数据集中过去，今后系统的关系数据都以数据库方式规范管理。本次迁移后：

- 标签目录、笔记与标签的关联、合集分享链接只存在于 PG；笔记文件 `note.md` 不再携带 `tagIds`。
- 笔记服务的**全部关系数据**（账号、会话、API token、审计、笔记索引、单篇分享、标签相关表）都放进 PG，`serve`、`reindex`、`backup`、`restore`、`purge` 等运行时路径不再打开 SQLite；后续新增的数据库用途只用 PG。
- 笔记正文与渲染成品仍然是磁盘文件（`note.md`、`index.html`、`assets/`），不搬进数据库。
- HTTP API、页面与分享行为保持现有契约（JSON 里的 `tagIds`/`sharedTagIds`、revision 冲突、公开范围确认、标签名规则、合集动态语义都不变）。

## 目标、非目标、反目标

目标：

- 现有生产数据无损迁移：9 张表（`users`、`sessions`、`api_tokens`、`audit_log`、`notes`、`share_links`、`tags`、`note_tags`、`tag_share_links`）行与内容一致；旧笔记文件里的 `tagIds` 变成 PG 关联并把该字段从文件清掉。
- 去标签化后的行为兼容：删除标签只解除关联并失效合集链接；废纸篓中的笔记保留关联、恢复后回来；永久清除时关联一并删除；改名保留关联与链接；同名重建不恢复旧关联。
- `reindex` 只重建 `notes` 索引，绝不删除或重建标签关联。
- 备份/恢复覆盖文件与 PG，恢复激活前作废合集链接；恢复失败不留下半套状态。
- 标签、笔记等接口测试在 PG 上跑通；仓库内不再有运行时 SQLite 路径。

非目标：多实例同时写（仍靠数据目录 flock 保证单实例）；把笔记正文或渲染成品入库；改变标签名折叠规则、分享有效期、公开范围确认协议；改造其他服务（如 meeting_cloud）的数据库；把访问日志脱敏等既有部署事项重新设计。

反目标（出现了就算失败）：

- 任何 `serve`/`reindex`/`backup`/`restore` 路径仍然依赖 `notebook.db` 或 SQLite 驱动。
- `reindex`、正文保存、标题保存或 `UpsertNote` 顺带改掉/清空 `note_tags`。
- 迁移过程中丢失任何标签、关联、分享链接或账号数据；迁移后旧合集链接复活。
- 恢复备份后旧合集链接仍可用；备份失败后线上库被部分覆盖。
- 迁移后 `note.md` 仍写回 `tagIds`；旧文件里的 `tagIds` 导致保存报错。

## 约束

- PG17 已以 Docker 容器 `postgres17` 运行在 VPS 的 `127.0.0.1:5432`，系统 PG16 已停用；服务以 `ubuntu` 账号运行，只能走 TCP（SCRAM）连本地端口。
- Go 1.22；当前只有 `modernc.org/sqlite` 一个数据库依赖，需要引入 PG 驱动。
- 服务仍单实例：数据目录 flock、进程内 `tagLocks`/笔记锁与备份脚本「停服务再备份」的模式保留。
- `note.md` 的 front-matter 仍保留 `id`、`title`、`owner`、`createdAt`、`updatedAt`、`revision`、`deletedAt`；只有 `tagIds` 移出。
- 现有 SQLite 查询全部使用 `?` 占位符；现有时间列是固定宽度 RFC3339 文本，布尔是 0/1 整数。
- 仓库无 CI 配置；测试目前每个用例开一个临时 SQLite 文件。

## 方案比较

1. **只把标签三张表搬进 PG，其余留 SQLite**：改动最小，但跨库后 `note_tags` 无法外键引用 `users`/`notes`，删除笔记、删除账号、恢复备份要应用层补偿，关系数据反而更不规范。未选。
2. **全部关系数据迁进 PG，标签关联只存 PG（已选）**：一个库内保留外键、级联与事务；符合「集中 + 规范管理」，后续关系数据自然进 PG。代价是测试和部署需要 PG 实例，备份恢复从 SQLite 文件快照改为 `pg_dump`，并有一次停机迁移与数据核对。
3. **标签进 PG，再镜像 `users`/`notes` 身份**：外键保住了，但新增一层镜像同步与漂移风险，复杂度高于收益。未选。

## 连接与配置

- `store.Open` 改为接收 PG 连接串（DSN）。服务读取顺序：命令行 `-db` 优先，其次环境变量 `NOTEBOOK_DATABASE_URL`；两者都没有时启动失败并给出明确提示，不提供 SQLite 回退。数据目录 `-data` 继续存在。
- 生产使用专用数据库 `notebook`、专用角色 `notebook`（只拥有该库）；开发/测试用 `notebook_test`。数据库名与角色由部署文档给出建库 SQL；密码不进仓库，生产写入 `ubuntu` 拥有的 `0600` 环境文件（systemd `EnvironmentFile`）。
- 同机回环连接（`127.0.0.1:5432`），DSN 显式 `sslmode=disable`；不要求 TLS。
- 驱动用 `github.com/jackc/pgx/v5/stdlib`。SQL 改为 `$1` 风格占位符；唯一冲突识别改为 PG SQLSTATE `23505`；`sql.ErrNoRows` 映射保持 `ErrNotFound`。
- 去掉 SQLite 时代的单连接池限制；连接池上限可配置但有合理默认，事务用 `BeginTx` 显式边界。
- 迁移入口改为 `schema_migrations(version int PRIMARY KEY, applied_at timestamptz)` 记录版本；每步 DDL 在事务内执行，启动时串行化（事务级 advisory lock）防止并发迁移。每个版本的迁移只追加、不改旧版本。

## 表结构与类型

ID 仍是 ULID/应用生成的 `TEXT` 主键。时间列用 `timestamptz`（Go 侧 `time.Time`），布尔用 `boolean`，其余结构按现有 schema 迁移：

- `users`、`sessions`、`api_tokens`、`share_links`：现有列与外键/级联不变（`sessions`、`api_tokens`、`share_links` 对 `users` 级联删除）。
- `audit_log`：保持无外键。
- `notes`：仍是可从 `note.md` 重建的索引，`user_id` 不设外键；新增 `UNIQUE (id, user_id)` 供 `note_tags` 复合外键使用。其余列（`render_status` 约束、`has_mermaid` 改布尔、`render_*`、`deleted_at`、`size_bytes`）保持。
- `tags`：`UNIQUE (user_id, name_key)`、`UNIQUE (id, user_id)`；`name_key` 仍由 Go 的 Unicode simple-fold 计算后写入（不用 PG `lower()`，避免折叠规则变化）。
- `note_tags`：**权威数据**，不对笔记索引的增删做级联清理。列 `(user_id, note_id, tag_id)`，主键 `(user_id, tag_id, note_id)`；外键 `(tag_id, user_id) → tags(id, user_id) ON DELETE CASCADE`；外键 `(note_id, user_id) → notes(id, user_id) ON DELETE RESTRICT`；`note_id` 索引保留。
- `tag_share_links`：现有列与外键/级联不变，跟随 `tags`、`users` 删除。

`notes` 行在文件消失时不能因 `note_tags` 外键失败而静默丢失关联：`reindex` 遇到「目录已不存在但仍有标签关联」的笔记行时保留该行并把冲突报告出来（沿用「分歧只报告不猜」的原则）；只有显式永久清除/删除流程才在同一事务里先删 `note_tags` 再删 `notes` 行。

## 标签与笔记关联的语义变化

- `note.md` 不再解析或写出 `tagIds`。旧文件里的 `tagIds` 读取时忽略、保存时自然消失（不报错）；迁移命令负责主动清掉现存文件里的该字段（含废纸篓），重写文件但不改 `revision`、标题与正文，写文件仍用原子替换。
- API 契约不变：`tagIds` 仍出现在笔记 JSON；更新时省略=不动、`[]`=清空、`null` 拒绝；标签变更仍让 `revision` 加一。关联一律从 `note_tags` 读，`liveTagIDs` 这类「过滤文件中已删标签」的逻辑删除。
- 关联写入与正文索引写入分开：`UpsertNote`/`UpsertNoteFromFile`（标题、正文保存、回收、恢复、渲染队列等）只更新 `notes` 行，绝不修改 `note_tags`；带 `tagIds` 的保存走单独的关联差量更新（校验归属、去重、排序后替换该笔记的关联）。两个动作在一个 PG 事务里完成：更新该笔记的 `note_tags` 集合、更新 `notes` 行的 `revision`/`updated_at` 等索引列。
- 标签变更请求的写序沿用「先文件后库」：确认公开范围 → 原子写 `note.md`（revision 加一，不带 tagIds）→ PG 事务写关联与新索引行。PG 写入失败必须向客户端返回错误，不能像旧索引那样只记日志了事；文件已带新 revision、关联未变，客户端刷新后重试即可，不出现「已展示成功但标签没存」。
- 删除标签在一个事务里删 `tags` 行（级联关联与合集链接），不改写任何笔记文件；恢复备份时同样级联生效。
- 单篇分享、合集分享的 token 摘要与有效期原样迁移，迁移后旧链接继续有效。回收站保留关联、恢复后生效、永久清除（`purge` 与永久删除流程）在同一事务删关联与索引行。

## 迁移与切换

新增一次性命令 `notebook migrate-sqlite`（需要独占数据目录，先停 `serve`）：

1. 读数据目录里的旧 `notebook.db`（SQLite 驱动只在这个命令和其测试中使用；切换验证完成后可连同该命令一起删除），把 9 张表全部写入 PG 单个事务；转换时间文本→`timestamptz`、0/1→布尔，其余原样。
2. 目标库必须为空（无业务数据、版本为当前 schema），否则拒绝，避免重复导入。
3. 关联以**文件为准**（旧设计里文件就是归属真相，保存顺序也是先文件后库）：对每篇 `note.md`（含回收站），取其中的 `tagIds`，过滤到当前仍存在且属于该笔记所有者的标签，作为迁移后的关联；文件里未知、已删或不属于该账号的 ID 忽略并计入摘要。旧库 `note_tags` 中多出、文件里没有的关联不保留，逐条列在摘要里供人工核对；文件与旧库不一致本身不中止迁移。文件里已不存在的笔记（旧库有索引行但找不到目录）不迁移其关联，列在摘要里。
4. 校验行数、各表关键字段（用户、笔记 ID 集合、标签名、关联集合与按上述规则算出的结果一致、分享链接数量）；结构性不一致（例如表行数不符、无法解析的笔记文件）回滚并报错。
5. 成功后清掉 `notes/`、`trash/` 下所有 `note.md` 的 `tagIds`，把旧库文件改名保留为归档（不删除）。
6. 打印摘要；随后用新连接串启动 `serve`，核对标签页、筛选、合集链接、随便取几篇笔记的保存与恢复。切换前后各做一次完整备份。

回滚只依赖迁移前拍下的完整快照（包含当时的 `note.md` 与旧 `notebook.db`）和旧版二进制；迁移后标签关联不再存在于文件里，因此**只备份笔记目录不再足够**，这一变化写进 README 与部署文档。

## 备份与恢复

- 快照内容从「`notebook.db` + 笔记树」变为「`notebook.dump`（`pg_dump` 自定义格式，含全部表）+ `notes.tar.zst` + `manifest.json`」。manifest 记录格式版本、成员摘要、笔记计数与 PG schema 版本；恢复先校验摘要。
- 备份与恢复需要主机可用的 `pg_dump`/`pg_restore`（版本与 PG17 匹配；路径可配置）。缺失或版本不符时命令明确报错。部署时由 root 在 VPS 上安装 PG17 客户端工具，`ubuntu` 只调用。
- 备份仍由现有脚本先停服务再执行；快照先完整写入临时目录，成功后再原子落位，保留份数不变。
- `notebook` 角色**不授予 `CREATEDB`**。恢复在服务停止、持有数据目录锁时直接对现有 `notebook` 库执行 `pg_restore --clean --if-exists --single-transaction`（角色是库和 schema 的所有者，可删建自己的表；整份 dump 在一个事务内生效或整体回滚）。
- 恢复顺序与崩溃恢复：先把笔记树解压到同级暂存目录并校验摘要；再单事务恢复 PG；提交前在同一事务里作废 `tag_share_links`（合集链接，单篇分享保持原样）；最后用目录改名替换笔记树。数据库提交与目录改名无法构成一个原子事务，因此在数据目录写一份恢复日志（记录暂存目录、目标与已完成的阶段）：若进程在数据库提交后、目录替换完成前中断，下次启动按日志把目录替换做完（暂存目录仍在）；若中断发生在数据库提交前，数据库已回滚、旧目录未动，直接清理暂存目录即可。不出现静默的半套状态。
- 备份 manifest 记录 schema 版本：恢复接受版本 ≤ 当前二进制的备份，恢复后、激活前（笔记树替换完成前）对恢复出的库执行正常迁移，升到当前版本（迁移本身事务化）；版本比当前二进制新的备份拒绝。旧格式（含 `notebook.db` 的）快照由新二进制拒绝并提示用旧版恢复；部署文档说明保留一份旧版二进制。

## 部署

- `deploy/notebook.service` 增加 `EnvironmentFile`（`0600`，内容为 `NOTEBOOK_DATABASE_URL=...`），不再依赖数据目录中的 SQLite 文件；`deploy/notebook-backup.sh` 流程不变（停服务→`notebook backup`→恢复服务）。
- 在 VPS 的 PG17 容器里新建 `notebook` 库与 `notebook` 角色（仅拥有该库）；不改动已有的 `cloud`、`cloud_test`、`meeting_cloud`。
- README 的数据目录、命令行、备份恢复、已知边界章节更新为 PG 版本；`deploy/README.md` 增加建库、环境文件、迁移与回滚步骤。

## 测试与开发

- 测试不再用 SQLite：所有需要数据库的测试通过共享的测试 PG 实例（环境变量 `NOTEBOOK_TEST_DATABASE_URL`，指向 `notebook_test` 或等价的临时库）运行；每个测试创建独立 schema 并在结束时删除，保证可并行、互不污染。环境变量缺失时测试直接失败并给出启动提示，不静默跳过。
- 仓库提供开发用 PG17 的启动脚本/说明（例如 Docker 的 `postgres:17`，独立端口与数据卷），`go test ./...` 前启动一次即可；`internal/render -tags chromium` 等不需要数据库的测试不受影响。
- 新增覆盖：迁移命令的逐表等价与拒绝非空目标；`note.md` 无 `tagIds`、旧文件兼容；正文保存/标题保存不改标签；标签增删改与关联、删除标签级联、回收/恢复/永久清除；`reindex` 保留关联并报告「文件消失但有标签」；筛选、合集链接、公开范围确认在 PG 上回归；备份恢复作废旧合集链接、失败回滚。

## 留给实现者

具体 SQL、索引与约束命名、连接池大小、迁移器内部结构、测试 schema 辅助函数命名、开发用 Docker 脚本形式、切换 runbook 的措辞与摘要输出格式。
