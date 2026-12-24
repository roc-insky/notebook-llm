package upload

import (
	"errors"
	"reflect"
	"testing"
)

func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy()
	want := []string{"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "csv", "txt", "md",
		"zip", "rar", "7z", "tar", "gz", "mp3", "wav", "m4a", "mp4", "mov", "webm"}
	if !reflect.DeepEqual(p.Extensions, want) {
		t.Fatalf("extensions = %v, want %v", p.Extensions, want)
	}
	if p.MaxBytes != 100<<20 || p.MaxMB() != 100 {
		t.Fatalf("max = %d / %d, want 100 MiB", p.MaxBytes, p.MaxMB())
	}
	if p.ExtensionsText() != "pdf, doc, docx, xls, xlsx, ppt, pptx, csv, txt, md, zip, rar, 7z, tar, gz, mp3, wav, m4a, mp4, mov, webm" {
		t.Fatalf("extensions text = %q", p.ExtensionsText())
	}
	if p.Accept() != ".pdf,.doc,.docx,.xls,.xlsx,.ppt,.pptx,.csv,.txt,.md,.zip,.rar,.7z,.tar,.gz,.mp3,.wav,.m4a,.mp4,.mov,.webm" {
		t.Fatalf("accept = %q", p.Accept())
	}
}

func TestDefaultPolicyReturnsIndependentSlice(t *testing.T) {
	a := DefaultPolicy()
	a.Extensions[0] = "exe"
	if b := DefaultPolicy(); b.Extensions[0] != "pdf" {
		t.Fatalf("DefaultPolicy extensions aliased: got %q, want pdf", b.Extensions[0])
	}
}

func TestParseFormNormalizesExtensions(t *testing.T) {
	p, err := ParseForm(".PDF, doc\nDoc\txlsx,,..", "1")
	if err != nil {
		t.Fatalf("ParseForm: %v", err)
	}
	if want := []string{"pdf", "doc", "xlsx"}; !reflect.DeepEqual(p.Extensions, want) {
		t.Fatalf("extensions = %v, want %v", p.Extensions, want)
	}
	if p.MaxBytes != 1<<20 {
		t.Fatalf("maxBytes = %d, want 1 MiB", p.MaxBytes)
	}
}

func TestParseFormAllowsEmptyExtensions(t *testing.T) {
	p, err := ParseForm("  \n ", "100")
	if err != nil {
		t.Fatalf("ParseForm: %v", err)
	}
	if len(p.Extensions) != 0 || p.MaxBytes != 100<<20 {
		t.Fatalf("policy = %+v, want empty extensions and 100 MiB", p)
	}
}

func TestParseFormRejectsBadExtension(t *testing.T) {
	for _, in := range []string{"pdf, ..doc", "pdf, abcdefghijk", "pdf, exe/", "pdf, 文档"} {
		if _, err := ParseForm(in, "10"); !errors.Is(err, ErrExtensions) {
			t.Fatalf("ParseForm(%q) err = %v, want ErrExtensions", in, err)
		}
	}
}

func TestParseFormAcceptsTenCharExtension(t *testing.T) {
	if _, err := ParseForm("abcdefghij", "10"); err != nil {
		t.Fatalf("10-char extension rejected: %v", err)
	}
}

func TestParseFormRejectsBadMax(t *testing.T) {
	for _, in := range []string{"0", "101", "1.5", "abc", "-1", ""} {
		if _, err := ParseForm("pdf", in); !errors.Is(err, ErrMaxBytes) {
			t.Fatalf("ParseForm(max=%q) err = %v, want ErrMaxBytes", in, err)
		}
	}
	for _, in := range []string{"1", "100", " 42 "} {
		if _, err := ParseForm("pdf", in); err != nil {
			t.Fatalf("ParseForm(max=%q): %v", in, err)
		}
	}
}

func TestParseFormSkipsDotOnlyTokens(t *testing.T) {
	p, err := ParseForm(" . , .. , ... , pdf ", "1")
	if err != nil {
		t.Fatalf("ParseForm: %v", err)
	}
	if want := []string{"pdf"}; !reflect.DeepEqual(p.Extensions, want) {
		t.Fatalf("extensions = %v, want %v", p.Extensions, want)
	}
}

func TestValidate(t *testing.T) {
	valid := []Policy{
		{Extensions: []string{"pdf", "7z", "abcdefghij"}, MaxBytes: 1 << 20},
		{Extensions: nil, MaxBytes: DefaultMaxBytes},
		{Extensions: []string{}, MaxBytes: 42 << 20},
	}
	for _, p := range valid {
		if err := p.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", p, err)
		}
	}
	for _, ext := range []string{"PDF", ".pdf", "pdf,zip", "abcdefghijk", "..doc", "exe/", "文档", "", "a b"} {
		p := Policy{Extensions: []string{ext}, MaxBytes: 1 << 20}
		if err := p.Validate(); !errors.Is(err, ErrExtensions) {
			t.Fatalf("Validate(ext %q) = %v, want ErrExtensions", ext, err)
		}
	}
	for _, max := range []int64{0, -1, 1<<20 - 1, 1<<20 + 1, 101 << 20, DefaultMaxBytes + 1} {
		p := Policy{Extensions: []string{"pdf"}, MaxBytes: max}
		if err := p.Validate(); !errors.Is(err, ErrMaxBytes) {
			t.Fatalf("Validate(max %d) = %v, want ErrMaxBytes", max, err)
		}
	}
}

