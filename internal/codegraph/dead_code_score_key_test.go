package codegraph

import "testing"

// Runs without a database. That LoadDeadCodeScore queries with this identity is
// covered by the DB-backed tests in cmd/vaelor.
func TestDeadCodeScoreKey(t *testing.T) {
	const root = "/repos/app"
	for _, file := range []string{"/repos/app/pkg/a.py", "pkg/a.py"} {
		key, rel := deadCodeScoreKey(root, file)
		if key != GraphNameFor(root) || rel != "pkg/a.py" {
			t.Errorf("deadCodeScoreKey(%q, %q) = %q, %q; want %q, pkg/a.py", root, file, key, rel, GraphNameFor(root))
		}
	}
}
