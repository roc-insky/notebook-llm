package render_test

import (
	"strings"
	"testing"

	"golang.org/x/net/html"

	"notebook/internal/render"
)

// mustSanitize runs the sanitizer and fails the test on error.
func mustSanitize(t *testing.T, in string) string {
	t.Helper()
	out, err := render.SanitizeSVG(in)
	if err != nil {
		t.Fatalf("SanitizeSVG(%q): %v", in, err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatalf("SanitizeSVG(%q) returned empty output", in)
	}
	return out
}

// assertAbsent fails when any of the substrings survives sanitisation. The
// two namespace URIs are removed first: xmlns="http://www.w3.org/2000/svg" is
// a declaration, not a fetchable URL, and every valid diagram carries it.
func assertAbsent(t *testing.T, out string, forbidden ...string) {
	t.Helper()
	body := strings.ReplaceAll(out, "http://www.w3.org/2000/svg", "")
	body = strings.ReplaceAll(body, "http://www.w3.org/1999/xlink", "")
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Fatalf("%q survived sanitisation: %s", f, out)
		}
	}
}

// assertNoActiveMarkup reparses the output and walks it as a tree, so an
// attribute that only *looks* inert in flat text is still caught.
func assertNoActiveMarkup(t *testing.T, out string) {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(out))
	if err != nil {
		t.Fatalf("sanitised output does not parse: %v", err)
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if strings.EqualFold(n.Data, "style") {
				var text strings.Builder
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					text.WriteString(c.Data)
				}
				if cssLooksActive(text.String()) {
					t.Errorf("active css in style element survived: %s", text.String())
				}
			}
			switch strings.ToLower(n.Data) {
			case "script", "foreignobject", "iframe", "frame", "frameset", "object",
				"embed", "applet", "img", "image", "link", "meta", "base", "form",
				"input", "button", "textarea", "select", "option", "animate",
				"animatemotion", "animatetransform", "set", "discard", "handler",
				"listener", "audio", "video", "canvas":
				t.Errorf("active element <%s> survived: %s", n.Data, out)
			}
			for _, a := range n.Attr {
				key := strings.ToLower(a.Key)
				if strings.HasPrefix(key, "on") {
					t.Errorf("event attribute %q survived: %s", a.Key, out)
				}
				if key == "href" || key == "xlink:href" {
					if !strings.HasPrefix(a.Val, "#") {
						t.Errorf("non-fragment href %q survived: %s", a.Val, out)
					}
				}
				if key == "style" && cssLooksActive(a.Val) {
					t.Errorf("active css in style attribute %q survived: %s", a.Val, out)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
}

func cssLooksActive(css string) bool {
	lower := strings.ToLower(css)
	if strings.Contains(lower, "@import") || strings.Contains(lower, "expression(") ||
		strings.Contains(lower, "javascript:") {
		return true
	}
	for i := 0; ; {
		j := strings.Index(lower[i:], "url(")
		if j < 0 {
			return false
		}
		rest := strings.TrimLeft(lower[i+j+len("url("):], " \t\"'")
		if !strings.HasPrefix(rest, "#") {
			return true
		}
		i += j + len("url(")
	}
}

// --- the brief's mandatory test ---

func TestSanitizeSVGStripsScriptsAndForeignObject(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><img src=x onerror="alert(1)"></foreignObject><a href="javascript:alert(1)">x</a><path d="M0 0"/></svg>`
	out := mustSanitize(t, bad)
	for _, forbidden := range []string{"foreignObject", "onerror", "javascript:"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("%q survived: %s", forbidden, out)
		}
	}
	if !strings.Contains(out, "<path") {
		t.Fatal("allowed elements must survive")
	}
}

// --- the seven vectors named in the task plus their near neighbours ---

func TestSanitizeSVGStripsScriptNestedInDefs(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><defs><script>alert(1)</script><linearGradient id="g"><stop offset="0" stop-color="#fff"/></linearGradient></defs><rect fill="url(#g)" width="10" height="10"/></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "<script", "alert(1)", "<script>")
	if !strings.Contains(out, "<linearGradient") || !strings.Contains(out, "<stop") {
		t.Fatalf("defs content must survive: %s", out)
	}
	if !strings.Contains(out, `url(#g)`) {
		t.Fatalf("local paint reference must survive: %s", out)
	}
}

func TestSanitizeSVGStripsEventHandlerAttributes(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)" ONCLICK="alert(2)"><rect onclick="alert(3)" width="1" height="1"/><text onmouseover="alert(4)">x</text></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "onload", "onclick", "ONCLICK", "onmouseover", "alert(")
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGStripsJavascriptHrefs(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="javascript:alert(1)"/><a href="  javascript:alert(2)">x</a><a xlink:href="JaVaScRiPt:alert(3)">y</a><use href="#ok"/></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "javascript:", "JaVaScRiPt:", "alert(")
	if !strings.Contains(out, `href="#ok"`) {
		t.Fatalf("internal fragment href must survive: %s", out)
	}
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGStripsExternalUseHrefs(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><use href="http://evil.example/x.svg#a"/><use xlink:href="https://evil.example/y.svg#b"/><use href="//evil.example/z.svg#c"/><use xlink:href="data:image/svg+xml,<svg/>"/></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "evil.example", "http://", "https://", "data:")
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGStripsDataHrefOnAnchor(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><a href="data:text/html,<script>alert(1)</script>">click</a></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "data:text/html", "javascript:", "<script")
	if !strings.Contains(out, "click") {
		t.Fatalf("anchor text should survive as inert text: %s", out)
	}
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGStripsCSSURLs(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><rect style="background:url(http://evil.example/pixel.png);fill:red" width="1" height="1"/><rect style="fill:url(#paint);stroke:#000" width="1" height="1"/><style>@import url("http://evil.example/x.css");</style><style>.node{fill:red}</style></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "http://", "evil.example", "@import")
	if !strings.Contains(out, "stroke:#000") {
		t.Fatalf("benign style attribute must survive: %s", out)
	}
	if !strings.Contains(out, "url(#paint)") {
		t.Fatalf("local paint reference in a style attribute must survive: %s", out)
	}
	if !strings.Contains(out, ".node") {
		t.Fatalf("benign inline stylesheet must survive: %s", out)
	}
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGStripsAnimationElements(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"><animate attributeName="href" values="javascript:alert(1)" onbegin="alert(2)"/><set attributeName="onload" to="alert(3)"/><animateTransform attributeName="transform" type="rotate" from="0" to="360" dur="1s"/></rect><animate onbegin="alert(4)" attributeName="x" to="1"/></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "<animate", "<set", "onbegin", "javascript:", "alert(")
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGStripsSVGTinyScriptHandlers(t *testing.T) {
	bad := `<svg xmlns="http://www.w3.org/2000/svg"><handler type="application/ecmascript">alert(1)</handler><listener event="click" handler="#h"/></svg>`
	out := mustSanitize(t, bad)
	assertAbsent(t, out, "handler", "listener", "alert(1)")
	assertNoActiveMarkup(t, out)
}

// --- positive coverage: real mermaid-shaped markup must survive ---

func TestSanitizeSVGKeepsDiagramMarkup(t *testing.T) {
	good := `<svg id="d0" xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 120 80" width="100%" height="100%" role="img" aria-label="diagram"><style>#d0 .node rect{fill:#ECECFF;stroke:#9370DB;stroke-width:1px} #d0 .nodeLabel{font-family:sans-serif;font-size:12px}</style><defs><marker id="arrow" markerWidth="8" markerHeight="8" refX="6" refY="3" orient="auto"><path d="M0,0 L6,3 L0,6 Z" fill="#333"/></marker></defs><g class="root" transform="translate(10,10)"><g class="node" id="flowchart-A-0"><rect x="0" y="0" width="60" height="30" rx="4" ry="4" fill="#ECECFF" stroke="#9370DB"/><text x="30" y="20" text-anchor="middle" dominant-baseline="middle" font-size="12" fill="#333"><tspan x="30" dy="0">开始</tspan></text></g><path d="M60,15 L90,15" stroke="#333" stroke-width="1.5" marker-end="url(#arrow)" fill="none"/></g><use href="#arrow" x="0" y="0"/></svg>`
	out := mustSanitize(t, good)
	for _, want := range []string{
		`id="d0"`, `viewBox="0 0 120 80"`, `role="img"`,
		`aria-label="diagram"`, `#d0 .node rect`, `<marker`,
		`marker-end="url(#arrow)"`, `text-anchor="middle"`,
		`dominant-baseline="middle"`, `开始`, `<tspan`,
		`href="#arrow"`, `transform="translate(10,10)"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("allowed markup %q was dropped: %s", want, out)
		}
	}
	if !strings.HasPrefix(out, "<svg") || !strings.HasSuffix(out, "</svg>") {
		t.Fatalf("output must be one svg element: %s", out)
	}
	assertNoActiveMarkup(t, out)
}

func TestSanitizeSVGUnwrapsUnknownElements(t *testing.T) {
	out := mustSanitize(t, `<svg xmlns="http://www.w3.org/2000/svg"><custom-box><text>kept</text></custom-box></svg>`)
	assertAbsent(t, out, "<custom-box")
	if !strings.Contains(out, "kept") {
		t.Fatalf("children of an unknown element should survive: %s", out)
	}
}

// --- malformed input fails closed ---

func TestSanitizeSVGRejectsNonSVG(t *testing.T) {
	for _, in := range []string{"", "   ", "plain text", "<div><p>no svg here</p></div>"} {
		if out, err := render.SanitizeSVG(in); err == nil {
			t.Fatalf("SanitizeSVG(%q) = %q, want error", in, out)
		}
	}
}

func TestSanitizeSVGAcceptsWrappedSVG(t *testing.T) {
	out := mustSanitize(t, `<div><svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><path d="M0 0"/></svg></div>`)
	assertAbsent(t, out, "onload", "alert(")
	if !strings.Contains(out, "<path") {
		t.Fatalf("path lost: %s", out)
	}
}

func TestSanitizeSVGIsDeterministic(t *testing.T) {
	in := `<svg xmlns="http://www.w3.org/2000/svg"><g class="a"><rect width="1" height="1"/></g></svg>`
	first := mustSanitize(t, in)
	for i := 0; i < 3; i++ {
		if got := mustSanitize(t, in); got != first {
			t.Fatalf("output is not deterministic: first=%s got=%s", first, got)
		}
	}
}
