/** Pure insertion rules for the markdown syntax toolbar. */

export type ActionId =
  | "h1"
  | "h2"
  | "h3"
  | "bold"
  | "italic"
  | "strike"
  | "quote"
  | "ul"
  | "ol"
  | "task"
  | "code"
  | "codeblock"
  | "link"
  | "image"
  | "table"
  | "hr";

export type Edit = { from: number; to: number; insert: string; selFrom: number; selTo: number };

export type Action = { id: ActionId; label: string; title: string; icon: string };

/** The four inline pairs. `code` is a single backtick, the rest are doubled. */
export const MARKERS: Record<"bold" | "italic" | "strike" | "code", string> = {
  bold: "**",
  italic: "*",
  strike: "~~",
  code: "`",
};

const ICON_ATTRS =
  'viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"';

/** Headings draw their label as monospace text; everything else is stroked paths. */
function headingIcon(text: string): string {
  return `<svg ${ICON_ATTRS}><text font-family="ui-monospace,monospace" font-size="9"><tspan x="1.5" y="12" fill="currentColor" stroke="none">${text}</tspan></text></svg>`;
}

/** Toolbar order is the array order. */
export const ACTIONS: Action[] = [
  { id: "h1", label: "一级标题", title: "一级标题 — # 文字", icon: headingIcon("H1") },
  { id: "h2", label: "二级标题", title: "二级标题 — ## 文字", icon: headingIcon("H2") },
  { id: "h3", label: "三级标题", title: "三级标题 — ### 文字", icon: headingIcon("H3") },
  {
    id: "bold",
    label: "粗体",
    title: "粗体 ⌘B — **文字**",
    icon: `<svg ${ICON_ATTRS}><path d="M4 3h4.2a2.4 2.4 0 0 1 0 4.8H4zM4 7.8h4.9a2.6 2.6 0 0 1 0 5.2H4z"/></svg>`,
  },
  {
    id: "italic",
    label: "斜体",
    title: "斜体 ⌘I — *文字*",
    icon: `<svg ${ICON_ATTRS}><path d="M6.5 3h5M4.5 13h5M9.2 3l-2.4 10"/></svg>`,
  },
  {
    id: "strike",
    label: "删除线",
    title: "删除线 — ~~文字~~",
    icon: `<svg ${ICON_ATTRS}><path d="M3 8h10"/><path d="M11 5.4A3 3 0 0 0 8 3.6c-1.7 0-3 .8-3 2s1.2 1.9 3 2.4 3 1.3 3 2.4-1.3 2-3 2a3 3 0 0 1-3-1.8"/></svg>`,
  },
  {
    id: "quote",
    label: "引用",
    title: "引用 — > 文字",
    icon: `<svg ${ICON_ATTRS}><path d="M3 4v8"/><path d="M6.5 5.5h6M6.5 8h6M6.5 10.5h4"/></svg>`,
  },
  {
    id: "ul",
    label: "无序列表",
    title: "无序列表 — - 文字",
    icon: `<svg ${ICON_ATTRS}><path d="M6 4h7M6 8h7M6 12h7"/><circle cx="3.2" cy="4" r="1"/><circle cx="3.2" cy="8" r="1"/><circle cx="3.2" cy="12" r="1"/></svg>`,
  },
  {
    id: "ol",
    label: "有序列表",
    title: "有序列表 — 1. 文字",
    icon: `<svg ${ICON_ATTRS}><path d="M6.5 4h7M6.5 8h7M6.5 12h7"/><path d="M2.2 3.2h1.2v2.6M2 5.8h2.2"/><path d="M2 8.6h2.2L2 11.4h2.2"/></svg>`,
  },
  {
    id: "task",
    label: "任务列表",
    title: "任务列表 — - [ ] 文字",
    icon: `<svg ${ICON_ATTRS}><path d="M2.4 4.4l1.4 1.4 2.4-2.6"/><path d="M8.6 4.6H14"/><rect x="2" y="8.4" width="3.4" height="3.4" rx="0.6"/><path d="M8.6 10H14"/></svg>`,
  },
  {
    id: "code",
    label: "行内代码",
    title: "行内代码 — `文字`",
    icon: `<svg ${ICON_ATTRS}><path d="M6 4L2.5 8 6 12M10 4l3.5 4-3.5 4"/></svg>`,
  },
  {
    id: "codeblock",
    label: "代码块",
    title: "代码块 — ``` 围栏",
    icon: `<svg ${ICON_ATTRS}><rect x="2" y="3" width="12" height="10" rx="1.2"/><path d="M6 7L4.6 8.5 6 10M10 7l1.4 1.5L10 10"/></svg>`,
  },
  {
    id: "link",
    label: "链接",
    title: "链接 ⌘K — [文字](url)",
    icon: `<svg ${ICON_ATTRS}><path d="M6.7 9.3a2.6 2.6 0 0 0 3.7.3l1.7-1.7a2.6 2.6 0 0 0-3.7-3.7L7.5 5.2"/><path d="M9.3 6.7a2.6 2.6 0 0 0-3.7-.3L3.9 8.1a2.6 2.6 0 0 0 3.7 3.7l.9-.9"/></svg>`,
  },
  {
    id: "image",
    label: "图片",
    title: "图片 — ![](url)",
    icon: `<svg ${ICON_ATTRS}><rect x="2" y="3" width="12" height="10" rx="1.2"/><circle cx="5.6" cy="6.2" r="1.1"/><path d="M3 11.6l3.4-3.2 2.4 2.2 1.8-1.6L14 11.6"/></svg>`,
  },
  {
    id: "table",
    label: "表格",
    title: "表格 — | 列 | 列 |",
    icon: `<svg ${ICON_ATTRS}><rect x="2" y="3" width="12" height="10" rx="1"/><path d="M2 6.4h12M2 9.6h12M6.2 3v10M10 3v10"/></svg>`,
  },
  {
    id: "hr",
    label: "分隔线",
    title: "分隔线 — ---",
    icon: `<svg ${ICON_ATTRS}><path d="M2 8h12"/><path d="M4 4.5h8M4 11.5h8"/></svg>`,
  },
];

