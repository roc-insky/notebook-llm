import { test } from "node:test";
import assert from "node:assert/strict";
import { resolveImageSrc, resolveAssetHref } from "./preview-links.ts";

test("resolveImageSrc 保留原图地址改写规则", () => {
  const base = "/n/1/assets/";
  assert.equal(resolveImageSrc("assets/a.png", base), "/n/1/assets/a.png");
  assert.equal(resolveImageSrc("./a.png", base), "/n/1/assets/a.png");
  assert.equal(resolveImageSrc("https://x/a.png", base), "https://x/a.png");
  assert.equal(resolveImageSrc("/x.png", base), "/x.png");
  assert.equal(resolveImageSrc("", base), "");
});

test("resolveAssetHref 只改写相对 assets 链接", () => {
  const base = "/n/1/assets/";
  assert.equal(resolveAssetHref("assets/doc%20(1).pdf", base), "/n/1/assets/doc%20(1).pdf");
  assert.equal(resolveAssetHref("./assets/x.zip", base), "/n/1/assets/x.zip");
  assert.equal(resolveAssetHref("assets2/x", base), "assets2/x");
  assert.equal(resolveAssetHref("report.pdf", base), "report.pdf");
  assert.equal(resolveAssetHref("https://x/y", base), "https://x/y");
  assert.equal(resolveAssetHref("/n/1/assets/x", base), "/n/1/assets/x");
  assert.equal(resolveAssetHref("#part", base), "#part");
});
