# 编辑器 Markdown 语法工具栏 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在编辑器左侧写入区上方加一条 16 个图标的 Markdown 语法工具栏，点击把语法插到光标处，有选区就包裹，再点一次拆掉。

**Architecture:** 插入规则抽成不依赖 CodeMirror 的纯函数模块 `web/src/markdown-toolbar.ts`（`applyAction` 返回一次连续替换 `{from,to,insert,selFrom,selTo}`），`web/src/editor.ts` 只负责建 DOM、接点击与快捷键、派发 dispatch。按钮清单与图标只在 TS 里存一份，模板留一个空容器。

**Tech Stack:** TypeScript + esbuild（`web/build.mjs`）、CodeMirror 6、`node --test`（Node ≥ 22.18 类型剥离）、Go 模板 `web/templates/editor.html`。

**Spec:** `docs/superpowers/specs/2026-12-16-editor-markdown-toolbar-design.md`

## Global Constraints

- 只改前端：不动 Go 代码，不加 npm 依赖，不用内联 `style`/`onclick`（CSP 是 nonce 白名单）。
- `web/dist` 是提交产物：改了 `web/src` 就必须 `cd web && node build.mjs` 并一起提交。
- 测试入口 `cd web && npm test`，两文件都跑；单文件可 `cd web && node --test src/markdown-toolbar.test.ts`。
- `markdown-toolbar.ts` 不 import CodeMirror 或任何包，测试直接跑源码。
- 颜色只用既有变量：`--ink`、`--ink-2`、`--rule`、`--accent`、`--hover`、`--mono`。
- 按钮 26×26，工具栏行高 34px；≤767px 按钮 34×34。
- 文案中文，语气同全站（说清做什么，带语法长什么样）。

## Review Focus

- 中文输入法组字时点按钮：预期不吞掉未上屏的拼音——`view.composing` 为真时直接返回（Task 4）。
- 段落中间插表格/代码块：预期前后自动补换行，不与上一行连成一团（Task 3 测试）。
- 选中粗体文字再点斜体：预期得到 `***x***`（粗+斜），不吃掉粗体（Task 1 测试）。
- 行首已有 `- ` 时点任务列表：预期替换成 `- [ ] `，不叠成 `- - [ ] `（Task 2 测试）。
- 点两次粗体后 ⌘Z：预期一次撤销回到只包裹一次的状态（Task 4 末尾手动核对）。
- 390px 下工具栏折成两行：预期不压住正文，正文仍可滚动（Task 4 末尾手动核对）。

---

### Task 1: 插入模块骨架 + 行内成对包裹 + 链接/图片

**Files:**
- Create: `web/src/markdown-toolbar.ts`
- Test: `web/src/markdown-toolbar.test.ts`
- Modify: `web/package.json`（`test` 脚本收两个文件）

**Interfaces:**
- Consumes: 无。
- Produces:
  - `type ActionId = "h1"|"h2"|"h3"|"bold"|"italic"|"strike"|"quote"|"ul"|"ol"|"task"|"code"|"codeblock"|"link"|"image"|"table"|"hr"`
  - `type Edit = { from: number; to: number; insert: string; selFrom: number; selTo: number }`
  - `type Action = { id: ActionId; label: string; title: string; icon: string }`
  - `const ACTIONS: Action[]`（16 项，顺序即工具栏顺序）
  - `function applyAction(doc: string, from: number, to: number, id: ActionId): Edit`
  - 常量 `MARKERS: Record<"bold"|"italic"|"strike"|"code", string>` = `**`、`*`、`~~`、`` ` ``

- [ ] **Step 1: 写失败的测试**

`web/src/markdown-toolbar.test.ts`，先写这些断言（`applyAction` 返回整个 Edit 对象，直接 `deepEqual`）：

```ts
test("无选区：插一对符号，光标落在中间", () => {
  assert.deepEqual(applyAction("hello", 5, 5, "bold"),
    { from: 5, to: 5, insert: "****", selFrom: 7, selTo: 7 });
});

test("有选区：包起来并保持选中原文", () => {
  assert.deepEqual(applyAction("hello", 1, 4, "bold"),
    { from: 1, to: 4, insert: "**ell**", selFrom: 3, selTo: 6 });
});

test("选中被同一对符号包住的文字：拆掉外围", () => {
  assert.deepEqual(applyAction("**x**", 2, 3, "bold"),
    { from: 0, to: 5, insert: "x", selFrom: 0, selTo: 1 });
});

