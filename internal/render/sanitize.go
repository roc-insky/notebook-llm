package render

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/net/html"
)

// maxSanitizeInput bounds the work a single diagram can cause. Mermaid output
// is tens of kilobytes; a multi-megabyte "SVG" is an attack, not a diagram.
const maxSanitizeInput = 8 << 20

// svgNS is the only namespace the cleaned root is allowed to advertise.
const svgNS = "http://www.w3.org/2000/svg"

// xlinkNS is the namespace declared by mermaid for xlink:href.
const xlinkNS = "http://www.w3.org/1999/xlink"

// allowedElements is the whitelist of elements that may appear in a rendered
// diagram. It is a allowlist on purpose: markup mermaid does not need is
// dropped, so a new browser feature cannot become an attack surface by
// accident.
var allowedElements = map[string]bool{
	// Structure.
	"svg": true, "g": true, "defs": true, "symbol": true, "use": true,
	"switch": true, "title": true, "desc": true, "style": true,

	// Shapes and paths.
	"path": true, "rect": true, "circle": true, "ellipse": true,
	"line": true, "polyline": true, "polygon": true,

	// Text.
	"text": true, "tspan": true, "textpath": true,

	// Markers, gradients, patterns, clipping and masking.
	"marker": true, "lineargradient": true, "radialgradient": true,
	"stop": true, "pattern": true, "clippath": true, "mask": true,

	// Filters. feimage is deliberately absent: it fetches external resources.
	"filter": true, "feblend": true, "fecolormatrix": true,
	"fecomponenttransfer": true, "fecomposite": true, "feconvolvematrix": true,
	"fediffuselighting": true, "fedisplacementmap": true, "fedistantlight": true,
	"fedropshadow": true, "feflood": true, "fefunca": true, "fefuncb": true,
	"fefuncg": true, "fefuncr": true, "fegaussianblur": true, "femerge": true,
	"femergenode": true, "femorphology": true, "feoffset": true,
	"fepointlight": true, "fespecularlighting": true, "fespotlight": true,
	"fetile": true, "feturbulence": true,
}

// elementSubtreeDropped are elements removed together with everything inside
// them. Scripts, plugins, media, resources that load from the network, and SVG
// animation (which can retarget attributes at runtime) are all in here.
var elementSubtreeDropped = map[string]bool{
	"script": true, "foreignobject": true, "iframe": true, "frame": true,
	"frameset": true, "object": true, "embed": true, "applet": true,
	"img": true, "image": true, "link": true, "meta": true, "base": true,
	"form": true, "input": true, "button": true, "textarea": true,
	"select": true, "option": true, "audio": true, "video": true,
	"canvas": true, "handler": true, "listener": true,
	"animate": true, "animatemotion": true, "animatetransform": true,
	"set": true, "discard": true,

	// SVG fonts can reference remote font files.
	"font-face-uri": true, "altglyph": true,
}

