package server

import "sync/atomic"

// lateBound holds an optional dependency that a Set* method installs on a
// Server which may already be serving. Every read is one atomic Load, so a
// handler sees either the old value or the new one, never a torn interface
// word pair -- the plain field assignment these setters used to do raced
// every in-flight request that read the field (2026-12-21 race audit F-5).
//
// A handler must Load once per request and use that value throughout:
// "check nil, then call through the field again" would let a concurrent
// SetX(nil) slip in between.
type lateBound[T any] struct {
	p atomic.Pointer[T]
}

// Store installs v. Storing the zero value (a nil interface) clears it.
func (b *lateBound[T]) Store(v T) { b.p.Store(&v) }

// Load returns the installed value, or the zero value when none was ever
// installed.
func (b *lateBound[T]) Load() T {
	if p := b.p.Load(); p != nil {
		return *p
	}
	var zero T
	return zero
}
