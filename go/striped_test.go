package hashtable

import (
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"testing/quick"
)

// realistic keys, used for the distribution comparison
var columns = []string{
	"id", "user", "email", "name", "tenant", "record", "value", "status",
	"created_at", "updated_at", "collection", "password", "token_key",
	"metadata", "is_active", "order_items", "customer_id", "product_name",
	"quantity", "total_price", "shipping_address", "payment_method",
}

// originalHash reproduces the C++ hash exactly, for comparison.
// In Go, integer overflow wraps rather than being undefined, so this is safe to
// evaluate here; in C++ it was undefined behaviour that -fsanitize=undefined
// reports as "signed integer overflow: 116553360 * 108".
func originalHash(key string, size int) int {
	h := int32(1)
	for i := 0; i < len(key); i++ {
		h = h + h*int32(key[i])
	}
	r := int(h) % size
	if r < 0 {
		r += size
	}
	return r
}

// TestHashDistribution is the regression test for the original bug: a pure
// product of (1+c) terms lands on zero for any power-of-two modulus.
func TestHashDistribution(t *testing.T) {
	for _, size := range []int{16, 64} {
		orig := make([]int, size)
		fnv := make([]int, size)
		for _, w := range columns {
			orig[originalHash(w, size)]++
			fnv[int(Hash(w)%uint64(size))]++
		}
		maxOf := func(xs []int) int {
			m := 0
			for _, x := range xs {
				if x > m {
					m = x
				}
			}
			return m
		}
		mo, mf := maxOf(orig), maxOf(fnv)
		t.Logf("size %-3d  original worst bucket %2d/%d (%.0f%%)   FNV-1a worst bucket %2d/%d (%.0f%%)",
			size, mo, len(columns), float64(mo)*100/float64(len(columns)),
			mf, len(columns), float64(mf)*100/float64(len(columns)))
		if mf >= mo {
			t.Errorf("FNV-1a should spread better than the original: got %d vs %d", mf, mo)
		}
		if float64(mf)/float64(len(columns)) > 0.25 {
			t.Errorf("FNV-1a concentration too high: %d/%d", mf, len(columns))
		}
	}
}

// TestAgainstBuiltinMap is model-based: drive the implementation and Go's own
// map through the same operation sequence and compare. This is what found both
// original bugs, in one run.
func TestAgainstBuiltinMap(t *testing.T) {
	m := NewStripedMap(101, 16)
	model := map[string]int{}
	rng := rand.New(rand.NewSource(1234))

	for i := 0; i < 20000; i++ {
		k := fmt.Sprintf("key%d", rng.Intn(400))
		switch {
		case rng.Intn(4) == 0:
			m.Delete(k)
			delete(model, k)
		default:
			v := rng.Intn(1000)
			m.Set(k, v) // upsert: the original returned early and kept the old value
			model[k] = v
		}
	}

	if got, want := m.Len(), len(model); got != want {
		t.Errorf("Len = %d, want %d", got, want)
	}
	for k, want := range model {
		got, ok := m.Get(k)
		if !ok || got != want {
			t.Fatalf("Get(%q) = (%d,%v), want (%d,true)", k, got, ok, want)
		}
	}
	if _, ok := m.Get("definitely-absent"); ok {
		t.Error("absent key reported present")
	}
}

// TestDeleteMissingDoesNotCorruptSize pins the exact original bug: remove()
// decremented the counter even when the key was not there.
func TestDeleteMissingDoesNotCorruptSize(t *testing.T) {
	m := NewStripedMap(17, 4)
	m.Set("a", 1)
	for i := 0; i < 100; i++ {
		m.Delete(fmt.Sprintf("never-inserted-%d", i))
	}
	if got := m.Len(); got != 1 {
		t.Fatalf("Len = %d after 100 missing deletes, want 1 (original went negative)", got)
	}
}

