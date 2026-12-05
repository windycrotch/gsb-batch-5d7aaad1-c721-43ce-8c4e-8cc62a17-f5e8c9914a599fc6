package event

import (
	"github.com/Cyinx/einx/queue"
	"sync"
	"sync/atomic"
)

type EventChan chan bool
type EventQueue struct {
	ev_queue *queue.RWQueue
	ev_cond  EventChan

	w uint32
	n uint32
	q int32

	// pushMu serializes the closing gate with Push so that once BeginClose
	// returns, every Push that was accepted is already inside ev_queue and
	// every later Push is rejected. This gives shutdown a strict boundary:
	// the worker can drain the queue to a known quiescent point.
	pushMu sync.Mutex
	closed bool
}

func NewEventQueue() *EventQueue {
	q := &EventQueue{
		ev_queue: queue.NewRWQueue(),
		ev_cond:  make(EventChan, 128),
	}
	return q
}

func (q *EventQueue) SemaChan() EventChan {
	return q.ev_cond
}

// Push enqueues an event. It returns false when the queue has been closed
// for new pushes (module is shutting down); the caller owns the event's
// terminal fate in that case (resolve an awaiting RPC or discard it).
func (q *EventQueue) Push(event EventMsg) bool {
	q.pushMu.Lock()
	defer q.pushMu.Unlock()
	if q.closed {
		return false
	}
	q.ev_queue.Push(event)
	atomic.AddInt32(&q.q, 1)

	if q.notify_one() == true {
		select {
		case q.ev_cond <- true:
		default:
		}
	}
	return true
}

// BeginClose marks the queue as closed for new pushes. It establishes the
// drain boundary: all pushes that completed before it are visible in the
// underlying queue; all pushes after it are rejected by Push.
func (q *EventQueue) BeginClose() {
	q.pushMu.Lock()
	q.closed = true
	q.pushMu.Unlock()
}

func (q *EventQueue) IsClosed() bool {
	q.pushMu.Lock()
	defer q.pushMu.Unlock()
	return q.closed
}

// Len returns the number of events currently accounted in the queue.
func (q *EventQueue) Len() int {
	return int(atomic.LoadInt32(&q.q))
}

func (q *EventQueue) Get(event_list []interface{}, count uint32) uint32 {
	if atomic.LoadInt32(&q.q) < 0 {
		return 0
	}
	read_count, _ := q.ev_queue.Get(event_list, count)
	atomic.AddInt32(&q.q, 0-int32(read_count))
	return read_count
}

func (q *EventQueue) notify_one() bool {
	for {
		n := atomic.LoadUint32(&q.n)
		if atomic.LoadUint32(&q.w) == n {
			return false
		}
		if atomic.CompareAndSwapUint32(&q.n, n, n+1) {
			return true
		}
	}
}

func (q *EventQueue) WaitNotify() bool {
	atomic.AddUint32(&q.w, 1)
	if atomic.LoadInt32(&q.q) > 0 {
		q.notify_one()
		return false
	}
	return true
}

func (q *EventQueue) WaiterWake() {
	q.notify_one()
}

func (q *EventQueue) count() int {
	return int(atomic.LoadInt32(&q.q))
}
