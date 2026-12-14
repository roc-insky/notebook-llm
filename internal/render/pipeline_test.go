package render_test

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"notebook/internal/render"
)

// fence is a markdown code fence: three backticks.
const fence = "```"

// --- brief's two mandatory tests -------------------------------------------------

func TestRawHTMLDroppedAndFootnoteWorks(t *testing.T) {
	h, _, _ := render.Markdown([]byte("<script>alert(1)</script>\n\n脚注[^1]\n\n[^1]: 内容\n"))
	if strings.Contains(h, "<script") {
		t.Fatal("raw html must not survive")
	}
	if !strings.Contains(h, "footnote") {
		t.Fatal("footnote extension missing")
	}
}

func TestMermaidExtractedNotHighlighted(t *testing.T) {
	_, mm, _ := render.Markdown([]byte(fence + "mermaid\ngraph LR; A-->B\n" + fence + "\n"))
	if len(mm) != 1 || !strings.Contains(mm[0], "graph LR") {
		t.Fatalf("%v", mm)
	}
}

// --- markdown features -----------------------------------------------------------

func TestGFMTableTaskListAndStrikethrough(t *testing.T) {
	src := "| a | b |\n|---|---|\n| 1 | 2 |\n\n- [x] done\n- [ ] todo\n\n~~gone~~\n"
	h, _, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<table>", "<th>a</th>", "<td>1</td>", "type=\"checkbox\"", "checked", "<del>gone</del>"} {
		if !strings.Contains(h, want) {
			t.Fatalf("missing %q in:\n%s", want, h)
		}
	}
}

func TestFootnoteBacklink(t *testing.T) {
	h, _, err := render.Markdown([]byte("脚注[^1]\n\n[^1]: 内容\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`class="footnote-ref"`, `class="footnote-backref"`, `class="footnotes"`, "内容"} {
		if !strings.Contains(h, want) {
			t.Fatalf("missing %q in:\n%s", want, h)
		}
	}
}

func TestScriptAndIframeDropped(t *testing.T) {
	src := "# t\n\n<script>alert(1)</script>\n\n<iframe src=\"https://evil.example/\"></iframe>\n\ninline <img src=x onerror=alert(1)> html\n"
	h, _, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"<script", "</script", "<iframe", "onerror", "evil.example"} {
		if strings.Contains(h, forbidden) {
			t.Fatalf("%q must not survive:\n%s", forbidden, h)
		}
	}
	if !strings.Contains(h, "<h1") {
		t.Fatalf("normal markdown must still render:\n%s", h)
	}
}

func TestMermaidPlaceholderAndIndexes(t *testing.T) {
	// The second fence lives inside a list item, so the whole block (fence
	// lines included) is indented one level: the content sits at the item's
	// two-space content indentation.
	src := fence + "mermaid\ngraph LR; A-->B\n" + fence + "\n\n中间一段文字\n\n- 列表里的图\n\n  " + fence + "Mermaid\n  sequenceDiagram\n  A->>B: hi\n  " + fence + "\n"
	h, mm, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(mm) != 2 {
		t.Fatalf("want 2 mermaid sources, got %d: %v", len(mm), mm)
	}
	if mm[0] != "graph LR; A-->B" {
		t.Fatalf("source 0 = %q", mm[0])
	}
	if !strings.Contains(mm[1], "sequenceDiagram") || !strings.Contains(mm[1], "A->>B: hi") {
		t.Fatalf("source 1 = %q", mm[1])
	}
	if strings.Contains(h, "<pre") || strings.Contains(h, "language-mermaid") {
		t.Fatalf("mermaid must not be a code block:\n%s", h)
	}
	i0 := strings.Index(h, `class="mermaid" data-i="0"`)
	i1 := strings.Index(h, `class="mermaid" data-i="1"`)
	if i0 < 0 || i1 < 0 {
		t.Fatalf("placeholder markup missing (0 at %d, 1 at %d):\n%s", i0, i1, h)
	}
	if i0 > i1 {
		t.Fatalf("placeholders out of order")
	}
}

