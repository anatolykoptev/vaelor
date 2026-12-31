package main

import (
	"os"
	"strings"
	"testing"
)

// Research settings in the developer's shell would reach a real model or use a
// real token. A test that needs one sets it with t.Setenv.
func TestMain(m *testing.M) {
	for _, pair := range os.Environ() {
		if name, _, _ := strings.Cut(pair, "="); strings.HasPrefix(name, "RESEARCH_") {
			_ = os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}
