package goutil

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/strutil"
)

// A root-level file of a ref clone belongs to the same package as in the
// default-branch clone.
func TestPackageDir_RefCloneKeepsRepoName(t *testing.T) {
	t.Parallel()
	root := strutil.CloneRefDir("/ws/owner_repo", "v1")
	if got := PackageDir(root, root+"/main.go"); got != "owner_repo" {
		t.Fatalf("PackageDir = %q, want owner_repo", got)
	}
}
