package observe

import "container/list"

// lru is a map bounded to max entries: putting a new key into a full one evicts the
// least recently used entry (a get or put uses it). Clearing a whole cache at its cap
// instead would make every entry, the live sessions' included, cost a re-read at once.
// Not safe for concurrent use: callers hold their own lock. A nil *lru reads as empty.
type lru[K comparable, V any] struct {
	max   int
	m     map[K]*list.Element
	order list.List // of *lruEntry, most recently used first
}

type lruEntry[K comparable, V any] struct {
	k K
	v V
}

func newLRU[K comparable, V any](maxEntries int) *lru[K, V] {
	return &lru[K, V]{max: max(maxEntries, 1), m: map[K]*list.Element{}}
}

func (c *lru[K, V]) get(k K) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	e, ok := c.m[k]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*lruEntry[K, V]).v, true
}

func (c *lru[K, V]) put(k K, v V) {
	if e, ok := c.m[k]; ok {
		e.Value.(*lruEntry[K, V]).v = v
		c.order.MoveToFront(e)
		return
	}
	if len(c.m) >= c.max {
		if old := c.order.Back(); old != nil {
			delete(c.m, old.Value.(*lruEntry[K, V]).k)
			c.order.Remove(old)
		}
	}
	c.m[k] = c.order.PushFront(&lruEntry[K, V]{k: k, v: v})
}

func (c *lru[K, V]) delete(k K) {
	if c == nil {
		return
	}
	if e, ok := c.m[k]; ok {
		delete(c.m, k)
		c.order.Remove(e)
	}
}

func (c *lru[K, V]) len() int {
	if c == nil {
		return 0
	}
	return len(c.m)
}

// value is get without the found flag.
func (c *lru[K, V]) value(k K) V {
	v, _ := c.get(k)
	return v
}
