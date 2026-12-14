package note

import "github.com/oklog/ulid/v2"

// NewID returns a new random ULID, the identity used for both notes and their
// asset directories. The id never comes from the client: it is minted here and
// written into the front matter, which is the identity of record.
func NewID() string {
	return ulid.Make().String()
}
