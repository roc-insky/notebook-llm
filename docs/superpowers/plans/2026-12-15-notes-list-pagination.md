# 笔记列表分页 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 列表页每页 30 条，底部显示「共 N 篇 · 第 x / y 页」和上一页/下一页。

**Architecture:** 在 store 层加 `CountNotes` 与 `ListNotesPage`（与现有 `ListNotes` 共用 WHERE 构造），handler 解析 `?page=`、先计数再夹取页码，模板渲染分页条并保留 `?q=`。纯服务端渲染，无 JS。

**Tech Stack:** Go 1.x（net/http + html/template）、SQLite（modernc）、esbuild 打包的 CSS。

**Spec:** `docs/superpowers/specs/2026-12-15-notes-list-pagination-design.md`

## Global Constraints

- 每页固定 30 条（`notesPageSize = 30`）。
- 排序保持 `updated_at DESC, id DESC`。
- `GET /api/notes` 行为不变（`limit` 默认 50、上限 200）。
- 分页控件只用 `<a href>`；首/末页置灰用 `<span aria-disabled="true">`。
- 越界/非法页码静默夹取，不重定向、不 404。
- `web/dist` 已跟踪但被 .gitignore 匹配：改 CSS 后必须 `node web/build.mjs` 并提交产物。

## Review Focus

- `page` 为 `0`、`-3`、`abc`、`+2`、超大值：都不得 500/404，结果必须落在有效页。
- `q` 含 `%`、`_` 时：计数与列表必须用同一套 LIKE 转义，否则总数与行数对不上。
- `q` 含 `&`、`#`、中文、空格时：分页链接必须正确编码且不丢参数。
- 末页笔记被全部删除后刷新：页码夹到新的末页，不出现空页 + 悬空分页条。
- 总数为 0（空库或搜索无结果）：不渲染分页条，保留现有空状态文案。

---

### Task 1: store 层分页与计数

**Files:**
- Modify: `internal/store/notes.go:114-157`
- Test: create `internal/store/notes_pagination_test.go`（package store_test，复用 `openTestDB`/`CreateUser`/`UpsertNote`）

**Interfaces:**
- Produces:
  - `func (db *DB) CountNotes(ctx context.Context, userID, q string) (int, error)`
  - `func (db *DB) ListNotesPage(ctx context.Context, userID, q string, limit, offset int) ([]Note, error)`
  - `ListNotes(ctx, userID, q, limit)` 签名不变，内部委托 `ListNotesPage(..., 0)`。

- [ ] **Step 1: 写失败测试** — 新建 `internal/store/notes_pagination_test.go` 写 `TestCountAndPageNotes`：`openTestDB` → `CreateUser` 两个用户 → `UpsertNote` 建 35 篇（用户 A，标题 `n01`..`n35`，BodyText 含 `hello`，Revision 1）与 3 篇（用户 B）；断言 `CountNotes` 为 35（带 `q="hello"` 也是 35，`q="zzz"` 为 0，`q="%"` 为 0）；`ListNotesPage(limit 30, offset 0)` 长度 30、offset 30 长度 5、两页 id 无交集；`CountNotes` 在他用户下为 3。
- [ ] **Step 2: 运行确认失败** — `go test ./internal/store -run TestCountAndPageNotes`，预期 `undefined: CountNotes`。
- [ ] **Step 3: 实现** — 抽 `func notesWhere(userID, q string) (string, []any)` 返回 `"user_id = ? AND deleted_at IS NULL"`（q 非空时追加 `AND (title LIKE ? ESCAPE '\\' OR body_text LIKE ? ESCAPE '\\')`，pattern 用现有 `escapeLike`）；`ListNotesPage` 用它拼 `ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?`（limit<=0 视为 50）；`CountNotes` 拼 `SELECT count(*) FROM notes WHERE ` + 同款 WHERE；`ListNotes` 委托。
- [ ] **Step 4: 运行确认通过** — `go test ./internal/store -run TestCountAndPageNotes -v`。
- [ ] **Step 5: 提交** — `git add internal/store/notes.go internal/store/notes_pagination_test.go && git commit -m "feat(store): count notes and page the list query"`

### Task 2: 列表页分页条

**Files:**
- Modify: `internal/httpapi/ui.go:415-483`（`listPageData`、`handleListPage`）
- Modify: `web/templates/list.html`
- Modify: `web/src/app.css`（`.pager` 等）
- Rebuild: `web/dist/app.css`（`cd web && node build.mjs`）
- Test: `internal/httpapi/ui_test.go`

