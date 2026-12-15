import { test } from "node:test";
import assert from "node:assert/strict";
import { ChangeSet } from "@codemirror/state";
import {
  MAX_IMAGE_BYTES,
  imageInsertText,
  mapAnchor,
  pickImages,
  uploadImage,
  type FetchLike,
} from "./image-paste.ts";

test("pickImages 只留四类图片且不超过 10 MiB，顺序不变", () => {
  const files = [
    { type: "image/png", size: 10 },
    { type: "application/pdf", size: 10 },
    { type: "image/png", size: MAX_IMAGE_BYTES + 1 },
    { type: "image/jpeg", size: MAX_IMAGE_BYTES },
  ];
  assert.deepEqual(pickImages(files), [files[0], files[3]]);
  assert.equal(MAX_IMAGE_BYTES, 10485760);
});

test("imageInsertText 一行一张、按顺序、空列表给空串", () => {
  assert.equal(
    imageInsertText(["![](assets/a.png)", "![](assets/b.png)"]),
    "![](assets/a.png)\n![](assets/b.png)",
  );
  assert.equal(imageInsertText([]), "");
});

test("mapAnchor：前面的插入整体右移，锚点末尾的插入不吃进来", () => {
  const len = "hello world".length;
  assert.deepEqual(mapAnchor({ from: 5, to: 7, caret: 6 }, ChangeSet.of({ from: 0, insert: "XY" }, len)), {
    from: 7,
    to: 9,
    caret: 8,
  });
  // 插入点正好在选区末尾：to 跟到插入之后（assoc 1），caret 停在插入之前（assoc -1）。
  assert.deepEqual(mapAnchor({ from: 5, to: 7, caret: 7 }, ChangeSet.of({ from: 7, insert: "AB" }, len)), {
    from: 5,
    to: 9,
    caret: 7,
  });
  assert.deepEqual(mapAnchor({ from: 5, to: 7, caret: 6 }, ChangeSet.of({ from: 0, to: 3 }, len)), {
    from: 2,
    to: 4,
    caret: 3,
  });
});

test("uploadImage：成功时返回接口的 markdown，请求形状与设计一致", async () => {
  const file = new File([new Uint8Array([137, 80, 78, 71])], "shot.png", { type: "image/png" });
  const calls: { url: string; init: RequestInit }[] = [];
  const fetchOk: FetchLike = async (url, init) => {
    calls.push({ url, init });
    return { status: 200, ok: true, json: async () => ({ markdown: "![](assets/x-shot.png)" }) };
  };
  assert.deepEqual(await uploadImage(fetchOk, "note-1", file), {
    ok: true,
    markdown: "![](assets/x-shot.png)",
  });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, "/api/notes/note-1/assets");
  assert.equal(calls[0].init.method, "POST");
  assert.equal(calls[0].init.credentials, "same-origin");
  assert.equal((calls[0].init.headers as Record<string, string>)["X-Requested-With"], "fetch");
  const form = calls[0].init.body as FormData;
  assert.equal((form.get("file") as File).name, "shot.png");
});

test("uploadImage：状态码映射到失败原因，网络异常不抛出", async () => {
  const file = new File([new Uint8Array([1])], "a.png", { type: "image/png" });
  const statusFetch = (status: number): FetchLike => async () => ({
    status,
    ok: status >= 200 && status < 300,
    json: async () => ({}),
  });
  assert.deepEqual(await uploadImage(statusFetch(401), "n", file), { ok: false, reason: "auth", status: 401 });
  assert.deepEqual(await uploadImage(statusFetch(413), "n", file), { ok: false, reason: "too_large", status: 413 });
  assert.deepEqual(await uploadImage(statusFetch(415), "n", file), { ok: false, reason: "unsupported", status: 415 });
  assert.deepEqual(await uploadImage(statusFetch(409), "n", file), { ok: false, reason: "conflict", status: 409 });
  assert.deepEqual(await uploadImage(statusFetch(500), "n", file), { ok: false, reason: "server", status: 500 });
  assert.deepEqual(await uploadImage(statusFetch(200), "n", file), { ok: false, reason: "server", status: 200 });
  const boom: FetchLike = async () => {
    throw new TypeError("failed to fetch");
  };
  assert.deepEqual(await uploadImage(boom, "n", file), { ok: false, reason: "network" });
});