test("连符号一起选中：拆掉内层", () => {
  assert.deepEqual(applyAction("**bold**", 0, 8, "bold"),
    { from: 0, to: 8, insert: "bold", selFrom: 0, selTo: 4 });
});

test("光标夹在空的一对符号之间：再点一次删掉", () => {
  assert.deepEqual(applyAction("****", 2, 2, "bold"),
    { from: 0, to: 4, insert: "", selFrom: 0, selTo: 0 });
});

test("粗体文字上点斜体：不吃掉粗体，得到粗+斜", () => {
  assert.deepEqual(applyAction("**x**", 2, 3, "italic"),
    { from: 2, to: 3, insert: "*x*", selFrom: 3, selTo: 4 });
});

test("四类行内符号互不串味", () => {
  assert.deepEqual(applyAction("x", 0, 1, "code"),
    { from: 0, to: 1, insert: "`x`", selFrom: 1, selTo: 2 });
  assert.deepEqual(applyAction("x", 0, 1, "strike"),
    { from: 0, to: 1, insert: "~~x~~", selFrom: 2, selTo: 3 });
});

test("跨行选区只包一次", () => {
  assert.deepEqual(applyAction("a\nb", 0, 3, "bold"),
    { from: 0, to: 3, insert: "**a\nb**", selFrom: 2, selTo: 5 });
});

test("链接：有选中包成 [选中](url) 并选中 url", () => {
  assert.deepEqual(applyAction("abc", 0, 3, "link"),
    { from: 0, to: 3, insert: "[abc](url)", selFrom: 6, selTo: 9 });
});

test("链接：无选中插 [文字](url) 并选中「文字」", () => {
  assert.deepEqual(applyAction("", 0, 0, "link"),
    { from: 0, to: 0, insert: "[文字](url)", selFrom: 1, selTo: 3 });
});

test("图片：插 ![](url) 并选中 url", () => {
  assert.deepEqual(applyAction("", 0, 0, "image"),
    { from: 0, to: 0, insert: "![](url)", selFrom: 4, selTo: 7 });
});

test("未知动作原样返回，不改文档", () => {
  assert.deepEqual(applyAction("abc", 1, 2, "nope" as never),
    { from: 1, to: 2, insert: "b", selFrom: 1, selTo: 2 });
});
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd web && node --test src/markdown-toolbar.test.ts`
Expected: FAIL，`Cannot find module './markdown-toolbar.ts'`。

- [ ] **Step 3: 实现模块**

`web/src/markdown-toolbar.ts`：类型如上；`ACTIONS` 16 项按 H1、H2、H3、粗体、斜体、删除线、引用、无序列表、有序列表、任务列表、行内代码、代码块、链接、图片、表格、分隔线排序，`label` 是按钮名（「粗体」），`title` 是「粗体 ⌘B — **文字**」这种带语法示例的说明，`icon` 是 16×16 `viewBox="0 0 16 16"`、`fill="none"`、`stroke="currentColor"`、`stroke-width="1.5"` 的 SVG 字符串（H1–H3 用 `<text font-family="ui-monospace,monospace" font-size="9">` 画），不含 `aria-*`（由按钮提供）。

`applyAction` 用 `if` 按 id 分派到 `inline`、`link`、`image` 三支，行前缀与块插入留 `default` 原样返回。三条决策：

- **成对包裹的四个守卫**按此顺序：无选区且左右紧邻同一对符号 → 删掉两侧（`selFrom=pos-len`）；无选区 → 插一对、光标居中；有选区且两侧紧邻 → 替成只有内文（`from-len, to+len`）；有选区且内文自身以该符号开头结尾（且长度 ≥ 2×len）→ 剥掉内层。其余包裹，`selFrom=from+len, selTo=to+len`。
- **「紧邻」必须是完整的符号串**：候选符号外紧挨的字符若与符号自身同字符，就不算匹配。因此 `**` 里的单个 `*` 不会被当成斜体符号，粗体文字上点斜体得到 `***x***` 而不是 `*x*`。
- **链接/图片是固定模板**，不做拆解：有选中 → `[选中](url)`、`selFrom = from+1+len+2`；无选中 → `[文字](url)`、选中「文字」（`from+1..from+3`）；图片恒为 `![](url)`、`selFrom = from+4`。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd web && node --test src/markdown-toolbar.test.ts`
Expected: PASS（12 个用例，0 failed）。

- [ ] **Step 5: 把新测试接进 npm test 并提交**

