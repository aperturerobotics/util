// Package refcount resolves a value while references to it are held.
//
// A RefCount runs its resolver when the first reference is added and its
// context is set, and publishes the value to every reference and to optional
// target containers. When the last reference is released it cancels the
// resolver and releases the value, unless keepUnref keeps a successful value
// resolved. A resolver calls its released callback when the value becomes
// invalid, and Invalidate does the same from outside; either starts a new
// resolution if references remain. With Options.RetryBackoff, an error that
// ShouldRetry accepts waits out a backoff and retries instead of becoming
// the cached error, and ResetBackoff ends the wait early.
package refcount

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aperturerobotics/util/backoff"
	cbackoff "github.com/aperturerobotics/util/backoff/cbackoff"
	"github.com/aperturerobotics/util/broadcast"
	"github.com/aperturerobotics/util/ccontainer"
	"github.com/aperturerobotics/util/promise"
)

// RefCountResolver resolves a value within a RefCount container.
//
// Accepts a released callback which can be called when the returned value is invalid.
// Returns a release function which will be called when the returned value is no longer needed.
type RefCountResolver[T comparable] func(ctx context.Context, released func()) (T, func(), error)

// Options configures optional RefCount behavior.
type Options struct {
	// RetryBackoff configures cooldowns between retryable failures.
	RetryBackoff *backoff.Backoff
	// ShouldRetry returns true when the error should enter backoff instead of
	// becoming the stable cached error.
	ShouldRetry func(error) bool
	// RetryDelay adjusts the fallback retry delay chosen by RetryBackoff.
	RetryDelay func(error, time.Duration) time.Duration
}

// RefCount is a refcount driven object container.
// Wraps a ccontainer with a ref count mechanism.
// When there are no references, the container contents are released.
type RefCount[T comparable] struct {
	// ctx contains the root context
	// can be nil
	ctx context.Context
	// keepUnref sets if the value should be kept if there are zero references.
	keepUnref bool
	// target is the target ccontainer
	target *ccontainer.CContainer[T]
	// targetErr is the destination for resolution errors
	targetErr *ccontainer.CContainer[*error]
	// resolver is the resolver function
	// returns the value and a release function
	// call the released callback if the value is no longer valid.
	resolver RefCountResolver[T]
	// opts configures optional retry behavior.
	opts *Options
	// mtx guards below fields
	mtx sync.Mutex
	// refs is the list of references.
	refs map[*Ref[T]]struct{}
	// resolveCtx is the resolution context.
	resolveCtx context.Context
	// resolveCtxCancel cancels resolveCtx
	resolveCtxCancel context.CancelFunc
	// invalidatePending indicates the current unresolved value should be
	// discarded and a single follow-up resolve should run after it exits.
	invalidatePending bool
	// backoffPending indicates the active resolver is sleeping before retry.
	backoffPending bool
	// nonce is incremented when starting/stopping the resolver
	nonce uint32
	// waitCh is a channel to wait before starting next resolve
	// may be nil
	waitCh chan struct{}
	// retryBo is the constructed retry backoff.
	retryBo cbackoff.BackOff
	// retryAt is the next time a retryable attempt may start.
	retryAt time.Time
	// resolved indicates the value is set
	resolved bool
	// value is the current value
	value T
	// valueErr is the current value error.
	valueErr error
	// valueRel releases the current value.
	valueRel func()
}

// RefLike is an interface implemented by Ref.
type RefLike interface {
	// Release releases the reference.
	Release()
}

// Ref is a reference to a RefCount.
type Ref[T comparable] struct {
	rc  *RefCount[T]
	rel atomic.Bool
	cb  func(resolved bool, val T, err error)
}

// Release releases the reference.
func (k *Ref[T]) Release() {
	if k.rel.Swap(true) {
		return
	}
	k.rc.removeRef(k)
}

// NewRefCount builds a new RefCount.
//
// ctx, target and targetErr can be empty
//
// keepUnref sets if the value should be kept if there are zero references.
// resolver is the resolver function
// returns the value and a release function
// call the released callback if the value is no longer valid.
func NewRefCount[T comparable](
	ctx context.Context,
	keepUnref bool,
	target *ccontainer.CContainer[T],
	targetErr *ccontainer.CContainer[*error],
	resolver RefCountResolver[T],
) *RefCount[T] {
	return NewRefCountWithOptions(ctx, keepUnref, target, targetErr, resolver, nil)
}

