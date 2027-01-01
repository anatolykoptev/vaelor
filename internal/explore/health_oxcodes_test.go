package explore

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/httputil"
)

func TestOxCheckNotRunReason(t *testing.T) {
	t.Parallel()
	transport := func(err error) error {
		return fmt.Errorf("oxcodes: %w", &url.Error{Op: "Post", URL: "http://10.0.0.7:8902/search/scoped", Err: err})
	}
	status := func(code int, body string) error {
		return fmt.Errorf("oxcodes: %w", &httputil.StatusError{Code: code, Body: body})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errNoLanguage, "no language detected"},
		{transport(context.DeadlineExceeded), "ox-codes timed out"},
		{transport(context.Canceled), "request cancelled"},
		{transport(errors.New("dial unix /run/private.sock: refused")), "ox-codes unreachable"},
		{status(400, "unsupported language: cobol"), "unsupported language"},
		{status(400, "no scope query for /srv/x"), "ox-codes returned HTTP 400"},
		{status(504, "dataflow analysis exceeded time limit"), "ox-codes returned HTTP 504"},
		{errors.New("oxcodes: invalid character"), "ox-codes request failed"},
	} {
		if got := notRunReason(tc.err); got != tc.want {
			t.Errorf("notRunReason(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestHealthFocusFileGlob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"shared directory", []string{"focused/auth.go", "focused/user.go"}, "focused/**"},
		{"deepest nested directory", []string{"pkg/auth/login.go", "pkg/auth/user.go"}, "pkg/auth/**"},
		{"parent of nested file", []string{"pkg/auth/login.go", "pkg/auth/oauth/token.go"}, "pkg/auth/**"},
		{"single file uses its directory", []string{"focused/auth.go"}, "focused/**"},
		{"root file has no directory", []string{"main.go"}, ""},
		{"disjoint directories", []string{"auth/login.go", "user/login.go"}, ""},
		{"comma", []string{"pkg/a,b/auth.go"}, ""},
		{"braces", []string{"pkg/{auth}/login.go"}, ""},
		{"brackets", []string{"pkg/[auth]/login.go"}, ""},
		{"star", []string{"pkg/a*auth/login.go"}, ""},
		{"question mark", []string{"pkg/a?auth/login.go"}, ""},
		{"backslash", []string{`pkg/a\auth/login.go`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := healthFocusFileGlob(tc.files); got != tc.want {
				t.Errorf("healthFocusFileGlob(%q) = %q, want %q", tc.files, got, tc.want)
			}
		})
	}
}
