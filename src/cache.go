// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"context"
	"sync"
	"time"
)

// CacheState describes how a cached value was served.
type CacheState int

const (
	CacheMiss CacheState = iota
	CacheHit
	CacheStale
)

func (s CacheState) String() string {
	switch s {
	case CacheHit:
		return "HIT"
	case CacheStale:
		return "STALE"
	default:
		return "MISS"
	}
}

const cacheWorkTimeout = 30 * time.Second

type Cache struct {
	mu         sync.Mutex
	ttl        time.Duration
	revalidate time.Duration
	stale      time.Duration
	max        int
	items      map[string]*cacheItem
	flights    map[string]*flight
}

type cacheItem struct {
	val       any
	expires   time.Time
	nextCheck time.Time
}

type flight struct {
	done chan struct{}
	val  any
	err  error
}

func NewCache(ttl, revalidate, staleTTL time.Duration, max int) *Cache {
	if revalidate <= 0 || revalidate > ttl {
		revalidate = ttl
	}
	return &Cache{
		ttl:        ttl,
		revalidate: revalidate,
		stale:      staleTTL,
		max:        max,
		items:      make(map[string]*cacheItem),
		flights:    make(map[string]*flight),
	}
}

func (c *Cache) Do(ctx context.Context, key string, load func(context.Context) (any, error)) (any, CacheState, error) {
	now := time.Now()

	c.mu.Lock()
	if it, ok := c.items[key]; ok {
		if now.Before(it.nextCheck) {
			c.mu.Unlock()
			return it.val, CacheHit, nil
		}
		if now.Before(it.expires.Add(c.stale)) {
			c.startRefreshLocked(key, load)
			c.mu.Unlock()
			return it.val, CacheStale, nil
		}
		delete(c.items, key)
	}

	// A background refresh may already be running for this key, wait for it
	// instead of issuing a duplicate upstream call.
	if f, ok := c.flights[key]; ok {
		c.mu.Unlock()
		select {
		case <-f.done:
			if f.err != nil {
				return nil, CacheMiss, f.err
			}
			return f.val, CacheStale, nil
		case <-ctx.Done():
			return nil, CacheMiss, ctx.Err()
		}
	}

	f := &flight{done: make(chan struct{})}
	c.flights[key] = f
	c.mu.Unlock()

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheWorkTimeout)
	val, err := load(wctx)
	cancel()

	c.mu.Lock()
	delete(c.flights, key)
	if err == nil {
		c.items[key] = c.newItem(val)
		c.evictLocked()
	}
	c.mu.Unlock()

	f.val, f.err = val, err
	close(f.done)
	return val, CacheMiss, err
}

func (c *Cache) newItem(val any) *cacheItem {
	now := time.Now()
	return &cacheItem{
		val:       val,
		expires:   now.Add(c.ttl),
		nextCheck: now.Add(c.revalidate),
	}
}

// startRefreshLocked launches at most one refresh per key. The caller holds c.mu.
func (c *Cache) startRefreshLocked(key string, load func(context.Context) (any, error)) {
	if _, ok := c.flights[key]; ok {
		return
	}
	f := &flight{done: make(chan struct{})}
	c.flights[key] = f
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), cacheWorkTimeout)
		defer cancel()
		val, err := load(ctx)

		c.mu.Lock()
		delete(c.flights, key)
		if err == nil {
			c.items[key] = c.newItem(val)
			c.evictLocked()
		} else if it, ok := c.items[key]; ok {
			// Back off instead of retrying on every request while upstream
			// is failing; the stale value is still served.
			it.nextCheck = time.Now().Add(time.Minute)
		}
		c.mu.Unlock()

		f.val, f.err = val, err
		close(f.done)
	}()
}

// evictLocked drops expired entries first, then the soonest-expiring ones.
func (c *Cache) evictLocked() {
	if c.max <= 0 || len(c.items) <= c.max {
		return
	}
	now := time.Now()
	for k, it := range c.items {
		if !now.Before(it.expires.Add(c.stale)) {
			delete(c.items, k)
		}
	}
	for len(c.items) > c.max {
		var (
			worstKey string
			worstExp time.Time
			found    bool
		)
		for k, it := range c.items {
			if !found || it.expires.Before(worstExp) {
				worstKey, worstExp, found = k, it.expires, true
			}
		}
		if !found {
			return
		}
		delete(c.items, worstKey)
	}
}

func (c *Cache) janitor(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			c.mu.Lock()
			for k, it := range c.items {
				if !now.Before(it.expires.Add(c.stale)) {
					delete(c.items, k)
				}
			}
			c.mu.Unlock()
		}
	}
}
