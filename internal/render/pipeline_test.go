package render_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"html"
	"os"
	"os/exec"
	"regexp"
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
// token colours layer on top of it, and nothing in the page may neutralise the
// note's own code panel background.
func TestPageStyleOrder(t *testing.T) {
	css := []byte("body{color:red}")
	p := string(render.Page("", css, "t"))
	note := strings.Index(p, "body{color:red}")
	token := strings.Index(p, ".chroma .")
	if note < 0 || token < 0 {
		t.Fatalf("style parts missing (note %d, token %d)", note, token)
	}
	if note > token {
		t.Fatalf("note css must come first so token colours layer on top (note %d, token %d)", note, token)
	}
	if strings.Contains(p, "background:transparent") {
		t.Fatal("the stylesheet must not neutralise the code panel background")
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

// --- url policy ------------------------------------------------------------------

// attrPattern matches every href and src written into the artifact.
var attrPattern = regexp.MustCompile(`(?:href|src)="([^"]*)"`)

// assertNoLiveTarget fails when any href or src resolves to a dangerous scheme.
// Attribute values are entity-decoded first: the browser decodes them too, so
// "javascript&colon;" is a live javascript: URL even though the source looks
// harmless.
func assertNoLiveTarget(t *testing.T, out string) {
	t.Helper()
	for _, match := range attrPattern.FindAllStringSubmatch(out, -1) {
		value := strings.ToLower(strings.TrimSpace(html.UnescapeString(match[1])))
		for _, scheme := range []string{"javascript:", "vbscript:", "file:", "data:text/html"} {
			if strings.HasPrefix(value, scheme) {
				t.Errorf("live %s target %q in:\n%s", scheme, match[1], out)
			}
		}
	}
}

func TestDangerousTargetsNeutralised(t *testing.T) {
	sources := []string{
		"[x](javascript:alert(1))",
		"[x](JavaScript:alert(1))",
		"[x](javascript&colon;alert(1))",
		"[x](&#106;avascript:alert(1))",
		"[x](j&#x61;vascript:alert(1))",
		"[x](javascript&#58;alert(1))",
		"[x](java&#09;script:alert(1))",
		"[x](data:text/html,<script>alert(1)</script>)",
		"[x](DATA:text/html;base64,PHNjcmlwdD4=)",
		"[x](file:///etc/passwd)",
		"[x](vbscript:msgbox(1))",
		"<javascript:alert(1)>",
		"![x](javascript&colon;alert(1))",
		"![x](file:///etc/passwd)",
	}
	for _, src := range sources {
		h, _, err := render.Markdown([]byte(src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		assertNoLiveTarget(t, h)
		if strings.Contains(h, `href="javascript:`) || strings.Contains(h, `src="javascript:`) {
			t.Fatalf("%s kept a live javascript target:\n%s", src, h)
		}
	}

	h, _, _ := render.Markdown([]byte("[x](javascript&colon;alert(1))\n\n![y](javascript&colon;alert(1))\n"))
	if !strings.Contains(h, `href="#"`) {
		t.Fatalf("blocked link should carry an inert fragment, got:\n%s", h)
	}
	if !strings.Contains(h, `src="data:image/gif;base64,`) {
		t.Fatalf("blocked image should carry an inert data URL, got:\n%s", h)
	}
}

// A bare autolink derives its href from its own text, so it cannot be blanked
// in place; it is degraded to plain text instead.
func TestDangerousAutolinkBecomesText(t *testing.T) {
	h, _, err := render.Markdown([]byte("<javascript:alert(1)>\n"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h, "<a ") || strings.Contains(h, "href=") {
		t.Fatalf("dangerous autolink must not become an anchor:\n%s", h)
	}
	if !strings.Contains(h, "javascript:alert(1)") {
		t.Fatalf("autolink text should survive as plain text:\n%s", h)
	}
}

func TestSafeTargetsSurvive(t *testing.T) {
	src := "[a](https://example.com/page)\n\n[b](assets/pic.png)\n\n[c](#fn:1)\n\n[d](mailto:someone@example.com)\n\n![e](assets/x.png)\n\n![f](data:image/png;base64,iVBORw0KGgo=)\n"
	h, _, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`href="https://example.com/page" rel="noopener noreferrer"`,
		`href="assets/pic.png"`,
		`href="#fn:1"`,
		`href="mailto:someone@example.com"`,
		`src="assets/x.png"`,
		`src="data:image/png;base64,iVBORw0KGgo="`,
		`loading="lazy"`,
	} {
		if !strings.Contains(h, want) {
			t.Fatalf("missing %q in:\n%s", want, h)
		}
	}
	if strings.Contains(h, `href="assets/pic.png" rel=`) {
		t.Fatalf("relative link must not get a rel attribute:\n%s", h)
	}
}

// --- code panel, csp, placeholder, pandoc fences ---------------------------------

func TestCodePanelBackground(t *testing.T) {
	src := fence + "go\npackage main\n" + fence + "\n\n" + fence + "\nplain text\n" + fence + "\n"
	body, _, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `<pre class="chroma">`) {
		t.Fatalf("highlighted fence missing its chroma class:\n%s", body)
	}
	if !strings.Contains(body, "<pre><code>plain text") {
		t.Fatalf("unlabeled fence should stay a plain code block:\n%s", body)
	}
	page := string(render.Page(body, render.CSS(), "t"))
	for _, want := range []string{
		"pre { margin: 0 0 1.4em; padding: .9em 1.1em; background: var(--code-bg)",
		"pre.chroma { background: var(--code-bg)",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("missing shared panel rule %q in:\n%s", want, page)
		}
	}
	for _, bad := range []string{"pre.chroma{background:transparent", "pre.chroma { background: transparent"} {
		if strings.Contains(page, bad) {
			t.Fatalf("code panel background was neutralised by %q", bad)
		}
	}
}

func TestPageCSPDirectives(t *testing.T) {
	p := string(render.Page("", nil, "t"))
	want := "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; base-uri 'none'; object-src 'none'; form-action 'none'"
	if !strings.Contains(p, want) {
		t.Fatalf("CSP missing directives %q in:\n%s", want, p)
	}
	if strings.Contains(p, "frame-ancestors") {
		t.Fatal("frame-ancestors is ignored in a meta tag and must not be emitted there")
	}
}

func TestPlaceholderEscapesTitle(t *testing.T) {
	p := string(render.Placeholder(`<script>alert("x")</script>`))
	if strings.Contains(p, "<script") {
		t.Fatalf("placeholder title must be escaped:\n%s", p)
	}
	if !strings.Contains(p, "&lt;script&gt;") {
		t.Fatalf("escaped title text missing:\n%s", p)
	}
}

func TestPandocMermaidFences(t *testing.T) {
	src := fence + "{mermaid}\ngraph TD; A-->B\n" + fence + "\n\n" + fence + "{.mermaid}\ngraph LR; C-->D\n" + fence + "\n"
	body, mm, err := render.Markdown([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(mm) != 2 || !strings.Contains(mm[0], "graph TD") || !strings.Contains(mm[1], "graph LR") {
		t.Fatalf("pandoc-style mermaid fences not extracted: %v", mm)
	}
	for _, want := range []string{`data-i="0"`, `data-i="1"`, `class="mermaid"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "language-mermaid") || strings.Contains(body, "chroma") {
		t.Fatalf("mermaid fence must not be highlighted:\n%s", body)
	}
}

// TestPageDeterministicAcrossProcesses re-runs this test binary twice and
// compares the hash of Page output, so cross-process instability (map order,
// time, build ids) is caught rather than two calls inside one process.
func TestPageDeterministicAcrossProcesses(t *testing.T) {
	const childEnv = "NOTEBOOK_RENDER_DETERMINISM_CHILD"
	if os.Getenv(childEnv) == "1" {
		sum := sha256.Sum256(render.Page("<p>x</p>", render.CSS(), "t"))
		fmt.Printf("PAGE_SHA=%x\n", sum)
		os.Exit(0)
	}

	local := fmt.Sprintf("%x", sha256.Sum256(render.Page("<p>x</p>", render.CSS(), "t")))
	hashes := []string{local}
	for i := 0; i < 2; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPageDeterministicAcrossProcesses$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child %d failed: %v\n%s", i, err, out)
		}
		sha := ""
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "PAGE_SHA=") {
				sha = strings.TrimPrefix(line, "PAGE_SHA=")
			}
		}
		if sha == "" {
			t.Fatalf("child %d printed no hash:\n%s", i, out)
		}
		hashes = append(hashes, sha)
	}
	for i := range hashes {
		if hashes[i] != hashes[0] {
			t.Fatalf("Page output differs across processes: %v", hashes)
		}
	}
}
