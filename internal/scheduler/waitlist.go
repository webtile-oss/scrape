package scheduler

// waiter is one request queued for a host slot, a class slot, or extraction budget. granted and the list links
// are guarded by Scheduler.mu. ready is closed when the waiter is granted.
type waiter struct {
	prev, next *waiter
	list       *waitList
	ready      chan struct{}
	granted    bool
	// weight is the extraction weight an extract waiter needs. Slot waiters leave it zero.
	weight int64
}

// grant admits w and wakes its goroutine. The caller must hold Scheduler.mu and must already have counted the
// slot or budget that w receives.
func (w *waiter) grant() {
	w.granted = true
	close(w.ready)
}

// waitList is a first-in, first-out queue of waiters. Push, pop and removal of a known waiter are O(1). The
// zero value is an empty list. Its methods are guarded by Scheduler.mu.
type waitList struct {
	head, tail *waiter
	size       int
}

// pushBack appends w to the end of the list.
func (l *waitList) pushBack(w *waiter) {
	w.list = l
	w.prev = l.tail
	w.next = nil
	if l.tail != nil {
		l.tail.next = w
	} else {
		l.head = w
	}
	l.tail = w
	l.size++
}

// front returns the waiter at the head of the list, or nil when the list is empty.
func (l *waitList) front() *waiter {
	return l.head
}

// popFront removes and returns the waiter at the head of the list, or nil when the list is empty.
func (l *waitList) popFront() *waiter {
	w := l.head
	if w != nil {
		l.remove(w)
	}
	return w
}

// remove unlinks w from the list. It does nothing when w is not queued in l.
func (l *waitList) remove(w *waiter) {
	if w.list != l {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		l.head = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		l.tail = w.prev
	}
	w.prev, w.next, w.list = nil, nil, nil
	l.size--
}