`web/package.json` 的 `test` 改为 `node --test src/image-paste.test.ts src/markdown-toolbar.test.ts`；跑 `cd web && npm test` 确认两文件都绿。

```bash
git add web/src/markdown-toolbar.ts web/src/markdown-toolbar.test.ts web/package.json
git commit -m "feat: markdown insertion rules for inline pairs, links and images"
```

---

### Task 2: 行首前缀（标题、引用、列表、任务）

**Files:**
- Modify: `web/src/markdown-toolbar.ts`（`applyAction` 加行前缀分支 + 行工具）
- Test: `web/src/markdown-toolbar.test.ts`

**Interfaces:**
- Consumes: Task 1 的 `applyAction(doc, from, to, id): Edit`、`Edit`。
- Produces: `applyAction` 对 `h1|h2|h3|quote|ul|ol|task` 生效；内部函数 `linePrefixEdit(doc: string, from: number, to: number, id: ActionId): Edit`（不导出也行，测试只经 `applyAction`）。

- [ ] **Step 1: 写失败的测试**

```ts
test("标题：光标行加前缀，光标停在原来那一列", () => {
  assert.deepEqual(applyAction("标题", 0, 0, "h2"),
    { from: 0, to: 2, insert: "## 标题", selFrom: 3, selTo: 3 });
});

test("标题：同级别再点一次取消", () => {
  assert.deepEqual(applyAction("## 标题", 3, 3, "h2"),
    { from: 0, to: 5, insert: "标题", selFrom: 0, selTo: 0 });
});

test("标题：不同级别是换级", () => {
  assert.deepEqual(applyAction("## 标题", 3, 3, "h1"),
    { from: 0, to: 5, insert: "# 标题", selFrom: 2, selTo: 2 });
});

test("多行选区：每行都加，整块被重新选中", () => {
  assert.deepEqual(applyAction("a\nb", 0, 3, "ul"),
    { from: 0, to: 3, insert: "- a\n- b", selFrom: 0, selTo: 7 });
});

test("前缀插在缩进之后，嵌套列表的缩进保住", () => {
  assert.deepEqual(applyAction("  item", 4, 4, "ul"),
    { from: 0, to: 6, insert: "  - item", selFrom: 6, selTo: 6 });
});

test("行首已有别的列表符号：替换，不叠加", () => {
  assert.deepEqual(applyAction("- a", 2, 2, "task"),
    { from: 0, to: 3, insert: "- [ ] a", selFrom: 6, selTo: 6 });
});

test("同组符号再点一次取消，不同组叠成嵌套", () => {
  assert.deepEqual(applyAction("> - a", 4, 4, "ul"),
    { from: 0, to: 5, insert: "> a", selFrom: 2, selTo: 2 });
  assert.deepEqual(applyAction("- a", 2, 2, "quote"),
    { from: 0, to: 3, insert: "> - a", selFrom: 4, selTo: 4 });
});

test("选区正好停在下一行行首时不含那一行", () => {
  assert.deepEqual(applyAction("a\nb\nc", 0, 2, "quote"),
    { from: 0, to: 1, insert: "> a", selFrom: 0, selTo: 3 });
});

test("有序列表每行都写 1.", () => {
  assert.deepEqual(applyAction("a\nb", 0, 3, "ol"),
    { from: 0, to: 3, insert: "1. a\n1. b", selFrom: 0, selTo: 9 });
});
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd web && node --test src/markdown-toolbar.test.ts`
Expected: 新用例 FAIL（`default` 分支原样返回），旧用例仍 PASS。

- [ ] **Step 3: 实现行前缀**

决策：

- 作用行：起始行 = 含 `from` 的行；结束行 = 含 `to === from ? from : to - 1` 的行（所以选区停在下一行行首时不含它）。
- 一次替换覆盖「首行行首 → 末行行尾」，`insert` 是把各行重写后用 `\n` 拼起来。
- 行首缩进 `^\s*` 保持不动，前缀插在缩进之后；**引用也插在缩进之后**。
- 三组前缀：标题组 `#{1,6} `；列表组 `- `、`* `、`+ `、`1. `、`- [ ] `、`- [x] `（同组互相替换，任务列表优先于 `- ` 识别）；引用组 `> `（只和自己一组，所以引用和列表能叠成 `> - a`）。
- 同组同符号再点 = 去掉；标题目标级别等于现有级别 = 去掉；否则替换。
- 光标（无选区）落在 `from + (新前缀长 - 旧前缀长)`，并夹在 `[行首, 行尾]` 之间；多行选区改成选中整块 `[from, from+insert.length]`。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd web && npm test`（两个文件都需要绿）
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add web/src/markdown-toolbar.ts web/src/markdown-toolbar.test.ts
git commit -m "feat: line-prefix markdown actions with toggle and nesting"
```

