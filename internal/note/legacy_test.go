package note_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"notebook/internal/note"
)

func TestLegacyTagIDs(t *testing.T) {
	base := "---\nid: 01J\nowner: u1\ntitle: old\nrevision: 3\n---\nbody\n"

	ids, present, err := note.LegacyTagIDs([]byte(base))
	if err != nil || present || len(ids) != 0 {
		t.Fatalf("missing key: ids=%v present=%v err=%v", ids, present, err)
	}

	ids, present, err = note.LegacyTagIDs([]byte("---\nid: 01J\nowner: u1\ntagIds: null\n---\n"))
	if err != nil || present || len(ids) != 0 {
		t.Fatalf("null key: ids=%v present=%v err=%v", ids, present, err)
	}

	ids, present, err = note.LegacyTagIDs([]byte("---\nid: 01J\nowner: u1\ntagIds: [b, a, b]\n---\n"))
	if err != nil || !present || len(ids) != 3 || ids[0] != "b" || ids[1] != "a" || ids[2] != "b" {
		t.Fatalf("sequence: ids=%v present=%v err=%v", ids, present, err)
	}

	ids, present, err = note.LegacyTagIDs([]byte("---\nid: 01J\nowner: u1\ntagIds: []\n---\n"))
	if err != nil || !present || len(ids) != 0 {
		t.Fatalf("empty sequence: ids=%v present=%v err=%v", ids, present, err)
	}

	for _, raw := range []string{
		"---\nid: x\nowner: u1\ntagIds: 5\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - 123\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - true\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - null\n---\n",
		"---\nid: x\nowner: u1\ntagIds:\n  - id: 01J\n---\n",
	} {
		if _, _, err := note.LegacyTagIDs([]byte(raw)); !errors.Is(err, note.ErrInvalidFrontMatter) {
			t.Fatalf("malformed %q: err = %v, want ErrInvalidFrontMatter", raw, err)
		}
		if _, err := note.Parse([]byte(raw)); err != nil {
			t.Fatalf("Parse must ignore malformed tagIds %q: %v", raw, err)
		}
	}
}

func TestStripLegacyTagIDs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.md")
	body := "# 标题\n\n正文 --- 保持\n"
	doc := docWith(body)
	doc.Front.Revision = 7
	doc.Front.Title = "keep me"
	doc.Front.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	doc.Front.UpdatedAt = time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)
	encoded, err := note.Encode(doc)
	if err != nil {
		t.Fatal(err)
	}
	legacy := string(encoded)
	// Insert a legacy tagIds key before the closing front-matter delimiter.
	const marker = "---\n"
	idx := len(legacy) - len(marker) - len(body)
	legacy = legacy[:idx] + "tagIds: [a, b]\n" + legacy[idx:]
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	stripped, err := note.StripLegacyTagIDs(path)
	if err != nil || !stripped {
		t.Fatalf("first strip: stripped=%v err=%v", stripped, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(after, []byte("tagIds")) {
		t.Fatalf("tagIds still present:\n%s", after)
	}
	parsed, err := note.Parse(after)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Front.Revision != 7 || parsed.Front.Title != "keep me" || parsed.Body != body {
		t.Fatalf("strip changed content: %+v body=%q", parsed.Front, parsed.Body)
	}
	if _, present, err := note.LegacyTagIDs(after); err != nil || present {
		t.Fatalf("after strip: present=%v err=%v", present, err)
	}

	stripped, err = note.StripLegacyTagIDs(path)
	if err != nil || stripped {
		t.Fatalf("second strip: stripped=%v err=%v", stripped, err)
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(after) {
		t.Fatalf("second strip modified file:\n%s", again)
	}
}
