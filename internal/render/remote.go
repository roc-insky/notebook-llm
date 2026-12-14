package render

// Remote image localization: an artifact is a zero-JS, self-contained file, and
// its CSP allows images only from 'self' or data:. A note that points at
// https://... therefore cannot show that image, so the render worker downloads
// each remote image into the note's assets/ directory and rewrites the source to
// the local copy. The markdown source keeps the original URL: the download is a
// derived artifact, like index.html, and a later render can refresh or reuse it.
//
// Security. The worker runs on the same host as the service, so an author's URL
// is a request the server makes. Every connection is checked after DNS
// resolution (net.Dialer.Control), and loopback, private, link-local, CGNAT and
// unspecified addresses are refused, including after a redirect. Only http(s)
// is accepted, bodies are capped, and only bytes that sniff as PNG, JPEG, GIF or
// WebP are written: an HTML or SVG response cannot become an asset. A failed
// download leaves the original URL in place, so the page shows a broken image
// rather than something that silently pretends to be local.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"notebook/internal/note"
)

const (
	// remoteImageMaxBytes is the largest image the worker will store. It matches
	// the upload cap, so a downloaded image obeys the same rule as an uploaded
	// one.
	remoteImageMaxBytes = 10 << 20

	// remoteImageMaxPerNote bounds one render. Without it a note with a thousand
	// references would hold the single worker goroutine for minutes.
	remoteImageMaxPerNote = 32

	// remoteImageFetchTimeout bounds one request; remoteImageBudget bounds the
	// whole localization pass so the queue keeps moving on a slow host.
	remoteImageFetchTimeout = 10 * time.Second
	remoteImageBudget       = 30 * time.Second

	// remoteImageMaxRedirects is the same order of magnitude as a browser's.
	remoteImageMaxRedirects = 3
)

// imageFetcherCtxKey carries the per-parse fetcher through parser.Context, the
// same way the mermaid collector travels. Per-parse state keeps concurrent
// renders (the preview endpoint) from sharing one fetcher.
var imageFetcherCtxKey = parser.NewContextKey()

// ImageFetcher downloads remote images into one note's assets directory.
type ImageFetcher struct {
	// Dir is the note's assets directory. Empty disables fetching.
	Dir string
	// Client performs the requests. nil means a hardened client that refuses
	// non-public addresses; tests inject their own to reach an httptest server.
	Client *http.Client
	// MaxBytes bounds one image; zero means remoteImageMaxBytes.
	MaxBytes int64

	created  []string
	failures []string
	seen     map[string]string
	count    int
}

// NewImageFetcher builds a fetcher writing into assetsDir.
func NewImageFetcher(assetsDir string) *ImageFetcher {
	return &ImageFetcher{Dir: assetsDir, seen: make(map[string]string)}
}

// Created returns the absolute paths written by the serialized transformation.
// The worker uses it to undo a download when the note disappeared mid-render.
func (f *ImageFetcher) Created() []string { return f.created }

// Failures returns one human-readable line per image that was left remote.
func (f *ImageFetcher) Failures() []string { return f.failures }

func (f *ImageFetcher) maxBytes() int64 {
	if f.MaxBytes > 0 {
		return f.MaxBytes
	}
	return remoteImageMaxBytes
}

func (f *ImageFetcher) note(rawURL string, err error) {
	if len(f.failures) < remoteImageMaxPerNote {
		f.failures = append(f.failures, rawURL+": "+err.Error())
	}
}

// localize walks the parsed document and rewrites every absolute http(s) image
// source to its downloaded copy. Errors are per image: one unreachable host does
// not fail the page.
func (f *ImageFetcher) localize(ctx context.Context, doc ast.Node) {
	if f == nil || f.Dir == "" {
		return
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		img, ok := n.(*ast.Image)
		if !ok {
			return ast.WalkContinue, nil
		}
		raw := string(img.Destination)
		if !isRemoteImageURL(raw) {
			return ast.WalkContinue, nil
		}
		local, err := f.Fetch(ctx, raw)
		if err != nil {
			f.note(raw, err)
			return ast.WalkContinue, nil
		}
		img.Destination = []byte(local)
		return ast.WalkContinue, nil
	})
}

