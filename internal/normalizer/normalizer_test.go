package normalizer

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		err  bool
	}{
		{name: "plain", in: "https://example.com/a", want: "https://example.com/a"},
		{name: "uppercase host and scheme", in: "HTTPS://Example.COM/Path", want: "https://example.com/Path"},
		{name: "http promoted to https", in: "http://example.com/a", want: "https://example.com/a"},
		{name: "default port dropped", in: "https://example.com:443/a", want: "https://example.com/a"},
		{name: "non default port kept", in: "https://example.com:8443/a", want: "https://example.com:8443/a"},
		{name: "trailing slash trimmed", in: "https://example.com/a/", want: "https://example.com/a"},
		{name: "root path kept", in: "https://example.com/", want: "https://example.com/"},
		{name: "tracking params removed", in: "https://example.com/a?utm_source=x&utm_medium=y&id=3", want: "https://example.com/a?id=3"},
		{name: "params sorted", in: "https://example.com/a?b=2&a=1", want: "https://example.com/a?a=1&b=2"},
		{name: "fbclid removed", in: "https://example.com/a?fbclid=zzz", want: "https://example.com/a"},
		{name: "fragment ignored for dedupe", in: "https://example.com/a#section", want: "https://example.com/a"},
		{name: "empty rejected", in: "   ", err: true},
		{name: "ftp rejected", in: "ftp://example.com/a", err: true},
		{name: "no host rejected", in: "https:///a", err: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Normalize(c.in)
			if c.err {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Fatalf("want %q, got %q", c.want, got)
			}
		})
	}
}
