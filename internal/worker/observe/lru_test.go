package observe

import "testing"

// A full cache evicts the least recently used entry only: a live session's entry,
// used every poll, stays.
func TestLRUEvictsTheLeastRecentlyUsed(t *testing.T) {
	c := newLRU[string, int](2)
	c.put("a", 1)
	c.put("b", 2)
	if v, ok := c.get("a"); !ok || v != 1 { // a is now the most recent
		t.Fatalf("get a = %d %v", v, ok)
	}
	c.put("c", 3)
	if _, ok := c.get("b"); ok {
		t.Fatal("b, the least recently used, was kept")
	}
	if c.value("a") != 1 || c.value("c") != 3 || c.len() != 2 {
		t.Fatalf("a=%d c=%d len=%d", c.value("a"), c.value("c"), c.len())
	}
	c.put("a", 10)
	c.delete("c")
	if c.value("a") != 10 || c.len() != 1 {
		t.Fatalf("after update and delete: a=%d len=%d", c.value("a"), c.len())
	}
	var nilCache *lru[string, int]
	if _, ok := nilCache.get("x"); ok || nilCache.len() != 0 {
		t.Fatal("a nil cache is not empty")
	}
	nilCache.delete("x")
}
