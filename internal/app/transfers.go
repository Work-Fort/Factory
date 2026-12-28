// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"sync"

	"github.com/Work-Fort/Factory/internal/domain"
)

// direction is where a transfer goes.
type direction int

const (
	replication direction = iota // from the disk to object storage
	hydration                    // back
)

// errRemoved is the cause of a transfer's end when its blob is being deleted.
var errRemoved = errors.New("the blob is being deleted")

// transfer is a copy under way.
type transfer struct {
	key  domain.BlobKey
	to   direction
	ctx  context.Context // ends early when the blob is deleted
	stop context.CancelCauseFunc
	done chan struct{}
}

// stopped reports whether it was ended because its blob is being deleted.
func (t *transfer) stopped() bool { return errors.Is(context.Cause(t.ctx), errRemoved) }

// scope is a blob, or a whole repository without a digest.
type scope struct {
	repo   domain.ImageRepoID
	digest domain.Digest
}

func (s scope) covers(k domain.BlobKey) bool {
	return s.repo == k.RepoID && (s.digest == "" || s.digest == k.Digest)
}

// transfers knows the copies under way, so that they can be stopped before their
// blob is deleted: a late write would bring it back.
type transfers struct {
	wake chan struct{} // there may be something to do

	mu     sync.Mutex
	active map[*transfer]bool
	closed map[*scope]bool // being deleted: nothing may begin
	wanted map[domain.BlobKey]wish
	pulled []domain.BlobKey // of wanted, those that someone waits for
	others []domain.BlobKey // and those that are only to be there again
}

// wish is a blob to be fetched to the disk.
type wish struct {
	generation int64
	pulled     bool
}

func newTransfers() *transfers {
	return &transfers{wake: make(chan struct{}, 1), active: map[*transfer]bool{}, closed: map[*scope]bool{}, wanted: map[domain.BlobKey]wish{}}
}

func (t *transfers) nudge() {
	select {
	case t.wake <- struct{}{}:
	default: // it is awake
	}
}

// maxWanted bounds the memory for blobs to fetch. More are fetched when they are
// pulled again.
const maxWanted = 4096

// want asks for a blob to be fetched to the disk because it was pulled, once
// however often it is asked. Such blobs go before those of restore.
func (t *transfers) want(key domain.BlobKey, generation int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running(key, hydration) {
		return
	}
	if !t.wanted[key].pulled {
		if len(t.pulled) >= maxWanted {
			return
		}
		t.pulled = append(t.pulled, key)
	}
	t.wanted[key] = wish{generation, true}
	t.nudge()
}

// restore asks for a blob to be fetched to the disk when no pull waits for one.
// There is no limit, since an admin asks for all of them at once.
func (t *transfers) restore(key domain.BlobKey, generation int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, known := t.wanted[key]; known || t.running(key, hydration) {
		return
	}
	t.others = append(t.others, key)
	t.wanted[key] = wish{generation, false}
	t.nudge()
}

// next takes the first blob that is wanted.
func (t *transfers) next() (key domain.BlobKey, generation int64, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, queue := range []*[]domain.BlobKey{&t.pulled, &t.others} {
		for len(*queue) > 0 {
			key, *queue = (*queue)[0], (*queue)[1:]
			if w, wanted := t.wanted[key]; wanted { // or it was pulled out of turn
				delete(t.wanted, key)
				return key, w.generation, true
			}
		}
	}
	return key, 0, false
}

// running needs the lock.
func (t *transfers) running(key domain.BlobKey, to direction) bool {
	for a := range t.active {
		if a.key == key && a.to == to {
			return true
		}
	}
	return false
}

// replicating reports whether a blob is on its way to object storage.
func (t *transfers) replicating(key domain.BlobKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.running(key, replication)
}

func (t *transfers) count(to direction) (n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for a := range t.active {
		if a.to == to {
			n++
		}
	}
	return n
}

// begin returns nil if the blob is being deleted or already copied that way.
// Whoever gets a transfer has to end it.
func (t *transfers) begin(ctx context.Context, key domain.BlobKey, to direction) *transfer {
	t.mu.Lock()
	defer t.mu.Unlock()
	for s := range t.closed {
		if s.covers(key) {
			return nil
		}
	}
	if t.running(key, to) {
		return nil
	}
	out := &transfer{key: key, to: to, done: make(chan struct{})}
	out.ctx, out.stop = context.WithCancelCause(ctx)
	t.active[out] = true
	return out
}

func (t *transfers) end(a *transfer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, a)
	a.stop(nil)
	close(a.done)
}

// stop ends the transfers in s, waits until they have, and lets none begin until
// release. It reports whether it cut off a replication. The caller must not hold
// the lock of the repository, which a hydration takes to end.
func (t *transfers) stop(s scope) (cut bool, release func()) {
	var ending []*transfer
	t.mu.Lock()
	t.closed[&s] = true
	for a := range t.active {
		if s.covers(a.key) {
			a.stop(errRemoved)
			ending = append(ending, a)
			cut = cut || a.to == replication
		}
	}
	t.mu.Unlock()
	for _, a := range ending {
		<-a.done
	}
	return cut, func() {
		t.mu.Lock()
		delete(t.closed, &s)
		t.mu.Unlock()
		t.nudge()
	}
}
