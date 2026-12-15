/** Helpers for pasting and dropping screenshots into the note editor. */

export const MAX_IMAGE_BYTES: number = 10 * 1024 * 1024;

export const IMAGE_TYPES: ReadonlySet<string> = new Set([
  "image/png",
  "image/jpeg",
  "image/webp",
  "image/gif",
]);

export type Anchor = { from: number; to: number; caret: number };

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

/** One markdown image per line, in order; an empty list yields an empty string. */
export function imageInsertText(markdowns: readonly string[]): string {
  return markdowns.join("\n");
}

/**
 * Re-map a pending insertion anchor through an editor change set without
 * mutating the caller's object: the range grows with insertions at its edges
 * and the caret stays before an insertion at its own position.
 */
export function mapAnchor(
  anchor: Anchor,
  changes: { mapPos(pos: number, assoc?: number): number },
): Anchor {
  return {
    from: changes.mapPos(anchor.from, -1),
    to: changes.mapPos(anchor.to, 1),
    caret: changes.mapPos(anchor.caret, -1),
  };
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
