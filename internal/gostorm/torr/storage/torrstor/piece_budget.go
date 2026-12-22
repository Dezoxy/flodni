package torrstor

// SamplePieceBudget measures backing capacity across open caches. At or
// above the soft limit it releases all spare buffers, leaving every piece
// intact. Returns the approximate capacity remaining and the bytes trimmed.
// A transfer between pieces and the freelist can straddle the atomic loads.
func SamplePieceBudget(limitBytes int64) (retained, trimmed int64) {
	if limitBytes <= 0 {
		return 0, 0
	}
	openCaches.Range(func(k, _ any) bool {
		c := k.(*Cache)
		if !c.isClosed.Load() {
			retained += c.inUseBytes.Load() + c.freeBytes.Load()
		}
		return true
	})
	if retained < limitBytes {
		return retained, 0
	}

	// Resample instead of subtracting from a stale total. No cache lock
	// spans the traversal, and only the freelist needs locking for a trim.
	retained = 0
	openCaches.Range(func(k, _ any) bool {
		c := k.(*Cache)
		if c.freeBytes.Load() > 0 {
			c.muFree.Lock()
			if !c.isClosed.Load() {
				c.free = nil
				trimmed += c.freeBytes.Swap(0)
			}
			c.muFree.Unlock()
		}
		if !c.isClosed.Load() {
			retained += c.inUseBytes.Load() + c.freeBytes.Load()
		}
		return true
	})
	return retained, trimmed
}
