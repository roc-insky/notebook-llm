# 笔记列表分页：短设计

日期：2026-12-15
状态：已获用户口头批准（"ok go"），本文件为批准内容的书面记录。

## 意图与原因

笔记数量在增长（当前 14 篇，预期持续增加），列表页一次性取 50 条会越来越长，翻找旧笔记困难。用户要求：列表页分页，每页 30 条，分页控件只要「上一页 / 下一页」和总笔记数。

## 目标

- `GET /` 列表页支持 `?page=N`，每页固定 30 条。
- 页面下方显示「共 N 篇 · 第 x / y 页」以及上一页、下一页。
- 搜索（`?q=`）与分页共存：在搜索结果内分页，总数为匹配数。
- 按月分组的展示、行内「移到回收站」等现有行为不变。

## 非目标

- `GET /api/notes` 的 `limit` 语义不变（不加 offset、不加页码）。
- 不做页码跳转、首/末页快捷按钮、每页条数可选。
- 不改变排序（`updated_at DESC, id DESC`）。

## 约束

- 服务端渲染，模板为 `web/templates/list.html`；分页链接必须是普通 `<a href>`，不依赖 JS。
- 越界页码不能 404 或重定向死循环：静默夹到 `[1, totalPages]`。
- `web/dist` 虽被 .gitignore 匹配但已跟踪，样式改动后需 `node web/build.mjs` 重建并提交。

## 方案比较

1. **LIMIT/OFFSET 页码分页（选中）**：与现有查询同构，能给出总数与页码，实现最小。
2. 游标分页：抗数据变动更好，但拿不到「共 N 篇」，也无法表达页码，与需求冲突。
3. 前端「加载更多」：需求明确要上一页/下一页，且需要 JS 与额外状态，放弃。

## 已定的实现决定

- 常量 `notesPageSize = 30`（放在 `internal/httpapi/ui.go` 列表 handler 旁，与 `internal/httpapi/notes.go` 里的 JSON API 默认值 `notesDefaultLimit` 分开）。
- store 新增 `ListNotesPage(ctx, userID, q, limit, offset)` 与 `CountNotes(ctx, userID, q)`；WHERE 条件抽成共享构造，避免列表与计数漂移。保留 `ListNotes` 供 API 使用（内部改为调用新方法，offset 0）。
- handler 解析 `page`（非数字/≤0 视为 1），先 count 再夹取末页，超出时按末页渲染。
- 模板新增分页条，链接保留 `q`；首/末页用不可点的 `span` 表示。
- 测试：35 篇笔记 → 第 1 页 30 条、第 2 页 5 条；`?page=99` 夹到末页；`?q=` 搜索翻页保留查询串且总数为匹配数；`?page=abc` 视为 1。

## 留给实现者

- 分页条的精确文案与样式细节、移动端换行。
- 是否需要把分页条同时放在列表顶部（当前决定：只放底部）。
- 部署与线上验证方式沿用 `scripts/deploy.sh --skip-chrome`。
