/** Helpers for pasting and dropping screenshots into the note editor. */

export const MAX_IMAGE_BYTES: number = 10 * 1024 * 1024;

export const IMAGE_TYPES: ReadonlySet<string> = new Set([
  "image/png",
  "image/jpeg",
  "image/webp",
  "image/gif",
]);

export type Anchor = { pos: number };

export type UploadResult =
  | { ok: true; markdown: string }
  | {
      ok: false;
      reason: "auth" | "too_large" | "unsupported" | "conflict" | "server" | "network";
      status?: number;
    };

export type FetchLike = (
  url: string,
  init: RequestInit,
) => Promise<{ status: number; ok: boolean; json(): Promise<unknown> }>;

/** Keep only the four accepted image types, skip empty and oversized files, preserve order. */
export function pickImages<T extends { type: string; size: number }>(files: Iterable<T>): T[] {
  return Array.from(files).filter(
    (file) => IMAGE_TYPES.has(file.type) && file.size <= MAX_IMAGE_BYTES && file.size > 0,
  );
}

/** Shown whenever an event carried images but not all of them were acceptable. */
export const IMAGE_BATCH_REJECTED_TEXT = "有图片超过 10 MB 或格式不支持，整批没有插入";

/** True when the payload is at least trying to be an image, accepted or not. */
export function hasImageCandidate(files: Iterable<{ type: string }>): boolean {
  for (const file of files) if (file.type.startsWith("image/")) return true;
  return false;
}

export type ImageBatch<T> = {
  /** Images `pickImages` accepted, in payload order. */
  images: T[];
  /** The payload held at least one `image/*` file, accepted or not. */
  imageAttempt: boolean;
  /** How many files `pickImages` turned down. */
  rejected: number;
};

/**
 * Split one event's files into "what can be inserted" and "was this even an
 * image attempt". Takeover is decided by `imageAttempt`, not by
 * `images.length`: a lone oversized screenshot, a zero-byte file or a HEIC
 * paste must still explain itself instead of falling through silently.
 */
export function classifyImages<T extends { type: string; size: number }>(
  files: Iterable<T>,
): ImageBatch<T> {
  const all = Array.from(files);
  const images = pickImages(all);
  return {
    images,
    imageAttempt: hasImageCandidate(all),
    rejected: all.length - images.length,
  };
}

/** One markdown image per line, in order; an empty list yields an empty string. */
export function imageInsertText(markdowns: readonly string[]): string {
  return markdowns.join("\n");
}

/**
 * Re-map a pending insertion point through an editor change set without
 * mutating the caller's anchor. A single point (not a range) plus `assoc: -1`
 * keeps the image before anything the user typed at that spot while the upload
 * was in flight, so the insertion can never swallow their text.
 */
export function mapAnchor(
  anchor: Anchor,
  changes: { mapPos(pos: number, assoc?: number): number },
): Anchor {
  return { pos: changes.mapPos(anchor.pos, -1) };
}

/** Upload one image as a note asset and return the markdown the API hands back. */
export async function uploadImage(
  fetchImpl: FetchLike,
  noteId: string,
  file: File,
): Promise<UploadResult> {
  const form = new FormData();
  form.append("file", file);
  try {
    const res = await fetchImpl(`/api/notes/${encodeURIComponent(noteId)}/assets`, {
      method: "POST",
      credentials: "same-origin",
      headers: { "X-Requested-With": "fetch" },
      body: form,
    });
    if (res.status === 401) return { ok: false, reason: "auth", status: res.status };
    if (res.status === 413) return { ok: false, reason: "too_large", status: res.status };
    if (res.status === 415) return { ok: false, reason: "unsupported", status: res.status };
    if (res.status === 409) return { ok: false, reason: "conflict", status: res.status };
    if (!res.ok) return { ok: false, reason: "server", status: res.status };
    const body: unknown = await res.json();
    const markdown =
      typeof body === "object" && body !== null && "markdown" in body
        ? (body as { markdown: unknown }).markdown
        : undefined;
    if (typeof markdown !== "string") {
      return { ok: false, reason: "server", status: res.status };
    }
    return { ok: true, markdown };
  } catch {
    return { ok: false, reason: "network" };
  }
}
