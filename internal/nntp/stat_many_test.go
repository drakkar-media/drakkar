package nntp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/drakkar-media/drakkar/internal/stream"
)

func TestClientSessionStatManyPipelines(t *testing.T) {
	session := fakeSessionConn(t, func(cmd string) string {
		id := strings.TrimPrefix(cmd, "STAT ")
		if strings.Contains(id, "gone") {
			return "430 no such article\r\n"
		}
		return "223 0 " + id + "\r\n"
	})
	ids := make([]string, 0, 120)
	for i := 0; i < 120; i++ {
		if i%7 == 0 {
			ids = append(ids, "<gone"+string(rune('a'+i%26))+"@x>")
		} else {
			ids = append(ids, "<ok"+string(rune('a'+i%26))+"@x>")
		}
	}
	res, healthy := session.statMany(context.Background(), ids)
	if !healthy {
		t.Fatal("session should stay healthy")
	}
	for i, err := range res {
		missing := errors.Is(err, ErrArticleMissing)
		if strings.Contains(ids[i], "gone") != missing || (!missing && err != nil) {
			t.Fatalf("id %s: err %v", ids[i], err)
		}
	}
}

func TestClientSessionStatManyDetectsDesync(t *testing.T) {
	session := fakeSessionConn(t, func(cmd string) string {
		return "223 0 <someone-else@x>\r\n"
	})
	res, healthy := session.statMany(context.Background(), []string{"<a@x>", "<b@x>"})
	if healthy || res[0] == nil || res[1] == nil {
		t.Fatalf("desynced replies must fail the batch and mark the session unhealthy: healthy=%v %v", healthy, res)
	}
}

func TestCachedFallbackStatManyUsesCacheAndRecordsMisses(t *testing.T) {
	stub := &statOnlySource{statErr: ErrArticleMissing}
	cached := NewCachedFallbackSource(NewFallbackSource([]NamedArticleSource{{Name: "p", Source: stub}}, 1))
	cached.markMissing("confirmed", missingArticleTTL)
	res := cached.StatMany(context.Background(), []string{"confirmed", "fresh"}, stream.PriorityBackground)
	if !errors.Is(res[0], ErrArticleMissing) || !errors.Is(res[1], ErrArticleMissing) {
		t.Fatalf("results = %v", res)
	}
	if stub.statCalls.Load() != 1 {
		t.Fatalf("only the uncached id should reach the provider, got %d calls", stub.statCalls.Load())
	}
	if hit, confirmed := cached.isMissing("fresh"); !hit || confirmed {
		t.Fatalf("a new miss must be cached provisionally, hit=%v confirmed=%v", hit, confirmed)
	}
}
