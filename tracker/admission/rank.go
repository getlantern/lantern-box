package admission

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

// keyRank orders keys of one kind, the devices or the sources, by the flows
// they hold, to the nearest power of two: bucket b lists the keys holding
// 2^(b-1) flows or more and fewer than 2^b. That is enough to tell a key
// holding many from one holding a few without visiting the keys, and it is
// always current: a key moves when its count crosses a power of two, the only
// time it touches the rank's lock, which is ever more rarely as it grows.
//
// What the rank calls the heaviest key is therefore any key of the highest
// bucket in use: one that holds more than half as many flows as the key that
// holds the most.
type keyRank struct {
	mu      sync.Mutex
	buckets [33]rankList // buckets[0] is unused: a key with no flow is not ranked
	// top is the highest bucket in use, or 0 with no key ranked. It is
	// written under mu and read without.
	top atomic.Int32
}

// rankNode is a key's place in a keyRank. bucket changes under both the
// lock of the key's shard and keyRank.mu, the links under keyRank.mu.
type rankNode struct {
	bucket     int
	prev, next *rankNode
	// The key: one of the two.
	device *deviceState
	source *addrState
}

type rankList struct {
	head, tail *rankNode
}

func (l *rankList) pushBack(n *rankNode) {
	n.prev, n.next = l.tail, nil
	if l.tail != nil {
		l.tail.next = n
	} else {
		l.head = n
	}
	l.tail = n
}

func (l *rankList) remove(n *rankNode) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		l.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		l.tail = n.prev
	}
	n.prev, n.next = nil, nil
}

// bucketLimit is the most flows a key of bucket b holds.
func bucketLimit(b int32) int {
	return 1<<b - 1
}

// update ranks the key of n, which now holds held flows. The caller holds
// the lock of the key's shard.
func (s *keyRank) update(n *rankNode, held int) {
	bucket := bits.Len32(uint32(held))
	if bucket == n.bucket {
		return
	}
	s.mu.Lock()
	if n.bucket > 0 {
		s.buckets[n.bucket].remove(n)
	}
	if bucket > 0 {
		s.buckets[bucket].pushBack(n)
	}
	n.bucket = bucket
	top := max(int(s.top.Load()), bucket)
	for top > 0 && s.buckets[top].head == nil {
		top--
	}
	s.top.Store(int32(top))
	s.mu.Unlock()
}

// heaviest returns a key from the highest bucket in use, or nil if no key
// holds a flow. It moves the key to the back of its bucket, so successive
// calls go round the keys that hold about as many.
func (s *keyRank) heaviest() *rankNode {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := &s.buckets[s.top.Load()]
	n := l.head
	if n != nil && n != l.tail {
		l.remove(n)
		l.pushBack(n)
	}
	return n
}

// next returns the key heaviest would, and leaves it where it is.
func (s *keyRank) next() *rankNode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buckets[s.top.Load()].head
}
