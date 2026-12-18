//go:build !goscript

package csync

import (
	"context"
	"testing"
)

// TestRWMutexLockAllocs bounds an uncontended Lock and release to the request
// and its release function, for both readers and writers.
func TestRWMutexLockAllocs(t *testing.T) {
	ctx := context.Background()
	var m RWMutex
	for _, write := range []bool{false, true} {
		allocs := testing.AllocsPerRun(100, func() {
			rel, err := m.Lock(ctx, write)
			if err != nil {
				t.Fatal(err)
			}
			rel()
		})
		if allocs > 2 {
			t.Fatalf("write=%v: uncontended Lock and release made %v allocations, want at most 2", write, allocs)
		}
	}
}
