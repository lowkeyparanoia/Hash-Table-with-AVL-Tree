# Concurrent hash table, with striped locking

A thread-safe version of the AVL-chained hash table, plus fixes for bugs found
while testing the original.

Written in Go (`go/`), alongside the original C++ (`AVLTree.h`, `main.cpp`).

## Build and run

```bash
cd go

go test ./...                                  # correctness
go test -race ./...                            # data races
go test -race -count=20 -run Concurrent ./...  # stress the scheduler
go test -bench=Stripes -benchtime=200000x -cpu=1,2,4,8 -run '^$' ./...
```

---

## Bugs found in the original, and fixed

All three were found by testing, not by reading.

### 1. The hash function clusters catastrophically

`hash = hash + hash * key[i]` is algebraically `hash *= (1 + key[i])`, so the
result is a **pure product** of `(1 + c)` terms. Most ASCII characters make
`(1 + c)` even, so the product accumulates factors of two. Take that modulo a
power of two and you get zero.

Measured over 22 realistic column names:

| Table size | Original: worst bucket | FNV-1a: worst bucket |
|---|---|---|
| 16 | **18 of 22 (82%)** | 3 of 22 (14%) |
| 64 | **14 of 22 (64%)** | 3 of 22 (14%) |

The AVL chaining is what stops this being fatal: it turns an O(n) bucket into an
O(log n) one. That is a good safety net doing a bad hash's job.

**This is a prerequisite for the concurrency work, not a separate improvement.**
If 82% of keys land in one bucket, 82% of traffic lands on one stripe and lock
striping buys nothing.

FNV-1a fixes two things at once: the **xor** folds each byte into the low bits
instead of only multiplying, so the result is not a product with predictable
factors; and `uint64` cannot go negative, so the bucket index is always valid.

### 2. Signed integer overflow (undefined behaviour in the C++ original)

`-fsanitize=undefined` on the original:

```
runtime error: signed integer overflow: 116553360 * 108 cannot be represented in type 'int'
```

Signed overflow is UB in C++, so the compiler may assume it never happens. If it
does produce a negative value, `hash % size` is also negative in C++ and indexes
out of bounds.

Go removes this hazard by definition: integer overflow wraps rather than being
undefined, and `uint64` cannot go negative. One class of bug simply does not
exist in the port.

### 3. `remove()` corrupted the size counter

```cpp
void remove(string key) {
    root = deleteNode(root, key);
    size--;                 // ran even when the key was never present
}
```

Under a random workload containing misses the counter went **negative**.
`getSize()` returning a negative `int`, summed into a `size_t`, surfaced as
`18446744073709551525`. Now guarded by a `search` first.

### 4. `insert()` on an existing key discarded the new value

```cpp
else {
    return node;            // never touched node->value
}
```

So `insert("k", 1); insert("k", 2); get("k")` returned `1`. A map should upsert,
which is what Go's built-in map does, and comparing against it is exactly how
this was caught.

### 5. `AVLTree.h` was not self-contained

It used `std::string` without including `<string>` or qualifying it, so it only
compiled when the *including* file had already written `using namespace std;`.
`main.cpp` happens to do that. A header that only works from one call site is a
latent break.

---

## The concurrency design: lock striping

One `sync.RWMutex` per stripe rather than one for the whole table. Two goroutines
touching different buckets never conflict, so they should never contend.

Two details decide whether it actually works:

**Cache-line padding.** Two mutexes in the same 64-byte line invalidate each
other's line on every acquisition, so goroutines taking *different* locks still
fight over coherency traffic. `sync.RWMutex` is 24 bytes on 64-bit, so three
would share a line; a `[cacheLine - 24]byte` tail gives each stripe its own.
Without this, striping can be slower than a single lock.

**Enough stripes.** See the benchmark: 8 stripes is barely better than one.

## Measured throughput

`ns/op`, 8 cores, 4099 buckets, `-benchtime=200000x -cpu=8`. Lower is better.

| Stripes | 95% reads | 50% reads |
|---|---|---|
| 1 | 395.6 ns | 385.5 ns |
| 8 | 212.3 ns | |
| 64 | 124.0 ns | |
| 256 | **82.9 ns** | **115.6 ns** |

**256 stripes is 4.8x faster than a single lock** on a read-heavy load, and 3.3x
on a mixed one. Two things worth noticing beyond the headline:

1. **8 stripes only gets you halfway.** With 4099 buckets over 8 stripes, about
   512 buckets share each lock, so contention is still high. The intuition that
   "some striping is enough" is wrong; the useful range starts around one stripe
   per expected concurrent writer and goes up from there.
2. **Writes benefit too, just less.** Writers take the lock exclusively, so
   striping helps them by reducing the *number* of contenders per lock rather
   than by allowing sharing.

## What was verified

| Check | Result |
|---|---|
| Model-based vs Go's built-in `map`, 20,000 random ops | pass |
| 8 goroutines, disjoint key ranges, 16,000 entries | pass |
| 16 goroutines, mixed readers and writers, 80,000 ops | pass, no torn reads |
| `go test -race` | **no data races** |
| `go test -race -count=20` | stable across 20 runs with varied scheduling |
| Property test: AVL stays balanced and sorted | pass (500 generated cases) |

## Not done

- **No resize.** Bucket count is fixed, so the load factor grows without bound.
  Concurrent resize is the genuinely hard part: every stripe must be taken in a
  fixed order to avoid deadlock, and readers must not see a half-migrated table.
- **The original C++ `HashTable`** in `main.cpp` never deletes `new AVLTree[size]`.
  Garbage collection removes that concern in the Go version.
- **`Delete` under contention** is correct but takes the exclusive lock for the
  whole bucket. A finer-grained tree-level lock would help write-heavy loads.
- **No `sync.Map` comparison.** Worth benchmarking against: it is optimised for
  append-mostly and disjoint-key workloads, which is a different shape again.
