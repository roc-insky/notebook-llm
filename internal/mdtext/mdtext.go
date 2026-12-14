// Package mdtext derives searchable plain text and index flags from a note's
// markdown source.
//
// The index row is derived from note.md — reindex and the HTTP layer must agree
// on what "body_text" means, so both call this package instead of keeping their
// own line scanners. Extraction walks goldmark's AST: only text that a reader
// would see is kept (code block contents included, raw HTML dropped), which is
// what a title/body search should match.
package mdtext

import (
	"html"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// markdown parses notes for extraction. It mirrors the render pipeline's
// extension set so a construct that renders as one thing is indexed as the
// same thing (tables, strikethrough, task lists, footnotes).
var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM, extension.Footnote))

// Plain returns the visible text of markdown source: headings, paragraphs,
// list items, table cells and code block contents, separated by newlines, with
// no markdown markers and no HTML tags.
//
// Structural whitespace is normalized: right-hand spaces are trimmed, runs of
// blank lines collapse to one, and the result is trimmed. An empty result is
// returned for source that contains no visible text.
func Plain(source string) string {
	src := []byte(source)
	doc := markdown.Parser().Parse(text.NewReader(src))

	var b strings.Builder
	b.Grow(len(source))

	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			switch node.(type) {
			case *ast.Paragraph, *ast.Heading, *ast.ListItem, *ast.Blockquote:
				writeNewlines(&b, 2)
			case *extast.TableRow:
				writeNewlines(&b, 1)
			case *extast.TableCell:
				writeSpace(&b)
			case *ast.ThematicBreak:
				writeNewlines(&b, 1)
			}
			return ast.WalkContinue, nil
		}

		switch n := node.(type) {
		case *ast.Text:
			writeText(&b, n.Value(src))
			if n.SoftLineBreak() || n.HardLineBreak() {
				writeNewlines(&b, 1)
			}
		case *ast.String:
			writeText(&b, n.Value)
		case *ast.CodeSpan:
			// CodeSpan's text lives in its child Text nodes; nothing to add.
		case *ast.FencedCodeBlock:
			writeLines(&b, n.Lines(), src)
			writeNewlines(&b, 2)
			return ast.WalkSkipChildren, nil
		case *ast.CodeBlock:
			writeLines(&b, n.Lines(), src)
			writeNewlines(&b, 2)
			return ast.WalkSkipChildren, nil
		case *ast.HTMLBlock, *ast.RawHTML:
			// Raw HTML is dropped by the renderer; it must not leak tags into
			// the index either.
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})

	return normalize(b.String())
}

// HasMermaid reports whether source contains a mermaid fenced code block.
//
// The check walks the AST rather than scanning lines, so it agrees with the
// renderer: indented fences, tilde fences, "{mermaid}" info strings and any
// capitalisation are all recognized, while a mermaid-looking line inside
// another code block is not.
func HasMermaid(source string) bool {
	src := []byte(source)
	doc := markdown.Parser().Parse(text.NewReader(src))
	found := false
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || found {
			return ast.WalkContinue, nil
		}
		if block, ok := node.(*ast.FencedCodeBlock); ok && isMermaidLanguage(block.Language(src)) {
			found = true
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return found
}

// isMermaidLanguage mirrors render.isMermaidLanguage: the plain info string and
// pandoc's attribute forms count, case-insensitively.
func isMermaidLanguage(language []byte) bool {
	lang := strings.TrimSpace(string(language))
	lang = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(lang, "{"), "}"))
	lang = strings.TrimPrefix(lang, ".")
	return strings.EqualFold(lang, "mermaid")
}

// writeText appends one text node after resolving markdown escapes and
// character references, so the index matches what the reader sees.
func writeText(b *strings.Builder, raw []byte) {
	if len(raw) == 0 {
		return
	}
	decoded := util.ResolveNumericReferences(util.UnescapePunctuations(raw))
	b.WriteString(html.UnescapeString(string(decoded)))
}

// writeLines appends a code block's contents verbatim.
func writeLines(b *strings.Builder, lines *text.Segments, src []byte) {
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(src))
	}
}

// writeNewlines appends n line breaks. Redundant blank lines are harmless:
// normalize collapses them once, at the end, which keeps extraction linear in
// the source size.
func writeNewlines(b *strings.Builder, n int) {
	for i := 0; i < n; i++ {
		b.WriteByte('\n')
	}
}

// writeSpace separates adjacent table cells.
func writeSpace(b *strings.Builder) {
	b.WriteByte(' ')
}

// normalize trims right-hand whitespace per line, collapses repeated blank
// lines, and trims the whole result.
func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	var b strings.Builder
	b.Grow(len(s))
	blank := 0
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}
