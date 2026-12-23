package main

import (
	"container/heap"
	"sync"
	"time"
)

// Reihenfolge der Aufträge. play und series dürfen NAS_MOff_Store wecken, der Rest nicht.
const (
	jobPlay   = iota // laufende Folge / laufender Film ganz
	jobSeries        // Rest der Serie
	jobSmall         // Bilder, Untertitel, kleine Dateien
	jobHead          // Vorlauf und Dateiende
)

type job struct {
	kind   int
	seq    int64
	f      *file
	from   int64     // Block, bei dem begonnen wird
	before time.Time // darf nur Dateien verdrängen, die davor zuletzt genutzt wurden
}

type jobHeap []*job

func (h jobHeap) Len() int { return len(h) }
func (h jobHeap) Less(i, j int) bool {
	if h[i].kind != h[j].kind {
		return h[i].kind < h[j].kind
	}
	return h[i].seq < h[j].seq
}
func (h jobHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *jobHeap) Push(x any)   { *h = append(*h, x.(*job)) }
func (h *jobHeap) Pop() any {
	o := *h
	x := o[len(o)-1]
	o[len(o)-1] = nil
	*h = o[:len(o)-1]
	return x
}

type jobKey struct {
	f    *file
	kind int
}

type queue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	h      jobHeap
	keys   map[jobKey]bool // wartend oder in Arbeit
	seq    int64
	busy   int
	closed bool
}

func newQueue() *queue {
	q := &queue{keys: map[jobKey]bool{}}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *queue) add(j *job) {
	q.mu.Lock()
	defer q.mu.Unlock()
	k := jobKey{j.f, j.kind}
	if q.closed || q.keys[k] {
		return
	}
	q.keys[k] = true
	q.seq++
	j.seq = q.seq
	heap.Push(&q.h, j)
	q.cond.Signal()
}

func (q *queue) next() *job {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.h) == 0 && !q.closed {
		q.cond.Wait()
	}
	if q.closed {
		return nil
	}
	q.busy++
	return heap.Pop(&q.h).(*job)
}

// done beendet einen Auftrag; again=true stellt ihn an seinen alten Platz zurück.
func (q *queue) done(j *job, again bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.busy--
	if again && !q.closed {
		heap.Push(&q.h, j)
		q.cond.Signal()
		return
	}
	delete(q.keys, jobKey{j.f, j.kind})
}

func (q *queue) higher(kind int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.h) > 0 && q.h[0].kind < kind
}

// clear verwirft wartende Aufträge ab der genannten Art.
func (q *queue) clear(kind int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var keep jobHeap
	for _, j := range q.h {
		if j.kind < kind {
			keep = append(keep, j)
		} else {
			delete(q.keys, jobKey{j.f, j.kind})
		}
	}
	q.h = keep
	heap.Init(&q.h)
}

func (q *queue) size() int { q.mu.Lock(); defer q.mu.Unlock(); return len(q.h) + q.busy }

func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}
