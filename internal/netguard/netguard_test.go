package netguard

import (
	"context"
	"errors"
	"net"
	"testing"
)

type fakeResolver struct {
	answers map[string][]string
	err     error
}

func (f fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []net.IPAddr
	for _, s := range f.answers[host] {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out, nil
}

func TestCheckURLWith(t *testing.T) {
	t.Parallel()
	res := fakeResolver{answers: map[string][]string{
		"public.test":  {"8.8.8.8", "2606:4700:4700::1111"},
		"mixed.test":   {"8.8.8.8", "10.1.2.3"},
		"rebind.test":  {"127.0.0.1"},
		"mapped.test":  {"::ffff:169.254.169.254"},
		"nat64.test":   {"64:ff9b::7f00:1"},
		"empty.test":   {},
		"0x.example":   {"8.8.4.4"},
		"01.dotted.io": {"8.8.4.4"},
	}}
	cases := []struct {
		url     string
		blocked bool
	}{
		// allowed: public names and literals
		{"https://public.test/a.js", false},
		{"http://public.test:8080/", false},
		{"https://8.8.8.8/", false},
		{"https://[2606:4700:4700::1111]/", false},
		{"https://0x.example/", false}, // a DNS name that merely contains 0x
		{"https://01.dotted.io/", false},
		// blocked literals
		{"http://127.0.0.1/", true},
		{"http://127.1/", true},
		{"http://[::1]/", true},
		{"http://169.254.169.254/latest/meta-data/", true},
		{"http://10.0.0.1/", true},
		{"http://172.16.0.1/", true},
		{"http://192.168.0.1/", true},
		{"http://100.64.0.1/", true},
		{"http://0.0.0.0/", true},
		{"http://[::ffff:127.0.0.1]/", true},
		{"http://[fd00::1]/", true},
		{"http://[fe80::1]/", true},
		// alternate numeric encodings
		{"http://2130706433/", true},
		{"http://0x7f000001/", true},
		{"http://0177.0.0.1/", true},
		// resolved names
		{"https://mixed.test/", true},
		{"https://rebind.test/", true},
		{"https://mapped.test/", true},
		{"https://nat64.test/", true},
		{"https://empty.test/", true},
		{"https://nxdomain.test/", true},
		// schemes and shapes
		{"file:///etc/passwd", true},
		{"gopher://public.test/", true},
		{"ftp://public.test/", true},
		{"//public.test/", true},
		{"https:///path", true},
		{"", true},
		{"http://%zz/", true},
	}
	for _, tc := range cases {
		err := CheckURLWith(context.Background(), tc.url, res)
		if tc.blocked && !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckURLWith(%q) = %v, want ErrBlocked", tc.url, err)
		}
		if !tc.blocked && err != nil {
			t.Errorf("CheckURLWith(%q) = %v, want nil", tc.url, err)
		}
	}
}

func TestCheckURLWith_ResolverErrorFailsClosed(t *testing.T) {
	t.Parallel()
	err := CheckURLWith(context.Background(), "https://public.test/", fakeResolver{err: errors.New("servfail")})
	if !errors.Is(err, ErrBlocked) {
		t.Errorf("resolver error = %v, want ErrBlocked", err)
	}
}

func TestIsBlockedIP_NilFailsClosed(t *testing.T) {
	t.Parallel()
	if !IsBlockedIP(nil) {
		t.Error("nil IP must be blocked")
	}
}
