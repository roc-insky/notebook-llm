package note

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// MaxBodyBytes is the largest body Parse accepts, in bytes (2 MiB).
const MaxBodyBytes = 2 << 20

// Errors returned by Parse, wrapped with context. Callers use errors.Is.
var (
	// ErrMissingFrontMatter means the document does not open with a "---" line
	// followed by a matching closing "---" line.
	ErrMissingFrontMatter = errors.New("note: missing front matter")
	// ErrDuplicateFrontMatter means the opening delimiter is immediately
	// followed by another delimiter: an empty, repeated block.
	ErrDuplicateFrontMatter = errors.New("note: duplicate front matter")
	// ErrInvalidFrontMatter covers unparseable YAML and missing required
	// fields (id and owner must be non-empty).
	ErrInvalidFrontMatter = errors.New("note: invalid front matter")
	// ErrBodyTooLarge means the body exceeds MaxBodyBytes.
	ErrBodyTooLarge = errors.New("note: body too large")
)

const (
	frontDelimiter = "---"
	// yamlTimeLayout is RFC3339 with optional fractional seconds. Parsing uses
	// time.RFC3339, which accepts the fraction as well.
	yamlTimeLayout = time.RFC3339Nano
)

// Front is the front-matter of a note: the single source of truth for its
// identity, ownership and revision.
type Front struct {
	ID        string     `yaml:"id"`
	Title     string     `yaml:"title"`
	Owner     string     `yaml:"owner"`
	CreatedAt time.Time  `yaml:"createdAt"`
	UpdatedAt time.Time  `yaml:"updatedAt"`
	Revision  int        `yaml:"revision"`
	DeletedAt *time.Time `yaml:"deletedAt"`
	TagIDs    []string   `yaml:"tagIds"`
}

// Doc is a note: its front-matter plus the body bytes as stored.
type Doc struct {
	Front Front
	Body  string
}

// rawFront mirrors Front with times kept as strings, so the codec controls
// parsing and never depends on yaml's implicit timestamp handling.
type rawFront struct {
	ID        string    `yaml:"id"`
	Title     string    `yaml:"title"`
	Owner     string    `yaml:"owner"`
	CreatedAt string    `yaml:"createdAt"`
	UpdatedAt string    `yaml:"updatedAt"`
	Revision  int       `yaml:"revision"`
	DeletedAt *string   `yaml:"deletedAt"`
	TagIDs    tagIDList `yaml:"tagIds"`
}

// tagIDList decodes the optional tagIds front-matter key. Only a sequence of
// scalar IDs is accepted; a missing key or an explicit null means no tags.
// Whether an ID exists or belongs to the note's owner is a store concern.
type tagIDList []string

func (ids *tagIDList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			*ids = nil
			return nil
		}
		return fmt.Errorf("%w: tagIds must be a sequence", ErrInvalidFrontMatter)
	case yaml.SequenceNode:
		out := make(tagIDList, 0, len(node.Content))
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
				return fmt.Errorf("%w: tagIds entries must be strings", ErrInvalidFrontMatter)
			}
			out = append(out, item.Value)
		}
		*ids = out
		return nil
	default:
		return fmt.Errorf("%w: tagIds must be a sequence", ErrInvalidFrontMatter)
	}
}

// Encode renders d as a note.md file: a "---" line, the YAML front matter, a
// closing "---" line and the body verbatim. No trailing separator is added.
// Times are written in UTC; the zero time is written as 0001-01-01T00:00:00Z.
func Encode(d Doc) ([]byte, error) {
	front, err := encodeFront(d.Front)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(len(front) + len(d.Body) + 2*len(frontDelimiter) + 2)
	buf.WriteString(frontDelimiter)
	buf.WriteByte('\n')
	buf.Write(front)
	buf.WriteString(frontDelimiter)
	buf.WriteByte('\n')
	buf.WriteString(d.Body)
	return buf.Bytes(), nil
}

func encodeFront(f Front) ([]byte, error) {
	f = normalizeFront(f)

	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	add := func(key string, value *yaml.Node) {
		root.Content = append(root.Content, &yaml.Node{
			Kind: yaml.ScalarNode, Tag: "!!str", Value: key,
		}, value)
	}
	add("id", stringNode(f.ID))
	// DoubleQuotedStyle is forced rather than inferred so titles containing
	// quotes, colons, slashes, CJK or emoji survive an Encode/Parse cycle
	// byte-identically.
	add("title", &yaml.Node{
		Kind: yaml.ScalarNode, Tag: "!!str", Value: f.Title, Style: yaml.DoubleQuotedStyle,
	})
	add("owner", stringNode(f.Owner))
	add("createdAt", timeNode(f.CreatedAt))
	add("updatedAt", timeNode(f.UpdatedAt))
	add("revision", &yaml.Node{
		Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(f.Revision),
	})
	// The spec's on-disk shape always shows deletedAt, with null for a live
	// note, so emit it unconditionally instead of omitting it.
	if f.DeletedAt != nil {
		add("deletedAt", timeNode(*f.DeletedAt))
	} else {
		add("deletedAt", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"})
	}
	// Older files have no tagIds key. Omit it when there are no tags so
	// re-encoding such a file does not change its front matter.
	if len(f.TagIDs) > 0 {
		tags := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, id := range f.TagIDs {
			tags.Content = append(tags.Content, stringNode(id))
		}
		add("tagIds", tags)
	}

	b, err := yaml.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("note: encode front matter: %w", err)
	}
	return b, nil
}

