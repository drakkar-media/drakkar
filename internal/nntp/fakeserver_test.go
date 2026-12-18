package nntp

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/drakkar-media/drakkar/internal/stream"
	"github.com/drakkar-media/drakkar/internal/testsupport/goroutines"
	"github.com/drakkar-media/drakkar/internal/testsupport/nntpserver"
)

func startFakeNNTP(t testing.TB, latency time.Duration, n int) (*nntpserver.Server, []string) {
	t.Helper()
	srv, err := nntpserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	srv.SetLatency(latency)
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "<seg" + strconv.Itoa(i) + "@fake>"
		srv.AddArticle(ids[i], []byte("=ybegin line=128 size=5 name=x\r\n"+encode([]byte("hello"))+"\r\n=yend size=5\r\n"))
	}
	return srv, ids
}

func fakePool(t testing.TB, srv *nntpserver.Server, conns int) *PooledSource {
	t.Helper()
	client := NewArticleClient(config.UsenetProvider{Name: "fake", Host: srv.Host(), Port: srv.Port(), Username: "u", Password: "p", MaxConnections: conns}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewPooledSource(ctx, client.NewSession, conns)
}

// End to end against a real TCP server: pipelined STAT answers each article
// correctly, costs about one round trip per batch, and leaks nothing.
func TestPipelinedStatAgainstFakeServer(t *testing.T) {
	t.Cleanup(goroutines.Check(t)) // runs last, after the server's own cleanup
	srv, ids := startFakeNNTP(t, 5*time.Millisecond, 200)
	srv.SetMissing(ids[123])
	pool := fakePool(t, srv, 2)

	start := time.Now()
	res := pool.StatMany(context.Background(), ids, stream.PriorityBackground)
	elapsed := time.Since(start)
	for i, err := range res {
		if (i == 123) != errors.Is(err, ErrArticleMissing) || (i != 123 && err != nil) {
			t.Fatalf("id %d: %v", i, err)
		}
	}
	// 200 sequential STATs at a 5ms round trip take >= 1s; pipelined in
	// batches of 50 they take about 4 round trips plus connection setup.
	if elapsed > 300*time.Millisecond {
		t.Fatalf("pipelined STAT took %s", elapsed)
	}
	if srv.Stats.Load() != 200 {
		t.Fatalf("server saw %d STATs, want 200", srv.Stats.Load())
	}
	pool.Close()
}

func BenchmarkStatSequentialVsPipelined(b *testing.B) {
	srv, ids := startFakeNNTP(b, time.Millisecond, 100)
	pool := fakePool(b, srv, 1)
	defer pool.Close()
	ctx := context.Background()
	b.Run("sequential", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, id := range ids {
				_ = pool.StatPriority(ctx, id, stream.PriorityBackground)
			}
		}
	})
	b.Run("pipelined", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = pool.StatMany(ctx, ids, stream.PriorityBackground)
		}
	})
}
