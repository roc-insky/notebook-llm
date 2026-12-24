import { test } from "node:test";
import assert from "node:assert/strict";
import {
  parseUploadPolicy,
  fileExtension,
  classifyAttachments,
  attachmentRejectionText,
  attachmentFailureText,
} from "./attachment-upload.ts";

test("parseUploadPolicy 解析 data 属性并过滤非法项", () => {
  assert.deepEqual(parseUploadPolicy("pdf DOC\nzip", "1"), {
    extensions: ["pdf", "doc", "zip"],
    maxBytes: 1024 * 1024,
  });
  assert.deepEqual(parseUploadPolicy("pdf, ..doc, exe/", "101"), {
    extensions: ["pdf"],
    maxBytes: 100 * 1024 * 1024,
  });
  assert.deepEqual(parseUploadPolicy(undefined, undefined), {
    extensions: [],
    maxBytes: 100 * 1024 * 1024,
  });
});

test("fileExtension 取最后一个后缀并转小写", () => {
  assert.equal(fileExtension("季度报告.PDF"), "pdf");
  assert.equal(fileExtension("a.tar.gz"), "gz");
  assert.equal(fileExtension("README"), "");
  assert.equal(fileExtension(".bashrc"), "");
  assert.equal(fileExtension("a."), "");
});

test("classifyAttachments 按空文件/超限/扩展名分类并保序", () => {
  const policy = { extensions: ["pdf", "zip"], maxBytes: 100 * 1024 * 1024 };
  const batch = classifyAttachments(
    [
      { name: "ok.pdf", type: "", size: 10 },
      { name: "big.pdf", type: "", size: 100 * 1024 * 1024 + 1 },
      { name: "none.exe", type: "", size: 1 },
      { name: "empty.pdf", type: "", size: 0 },
      { name: "noext", type: "", size: 5 },
      { name: "ok.ZIP", type: "", size: 100 * 1024 * 1024 },
    ],
    policy,
  );
  assert.deepEqual(batch.accepted.map((f) => f.name), ["ok.pdf", "ok.ZIP"]);
  assert.equal(batch.tooLarge, 1);
  assert.equal(batch.unsupported, 2);
  assert.equal(batch.empty, 1);
  assert.equal(attachmentRejectionText(batch, policy), "有1 个文件超过上限 100 MB，2 个文件类型不在允许列表，1 个空文件，未插入");
});

test("classifyAttachments 空列表拒绝所有附件", () => {
  const policy = { extensions: [], maxBytes: 100 * 1024 * 1024 };
  const batch = classifyAttachments([{ name: "a.pdf", type: "", size: 1 }], policy);
  assert.equal(batch.accepted.length, 0);
  assert.equal(batch.unsupported, 1);
});

test("attachmentFailureText 按原因给中文提示", () => {
  const policy = { extensions: ["pdf"], maxBytes: 5 * 1024 * 1024 };
  assert.equal(attachmentFailureText({ ok: false, reason: "too_large" }, policy), "文件超过上限 5 MB");
  assert.equal(attachmentFailureText({ ok: false, reason: "unsupported" }, policy), "该文件类型不在允许列表");
  assert.equal(attachmentFailureText({ ok: false, reason: "network" }, policy), "文件上传失败，检查连接后重试");
  assert.equal(attachmentFailureText({ ok: false, reason: "server", status: 500 }, policy), "文件上传失败（HTTP 500）");
  assert.equal(attachmentFailureText({ ok: false, reason: "conflict" }, policy), "同名文件已存在且内容不同");
});
