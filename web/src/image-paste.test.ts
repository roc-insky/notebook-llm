import { test } from "node:test";
import assert from "node:assert/strict";
import { ChangeSet } from "@codemirror/state";
import {
  classifyImages,
  hasImageCandidate,
  imageBatchRejectedText,
  imageInsertText,
  mapAnchor,
  pickImages,
  uploadAsset,
  uploadImage,
  type FetchLike,
} from "./image-paste.ts";

const MAX = 100 * 1024 * 1024;

test("pickImages 只留四类图片且不超过上限，顺序不变", () => {
  const files = [
    { type: "image/png", size: 10 },
    { type: "application/pdf", size: 10 },
    { type: "image/png", size: MAX + 1 },
    { type: "image/jpeg", size: MAX },
  ];
  assert.deepEqual(pickImages(files, MAX), [files[0], files[3]]);
  assert.deepEqual(pickImages(files, 10), [files[0]]);
  assert.equal(imageBatchRejectedText(MAX), "有图片超过 100 MB 或格式不支持，整批没有插入");
});

test("pickImages 拒绝零字节图片", () => {
  const files = [
    { type: "image/png", size: 0 },
    { type: "image/png", size: 1 },
  ];
  assert.deepEqual(pickImages(files, MAX), [files[1]]);
});

test("imageInsertText 一行一张、按顺序、空列表给空串", () => {
  assert.equal(
    imageInsertText(["![](assets/a.png)", "![](assets/b.png)"]),
    "![](assets/a.png)\n![](assets/b.png)",
  );
  assert.equal(imageInsertText([]), "");
});

test("mapAnchor：前面的插入整体右移，插入点处的字不吃进来", () => {
  const len = "hello world".length;
  assert.deepEqual(mapAnchor({ pos: 5 }, ChangeSet.of({ from: 0, insert: "XY" }, len)), { pos: 7 });
  // 用户正好在插入点处继续打字：插入点停在打进去的文字之前（assoc -1），不会把字吃掉。
  assert.deepEqual(mapAnchor({ pos: 5 }, ChangeSet.of({ from: 5, insert: "abc" }, len)), { pos: 5 });
  assert.deepEqual(mapAnchor({ pos: 5 }, ChangeSet.of({ from: 0, to: 3 }, len)), { pos: 2 });
});

test("hasImageCandidate 只看 MIME 前缀，不看能不能用", () => {
  assert.equal(hasImageCandidate([]), false);
  assert.equal(hasImageCandidate([{ type: "application/pdf" }, { type: "text/plain" }]), false);
  assert.equal(hasImageCandidate([{ type: "image/heic" }]), true);
  assert.equal(hasImageCandidate([{ type: "application/pdf" }, { type: "image/png" }]), true);
});

test("classifyImages：只有一张不合格的图 → 是图片事件、0 张可用、1 张被拒", () => {
  // 超限的截图、零字节文件、HEIC：pickImages 一张都不留，但事件仍算图片。
  for (const file of [
    { type: "image/png", size: MAX + 1 },
    { type: "image/png", size: 0 },
    { type: "image/heic", size: 1024 },
  ]) {
    assert.deepEqual(classifyImages([file], MAX), { images: [], imageAttempt: true, rejected: 1 });
  }
});

test("classifyImages：图和废文件混在一批 → 是图片事件、部分被拒", () => {
  const png = { type: "image/png", size: 10 };
  const big = { type: "image/png", size: MAX + 1 };
  assert.deepEqual(classifyImages([png, big], MAX), { images: [png], imageAttempt: true, rejected: 1 });
});

test("classifyImages：纯非图片（pdf、txt）→ 不是图片事件，一张都不接", () => {
  const files = [
    { type: "application/pdf", size: 10 },
    { type: "text/plain", size: 10 },
  ];
  assert.deepEqual(classifyImages(files, MAX), { images: [], imageAttempt: false, rejected: 2 });
  assert.deepEqual(classifyImages([], MAX), { images: [], imageAttempt: false, rejected: 0 });
});

test("classifyImages：全是可用图片 → 原样收下，没有拒收", () => {
  const files = [
    { type: "image/png", size: 10 },
    { type: "image/jpeg", size: MAX },
  ];
  assert.deepEqual(classifyImages(files, MAX), { images: files, imageAttempt: true, rejected: 0 });
});

test("uploadImage：成功时返回接口的 markdown，请求形状与设计一致", async () => {
  const file = new File([new Uint8Array([137, 80, 78, 71])], "shot.png", { type: "image/png" });
  const calls: { url: string; init: RequestInit }[] = [];
  const fetchOk: FetchLike = async (url, init) => {
    calls.push({ url, init });
    return {
      status: 200,
      ok: true,
      json: async () => ({
        markdown: "![](assets/x-shot.png)",
        linkMarkdown: "[shot.png](assets/x-shot.png)",
      }),
    };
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

test("uploadAsset：200 同时返回 markdown 与 linkMarkdown", async () => {
  const file = new File([new Uint8Array([1])], "doc.pdf", { type: "application/pdf" });
  const fetchOk: FetchLike = async () => ({
    status: 200,
    ok: true,
    json: async () => ({
      markdown: "[doc.pdf](assets/doc.pdf)",
      linkMarkdown: "[doc.pdf](assets/doc.pdf)",
    }),
  });
  assert.deepEqual(await uploadAsset(fetchOk, "note-1", file), {
    ok: true,
    markdown: "[doc.pdf](assets/doc.pdf)",
    linkMarkdown: "[doc.pdf](assets/doc.pdf)",
  });
});

test("uploadAsset：200 缺 linkMarkdown 时按 server 失败", async () => {
  const file = new File([new Uint8Array([1])], "a.png", { type: "image/png" });
  const fetchPartial: FetchLike = async () => ({
    status: 200,
    ok: true,
    json: async () => ({ markdown: "![](assets/a.png)" }),
  });
  assert.deepEqual(await uploadAsset(fetchPartial, "n", file), {
    ok: false,
    reason: "server",
    status: 200,
  });
});

test("uploadAsset：状态码映射到失败原因，网络异常不抛出", async () => {
  const file = new File([new Uint8Array([1])], "a.pdf", { type: "application/pdf" });
  const statusFetch = (status: number): FetchLike => async () => ({
    status,
    ok: status >= 200 && status < 300,
    json: async () => ({}),
  });
  assert.deepEqual(await uploadAsset(statusFetch(401), "n", file), { ok: false, reason: "auth", status: 401 });
  assert.deepEqual(await uploadAsset(statusFetch(413), "n", file), { ok: false, reason: "too_large", status: 413 });
  assert.deepEqual(await uploadAsset(statusFetch(415), "n", file), { ok: false, reason: "unsupported", status: 415 });
  assert.deepEqual(await uploadAsset(statusFetch(409), "n", file), { ok: false, reason: "conflict", status: 409 });
  assert.deepEqual(await uploadAsset(statusFetch(400), "n", file), { ok: false, reason: "server", status: 400 });
  assert.deepEqual(await uploadAsset(statusFetch(500), "n", file), { ok: false, reason: "server", status: 500 });
  const boom: FetchLike = async () => {
    throw new TypeError("failed to fetch");
  };
  assert.deepEqual(await uploadAsset(boom, "n", file), { ok: false, reason: "network" });
});
