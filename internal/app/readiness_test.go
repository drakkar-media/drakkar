package app

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/drakkar-media/drakkar/internal/api"
)

type healthRecorder struct {
	healthy    bool
	components map[string]api.ComponentHealth
}

func (h *healthRecorder) SetHealth(healthy bool, c map[string]api.ComponentHealth) {
	h.healthy, h.components = healthy, c
}

func TestProbeOnceMarksUnhealthyOnAnyFailure(t *testing.T) {
	rec := &healthRecorder{}
	probeOnce(context.Background(), rec, map[string]func(context.Context) error{
		"database": func(context.Context) error { return nil },
		"valkey":   func(context.Context) error { return errors.New("connection refused") },
	})
	if rec.healthy || !rec.components["database"].OK || rec.components["valkey"].OK || rec.components["valkey"].Error == "" {
		t.Fatalf("unexpected probe result: healthy=%v %+v", rec.healthy, rec.components)
	}
	probeOnce(context.Background(), rec, map[string]func(context.Context) error{
		"database": func(context.Context) error { return nil },
	})
	if !rec.healthy {
		t.Fatal("all probes ok must report healthy")
	}
}

func TestProbeOnceSoftFailureStaysHealthy(t *testing.T) {
	rec := &healthRecorder{}
	probeOnce(context.Background(), rec, map[string]func(context.Context) error{
		"database": func(context.Context) error { return nil },
		"mount":    func(context.Context) error { return errors.New("transport endpoint is not connected") },
	})
	if !rec.healthy || rec.components["mount"].OK {
		t.Fatalf("a dead mount must be reported but not fail health: healthy=%v %+v", rec.healthy, rec.components)
	}
}

func TestMountProbe(t *testing.T) {
	dir := t.TempDir()
	if err := mountProbe(dir)(context.Background()); err == nil {
		t.Fatal("missing content dir must fail")
	}
	if err := os.Mkdir(dir+"/content", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := mountProbe(dir)(context.Background()); err != nil {
		t.Fatal(err)
	}
}
