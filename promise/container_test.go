package promise

import (
	"context"
	"testing"
	"testing/synctest"
)

// TestPromiseContainer tests the PromiseContainer mechanics.
func TestPromiseContainer(t *testing.T) {
	ctx := context.Background()
	err := CheckPromiseLike(ctx, func() PromiseLike[int] {
		return NewPromise[int]()
	})
	if err != nil {
		t.Fatal(err.Error())
	}
}

// TestPromiseContainerWaitsPastCanceled checks that a waiter whose own context
// is live sleeps while the promise holds context.Canceled, then returns the
// result of its replacement. A waiter that spins never lets the bubble settle.
func TestPromiseContainerWaitsPastCanceled(t *testing.T) {
	waits := map[string]func(ctx context.Context, c *PromiseContainer[int]) (int, error){
		"Await": func(ctx context.Context, c *PromiseContainer[int]) (int, error) { return c.Await(ctx) },
		"AwaitWithErrCh": func(ctx context.Context, c *PromiseContainer[int]) (int, error) {
			return c.AwaitWithErrCh(ctx, nil)
		},
		"AwaitWithCancelCh": func(ctx context.Context, c *PromiseContainer[int]) (int, error) {
			return c.AwaitWithCancelCh(ctx, nil)
		},
	}
	for name, wait := range waits {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Wait on a promise that holds a cancellation.
				c := NewPromiseContainer[int]()
				c.SetResult(0, context.Canceled)
				var got int
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					got, err = wait(t.Context(), c)
				}()
				synctest.Wait()

				// The replacement's result reaches the waiter.
				c.SetResult(7, nil)
				<-done
				if err != nil || got != 7 {
					t.Fatalf("got %d, %v", got, err)
				}
			})
		})
	}
}