// allowedAttributes is keyed by lower-case attribute name: the HTML parser
// preserves SVG's camelCase names (viewBox, markerWidth, ...) but matching
// case-insensitively keeps this table honest for hand-written markup.
var allowedAttributes = map[string]bool{
	// Identity and structure.
	"id": true, "class": true, "style": true, "transform": true,
	"xmlns": true, "xmlns:xlink": true, "version": true, "baseprofile": true,
	"viewbox": true, "preserveaspectratio": true, "width": true,
	"height": true, "x": true, "y": true, "x1": true, "y1": true, "x2": true,
	"y2": true, "dx": true, "dy": true, "cx": true, "cy": true, "r": true,
	"rx": true, "ry": true, "d": true, "points": true,

	// Accessibility. Diagrams are content, so their labels stay announced.
	"role": true, "aria-label": true, "aria-labelledby": true,
	"aria-describedby": true, "aria-roledescription": true,
	"aria-hidden": true, "tabindex": true, "focusable": true,

	// Paint and compositing.
	"fill": true, "fill-opacity": true, "fill-rule": true, "stroke": true,
	"stroke-width": true, "stroke-opacity": true, "stroke-dasharray": true,
	"stroke-dashoffset": true, "stroke-linecap": true,
	"stroke-linejoin": true, "stroke-miterlimit": true, "paint-order": true,
	"color": true, "color-interpolation": true,
	"color-interpolation-filters": true, "opacity": true, "visibility": true,
	"display": true, "overflow": true, "vector-effect": true,
	"shape-rendering": true, "text-rendering": true, "image-rendering": true,
	"pointer-events": true, "clip-path": true, "clip-rule": true,
	"mask": true, "filter": true, "mix-blend-mode": true, "isolation": true,

	// Text.
	"font-family": true, "font-size": true, "font-size-adjust": true,
	"font-weight": true, "font-style": true, "font-variant": true,
	"font-stretch": true, "font-kerning": true, "font-feature-settings": true,
	"letter-spacing": true, "word-spacing": true, "text-anchor": true,
	"text-decoration": true, "dominant-baseline": true,
	"alignment-baseline": true, "baseline-shift": true,
	"writing-mode": true, "direction": true, "unicode-bidi": true,
	"kerning": true, "textlength": true, "lengthadjust": true, "rotate": true,

	// Markers.
	"marker-start": true, "marker-mid": true, "marker-end": true,
	"markerwidth": true, "markerheight": true, "markerunits": true,
	"refx": true, "refy": true, "orient": true,

	// Gradients, patterns, masks and filters.
	"gradientunits": true, "gradienttransform": true, "spreadmethod": true,
	"offset": true, "stop-color": true, "stop-opacity": true,
	"patternunits": true, "patterncontentunits": true,
	"patterntransform": true, "clippathunits": true, "maskunits": true,
	"maskcontentunits": true, "filterunits": true, "primitiveunits": true,
	"stddeviation": true, "in": true, "in2": true, "result": true,
	"mode": true, "operator": true, "k1": true, "k2": true, "k3": true,
	"k4": true, "values": true, "type": true, "flood-color": true,
	"flood-opacity": true, "lighting-color": true, "diffuseconstant": true,
	"specularconstant": true, "specularexponent": true, "numoctaves": true,
	"seed": true, "stitchtiles": true, "radius": true, "scale": true,
	"xchannelselector": true, "ychannelselector": true, "azimuth": true,
	"elevation": true, "pointsatx": true, "pointsaty": true, "pointsatz": true,
	"limitingconeangle": true, "preservealpha": true, "tablevalues": true,
	"slope": true, "intercept": true, "amplitude": true, "exponent": true,
	"targetx": true, "targety": true,
}

// urlAttributes accept a paint value of the form url(#id). Anything that is
// not a local fragment is dropped, so a diagram cannot probe the network.
var urlAttributes = map[string]bool{
	"fill": true, "stroke": true, "marker-start": true, "marker-mid": true,
	"marker-end": true, "clip-path": true, "mask": true, "filter": true,
}

// SanitizeSVG returns a cleaned copy of a rendered diagram: one <svg> element
// containing only whitelisted elements and attributes.
//
// It is a real tree walk with golang.org/x/net/html, not a regular expression:
// scripts, foreignObject (including children), event handlers, animation,
// remote or data: hrefs, and CSS that can fetch or execute are removed.
// Markup it does not recognise is unwrapped (the text survives, the element
// does not), so a diagram keeps its labels.
//
// Malformed input is an error rather than a best-effort guess: callers leave
// the placeholder in place instead of publishing something they do not
// understand.
func SanitizeSVG(svg string) (string, error) {
	if len(svg) > maxSanitizeInput {
		return "", fmt.Errorf("render: sanitize: svg is %d bytes, limit is %d", len(svg), maxSanitizeInput)
	}
	if strings.TrimSpace(svg) == "" {
		return "", errors.New("render: sanitize: empty svg")
	}

	doc, err := html.Parse(strings.NewReader(svg))
	if err != nil {
		return "", fmt.Errorf("render: sanitize: parse: %w", err)
	}
	root := firstSVG(doc)
	if root == nil {
		return "", errors.New("render: sanitize: no <svg> element")
	}

	clean := &html.Node{Type: html.DocumentNode}
	(&sanitizer{}).walk(root, clean)
	if clean.FirstChild == nil {
		return "", errors.New("render: sanitize: <svg> element was removed")
	}

	var b strings.Builder
	b.Grow(len(svg))
	if err := html.Render(&b, clean); err != nil {
		return "", fmt.Errorf("render: sanitize: render: %w", err)
	}
	return b.String(), nil
}

// sanitizer carries state for one tree walk.
type sanitizer struct{}

// walk copies n and its accepted descendants into parent.
func (s *sanitizer) walk(n, parent *html.Node) {
	switch n.Type {
	case html.TextNode:
		parent.AppendChild(&html.Node{Type: html.TextNode, Data: n.Data})
		return
	case html.ElementNode:
		// handled below
	default:
		// Comments, doctypes, CDATA and raw nodes never reach the artifact.
		return
	}

	name := strings.ToLower(n.Data)
	if elementSubtreeDropped[name] {
		return
	}
	if !allowedElements[name] {
		// Unwrap: keep the (sanitised) children, drop the unknown element.
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			s.walk(c, parent)
		}
		return
	}

	if name == "style" {
		css, ok := styleText(n)
		if !ok {
			return
		}
		cleaned, ok := sanitizeCSS(css)
		if !ok {
			return
		}
		el := &html.Node{
			Type:      html.ElementNode,
			Data:      n.Data,
			Namespace: n.Namespace,
			Attr:      s.attributes(n),
		}
		el.AppendChild(&html.Node{Type: html.TextNode, Data: cleaned})
		parent.AppendChild(el)
		return
	}

	el := &html.Node{
		Type:      html.ElementNode,
		Data:      n.Data,
		Namespace: n.Namespace,
		Attr:      s.attributes(n),
	}
	parent.AppendChild(el)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		s.walk(c, el)
	}
}

