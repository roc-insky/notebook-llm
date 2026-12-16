import { test } from "node:test";
import assert from "node:assert/strict";
import { ACTIONS, applyAction } from "./markdown-toolbar.ts";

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

test("斜体光标落在粗体符号中间：不拆粗体，重新插一对斜体（回归）", () => {
  const doc = "**x**";
  const edit = applyAction(doc, 1, 1, "italic");
  assert.deepEqual(edit, { from: 1, to: 1, insert: "**", selFrom: 2, selTo: 2 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "****x**");
});

test("删除线光标落在另一个删除线符号上：不误删（回归镜像）", () => {
  const doc = "~~x~~";
  const edit = applyAction(doc, 1, 1, "strike");
  assert.deepEqual(edit, { from: 1, to: 1, insert: "~~~~", selFrom: 3, selTo: 3 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "~~~~~~x~~");
});

test("删除线：选区起点落在更长的符号串里：不拆外侧（回归镜像）", () => {
  const doc = "~~~~x~~";
  const edit = applyAction(doc, 2, 5, "strike");
  assert.deepEqual(edit, { from: 2, to: 5, insert: "~~~~x~~", selFrom: 4, selTo: 7 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "~~~~~~x~~~~");
});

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

test("ACTIONS 契约：16 项、工具栏顺序与图标结构", () => {
  assert.equal(ACTIONS.length, 16);
  assert.deepEqual(ACTIONS.map((action) => action.id), [
    "h1", "h2", "h3", "bold", "italic", "strike", "quote", "ul", "ol", "task",
    "code", "codeblock", "link", "image", "table", "hr",
  ]);
  for (const action of ACTIONS) {
    assert.ok(action.icon.includes('viewBox="0 0 16 16"'), action.id);
    assert.ok(action.icon.includes('fill="none"'), action.id);
    assert.ok(action.icon.includes('stroke="currentColor"'), action.id);
    assert.ok(action.icon.includes('stroke-width="1.5"'), action.id);
    assert.ok(!action.icon.includes("aria-"), action.id);
  }
  for (const id of ["h1", "h2", "h3"]) {
    const icon = ACTIONS.find((action) => action.id === id)!.icon;
    assert.ok(
      icon.includes('<text font-family="ui-monospace,monospace" font-size="9">'),
      id,
    );
  }
});

test("斜体点在空的一对符号中间：再点一次拆掉（R10 修订）", () => {
  const doc = "**";
  const edit = applyAction(doc, 1, 1, "italic");
  assert.deepEqual(edit, { from: 0, to: 2, insert: "", selFrom: 0, selTo: 0 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "");
});

test("斜体点在两侧都是星号、且星号后紧跟文字的位置：不误删（回归）", () => {
  const doc = "a**bc";
  const edit = applyAction(doc, 2, 2, "italic");
  assert.deepEqual(edit, { from: 1, to: 3, insert: "", selFrom: 1, selTo: 1 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "abc");
});

test("空文档四种成对动作各点两次都回到空文档", () => {
  for (const id of ["bold", "italic", "strike", "code"] as const) {
    const first = applyAction("", 0, 0, id);
    const doc = first.insert;
    const second = applyAction(doc, first.selFrom, first.selTo, id);
    assert.equal(doc.slice(0, second.from) + second.insert + doc.slice(second.to), "", id);
  }
});

test("选中整段粗体文字点斜体：包成粗+斜，不降级成斜体（回归）", () => {
  const doc = "**a**";
  const edit = applyAction(doc, 0, 5, "italic");
  assert.deepEqual(edit, { from: 0, to: 5, insert: "***a***", selFrom: 1, selTo: 6 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "***a***");
});

test("行首就是换行符：光标在第一行，不跳到第二行（回归）", () => {
  const doc = "\nabc";
  const edit = applyAction(doc, 0, 0, "ul");
  assert.deepEqual(edit, { from: 0, to: 0, insert: "- ", selFrom: 2, selTo: 2 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "- \nabc");
});

test("文档只有一个换行符：引用插在第一行，不插到换行之后（回归）", () => {
  const doc = "\n";
  const edit = applyAction(doc, 0, 0, "quote");
  assert.deepEqual(edit, { from: 0, to: 0, insert: "> ", selFrom: 2, selTo: 2 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "> \n");
});

test("CRLF 空行：回车符不被当成缩进（回归）", () => {
  const doc = "a\r\n\r\nb";
  const edit = applyAction(doc, 0, 6, "ul");
  assert.deepEqual(edit, { from: 0, to: 6, insert: "- a\r\n- \r\n- b", selFrom: 0, selTo: 12 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "- a\r\n- \r\n- b");
});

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

test("同一行剩余的文字被移到块下方", () => {
  const doc = "abc";
  const edit = applyAction(doc, 1, 1, "hr");
  assert.deepEqual(edit, { from: 1, to: 1, insert: "\n---\n", selFrom: 5, selTo: 5 });
  assert.equal(doc.slice(0, edit.from) + edit.insert + doc.slice(edit.to), "a\n---\nbc");
});

test("块插入：行尾有文字时补尾换行（代码块/表格/分隔线）", () => {
  assert.deepEqual(applyAction("abc", 1, 1, "codeblock"),
    { from: 1, to: 1, insert: "\n```\n\n```\n", selFrom: 6, selTo: 6 });
  assert.deepEqual(applyAction("abc", 1, 1, "table"),
    { from: 1, to: 1, insert: "\n| 列 1 | 列 2 |\n| --- | --- |\n|  |  |\n", selFrom: 4, selTo: 7 });
  assert.deepEqual(applyAction("abcd", 1, 3, "codeblock"),
    { from: 1, to: 3, insert: "\n```\nbc\n```\n", selFrom: 6, selTo: 8 });
  assert.deepEqual(applyAction("abcd", 1, 3, "hr"),
    { from: 1, to: 3, insert: "\n---\n", selFrom: 5, selTo: 5 });
});

test("块插入：插入点是行尾（文档末尾）时不补尾换行", () => {
  assert.deepEqual(applyAction("abc", 3, 3, "hr"),
    { from: 3, to: 3, insert: "\n---", selFrom: 7, selTo: 7 });
});

test("块插入：行首不补前导换行，行尾有文字补尾换行", () => {
  assert.deepEqual(applyAction("\nabc", 1, 1, "hr"),
    { from: 1, to: 1, insert: "---\n", selFrom: 4, selTo: 4 });
});

test("已有列表下的标题：残留的标题前缀被剥掉，不叠成 ## ##", () => {
  assert.deepEqual(applyAction("- ## a", 7, 7, "h2"),
    { from: 0, to: 6, insert: "## a", selFrom: 4, selTo: 4 });
  assert.deepEqual(applyAction("- ## a", 6, 6, "h2"),
    { from: 0, to: 6, insert: "## a", selFrom: 4, selTo: 4 });
});

test("多行都变成任务列表，整块被重新选中", () => {
  assert.deepEqual(applyAction("- a\n- b", 0, 7, "task"),
    { from: 0, to: 7, insert: "- [ ] a\n- [ ] b", selFrom: 0, selTo: 15 });
});

test("非折叠的单行选区加前缀：整行改写并全选中", () => {
  assert.deepEqual(applyAction("hello", 1, 4, "ul"),
    { from: 0, to: 5, insert: "- hello", selFrom: 0, selTo: 7 });
});

test("已勾选的任务再点任务列表：取消勾选", () => {
  assert.deepEqual(applyAction("- [x] a", 4, 4, "task"),
    { from: 0, to: 7, insert: "- [ ] a", selFrom: 4, selTo: 4 });
  assert.deepEqual(applyAction("- [x] a", 0, 7, "task"),
    { from: 0, to: 7, insert: "- [ ] a", selFrom: 0, selTo: 7 });
});