// NewRefCountWithOptions builds a new RefCount with optional retry behavior.
func NewRefCountWithOptions[T comparable](
	ctx context.Context,
	keepUnref bool,
	target *ccontainer.CContainer[T],
	targetErr *ccontainer.CContainer[*error],
	resolver RefCountResolver[T],
	opts *Options,
) *RefCount[T] {
	return &RefCount[T]{
		ctx:       ctx,
		keepUnref: keepUnref,
		target:    target,
		targetErr: targetErr,
		resolver:  resolver,
		opts:      opts,
		refs:      make(map[*Ref[T]]struct{}),
	}
}

// WaitRefCountContainer waits for a RefCount container handling errors.
// targetErr can be nil.
func WaitRefCountContainer[T comparable](
	ctx context.Context,
	target *ccontainer.CContainer[T],
	targetErr *ccontainer.CContainer[*error],
) (T, error) {
	var errCh chan error
	if targetErr != nil {
		errCh = make(chan error, 1)
		go func() {
			outErr, _ := targetErr.WaitValue(ctx, errCh)
			if outErr != nil && *outErr != nil {
				select {
				case errCh <- *outErr:
				default:
				}
			}
		}()
	}
	return target.WaitValue(ctx, errCh)
}

// SetContext updates the context to use for the RefCount container resolution.
// If ctx=nil the RefCount will wait until ctx != nil to start.
// This also restarts resolution, if there are any refs.
// Returns if the context was updated.
func (r *RefCount[T]) SetContext(ctx context.Context) bool {
	var updated bool
	r.mtx.Lock()
	if r.ctx != ctx {
		r.ctx = ctx
		r.startResolveLocked(r.nextResolveDelayLocked())
		updated = true
	}
	r.mtx.Unlock()
	return updated
}

// ClearContext clears the context and shuts down all routines.
func (r *RefCount[T]) ClearContext() {
	_ = r.SetContext(nil)
}

// Invalidate clears the current resolved value and restarts resolution if
// references are still held.
func (r *RefCount[T]) Invalidate() bool {
	var changed bool
	r.mtx.Lock()
	if r.resolved {
		r.startResolveLocked(r.nextResolveDelayLocked())
		changed = true
	} else if r.resolveCtxCancel != nil && !r.invalidatePending {
		r.invalidatePending = true
		r.resolveCtxCancel()
		changed = true
	} else if r.resolveCtxCancel == nil && len(r.refs) != 0 && r.ctx != nil {
		r.startResolveLocked(r.nextResolveDelayLocked())
		changed = true
	}
	r.mtx.Unlock()
	return changed
}

// ResetBackoff clears the retry cooldown and starts the next resolve
// immediately if callers are waiting behind a retry backoff.
func (r *RefCount[T]) ResetBackoff() bool {
	var changed bool
	r.mtx.Lock()
	if r.opts == nil || r.opts.RetryBackoff == nil {
		r.mtx.Unlock()
		return false
	}
	if !r.retryAt.IsZero() {
		r.retryAt = time.Time{}
		changed = true
	}
	if r.retryBo != nil {
		r.retryBo.Reset()
	}
	if r.backoffPending {
		r.startResolveLocked(0)
		changed = true
	} else if !r.resolved && r.resolveCtxCancel == nil && len(r.refs) != 0 && r.ctx != nil {
		r.startResolveLocked(0)
		changed = true
	}
	r.mtx.Unlock()
	return changed
}

// AddRef adds a reference to the RefCount container.
// cb is an optional callback to call when the value changes.
// the callback will be called with an empty value when the value becomes empty.
func (r *RefCount[T]) AddRef(cb func(resolved bool, val T, err error)) *Ref[T] {
	r.mtx.Lock()
	nref := &Ref[T]{rc: r, cb: cb}
	r.refs[nref] = struct{}{}
	if len(r.refs) == 1 && !r.resolved {
		r.startResolveLocked(r.nextResolveDelayLocked())
	} else if r.resolved && nref.cb != nil {
		nref.cb(true, r.value, r.valueErr)
	}
	r.mtx.Unlock()
	return nref
}

// AddRefPromise adds a reference and returns a promise with the value.
func (r *RefCount[T]) AddRefPromise() (promise.PromiseLike[T], *Ref[T]) {
	promCtr := promise.NewPromiseContainer[T]()
	ref := r.AddRef(func(resolved bool, val T, err error) {
		if !resolved {
			promCtr.SetPromise(nil)
		} else {
			promCtr.SetResult(val, err)
		}
	})
	return promCtr, ref
}

