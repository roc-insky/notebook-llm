package note_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"notebook/internal/note"
)

const testID = "01J2K3M4N5P6Q7R8S9T0V1W2X3"

// docWith builds a complete document whose only varying part is the body.
func docWith(body string) note.Doc {
	created := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	return note.Doc{
		Front: note.Front{
			ID:        testID,
			Title:     "标题",
			Owner:     "u1",
			CreatedAt: created,
			UpdatedAt: created.Add(time.Hour),
			Revision:  1,
		},
		Body: body,
	}
}

func mustEncode(t *testing.T, d note.Doc) []byte {
	t.Helper()
	b, err := note.Encode(d)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return b
}

func TestRoundTripKeepsTitleVerbatim(t *testing.T) {
	in := note.Doc{Front: note.Front{ID: "01J", Title: "设计: \"a/b\" 🎯", Owner: "u1", Revision: 3},
		Body: "# 你好\n\n\x60\x60\x60mermaid\ngraph LR; A-->B\n\x60\x60\x60\n"}
	b, err := note.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := note.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if out.Front.Title != in.Front.Title || out.Body != in.Body {
		t.Fatalf("title %q body %q", out.Front.Title, out.Body)
	}
}

func TestEncodeForcesDoubleQuotedTitle(t *testing.T) {
	b := mustEncode(t, note.Doc{Front: note.Front{ID: "01J", Title: "设计: \"a/b\" 🎯", Owner: "u1"}})
	var line string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "title:") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no title line in:\n%s", b)
	}
	if !strings.HasPrefix(line, "title: \"") || !strings.HasSuffix(line, "\"") {
		t.Fatalf("title not double quoted: %s", line)
	}
	if !strings.Contains(line, "\\\"") {
		t.Fatalf("inner quotes not escaped: %s", line)
	}
	// yaml.v3 escapes astral-plane runes (emoji) but keeps BMP text such as CJK
	// literal, so titles stay greppable. The emoji itself is covered by the
	// verbatim round-trip test above.
	if !strings.Contains(line, "设计") {
		t.Fatalf("title escaped CJK text: %s", line)
	}
}

func TestEncodeUsesContractKeys(t *testing.T) {
	del := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	d := docWith("x")
	d.Front.DeletedAt = &del
	b := mustEncode(t, d)
	for _, key := range []string{"id:", "title:", "owner:", "createdAt:", "updatedAt:", "revision:", "deletedAt:"} {
		if !bytes.Contains(b, []byte("\n"+key+" ")) && !bytes.HasPrefix(b, []byte(key+" ")) {
			t.Errorf("missing key %q in:\n%s", key, b)
		}
	}
	for _, snake := range []string{"created_at:", "updated_at:", "deleted_at:"} {
		if bytes.Contains(b, []byte(snake)) {
			t.Errorf("snake_case key %q emitted:\n%s", snake, b)
		}
	}

	// deletedAt is written explicitly even when the note is not deleted.
	notDeleted := mustEncode(t, docWith("x"))
	if !bytes.Contains(notDeleted, []byte("\ndeletedAt: null\n")) {
		t.Errorf("nil deletedAt not written as null:\n%s", notDeleted)
	}
}

func TestTimesAreRFC3339UTC(t *testing.T) {
	shanghai := time.FixedZone("CST", 8*60*60)
	created := time.Date(2026, 12, 14, 9, 0, 0, 0, shanghai)
	updated := created.Add(90 * time.Minute)
	del := created.Add(2 * time.Hour)
	d := note.Doc{Front: note.Front{ID: "01J", Owner: "u1", CreatedAt: created, UpdatedAt: updated, DeletedAt: &del}}
	b := mustEncode(t, d)
	if !bytes.Contains(b, []byte("createdAt: 2026-12-14T01:00:00Z")) {
		t.Fatalf("createdAt not normalized to UTC:\n%s", b)
	}
	out, err := note.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if out.Front.CreatedAt.Location() != time.UTC || !out.Front.CreatedAt.Equal(created) {
		t.Fatalf("createdAt = %v (%v)", out.Front.CreatedAt, out.Front.CreatedAt.Location())
	}
	if out.Front.UpdatedAt.Location() != time.UTC || !out.Front.UpdatedAt.Equal(updated) {
		t.Fatalf("updatedAt = %v", out.Front.UpdatedAt)
	}
	if out.Front.DeletedAt == nil || !out.Front.DeletedAt.Equal(del) || out.Front.DeletedAt.Location() != time.UTC {
		t.Fatalf("deletedAt = %v", out.Front.DeletedAt)
	}
}

