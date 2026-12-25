package note

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// LegacyTagIDs reads the retired tagIds front-matter key from b using the old
// rules: a missing key or an explicit null means no legacy tags, a sequence of
// strings is returned, and anything else is ErrInvalidFrontMatter. present is
// true only when a legacy sequence was found.
func LegacyTagIDs(b []byte) (ids []string, present bool, err error) {
	block, _, err := splitFrontMatter(b)
	if err != nil {
		return nil, false, err
	}
	var raw struct {
		TagIDs tagIDList `yaml:"tagIds"`
	}
	if err := yaml.Unmarshal(block, &raw); err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrInvalidFrontMatter, err)
	}
	if raw.TagIDs == nil {
		return nil, false, nil
	}
	return []string(raw.TagIDs), true, nil
}

// StripLegacyTagIDs rewrites path without its tagIds key when one is present,
// preserving the revision, title and body. It reports whether a rewrite was
// needed.
func StripLegacyTagIDs(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	_, present, err := LegacyTagIDs(raw)
	if err != nil {
		return false, err
	}
	if !present {
		return false, nil
	}
	doc, err := Parse(raw)
	if err != nil {
		return false, err
	}
	if _, err := WriteAtomic(path, doc); err != nil {
		return false, err
	}
	return true, nil
}

// tagIDList decodes the retired tagIds front-matter key. Only a sequence of
// scalar IDs is accepted; a missing key or an explicit null means no tags.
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
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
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