// Wait adds a reference and waits for a value.
// Returns the value, reference, and any error.
// If err != nil, value and reference will be nil.
func (r *RefCount[T]) Wait(ctx context.Context) (T, *Ref[T], error) {
	prom, ref := r.AddRefPromise()
	val, err := prom.Await(ctx)
	if err != nil {
		ref.Release()
		return val, nil, err
	}
	return val, ref, nil
}

// WaitWithReleased adds a reference, waits for a value, returns the value and a release function.
// Calls the released callback (if set) when the value or reference is released.
// Note: it's very unlikely, but still possible, that released will be called before the promise resolves.
// Note: released will always be called from a new goroutine.
func (r *RefCount[T]) WaitWithReleased(ctx context.Context, released func()) (promise.PromiseLike[T], *Ref[T]) {
	prom := promise.NewPromise[T]()
	// fields guarded by r.mtx
	var currResolved bool
	var currNonce uint32
	var callReleasedOnce sync.Once
	// refSet is closed once ref is assigned. AddRef can call the callback
	// before it returns, and a later state change under r.mtx can start the
	// release goroutine before the assignment below is visible to it.
	refSet := make(chan struct{})
	var ref *Ref[T]
	ref = r.AddRef(func(resolved bool, val T, err error) {
		// note: r.mtx is held while calling this function.
		// check if state is different, if we returned already.
		if currResolved {
			if !resolved || r.nonce != currNonce {
				callReleasedOnce.Do(func() {
					go func() {
						<-refSet
						ref.Release()
						if released != nil {
							released()
						}
					}()
				})
			}
			return
		}
		if resolved || err != nil {
			currResolved = true
			currNonce = r.nonce
			prom.SetResult(val, err)
		}
	})
	close(refSet)
	return prom, ref
}

// Resolve adds a reference and waits for a value.
// Returns the value, release function, and any error.
// If err != nil, value and reference will be nil.
func (r *RefCount[T]) Resolve(ctx context.Context) (T, func(), error) {
	val, ref, err := r.Wait(ctx)
	if err != nil {
		return val, nil, err
	}
	return val, ref.Release, nil
}

// ResolveWithReleased adds a reference, waits for a value, returns the value and a release function.
// Calls the released callback (if set) when the value or reference is released.
// Note: it's very unlikely, but still possible, that released will be called before the promise resolves.
// Note: released will always be called from a new goroutine.
// Note: this matches the signature of the refcount resolver function.
func (r *RefCount[T]) ResolveWithReleased(ctx context.Context, released func()) (T, func(), error) {
	prom, ref := r.WaitWithReleased(ctx, released)
	val, err := prom.Await(ctx)
	if err != nil {
		ref.Release()
		return val, nil, err
	}
	return val, ref.Release, nil
}

// Access adds a reference, waits for a value, and calls the callback.
// Releases the reference once the callback has returned.
// The context will be canceled if the value is removed / changed.
// Returns the context's error once ctx ends, so a deadline stays distinguishable
// from a cancellation.
// The callback may be restarted if the context is canceled and a new value is resolved.
// ctx and cb cannot be nil.
func (r *RefCount[T]) Access(ctx context.Context, cb func(ctx context.Context, val T) error) error {
	var bcast broadcast.Broadcast
	var currVal T
	var currErr error
	var currResolved bool
	var currNonce uint32
	var currComplete bool

	ref := r.AddRef(func(nowResolved bool, nowVal T, nowErr error) {
		bcast.HoldLock(func(broadcast func(), getWaitCh func() <-chan struct{}) {
			if nowResolved != currResolved || nowVal != currVal || nowErr != currErr {
				currVal = nowVal
				currErr = nowErr
				currResolved = nowResolved
				currNonce++
				broadcast()
			}
		})
	})
	defer ref.Release()

	for {
		// get the current state
		var val T
		var err error
		var resolved bool
		var nonce uint32
		var complete bool
		var waitCh <-chan struct{}
		bcast.HoldLock(func(broadcast func(), getWaitCh func() <-chan struct{}) {
			// mark the nonce has increased to ensure we release the correct value later.
			currNonce++
			// snapshot current state
			val, err, resolved, nonce, complete = currVal, currErr, currResolved, currNonce, currComplete
			waitCh = getWaitCh()
		})
		if err != nil || complete {
			return err
		}

		// if we have a value currently, call the callback.
		if resolved {
			cbCtx, cbCancel := context.WithCancel(ctx)

			// start a goroutine to wait until waitCh closes and cancel the ctx.
			go func() {
				select {
				case <-ctx.Done():
				case <-cbCtx.Done():
				case <-waitCh:
					cbCancel()
				}
			}()

			cbErr := func() error {
				defer cbCancel()
				return cb(cbCtx, val)
			}()

			// stop here if the context is canceled
			if err := ctx.Err(); err != nil {
				return err
			}

			// return now if the nonce is the same (nothing changed)
			var sameNonce bool
			bcast.HoldLock(func(broadcast func(), getWaitCh func() <-chan struct{}) {
				sameNonce = currNonce == nonce
			})
			if sameNonce {
				return cbErr
			}
		}

		// wait for something to change
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCh:
		}
	}
}

