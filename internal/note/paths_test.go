package note_test

import (
	"testing"

	"notebook/internal/note"
)

func TestNotePathRejectsTraversal(t *testing.T) {
	if _, err := note.NoteDir("/d", "u1", "../u2/n1"); err == nil {
		t.Fatal("want error")
	}
	p, err := note.NoteDir("/d", "u1", "01J2K3M4N5P6Q7R8S9T0V1W2X3")
	if err != nil || p != "/d/notes/u1/01J2K3M4N5P6Q7R8S9T0V1W2X3" {
		t.Fatalf("%s %v", p, err)
	}
}

func TestNoteDirRejectsUserTraversal(t *testing.T) {
	const id = "01J2K3M4N5P6Q7R8S9T0V1W2X3"
	for _, user := range []string{"", ".", "..", "../u2", "u1/../u2", "u1/n2", "u1\\n2"} {
		if p, err := note.NoteDir("/d", user, id); err == nil {
			t.Fatalf("user %q: want error, got %q", user, p)
		}
	}
}

func TestValidULID(t *testing.T) {
	valid := []string{
		"01J2K3M4N5P6Q7R8S9T0V1W2X3",
		"01j2k3m4n5p6q7r8s9t0v1w2x3",
		"7ZZZZZZZZZZZZZZZZZZZZZZZZZ",
	}
	for _, s := range valid {
		if !note.ValidULID(s) {
			t.Errorf("ValidULID(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"",
		"01J2K3M4N5P6Q7R8S9T0V1W2X",   // 25 chars
		"01J2K3M4N5P6Q7R8S9T0V1W2X33", // 27 chars
		"01J2K3M4N5P6Q7R8S9T0V1W2XI",  // I is not Crockford base32
		"01J2K3M4N5P6Q7R8S9T0V1W2XU",  // U is not Crockford base32
		"01J2K3M4N5P6Q7R8S9T0V1W2X!",
		"01J2K3M4N5P6Q7R8S9T0V1W2ß", // 26 bytes; ß folds to "SS" but is not ASCII
		"../../../../../../../../../../",
	}
	for _, s := range invalid {
		if note.ValidULID(s) {
			t.Errorf("ValidULID(%q) = true, want false", s)
		}
	}
}