func TestSubSecondPrecisionRoundTrips(t *testing.T) {
	d := docWith("x")
	d.Front.UpdatedAt = time.Date(2026, 12, 14, 10, 12, 0, 123456789, time.UTC)
	out, err := note.Parse(mustEncode(t, d))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Front.UpdatedAt.Equal(d.Front.UpdatedAt) {
		t.Fatalf("updatedAt = %v, want %v", out.Front.UpdatedAt, d.Front.UpdatedAt)
	}
}

func TestDeletedAtWrittenAsNullAndSetRoundTrips(t *testing.T) {
	// The spec shows deletedAt: null explicitly, even for live notes.
	b := mustEncode(t, docWith("x"))
	if !bytes.Contains(b, []byte("\ndeletedAt: null\n")) {
		t.Fatalf("nil deletedAt not written as null:\n%s", b)
	}
	out, err := note.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if out.Front.DeletedAt != nil {
		t.Fatalf("deletedAt = %v, want nil", out.Front.DeletedAt)
	}

	// Parse must accept both an explicit null and an absent key.
	for _, in := range []string{
		"---\nid: 01J\nowner: u1\ndeletedAt: null\n---\n",
		"---\nid: 01J\nowner: u1\n---\n",
	} {
		d, err := note.Parse([]byte(in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if d.Front.DeletedAt != nil {
			t.Fatalf("%q: deletedAt = %v, want nil", in, d.Front.DeletedAt)
		}
	}

	del := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	d := docWith("x")
	d.Front.DeletedAt = &del
	withDel := mustEncode(t, d)
	if !bytes.Contains(withDel, []byte("deletedAt: 2026-12-15T08:00:00Z")) {
		t.Fatalf("deletedAt missing:\n%s", withDel)
	}
	out, err = note.Parse(withDel)
	if err != nil {
		t.Fatal(err)
	}
	if out.Front.DeletedAt == nil || !out.Front.DeletedAt.Equal(del) {
		t.Fatalf("deletedAt = %v, want %v", out.Front.DeletedAt, del)
	}
}

func TestTagFrontMatter(t *testing.T) {
	// Legacy documents without tagIds keep parsing and never gain a tagIds key
	// merely by being re-encoded.
	for _, raw := range []string{
		"---\nid: 01J\nowner: u1\ntitle: old\nrevision: 2\n---\nlegacy body\n",
		"---\nid: 01J\nowner: u1\ntitle: old\ntagIds: null\n---\nlegacy body\n",
	} {
		d, err := note.Parse([]byte(raw))
		if err != nil {
			t.Fatalf("legacy parse: %v", err)
		}
		if len(d.Front.TagIDs) != 0 {
			t.Fatalf("legacy tagIds = %v, want empty", d.Front.TagIDs)
		}
		encoded := mustEncode(t, d)
		if bytes.Contains(encoded, []byte("tagIds")) {
			t.Fatalf("legacy document gained tagIds:\n%s", encoded)
		}
	}

	// Two IDs round-trip in order and leave the body byte-for-byte intact.
	body := "# 标题\n\n正文 --- 保持\n"
	ids := []string{testID, "01J2K3M4N5P6Q7R8S9T0V1W2X4"}
	in := docWith(body)
	in.Front.TagIDs = ids
	b := mustEncode(t, in)
	if !bytes.Contains(b, []byte("tagIds:")) {
		t.Fatalf("missing tagIds key:\n%s", b)
	}
	for _, id := range ids {
		if !bytes.Contains(b, []byte(id)) {
			t.Fatalf("missing tag id %q in:\n%s", id, b)
		}
	}
	out, err := note.Parse(b)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !slices.Equal(out.Front.TagIDs, ids) {
		t.Fatalf("tagIds = %v, want %v", out.Front.TagIDs, ids)
	}
	if out.Body != body {
		t.Fatalf("body = %q, want %q", out.Body, body)
	}

	for _, raw := range []string{
		"---\nid: x\nowner: u1\ntagIds: 01J\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - id: 01J\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - 123\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - true\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - null\n---\n",
	} {
		if _, err := note.Parse([]byte(raw)); !errors.Is(err, note.ErrInvalidFrontMatter) {
			t.Fatalf("malformed tagIds %q: err = %v, want ErrInvalidFrontMatter", raw, err)
		}
	}
}

func TestBodySeparatorLinesArePreserved(t *testing.T) {
	bodies := []string{
		"a\n---\nb\n",
		"---\nnot front matter\n---\n",
		"\n---\n",
		"text\n\n---\nmore\n",
		"",
	}
	for _, body := range bodies {
		b := mustEncode(t, docWith(body))
		out, err := note.Parse(b)
		if err != nil {
			t.Fatalf("body %q: %v", body, err)
		}
		if out.Body != body {
			t.Errorf("body = %q, want %q", out.Body, body)
		}
	}
}

func TestParseAcceptsFileEndingAfterBody(t *testing.T) {
	raw := "---\nid: 01J\nowner: u1\ntitle: t\n---\nno trailing newline"
	d, err := note.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if d.Body != "no trailing newline" {
		t.Fatalf("body = %q", d.Body)
	}
	d, err = note.Parse([]byte("---\nid: 01J\nowner: u1\n---"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Body != "" {
		t.Fatalf("body = %q, want empty", d.Body)
	}
}

func TestEncodeParseEncodeIsIdempotent(t *testing.T) {
	del := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	docs := []note.Doc{
		docWith(""),
		docWith("plain body\n"),
		docWith("---\nseparator in body\n---\n"),
	}
	d := docWith("deleted\n")
	d.Front.DeletedAt = &del
	docs = append(docs, d)
	d = docWith("tricky")
	d.Front.Title = "设计: \"a/b\" 🎯\n second line"
	docs = append(docs, d)

	for i, in := range docs {
		first := mustEncode(t, in)
		parsed, err := note.Parse(first)
		if err != nil {
			t.Fatalf("doc %d: %v", i, err)
		}
		second := mustEncode(t, parsed)
		if !bytes.Equal(first, second) {
			t.Errorf("doc %d not idempotent:\nfirst:\n%s\nsecond:\n%s", i, first, second)
		}
	}
}

func TestParseRejectsMalformedInput(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want error
	}{
		{"missing front matter", "# just markdown\n", note.ErrMissingFrontMatter},
		{"missing closing delimiter", "---\nid: x\nowner: y\n", note.ErrMissingFrontMatter},
		{"immediately repeated block", "---\n---\nid: x\nowner: y\n---\nbody", note.ErrDuplicateFrontMatter},
		{"unparseable yaml", "---\nid: [unclosed\nowner: y\n---\nbody", note.ErrInvalidFrontMatter},
		{"duplicate key", "---\nid: x\nid: y\nowner: u1\n---\n", note.ErrInvalidFrontMatter},
		{"empty block", "---\n\n---\nbody", note.ErrInvalidFrontMatter},
		{"missing id", "---\nowner: u1\n---\nbody", note.ErrInvalidFrontMatter},
		{"missing owner", "---\nid: x\n---\nbody", note.ErrInvalidFrontMatter},
		{"bad createdAt", "---\nid: x\nowner: u1\ncreatedAt: yesterday\n---\n", note.ErrInvalidFrontMatter},
		{"bad deletedAt", "---\nid: x\nowner: u1\ndeletedAt: soon\n---\n", note.ErrInvalidFrontMatter},
		{"title is a sequence", "---\nid: x\nowner: u1\ntitle: [a]\n---\n", note.ErrInvalidFrontMatter},
		{"revision is not an int", "---\nid: x\nowner: u1\nrevision: many\n---\n", note.ErrInvalidFrontMatter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := note.Parse([]byte(tc.in))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParseIgnoresUnknownKeys(t *testing.T) {
	in := "---\nid: 01J\nowner: u1\nfuture_key: whatever\nrevision: 2\n---\nbody"
	d, err := note.Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if d.Front.Revision != 2 || d.Front.ID != "01J" {
		t.Fatalf("front = %+v", d.Front)
	}
}

func TestParseRejectsBodyOverLimit(t *testing.T) {
	front := "---\nid: 01J\nowner: u1\n---\n"
	exact := front + strings.Repeat("a", note.MaxBodyBytes)
	if _, err := note.Parse([]byte(exact)); err != nil {
		t.Fatalf("body at limit rejected: %v", err)
	}
	over := front + strings.Repeat("a", note.MaxBodyBytes+1)
	_, err := note.Parse([]byte(over))
	if !errors.Is(err, note.ErrBodyTooLarge) {
		t.Fatalf("err = %v, want ErrBodyTooLarge", err)
	}
}

func TestReadParsesAndWrapsPathErrors(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "note.md")
	want := docWith("body\n")
	if _, err := note.WriteAtomic(p, want); err != nil {
		t.Fatal(err)
	}
	got, err := note.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Front.ID != want.Front.ID || got.Front.Title != want.Front.Title || got.Body != want.Body {
		t.Fatalf("got %+v", got)
	}

	_, err = note.Read(filepath.Join(dir, "missing.md"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	var pe *os.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *os.PathError in chain", err)
	}
}