func TestCodeFenceHighlightedWithClasses(t *testing.T) {
	h, mm, err := render.Markdown([]byte(fence + "go\npackage main\n" + fence + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(mm) != 0 {
		t.Fatalf("no mermaid expected: %v", mm)
	}
	if !strings.Contains(h, `class="chroma"`) {
		t.Fatalf("code block not highlighted with classes:\n%s", h)
	}
	if !strings.Contains(h, "<span class=") {
		t.Fatalf("no token spans:\n%s", h)
	}
}

func TestExternalLinksRelAndImagesLazy(t *testing.T) {
	src := "[ext](https://example.com/x) [local](assets/a.png) [anchor](#s)\n\n![alt](assets/x.png \"title\")\n"
	h, _, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h, `<a href="https://example.com/x" rel="noopener noreferrer">`) {
		t.Fatalf("external link not marked:\n%s", h)
	}
	if strings.Contains(h, `<a href="assets/a.png" rel=`) || strings.Contains(h, `<a href="#s" rel=`) {
		t.Fatalf("relative links must not get rel:\n%s", h)
	}
	if strings.Contains(h, "target=") {
		t.Fatalf("no target attribute allowed:\n%s", h)
	}
	if !strings.Contains(h, `<img src="assets/x.png"`) || !strings.Contains(h, `loading="lazy"`) {
		t.Fatalf("image attributes wrong:\n%s", h)
	}
}

func TestMalformedInputDoesNotPanic(t *testing.T) {
	inputs := [][]byte{
		nil,
		[]byte(fence + "\nunterminated fence"),
		[]byte(strings.Repeat("[", 2000)),
		[]byte(strings.Repeat("> ", 500) + "deep"),
		[]byte(strings.Repeat("*", 3000)),
		{0x00, 0xff, ' ', 'n', 'o', 't', ' ', 'u', 't', 'f', '8'},
	}
	for i, in := range inputs {
		if _, _, err := render.Markdown(in); err != nil {
			t.Fatalf("input %d returned error: %v", i, err)
		}
	}
}

// TestConcurrentMarkdownIsolatesMermaid pins the per-parse collector: the
// goldmark instance is shared, so parallel renders (the preview endpoint) must
// not see each other's diagrams.
func TestConcurrentMarkdownIsolatesMermaid(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := strings.Repeat("x", i+1)
			_, mm, err := render.Markdown([]byte(fence + "mermaid\ngraph " + body + "\n" + fence + "\n"))
			if err != nil {
				t.Errorf("goroutine %d: %v", i, err)
				return
			}
			if len(mm) != 1 || !strings.Contains(mm[0], "graph "+body) {
				t.Errorf("goroutine %d saw %v", i, mm)
			}
		}(i)
	}
	wg.Wait()
}

// --- page shell ------------------------------------------------------------------

func TestPageHeadCSPAndStyle(t *testing.T) {
	p := string(render.Page("<p>正文</p>", []byte("body{color:red}"), "标题 & <x>"))
	for _, want := range []string{
		"<!doctype html>",
		`<html lang="zh-CN">`,
		`<meta charset="utf-8">`,
		`name="viewport"`,
		`http-equiv="Content-Security-Policy"`,
		`default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'`,
		"<style>",
		"body{color:red}",
		"<p>正文</p>",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("missing %q in page:\n%s", want, p)
		}
	}
	if strings.Contains(p, "<script") {
		t.Fatal("artifact must never contain a script tag")
	}
	if strings.Contains(p, "<x>") || !strings.Contains(p, "&lt;x&gt;") {
		t.Fatal("title must be escaped")
	}
}

func TestPageEmbedsChromaCSS(t *testing.T) {
	p := string(render.Page("", nil, "t"))
	if !strings.Contains(p, ".chroma") {
		t.Fatalf("chroma css missing from page:\n%s", p)
	}
	if !strings.Contains(p, "prefers-color-scheme: dark") {
		t.Fatalf("dark scheme css missing:\n%s", p)
	}
}

// TestPageStyleOrder pins the cascade: the note css comes first so chroma's
// token colours layer on top, and the pre.chroma override comes last so the
// note's own code background wins in both colour schemes.
func TestPageStyleOrder(t *testing.T) {
	css := []byte("body{color:red}")
	p := string(render.Page("", css, "t"))
	note := strings.Index(p, "body{color:red}")
	token := strings.Index(p, ".chroma .")
	override := strings.Index(p, "pre.chroma{background:transparent")
	if note < 0 || token < 0 || override < 0 {
		t.Fatalf("style parts missing (note %d, token %d, override %d)", note, token, override)
	}
	if !(note < token && token < override) {
		t.Fatalf("stylesheet order wrong (note %d, token %d, override %d)", note, token, override)
	}
}
func TestPageDeterministic(t *testing.T) {
	css := render.CSS()
	a := render.Page("<p>x</p>", css, "t")
	b := render.Page("<p>x</p>", css, "t")
	if !bytes.Equal(a, b) {
		t.Fatal("Page output is not byte-identical across calls")
	}
	if len(css) == 0 {
		t.Fatal("embedded note css is empty")
	}
	if !strings.Contains(string(css), "--paper") || !strings.Contains(string(css), "66ch") {
		t.Fatalf("embedded css does not carry the paper tokens:\n%s", css)
	}
}

func TestPlaceholder(t *testing.T) {
	p := string(render.Placeholder("标题"))
	for _, want := range []string{
		`http-equiv="refresh"`,
		`content="3"`,
		"标题",
		"正文生成中",
		"<style>",
		`http-equiv="Content-Security-Policy"`,
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("missing %q in placeholder:\n%s", want, p)
		}
	}
	if strings.Contains(p, "<script") {
		t.Fatal("placeholder must not contain a script tag")
	}
}
