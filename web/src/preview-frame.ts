// 预览 iframe 里的脚本。父页面（编辑器）把服务端渲染好的 HTML 交过来，
// 这里只做三件事：放进自己的文档、把相对图片地址与资产链接补成资产地址、
// 按需渲染 mermaid。父文档永远不碰 innerHTML —— 渲染结果只活在这个框里。

import { resolveImageSrc, resolveAssetHref } from "./preview-links.ts";

type RenderMessage = {
  type: "render";
  html: string;
  mermaid?: unknown;
  noteId?: unknown;
};

const article = document.getElementById("doc");
const assetsBase = document.documentElement.dataset.assetsBase ?? "";
const assetVersion = document.documentElement.dataset.assetVersion ?? "";

if (article) {
  let token = 0;
  let mermaidLoading: Promise<unknown> | null = null;

  const loadMermaid = (): Promise<unknown> => {
    if (mermaidLoading) return mermaidLoading;
    mermaidLoading = new Promise((resolve, reject) => {
      const script = document.createElement("script");
      script.src = "/static/mermaid.min.js" + (assetVersion ? "?v=" + encodeURIComponent(assetVersion) : "");
      script.onload = () => resolve((window as unknown as { mermaid?: unknown }).mermaid);
      script.onerror = () => reject(new Error("mermaid failed to load"));
      document.head.append(script);
    });
    return mermaidLoading;
  };

  const showSource = (node: Element, source: string, message: string) => {
    const note = document.createElement("p");
    note.className = "mermaid-error";
    note.textContent = message;
    const pre = document.createElement("pre");
    pre.className = "mermaid-src";
    pre.textContent = source;
    node.replaceChildren(note, pre);
  };

  const renderMermaid = async (sources: string[], myToken: number) => {
    const nodes = Array.from(article.querySelectorAll(".mermaid"));
    if (nodes.length === 0) return;

    let mermaid: any;
    try {
      mermaid = await loadMermaid();
    } catch {
      for (const node of nodes) showSource(node, "", "图表渲染失败，mermaid 没有加载");
      return;
    }
    if (!mermaid || typeof mermaid.render !== "function") {
      for (const node of nodes) showSource(node, "", "图表渲染失败，mermaid 不可用");
      return;
    }

    mermaid.initialize({
      startOnLoad: false,
      securityLevel: "strict",
      theme: window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "neutral",
    });

    for (const node of nodes) {
      if (myToken !== token) return;
      const index = Number(node.getAttribute("data-i") ?? "-1");
      const source = index >= 0 && index < sources.length ? sources[index] : "";
      if (source.trim() === "") {
        showSource(node, "", "图表渲染失败，源码为空");
        continue;
      }
      try {
        const rendered = await mermaid.render(`mermaid-${myToken}-${index}`, source);
        node.innerHTML = rendered.svg;
      } catch {
        showSource(node, source, "图表渲染失败，下面保留源码");
      }
    }
  };

  // 正文里的相对图片地址有两种写法：上传接口返回、/n/{id}/ 成品页使用的
  // "assets/x.png"，以及旧笔记或手写的不带前缀的 "x.png"。assetsBase 已经指向
  // /n/{id}/assets/，若对 "assets/x.png" 再补一次前缀就会变成
  // /n/{id}/assets/assets/x.png（404）。所以带前缀的按 note 根目录解析。
  // 上传附件的相对 "assets/..." 链接同样补齐前缀；点击这类链接时新标签打开。
  const rewriteAssets = () => {
    for (const img of Array.from(article.querySelectorAll("img"))) {
      const src = img.getAttribute("src") ?? "";
      if (src === "") continue;
      const next = resolveImageSrc(src, assetsBase);
      if (next !== src) img.setAttribute("src", next);
    }
    for (const a of Array.from(article.querySelectorAll("a"))) {
      const href = a.getAttribute("href") ?? "";
      const next = resolveAssetHref(href, assetsBase);
      if (next !== href) a.setAttribute("href", next);
    }
  };

  const render = async (data: RenderMessage) => {
    const myToken = ++token;
    article.innerHTML = data.html;
    rewriteAssets();
    const sources = Array.isArray(data.mermaid) ? data.mermaid.map((item) => String(item)) : [];
    await renderMermaid(sources, myToken);
  };

  const unavailable = (reason?: string) => {
    token += 1;
    const note = document.createElement("p");
    note.className = "preview-unavailable";
    note.textContent = reason || "预览暂不可用";
    article.replaceChildren(note);
  };

  // 成品里的链接在框里点会顶掉预览，改成新标签页打开；上传的附件链接
  // 改写后指向 assetsBase 下，同样新标签打开。
  article.addEventListener("click", (event) => {
    const target = event.target as Element | null;
    const anchor = target?.closest("a");
    if (!anchor) return;
    const href = anchor.getAttribute("href") ?? "";
    if (href === "" || href.startsWith("#")) return;
    event.preventDefault();
    if (/^https?:/i.test(href) || (assetsBase !== "" && href.startsWith(assetsBase))) {
      window.open(href, "_blank", "noopener,noreferrer");
    }
  });

  window.addEventListener("message", (event) => {
    if (event.origin !== location.origin || event.source !== window.parent) return;
    const data = event.data as { type?: unknown; html?: unknown; reason?: unknown } | null;
    if (!data || typeof data !== "object") return;
    if (data.type === "unavailable") {
      unavailable(typeof data.reason === "string" ? data.reason : undefined);
      return;
    }
    if (data.type === "render" && typeof data.html === "string") {
      void render({ type: "render", html: data.html, mermaid: (data as { mermaid?: unknown }).mermaid });
    }
  });

  window.parent.postMessage({ type: "ready" }, location.origin);
}
