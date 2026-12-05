package gitutil

import (
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidGitRef marks a caller-supplied git ref that git would parse as an
// option rather than a positional ref.
var ErrInvalidGitRef = errors.New("git ref must not start with '-'")

// ValidateRefs rejects caller-supplied git refs that begin with '-'. Empty
// refs are valid: callers use them to select their documented default ref.
func ValidateRefs(refs ...string) error {
	for _, ref := range refs {
		if strings.HasPrefix(ref, "-") {
			return fmt.Errorf("%w: %q", ErrInvalidGitRef, ref)
		}
	}
	return nil
}