---

### Task 3: 成块插入（代码块、表格、分隔线）

**Files:**
- Modify: `web/src/markdown-toolbar.ts`
- Test: `web/src/markdown-toolbar.test.ts`

**Interfaces:**
- Consumes: Task 1 的 `Edit`、`applyAction`。
- Produces: `applyAction` 对 `codeblock|table|hr` 生效；内部辅助 `padBlock(doc: string, pos: number): string`（需要时返回 `"\n"`，否则 `""`）。

- [ ] **Step 1: 写失败的测试**

```ts
test("代码块：无选中插入三行，光标在中间空行", () => {
  assert.deepEqual(applyAction("", 0, 0, "codeblock"),
    { from: 0, to: 0, insert: "```\n\n```", selFrom: 4, selTo: 4 });
});

test("代码块：有选中把选区夹进围栏并保持选中", () => {
  assert.deepEqual(applyAction("x=1", 0, 3, "codeblock"),
    { from: 0, to: 3, insert: "```\nx=1\n```", selFrom: 4, selTo: 7 });
});

test("分段中间插入：先补换行，块不粘在上一行", () => {
  assert.deepEqual(applyAction("上一行", 3, 3, "codeblock"),
    { from: 3, to: 3, insert: "\n```\n\n```", selFrom: 8, selTo: 8 });
  assert.deepEqual(applyAction("上一行", 3, 3, "hr"),
    { from: 3, to: 3, insert: "\n---", selFrom: 7, selTo: 7 });
});

test("空行里插分隔线不补换行", () => {
  assert.deepEqual(applyAction("", 0, 0, "hr"),
    { from: 0, to: 0, insert: "---", selFrom: 3, selTo: 3 });
});

test("表格：三行模板，光标选中「列 1」", () => {
  assert.deepEqual(applyAction("", 0, 0, "table"),
    { from: 0, to: 0, insert: "| 列 1 | 列 2 |\n| --- | --- |\n|  |  |", selFrom: 2, selTo: 5 });
});
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd web && node --test src/markdown-toolbar.test.ts`
Expected: 新用例 FAIL，旧用例 PASS。

- [ ] **Step 3: 实现块插入**

决策：

- 三个动作都先算 `pad = padBlock(doc, pos)`：插入点不在行首（`pos > 0` 且 `doc[pos-1] !== "\n"`）时 `pad = "\n"`，否则空串。
- 代码块：无选中 → `pad + "```\n\n```"`，光标在 `from + pad.length + 4`；有选中 → `pad + "```\n" + 内文 + "\n```"`，选中内文。
- 分隔线：`pad + "---"`，光标在插入末尾。
- 表格：`pad + "| 列 1 | 列 2 |\n| --- | --- |\n|  |  |"`，选中第一行表头的「列 1」（`from + pad.length + 2` 起 3 个字符）。
- 插入点之后同一行剩余的文字不动，留在块后面。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd web && npm test`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add web/src/markdown-toolbar.ts web/src/markdown-toolbar.test.ts
git commit -m "feat: block markdown actions for code fences, tables and rules"
```

---

### Task 4: 模板容器、工具栏接线、样式、快捷键，重建 dist

**Files:**
- Modify: `web/templates/editor.html`（`.pane-write` 里加容器）
- Modify: `web/src/editor.ts`（渲染按钮、点击、快捷键、焦点）
- Modify: `web/src/app.css`（`.md-toolbar` / `.md-btn`）
- Modify: `web/dist/*`（构建产物）

**Interfaces:**
- Consumes: Task 1–3 的 `ACTIONS`、`applyAction`、`Edit`、`ActionId`。
- Produces: 浏览器里可点的工具栏；`runAction(id: ActionId): void` 在 `start()` 内。

- [ ] **Step 1: 模板加容器**

`web/templates/editor.html` 第 27 行改成：

```html
<div class="pane pane-write">
  <div class="md-toolbar" id="md-toolbar" role="toolbar" aria-label="Markdown 语法"></div>
  <div class="cm-host" id="cm"></div>
</div>
```

（容器留空，内容由脚本填；没脚本时它就是一条空的细栏，不影响正文。）

- [ ] **Step 2: 接线 `editor.ts`**

