// Package render turns a note's markdown source into the final, zero-JS HTML
// artifact served from data/notes/<userID>/<noteID>/index.html.
//
// Rendering is deliberately hermetic: no scripts, no external requests, no
// fonts, inline CSS only. Raw HTML in the markdown is dropped (goldmark's
// default) rather than sanitised, so nothing user-supplied can become markup
// beyond the elements goldmark itself emits.
package render

import (
	"bytes"
	"fmt"
	"html"
	"strconv"
	"strings"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	ghtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	// mermaidAttr tags a fenced code block as extracted mermaid source; the
	// value is its index in the slice Markdown returns.
	mermaidAttr = "data-mermaid-index"
	// mermaidClass is the hook Task 7 fills with a rendered diagram.
	mermaidClass = "mermaid"

	// highlightLight and highlightDark are chroma style names; Page emits the
	// dark one inside a prefers-color-scheme block.
	highlightLight = "github"
	highlightDark  = "github-dark"

	// codeBlockPriority registers the fenced-code renderer below goldmark's
	// default html renderer (1000) and goldmark-highlighting's own (200):
	// renderers register from highest priority to lowest, so the lowest value
	// registers last and wins for that node kind.
	codeBlockPriority = 100

	// autoLinkPriority registers the autolink renderer below the default html
	// renderer, so a refused autolink never becomes an anchor.
	autoLinkPriority = 90

	// inertHref replaces a dangerous link destination. A fragment points at the
	// document itself, so activating the link can neither navigate away nor run
	// anything (an empty href would reload the page).
	inertHref = "#"

	// inertImageSrc replaces a dangerous image source with a transparent 1x1
	// gif: a real image data URL, which CSP allows and goldmark's own
	// IsDangerousURL does not strip.
	inertImageSrc = "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"

	// blockedURLAttr tags an autolink whose target was refused. Its href is its
	// own text, so the renderer degrades the node to plain text instead.
	blockedURLAttr = "data-blocked-url"
)

// mermaidCtxKey carries the per-parse mermaid collector. Per-parse state lives
// in parser.Context rather than on the shared Markdown value so concurrent
// renders (the preview endpoint) cannot see each other's diagrams.
var mermaidCtxKey = parser.NewContextKey()

// markdown is built once and reused; goldmark is safe for concurrent use after
// construction.
var markdown = newMarkdown()

// Markdown renders source to an HTML fragment and returns the mermaid sources
// it extracted, in document order. That fragment carries placeholders of the
// form <div class="mermaid" data-i="N"></div>; Task 7 replaces them with
// rendered diagrams.
//
// It never panics: a parser or renderer panic is returned as an error, as is a
// writer error. No input is pre-scanned with regular expressions, so cost stays
// linear in the source length.
func Markdown(source []byte) (rendered string, mermaid []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			rendered, mermaid, err = "", nil, fmt.Errorf("render: markdown: %v", r)
		}
	}()

	collector := &mermaidCollector{}
	ctx := parser.NewContext()
	ctx.Set(mermaidCtxKey, collector)

	doc := markdown.Parser().Parse(text.NewReader(source), parser.WithContext(ctx))

	var out bytes.Buffer
	if err := markdown.Renderer().Render(&out, source, doc); err != nil {
		return "", nil, fmt.Errorf("render: markdown: %w", err)
	}
	if len(collector.sources) > 0 {
		mermaid = collector.sources
	}
	return out.String(), mermaid, nil
}

