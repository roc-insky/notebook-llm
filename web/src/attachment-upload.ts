/** Pure helpers for the upload policy, attachment classification and error copy. */

import type { AssetUpload } from "./image-paste.ts";

export type UploadPolicy = { extensions: string[]; maxBytes: number };

const DEFAULT_MAX_MB = 100;
const EXTENSION_PATTERN = /^[a-z0-9]{1,10}$/;

/** Parse the editor root's data attributes into a usable policy. */
export function parseUploadPolicy(
  exts: string | undefined,
  maxMB: string | undefined,
): UploadPolicy {
  const extensions: string[] = [];
  for (const part of (exts ?? "").split(/[\s,]+/)) {
    const ext = part.trim().toLowerCase().replace(/^\./, "");
    if (EXTENSION_PATTERN.test(ext) && !extensions.includes(ext)) extensions.push(ext);
  }
  const mb = maxMB !== undefined && /^\d+$/.test(maxMB) ? Number(maxMB) : NaN;
  const effective = Number.isInteger(mb) && mb >= 1 && mb <= 100 ? mb : DEFAULT_MAX_MB;
  return { extensions, maxBytes: effective * 1024 * 1024 };
}

/** Last dot-separated suffix, lower-cased; "" for dotfiles, no suffix or trailing dot. */
export function fileExtension(name: string): string {
  const i = name.lastIndexOf(".");
  if (i <= 0 || i === name.length - 1) return "";
  return name.slice(i + 1).toLowerCase();
}

export type AttachmentBatch<T> = {
  /** Files that passed all checks, in payload order. */
  accepted: T[];
  tooLarge: number;
  unsupported: number;
  empty: number;
};

/** Split one batch into accepted files and rejection counts, preserving order. */
export function classifyAttachments<T extends { name: string; type: string; size: number }>(
  files: Iterable<T>,
  policy: UploadPolicy,
): AttachmentBatch<T> {
  const batch: AttachmentBatch<T> = { accepted: [], tooLarge: 0, unsupported: 0, empty: 0 };
  for (const file of files) {
    if (file.size === 0) batch.empty += 1;
    else if (file.size > policy.maxBytes) batch.tooLarge += 1;
    else if (!policy.extensions.includes(fileExtension(file.name))) batch.unsupported += 1;
    else batch.accepted.push(file);
  }
  return batch;
}

/**
 * The policy limit in MB. Real policies are whole megabytes (maxBytes >> 20);
 * a sub-MB budget is shown as its raw number rather than collapsing to "0 MB".
 */
function limitMB(policy: UploadPolicy): number {
  return policy.maxBytes >= 1024 * 1024 ? policy.maxBytes >> 20 : policy.maxBytes;
}

/** One sentence explaining why a batch was not inserted; "" when nothing was rejected. */
export function attachmentRejectionText(
  batch: { tooLarge: number; unsupported: number; empty: number },
  policy: UploadPolicy,
): string {
  const parts: string[] = [];
  if (batch.tooLarge > 0) parts.push(`${batch.tooLarge} 个文件超过上限 ${limitMB(policy)} MB`);
  if (batch.unsupported > 0) parts.push(`${batch.unsupported} 个文件类型不在允许列表`);
  if (batch.empty > 0) parts.push(`${batch.empty} 个空文件`);
  return parts.length > 0 ? `有${parts.join("，")}，未插入` : "";
}

/** User-facing copy for one failed asset upload. */
export function attachmentFailureText(
  result: Extract<AssetUpload, { ok: false }>,
  policy: UploadPolicy,
): string {
  switch (result.reason) {
    case "too_large":
      return `文件超过上限 ${limitMB(policy)} MB`;
    case "unsupported":
      return "该文件类型不在允许列表";
    case "conflict":
      return "同名文件已存在且内容不同";
    case "network":
      return "文件上传失败，检查连接后重试";
    case "auth":
      return "登录已过期";
    default:
      return result.status ? `文件上传失败（HTTP ${result.status}）` : "文件上传失败";
  }
}
