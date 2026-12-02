package proxy

import (
	"container/heap"
	"time"
)

type sessionTimer struct {
	sess  *session
	index int
}

type sessionTimerHeap []*sessionTimer

func (h sessionTimerHeap) Len() int {
	return len(h)
}

func (h sessionTimerHeap) Less(i, j int) bool {
	return h[i].sess.deadline.Before(h[j].sess.deadline)
}

func (h sessionTimerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *sessionTimerHeap) Push(x any) {
	t := x.(*sessionTimer)
	t.index = len(*h)
	*h = append(*h, t)
}

func (h *sessionTimerHeap) Pop() any {
	old := *h
	last := len(old) - 1
	t := old[last]
	old[last] = nil
	*h = old[:last]
	t.index = -1
	return t
}

func (s *session) setDeadline(deadline time.Time) {
	if deadline.IsZero() {
		if s.timer != nil {
			// Remove использует порядок, основанный на deadline.
			// Сначала удаляем запись, только потом обнуляем поле.
			heap.Remove(&s.srv.timers, s.timer.index)
			s.timer = nil
		}
		s.deadline = time.Time{}
		return
	}

	s.deadline = deadline
	if s.timer == nil {
		s.timer = &sessionTimer{sess: s}
		heap.Push(&s.srv.timers, s.timer)
		return
	}

	heap.Fix(&s.srv.timers, s.timer.index)
}
