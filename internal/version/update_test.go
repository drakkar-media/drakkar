package version

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{{"0.3.89", "0.3.88", true}, {"0.3.88", "0.3.88", false}, {"0.4.0", "0.3.99", true}, {"0.3.9", "0.3.10", false}, {"v1.0", "0.9.9", true}}
	for _, c := range cases {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%s,%s)=%v", c.a, c.b, got)
		}
	}
}

func TestUpdateCheckerCachesResult(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"tag_name":"v99.0.0","html_url":"https://example/r"}`))
	}))
	defer srv.Close()
	c := &UpdateChecker{URL: srv.URL}
	info := c.Check(context.Background())
	if !info.UpdateAvailable || info.Latest != "99.0.0" || info.URL != "https://example/r" {
		t.Fatalf("info = %+v", info)
	}
	c.Check(context.Background())
	if calls != 1 {
		t.Fatalf("expected one lookup within the cache window, got %d", calls)
	}
}
