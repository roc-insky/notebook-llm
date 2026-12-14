# Notebook 设计文档 · 评审报告

- 日期：2026-12-14
- 对象：`docs/superpowers/specs/2026-12-14-notebook-design.md`（182 行，commit 29b18c4）
- 方式：3 名独立评审员（技术栈 / 文档一致性 / 对抗与故障注入）+ 主线自审，去重合并
- 边界：仓库零代码、无运行实例，所以没有端到端探测；证据来自文档内部交叉核对 + 对 Go/浏览器/SQLite 真实行为的比对。能实测的都标了「实测」，其余标「待 M3 验」。

## 结论

**31 条，3 CRITICAL。** 三条 CRITICAL 都不是「实现时注意点」，是**照文档写就会出事**：成品路由没有鉴权、崩溃点没有单一提交点、唯一副本没有备份。文档的功能骨架是清楚的，缺的是**状态机、提交点、边界条件**这三层——它们恰好是测试写不出来的那部分。

## CRITICAL

**1. `/n/{id}` 与 assets 路由完全没有鉴权（IDOR）**（§7 L114、§8 L127）
文档只写 `http.ServeFile(index.html)`，没有 `session.user_id == notes.user_id`；而 §8 把这条路由注解成「成品，可直接给外部看」。按字面实现，任何拿到 ULID 的人（共享过的 bundle 截图、日志、Referer）都能读走别人的笔记和图片，直接推翻目标 1 与反目标「管理员也不能悄悄读别人的」。
→ auth 中间件 + owner 校验，非 owner 一律 **404**（不是 403，避免探测 id 存在性）；对外只保留 `bundle.zip`；§12 加「A 访问 B 的 /n 与 assets 必须 404」。

**2. 三处写入没有单一提交点，`reindex` 遇到分歧时信谁没定义**（§7 L99、§5 L72、§10）
写序是 `note.md → meta.json/DB → 入队`；崩在中间就是：正文 rev 8、meta 和 DB 还 rev 7。而 §10 承诺「reindex 从 meta.json 与目录重建」——正文与 meta 打架以谁为准、trash 算不算、`status/size_bytes/has_mermaid` 从哪恢复，全是空白。断电/被 OOM kill 每次都会撞上，而正文只有这一份。
→ 把 `id/title/revision/updatedAt/owner` 写进 `note.md` 的 front-matter，**note.md 的 rename 是唯一提交点**，meta.json 与 DB 降级为可丢弃派生索引（带 contentHash 供启动校验）；reindex 只以 note.md 为准，冲突时 .md 赢并记日志。

**3. 唯一副本没有备份方案，同时有三处不可逆删除**（§10、§2、§7 L120）
§10 的「`data/` 整个目录 tar 即可」是手动指令，不是方案：没有频率、没有异地、没有校验、没有恢复演练。而 §2 说「外部 git 可以兜底」——那个 git 仓库在文档里从未被创建。误覆盖（无版本历史）+ `purge --older-than 0` + VPS 丢盘，三种方式都能让笔记永久消失，而卖点正是「十年后还能打开」。
→ 内置 `notebook backup`：`VACUUM INTO` 出 DB 快照 + restic/硬链接快照 `data/`，每日 cron + 异地 + 保留 N 份 + **每月自动 restore 到临时目录并跑一次 reindex 校验**；`purge` 改二次确认并先进 `trash/expired/`。

## HIGH（11 条）

