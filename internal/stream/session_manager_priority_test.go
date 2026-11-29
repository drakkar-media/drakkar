package stream

import (
	"context"
	"testing"
)

func TestFetchPriorityFromContext(t *testing.T) {
	ctx := context.Background()
	if got := FetchPriorityFrom(ctx, PriorityInteractive); got != PriorityInteractive {
		t.Fatalf("default = %d", got)
	}
	if got := FetchPriorityFrom(WithFetchPriority(ctx, PriorityBackground), PriorityInteractive); got != PriorityBackground {
		t.Fatalf("override = %d", got)
	}
}
