package render

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tinyPNG is a valid 1x1 PNG: enough for http.DetectContentType and for the
// asset route's extension rules.
var tinyPNG = []byte{
	0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
	0x00, 0x00, 0x00, 0x0a, 'I', 'D', 'A', 'T',
	0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01,
	0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D',
	0xae, 0x42, 0x60, 0x82,
}

func imageServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

func servedPNG(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(tinyPNG)
}

func TestMarkdownWithImagesDownloadsAndRewrites(t *testing.T) {
	ts := imageServer(t, servedPNG)
	dir := t.TempDir()
	f := NewImageFetcher(filepath.Join(dir, "assets"))
	f.Client = ts.Client()

	src := fmt.Sprintf("![photo](%s/photo.png)\n\n![local](assets/keep.png)\n", ts.URL)
	html, _, err := MarkdownWithImages(context.Background(), []byte(src), f)
	if err != nil {
		t.Fatalf("MarkdownWithImages: %v", err)
	}
	if strings.Contains(html, ts.URL) {
		t.Fatalf("remote url survived the rewrite:\n%s", html)
	}
	if !strings.Contains(html, "src=\"assets/") || !strings.Contains(html, "-photo.png") {
		t.Fatalf("rewritten source missing:\n%s", html)
	}
	if !strings.Contains(html, "src=\"assets/keep.png\"") {
		t.Fatalf("relative image was touched:\n%s", html)
	}
	created := f.Created()
	if len(created) != 1 {
		t.Fatalf("created = %v, want one file", created)
	}
	body, err := os.ReadFile(created[0])
	if err != nil {
		t.Fatalf("read downloaded image: %v", err)
	}
	if !bytes.Equal(body, tinyPNG) {
		t.Fatal("downloaded bytes differ from what the server sent")
	}
	if ext := filepath.Ext(created[0]); ext != ".png" {
		t.Fatalf("extension = %q, want .png from the sniffed type", ext)
	}
	if len(f.Failures()) != 0 {
		t.Fatalf("unexpected failures: %v", f.Failures())
	}
}

func TestMarkdownWithImagesRejectsNonImage(t *testing.T) {
	ts := imageServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
	})
	dir := t.TempDir()
	f := NewImageFetcher(filepath.Join(dir, "assets"))
	f.Client = ts.Client()

	src := fmt.Sprintf("![x](%s/page.png)\n", ts.URL)
	html, _, err := MarkdownWithImages(context.Background(), []byte(src), f)
	if err != nil {
		t.Fatalf("MarkdownWithImages: %v", err)
	}
	if !strings.Contains(html, ts.URL) {
		t.Fatalf("a non-image should stay remote:\n%s", html)
	}
	if len(f.Created()) != 0 {
		t.Fatal("a non-image response must not be written to assets/")
	}
	if len(f.Failures()) != 1 || !strings.Contains(f.Failures()[0], "not a supported image") {
		t.Fatalf("failures = %v", f.Failures())
	}
}

func TestMarkdownWithImagesRefusesPrivateAddress(t *testing.T) {
	ts := imageServer(t, servedPNG)
	dir := t.TempDir()
	f := NewImageFetcher(filepath.Join(dir, "assets"))
	src := fmt.Sprintf("![x](%s/photo.png)\n", ts.URL)
	html, _, err := MarkdownWithImages(context.Background(), []byte(src), f)
	if err != nil {
		t.Fatalf("MarkdownWithImages: %v", err)
	}
	if !strings.Contains(html, ts.URL) {
		t.Fatalf("a refused image should stay remote:\n%s", html)
	}
	if len(f.Created()) != 0 {
		t.Fatal("refused address must not write a file")
	}
	if len(f.Failures()) != 1 || !strings.Contains(f.Failures()[0], "non-public") {
		t.Fatalf("failures = %v, want a non-public address refusal", f.Failures())
	}
}

func TestImageFetcherReusesCachedCopy(t *testing.T) {
	ts := imageServer(t, servedPNG)
	dir := t.TempDir()
	assets := filepath.Join(dir, "assets")
	first := NewImageFetcher(assets)
	first.Client = ts.Client()
	rawURL := ts.URL + "/photo.png"

	local, err := first.Fetch(context.Background(), rawURL)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}

	second := NewImageFetcher(assets)
	second.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("network disabled")
	})}
	again, err := second.Fetch(context.Background(), rawURL)
	if err != nil {
		t.Fatalf("cached fetch: %v", err)
	}
	if again != local {
		t.Fatalf("cached name = %q, want %q", again, local)
	}
	if len(second.Created()) != 0 {
		t.Fatal("a cache hit must not report a created file")
	}
}

