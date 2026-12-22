package main

import (
	"sync"
	"time"
)

// sampleCache merges simultaneous reads of a single device resource. The load
// function must have a bounded runtime. Returned samples are read-only.
type sampleCache[T any] struct {
	mu     sync.Mutex
	value  T
	expiry time.Time
}

func (c *sampleCache[T]) read(ttl time.Duration, load func() T) T {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !time.Now().Before(c.expiry) {
		c.value = load()
		c.expiry = time.Now().Add(ttl)
	}
	return c.value
}

func (c *sampleCache[T]) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero T
	c.value = zero
	c.expiry = time.Time{}
}
