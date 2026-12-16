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
  return `<svg ${ICON_ATTRS}><text x="1.5" y="12" font-family="ui-monospace,monospace" font-size="9" fill="currentColor" stroke="none">${text}</text></svg>`;
}

/** Toolbar order is the array order. */
export const ACTIONS: Action[] = [
  { id: "h1", label: "一级标题", title: "一级标题 ⌘1 — # 文字", icon: headingIcon("H1") },
  { id: "h2", label: "二级标题", title: "二级标题 ⌘2 — ## 文字", icon: headingIcon("H2") },
  { id: "h3", label: "三级标题", title: "三级标题 ⌘3 — ### 文字", icon: headingIcon("H3") },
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

/** True when a complete `marker` sits immediately before `pos`. */
function markerEndsAt(doc: string, pos: number, marker: string): boolean {
  const start = pos - marker.length;
  if (start < 0 || doc.slice(start, pos) !== marker) return false;
  // A lone `*` inside `**` is not an italic marker: the glyph just outside must differ.
  return doc[start - 1] !== marker[0];
}

/** True when a complete `marker` sits immediately after `pos`. */
function markerStartsAt(doc: string, pos: number, marker: string): boolean {
  const end = pos + marker.length;
  if (end > doc.length || doc.slice(pos, end) !== marker) return false;
  return doc[end] !== marker[0];
}

function inline(doc: string, from: number, to: number, marker: string): Edit {
  const len = marker.length;
  const bothSides = markerEndsAt(doc, from, marker) && markerStartsAt(doc, to, marker);

  // Caret between an empty pair: the second click takes the pair away again.
  if (from === to && bothSides) {
    return { from: from - len, to: to + len, insert: "", selFrom: from - len, selTo: from - len };
  }
  if (from === to) {
    return { from, to, insert: marker + marker, selFrom: from + len, selTo: from + len };
  }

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

  // Selection that already includes the pair: strip the inner pair.
  if (inner.length >= 2 * len && inner.startsWith(marker) && inner.endsWith(marker)) {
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

/**
 * Turn one toolbar action into the single change that implements it. Line
 * prefixes and block insertions belong to the later tasks and fall through to
 * the unchanged default for now.
 */
export function applyAction(doc: string, from: number, to: number, id: ActionId): Edit {
  if (Object.prototype.hasOwnProperty.call(MARKERS, id)) {
    return inline(doc, from, to, MARKERS[id as keyof typeof MARKERS]);
  }
  if (id === "link") return link(doc, from, to);
  if (id === "image") return image(from, to);
  return { from, to, insert: doc.slice(from, to), selFrom: from, selTo: to };
}
