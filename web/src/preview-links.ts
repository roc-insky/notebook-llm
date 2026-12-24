/** Preview-side asset URL resolution shared by the iframe script and tests. */

const ABSOLUTE_SRC = /^(?:[a-z][a-z0-9+.-]*:|\/)/i;

/**
 * Rewrite a rendered image src to its asset address. Absolute URLs, paths
 * starting at the site root and empty values are left untouched. "assets/x.png"
 * resolves against the note root; any other relative path against assetsBase.
 */
export function resolveImageSrc(src: string, assetsBase: string): string {
  if (src === "" || ABSOLUTE_SRC.test(src)) return src;
  const clean = src.replace(/^\.\//, "");
  const noteBase = assetsBase.replace(/assets\/$/, "");
  return clean.startsWith("assets/") ? noteBase + clean : assetsBase + clean;
}

/**
 * Rewrite anchors that point at a relative "assets/..." file (including
 * percent-encoded or angle-bracket-produced hrefs). Everything else — other
 * schemes, "#" fragments, root-relative and non-asset relative links — is
 * returned unchanged.
 */
export function resolveAssetHref(href: string, assetsBase: string): string {
  if (href === "" || href.startsWith("#") || ABSOLUTE_SRC.test(href)) return href;
  const clean = href.replace(/^\.\//, "");
  if (!clean.startsWith("assets/")) return href;
  return assetsBase.replace(/assets\/$/, "") + clean;
}
