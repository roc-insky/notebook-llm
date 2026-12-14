package mdtext_test

import (
	"strings"
	"testing"

	"notebook/internal/mdtext"
)

func TestPlainKeepsVisibleTextOnly(t *testing.T) {
	src := "# 标题\n\n正文 with **bold**, `code` and [a link](https://example.com).\n\n- item one\n- item two\n\n| A | B |\n|---|---|\n| c1 | c2 |\n\n```go\nfmt.Println(hi)\n```\n\n<div>html</div>\n"
	got := mdtext.Plain(src)
	for _, want := range []string{"标题", "正文 with bold, code and a link.", "item one", "item two", "c1", "c2", "fmt.Println(hi)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("Plain() = %q, missing %q", got, want)
		}
	}
	for _, unwanted := range []string{"**", "```", "<div>", "](", "# 标题"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("Plain() = %q, contains %q", got, unwanted)
		}
	}
}

func TestPlainEmpty(t *testing.T) {
	if got := mdtext.Plain(""); got != "" {
		t.Fatalf("Plain empty = %q", got)
	}
	if got := mdtext.Plain("<div>only html</div>"); got != "" {
		t.Fatalf("Plain html = %q", got)
	}
}

func TestHasMermaid(t *testing.T) {
	bt := string(rune(96))
	fence := bt + bt + bt
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"plain fence", fence + "mermaid\ngraph TD;\n" + fence, true},
		{"tilde fence", "~~~MERMAID\ngraph TD;\n~~~", true},
		{"attribute form", fence + "{mermaid}\ngraph TD;\n" + fence, true},
		{"dot form", fence + "{.mermaid}\ngraph TD;\n" + fence, true},
		{"inside code block", fence + "text\n" + fence + "mermaid\n" + fence + "\n", false},
		{"other language", fence + "go\nfmt.Println()\n" + fence, false},
		{"inline code", bt + "mermaid" + bt, false},
		{"none", "hello", false},
	}
	for _, tc := range cases {
		if got := mdtext.HasMermaid(tc.src); got != tc.want {
			t.Errorf("%s: HasMermaid() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
