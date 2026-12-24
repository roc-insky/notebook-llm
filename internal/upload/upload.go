// Package upload holds the note file-attachment policy and the pure helpers
// that derive attachment names and Markdown links. It uses only the standard
// library so both HTTP handlers and other packages can depend on it cheaply.
package upload

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// SettingKey is the settings-table key under which an encoded Policy lives.
const SettingKey = "upload"

// DefaultMaxBytes is the default and upper bound for one uploaded file
// (100 MiB).
const DefaultMaxBytes int64 = 100 << 20

const (
	maxPolicyMB = 100
	mib         = int64(1 << 20)
)

// Policy is the live upload configuration: the allowed extensions (normalized,
// lower-case, without leading dots) and the per-file byte limit. An empty
// Extensions list disables attachment uploads.
type Policy struct {
	Extensions []string `json:"extensions"`
	MaxBytes   int64    `json:"maxBytes"`
}

// Errors returned by this package, wrapped with context where useful. Callers
// use errors.Is to classify them.
var (
	// ErrExtensions means an extension is not normalized or not 1-10 lower-case
	// ASCII letters/digits.
	ErrExtensions = errors.New("upload: invalid extension")
	// ErrMaxBytes means the per-file limit is not a whole number of MiB between
	// 1 and 100.
	ErrMaxBytes = errors.New("upload: invalid max size")
	// ErrPolicyJSON means a stored policy setting could not be decoded or
	// validated.
	ErrPolicyJSON = errors.New("upload: invalid policy")
)

// defaultExtensions is the allow-list used when no policy is stored. Keep the
// order: the admin page and tests display it verbatim.
var defaultExtensions = []string{
	"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "csv", "txt", "md",
	"zip", "rar", "7z", "tar", "gz", "mp3", "wav", "m4a", "mp4", "mov", "webm",
}

var (
	extSeparator = regexp.MustCompile(`[\s,]+`)
	extPattern   = regexp.MustCompile(`^[a-z0-9]{1,10}$`)
)

// DefaultPolicy returns the policy used when no valid setting is stored. The
// Extensions slice is a fresh copy so callers may modify it freely.
func DefaultPolicy() Policy {
	return Policy{
		Extensions: append([]string(nil), defaultExtensions...),
		MaxBytes:   DefaultMaxBytes,
	}
}

// ParseForm turns the admin form fields into a validated Policy. Extensions
// are separated by whitespace or commas, stripped of one leading dot,
// lower-cased, de-duplicated in order and checked against ^[a-z0-9]{1,10}$.
// The size field is an integer number of MiB from 1 to 100.
func ParseForm(extText, maxMBText string) (Policy, error) {
	exts, err := parseExtensions(extText)
	if err != nil {
		return Policy{}, err
	}
	mb, err := strconv.Atoi(strings.TrimSpace(maxMBText))
	if err != nil || mb < 1 || mb > maxPolicyMB {
		return Policy{}, fmt.Errorf("%w: %q", ErrMaxBytes, maxMBText)
	}
	return Policy{Extensions: exts, MaxBytes: int64(mb) << 20}, nil
}

// parseExtensions splits, normalizes, validates and de-duplicates form text.
func parseExtensions(extText string) ([]string, error) {
	parts := extSeparator.Split(strings.TrimSpace(extText), -1)
	exts := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		ext, ok := normalizeExtension(part)
		if !ok {
			continue
		}
		if !extPattern.MatchString(ext) {
			return nil, fmt.Errorf("%w: %q", ErrExtensions, strings.TrimSpace(part))
		}
		if _, dup := seen[ext]; dup {
			continue
		}
		seen[ext] = struct{}{}
		exts = append(exts, ext)
	}
	return exts, nil
}

// normalizeExtension normalizes one token: trim surrounding whitespace, remove
// one leading dot, lower-case. It reports false for empty tokens and for tokens
// made only of dots (for example a stray ".." separator), which are skipped.
// A token such as "..doc" is not skipped: after removing one dot it still
// contains characters and will be rejected by validation.
func normalizeExtension(raw string) (string, bool) {
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
	if ext == "" || strings.Trim(ext, ".") == "" {
		return "", false
	}
	return ext, true
}

