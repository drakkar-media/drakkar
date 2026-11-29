package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// URL imports of NZBs from external hosts must use the privacy route; a
// trusted local upstream (NZBHydra2) stays direct.
func TestSafeFetchUsesPrivacyRouteForExternalHosts(t *testing.T) {
	var routed []string
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		routed = append(routed, addr)
		return nil, errors.New("privacy route used")
	}
	protectedDial.Store(&dial)
	t.Cleanup(func() { protectedDial.Store(nil) })

	if _, err := fetchRemoteURL(context.Background(), "http://93.184.216.34/get.nzb"); err == nil {
		t.Fatal("expected the fake privacy dialer's error")
	}
	if len(routed) != 1 || routed[0] != "93.184.216.34:80" {
		t.Fatalf("external fetch not routed: %v", routed)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<nzb/>")) }))
	defer srv.Close()
	routed = nil
	body, err := fetchRemoteURLFromUpstreams(context.Background(), srv.URL+"/get.nzb", []string{srv.URL})
	if err != nil || string(body) != "<nzb/>" || len(routed) != 0 {
		t.Fatalf("trusted upstream must be fetched directly: body=%q err=%v routed=%v", body, err, routed)
	}
}