4. **`/n/{id}` 的相对图片路径解析错**（§7 L114、L118、§8 L127）。HTML 在 `http://host/n/01ABC` 下，`assets/x.png` 解析成 `/n/assets/x.png`——所有笔记共用一个 assets 命名空间，必然 404 或串图；而 `file://` 下同一份 HTML 又是对的。→ 路由改 `/n/{id}/`（`/n/{id}` 301 到带斜杠），assets 注册在 `/n/{id}/assets/`；编辑页预览把图片改写成绝对 URL `/api/notes/{id}/assets/...`；不要用 `<base>` 修，CSP `base-uri 'none'` 会拦。
5. **CSP `img-src 'self'` 在 `file://` 下可能全裂**（§7 L106、§12）。`file://` 是不透明源，`'self'` 很可能匹配不到相对路径图片——正好打穿「双击可打开」这条核心承诺。§12 的 smoke 只验了内联 SVG，而 SVG 根本不走 img-src。→ M3 用真 Chromium 跑一次「带图笔记 file:// 打开」；被拦就二选一并写进文档：生成时内联成 `data:`，或 `img-src 'self' data: file:`。
6. **mermaid SVG 原样内联，是唯一绕过 goldmark 的 HTML 生成路径**（§7.3、§7.5）。`securityLevel:'strict'` 是 mermaid 的运行时默认值，不是契约；换版本/主题/init 都会变，而 `foreignObject`/`click`/`<style>` 一旦放行就是同文档标记。§9 的 XSS 结论只建立在「goldmark 禁 raw HTML」上。→ 锁 mermaid 版本并记 hash；显式 `securityLevel:'strict', htmlLabels:false`；取回的 SVG 过 DOMPurify（svg profile，禁 foreignObject/script/on*/javascript:）或自写 allowlist；加恶意 mermaid 的 golden 测试。
7. **应用壳没有 CSP，预览把 HTML 塞进 DOM**（§8 L128）。成品有 CSP，但登录页/编辑器/管理页没有；一处 XSS 就能 `fetch('/api/notes/...')` 代读全部笔记（HttpOnly 只挡读 cookie，不挡用会话发请求）。而且 §8 自相矛盾：既说预览走服务端 `/api/preview`「从根上避免两套引擎」，又把 `markdown-it` 打进 `web/dist`——若预览实际用它且 `{html:true}`，就是现成 XSS。→ 壳统一发 CSP（script-src 'self'，connect-src 'self'，frame-ancestors 'none'）；预览结果放 `iframe sandbox`，别 innerHTML；删掉 markdown-it 或 `{html:false}`。
8. **渲染 worker 写回时不比 revision**（§7 L99、L107）。rev N 正在 chromedp（最长 10s）时保存到 N+1，worker 完成后会把 rev N 的成品写回并置 `ready`，徽标显示成功、内容是旧的。→ 写回前 CAS：仅当 `renderedRevision == currentRevision && !deleted` 才替换；否则丢弃并按最新 revision 重跑；正在跑的任务可取消。
9. **trash 扁平且 meta.json 没有 owner**（§6 L89、§7 L120）。`data/trash/<noteID>/` 丢了 userID 那层，meta 里也没有 userID/deletedAt——DB 一丢，reindex 要么把 trash 当活跃笔记复活，要么不知道该还给谁；30 天清理的时间也只在 DB 里（按 §10 恢复备份后全变永久保留）。→ trash 保留 `<userID>/<noteID>/` 两级，meta 补 `owner/deletedAt/renderedRevision`，reindex 只扫 `data/notes/`；补「删 3 篇 → 删 DB → reindex → 3 篇仍在 trash」。
10. **登录没有 Origin/Host 校验，CSRF 只保护了写操作**（§7 L96、§9 L135）。恶意页 `POST http://127.0.0.1:8087/login` 是裸表单（SameSite 不参与），受害者被登进攻击者账号、新写的内容全进对方账下；DNS rebinding 打在 127.0.0.1 上时 Host 是 evil.com。→ 所有非 GET 校验 Origin/Referer 白名单 + Host 白名单；`/login` 加一次性 CSRF token；`Sec-Fetch-Site: cross-site` 直接拒。
11. **chromium 的启动与生命周期写错了三处**（§7.3、§10）。`chromedp.ExecPath` 要的是可执行文件不是目录（Playwright 的实际文件名是 `chrome-headless-shell`，chromedp 的候选列表里没有这个名字）；`chmod -R a+rX /opt/notebook/chrome` 是只读的，而 chrome 必须有可写 `--user-data-dir`；共用 profile 时一次 SIGKILL 留下的 `SingletonLock` 会让之后每次渲染都失败，而超时只保证「我们不等了」，不保证进程被杀。→ `ExecPath` 指到文件；每次渲染 `MkdirTemp` 独立 profile 并清理；超时 `context` 取消 + Kill 进程组；连续失败 N 次熔断成全局 `render_unavailable`。
12. **409 只有「刷新」一条路，输掉的那份直接蒸发**（§7 L99、§11 L160）。真实并发是「一个人的两个标签页」：B 的十分钟编辑只存在内存里，服务端从没见过，刷新即消失。→ 409 时前端先写 localStorage 草稿并给「另存为副本」（`POST /api/notes/{id}/fork`）；服务端覆盖前把旧内容落到 `note.conflict-<ts>.md` 保留 30 天。（与设计评审 D4 合并，D4 只说了差异面，没说输掉那份存哪。）
13. **FTS5 让中文搜索静默失效**（§2 L21、§6 L84）。FTS5 是分词匹配不是子串：默认 unicode61 把整段中文当一个 token，`MATCH '架构'` 返回 0 行；而 `LIKE '%架构%'` 才命中（实测 sqlite 3.51）。modernc 默认编译了 FTS5，所以「不可用则退化为 LIKE」这个分支永远不会触发——等于把一个坏掉的功能伪装成有降级。（trigram 只支持 ≥3 字。）→ v1 直接 LIKE（5000 篇足够），或 trigram + 短词回退 LIKE；补 CJK/英文子串测试。
14. **渲染管线三处照抄会编译不过或行为不符**（§7.1、§7.4、§2）。① `html.WithUnsafe(false)` 编译不过（该 option 无参数），且默认行为是**丢弃** raw HTML 输出 `<!-- raw HTML omitted -->`，不是「转义」——§12 的 golden 断言会失败；② `extension.GFM` 只含 Linkify/Table/Strikethrough/TaskList，**没有 Footnote**，脚注要单独加；③ chroma 放在 goldmark 之后没有意义：第 1 步已出 HTML，第 4 步没有代码块可高亮，而且 mermaid 块会先被当代码高亮掉、第 2 步抽不出来。→ 用 goldmark-highlighting 扩展（`WithClasses(true)`），自定义 Highlighter 跳过 `language-mermaid`，mermaid 在 AST 层抽；脚注单加 `extension.Footnote`。
15. **API 表缺失一半**（§7、§8）。有 PUT/DELETE/assets/preview/bundle，没有 `POST /api/notes`（创建）、`GET /api/notes`（列表/搜索/分页）、`GET /api/notes/{id}`（编辑器加载）、restore、改密、admin 建号/停用/重置；PUT 的请求体（title？markdown？是否只传变更）完全没定义。→ 补一节 API 表（method/path/鉴权/请求体/响应/错误码）+ 统一错误体与 400/401/404/409/412/413/429。