func newMarkdown() goldmark.Markdown {
	return goldmark.New(
		// GFM covers tables, task lists, strikethrough and linkify; footnotes
		// are a separate extension and are not part of GFM.
		goldmark.WithExtensions(extension.GFM, extension.Footnote),
		goldmark.WithParserOptions(
			parser.WithASTTransformers(
				util.Prioritized(&mermaidTransformer{}, 100),
				// After mermaid extraction, before URL filtering: the localizer
				// only ever turns an absolute http(s) source into a relative
				// assets/ path, which the filters then see as safe.
				util.Prioritized(imageLocalizer{}, 150),
				util.Prioritized(&linkAttributes{}, 200),
			),
		),
		goldmark.WithRendererOptions(
			renderer.WithNodeRenderers(
				util.Prioritized(&fencedCodeRenderer{delegate: newHighlightRenderer()}, codeBlockPriority),
				util.Prioritized(&autoLinkRenderer{delegate: newAutoLinkRenderer()}, autoLinkPriority),
			),
		),
	)
}

// mermaidCollector gathers diagram sources for one parse.
type mermaidCollector struct {
	sources []string
}

// mermaidTransformer extracts mermaid fences from the AST and tags them, in
// document order. Extraction happens at parse time so those nodes never reach
// the highlighter: diagram source must not be coloured as code.
type mermaidTransformer struct{}

func (*mermaidTransformer) Transform(doc *ast.Document, reader text.Reader, ctx parser.Context) {
	source := reader.Source()
	collector, ok := mermaidCollectorFrom(ctx)
	if !ok {
		return
	}
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		block, ok := node.(*ast.FencedCodeBlock)
		if !ok || !isMermaidLanguage(block.Language(source)) {
			return ast.WalkContinue, nil
		}
		index := len(collector.sources)
		collector.sources = append(collector.sources, fencedSource(block, source))
		block.SetAttributeString(mermaidAttr, []byte(strconv.Itoa(index)))
		return ast.WalkContinue, nil
	})
}

// linkAttributes neutralises dangerous targets, marks external links and
// lazy-loads images. It rewrites a destination only when that destination is
// unsafe: relative asset paths and safe absolute URLs stay exactly as authored.
//
// The check runs on the entity-decoded URL, because the browser decodes too:
// "javascript&colon;alert(1)" is a live javascript: URL even though its source
// form looks like an ordinary relative path.
type linkAttributes struct{}

func (*linkAttributes) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	source := reader.Source()
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Link:
			target := normalizeURL(string(n.Destination))
			if !isSafeURL(target, false) {
				n.Destination = []byte(inertHref)
				return ast.WalkContinue, nil
			}
			if isExternalURL(target) {
				n.SetAttributeString("rel", []byte("noopener noreferrer"))
			}
		case *ast.AutoLink:
			target := normalizeURL(string(n.URL(source)))
			if !isSafeURL(target, false) {
				// Blanking an autolink's destination is pointless: its href is
				// built from its own text. Tag the node and let autoLinkRenderer
				// write the text without an anchor.
				n.SetAttributeString(blockedURLAttr, []byte("1"))
				return ast.WalkContinue, nil
			}
			if isExternalURL(target) {
				n.SetAttributeString("rel", []byte("noopener noreferrer"))
			}
		case *ast.Image:
			n.SetAttributeString("loading", []byte("lazy"))
			if !isSafeURL(normalizeURL(string(n.Destination)), true) {
				n.Destination = []byte(inertImageSrc)
			}
		}
		return ast.WalkContinue, nil
	})
}

// fencedCodeRenderer splits fenced code blocks: mermaid becomes a placeholder,
// everything else goes to the captured highlighting renderer.
type fencedCodeRenderer struct {
	delegate renderer.NodeRendererFunc
}

func (r *fencedCodeRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindFencedCodeBlock, r.renderFencedCode)
}

func (r *fencedCodeRenderer) renderFencedCode(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if index, ok := mermaidIndex(node); ok {
		if entering {
			_, _ = w.WriteString("<div class=\"" + mermaidClass + "\" data-i=\"")
			_, _ = w.WriteString(strconv.Itoa(index))
			_, _ = w.WriteString("\"></div>\n")
		}
		return ast.WalkSkipChildren, nil
	}
	return r.delegate(w, source, node, entering)
}

// nodeFuncCapture keeps one renderer function registered for one node kind, so
// this package can wrap a stock renderer without re-registering, or
// reimplementing, the rest of it.
type nodeFuncCapture struct {
	kind ast.NodeKind
	fn   renderer.NodeRendererFunc
}

