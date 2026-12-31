package strutil

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
)

// cloneRefMarker separates a clone directory name from its ref hash. "@"
// cannot occur in an owner or repository name, so a default-branch clone
// directory never matches cloneRefSuffix.
const cloneRefMarker = "@ref-"

// cloneRefHashLen is the number of hash bytes in the suffix (16 hex chars).
const cloneRefHashLen = 8

var cloneRefSuffix = regexp.MustCompile(cloneRefMarker + `[0-9a-f]{16}$`)

// CloneRefDir returns the directory holding the clone of ref, derived from the
// default-branch directory base. An empty ref is base itself.
func CloneRefDir(base, ref string) string {
	if ref == "" {
		return base
	}
	sum := sha256.Sum256([]byte(ref))
	return base + cloneRefMarker + hex.EncodeToString(sum[:cloneRefHashLen])
}

// TrimCloneRef undoes CloneRefDir, so that every ref of a repository keeps the
// identity of its default-branch clone.
func TrimCloneRef(path string) string {
	return cloneRefSuffix.ReplaceAllString(path, "")
}

// RepoName returns the directory name of the repository at root.
func RepoName(root string) string {
	return filepath.Base(TrimCloneRef(root))
}