func stringNode(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

func timeNode(t time.Time) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!timestamp", Value: t.UTC().Format(yamlTimeLayout)}
}

// normalizeFront strips monotonic clock readings and locations so the returned
// Doc holds exactly the values the file holds.
func normalizeFront(f Front) Front {
	f.CreatedAt = f.CreatedAt.UTC()
	f.UpdatedAt = f.UpdatedAt.UTC()
	if f.DeletedAt != nil {
		deleted := f.DeletedAt.UTC()
		f.DeletedAt = &deleted
	}
	return f
}

// Parse decodes a note.md file. It rejects a missing or repeated front-matter
// block, unparseable YAML, an empty id or owner, and a body over MaxBodyBytes.
func Parse(b []byte) (Doc, error) {
	block, body, err := splitFrontMatter(b)
	if err != nil {
		return Doc{}, err
	}
	if len(body) > MaxBodyBytes {
		return Doc{}, fmt.Errorf("%w: %d bytes (limit %d)", ErrBodyTooLarge, len(body), MaxBodyBytes)
	}

	var raw rawFront
	if err := yaml.Unmarshal(block, &raw); err != nil {
		return Doc{}, fmt.Errorf("%w: %v", ErrInvalidFrontMatter, err)
	}
	front, err := raw.front()
	if err != nil {
		return Doc{}, err
	}
	if front.ID == "" {
		return Doc{}, fmt.Errorf("%w: empty id", ErrInvalidFrontMatter)
	}
	if front.Owner == "" {
		return Doc{}, fmt.Errorf("%w: empty owner", ErrInvalidFrontMatter)
	}
	return Doc{Front: front, Body: string(body)}, nil
}

func (raw rawFront) front() (Front, error) {
	created, err := parseTime("createdAt", raw.CreatedAt)
	if err != nil {
		return Front{}, err
	}
	updated, err := parseTime("updatedAt", raw.UpdatedAt)
	if err != nil {
		return Front{}, err
	}
	var deleted *time.Time
	if raw.DeletedAt != nil && *raw.DeletedAt != "" {
		t, err := parseTime("deletedAt", *raw.DeletedAt)
		if err != nil {
			return Front{}, err
		}
		deleted = &t
	}
	return Front{
		ID:        raw.ID,
		Title:     raw.Title,
		Owner:     raw.Owner,
		CreatedAt: created,
		UpdatedAt: updated,
		Revision:  raw.Revision,
		DeletedAt: deleted,
		TagIDs:    []string(raw.TagIDs),
	}, nil
}

func parseTime(field, value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: bad %s %q", ErrInvalidFrontMatter, field, value)
	}
	return t.UTC(), nil
}

// splitFrontMatter returns the YAML bytes between the delimiters and the body
// starting immediately after the closing delimiter line.
func splitFrontMatter(b []byte) (block, body []byte, err error) {
	openEnd := lineEnd(b)
	if openEnd == 0 || !isDelimiterLine(b[:openEnd]) {
		return nil, nil, fmt.Errorf("%w: document must start with %q", ErrMissingFrontMatter, frontDelimiter)
	}
	rest := b[openEnd:]

	// Two delimiters in a row delimit an empty block. That is never produced by
	// Encode and usually means a double-encoded header, so reject it instead of
	// guessing which block carries the metadata.
	if next := lineEnd(rest); next > 0 && isDelimiterLine(rest[:next]) {
		return nil, nil, fmt.Errorf("%w: empty front matter block", ErrDuplicateFrontMatter)
	}

	for off := 0; off < len(rest); {
		end := off + lineEnd(rest[off:])
		if isDelimiterLine(rest[off:end]) {
			return rest[:off], rest[end:], nil
		}
		off = end
	}
	return nil, nil, fmt.Errorf("%w: no closing %q line", ErrMissingFrontMatter, frontDelimiter)
}

// lineEnd returns the index just past the next newline, or len(b).
func lineEnd(b []byte) int {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return i + 1
	}
	return len(b)
}

// isDelimiterLine reports whether line is exactly "---", tolerating a trailing
// carriage return so CRLF files can still be read.
func isDelimiterLine(line []byte) bool {
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return bytes.Equal(line, []byte(frontDelimiter))
}

// Read reads and parses the note at path. Filesystem errors are returned in
// the chain so errors.Is(err, fs.ErrNotExist) and errors.As(*os.PathError)
// keep working.
func Read(path string) (Doc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Doc{}, fmt.Errorf("note: read %s: %w", path, err)
	}
	d, err := Parse(b)
	if err != nil {
		return Doc{}, fmt.Errorf("note: read %s: %w", path, err)
	}
	return d, nil
}
