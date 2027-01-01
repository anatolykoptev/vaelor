package research

import (
	"slices"
	"strings"
	"testing"
)

// A miss must say how little was read, so that it does not read as absence.
func TestMissSaysHowManyFilesWereRead(t *testing.T) {
	t.Parallel()
	files := map[string]string{}
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go", "g.go", "h.go"} {
		files[name] = "package lib\nfunc Unrelated() {}\n"
	}
	r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "merge sorted windows", Repos: []string{"demo/source"}}, &sourceFixture{files: files})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Projects) != 1 || r.Projects[0].Issue != "not found in 6 of 8 eligible files" || r.Projects[0].Files != 6 || r.Projects[0].Eligible != 8 {
		t.Fatalf("projects = %+v", r.Projects)
	}
	if !slices.Contains(r.Warnings, "no implementation verified: not found in 6 of 8 eligible files") {
		t.Fatalf("warnings = %q", r.Warnings)
	}
}

func TestEmptyMissSaysNoFilesWereRead(t *testing.T) {
	t.Parallel()
	r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "merge sorted windows", Repos: []string{"demo/source"}}, &sourceFixture{files: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Warnings, "no implementation verified: no files were read") {
		t.Fatalf("warnings = %q", r.Warnings)
	}
}

func TestUnreadableMissKeepsTheReadCount(t *testing.T) {
	t.Parallel()
	r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "merge sorted windows", Repos: []string{"demo/source"}}, &sourceFixture{files: map[string]string{"bad.go": "package lib\n\x00"}})
	if err != nil {
		t.Fatal(err)
	}
	issue := r.Projects[0].Issue
	if !strings.Contains(issue, "unreadable or oversized source") || !strings.Contains(issue, "not found in 0 of 1 eligible files") {
		t.Fatalf("the read failure replaced the miss count: %q", issue)
	}
}
