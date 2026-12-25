package wire

import "sync"

// Msg is one frame waiting to be sent: a type and its payload.
type Msg struct {
	T    byte
	Data []byte
}

// Queue holds what one client has yet to receive, so the PTY reader never waits on a
// socket. It is bounded in bytes: a client that falls further behind than that is dropped
// (it reconnects and gets a fresh snapshot) instead of stalling everyone else.
type Queue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	msgs     []Msg
	size     int
	max      int
	finished bool
	closed   bool
	dropped  bool
	onDrop   func()
}

// NewQueue makes a queue that drops its client past max queued bytes. onDrop, if set, runs
// (in its own goroutine) when that happens, typically closing the client's connection.
func NewQueue(max int, onDrop func()) *Queue {
	q := &Queue{max: max, onDrop: onDrop}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// Push queues a message without waiting. It returns false once the queue is closed,
// finished, or has just overflowed.
func (q *Queue) Push(t byte, data []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.finished {
		return false
	}
	if q.max > 0 && q.size+len(data) > q.max {
		q.closed, q.dropped = true, true
		q.msgs, q.size = nil, 0
		q.cond.Broadcast()
		if q.onDrop != nil {
			go q.onDrop()
		}
		return false
	}
	q.msgs = append(q.msgs, Msg{t, data})
	q.size += len(data)
	q.cond.Signal()
	return true
}

// Pop waits for the next message. It returns false when the queue is closed, or finished
// and empty.
func (q *Queue) Pop() (Msg, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.msgs) == 0 && !q.closed && !q.finished {
		q.cond.Wait()
	}
	if q.closed || len(q.msgs) == 0 {
		return Msg{}, false
	}
	m := q.msgs[0]
	q.msgs[0] = Msg{}
	q.msgs = q.msgs[1:]
	q.size -= len(m.Data)
	return m, true
}

// Finish accepts no more messages; Pop still returns the ones queued.
func (q *Queue) Finish() {
	q.mu.Lock()
	q.finished = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

// Close drops whatever is queued and wakes Pop.
func (q *Queue) Close() {
	q.mu.Lock()
	q.closed = true
	q.msgs, q.size = nil, 0
	q.cond.Broadcast()
	q.mu.Unlock()
}

// Dropped reports whether the queue overflowed.
func (q *Queue) Dropped() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}