## MED（12 条）

16. revision 语义未定（起点/单调性/失败是否消耗）；`If-Match: 7` 不是合法 ETag（必须带引号），标准语义失败是 412 而不是 409；「校验 → 写 → +1」不是原子的，两个标签页同带 7 会 lost update。→ 定义 revision 从 0 起单调；发 `ETag: "7"`（或自定义 `X-Note-Revision`）全文统一；用 `UPDATE ... WHERE revision=?` + `RowsAffected()==0` 判冲突。
17. `stale` 一词三义（正常待渲染窗口 / 失败保留旧版 / CLI `--stale`），schema 里没有落点，`render --stale` 无从筛选。→ 废弃该词，改 `renderedRevision` + `lastRenderError{code,message,at}`；`render --stale` 定义为 `renderedRevision < revision OR status='failed'`。
18. 新建笔记在渲染完成前没有 `index.html`，此时点「查看」返回什么（404/202/占位页）、bundle 怎么处理，都没定义。→ 入队时先写一份零 JS 的「渲染中」占位页，或 `/n/{id}` 返回 202 + Retry-After；bundle 在无成品时 409 `render_pending`。
19. 渲染队列只在内存里，重启后 `rendering` 永久卡住（徽标一直转圈、没人再碰它）。→ 以 DB `status` 为持久队列，启动时把所有 queued/rendering 重置为 queued 重新入队；加 `render_started_at` 判卡死。
20. 除「图片 10MB」外没有任何规模上限：正文无上限、mermaid 块数无上限（500 个块 = 一次 10s 超时 + 可能 OOM）、`/api/preview` 没写要鉴权也没限流（CPU 放大器）、队列无界（head-of-line blocking）。→ 正文 ≤2MB、mermaid ≤20 块/单块 ≤64KB、preview 限 5 req/s、队列上限超限 429、每用户配额。
21. 磁盘写满只做「写前置检查」（TOCTOU），且没考虑同一次 WAL checkpoint 也失败、chrome profile 落 /tmp 只增不减。→ 预留 512MB，水位 >90% 直接 503 只读降级（先保数据后保功能），每用户配额用 `size_bytes` 做准入。
22. `临时文件 + rename` 缺 `fsync`（父目录也要）。ext4 上可能得到「文件存在但 0 字节」的 note.md——对唯一副本就是笔记变空。→ `Write → f.Sync → Close → Rename → dir.Sync`，写进 golden 测试注释别让实现者优化掉。
23. 输出转义只声明了「列表页标题」；成品 `<title>`、搜索片段、`status_msg`（会贴 chromium 报错文本，含用户可控的 mermaid 源码）都没提。→ 成品生成强制 `html/template`；FTS 片段先转义再插高亮；加「标题带 `</title>`、带引号、带 emoji」的 golden 用例。
24. CSP 指令集缺 `form-action 'none'`（`default-src` 不覆盖它，注入的 form 能把输入外发）；`frame-ancestors` 写在 meta 里被规范要求忽略，必须走响应头。→ 补 form-action；`/n/{id}` 的 frame-ancestors 用 HTTP 头。
25. 路径校验只覆盖 `{id}`，不覆盖 assets 段：`strings.HasPrefix(path, root)` 会放过 `root-evil` 同级目录；上传 slug 没给字符集可能带 `../`；`http.ServeFile` 的文档明确说不要接用户输入（`..%2f` 能读到 note.md）。→ `filepath.Rel` 拒绝 `..`、前缀带 `os.PathSeparator`、asset 名硬约束 `^[0-9a-f]{16}-[a-z0-9-]{1,64}.(png|jpe?g|webp|gif)$`、直出用 `http.FileServer(http.Dir(...))`。
26. 会话没有绝对上限（滑动过期意味着「每天用一次就永不过期」），且 token 在库里是明文（进了 tar 备份就是一堆可重放的会话）。→ 加 `absolute_expires_at`（30 天）；库里存 `sha256(token)`；`/settings` 给会话列表与全部登出。
27. `users.disabled` 不停会话（停用后 cookie 还能用满 7 天）；管理员重置密码本身推翻反目标「管理员拿不到用户密码」，且没有审计。→ 停用即删该用户全部 session + 每请求校验 disabled；重置改成一次性令牌让用户自己兑（管理员永不知晓密码），或承认「管理员=全权」并加 audit_log。
28. 登录限速在 `ssh -L` 下退化：所有请求源都是 127.0.0.1，IP 维度 = 一个全局桶，5 次失败把所有人锁在门外（自伤 DoS）；用户名维度可换名绕过；内存 map 可被随机用户名撑爆；重启归零。→ 三层桶（全局/用户名/真实 IP，仅可信反代后取 XFF）+ 指数退避 + 计数落 DB + map 有上限和 TTL + 未知用户也跑一次 dummy argon2 保证等时。
29. 渲染器是唯一「替用户发请求」的组件，却没有任何出网隔离；今天没打到内网只是因为它只加载本地文件。§14 留了「内联外链图」的口子，一旦实现就是标准 SSRF（含重定向到 `169.254.169.254`）。→ chromium 固定 `--host-resolver-rules="MAP * ~NOTFOUND"`、`--no-proxy-server`、`--disable-background-networking`；mermaid 用 file:// 加载；未来抓图必须拒私网/链路本地、每跳重定向复核。
30. 全文没有「symlink」这个词，而 zip 打包、assets 直出、tar 备份都会跟着链接走（能把 `/etc/passwd` 打进要外发的 bundle）。→ 上传/打包/备份/reindex 一律 `Lstat` 或 `O_NOFOLLOW` 拒绝非常规文件；zip 条目名只用固定名，绝不用标题或原文件名。
31. argon2id `m=64MB,t=1,p=4` 偏弱（RFC 9106 对 64MiB 的第二推荐是 t=3），未知用户若提前 return 会泄露用户名存在性；64MB/次的并发能打爆内存。→ t=3；未知用户跑 dummy hash + `subtle.ConstantTimeCompare`；加并发信号量。

