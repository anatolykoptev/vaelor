package oxcodes

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestUnixCacheStats(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ox-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	path := filepath.Join(dir, "api.sock")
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