func (c *nodeFuncCapture) Register(kind ast.NodeKind, fn renderer.NodeRendererFunc) {
	if kind == c.kind {
		c.fn = fn
	}
}

func newHighlightRenderer() renderer.NodeRendererFunc {
	highlighter := highlighting.NewHTMLRenderer(
		highlighting.WithStyle(highlightLight),
		highlighting.WithFormatOptions(chromahtml.WithClasses(true)),
	)
	capture := &nodeFuncCapture{kind: ast.KindFencedCodeBlock}
	highlighter.RegisterFuncs(capture)
	if capture.fn == nil {
		// The library changed shape; degrade to plain code blocks instead of
		// dropping content or panicking at start-up.
		return renderPlainFence
	}
	return capture.fn
}

// autoLinkRenderer degrades a refused autolink to its label, and defers every
// other autolink to goldmark's own renderer.
type autoLinkRenderer struct {
	delegate renderer.NodeRendererFunc
}

func (r *autoLinkRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindAutoLink, r.renderAutoLink)
}

func (r *autoLinkRenderer) renderAutoLink(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if _, blocked := node.AttributeString(blockedURLAttr); blocked {
		if entering {
			link := node.(*ast.AutoLink)
			_, _ = w.Write(util.EscapeHTML(link.Label(source)))
		}
		return ast.WalkSkipChildren, nil
	}
	if r.delegate == nil {
		// The library changed shape: show the URL as text rather than emit an
		// anchor this package cannot vet.
		if entering {
			link := node.(*ast.AutoLink)
			_, _ = w.Write(util.EscapeHTML(link.Label(source)))
		}
		return ast.WalkSkipChildren, nil
	}
	return r.delegate(w, source, node, entering)
}

func newAutoLinkRenderer() renderer.NodeRendererFunc {
	capture := &nodeFuncCapture{kind: ast.KindAutoLink}
	ghtml.NewRenderer().RegisterFuncs(capture)
	return capture.fn
}

// renderPlainFence is the no-highlighting fallback: escaped code in a
// <pre><code> block, matching what goldmark itself would emit.
func renderPlainFence(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	block := node.(*ast.FencedCodeBlock)
	if !entering {
		_, _ = w.WriteString("</code></pre>\n")
		return ast.WalkContinue, nil
	}
	_, _ = w.WriteString("<pre><code")
	if language := block.Language(source); language != nil {
		_, _ = w.WriteString(" class=\"language-")
		_, _ = w.Write(util.EscapeHTML(language))
		_, _ = w.WriteString("\"")
	}
	_ = w.WriteByte('>')
	for i := 0; i < block.Lines().Len(); i++ {
		line := block.Lines().At(i)
		_, _ = w.Write(util.EscapeHTML(line.Value(source)))
	}
	return ast.WalkContinue, nil
}

// mermaidCollectorFrom returns this parse's collector, if one was installed.
func mermaidCollectorFrom(ctx parser.Context) (*mermaidCollector, bool) {
	if ctx == nil {
		return nil, false
	}
	collector, ok := ctx.Get(mermaidCtxKey).(*mermaidCollector)
	if !ok || collector == nil {
		return nil, false
	}
	return collector, true
}

// mermaidIndex reports the extraction index tagged on a node.
func mermaidIndex(node ast.Node) (int, bool) {
	value, ok := node.AttributeString(mermaidAttr)
	if !ok {
		return 0, false
	}
	switch v := value.(type) {
	case []byte:
		index, err := strconv.Atoi(string(v))
		return index, err == nil
	case string:
		index, err := strconv.Atoi(v)
		return index, err == nil
	}
	return 0, false
}

