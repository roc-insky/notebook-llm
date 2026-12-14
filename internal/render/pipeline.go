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
				util.Prioritized(&linkAttributes{}, 200),
			),
		),
		goldmark.WithRendererOptions(
			renderer.WithNodeRenderers(
				util.Prioritized(&fencedCodeRenderer{delegate: newHighlightRenderer()}, codeBlockPriority),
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

// linkAttributes marks external links and lazy-loads images. It never rewrites
// destinations: relative asset paths stay exactly as the author wrote them.
type linkAttributes struct{}

func (*linkAttributes) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	source := reader.Source()
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Link:
			if isExternalURL(n.Destination) {
				n.SetAttributeString("rel", []byte("noopener noreferrer"))
			}
		case *ast.AutoLink:
			if isExternalURL(n.URL(source)) {
				n.SetAttributeString("rel", []byte("noopener noreferrer"))
			}
		case *ast.Image:
			n.SetAttributeString("loading", []byte("lazy"))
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

// fencedRegisterer captures the single renderer function that
// goldmark-highlighting registers, so this package can dispatch to it only for
// non-mermaid blocks without re-registering the whole extension.
type fencedRegisterer struct {
	fn renderer.NodeRendererFunc
}

func (f *fencedRegisterer) Register(kind ast.NodeKind, fn renderer.NodeRendererFunc) {
	if kind == ast.KindFencedCodeBlock {
		f.fn = fn
	}
}

func newHighlightRenderer() renderer.NodeRendererFunc {
	highlighter := highlighting.NewHTMLRenderer(
		highlighting.WithStyle(highlightLight),
		highlighting.WithFormatOptions(chromahtml.WithClasses(true)),
	)
	capture := &fencedRegisterer{}
	highlighter.RegisterFuncs(capture)
	if capture.fn == nil {
		// The library changed shape; degrade to plain code blocks instead of
		// dropping content or panicking at start-up.
		return renderPlainFence
	}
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

func isMermaidLanguage(language []byte) bool {
	return strings.EqualFold(string(language), "mermaid")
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

// isExternalURL reports whether a link leaves the document: any absolute URL
// with a scheme, or a protocol-relative one. Fragments and relative paths stay
// internal.
func isExternalURL(destination []byte) bool {
	s := string(destination)
	if s == "" || strings.HasPrefix(s, "#") {
		return false
	}
	if strings.HasPrefix(s, "//") {
		return true
	}
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	scheme := s[:colon]
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		alpha := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if i == 0 && !alpha {
			return false
		}
		if !alpha && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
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