// removeRef removes a reference and shuts down if no refs remain.
func (r *RefCount[T]) removeRef(ref *Ref[T]) {
	r.mtx.Lock()
	lenBefore := len(r.refs)
	delete(r.refs, ref)
	lenAfter := len(r.refs)
	if lenAfter < lenBefore && lenAfter == 0 {
		if !r.keepUnref {
			r.shutdownLocked(true)
		} else if r.resolved && r.valueErr == nil {
			// Keep the successfully resolved value hot while unreferenced.
		} else if !r.retryAt.IsZero() || r.backoffPending {
			r.stopResolveLocked()
		} else {
			r.shutdownLocked(true)
		}
	}
	r.mtx.Unlock()
}

// stopResolveLocked cancels the active resolve/backoff without clearing cached state.
// expects mtx is locked by caller
func (r *RefCount[T]) stopResolveLocked() {
	if r.resolveCtxCancel != nil {
		r.nonce++
		r.resolveCtxCancel()
		r.resolveCtx, r.resolveCtxCancel = nil, nil
	}
	r.invalidatePending = false
	r.backoffPending = false
}

// shutdownLocked shuts down the resolver and clears state.
// expects mtx is locked by caller
func (r *RefCount[T]) shutdownLocked(clearRetry bool) {
	r.stopResolveLocked()
	r.clearResolvedStateLocked()
	if clearRetry {
		r.resetRetryLocked()
	}
}

// clearResolvedStateLocked clears the resolved state.
// expects mtx is locked by caller
func (r *RefCount[T]) clearResolvedStateLocked() {
	if r.resolved {
		r.resolved = false
		if r.valueErr != nil {
			r.valueErr = nil
			if r.targetErr != nil {
				r.targetErr.SetValue(nil)
			}
		}
		var empty T
		if r.value != empty {
			r.value = empty
			if r.target != nil {
				r.target.SetValue(empty)
			}
		}
		r.callRefCbsLocked(false, empty, nil)
	}
	if r.valueRel != nil {
		r.valueRel()
		r.valueRel = nil
	}
}

// startResolveLocked starts the resolve goroutine.
// expects caller to lock mutex.
func (r *RefCount[T]) startResolveLocked(delay time.Duration) {
	r.stopResolveLocked()
	r.clearResolvedStateLocked()
	if r.ctx == nil || len(r.refs) == 0 {
		return
	}
	waitCh := r.waitCh
	doneCh := make(chan struct{})
	r.waitCh = doneCh
	//nolint:gosec // resolveCtxCancel is stored on RefCount and canceled by stopResolveLocked or resolver completion.
	r.resolveCtx, r.resolveCtxCancel = context.WithCancel(r.ctx)
	r.backoffPending = delay > 0
	nonce := r.nonce
	go r.resolve(r.resolveCtx, waitCh, doneCh, nonce, delay)
}

