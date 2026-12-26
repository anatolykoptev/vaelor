package oxcodes

import (
	"context"
	"net"
	"net/http"
	"testing"
)

func TestUnixCacheStats(t *testing.T) {
	// Keep the socket name within the platform limit even with a long TMPDIR.
	t.Chdir(t.TempDir())
	const path = "api.sock"
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cache/stats" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})}
	defer srv.Close()
	go srv.Serve(ln)
	if _, err := NewClient("unix://" + path).CacheStats(context.Background()); err != nil {
		t.Fatal(err)
	}
}