在 `start()` 里、`view` 建好之后加三件事：

```ts
const toolbar = document.getElementById("md-toolbar");
if (toolbar) {
  toolbar.innerHTML = ACTIONS.map(
    (a) =>
      `<button type="button" class="md-btn" data-md="${a.id}" title="${a.title}" aria-label="${a.label}"><span aria-hidden="true">${a.icon}</span></button>`,
  ).join("");
  // 点按钮不能让编辑器失焦：sel 和光标都要留着。
  toolbar.addEventListener("mousedown", (event) => event.preventDefault());
  toolbar.addEventListener("click", (event) => {
    const button = (event.target as HTMLElement).closest<HTMLButtonElement>("button[data-md]");
    const id = button?.dataset.md as ActionId | undefined;
    if (id) runAction(id);
  });
}

const runAction = (id: ActionId) => {
  if (view.composing) return; // 输入法组字中途不动文档
  const sel = view.state.selection.main;
  const edit = applyAction(view.state.doc.toString(), sel.from, sel.to, id);
  view.dispatch({
    changes: { from: edit.from, to: edit.to, insert: edit.insert },
    selection: { anchor: edit.selFrom, head: edit.selTo },
    scrollIntoView: true,
  });
  if (view.hasFocus) view.focus();
};
```

注意 `runAction` 是 `const`，要放在两个监听器之前（监听器回调运行时才用到它，但函数体里的 `const` 必须先声明，按 `saveNow` 那样的顺序组织即可）。

`keymap.of([...])` 里追加三条，与现有 `Mod-s` 并列：

```ts
{ key: "Mod-b", run: () => (runAction("bold"), true) },
{ key: "Mod-i", run: () => (runAction("italic"), true) },
{ key: "Mod-k", run: () => (runAction("link"), true) },
```

- [ ] **Step 3: 样式**

`web/src/app.css` 里 `.panes` 规则之前加：

```css
.md-toolbar {
  flex: 0 0 auto;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 2px;
  padding: 4px 6px;
  border-bottom: 1px solid var(--rule);
}
.md-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 26px;
  height: 26px;
  padding: 0;
  border: 0;
  border-radius: 3px;
  background: transparent;
  color: var(--ink-2);
  font: inherit;
  cursor: pointer;
}
.md-btn:hover { background: var(--hover); color: var(--ink); }
.md-btn:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.md-btn svg { display: block; width: 16px; height: 16px; }
```

`@media (max-width: 767px)` 里追加：

```css
.md-btn { width: 34px; height: 34px; }
```

- [ ] **Step 4: 构建并检查产物**

Run: `cd web && node build.mjs`
Expected: 打出 `dist/editor.js`、`dist/app.css` 等，无报错；`dist/note.css` 仍在 4096 字节内。

Run: `cd web && node -e "const s=require('fs').readFileSync('dist/editor.js','utf8'); if(!/md-btn/.test(s)) throw new Error('toolbar missing'); console.log('ok')"`
Expected: `ok`。

- [ ] **Step 5: 跑全部检查**

Run: `cd web && npm test && go build ./... && go test ./...`
Expected: 前端测试全绿；Go 全绿（无 Go 改动）。

- [ ] **Step 6: 手动核对四件事**

部署/本地起服务后在编辑器页逐项确认：点 16 个按钮各一次、右侧预览 350ms 内跟上；选中一段点两次粗体能包住再拆掉；⌘Z 一次只回退一次插入；输入法打拼音时点按钮不吃字；390px 宽下工具栏折行但不压住正文。

- [ ] **Step 7: 提交**

```bash
git add web/templates/editor.html web/src/editor.ts web/src/app.css web/dist web/package.json
git commit -m "feat: markdown syntax toolbar above the editor pane"
```

---

## 自检记录

- 规格覆盖：16 个按钮（Task 1 `ACTIONS` + Task 4 渲染）、包裹/拆解（Task 1）、行前缀与取消（Task 2）、块插入与补换行（Task 3）、链接/图片占位（Task 1）、焦点与撤销（Task 4）、窄屏折行（Task 4 Step 3）、构建与提交 dist（Task 4）均有任务。
- 接口一致：全计划只有 `applyAction(doc, from, to, id): Edit` 一个入口，`Edit` 字段名在四个任务里一致。
- 审查重点 6 条各有落点：5 条有测试（Task 1 ×2、Task 2 ×2、Task 3 ×1），组字与撤销两条在 Task 4 Step 6 手动核对。
