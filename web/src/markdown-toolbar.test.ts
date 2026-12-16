import { test } from "node:test";
import assert from "node:assert/strict";
import { applyAction } from "./markdown-toolbar.ts";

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
