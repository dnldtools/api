package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readProvider(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(name, name+".go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func resolveBody(t *testing.T, name, fn string) string {
	t.Helper()
	src := readProvider(t, name)
	start := strings.Index(src, "func (p *Provider) "+fn+"(")
	if start < 0 {
		t.Fatalf("%s: %s not found", name, fn)
	}
	rest := strings.ReplaceAll(src[start:], "\r\n", "\n")
	end := strings.Index(rest, "\n}\n")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

func assertOrder(t *testing.T, name, body string, ordered []string) {
	t.Helper()
	prev := -1
	for _, tok := range ordered {
		idx := strings.Index(body, tok)
		if idx < 0 {
			t.Fatalf("%s: token %q missing from Resolve", name, tok)
		}
		if idx < prev {
			t.Fatalf("%s: %q appears before the previous strategy", name, tok)
		}
		prev = idx
	}
}

func TestProvidersResolveNativeFirst(t *testing.T) {
	cases := []struct {
		provider string
		fn       string
		from     string
		ordered  []string
	}{
		{"x", "Resolve", "", []string{"p.resolveNative(", "p.fetch("}},
		{"instagram", "Resolve", "} else {", []string{"p.queryNativeMedia(", "p.queryNative(", "p.queryOfficial(", "p.queryInstasave(", "p.querySnapinsta(", "p.querySnapX("}},
		{"facebook", "Resolve", "", []string{"p.queryNative(", "/process", "p.querySnapX("}},
		{"tiktok", "resolveMedia", "", []string{"p.queryNativeSSR(", "p.queryOfficial(", "p.queryTikwm(", "p.querySnaptik("}},
		{"threads", "Resolve", "", []string{"loadPage(", "graphqlPost("}},
	}
	for _, c := range cases {
		body := resolveBody(t, c.provider, c.fn)
		if c.from != "" {
			i := strings.Index(body, c.from)
			if i < 0 {
				t.Fatalf("%s: scope marker %q missing", c.provider, c.from)
			}
			body = body[i:]
		}
		assertOrder(t, c.provider, body, c.ordered)
	}
}

func TestNativeResultIsLabelled(t *testing.T) {
	cases := map[string][]string{
		"x":         {"x_syndication", "fxtwitter"},
		"instagram": {"instagram_native", "instagram_native_ssr"},
		"facebook":  {"facebook_native"},
		"tiktok":    {"tiktok_native_ssr"},
	}
	for provider, tokens := range cases {
		src := readProvider(t, provider)
		for _, tok := range tokens {
			if !strings.Contains(src, tok) {
				t.Fatalf("%s missing source label %q", provider, tok)
			}
		}
	}
}
