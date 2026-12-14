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
// Input that is not HTML at all (no <svg> element, an empty string, over the
// size cap) is an error, and callers leave the placeholder alone. Malformed
// *within* that envelope is different: html.Parse recovers from anything, so a
// truncated document is filtered and may produce an empty <svg>. Callers that
// need "never publish an empty diagram" must check the result, not the error.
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
		cleaned, ok := sanitizeStyleSheet(css)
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
			value, ok := sanitizeDeclarations(a.Val)
			if !ok || value == "" {
				continue
			}
			a.Val = value
			out = append(out, a)
			continue
		}

		if !allowedAttributes[key] {
			continue
		}

		// Presentation attributes are CSS values: validate them with the same
		// property/value rules as a style declaration. This is what stops
		// fill="u\72l(https://...)" (CSS decodes \72 to r) and image-set().
		if cssValueAttributes[key] {
			value := strings.TrimSpace(a.Val)
			if !safeCSSValue(value) {
				continue
			}
			a.Val = value
			out = append(out, a)
			continue
		}

		// Everything else (path data, transform lists, filter primitives, ...)
		// still must not smuggle a fetch or a script scheme.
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

// allowedCSSProperties is the declaration whitelist for style attributes and
// <style> rules. It lists the properties mermaid actually emits (checked
// against real renders of flowchart, sequence, class, state, ER, pie, gantt
// and timeline diagrams). A property that is not here is one a diagram does
// not need, and dropping it costs at most a cosmetic detail; that is the
// trade a whitelist makes, and it is the right side to err on for markup that
// arrives from a diagram source.
//
// Custom properties (--name) are accepted separately because mermaid defines
// --mermaid-font-family. Their values go through the same validator, so they
// cannot smuggle url(...) into a later var() use either.
var allowedCSSProperties = map[string]bool{
	// Paint.
	"fill": true, "fill-opacity": true, "fill-rule": true,
	"stroke": true, "stroke-opacity": true, "stroke-width": true,
	"stroke-dasharray": true, "stroke-dashoffset": true,
	"stroke-linecap": true, "stroke-linejoin": true, "stroke-miterlimit": true,
	"paint-order": true, "color": true, "opacity": true,
	"color-interpolation": true, "color-interpolation-filters": true,
	"stop-color": true, "stop-opacity": true,
	"flood-color": true, "flood-opacity": true, "lighting-color": true,
	"background": true, "background-color": true,

	// Text.
	"font-family": true, "font-size": true, "font-size-adjust": true,
	"font-weight": true, "font-style": true, "font-variant": true,
	"font-stretch": true, "font-kerning": true,
	"font-feature-settings": true, "letter-spacing": true,
	"word-spacing": true, "line-height": true,
	"text-anchor": true, "text-align": true, "text-decoration": true,
	"text-rendering": true, "dominant-baseline": true,
	"alignment-baseline": true, "baseline-shift": true,
	"writing-mode": true, "direction": true, "unicode-bidi": true,
	"white-space": true, "word-break": true, "overflow-wrap": true,

	// Box and layout. Mostly inert in SVG, but mermaid emits these on its
	// HTML-ish labels and they cannot fetch anything.
	"display": true, "visibility": true, "overflow": true, "cursor": true,
	"pointer-events": true, "position": true, "top": true, "right": true,
	"bottom": true, "left": true, "z-index": true,
	"max-width": true, "min-width": true, "width": true, "height": true,
	"margin": true, "margin-top": true, "margin-right": true,
	"margin-bottom": true, "margin-left": true,
	"padding": true, "padding-top": true, "padding-right": true,
	"padding-bottom": true, "padding-left": true,
	"border": true, "border-width": true, "border-style": true,
	"border-color": true, "border-radius": true, "border-collapse": true,
	"box-shadow": true, "box-sizing": true,

	// Effects.
	"shape-rendering": true, "image-rendering": true, "vector-effect": true,
	"clip-path": true, "clip-rule": true, "mask": true, "filter": true,
	"mix-blend-mode": true, "isolation": true,
	"transform": true, "transform-origin": true, "transform-box": true,
}

