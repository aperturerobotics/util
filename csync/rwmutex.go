package csync

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/aperturerobotics/util/broadcast"
	"github.com/pkg/errors"
)

// RWMutex implements a RWMutex with a Broadcast.
// Implements a RWMutex that accepts a Context.
// An empty value RWMutex{} is valid.
type RWMutex struct {
	// bcast is broadcast when below fields change
	bcast broadcast.Broadcast
	// nreaders is the number of active readers
	nreaders int
	// writing indicates there's a write tx active
	writing bool
	// writeWaiting indicates the number of waiting write tx
	writeWaiting int
}

// rwMutexHold is one Lock or TryLock request and its release function.
type rwMutexHold struct {
	m     *RWMutex
	write bool
	// status tracks the request through waiting, holding and released states.
	// 0: waiting for lock
	// 1: locked
	// 2: unlocked (released)
	status atomic.Int32
}

// release releases a held slot or withdraws a waiting writer. Safe to call
// more than once; only the first call has an effect.
func (h *rwMutexHold) release() {
	// Mark the request released, returning if an earlier call already did.
	pre := h.status.Swap(2)
	if pre == 2 {
		return
	}

	// Publish changes that allow another waiting request to proceed.
	m := h.m
	l := m.bcast.Lock()
	if pre == 0 {
		// 0: waiting for lock
		if h.write {
			m.writeWaiting--
			if m.writeWaiting == 0 && !m.writing {
				l.Broadcast()
			}
		}
	} else {
		// 1: we have the lock
		if h.write {
			m.writing = false
		} else {
			m.nreaders--
		}
		l.Broadcast()
	}
	l.Unlock()
}

// Lock attempts to hold a lock on the RWMutex.
// Returns a lock release function or an error.
// A single writer OR many readers can hold Lock at a time.
// If a writer is waiting to lock, readers will wait for it.
//
// An uncontended Lock and its release allocate only the request and its
// release function: the broadcast lock is held through a Locked guard rather
// than callbacks, and a wait channel is made only when the request must wait.
func (m *RWMutex) Lock(ctx context.Context, write bool) (func(), error) {
	// Try to take the lock, or register as waiting.
	h := &rwMutexHold{m: m, write: write}
	var waitCh <-chan struct{}
	l := m.bcast.Lock()
	if write {
		if m.nreaders != 0 || m.writing {
			m.writeWaiting++
			waitCh = l.WaitCh()
		} else {
			m.writing = true
			h.status.Store(1)
		}
	} else if !m.writing && m.writeWaiting == 0 {
		m.nreaders++
		h.status.Store(1)
	} else {
		waitCh = l.WaitCh()
	}
	l.Unlock()

	// fast path: we locked the mutex
	if h.status.Load() == 1 {
		return h.release, nil
	}

	// slow path: watch for changes
	for {
		select {
		case <-ctx.Done():
			h.release()
			return nil, context.Canceled
		case <-waitCh:
		}

		// Retry under the broadcast lock, or wait for the next change.
		l := m.bcast.Lock()
		if write {
			if m.nreaders == 0 && !m.writing {
				m.writeWaiting--
				m.writing = true
				h.status.Store(1)
			} else {
				waitCh = l.WaitCh()
			}
		} else if !m.writing && m.writeWaiting == 0 {
			m.nreaders++
			h.status.Store(1)
		} else {
			waitCh = l.WaitCh()
		}
		l.Unlock()

		if h.status.Load() == 1 {
			return h.release, nil
		}
	}
}

// TryLock attempts to hold a lock on the RWMutex.
// Returns a lock release function or nil if the lock could not be grabbed.
// A single writer OR many readers can hold Lock at a time.
// If a writer is waiting to lock, readers will wait for it.
func (m *RWMutex) TryLock(write bool) (func(), bool) {
	// Take the lock only if no other request blocks it.
	locked := false
	l := m.bcast.Lock()
	if write {
		if m.nreaders == 0 && !m.writing {
			m.writing = true
			locked = true
		}
	} else if !m.writing && m.writeWaiting == 0 {
		m.nreaders++
		locked = true
	}
	l.Unlock()

	// we failed to lock the mutex
	if !locked {
		return nil, false
	}

	// Return the release of the held slot.
	h := &rwMutexHold{m: m, write: write}
	h.status.Store(1)
	return h.release, true
}

// Locker returns an RWMutexLocker that uses context.Background to write lock the RWMutex.
func (m *RWMutex) Locker() sync.Locker {
	return &RWMutexLocker{m: m, write: true}
}

// RLocker returns an RWMutexLocker that uses context.Background to read lock the RWMutex.
func (m *RWMutex) RLocker() sync.Locker {
	return &RWMutexLocker{m: m, write: false}
}

// RWMutexLocker implements Locker for a RWMutex.
type RWMutexLocker struct {
	m     *RWMutex
	write bool
	mtx   sync.Mutex
	rels  []func()
}

// Lock implements the sync.Locker interface.
func (l *RWMutexLocker) Lock() {
	release, err := l.m.Lock(context.Background(), l.write)
	if err != nil {
		panic(errors.Wrap(err, "csync: failed RWMutexLocker Lock"))
	}
	l.mtx.Lock()
	l.rels = append(l.rels, release)
	l.mtx.Unlock()
}

// Unlock implements the sync.Locker interface.
func (l *RWMutexLocker) Unlock() {
	l.mtx.Lock()
	if len(l.rels) == 0 {
		l.mtx.Unlock()
		panic("csync: unlock of unlocked RWMutexLocker")
	}
	rel := l.rels[len(l.rels)-1]
	if len(l.rels) == 1 {
		l.rels = nil
	} else {
		l.rels[len(l.rels)-1] = nil
		l.rels = l.rels[:len(l.rels)-1]
	}
	l.mtx.Unlock()
	rel()
}

// _ is a type assertion
var _ sync.Locker = (*RWMutexLocker)(nil)
