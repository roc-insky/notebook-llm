package render

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"strings"

	"golang.org/x/net/html"

	"notebook/internal/note"
)

// ErrArtifactStale reports that index.html is not a regular, marked artifact
// for the current note. Callers must not fall back to serving the file.
var ErrArtifactStale = errors.New("render: artifact does not match the current note")

const (
	artifactMarkerPrefix = "<!--notebook-artifact:1 sha256="
	artifactMarkerSuffix = " -->\n"
)

// artifactMarker returns the fixed first line of a verified artifact. The
// digest covers Owner, ID, title and body in that order, each prefixed with an
// 8-byte big-endian length so field boundaries cannot be rearranged. Tags,
// revisions and timestamps are deliberately absent: changing only those must
// not take a note's page offline.
func artifactMarker(doc note.Doc) []byte {
	h := sha256.New()
	var length [8]byte
	for _, field := range []string{doc.Front.Owner, doc.Front.ID, doc.Front.Title, doc.Body} {
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		h.Write(length[:])
		h.Write([]byte(field))
	}
	digest := hex.EncodeToString(h.Sum(nil))
	return []byte(artifactMarkerPrefix + digest + artifactMarkerSuffix)
}

// MarkArtifact prepends the current-note marker to a rendered page. The result
// is the complete index.html bytes and must be published atomically.
func MarkArtifact(page []byte, doc note.Doc) []byte {
	marker := artifactMarker(doc)
	marked := make([]byte, 0, len(marker)+len(page))
	marked = append(marked, marker...)
	marked = append(marked, page...)
	return marked
}

// OpenCurrentArtifact opens path and verifies that it is the regular artifact
// published for doc. On success the returned handle is positioned at offset
// zero so the same verified inode can be streamed. On any error it is closed
// and nil is returned.
func OpenCurrentArtifact(path string, doc note.Doc) (*os.File, error) {
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !linkInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrArtifactStale, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linkInfo, info) {
		f.Close()
		return nil, fmt.Errorf("%w: %s changed while opening", ErrArtifactStale, path)
	}
	if err := verifyArtifactMarker(f, doc); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func verifyArtifactMarker(f *os.File, doc note.Doc) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	want := artifactMarker(doc)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(f, got); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: missing marker", ErrArtifactStale)
		}
		return err
	}
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return fmt.Errorf("%w: marker does not match the current title and body", ErrArtifactStale)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return nil
}

// ArtifactAssetNames returns the canonical asset names relative to the note's
// assets/ directory that the artifact references as images or links. Only
// normalized relative paths under assets/ in their canonical URL spelling are
// accepted; external URLs, aliases and non-resource elements are ignored. The
// handle is left at offset zero.
func ArtifactAssetNames(f *os.File) (map[string]struct{}, error) {
	if f == nil {
		return nil, errors.New("render: nil artifact handle")
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: artifact is not a regular file", ErrArtifactStale)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	defer func() { _, _ = f.Seek(0, io.SeekStart) }()

	root, err := html.Parse(f)
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{})
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			var attr string
			switch strings.ToLower(n.Data) {
			case "img":
				attr = nodeAttr(n, "src")
			case "a":
				attr = nodeAttr(n, "href")
			}
			if attr != "" {
				if name, ok := canonicalAssetName(attr); ok {
					names[name] = struct{}{}
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return names, nil
}

func nodeAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Namespace == "" && strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

// canonicalAssetName accepts only a normalized relative assets/ path in its
// canonical URL spelling. Query strings, fragments, backslashes and any
// alternate spelling (dot segments, doubled slashes, leading slash, or
// percent-encoded characters that would not be encoded canonically) are
// rejected rather than folded to the same file.
func canonicalAssetName(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "assets/") || strings.ContainsAny(raw, "?#\\\x00") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "assets/") {
		return "", false
	}
	if raw != (&url.URL{Path: u.Path}).EscapedPath() {
		return "", false
	}
	name := strings.TrimPrefix(u.Path, "assets/")
	if name == "" || !fs.ValidPath(name) || path.Clean(name) != name {
		return "", false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "", false
		}
	}
	return name, true
}