// attributes filters n's attribute list through the whitelist.
func (s *sanitizer) attributes(n *html.Node) []html.Attribute {
	out := make([]html.Attribute, 0, len(n.Attr))
	for _, a := range n.Attr {
		key := strings.ToLower(a.Key)

		// Every event handler is spelled on*.
		if strings.HasPrefix(key, "on") {
			continue
		}

		// Namespace declarations are pinned to the SVG/XLink namespaces.
		if key == "xmlns" {
			if a.Val != svgNS {
				continue
			}
		}
		if key == "xmlns:xlink" {
			if a.Val != xlinkNS {
				continue
			}
		}

		// Hyperlinks may only point inside the document.
		if key == "href" || key == "xlink:href" {
			value := strings.TrimSpace(a.Val)
			if !strings.HasPrefix(value, "#") || len(value) < 2 {
				continue
			}
			a.Val = value
			out = append(out, a)
			continue
		}

		if key == "style" {
			value, ok := sanitizeCSS(a.Val)
			if !ok {
				continue
			}
			a.Val = value
			out = append(out, a)
			continue
		}

		if !allowedAttributes[key] {
			continue
		}

		// Paint attributes can also carry url(...); only fragments are local.
		if urlAttributes[key] && !onlyLocalURLs(a.Val) {
			continue
		}
		// Belt and braces for values that are not paint, e.g. a bizarre
		// "type" or "result" that carries a script URL.
		if !onlyLocalURLs(a.Val) || hasActiveScheme(a.Val) {
			continue
		}

		out = append(out, a)
	}
	return out
}

// styleText returns the concatenated text of a <style> element. Markup inside
// a style element would mean the parser saw something unexpected, which is
// itself a reason to drop it.
func styleText(n *html.Node) (string, bool) {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.TextNode {
			return "", false
		}
		b.WriteString(c.Data)
	}
	return b.String(), true
}

// sanitizeCSS accepts a conservative subset of CSS: declarations and rules
// that cannot fetch or execute. Anything it does not understand is rejected as
// a whole, and the caller drops the style attribute or element.
func sanitizeCSS(css string) (string, bool) {
	if css == "" {
		return "", true
	}
	// Style content is emitted verbatim by the HTML serialiser, so "<" and ">"
	// (which could close the element) and CSS escapes (which could obfuscate a
	// scheme) are rejected outright.
	if strings.ContainsAny(css, "<>\\") {
		return "", false
	}
	lower := strings.ToLower(css)
	for _, bad := range []string{
		"@import", "@namespace", "@font-face", "@document", "@supports",
		"expression(", "javascript:", "vbscript:", "data:", "-moz-binding",
		"behavior:", "src(",
	} {
		if strings.Contains(lower, bad) {
			return "", false
		}
	}
	if !onlyLocalURLs(css) {
		return "", false
	}
	return css, true
}

// onlyLocalURLs reports whether every url(...) in value points at a same-document
// fragment. Values without url(...) are trivially fine.
func onlyLocalURLs(value string) bool {
	lower := strings.ToLower(value)
	for i := 0; ; {
		j := strings.Index(lower[i:], "url(")
		if j < 0 {
			return true
		}
		rest := strings.TrimLeft(lower[i+j+len("url("):], " \t\r\n\"'")
		if !strings.HasPrefix(rest, "#") || len(rest) < 2 {
			return false
		}
		// Must close before anything that could escape the fragment.
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			return false
		}
		if strings.ContainsAny(rest[:end], "\"' ") {
			return false
		}
		i += j + len("url(")
	}
}

// hasActiveScheme reports whether value contains a script or data scheme
// anywhere, however it is cased.
func hasActiveScheme(value string) bool {
	lower := strings.ToLower(value)
	return strings.Contains(lower, "javascript:") ||
		strings.Contains(lower, "vbscript:") ||
		strings.Contains(lower, "data:text/html")
}

// firstSVG returns the first <svg> element in the parsed document.
func firstSVG(n *html.Node) *html.Node {
	if n.Type == html.ElementNode && strings.EqualFold(n.Data, "svg") {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := firstSVG(c); found != nil {
			return found
		}
	}
	return nil
}
