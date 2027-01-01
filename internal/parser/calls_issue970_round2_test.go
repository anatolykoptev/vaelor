package parser

import "testing"

func issue970Round2Ref(t *testing.T, calls []CallSite, name string, line uint32) CallSite {
	t.Helper()
	for _, call := range calls {
		if call.Name == name && call.Line == line && call.IsArgRef {
			return call
		}
	}
	t.Fatalf("missing reference %s at line %d; calls: %+v", name, line, calls)
	return CallSite{}
}

func TestExtractCallsIssue970Round2TypeScriptLocalBindings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		source string
		ref    string
		line   uint32
	}{
		{"arrow shorthand", "function use(a) {}\nexport function run(xs) { xs.map(item => ({ item })) }\n", "item", 2},
		{"arrow array", "function use(a) {}\nexport function run(xs) { xs.map(item => [item]) }\n", "item", 2},
		{"for of", "function use(a) {}\nexport function run(xs) { for (const item of xs) { use(item) } }\n", "item", 2},
		{"for in", "function use(a) {}\nexport function run(xs) { for (const item in xs) { use(item) } }\n", "item", 2},
		{"module var", "function use(a) {}\nvar item = 1\nexport function run() { use(item) }\n", "item", 3},
		{"module let", "function use(a) {}\nlet item = 1\nexport function run() { use(item) }\n", "item", 3},
		{"module const", "function use(a) {}\nconst item = 1\nexport function run() { use(item) }\n", "item", 3},
		{"catch parameter", "function use(a) {}\nexport function run() { try {} catch (err) { use(err) } }\n", "err", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, err := ExtractCalls("app.ts", []byte(tc.source), ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			if got := issue970Round2Ref(t, calls, tc.ref, tc.line); !got.IsLocalRef {
				t.Errorf("%s at line %d IsLocalRef = false, want true", tc.ref, tc.line)
			}
		})
	}
}

func TestExtractCallsIssue970Round2TypeScriptDefaultsAreNotBindings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		source string
		line   uint32
	}{
		{"parameter default", "function use(a) {}\nexport function run(cb = handler) { use(handler) }\n", 2},
		{"object default", "function use(a) {}\nexport function run({a = handler}) { use(handler) }\n", 2},
		{"renamed object default", "function use(a) {}\nexport function run({a: x = handler}) { use(handler) }\n", 2},
		{"array default", "function use(a) {}\nexport function run([x = handler]) { use(handler) }\n", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, err := ExtractCalls("app.ts", []byte(tc.source), ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			if got := issue970Round2Ref(t, calls, "handler", tc.line); got.IsLocalRef {
				t.Errorf("handler at line %d IsLocalRef = true, want false", tc.line)
			}
		})
	}
}

func TestExtractCallsIssue970Round2GoLocalBindings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		source string
		ref    string
	}{
		{"named result", "package p\nfunc use(any) {}\nfunc run() (res int) { use(res); return }\n", "res"},
		{"method receiver", "package p\ntype T struct{}\nfunc use(any) {}\nfunc (name T) run() { use(name) }\n", "name"},
		{"type switch alias", "package p\nfunc use(any) {}\nfunc run(x any) { switch v := x.(type) { default: use(v) } }\n", "v"},
		{"receive case", "package p\nfunc use(any) {}\nfunc run(ch chan int) { select { case c := <-ch: use(c) } }\n", "c"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, err := ExtractCalls("a.go", []byte(tc.source), ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			for _, call := range calls {
				if call.Name == tc.ref && call.IsArgRef {
					if !call.IsLocalRef {
						t.Errorf("%s IsLocalRef = false, want true; call: %+v", tc.ref, call)
					}
					return
				}
			}
			t.Fatalf("missing reference %s; calls: %+v", tc.ref, calls)
		})
	}
}

func TestExtractCallsIssue970Round2RustLocalBindings(t *testing.T) {
	t.Parallel()
	source := `fn use_it<T>(x: T) {}
struct P { fld: i32 }
fn run(o: Option<i32>, mut it: std::vec::IntoIter<i32>, p: P) {
    if let Some(item) = o { use_it(item); }
    while let Some(cur) = it.next() { use_it(cur); }
    let P { fld } = p; use_it(fld);
    match o { Some(x) => use_it(x), None => {} }
    let f = |a| use_it(a);
}
`
	calls, err := ExtractCalls("a.rs", []byte(source), ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	for _, name := range []string{"item", "cur", "fld", "x", "a"} {
		found := false
		for _, call := range calls {
			if call.Name == name && call.IsArgRef {
				found = true
				if !call.IsLocalRef {
					t.Errorf("%s IsLocalRef = false, want true; call: %+v", name, call)
				}
			}
		}
		if !found {
			t.Errorf("missing reference %s; calls: %+v", name, calls)
		}
	}
}

func TestExtractCallsIssue970Round2RustScopedPathQualifier(t *testing.T) {
	t.Parallel()
	source := `fn use_it<T>(x: T) {}
fn run(v: Vec<i32>) {
    use_it(u32::max);
    v.into_iter().map(String::new);
    use_it(Vec::<i32>::default);
    use_it(crate::worker::compute);
    Foo::max();
}
`
	calls, err := ExtractCalls("a.rs", []byte(source), ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	for _, want := range []struct {
		name     string
		receiver string
		argref   bool
	}{
		{"max", "u32", true},
		{"new", "String", true},
		{"default", "Vec", true},
		{"compute", "crate::worker", true},
		{"max", "", false},
	} {
		found := false
		for _, call := range calls {
			if call.Name == want.name && call.IsArgRef == want.argref && call.Receiver == want.receiver {
				found = true
				if want.argref && call.ReceiverModule != want.receiver {
					t.Errorf("%s reference ReceiverModule = %q, want %q", want.name, call.ReceiverModule, want.receiver)
				}
				if !want.argref && call.ReceiverModule != "" {
					t.Errorf("real call ReceiverModule = %q, want empty", call.ReceiverModule)
				}
				break
			}
		}
		if !found {
			t.Errorf("missing %s receiver %q argref=%v; calls: %+v", want.name, want.receiver, want.argref, calls)
		}
	}
}
