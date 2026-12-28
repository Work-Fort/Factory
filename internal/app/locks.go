// SPDX-License-Identifier: Apache-2.0

package app

import (
	"sync"

	"github.com/Work-Fort/Factory/internal/domain"
)

// locks holds a lock per ID, for as long as someone uses it.
type locks struct {
	mu   sync.Mutex
	byID map[string]*lock
}

type lock struct {
	sync.RWMutex
	users int
}

func newLocks() *locks { return &locks{byID: map[string]*lock{}} }

func (l *locks) get(id string) *lock {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.byID[id]
	if k == nil {
		k = &lock{}
		l.byID[id] = k
	}
	k.users++
	return k
}

func (l *locks) put(id string, k *lock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if k.users--; k.users == 0 {
		delete(l.byID, id)
	}
}

// alone waits for everyone else, and returns the release.
func (l *locks) alone(id string) func() {
	k := l.get(id)
	k.Lock()
	return func() { k.Unlock(); l.put(id, k) }
}

// shared waits only for those who want to be alone.
func (l *locks) shared(id string) func() {
	k := l.get(id)
	k.RLock()
	return func() { k.RUnlock(); l.put(id, k) }
}

// slots counts the transfers under way.
type slots struct {
	mu   sync.Mutex
	used int
}

// take fails with ErrBusy when limit are taken. The limit can change meanwhile.
func (s *slots) take(limit int) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used >= limit {
		return nil, domain.ErrBusy
	}
	s.used++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.used--
	}), nil
}

func (s *slots) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}