// TestInsertUpserts pins the second original bug.
func TestInsertUpserts(t *testing.T) {
	m := NewStripedMap(17, 4)
	m.Set("k", 1)
	m.Set("k", 2)
	if v, _ := m.Get("k"); v != 2 {
		t.Fatalf("Get after re-Set = %d, want 2 (original kept the first value)", v)
	}
	if m.Len() != 1 {
		t.Fatalf("Len = %d, want 1", m.Len())
	}
}

// TestAVLInvariants is property-based: for any insert/delete sequence the tree
// must stay balanced and in-order traversal must stay sorted. Those two
// properties are what make lookups O(log n); asserting them directly beats any
// number of hand-written examples.
func TestAVLInvariants(t *testing.T) {
	f := func(keys []string, dels []string) bool {
		var tr AVLTree
		for i, k := range keys {
			tr.Insert(k, i)
		}
		for _, k := range dels {
			tr.Delete(k)
		}
		if !tr.IsBalanced() {
			t.Logf("unbalanced after %d inserts, %d deletes", len(keys), len(dels))
			return false
		}
		in := tr.InOrder()
		return sort.StringsAreSorted(in) && len(in) == tr.Len()
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
}

// TestConcurrentDisjoint uses disjoint key ranges so the final state is fully
// determined; any divergence is a real bug, not a benign writer race.
func TestConcurrentDisjoint(t *testing.T) {
	const goroutines, perG = 8, 2000
	m := NewStripedMap(1021, 64)

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				m.Set(fmt.Sprintf("g%d_k%d", g, i), g*1000000+i)
			}
		}(g)
	}
	wg.Wait()

	if got, want := m.Len(), goroutines*perG; got != want {
		t.Fatalf("Len = %d, want %d", got, want)
	}
	for g := 0; g < goroutines; g++ {
		for i := 0; i < perG; i += 97 {
			want := g*1000000 + i
			if got, ok := m.Get(fmt.Sprintf("g%d_k%d", g, i)); !ok || got != want {
				t.Fatalf("Get(g%d_k%d) = (%d,%v), want (%d,true)", g, i, got, ok, want)
			}
		}
	}
}

// TestConcurrentMixed hammers shared keys with readers and writers. Run with
// -race; the value invariant catches a torn read even if the race detector
// happens not to observe the interleaving.
func TestConcurrentMixed(t *testing.T) {
	m := NewStripedMap(257, 32)
	for i := 0; i < 200; i++ {
		m.Set(fmt.Sprintf("shared%d", i), i)
	}

	const goroutines, iters = 16, 5000
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for i := 0; i < iters; i++ {
				k := rng.Intn(200)
				if g%2 == 0 {
					m.Set(fmt.Sprintf("shared%d", k), k)
				} else if v, ok := m.Get(fmt.Sprintf("shared%d", k)); ok && v != k {
					t.Errorf("torn read: shared%d = %d", k, v)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// Benchmarks. Run:
//   go test -bench=Stripes -benchtime=200000x -cpu=1,2,4,8
// ---------------------------------------------------------------------------

func benchStripes(b *testing.B, stripes, readPct int) {
	m := NewStripedMap(4099, stripes)
	for i := 0; i < 2000; i++ {
		m.Set(fmt.Sprintf("k%d", i), i)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rng := rand.New(rand.NewSource(rand.Int63()))
		for pb.Next() {
			k := fmt.Sprintf("k%d", rng.Intn(2000))
			if rng.Intn(100) < readPct {
				m.Get(k)
			} else {
				m.Set(k, 1)
			}
		}
	})
}

func BenchmarkStripes1Read95(b *testing.B)   { benchStripes(b, 1, 95) }
func BenchmarkStripes8Read95(b *testing.B)   { benchStripes(b, 8, 95) }
func BenchmarkStripes64Read95(b *testing.B)  { benchStripes(b, 64, 95) }
func BenchmarkStripes256Read95(b *testing.B) { benchStripes(b, 256, 95) }
func BenchmarkStripes1Read50(b *testing.B)   { benchStripes(b, 1, 50) }
func BenchmarkStripes256Read50(b *testing.B) { benchStripes(b, 256, 50) }
