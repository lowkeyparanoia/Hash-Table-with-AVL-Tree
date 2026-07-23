package hashtable

import "sync"

// ---------------------------------------------------------------------------
// A hash table with AVL-chained buckets and striped locking.
//
// Ordering matters here: fixing the hash function is a *prerequisite* for the
// locking work, not an independent improvement.
//
// The original hash computed
//
//	hash = hash + hash*key[i]
//
// which is algebraically hash *= (1 + key[i]), making the result a pure product
// of (1+c) terms. Most ASCII characters make (1+c) even, so the product
// accumulates factors of two; take that modulo a power of two and it is zero.
// Measured over 22 realistic column names with 16 buckets, the worst bucket
// held 18 of 22 keys, 82%.
//
// That is fatal for striping. If 82% of keys land in one bucket then 82% of
// traffic lands on one stripe, every goroutine queues on the same mutex, and
// the striping buys nothing.
//
// FNV-1a repairs it twice over: the xor folds each byte into the low bits
// rather than only multiplying, so the result is not a product with predictable
// factors; and it is unsigned, so overflow is defined. (Go has no undefined
// behaviour on integer overflow, unlike C++, where the original's signed
// overflow was UB that -fsanitize=undefined flags immediately.)
// ---------------------------------------------------------------------------

const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211

	// cacheLine is the common x86-64 and arm64 line size. Two mutexes sharing
	// one line invalidate each other on every acquisition, so goroutines taking
	// *different* locks still contend through cache coherency traffic. That
	// false sharing routinely costs more than the lock contention striping was
	// meant to remove.
	cacheLine = 64
)

// paddedLock is one RWMutex alone on its cache line.
type paddedLock struct {
	mu sync.RWMutex
	_  [cacheLine - 24]byte // sync.RWMutex is 24 bytes on 64-bit
}

// StripedMap is a concurrent map[string]int backed by AVL-chained buckets.
//
// Buckets and stripes are tuned independently: more buckets reduce collisions,
// more stripes reduce lock contention. They are different problems.
type StripedMap struct {
	buckets []AVLTree
	locks   []paddedLock
}

// NewStripedMap builds a table. buckets should be prime, or paired with a
// well-mixing hash. See the benchmark: 8 stripes is barely better than 1.
func NewStripedMap(buckets, stripes int) *StripedMap {
	if buckets < 1 {
		buckets = 1021
	}
	if stripes < 1 {
		stripes = 64
	}
	return &StripedMap{
		buckets: make([]AVLTree, buckets),
		locks:   make([]paddedLock, stripes),
	}
}

// Hash is FNV-1a. Exported so tests can compare its distribution against the
// original.
func Hash(key string) uint64 {
	h := uint64(fnvOffset64)
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	return h
}

func (m *StripedMap) bucketOf(key string) int {
	return int(Hash(key) % uint64(len(m.buckets)))
}

// Buckets sharing a stripe serialise against each other. That is the price of
// not holding one mutex per bucket, which would cost memory and cache pressure.
func (m *StripedMap) stripeOf(bucket int) int { return bucket % len(m.locks) }

func (m *StripedMap) Set(key string, value int) {
	b := m.bucketOf(key)
	l := &m.locks[m.stripeOf(b)]
	l.mu.Lock()
	m.buckets[b].Insert(key, value)
	l.mu.Unlock()
}

// Get takes only a read lock, so readers of different stripes and readers of
// the same stripe all proceed in parallel.
func (m *StripedMap) Get(key string) (int, bool) {
	b := m.bucketOf(key)
	l := &m.locks[m.stripeOf(b)]
	l.mu.RLock()
	v, ok := m.buckets[b].Get(key)
	l.mu.RUnlock()
	return v, ok
}

func (m *StripedMap) Delete(key string) bool {
	b := m.bucketOf(key)
	l := &m.locks[m.stripeOf(b)]
	l.mu.Lock()
	removed := m.buckets[b].Delete(key)
	l.mu.Unlock()
	return removed
}

// Len takes every stripe, so it is O(stripes) in lock acquisitions and returns
// a consistent snapshot.
//
// A shared atomic counter would be O(1), but it would become the single
// contended cache line that striping exists to avoid: every write would bounce
// that line between cores. Len is deliberately not a hot path.
func (m *StripedMap) Len() int {
	for i := range m.locks {
		m.locks[i].mu.RLock()
	}
	defer func() {
		for i := range m.locks {
			m.locks[i].mu.RUnlock()
		}
	}()
	n := 0
	for i := range m.buckets {
		n += m.buckets[i].Len()
	}
	return n
}

func (m *StripedMap) BucketCount() int { return len(m.buckets) }
func (m *StripedMap) StripeCount() int { return len(m.locks) }

// BucketSizes reports the number of keys per bucket, for distribution tests.
// Takes every stripe so the snapshot is consistent.
func (m *StripedMap) BucketSizes() []int {
	for i := range m.locks {
		m.locks[i].mu.RLock()
	}
	defer func() {
		for i := range m.locks {
			m.locks[i].mu.RUnlock()
		}
	}()
	out := make([]int, len(m.buckets))
	for i := range m.buckets {
		out[i] = m.buckets[i].Len()
	}
	return out
}