**Interfaces:**
- Consumes: `CountNotes`、`ListNotesPage`（Task 1）。
- Produces: `listPageData` 新字段 `Page, TotalPages, TotalNotes int`、`PrevURL, NextURL string`、`ShowPager bool`；常量 `notesPageSize = 30`（放 `internal/httpapi/ui.go` 的 list 段）。

- [ ] **Step 1: 写失败测试** — 在 `ui_test.go` 加 `TestListPagination`：建 35 篇（标题 `分页01`..`分页35`）。断言：
  - `GET /`：200，`strings.Count(body, "class=\"note-row\"")` == 30，含 `共 35 篇 · 第 1 / 2 页`，含 `href="/?page=2"`，不含 `page=0`。
  - `GET /?page=2`：200，5 行，`第 2 / 2 页`，含 `href="/?page=1"`，不含 `page=3`。
  - `GET /?page=99` 与 `/?page=abc`、`/?page=0`：200 且分别 5 行（夹取）、30 行（视为 1）、30 行。
  - `GET /?q=` + url.QueryEscape("分页") + `&page=2`：5 行、`共 35 篇`，链接同时含 `q=` 与 `page=1`。
  - `GET /?q=zzz`：无 `class="pager"`，含 `没有匹配`。
- [ ] **Step 2: 运行确认失败** — `go test ./internal/httpapi -run TestListPagination`，预期缺少 `共 35 篇`。
- [ ] **Step 3: 实现 handler** — `handleListPage`：`page := parsePage(r.URL.Query().Get("page"))`（`strconv.Atoi`，err 或 <1 → 1）；`total, _ := s.db.CountNotes(...)`；`totalPages := (total+notesPageSize-1)/notesPageSize`，最小 1；`page = min(page, totalPages)`；`notes := s.db.ListNotesPage(..., notesPageSize, (page-1)*notesPageSize)`；计数失败按 500 处理。填 `Page/TotalPages/TotalNotes`，`ShowPager = total > 0`；`PrevURL` = page>1 时 `/?page=`+(page-1)+qSuffix，`NextURL` = page<totalPages 时 page+1；`qSuffix` 由 `url.Values{"q":{q}}.Encode()` 生成（q 为空则空串），拼在 `page` 之后。
- [ ] **Step 4: 实现模板与样式** — `list.html` 在 `.groups` 之后、`.list-error` 之前加 `{{if .ShowPager}}` 分页条：`<nav class="pager" aria-label="分页"><span class="pager-count">共 {{.TotalNotes}} 篇 · 第 {{.Page}} / {{.TotalPages}} 页</span>` + 上一页（`.PrevURL` 或置灰 span）+ 下一页（`.NextURL` 或置灰 span）。`.pager`：`margin-top:44px; padding-top:18px; border-top:1px solid var(--rule); display:flex; align-items:baseline; gap:18px; font-size:13px; color:var(--ink-2)`；`.pager-count{margin-right:auto}`；`.pager-off{opacity:.4}`。颜色用文件里已有的 CSS 变量（先 grep 确认变量名存在）。
- [ ] **Step 5: 重建并跑全量测试** — `cd web && node build.mjs && cd .. && go test ./...`，全绿。
- [ ] **Step 6: 提交** — `git add internal/httpapi/ui.go internal/httpapi/ui_test.go web/templates/list.html web/src/app.css web/dist && git commit -m "feat(list): paginate notes 30 per page with prev/next"`（`git add web/dist` 会提示 ignored，但已跟踪文件仍会暂存）。

### Task 3: 部署与线上验证

**Files:** 无改动（部署）

- [ ] **Step 1: 部署** — `scripts/deploy.sh --skip-chrome`，确认输出 `healthz=ok`。
- [ ] **Step 2: 线上验证** — 通过 `ssh -i ~/.ssh/id_ed25519 -p 28858 root@45.145.229.23`：用 admin 表单登录拿 cookie，`curl /` 断言出现 `共 16 篇`（届时实际数）与 `class="pager"`；`curl /?page=2` 断言 200 且行数为 total-30 或 0-clamped 后正确；`curl '?page=99'` 200。记录实际数字。
- [ ] **Step 3: 提交记录（可选）** — 若线上验证发现文案/样式问题，修完再部署一次。

## Self-Review

- 覆盖：分页、总数、上一页/下一页、搜索共存、越界夹取、空状态——均有测试或步骤对应。
- 类型一致：`CountNotes`/`ListNotesPage` 签名在 Task 1 定义、Task 2 按同名同参调用。
- 比例：两个代码任务 + 一次部署；无未定义符号。