// imageLocalizer is the AST transformer registered in the shared markdown
// parser. It does nothing unless MarkdownWithImages put a fetcher in the parse
// context.
type imageLocalizer struct{}

// Transform matches goldmark's ASTTransformer, which walks the tree and returns
// no error (goldmark treats a panic as a rendering failure).
func (imageLocalizer) Transform(doc *ast.Document, _ text.Reader, pc parser.Context) {
	v := pc.Get(imageFetcherCtxKey)
	if v == nil {
		return
	}
	fetcher, ok := v.(*ImageFetcher)
	if !ok || fetcher == nil {
		return
	}
	ctx, _ := pc.Get(imageFetchContextKey).(context.Context)
	if ctx == nil {
		ctx = context.Background()
	}
	fetcher.localize(ctx, doc)
}

// imageFetchContextKey carries the render's context into the transformer, which
// goldmark calls without one.
var imageFetchContextKey = parser.NewContextKey()

// isRemoteImageURL reports whether src is an absolute http(s) URL. Scheme-less
// and protocol-relative sources are left alone: they are the author's local
// asset references, and "//host/x" would be an easy way to disguise a remote
// fetch.
func isRemoteImageURL(src string) bool {
	if strings.HasPrefix(src, "//") {
		return false
	}
	u, err := url.Parse(src)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.Host != ""
}

// Fetch downloads rawURL, stores it under assets/, and returns the relative URL
// the page should use ("assets/<name>"). A previously downloaded copy for the
// same URL is reused without a network request, so re-rendering works offline.
func (f *ImageFetcher) Fetch(ctx context.Context, rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("url has no host")
	}
	if u.User != nil {
		return "", errors.New("url carries credentials")
	}

	sum := sha256.Sum256([]byte(rawURL))
	prefix := hex.EncodeToString(sum[:8])
	if name, ok := f.lookup(prefix); ok {
		return "assets/" + name, nil
	}
	if f.count >= remoteImageMaxPerNote {
		return "", fmt.Errorf("more than %d remote images in one note", remoteImageMaxPerNote)
	}
	f.count++

	reqCtx, cancel := context.WithTimeout(ctx, remoteImageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "image/png,image/jpeg,image/gif,image/webp;q=0.9")
	// Some hosts refuse requests without a user agent; this one identifies the
	// archiver rather than impersonating a browser.
	req.Header.Set("User-Agent", "notebook/1 (+image archiver)")

	resp, err := f.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch: http %d", resp.StatusCode)
	}
	if resp.ContentLength > f.maxBytes() {
		return "", fmt.Errorf("fetch: %d bytes exceeds the %d byte cap", resp.ContentLength, f.maxBytes())
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes()+1))
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > f.maxBytes() {
		return "", fmt.Errorf("body exceeds the %d byte cap", f.maxBytes())
	}

	ext, ok := imageExt(http.DetectContentType(body))
	if !ok {
		return "", fmt.Errorf("not a supported image (%s)", http.DetectContentType(body))
	}
	name := prefix + "-" + imageSlug(u) + ext
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return "", fmt.Errorf("create assets dir: %w", err)
	}
	target := filepath.Join(f.Dir, name)
	if err := note.WriteFileAtomic(target, body, 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", name, err)
	}
	f.created = append(f.created, target)
	if f.seen == nil {
		f.seen = make(map[string]string)
	}
	f.seen[prefix] = name
	return "assets/" + name, nil
}

func (f *ImageFetcher) client() *http.Client {
	if f.Client != nil {
		return f.Client
	}
	return defaultImageClient
}