// Validate checks that p is already normalized: every extension matches
// ^[a-z0-9]{1,10}$ and MaxBytes is a whole number of MiB from 1 to 100. An
// empty extension list is valid; it disables attachment uploads.
func (p Policy) Validate() error {
	for _, ext := range p.Extensions {
		if !extPattern.MatchString(ext) {
			return fmt.Errorf("%w: %q", ErrExtensions, ext)
		}
	}
	if p.MaxBytes < mib || p.MaxBytes > DefaultMaxBytes || p.MaxBytes%mib != 0 {
		return fmt.Errorf("%w: %d bytes", ErrMaxBytes, p.MaxBytes)
	}
	return nil
}

// ExtensionsText renders the extension list for the admin form, joined by
// ", ".
func (p Policy) ExtensionsText() string {
	return strings.Join(p.Extensions, ", ")
}

// Accept renders the file-input accept attribute, with a leading dot on each
// extension and joined by commas.
func (p Policy) Accept() string {
	if len(p.Extensions) == 0 {
		return ""
	}
	accept := make([]string, len(p.Extensions))
	for i, ext := range p.Extensions {
		accept[i] = "." + ext
	}
	return strings.Join(accept, ",")
}

// MaxMB returns the per-file limit rounded down to whole MiB. For a validated
// policy this is exact.
func (p Policy) MaxMB() int {
	return int(p.MaxBytes >> 20)
}

// Allows reports whether ext is in the policy. A single leading dot is ignored
// and ext is compared case-insensitively.
func (p Policy) Allows(ext string) bool {
	ext = strings.ToLower(strings.TrimPrefix(ext, "."))
	for _, allowed := range p.Extensions {
		if allowed == ext {
			return true
		}
	}
	return false
}

// Encode validates p and returns its JSON representation for storage.
func Encode(p Policy) (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("upload: encode policy: %w", err)
	}
	return string(raw), nil
}

// Decode parses a stored policy, normalizes its extensions (trim, one leading
// dot, lower-case, de-duplicate in order) and validates the result. Every
// error wraps ErrPolicyJSON.
func Decode(raw string) (Policy, error) {
	var p Policy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return Policy{}, fmt.Errorf("%w: %v", ErrPolicyJSON, err)
	}
	if p.Extensions != nil {
		exts := make([]string, 0, len(p.Extensions))
		seen := make(map[string]struct{}, len(p.Extensions))
		for _, item := range p.Extensions {
			ext, ok := normalizeExtension(item)
			if !ok {
				continue
			}
			if _, dup := seen[ext]; dup {
				continue
			}
			seen[ext] = struct{}{}
			exts = append(exts, ext)
		}
		p.Extensions = exts
	}
	if err := p.Validate(); err != nil {
		return Policy{}, fmt.Errorf("%w: %v", ErrPolicyJSON, err)
	}
	return p, nil
}

// FileExt returns the lower-cased suffix after the last dot in name. It returns
// "" when there is no suffix, when the dot is the first character (a dotfile),
// or when the dot is the final character.
func FileExt(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return strings.ToLower(name[i+1:])
}

// BaseName returns the last path element of name, treating both "/" and "\" as
// separators so Windows browser paths and "../" sequences are stripped. Each
// ASCII control character (0x00-0x1f and 0x7f) is replaced with a space and
// surrounding spaces are then trimmed.
func BaseName(name string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f {
			c = ' '
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

var markdownEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`)

// LinkMarkdown builds the Markdown link to an attachment: the visible filename
// has "\", "[" and "]" escaped, and the target is assets/<storedName>.
func LinkMarkdown(filename, storedName string) string {
	return "[" + markdownEscaper.Replace(filename) + "](assets/" + storedName + ")"
}
