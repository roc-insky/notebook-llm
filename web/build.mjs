// The only build step for the web UI. Run from web/: node build.mjs
//
// It produces web/dist, which is committed: a checkout can run "go build ./..."
// without Node, npm or the package registry. Nothing here runs at request time.
//
//   dist/app.css         application shell (list, editor chrome, login, trash)
//   dist/app.js          list/trash behaviour (create, delete, restore, search)
//   dist/editor.js       CodeMirror editor, autosave, conflict banner, preview
//   dist/preview-frame.js  the script inside the preview iframe
//   dist/note.css        artifact typography, shared by the preview iframe
//   dist/mermaid.min.js  copied from internal/render/vendor; one copy on disk

import { build } from "esbuild";
import { copyFile, mkdir, stat } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const webDir = path.dirname(fileURLToPath(import.meta.url));
const dist = path.join(webDir, "dist");
const src = path.join(webDir, "src");

await mkdir(dist, { recursive: true });

const js = await build({
  entryPoints: {
    app: path.join(src, "app.ts"),
    editor: path.join(src, "editor.ts"),
    "preview-frame": path.join(src, "preview-frame.ts"),
  },
  outdir: dist,
  bundle: true,
  format: "esm",
  target: ["es2020"],
  minify: true,
  sourcemap: false,
  legalComments: "none",
  charset: "utf8",
  logLevel: "warning",
  metafile: true,
});

const css = await build({
  entryPoints: {
    app: path.join(src, "app.css"),
    note: path.join(src, "note.css"),
  },
  outdir: dist,
  bundle: true,
  minify: true,
  legalComments: "none",
  logLevel: "warning",
  metafile: true,
});

// One mermaid copy: the artifact already embeds this exact file for /n/{id}/, so
// copying it keeps the preview frame from carrying a second 2.5 MB binary.
const mermaid = path.join(webDir, "..", "internal", "render", "vendor", "mermaid.min.js");
await copyFile(mermaid, path.join(dist, "mermaid.min.js"));

// note.css is inlined into the artifact page by a later task, so it has a hard
// 4 KB budget. The preview frame links the same file; going over means the
// artifact budget is already broken and the build should say so loudly.
const noteCSS = await stat(path.join(dist, "note.css"));
if (noteCSS.size > 4096) {
  console.error(`web: note.css is ${noteCSS.size} bytes, over the 4096-byte artifact budget`);
  process.exitCode = 1;
}

const written = [
  ...Object.keys(js.metafile.outputs),
  ...Object.keys(css.metafile.outputs),
  path.join(dist, "mermaid.min.js"),
];
for (const file of written.sort()) {
  const { size } = await stat(file);
  console.log(`${path.relative(webDir, file).padEnd(28)} ${(size / 1024).toFixed(1)} KiB`);
}