// lookup returns the file already stored for this URL hash, if any. The hash is
// the URL, so the mapping survives restarts without a database or sidecar file;
// the extension is whatever the first successful download sniffed.
func (f *ImageFetcher) lookup(prefix string) (string, bool) {
	if f.seen != nil {
		if name, ok := f.seen[prefix]; ok {
			return name, true
		}
	}
	entries, err := os.ReadDir(f.Dir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix+"-") {
			continue
		}
		info, err := os.Lstat(filepath.Join(f.Dir, name))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if f.seen == nil {
			f.seen = make(map[string]string)
		}
		f.seen[prefix] = name
		return name, true
	}
	return "", false
}

// imageExt maps a sniffed MIME type to a file extension. The extension is the
// only thing that decides how the asset route serves the file, so it comes from
// the bytes, never from the URL.
func imageExt(ctype string) (string, bool) {
	switch {
	case strings.HasPrefix(ctype, "image/png"):
		return ".png", true
	case strings.HasPrefix(ctype, "image/jpeg"):
		return ".jpg", true
	case strings.HasPrefix(ctype, "image/gif"):
		return ".gif", true
	case strings.HasPrefix(ctype, "image/webp"):
		return ".webp", true
	default:
		return "", false
	}
}

// imageSlug derives a short readable part from the URL path, so the stored name
// says something about the picture. It can only emit [a-z0-9-], never a path
// separator.
func imageSlug(u *url.URL) string {
	base := filepath.Base(u.Path)
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		base = base[:i]
	}
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(base) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "image"
	}
	return slug
}

// defaultImageClient refuses to connect anywhere that is not a public address.
// The check runs after DNS resolution and on every redirect hop, because the
// address in the URL is not what the socket connects to.
var defaultImageClient = &http.Client{
	Timeout: remoteImageFetchTimeout,
	Transport: &http.Transport{
		Proxy:                 nil, // an environment proxy would bypass the address check
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, Control: controlPublicAddress}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		DisableKeepAlives:     true,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= remoteImageMaxRedirects {
			return fmt.Errorf("stopped after %d redirects", remoteImageMaxRedirects)
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
		}
		return nil
	},
}

// controlPublicAddress is net.Dialer.Control: it sees the resolved address the
// socket is about to use.
func controlPublicAddress(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("remote image: unparsable address %q", address)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("remote image: non-IP address %q", host)
	}
	if !isPublicIP(ip) {
		return fmt.Errorf("remote image: refusing non-public address %s", ip)
	}
	return nil
}

// isPublicIP reports whether ip may be contacted. Everything that is not
// routable on the public internet is refused: loopback, RFC1918, link-local
// (including the cloud metadata address), CGNAT, multicast, unspecified,
// documentation and reserved ranges.
func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 100 && ip4[1]&0xc0 == 0x40: // 100.64.0.0/10
			return false
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0: // 192.0.0.0/24
			return false
		case ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19): // 198.18.0.0/15
			return false
		case ip4[0] >= 240: // 240.0.0.0/4
			return false
		}
	}
	return true
}

// MarkdownWithImages is Markdown plus remote image localization. The returned
// fragment references downloaded images as assets/<name>; every failure leaves
// the original URL and is reported through fetcher.Failures.
func MarkdownWithImages(ctx context.Context, source []byte, fetcher *ImageFetcher) (rendered string, mermaid []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			rendered, mermaid, err = "", nil, fmt.Errorf("render: markdown: %v", r)
		}
	}()

	collector := &mermaidCollector{}
	pctx := parser.NewContext()
	pctx.Set(mermaidCtxKey, collector)
	if fetcher != nil && fetcher.Dir != "" {
		fetchCtx, cancel := context.WithTimeout(ctx, remoteImageBudget)
		defer cancel()
		pctx.Set(imageFetcherCtxKey, fetcher)
		pctx.Set(imageFetchContextKey, fetchCtx)
	}

	doc := markdown.Parser().Parse(text.NewReader(source), parser.WithContext(pctx))
	var out strings.Builder
	if err := markdown.Renderer().Render(&out, source, doc); err != nil {
		return "", nil, fmt.Errorf("render: markdown: %w", err)
	}
	if len(collector.sources) > 0 {
		mermaid = collector.sources
	}
	return out.String(), mermaid, nil
}
