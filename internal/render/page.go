package render

import (
	"bytes"
	_ "embed"
	"html"
)

//go:embed placeholder.css
var placeholderCSS []byte

// CSS returns the embedded note stylesheet (placeholder.css): the "纸"
// typography from the frontend design doc, dark-scheme variables included.
//
// Callers pass it straight to Page so the artifact is self-contained. T12
// replaces the embedded file with web/src/note.css; no Go change is needed.
func CSS() []byte { return placeholderCSS }

// csp is the whole security posture of a rendered note. Scripts are never
// allowed: the artifact has none, and 'none' keeps any injected markup inert.
// style-src must allow inline because the stylesheet is inline. base-uri and
// form-action do not fall back to default-src, so they are listed explicitly.
// frame-ancestors is deliberately absent: it is ignored in a meta tag and
// belongs in a response header, which the server sets (Task 9).
const csp = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; base-uri 'none'; object-src 'none'; form-action 'none'"

// Page assembles the final artifact: doctype, head (charset, viewport, CSP,
// escaped title), the caller's css, the package's chroma classes, then body.
//
// The output is deterministic: identical arguments produce byte-identical
// bytes, so a re-render of unchanged input can be compared or skipped.
func Page(body string, css []byte, title string) []byte {
	var b bytes.Buffer
	b.Grow(len(body) + len(css) + len(chromaLightCSS) + len(chromaDarkCSS) + 4096)
	writeHead(&b, title, "")
	writeStyle(&b, css)
	b.WriteString("</head>\n<body>\n<main>\n")
	b.WriteString(body)
	b.WriteString("\n</main>\n</body>\n</html>\n")
	return b.Bytes()
}

// Placeholder is a valid, self-contained page shown while the artifact is
// still being rendered. It refreshes itself every three seconds, so a reader
// who lands there early gets the finished note without doing anything.
func Placeholder(title string) []byte {
	var b bytes.Buffer
	b.Grow(len(placeholderCSS) + len(chromaLightCSS) + len(chromaDarkCSS) + 2048)
	writeHead(&b, title, "<meta http-equiv=\"refresh\" content=\"3\">\n")
	writeStyle(&b, placeholderCSS)
	b.WriteString("</head>\n<body>\n<main>\n<h1>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</h1>\n<p class=\"pending\">正文生成中，稍候本页会自动刷新。</p>\n</main>\n</body>\n</html>\n")
	return b.Bytes()
}

// Failed is the page served when a note has no artifact and the last render
// failed. The placeholder's auto-refresh would promise a page that is never
// coming; this one states the failure once and leaves reloading to the reader.
// It carries no script and no error details beyond the escaped message.
func Failed(title, detail string) []byte {
	var b bytes.Buffer
	b.Grow(len(placeholderCSS) + len(detail) + 2048)
	writeHead(&b, title, "")
	writeStyle(&b, placeholderCSS)
	b.WriteString("</head>\n<body>\n<main>\n<h1>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</h1>\n<p class=\"pending\">这一页还没能生成：渲染失败了。</p>\n")
	if detail != "" {
		b.WriteString("<pre class=\"render-error\">")
		b.WriteString(html.EscapeString(detail))
		b.WriteString("</pre>\n")
	}
	b.WriteString("<p class=\"pending\">修好之后在编辑器里点「重试」，或保存一次笔记。</p>\n</main>\n</body>\n</html>\n")
	return b.Bytes()
}

// writeHead writes the doctype through the title element; the inline
// stylesheet is written by writeStyle. extraHead is inserted last, so
// Placeholder can add its refresh meta.
func writeHead(b *bytes.Buffer, title, extraHead string) {
	b.WriteString("<!doctype html>\n<html lang=\"zh-CN\">\n<head>\n")
	b.WriteString("<meta charset=\"utf-8\">\n")
	b.WriteString("<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	b.WriteString("<meta http-equiv=\"Content-Security-Policy\" content=\"" + csp + "\">\n")
	b.WriteString(extraHead)
	b.WriteString("<title>" + html.EscapeString(title) + "</title>\n")
}

// writeStyle writes the inline stylesheet and the closing style tag. The note
// css comes first so chroma's class rules can layer their token colours on top
// of it; the note's own pre.chroma rule supplies the panel background.
func writeStyle(b *bytes.Buffer, css []byte) {
	b.WriteString("<style>\n")
	b.Write(css)
	if n := len(css); n > 0 && css[n-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString(chromaLightCSS)
	b.WriteString("@media (prefers-color-scheme: dark) {\n")
	b.WriteString(chromaDarkCSS)
	b.WriteString("}\n")
	b.WriteString("</style>\n")
}
