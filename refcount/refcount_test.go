package refcount

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aperturerobotics/util/backoff"
	"github.com/aperturerobotics/util/ccontainer"
)

// TestRefCount tests the RefCount mechanism.
func TestRefCount(t *testing.T) {
	ctx := context.Background()
	target := ccontainer.NewCContainer[*string](nil)
	targetErr := ccontainer.NewCContainer[*error](nil)
	var valCalled, relCalled atomic.Bool
	rc := NewRefCount(nil, false, target, targetErr, func(ctx context.Context, released func()) (*string, func(), error) {
		val := "hello world"
		valCalled.Store(true)
		return &val, func() {
			relCalled.Store(true)
		}, nil
	})

	ref := rc.AddRef(nil)
	<-time.After(time.Millisecond * 50)
	if valCalled.Load() || relCalled.Load() {
		t.Fail()
	}

	rc.SetContext(ctx)
	<-time.After(time.Millisecond * 50)
	if !valCalled.Load() || relCalled.Load() {
		t.Fail()
	}

	firstRef := ref
	prom, ref := rc.AddRefPromise()
	// release the first ref after adding the second
	firstRef.Release()
	val, err := prom.Await(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}
	if (*val) != "hello world" {
		t.Fail()
	}

	waitVal, err := target.WaitValue(ctx, nil)
	if err != nil {
		t.Fatal(err.Error())
	}
	if waitVal != val || relCalled.Load() {
		t.Fail()
	}
	ref.Release()

	if !relCalled.Load() {
		t.Fail()
	}
}

// TestRefCount_Released tests the RefCount released mechanism.
func TestRefCount_Released(t *testing.T) {
	ctx := context.Background()
	target := ccontainer.NewCContainer[*int](nil)
	targetErr := ccontainer.NewCContainer[*error](nil)
	var valCalled, relCalled atomic.Bool
	ctr := 0
	var relFunc func()
	rc := NewRefCount(nil, false, target, targetErr, func(ctx context.Context, released func()) (*int, func(), error) {
		valCalled.Store(true)
		ctr++
		val := ctr
		relFunc = released
		return &val, func() {
			relCalled.Store(true)
		}, nil
	})

	ref := rc.AddRef(nil)
	defer ref.Release()

	<-time.After(time.Millisecond * 50)
	if valCalled.Load() || relCalled.Load() {
		t.Fail()
	}

	rc.SetContext(ctx)
	<-time.After(time.Millisecond * 50)
	if !valCalled.Load() || relCalled.Load() {
		t.Fail()
	}

	var v1 *int
	gotErr := rc.Access(ctx, func(ctx context.Context, val *int) error {
		v1 = val
		return nil
	})
	if gotErr != nil {
		t.Fatal(gotErr.Error())
	}
	if *v1 != ctr {
		t.Fatalf("expected value to be %v but had %v", ctr, *v1)
	}

	relFunc()
	<-time.After(time.Millisecond * 50)

	var v2 *int
	gotErr = rc.Access(ctx, func(ctx context.Context, val *int) error {
		v2 = val
		return nil
	})
	if gotErr != nil {
		t.Fatal(gotErr.Error())
	}
	if ctr == 1 {
		t.Fail()
	}
	if v2 == nil {
		t.Fatalf("expected value to be %v but got nil", ctr)
	}
	if *v2 != ctr {
		t.Fatalf("expected value to be %v but had %v", ctr, *v2)
	}
}

// TestRefCount_WaitWithReleased tests the RefCount wait with released mechanism.
func TestRefCount_WaitWithReleased(t *testing.T) {
	ctx := context.Background()
	doCallReleased := make(chan struct{})
	rc := NewRefCount(nil, false, nil, nil, func(ctx context.Context, released func()) (*bool, func(), error) {
		go func() {
			<-doCallReleased
			released()
		}()
		ret := true
		return &ret, func() {}, nil
	})

	var releasedCalled atomic.Bool
	valProm, ref := rc.WaitWithReleased(ctx, func() {
		if releasedCalled.Swap(true) {
			t.Fatal("released was called multiple times")
		}
	})
	defer ref.Release()

	rc.SetContext(ctx)
	val, err := valProm.Await(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}
	if val == nil || *val != true {
		t.Fail()
	}
	if releasedCalled.Load() {
		t.Fail()
	}
	close(doCallReleased)
	<-time.After(time.Millisecond * 50)
	if !releasedCalled.Load() {
		t.Fail()
	}
	ref.Release()
}

// TestRefCount_WaitWithReleasedClearRace clears the context while
// WaitWithReleased adds its ref to an already resolved value. The release
// goroutine that the clear starts must see the returned ref. Run with -race.
func TestRefCount_WaitWithReleasedClearRace(t *testing.T) {
	ctx := context.Background()
	rc := NewRefCount(nil, false, nil, nil, func(ctx context.Context, released func()) (*bool, func(), error) {
		ret := true
		return &ret, func() {}, nil
	})
	hold := rc.AddRef(nil)
	defer hold.Release()

	for range 200 {
		rc.SetContext(ctx)
		_, waitRef, err := rc.Wait(ctx)
		if err != nil {
			t.Fatal(err.Error())
		}
		waitRef.Release()
		cleared := make(chan struct{})
		go func() {
			rc.ClearContext()
			close(cleared)
		}()
		_, ref := rc.WaitWithReleased(ctx, nil)
		<-cleared
		ref.Release()
	}
}