// cssValueAttributes are presentation attributes whose value is a CSS value.
// They go through safeCSSValue exactly like a declaration would, which is what
// rejects fill="u\72l(https://...)" (CSS decodes \72 to r).
var cssValueAttributes = map[string]bool{
	"fill": true, "fill-opacity": true, "fill-rule": true,
	"stroke": true, "stroke-opacity": true, "stroke-width": true,
	"stroke-dasharray": true, "stroke-dashoffset": true,
	"stroke-linecap": true, "stroke-linejoin": true, "stroke-miterlimit": true,
	"paint-order": true, "color": true, "color-interpolation": true,
	"color-interpolation-filters": true, "opacity": true, "visibility": true,
	"display": true, "overflow": true, "vector-effect": true,
	"shape-rendering": true, "text-rendering": true, "image-rendering": true,
	"pointer-events": true, "clip-path": true, "clip-rule": true,
	"mask": true, "filter": true, "mix-blend-mode": true, "isolation": true,
	"font-family": true, "font-size": true, "font-size-adjust": true,
	"font-weight": true, "font-style": true, "font-variant": true,
	"font-stretch": true, "font-kerning": true, "font-feature-settings": true,
	"letter-spacing": true, "word-spacing": true, "text-anchor": true,
	"text-decoration": true, "dominant-baseline": true,
	"alignment-baseline": true, "baseline-shift": true,
	"writing-mode": true, "direction": true, "unicode-bidi": true,
	"marker-start": true, "marker-mid": true, "marker-end": true,
	"stop-color": true, "stop-opacity": true, "flood-color": true,
	"flood-opacity": true, "lighting-color": true,
	"transform-origin": true,
}

// safeCSSFunctions are value functions that cannot fetch a resource and cannot
// escape the declaration. url() is handled separately: only same-document
// fragments are accepted.
var safeCSSFunctions = map[string]bool{
	"rgb": true, "rgba": true, "hsl": true, "hsla": true, "hwb": true,
	"calc": true, "min": true, "max": true, "clamp": true, "var": true,
	"drop-shadow": true, "blur": true, "brightness": true, "contrast": true,
	"grayscale": true, "invert": true, "saturate": true, "sepia": true,
	"hue-rotate": true, "opacity": true,
	"translate": true, "translatex": true, "translatey": true, "translatez": true,
	"scale": true, "scalex": true, "scaley": true,
	"rotate": true, "skew": true, "skewx": true, "skewy": true,
	"matrix": true, "matrix3d": true, "perspective": true,
	"cubic-bezier": true, "steps": true,
	"linear-gradient": true, "radial-gradient": true, "conic-gradient": true,
	"repeating-linear-gradient": true, "repeating-radial-gradient": true,
}

