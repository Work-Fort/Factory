// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"sync"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// barrier keeps garbage collection and changes apart, in all repositories. Any
// number of changes run together; a collection runs alone.
//
// It is the outermost of the locks. Whoever has entered takes no second turn,
// and never waits for a client.
type barrier struct {
	patience time.Duration // how long a change waits for a collection

	mu      sync.Mutex
	changes int
	idle    chan struct{} // closed when the last change has left; nil unless waited for
	open    chan struct{} // closed when the collection has ended; nil without one
}

// enter begins a change. While garbage is collected it waits, but only so long,
// and then fails with ErrCollecting.
func (b *barrier) enter(ctx context.Context) (leave func(), err error) {
	timer := time.NewTimer(b.patience)
	defer timer.Stop()
	for {
		b.mu.Lock()
		open := b.open
		if open == nil {
			b.changes++
			b.mu.Unlock()
			return b.leave, nil
		}
		b.mu.Unlock()
		select {
		case <-open:
		case <-timer.C:
			return nil, domain.ErrCollecting
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (b *barrier) leave() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.changes--; b.changes == 0 && b.idle != nil {
		close(b.idle)
		b.idle = nil
	}
}

// close holds new changes back and waits for those that have begun. While
// another has closed it, it fails with ErrCollecting.
func (b *barrier) close(ctx context.Context) (reopen func(), err error) {
	b.mu.Lock()
	if b.open != nil {
		b.mu.Unlock()
		return nil, domain.ErrCollecting
	}
	open := make(chan struct{})
	b.open = open
	idle := make(chan struct{})
	if b.changes == 0 {
		close(idle)
	} else {
		b.idle = idle
	}
	b.mu.Unlock()
	reopen = func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.open, b.idle = nil, nil
		close(open)
	}
	select {
	case <-idle:
		return reopen, nil
	case <-ctx.Done():
		reopen()
		return nil, ctx.Err()
	}
}