// isMermaidLanguage reports whether a fence's info string names mermaid. Both
// the plain form and pandoc's attribute forms ({mermaid}, {.mermaid}) count.
//
// Empty sources and CRLF line endings are deliberately left to the mermaid
// renderer in mermaid.go: it trims and rejects those itself.
func isMermaidLanguage(language []byte) bool {
	lang := strings.TrimSpace(string(language))
	lang = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(lang, "{"), "}"))
	lang = strings.TrimPrefix(lang, ".")
	return strings.EqualFold(lang, "mermaid")
}

// fencedSource returns a fence's body with the trailing line breaks removed,
// ready to be handed to a diagram renderer.
func fencedSource(block *ast.FencedCodeBlock, source []byte) string {
	var b strings.Builder
	for i := 0; i < block.Lines().Len(); i++ {
		line := block.Lines().At(i)
		b.Write(line.Value(source))
	}
	return strings.TrimRight(b.String(), "\r\n")
}

// normalizeURL decodes character references and drops the bytes a browser
// ignores inside a URL (controls and whitespace). Without this pass a source
// like "java&#09;script:" reads as a harmless relative path while the browser
// resolves it to the javascript: scheme.
func normalizeURL(raw string) string {
	decoded := html.UnescapeString(raw)
	var b strings.Builder
	b.Grow(len(decoded))
	for i := 0; i < len(decoded); i++ {
		c := decoded[i]
		if c <= ' ' || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// urlScheme returns the lowercased scheme of an absolute URL, if it has one.
func urlScheme(target string) (string, bool) {
	colon := strings.IndexByte(target, ':')
	if colon <= 0 {
		return "", false
	}
	for i := 0; i < colon; i++ {
		c := target[i]
		alpha := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if i == 0 && !alpha {
			return "", false
		}
		if !alpha && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return "", false
		}
	}
	return strings.ToLower(target[:colon]), true
}

// isSafeURL is a whitelist, not a blocklist: a note needs http(s), mail, a
// telephone link or a relative path, and nothing else. data: survives only for
// images and only for the types goldmark itself allows, so an inline picture
// keeps working while data:text/html cannot become a document.
func isSafeURL(target string, image bool) bool {
	if target == "" || strings.HasPrefix(target, "#") {
		return true
	}
	scheme, hasScheme := urlScheme(target)
	if !hasScheme {
		return true
	}
	switch scheme {
	case "http", "https", "mailto", "tel":
		return true
	case "data":
		return image && isImageDataURL(target)
	}
	return false
}

// isImageDataURL accepts only the inline image media types.
func isImageDataURL(target string) bool {
	const prefix = "data:image/"
	lower := strings.ToLower(target)
	if !strings.HasPrefix(lower, prefix) {
		return false
	}
	rest := lower[len(prefix):]
	for _, media := range []string{"png", "gif", "jpeg", "jpg", "webp", "svg"} {
		if strings.HasPrefix(rest, media) {
			return true
		}
	}
	return false
}

// isExternalURL reports whether a normalized link leaves the document: any
// absolute URL with a scheme, or a protocol-relative one. Fragments and
// relative paths stay internal.
func isExternalURL(target string) bool {
	if target == "" || strings.HasPrefix(target, "#") {
		return false
	}
	if strings.HasPrefix(target, "//") {
		return true
	}
	_, ok := urlScheme(target)
	return ok
}

var (
	chromaLightCSS = chromaCSS(highlightLight)
	chromaDarkCSS  = chromaCSS(highlightDark)
)

// chromaCSS renders one chroma style as class rules. chroma sorts token types
// before writing, so the output is stable across runs and processes.
func chromaCSS(styleName string) string {
	style := styles.Get(styleName)
	if style == nil {
		return ""
	}
	var b strings.Builder
	formatter := chromahtml.New(
		chromahtml.WithClasses(true),
		// The artifact is shipped as-is; chroma's per-rule comments would be
		// dead weight (about a third of the stylesheet).
		chromahtml.WithCSSComments(false),
	)
	if err := formatter.WriteCSS(&b, style); err != nil {
		return ""
	}
	return b.String()
}