// resolve is the goroutine to resolve the value to the container.
func (r *RefCount[T]) resolve(
	ctx context.Context,
	waitCh,
	doneCh chan struct{},
	nonce uint32,
	delay time.Duration,
) {
	defer close(doneCh)

	// Preserve the resolver completion chain even when this queued attempt is
	// canceled. Its successor must wait for predecessor cleanup, and the
	// cancellation must reach the invalidation handling below.
	if waitCh != nil {
		<-waitCh
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			r.mtx.Lock()
			defer r.mtx.Unlock()
			if r.nonce != nonce {
				return
			}
			r.backoffPending = false
			if r.invalidatePending {
				r.invalidatePending = false
				r.startResolveLocked(r.nextResolveDelayLocked())
				return
			}
			r.resolveCtx, r.resolveCtxCancel = nil, nil
			return
		case <-timer.C:
		}
		r.mtx.Lock()
		if r.nonce != nonce {
			r.mtx.Unlock()
			return
		}
		r.backoffPending = false
		r.mtx.Unlock()
	}

	released := func() {
		resolveAfterRelease := func(lock bool) {
			if lock {
				r.mtx.Lock()
			}
			defer r.mtx.Unlock()
			if r.nonce == nonce {
				// calls shutdown internally
				r.startResolveLocked(r.nextResolveDelayLocked())
			}
		}

		if r.mtx.TryLock() {
			resolveAfterRelease(false)
		} else {
			go resolveAfterRelease(true)
		}
	}

	val, valRel, err := r.resolver(ctx, released)

	r.mtx.Lock()
	defer r.mtx.Unlock()

	// assert we are still the resolver
	if r.nonce != nonce {
		if valRel != nil {
			defer valRel()
		}
		return
	}
	if r.invalidatePending {
		r.invalidatePending = false
		if valRel != nil {
			defer valRel()
		}
		r.startResolveLocked(r.nextResolveDelayLocked())
		return
	}
	if err != nil && r.shouldRetryLocked(err) {
		bo := r.getRetryBackoffLocked()
		delay := bo.NextBackOff()
		if delay != cbackoff.Stop {
			if r.opts != nil && r.opts.RetryDelay != nil {
				delay = r.opts.RetryDelay(err, delay)
			}
			var empty T
			r.callRefCbsLocked(true, empty, err)
			if r.targetErr != nil {
				r.targetErr.SetValue(nil)
			}
			if valRel != nil {
				defer valRel()
			}
			if delay < 0 {
				delay = 0
			}
			if delay > 0 {
				r.retryAt = time.Now().Add(delay)
			} else {
				r.retryAt = time.Time{}
			}
			r.resolveCtx, r.resolveCtxCancel = nil, nil
			if len(r.refs) != 0 && r.ctx != nil {
				r.startResolveLocked(delay)
			}
			return
		}
	}
	r.resetRetryLocked()

	// store the value and/or error
	r.resolved = true
	r.value, r.valueErr = val, err
	r.valueRel = valRel
	r.resolveCtx, r.resolveCtxCancel = nil, nil
	if err != nil {
		if r.targetErr != nil {
			r.targetErr.SetValue(&err)
		}
	} else {
		if r.targetErr != nil {
			r.targetErr.SetValue(nil)
		}
		if r.target != nil {
			r.target.SetValue(val)
		}
	}
	r.callRefCbsLocked(true, val, err)
}

// callRefCbsLocked calls the reference callbacks.
func (r *RefCount[T]) callRefCbsLocked(resolved bool, val T, err error) {
	for ref := range r.refs {
		if ref.cb != nil {
			ref.cb(resolved, val, err)
		}
	}
}

// nextResolveDelayLocked returns the current retry cooldown delay.
// expects mtx is locked by caller
func (r *RefCount[T]) nextResolveDelayLocked() time.Duration {
	if r.retryAt.IsZero() {
		return 0
	}
	delay := time.Until(r.retryAt)
	if delay < 0 {
		return 0
	}
	return delay
}

// getRetryBackoffLocked returns the constructed retry backoff.
// expects mtx is locked by caller
func (r *RefCount[T]) getRetryBackoffLocked() cbackoff.BackOff {
	if r.retryBo == nil && r.opts != nil && r.opts.RetryBackoff != nil {
		r.retryBo = r.opts.RetryBackoff.Construct()
	}
	return r.retryBo
}

// resetRetryLocked clears retry cooldown state.
// expects mtx is locked by caller
func (r *RefCount[T]) resetRetryLocked() {
	r.retryAt = time.Time{}
	if r.retryBo != nil {
		r.retryBo.Reset()
	}
}

// shouldRetryLocked returns whether err should enter retry backoff.
// expects mtx is locked by caller
func (r *RefCount[T]) shouldRetryLocked(err error) bool {
	if err == nil || r.opts == nil || r.opts.RetryBackoff == nil {
		return false
	}
	if r.opts.ShouldRetry == nil {
		return true
	}
	return r.opts.ShouldRetry(err)
}

// _ is a type assertion
var _ RefLike = (*Ref[*struct{}])(nil)