// TestRefCount_KeepUnref tests the RefCount keep unreferenced flag.
func TestRefCount_KeepUnref(t *testing.T) {
	ctx := context.Background()
	target := ccontainer.NewCContainer[*int](nil)
	targetErr := ccontainer.NewCContainer[*error](nil)
	var valCalled, relCalled atomic.Bool
	ctr := 0
	var relFunc func()
	rc := NewRefCount(nil, true, target, targetErr, func(ctx context.Context, released func()) (*int, func(), error) {
		valCalled.Store(true)
		ctr++
		val := ctr
		relFunc = released
		return &val, func() {
			relCalled.Store(true)
		}, nil
	})

	ref := rc.AddRef(nil)
	<-time.After(time.Millisecond * 50)
	if valCalled.Load() || relCalled.Load() {
		t.Fail()
	}

	rc.SetContext(ctx)
	<-time.After(time.Millisecond * 50)
	if !valCalled.Load() || relCalled.Load() {
		t.Fail()
	}

	ref.Release()
	<-time.After(time.Millisecond * 50)
	if relCalled.Load() {
		t.Fail()
	}

	valCalled.Store(false)
	prom, ref := rc.AddRefPromise()
	<-time.After(time.Millisecond * 50)
	if valCalled.Load() || relCalled.Load() {
		t.Fail()
	}
	val, err := prom.Await(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}
	if *val != 1 {
		t.Fail()
	}

	relFunc()
	<-time.After(time.Millisecond * 50)
	if !relCalled.Load() {
		t.Fail()
	}
	ref.Release()
	<-time.After(time.Millisecond * 50)
	prom, ref = rc.AddRefPromise()
	val, err = prom.Await(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}
	if *val != 2 {
		t.Fail()
	}
	ref.Release()
}

// TestRefCount_Invalidate tests explicit invalidation and re-resolution.
func TestRefCount_Invalidate(t *testing.T) {
	ctx := context.Background()
	nextVal := 1
	rc := NewRefCount(nil, true, nil, nil, func(ctx context.Context, released func()) (*int, func(), error) {
		val := nextVal
		nextVal++
		return &val, nil, nil
	})
	rc.SetContext(ctx)

	first, firstRel, err := rc.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || *first != 1 {
		t.Fatalf("expected initial value 1, got %v", first)
	}

	if !rc.Invalidate() {
		t.Fatal("expected invalidate to report a change")
	}
	second, secondRel, err := rc.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second == nil || *second != 2 {
		t.Fatalf("expected re-resolved value 2, got %v", second)
	}
	firstRel()
	secondRel()
}

