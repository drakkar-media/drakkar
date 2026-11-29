package observability

import (
	"strings"
	"testing"
)

func TestRedactURL(t *testing.T) {
	cases := []struct {
		in       string
		mustHave []string
		mustNot  []string
	}{
		{"https://hydra.local/getnzb/api/abc?apikey=SECRET1&t=get", []string{"hydra.local", "t=get", "apikey=REDACTED"}, []string{"SECRET1"}},
		{"https://idx.example/api?api_key=SECRET2&id=7", []string{"id=7", "api_key=REDACTED"}, []string{"SECRET2"}},
		{"https://plex.local/x?X-Plex-Token=SECRET3", []string{"REDACTED"}, []string{"SECRET3"}},
		{"https://idx.example/dl?token=SECRET4&key=SECRET5", nil, []string{"SECRET4", "SECRET5"}},
		{"https://user:SECRET6@idx.example/a", []string{"user"}, []string{"SECRET6"}},
		{"https://idx.example/plain?id=1", []string{"https://idx.example/plain?id=1"}, nil},
		{"://bad url?apikey=SECRET7", nil, []string{"SECRET7"}},
	}
	for _, c := range cases {
		got := RedactURL(c.in)
		for _, s := range c.mustHave {
			if !strings.Contains(got, s) {
				t.Errorf("RedactURL(%q) = %q, want contains %q", c.in, got, s)
			}
		}
		for _, s := range c.mustNot {
			if strings.Contains(got, s) {
				t.Errorf("RedactURL(%q) = %q, leaked %q", c.in, got, s)
			}
		}
	}
}

func TestRedactLogLine(t *testing.T) {
	in := `{"err":"Get \"https://indexer.example/api?t=search&apikey=s3cr3t&q=x\": timeout","url":"http://h/x?token=abc&ok=1"}`
	out := string(RedactLogLine([]byte(in)))
	if strings.Contains(out, "s3cr3t") || strings.Contains(out, "abc&") {
		t.Fatalf("secrets left in %s", out)
	}
	if !strings.Contains(out, "q=x") || !strings.Contains(out, "ok=1") || !strings.Contains(out, "t=search") {
		t.Fatalf("non-secret params must survive: %s", out)
	}
}
