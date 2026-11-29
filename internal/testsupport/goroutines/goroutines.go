// Package goroutines provides a goroutine-leak assertion for tests.
package goroutines

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// Check returns a function that, called at the end of a test, fails it if
// more goroutines are running than at the start (allowing slack for
// runtime/test helpers), after giving stragglers up to 2s to exit.
//
//	defer goroutines.Check(t)()
func Check(t testing.TB) func() {
	t.Helper()
	before := runtime.NumGoroutine()
	return func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if runtime.NumGoroutine() <= before {
				return
			}
			if time.Now().After(deadline) {
				buf := make([]byte, 1<<20)
				n := runtime.Stack(buf, true)
				t.Fatalf("goroutine leak: %d running, %d at start\n%s", runtime.NumGoroutine(), before, trim(string(buf[:n])))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func trim(stacks string) string {
	if len(stacks) > 8000 {
		return stacks[:8000] + "\n..."
	}
	return strings.TrimSpace(stacks)
}