// TestRefCount_InvalidateCoalescesInflight tests repeated invalidates collapse
// into a single retry while a resolve is in flight.
func TestRefCount_InvalidateCoalescesInflight(t *testing.T) {
	ctx := context.Background()
	startedCh := make(chan int, 4)
	var calls atomic.Int32
	rc := NewRefCount(nil, true, nil, nil, func(ctx context.Context, released func()) (*int, func(), error) {
		n := int(calls.Add(1))
		startedCh <- n
		if n == 1 {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		val := n
		return &val, nil, nil
	})
	rc.SetContext(ctx)

	ref := rc.AddRef(nil)
	defer ref.Release()

	select {
	case n := <-startedCh:
		if n != 1 {
			t.Fatalf("expected first resolve to start first, got %d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first resolve")
	}

	if !rc.Invalidate() {
		t.Fatal("expected first invalidate to queue a retry")
	}
	if rc.Invalidate() {
		t.Fatal("expected second invalidate to coalesce with the pending retry")
	}

	select {
	case n := <-startedCh:
		if n != 2 {
			t.Fatalf("expected second resolve after coalesced invalidation, got %d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for retried resolve")
	}

	select {
	case n := <-startedCh:
		t.Fatalf("unexpected extra resolve started: %d", n)
	case <-time.After(100 * time.Millisecond):
	}

	val, rel, err := rc.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if val == nil || *val != 2 {
		t.Fatalf("expected resolved value 2 after coalesced retry, got %v", val)
	}
	rel()
}

// TestRefCount_RetryBackoffWaitsNewCallers tests retryable errors fail the
// current waiters but make later callers wait behind the cooldown.
func TestRefCount_RetryBackoffWaitsNewCallers(t *testing.T) {
	ctx := context.Background()
	retryErr := errors.New("retry me")
	startedCh := make(chan int, 4)
	releaseFirstAttempt := make(chan struct{})
	var calls atomic.Int32
	rc := NewRefCountWithOptions(
		nil,
		true,
		nil,
		nil,
		func(ctx context.Context, released func()) (*int, func(), error) {
			n := int(calls.Add(1))
			startedCh <- n
			if n == 1 {
				<-releaseFirstAttempt
				return nil, nil, retryErr
			}
			val := 7
			return &val, nil, nil
		},
		&Options{
			RetryBackoff: &backoff.Backoff{
				BackoffKind: backoff.BackoffKind_BackoffKind_CONSTANT,
				Constant:    &backoff.Constant{Interval: 80},
			},
			ShouldRetry: func(err error) bool { return errors.Is(err, retryErr) },
		},
	)
	rc.SetContext(ctx)

	firstProm, firstRef := rc.AddRefPromise()
	secondProm, secondRef := rc.AddRefPromise()
	select {
	case n := <-startedCh:
		if n != 1 {
			t.Fatalf("expected first resolve start #1, got #%d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first resolve start")
	}

	close(releaseFirstAttempt)

	if _, err := firstProm.Await(ctx); !errors.Is(err, retryErr) {
		t.Fatalf("expected first waiter retryable error, got %v", err)
	}
	firstRef.Release()
	if _, err := secondProm.Await(ctx); !errors.Is(err, retryErr) {
		t.Fatalf("expected second waiter retryable error, got %v", err)
	}
	secondRef.Release()

	start := time.Now()
	val, rel, err := rc.Resolve(ctx)
	if rel != nil {
		defer rel()
	}
	if err != nil {
		t.Fatal(err)
	}
	if val == nil || *val != 7 {
		t.Fatalf("expected retried value 7, got %v", val)
	}
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
		t.Fatalf("expected retry cooldown to be honored, waited only %v", elapsed)
	}

	select {
	case n := <-startedCh:
		if n != 2 {
			t.Fatalf("expected second resolve after cooldown, got #%d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for retried resolve")
	}
}

// TestRefCount_ResetBackoff tests ResetBackoff bypasses a scheduled retry cooldown.
func TestRefCount_ResetBackoff(t *testing.T) {
	ctx := context.Background()
	retryErr := errors.New("retry me")
	var calls atomic.Int32
	rc := NewRefCountWithOptions(
		nil,
		true,
		nil,
		nil,
		func(ctx context.Context, released func()) (*int, func(), error) {
			n := int(calls.Add(1))
			if n == 1 {
				return nil, nil, retryErr
			}
			val := n
			return &val, nil, nil
		},
		&Options{
			RetryBackoff: &backoff.Backoff{
				BackoffKind: backoff.BackoffKind_BackoffKind_CONSTANT,
				Constant:    &backoff.Constant{Interval: 1000},
			},
			ShouldRetry: func(err error) bool { return errors.Is(err, retryErr) },
		},
	)
	rc.SetContext(ctx)

	_, rel, err := rc.Resolve(ctx)
	if rel != nil {
		rel()
	}
	if !errors.Is(err, retryErr) {
		t.Fatalf("expected retryable error on first attempt, got %v", err)
	}

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		val, rel, err := rc.Resolve(ctx)
		if rel != nil {
			defer rel()
		}
		if err != nil {
			t.Errorf("unexpected error after reset: %v", err)
			return
		}
		if val == nil || *val != 2 {
			t.Errorf("expected reset-backoff value 2, got %v", val)
		}
	}()

	select {
	case <-doneCh:
		t.Fatal("resolve returned before cooldown was reset")
	case <-time.After(100 * time.Millisecond):
	}

	if !rc.ResetBackoff() {
		t.Fatal("expected ResetBackoff to report a change")
	}

	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for resolve after ResetBackoff")
	}
}

// TestRefCount_ResolveAsRefCount tests using a RefCount.Resolve as the resolver for another RefCount.
func TestRefCount_ResolveAsRefCount(t *testing.T) {
	ctx := context.Background()
	doCallReleased := make(chan struct{})
	rc := NewRefCount(nil, false, nil, nil, func(ctx context.Context, released func()) (*bool, func(), error) {
		go func() {
			<-doCallReleased
			released()
		}()
		ret := true
		return &ret, func() {}, nil
	})

	rc2 := NewRefCount(nil, false, nil, nil, rc.ResolveWithReleased)

	var releasedCalled atomic.Bool
	valProm, ref := rc2.WaitWithReleased(ctx, func() {
		if releasedCalled.Swap(true) {
			t.Fatal("released was called multiple times")
		}
	})
	defer ref.Release()

	rc.SetContext(ctx)
	rc2.SetContext(ctx)
	val, err := valProm.Await(ctx)
	if err != nil {
		t.Fatal(err.Error())
	}
	if val == nil || *val != true {
		t.Fail()
	}
	if releasedCalled.Load() {
		t.Fail()
	}
	close(doCallReleased)
	<-time.After(time.Millisecond * 50)
	if !releasedCalled.Load() {
		t.Fail()
	}
	ref.Release()
}

// TestRefCount_AccessDeadline tests that Access reports a context deadline.
func TestRefCount_AccessDeadline(t *testing.T) {
	// Resolve nothing, so Access waits until its context ends.
	rc := NewRefCount(context.Background(), false, nil, nil, func(ctx context.Context, released func()) (*int, func(), error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := rc.Access(ctx, func(ctx context.Context, val *int) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded but got %v", err)
	}
}
