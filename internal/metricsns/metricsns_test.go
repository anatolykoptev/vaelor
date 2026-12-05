package metricsns_test

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/anatolykoptev/vaelor/internal/metricsns"

	// Blank imports pull in the packages whose package-level promauto metrics
	// register on the default registry at init.
	_ "github.com/anatolykoptev/vaelor/internal/callgraph"
	_ "github.com/anatolykoptev/vaelor/internal/codegraph"
	_ "github.com/anatolykoptev/vaelor/internal/embeddings"
	_ "github.com/anatolykoptev/vaelor/internal/forge"
	_ "github.com/anatolykoptev/vaelor/internal/scip"
)

// TestRegisteredFamiliesUseNamespace gathers the real default registry and
// fails when a family lacks the vaelor_ prefix. Families owned by code we do
// not control keep their own namespaces: go_/process_ (client_golang standard
// collectors) and the vendored go-kit libraries embed_/rerank_/gokit_.
func TestRegisteredFamiliesUseNamespace(t *testing.T) {
	foreign := []string{"go_", "process_", "embed_", "rerank_", "gokit_"}
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	prefix := metricsns.Namespace + "_"
	n := 0
	for _, mf := range mfs {
		name := mf.GetName()
		if hasAnyPrefix(name, foreign) {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			t.Errorf("metric family %q lacks the %q prefix", name, prefix)
			continue
		}
		n++
	}
	if n == 0 {
		t.Fatal("no vaelor_ families gathered; registry empty, test is vacuous")
	}
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