## LOW（3 条）

32. `size_bytes`（note.md 还是 index.html？）、`has_mermaid`、`status_msg`（自由文本还是错误码？）、asset `slug`（中文怎么转、冲突怎么办？）全无定义，实现者只能各自发明。
33. 文档错字：`mardown`、`ubuntn`（**已修**）。
34. 仓库把 `.memsearch/`（agent 记忆与索引缓存）提交进去了，`.gitignore` 只有 data/ 与 web/dist/。→ 建议 `git rm -r --cached .memsearch` 并加进 `.gitignore`。

## 已核实 / 待验

已核实（可核对，不是猜测）：URL 相对解析规则；`http.WithUnsafe` 签名；`extension.GFM` 组成；chromedp `ExecPath` 语义与 Linux 候选名；modernc 默认编译 FTS5；ETag 语法与 412；CSP `form-action` 无 fallback、`frame-ancestors` 在 meta 无效。
待 M3 用真机验证：`file://` 下 `img-src 'self'` 是否拦图；ubuntu 非 root 下 headless-shell 是否需要 `--no-sandbox`（rocai_server 上 `--dump-dom` 已通过，倾向不需要）。

## 建议的落地顺序

1. 先补三条 CRITICAL 的决策（鉴权、提交点、备份），它们会改动 §5/§6/§7/§10 的骨架，越晚改越贵。
2. 再补 HIGH：§7 的保存/渲染状态机（4、8、12、17、18、19 一起改，是一张状态表）、mermaid 消毒（6）、壳 CSP（7）、渲染管线接法（14）、API 表（15）。
3. MED 里 25/30（路径与 symlink）建议在 M1 就写进代码骨架，其余随 M3/M4 落地。
4. 修完重跑一次 builder-check 与本次的对抗评审——这类文档的漏洞有聚集性，改一处会牵出相邻的。