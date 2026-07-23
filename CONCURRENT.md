# Concurrent hash table, with striped locking

A thread-safe version of the AVL-chained hash table, plus fixes for bugs found
while testing the original.

## Build and run

```bash
# correctness
g++ -std=c++20 -I. -O1 concurrent_test.cpp -o t && ./t

# data races
g++ -std=c++20 -I. -fsanitize=thread -g -O1 concurrent_test.cpp -o t && ./t

# undefined behaviour and leaks
g++ -std=c++20 -I. -fsanitize=address,undefined -g -O1 concurrent_test.cpp -o t && ./t

# throughput
g++ -std=c++20 -I. -O2 concurrent_test.cpp -o t && ./t bench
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
factors; and `size_t` is unsigned, so overflow is defined and the index can
never go negative.

### 2. Signed integer overflow (undefined behaviour)

`-fsanitize=undefined` on the original:

```
runtime error: signed integer overflow: 116553360 * 108 cannot be represented in type 'int'
```

Signed overflow is UB in C++, so the compiler may assume it never happens. If it
does produce a negative value, `hash % size` is also negative in C++ and indexes
out of bounds.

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
which is what `std::map` does — and comparing against `std::map` is exactly how
this was caught.

### 5. `AVLTree.h` was not self-contained

It used `std::string` without including `<string>` or qualifying it, so it only
compiled when the *including* file had already written `using namespace std;`.
`main.cpp` happens to do that. A header that only works from one call site is a
latent break.

---

## The concurrency design: lock striping

One `shared_mutex` per stripe rather than one for the whole table. Two threads
touching different buckets never conflict, so they should never contend.

Two details decide whether it actually works:

**Cache-line padding.** Two mutexes in the same 64-byte line invalidate each
other's line on every acquisition, so threads taking *different* locks still
fight over coherency traffic. `alignas(64)` with explicit tail padding gives
each stripe its own line. Without this, striping can be slower than a single
lock.

**Enough stripes.** See the benchmark: 8 stripes is barely better than one.

## Measured throughput

Million ops/sec, 8-core machine, 4099 buckets.

**95% reads**

| | 1 thread | 2 | 4 | 8 |
|---|---|---|---|---|
| 1 stripe | 3.64 | 2.64 | 2.18 | **2.01** |
| 8 stripes | 3.21 | 3.08 | 3.17 | 2.80 |
| 64 stripes | 3.33 | 5.05 | 6.24 | 7.49 |
| 256 stripes | 3.48 | 5.35 | 9.92 | **16.62** |

**50% reads**

| | 1 thread | 2 | 4 | 8 |
|---|---|---|---|---|
| 1 stripe | 3.58 | 2.11 | 2.64 | 1.66 |
| 256 stripes | 3.31 | 4.36 | 7.51 | 10.08 |

Three things worth noticing:

1. **A single lock gets *slower* as threads are added**, 3.64 down to 2.01. All
   the extra threads do is queue and pay context-switch costs. Adding cores to a
   contended lock is negative work.
2. **8 stripes is nearly worthless.** With 4099 buckets over 8 stripes, roughly
   512 buckets share each lock, so contention is still high. The intuition that
   "some striping is enough" is wrong.
3. **256 stripes scales 4.8x on 8 cores**, and writes scale too, just less
   steeply, because writers take the lock exclusively.

## What was verified

| Check | Result |
|---|---|
| Model-based vs `std::map`, single-threaded | pass |
| 8 threads, disjoint key ranges, 16,000 entries | pass |
| 8 threads, mixed readers and writers, ~500k reads | pass, 0 inconsistent |
| ThreadSanitizer | **no data races** |
| AddressSanitizer + UBSan | clean (original's overflow isolated and annotated) |

## Not done

- **No resize.** Bucket count is fixed, so the load factor grows without bound.
  Concurrent resize is the genuinely hard part: every stripe must be taken in a
  fixed order to avoid deadlock, and readers must not see a half-migrated table.
- **No destructor on the original `HashTable`** in `main.cpp`; `new AVLTree[size]`
  is never deleted. The new class uses `std::vector` and has no such problem.
- **`erase` under contention** is correct but takes the exclusive lock for the
  whole bucket. A finer-grained tree-level lock would help write-heavy loads.