// sanitizeDeclarations filters a "property:value;..." list (a style attribute
// or the body of a <style> rule) down to allowlisted properties whose values
// pass safeCSSValue. Declarations it does not understand are dropped one at a
// time, so a single odd property does not cost the whole diagram.
func sanitizeDeclarations(css string) (string, bool) {
	if strings.TrimSpace(css) == "" {
		return "", true
	}
	decls, ok := splitDeclarations(css)
	if !ok {
		return "", false
	}
	var b strings.Builder
	for _, decl := range decls {
		name, value, ok := splitDeclaration(decl)
		if !ok {
			continue
		}
		if !allowedCSSProperty(name) || !safeCSSValue(value) {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(';')
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(value)
	}
	if b.Len() == 0 {
		return "", true
	}
	b.WriteByte(';')
	return b.String(), true
}

// sanitizeStyleSheet filters a stylesheet (the text of a <style> element):
// every rule keeps its selector but only allowlisted declarations survive.
// At-rules are dropped whole; a sheet that cannot be split into rules
// unambiguously is rejected as a whole and the element disappears.
func sanitizeStyleSheet(css string) (string, bool) {
	css = stripCSSComments(css)
	if strings.TrimSpace(css) == "" {
		return "", true
	}
	// Style content is serialised verbatim, and a backslash is a CSS escape:
	// "<" could close the element, "\\" could obfuscate a scheme.
	if strings.ContainsAny(css, "<\\") || strings.Contains(css, "/*") {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(css); {
		for i < len(css) && isCSSSpace(css[i]) {
			i++
		}
		if i >= len(css) {
			break
		}
		// Prelude: runs to ';' (at-statement) or '{' (rule).
		start := i
		depth := 0
		var quote byte
		term := byte(0)
		j := i
		for ; j < len(css); j++ {
			c := css[j]
			switch {
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case c == '\'' || c == '"':
				quote = c
			case c == '(':
				depth++
			case c == ')':
				depth--
				if depth < 0 {
					return "", false
				}
			case depth > 0:
				// Punctuation inside a function argument is not structural.
			case c == ';' || c == '{':
				term = c
			case c == '}':
				return "", false
			}
			if term != 0 {
				break
			}
		}
		if term == 0 || quote != 0 || depth != 0 {
			return "", false
		}
		prelude := strings.TrimSpace(css[start:j])
		if prelude == "" {
			return "", false
		}
		i = j + 1
		if term == ';' {
			// Only at-statements (@import, @charset, ...) may end in ';';
			// they are dropped.
			if !strings.HasPrefix(prelude, "@") {
				return "", false
			}
			continue
		}

		atRule := strings.HasPrefix(prelude, "@")
		// Block body: read to the matching '}'.
		var body strings.Builder
		depth = 1
		quote = 0
		closed := false
		for k := i; k < len(css); k++ {
			c := css[k]
			switch {
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case c == '\'' || c == '"':
				quote = c
			case c == '{':
				depth++
			case c == '}':
				depth--
				if depth == 0 {
					closed = true
				}
			}
			if closed {
				i = k + 1
				break
			}
			if !atRule {
				body.WriteByte(c)
			}
		}
		if !closed || quote != 0 {
			return "", false
		}
		if atRule {
			continue
		}
		decls, ok := sanitizeDeclarations(body.String())
		if !ok {
			return "", false
		}
		if decls == "" {
			continue
		}
		b.WriteString(prelude)
		b.WriteByte('{')
		b.WriteString(decls)
		b.WriteByte('}')
	}
	return b.String(), true
}

// splitDeclarations splits a declaration list on ';' at top level (outside
// quotes and function arguments).
func splitDeclarations(css string) ([]string, bool) {
	var out []string
	start := 0
	depth := 0
	var quote byte
	for i := 0; i < len(css); i++ {
		c := css[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth < 0 {
				return nil, false
			}
		case depth > 0:
			// Punctuation inside arguments is not structural.
		case c == '{' || c == '}':
			return nil, false
		case c == ';':
			out = append(out, css[start:i])
			start = i + 1
		}
	}
	if quote != 0 || depth != 0 {
		return nil, false
	}
	if strings.TrimSpace(css[start:]) != "" {
		out = append(out, css[start:])
	}
	return out, true
}

// splitDeclaration separates "name: value" at the first top-level ':'.
func splitDeclaration(decl string) (name, value string, ok bool) {
	decl = strings.TrimSpace(decl)
	if decl == "" {
		return "", "", false
	}
	depth := 0
	var quote byte
	for i := 0; i < len(decl); i++ {
		c := decl[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth < 0 {
				return "", "", false
			}
		case depth == 0 && c == ':':
			name = strings.ToLower(strings.TrimSpace(decl[:i]))
			value = strings.TrimSpace(decl[i+1:])
			if name == "" || value == "" {
				return "", "", false
			}
			return name, value, true
		}
	}
	return "", "", false
}

// allowedCSSProperty reports whether name may appear in a declaration.
func allowedCSSProperty(name string) bool {
	if allowedCSSProperties[name] {
		return true
	}
	if !strings.HasPrefix(name, "--") || len(name) < 3 {
		return false
	}
	for i := 2; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// safeCSSValue reports whether a CSS value is inert: no escapes, no markup,
// no URL that is not a same-document fragment, and no function outside the
// allowlist. This is the check that catches image-set(...) and u\72l(...).
func safeCSSValue(value string) bool {
	if value == "" {
		return false
	}
	// Reject markup, CSS escapes (which could spell url as u\72l) and the
	// control characters a parser might normalise in surprising ways.
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '<' || c == '>' || c == '\\' || c == '{' || c == '}' || c < 0x20 || c == 0x7f {
			return false
		}
	}
	if strings.Contains(value, "/*") {
		return false
	}
	lower := strings.ToLower(value)
	if strings.Contains(lower, "@") ||
		strings.Contains(lower, "javascript:") ||
		strings.Contains(lower, "vbscript:") ||
		strings.Contains(lower, "data:") ||
		strings.Contains(lower, "-moz-binding") ||
		strings.Contains(lower, "behavior:") {
		return false
	}
	for i := 0; i < len(lower); i++ {
		if lower[i] != '(' {
			continue
		}
		// Walk back over the function name; a bare '(' is not valid CSS.
		j := i
		for j > 0 {
			c := lower[j-1]
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
				j--
				continue
			}
			break
		}
		name := lower[j:i]
		if name == "" {
			return false
		}
		if name == "url" {
			rest := strings.TrimLeft(value[i+1:], " \t\r\n\"'")
			if !strings.HasPrefix(rest, "#") || len(rest) < 2 {
				return false
			}
			end := strings.IndexByte(rest, ')')
			if end < 0 || strings.ContainsAny(rest[:end], "\"' ()") {
				return false
			}
			continue
		}
		if !safeCSSFunctions[name] {
			return false
		}
	}
	return true
}

// stripCSSComments removes /* ... */ comments. An unterminated comment is left
// in place so the caller's "/*" check can reject the sheet.
func stripCSSComments(css string) string {
	var b strings.Builder
	for {
		i := strings.Index(css, "/*")
		if i < 0 {
			b.WriteString(css)
			return b.String()
		}
		j := strings.Index(css[i+2:], "*/")
		if j < 0 {
			b.WriteString(css)
			return b.String()
		}
		b.WriteString(css[:i])
		css = css[i+2+j+2:]
	}
}

func isCSSSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f'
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
