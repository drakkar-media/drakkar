//go:build !rapidyenc || !cgo

package yenc

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"
)

// refDecodeArticleLines is the previous purego decoder over refSplitLines,
// kept to prove the zero-copy rewrite is byte-for-byte identical.
func refDecodeArticleLines(lines [][]byte) ([]byte, error) {
	start, end := -1, -1
	for i, line := range lines {
		if bytes.HasPrefix(line, []byte("=ybegin ")) {
			start = i + 1
			continue
		}
		if bytes.HasPrefix(line, []byte("=yend ")) {
			end = i
			break
		}
	}
	if start == -1 {
		return nil, ErrMissingBegin
	}
	if end == -1 || end < start {
		return nil, ErrMissingEnd
	}
	var out []byte
	for _, line := range lines[start:end] {
		if bytes.HasPrefix(line, []byte("=y")) {
			continue
		}
		for i := 0; i < len(line); i++ {
			b := line[i]
			if b == '=' {
				i++
				if i >= len(line) {
					break
				}
				b = line[i] - 64
			}
			out = append(out, b-42)
		}
	}
	if l, ok := refLastYend(lines); ok {
		if err := verifyExpectedCRC(l, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func TestDecodeArticleMatchesReference(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for range 50000 {
		in := randomBody(r)
		want, wantErr := refDecodeArticleLines(refSplitLines(in))
		got, gotErr := DecodeArticle(in)
		if !errors.Is(gotErr, wantErr) && gotErr != wantErr {
			t.Fatalf("%q: err %v want %v", in, gotErr, wantErr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%q: got %q want %q", in, got, want)
		}
	}
}