func TestImageFetcherEnforcesSizeCap(t *testing.T) {
	ts := imageServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		big := append(append([]byte{}, tinyPNG...), bytes.Repeat([]byte{0}, 64)...)
		_, _ = w.Write(big)
	})
	dir := t.TempDir()
	f := NewImageFetcher(filepath.Join(dir, "assets"))
	f.Client = ts.Client()
	f.MaxBytes = 32

	if _, err := f.Fetch(context.Background(), ts.URL+"/big.png"); err == nil {
		t.Fatal("fetch accepted a body over the cap")
	}
	if len(f.Created()) != 0 {
		t.Fatal("oversized body must not be stored")
	}
}

func TestMarkdownWithImagesCapsPerNote(t *testing.T) {
	ts := imageServer(t, servedPNG)
	dir := t.TempDir()
	f := NewImageFetcher(filepath.Join(dir, "assets"))
	f.Client = ts.Client()

	var src strings.Builder
	for i := 0; i < remoteImageMaxPerNote+3; i++ {
		fmt.Fprintf(&src, "![i](%s/%d.png)\n\n", ts.URL, i)
	}
	if _, _, err := MarkdownWithImages(context.Background(), []byte(src.String()), f); err != nil {
		t.Fatalf("MarkdownWithImages: %v", err)
	}
	if got := len(f.Created()); got != remoteImageMaxPerNote {
		t.Fatalf("created %d files, want the per-note cap %d", got, remoteImageMaxPerNote)
	}
	if got := len(f.Failures()); got != 3 {
		t.Fatalf("failures = %d, want 3 over the cap", got)
	}
}

func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2001:4860:4860::8888", true},
		{"127.0.0.1", false},
		{"127.8.9.10", false},
		{"::1", false},
		{"10.0.0.1", false},
		{"172.16.5.4", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"fe80::1", false},
		{"fc00::1", false},
		{"100.64.0.1", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"192.0.0.10", false},
		{"198.18.0.1", false},
		{"255.255.255.255", false},
	}
	for _, c := range cases {
		if got := isPublicIP(net.ParseIP(c.ip)); got != c.want {
			t.Fatalf("isPublicIP(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
}

func TestControlPublicAddress(t *testing.T) {
	if err := controlPublicAddress("tcp", "127.0.0.1:80", nil); err == nil {
		t.Fatal("control allowed loopback")
	}
	if err := controlPublicAddress("tcp", "8.8.8.8:443", nil); err != nil {
		t.Fatalf("control refused a public address: %v", err)
	}
	if err := controlPublicAddress("tcp", "not-an-ip:80", nil); err == nil {
		t.Fatal("control allowed a non-IP address")
	}
}

func TestImageSlug(t *testing.T) {
	cases := map[string]string{
		"https://example.com/a/My Photo.PNG":   "my-photo",
		"https://example.com/":                 "image",
		"https://example.com/../../etc/passwd": "passwd",
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %s: %v", raw, err)
		}
		if got := imageSlug(u); got != want {
			t.Fatalf("imageSlug(%s) = %q, want %q", raw, got, want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestWorkerDownloadsRemoteImage proves the wiring: the artifact the worker
// writes points at a local copy, and the source note.md keeps the original URL.
func TestWorkerDownloadsRemoteImage(t *testing.T) {
	ts := imageServer(t, servedPNG)
	f := newWorkerEnv(t)
	f.w.imageClient = ts.Client()
	body := fmt.Sprintf("正文\n\n![图](%s)\n", ts.URL+"/photo.png")
	f.save(workerTestNote, 1, body)

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v; want the job", found, err)
	}
	page, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	html := string(page)
	if strings.Contains(html, ts.URL) {
		t.Fatalf("artifact still points at the remote host:\n%s", html)
	}
	if !strings.Contains(html, "src=\"assets/") || !strings.Contains(html, "-photo.png") {
		t.Fatalf("artifact does not point at the downloaded copy:\n%s", html)
	}
	dir := filepath.Dir(f.notePath(workerTestNote))
	entries, err := os.ReadDir(filepath.Join(dir, "assets"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("assets dir = %v, %v; want one downloaded file", entries, err)
	}
	if r := f.renderState(workerTestNote); r.status != "ready" {
		t.Fatalf("render row = %+v, want ready", r)
	}
	// The source keeps the URL: downloading is derived work, like index.html.
	src, err := os.ReadFile(f.notePath(workerTestNote))
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	if !strings.Contains(string(src), ts.URL) {
		t.Fatal("note.md must keep the remote URL")
	}
}
