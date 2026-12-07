package scheduler

import "testing"

func TestWaitListOrderAndRemoval(t *testing.T) {
	t.Parallel()
	var l waitList
	a, b, c := &waiter{}, &waiter{}, &waiter{}
	l.pushBack(a)
	l.pushBack(b)
	l.pushBack(c)

	l.remove(b)
	if l.size != 2 || l.front() != a {
		t.Fatalf("after removing middle: size %d, front %p, want 2 and a", l.size, l.front())
	}
	stranger := &waiter{}
	l.remove(stranger)
	if l.size != 2 {
		t.Fatalf("removing a waiter not in the list changed size to %d", l.size)
	}
	l.remove(a)
	if l.front() != c || l.size != 1 {
		t.Fatalf("after removing head: size %d, want 1 with c at front", l.size)
	}
	if got := l.popFront(); got != c {
		t.Fatalf("popFront = %p, want c", got)
	}
	if got := l.popFront(); got != nil || l.size != 0 {
		t.Fatalf("popFront on empty = %p, size %d, want nil and 0", got, l.size)
	}
}
