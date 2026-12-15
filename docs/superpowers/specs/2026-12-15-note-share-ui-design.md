# 列表页「分享」入口 — 设计

状态：待批准
日期：2026-12-15
关联：[临时分享链接设计](2026-12-15-note-share-link-design.md)（`/s/{token}/` 与三个 API）

## 意图

分享链接目前只能靠 `curl` 调 `POST /api/notes/{id}/share` 拿到。用户要的是"我现在就把它给某人看一眼"：在列表里点一下就出链接，点一下就进剪贴板。30 分钟的有效期对"临时看一眼"够用，不做时长选项。

## 目标

- 「全部笔记」每一行（含搜索结果，同一模板）末尾有「分享」按钮。
- 点它，在该行下方弹出一块小面板：完整链接 + 「复制」按钮 + 到期时间。
- 复制成功后按钮短暂变成「已复制」，屏幕阅读器播报同样的信息。
- 回收站页不出现分享入口（回收站里的笔记本来就不能签发）。

## 非目标

- 不改任何 Go 处理逻辑与 API；链接仍由 `POST /api/notes/{id}/share` 现铸。
- 不做二维码、不做"已分享列表"、不做撤销入口（撤销走 API）。
- 不做键盘以外的浮层导航（不是模态对话框，不锁焦点）。
- 不引入任何前端依赖。

## 考虑过的做法

- **A. 行内浮层**（选定）：改 `list.html`、`app.ts`、`app.css`。纯 CSS 定位挂在行内，无依赖，一步到位。
- **B. 居中模态**：同一套请求逻辑，遮罩 + 对话框。手机上更稳，但打断列表上下文，与全站"安静、无卡片无阴影"的调性冲突。
- **C. 不碰剪贴板**：面板里放已全选的只读输入框，用户自己按 Ctrl/Cmd+C。兼容性最好，但"点一下"变成"点两下"。

## 设计

### 标记

`web/templates/list.html` 的行内动作组里，「看」之后、「移到回收站」之前加：

```html
<button class="btn-quiet share-toggle" type="button"
        data-share-note="{{.ID}}" aria-expanded="false"
        aria-controls="share-pop-{{.ID}}"
        aria-label="分享链接：{{.Title}}">分享</button>
```

常显（不像 `.row-action` 悬停才出现）：分享是正向动作，和「看」同级。

### 浮层

首次点开时由 `app.ts` 在该 `<li>` 内建一次，之后复用：

```html
<div class="share-pop" id="share-pop-<id>" role="group" aria-label="分享链接">
  <a class="share-url" href="…" target="_blank" rel="noopener"><span class="share-url-text">…</span></a>
  <div class="share-foot">
    <span class="share-exp">有效至 18:27</span>
    <button class="btn share-copy" type="button">复制</button>
  </div>
  <p class="share-note" role="status" aria-live="polite"></p>
</div>
```

- 定位：`.note-row { position: relative }`，`.share-pop { position: absolute; top: 100%; right: 0 }`，宽度 `min(380px, calc(100vw - 36px))`。
- 翻开方向：插入后量一次 `getBoundingClientRect()`，若底边超出视口就加 `data-flip="up"`，改为贴在行上方（`bottom: 100%`）。这一步是唯一需要 JS 参与定位的地方。
- 外观沿用设计变量：1px `var(--rule)` 描边、`var(--paper)` 底、圆角 3px、无阴影；链接用 `var(--mono)`、`overflow-wrap: anywhere`。

### 交互

- 点「分享」开；再点关；点面板外部关；Esc 关；同时只开一个。
- 打开时若该行已有未过期链接（页面内缓存，存在元素 `dataset` 上），直接复用；否则 POST 铸一条，期间面板显示「生成中…」、按钮置 disabled。
- 到期时间取响应的 `expiresAt`，按本地时区格式化成 `有效至 HH:MM`；距到期不足 5 秒视为过期，重新铸。
- 复制：`navigator.clipboard.writeText(url)` → 失败则临时 `<textarea>` + `execCommand("copy")` → 再失败就选中链接文本，状态行写「已选中，按 Ctrl/Cmd+C 复制」。成功后按钮文案变「已复制」，1.6 秒后复原，`role="status"` 区域写「链接已复制」。
- 失败面：
  - 401 → 跳 `/login?next=…`（沿用 `app.ts` 现有写法）。
  - 404 → 面板内提示「这篇笔记不在了（可能已被删除）。刷新列表。」并关闭。
  - 其它 → 面板内提示「生成链接失败：服务返回 N。稍后重试。」
- 可访问性：切换按钮 `aria-expanded` 同步；打开后焦点移到「复制」按钮（不锁焦点，Tab 可走）。

### 构建与验证

- `cd web && node web/build.mjs` 重建已提交的 `web/dist`（改了 `app.ts`/`app.css` 必须重建，否则线上是旧产物）。
- Go 侧补一条断言：`internal/httpapi/ui_test.go` 的 `TestListAndEditorPages` 里检查列表页含 `data-share-note="<id>"`。
- 手工验证：起服务 → 列表点分享 → 复制 → 粘到无痕窗口打开 → 30 分钟后（或撤掉服务端时间）确认失效文案。

## 留给实现者

- 文案的具体措辞（按现有中文风格：说清发生了什么、下一步做什么）。
- 移动端 480px 以下是否需要把面板改成整行宽度。
- 是否顺手把 `.row-action`（移到回收站）在触屏下的表现一起看一眼。