/** Length of the maximal run of `doc[index]`'s character that contains `index`. */
function runLength(doc: string, index: number): number {
  const ch = doc[index];
  let left = index;
  while (left > 0 && doc[left - 1] === ch) left -= 1;
  let right = index + 1;
  while (right < doc.length && doc[right] === ch) right += 1;
  return right - left;
}

/**
 * True when a complete `marker` sits immediately before `pos` as a run of its
 * own. A marker inside a longer same-character run is ambiguous — the first
 * `*` of `**` is not italic — so only an exactly marker-length run counts.
 */
function markerEndsAt(doc: string, pos: number, marker: string): boolean {
  const start = pos - marker.length;
  if (start < 0 || doc.slice(start, pos) !== marker) return false;
  return runLength(doc, start) === marker.length;
}

/** True when a complete `marker` sits immediately after `pos` as a run of its own. */
function markerStartsAt(doc: string, pos: number, marker: string): boolean {
  const end = pos + marker.length;
  if (end > doc.length || doc.slice(pos, end) !== marker) return false;
  return runLength(doc, pos) === marker.length;
}

/**
 * A run can only belong to another marker if it can actually open emphasis
 * there. `**` at the end of the document, or right after a letter, is not a
 * bold opener — it is just two adjacent `*`, so an empty italic pair can be
 * taken apart again.
 */
