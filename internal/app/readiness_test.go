package app

import (
	"context"
	"errors"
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
