package nntp

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsArticleMissing(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"nil":         {nil, false},
		"sentinel":    {fmt.Errorf("x: %w", ErrArticleMissing), true},
		"unconfirmed": {provisionalMissError("<a>"), true},
		"lost wrap":   {fmt.Errorf("fetch: %v", errors.New("unexpected BODY status 430: article missing")), true},
		"timeout":     {errors.New("i/o timeout"), false},
	}
	for name, c := range cases {
		if got := IsArticleMissing(c.err); got != c.want {
			t.Errorf("%s: IsArticleMissing = %v, want %v", name, got, c.want)
		}
	}
	if !IsArticleMissingUnconfirmed(fmt.Errorf("read: %v", provisionalMissError("<a>"))) {
		t.Error("unconfirmed miss must be recognised even after percent-v formatting")
	}
	if IsArticleMissingUnconfirmed(ErrArticleMissing) {
		t.Error("a confirmed miss is not unconfirmed")
	}
}