function opensEmphasis(doc: string, runStart: number, runLength: number): boolean {
  const after = doc[runStart + runLength];
  if (after === undefined || /\s/.test(after)) return false;
  if (runStart === 0) return true;
  return /[\s、，。；：！？（）【】《》「」『』"'“”‘’(\[{>]/.test(doc[runStart - 1]);
}

/**
 * True when the caret sits at the centre of an empty pair, so a second click
 * can take the pair away again. The run must be exactly two markers long and
 * centred on the caret. A longer same-character run is another marker (two
 * `*` are the bold marker), so it is vetoed — but only when that run really
 * reads as an opener: `**x**` keeps its bold actor, while the `**` we just
 * inserted in an empty line stays a splittable pair.
 */
function emptyPairAt(doc: string, pos: number, marker: string): boolean {
  const len = marker.length;
  if (doc.slice(pos - len, pos) !== marker || doc.slice(pos, pos + len) !== marker) return false;
  if (runLength(doc, pos - 1) !== 2 * len) return false;
  const runStart = pos - len;
  return !Object.values(MARKERS).some(
    (m) => m[0] === marker[0] && m.length === 2 * len && opensEmphasis(doc, runStart, 2 * len),
  );
}

function inline(doc: string, from: number, to: number, marker: string): Edit {
  const len = marker.length;

  // Caret between an empty pair: the second click takes the pair away again.
  if (from === to) {
    if (emptyPairAt(doc, from, marker)) {
      return { from: from - len, to: to + len, insert: "", selFrom: from - len, selTo: from - len };
    }
    return { from, to, insert: marker + marker, selFrom: from + len, selTo: from + len };
  }

  const bothSides = markerEndsAt(doc, from, marker) && markerStartsAt(doc, to, marker);
  const inner = doc.slice(from, to);

  // Selection inside a wrapped run: drop the outer pair, keep the text selected.
  if (bothSides) {
    return {
      from: from - len,
      to: to + len,
      insert: inner,
      selFrom: from - len,
      selTo: from - len + inner.length,
    };
  }

  // Selection that already includes the pair: strip the inner pair. The gate
  // uses the same run-length helpers, so a selection covering a longer run
  // (e.g. bold while italic is asked for) is wrapped instead of restyled.
  if (inner.length >= 2 * len && markerStartsAt(doc, from, marker) && markerEndsAt(doc, to, marker)) {
    const stripped = inner.slice(len, inner.length - len);
    return { from, to, insert: stripped, selFrom: from, selTo: from + stripped.length };
  }

  return { from, to, insert: marker + inner + marker, selFrom: from + len, selTo: to + len };
}

function link(doc: string, from: number, to: number): Edit {
  const text = doc.slice(from, to);
  if (text.length > 0) {
    return {
      from,
      to,
      insert: `[${text}](url)`,
      selFrom: from + 1 + text.length + 2,
      selTo: from + 1 + text.length + 2 + 3,
    };
  }
  return { from, to, insert: "[文字](url)", selFrom: from + 1, selTo: from + 3 };
}

function image(from: number, to: number): Edit {
  return { from, to, insert: "![](url)", selFrom: from + 4, selTo: from + 7 };
}

type LineParts = { indent: string; quote: string; heading: string; list: string; rest: string };

const HEADING_PREFIX = /^(#{1,6}) /;
/** Longest first so `- [ ] ` wins over `- ` and a task item is not a bullet. */
const LIST_PREFIXES = ["- [ ] ", "- [x] ", "- ", "* ", "+ ", "1. "];

const HEADING_LEVEL: Partial<Record<ActionId, number>> = { h1: 1, h2: 2, h3: 3 };
const LIST_TARGET: Partial<Record<ActionId, string>> = { ul: "- ", ol: "1. ", task: "- [ ] " };

function parseLine(line: string): LineParts {
  const indent = /^[ \t]*/.exec(line)![0];
  let rest = line.slice(indent.length);
  let quote = "";
  if (rest.startsWith("> ")) {
    quote = "> ";
    rest = rest.slice(quote.length);
  }
  let heading = "";
  const match = HEADING_PREFIX.exec(rest);
  if (match) {
    heading = match[0];
    rest = rest.slice(heading.length);
  }
  let list = "";
  for (const prefix of LIST_PREFIXES) {
    if (rest.startsWith(prefix)) {
      list = prefix;
      rest = rest.slice(list.length);
      break;
    }
  }
  return { indent, quote, heading, list, rest };
}

/**
 * Rewrite one line for a line-prefix action: toggle the clicked group off when
 * the line already carries exactly that prefix, otherwise replace it. Heading
 * and list share the line's block prefix, so setting one clears the other;
 * quote stacks around both.
 */
function rewriteLine(line: string, id: ActionId): { text: string; prefixBefore: number; prefixAfter: number } {
  const parts = parseLine(line);
  let { quote, heading, list } = parts;
  let rest = parts.rest;
  const prefixBefore = quote.length + heading.length + list.length;

  const level = HEADING_LEVEL[id];
  const listTarget = LIST_TARGET[id];

  if (level !== undefined) {
    const target = "#".repeat(level) + " ";
    if (heading === target) {
      heading = "";
    } else {
      heading = target;
      list = "";
      // `- ## a` parses the heading into `rest` (after the list marker); drop it
      // so setting a heading does not stack a second prefix.
      rest = rest.replace(/^#{1,6} /, "");
    }
  } else if (id === "quote") {
    quote = quote === "> " ? "" : "> ";
  } else if (listTarget !== undefined) {
    if (list === listTarget) {
      list = "";
    } else {
      list = listTarget;
      heading = "";
    }
  }

  const prefixAfter = quote.length + heading.length + list.length;
  return { text: parts.indent + quote + heading + list + rest, prefixBefore, prefixAfter };
}

function lineStartAt(doc: string, pos: number): number {
  return pos === 0 ? 0 : doc.lastIndexOf("\n", pos - 1) + 1;
}

function lineEndAt(doc: string, start: number): number {
  const newline = doc.indexOf("\n", start);
  return newline === -1 ? doc.length : newline;
}

/** Text after the insertion point on that line has to move below the block. */
function padTail(doc: string, to: number): string {
  return doc.slice(to, lineEndAt(doc, to)).trim() !== "" ? "\n" : "";
}

/** Prefix the lines a selection touches, keeping indentation and block nesting. */
function linePrefixEdit(doc: string, from: number, to: number, id: ActionId): Edit {
  const start = lineStartAt(doc, from);
  const lastPos = to === from ? from : to - 1;
  const lastStart = lineStartAt(doc, lastPos);
  const end = lineEndAt(doc, lastStart);

  if (start === lastStart) {
    const line = doc.slice(start, end);
    const parts = parseLine(line);
    const rewritten = rewriteLine(line, id);
    if (from !== to) {
      return { from: start, to: end, insert: rewritten.text, selFrom: start, selTo: start + rewritten.text.length };
    }
    // The caret keeps its column in the text by shifting with the prefix.
    const offset = from - start - parts.indent.length - rewritten.prefixBefore;
    const caret = Math.min(
      Math.max(start + parts.indent.length + rewritten.prefixAfter + offset, start),
      start + rewritten.text.length,
    );
    return { from: start, to: end, insert: rewritten.text, selFrom: caret, selTo: caret };
  }

  const lines = doc.slice(start, end).split("\n");
  const insert = lines.map((line) => rewriteLine(line, id).text).join("\n");
  return { from: start, to: end, insert, selFrom: start, selTo: start + insert.length };
}

/**
 * A block has to start on its own line, so an insertion point in the middle of
 * a line needs one newline in front of it. At the start of a line (or of the
 * document) the block already sits in its own paragraph.
 */
function padBlock(doc: string, pos: number): string {
  return pos > 0 && doc[pos - 1] !== "\n" ? "\n" : "";
}

/** Fence the selection, or leave an empty middle line for the caret to type in. */
function codeBlock(doc: string, from: number, to: number): Edit {
  const pad = padBlock(doc, from);
  const tail = padTail(doc, to);
  const inner = doc.slice(from, to);
  const start = from + pad.length + 4;
  if (inner.length === 0) {
    return { from, to, insert: pad + "```\n\n```" + tail, selFrom: start, selTo: start };
  }
  return { from, to, insert: pad + "```\n" + inner + "\n```" + tail, selFrom: start, selTo: start + inner.length };
}

const TABLE = "| 列 1 | 列 2 |\n| --- | --- |\n|  |  |";

/** Table gets its three rows with the first header cell selected so it can be typed over. */
function table(doc: string, from: number, to: number): Edit {
  const pad = padBlock(doc, from);
  const start = from + pad.length;
  return { from, to, insert: pad + TABLE + padTail(doc, to), selFrom: start + 2, selTo: start + 5 };
}

/** A rule is one line; the caret lands at its end. */
function rule(doc: string, from: number, to: number): Edit {
  const pad = padBlock(doc, from);
  const insert = pad + "---" + padTail(doc, to);
  const end = from + pad.length + 3;
  return { from, to, insert, selFrom: end, selTo: end };
}

/** Turn one toolbar action into the single change that implements it. */
export function applyAction(doc: string, from: number, to: number, id: ActionId): Edit {
  if (Object.prototype.hasOwnProperty.call(MARKERS, id)) {
    return inline(doc, from, to, MARKERS[id as keyof typeof MARKERS]);
  }
  if (id === "link") return link(doc, from, to);
  if (id === "image") return image(from, to);
  if (
    id === "h1" || id === "h2" || id === "h3" || id === "quote" ||
    id === "ul" || id === "ol" || id === "task"
  ) {
    return linePrefixEdit(doc, from, to, id);
  }
  if (id === "codeblock") return codeBlock(doc, from, to);
  if (id === "table") return table(doc, from, to);
  if (id === "hr") return rule(doc, from, to);
  return { from, to, insert: doc.slice(from, to), selFrom: from, selTo: to };
}