func TestEncodeRejectsInvalidPolicy(t *testing.T) {
	if _, err := Encode(Policy{Extensions: []string{"PDF"}, MaxBytes: 1 << 20}); !errors.Is(err, ErrExtensions) {
		t.Fatalf("Encode bad extension err = %v, want ErrExtensions", err)
	}
	if _, err := Encode(Policy{Extensions: []string{"pdf"}, MaxBytes: 0}); !errors.Is(err, ErrMaxBytes) {
		t.Fatalf("Encode bad max err = %v, want ErrMaxBytes", err)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	in := Policy{Extensions: []string{"pdf", "zip"}, MaxBytes: 1 << 20}
	raw, err := Encode(in)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	out, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
	// 解码时也归一化大写扩展名。
	out, err = Decode(`{"extensions":["PDF"],"maxBytes":1048576}`)
	if err != nil || !reflect.DeepEqual(out.Extensions, []string{"pdf"}) {
		t.Fatalf("Decode uppercase = %+v, %v", out, err)
	}
}

func TestEncodeDecodeEmptyExtensions(t *testing.T) {
	for _, in := range []Policy{
		{Extensions: []string{}, MaxBytes: 10 << 20},
		{Extensions: nil, MaxBytes: 10 << 20},
	} {
		raw, err := Encode(in)
		if err != nil {
			t.Fatalf("Encode(%+v): %v", in, err)
		}
		out, err := Decode(raw)
		if err != nil {
			t.Fatalf("Decode(%q): %v", raw, err)
		}
		if !reflect.DeepEqual(out, in) {
			t.Fatalf("round trip = %+v, want %+v", out, in)
		}
	}
}

func TestDecodeNormalizesExtensions(t *testing.T) {
	out, err := Decode(`{"extensions":[" .PDF ","pdf","DOC"],"maxBytes":1048576}`)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if want := []string{"pdf", "doc"}; !reflect.DeepEqual(out.Extensions, want) {
		t.Fatalf("extensions = %v, want %v", out.Extensions, want)
	}
}

func TestDecodeRejectsBadJSON(t *testing.T) {
	for _, raw := range []string{
		"not json",
		`{"extensions":["pdf"],"maxBytes":0}`,
		`{"extensions":["pdf"],"maxBytes":1048577}`,
		`{"extensions":["pdf"],"maxBytes":201326592}`,
		`{"extensions":["..doc"],"maxBytes":1048576}`,
	} {
		if _, err := Decode(raw); !errors.Is(err, ErrPolicyJSON) {
			t.Fatalf("Decode(%q) err = %v, want ErrPolicyJSON", raw, err)
		}
	}
}

func TestAllows(t *testing.T) {
	p := Policy{Extensions: []string{"pdf", "doc"}, MaxBytes: 1 << 20}
	if !p.Allows("PDF") || !p.Allows(".doc") || p.Allows("exe") || p.Allows("") {
		t.Fatalf("Allows behaviour wrong for policy %+v", p)
	}
}

func TestFileExt(t *testing.T) {
	cases := map[string]string{
		"季度报告.PDF":       "pdf",
		"archive.tar.gz": "gz",
		"README":         "",
		".bashrc":        "",
		"a.":             "",
		"x/报告.docx":      "docx",
	}
	for name, want := range cases {
		if got := FileExt(name); got != want {
			t.Fatalf("FileExt(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestBaseName(t *testing.T) {
	cases := map[string]string{
		`C:\fakepath\季度报告.pdf`: "季度报告.pdf",
		"../../evil.png":       "evil.png",
		"plain.txt":            "plain.txt",
		"":                     "",
	}
	for name, want := range cases {
		if got := BaseName(name); got != want {
			t.Fatalf("BaseName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestBaseNameStripsControlCharacters(t *testing.T) {
	cases := map[string]string{
		"C:\\fakepath\\..\\季度\x00报告.pdf": "季度 报告.pdf",
		"\x01  quarterly.pdf \x7f":       "quarterly.pdf",
		"line\nbreak\tname.txt":          "line break name.txt",
		"\x00\x1f\x7f":                   "",
		"  padded.pdf  ":                 "padded.pdf",
	}
	for name, want := range cases {
		if got := BaseName(name); got != want {
			t.Fatalf("BaseName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestLinkMarkdown(t *testing.T) {
	got := LinkMarkdown(`季度[1]\报告.pdf`, "3f2a9c-季度.pdf")
	want := `[季度\[1\]\\报告.pdf](assets/3f2a9c-季度.pdf)`
	if got != want {
		t.Fatalf("LinkMarkdown = %q, want %q", got, want)
	}
}

func TestBaseNameThenLinkMarkdown(t *testing.T) {
	got := LinkMarkdown(BaseName("C:\\fakepath\\..\\季度\x00[1]报告.pdf"), "3f2a9c.pdf")
	want := `[季度 \[1\]报告.pdf](assets/3f2a9c.pdf)`
	if got != want {
		t.Fatalf("LinkMarkdown(BaseName(...)) = %q, want %q", got, want)
	}
}
