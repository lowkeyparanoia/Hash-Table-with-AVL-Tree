#ifndef CONCURRENT_HASH_TABLE_H
#define CONCURRENT_HASH_TABLE_H

#include <array>
#include <cstddef>
#include <cstdint>
#include <mutex>
#include <optional>
#include <shared_mutex>
#include <string>
#include <vector>

#include "AVLTree.h"

// ---------------------------------------------------------------------------
// A hash table with AVL-chained buckets and striped locking.
//
// Three problems in the original are fixed here, and the order matters: the
// hash function is a prerequisite for the locking, not an independent
// improvement.
//
//   1. The hash. The original computes
//
//          hash = hash + hash * key[i]
//
//      which is algebraically hash *= (1 + key[i]), so the result is a pure
//      product of (1 + c) terms. Most ASCII characters make (1 + c) even, so
//      the product accumulates factors of two, and taking it modulo a power of
//      two yields zero. Measured over 22 realistic column names with 16
//      buckets: 4 buckets used, and the largest held 18 of 22 keys, 82%.
//
//      That is fatal for striping. If 82% of keys land in one bucket then 82%
//      of traffic lands on one stripe, every thread queues behind the same
//      mutex, and the striping buys nothing at all. Fixing the hash is a
//      precondition for the concurrency work, not a separate nicety.
//
//      FNV-1a repairs two things at once. The xor folds each byte into the low
//      bits instead of only multiplying, so the result is not a product with
//      predictable factors; and size_t is unsigned, so overflow is defined
//      rather than undefined behaviour and the index can never be negative.
//
//   2. Signed overflow. `int hash` overflows for keys of very modest length.
//      Signed overflow is undefined behaviour in C++, which means the compiler
//      is entitled to assume it never happens. If it does produce a negative
//      value, `hash % size` is also negative in C++ and indexes out of bounds.
//      -fsanitize=undefined flags the original immediately.
//
//   3. False sharing. Two mutexes in the same 64-byte cache line invalidate
//      each other's line on every acquisition, so threads taking *different*
//      locks still fight over cache coherency traffic. That routinely costs
//      more than the contention striping was meant to remove, which is why
//      each stripe is padded to its own line.
// ---------------------------------------------------------------------------

namespace fieldstone {

// Sized to the common x86-64 and arm64 cache line. std::hardware_destructive_
// interference_size is the standard spelling but is not universally available.
inline constexpr std::size_t kCacheLine = 64;

// One lock, alone on its cache line.
struct alignas(kCacheLine) PaddedLock {
    mutable std::shared_mutex mu;
    // Explicit tail padding so sizeof(PaddedLock) is a whole number of lines
    // even if shared_mutex is small.
    char pad[kCacheLine > sizeof(std::shared_mutex)
                 ? kCacheLine - sizeof(std::shared_mutex)
                 : 1];
};

class ConcurrentHashTable {
public:
    // buckets should be prime, or paired with a well-mixing hash. Stripes are
    // deliberately independent of bucket count: more buckets reduce collisions,
    // more stripes reduce lock contention, and they are separate concerns.
    explicit ConcurrentHashTable(std::size_t buckets = 1021,
                                 std::size_t stripes = 64)
        : buckets_(buckets), stripes_(stripes), locks_(stripes) {}

    void insert(const std::string& key, int value) {
        const std::size_t b = bucketOf(key);
        std::unique_lock lock(locks_[stripeOf(b)].mu);
        buckets_[b].insert(key, value);
    }

    // Returns nullopt for a missing key. The original returned int, so a
    // missing key was indistinguishable from a stored value.
    std::optional<int> get(const std::string& key) const {
        const std::size_t b = bucketOf(key);
        std::shared_lock lock(locks_[stripeOf(b)].mu);   // readers share
        if (!buckets_[b].search(key)) return std::nullopt;
        return buckets_[b].get(key);
    }

    bool contains(const std::string& key) const {
        const std::size_t b = bucketOf(key);
        std::shared_lock lock(locks_[stripeOf(b)].mu);
        return buckets_[b].search(key);
    }

    void erase(const std::string& key) {
        const std::size_t b = bucketOf(key);
        std::unique_lock lock(locks_[stripeOf(b)].mu);
        buckets_[b].remove(key);
    }

    // Total size. Takes every stripe, so it is O(stripes) in lock acquisitions
    // and gives a consistent snapshot. Deliberately not a hot path: a shared
    // atomic counter would be simpler but would become the single contended
    // cache line the striping exists to avoid.
    std::size_t size() const {
        std::vector<std::shared_lock<std::shared_mutex>> held;
        held.reserve(stripes_);
        for (std::size_t i = 0; i < stripes_; ++i)
            held.emplace_back(locks_[i].mu);
        std::size_t n = 0;
        for (auto& b : buckets_) n += b.getSize();
        return n;
    }

    // FNV-1a. Unsigned, so wraparound is defined; the xor is what breaks the
    // pure-product structure of the original.
    static std::size_t hashOf(const std::string& key) {
        std::uint64_t h = 14695981039346656037ULL;      // FNV offset basis
        for (unsigned char c : key) {
            h ^= static_cast<std::uint64_t>(c);
            h *= 1099511628211ULL;                      // FNV prime
        }
        return static_cast<std::size_t>(h);
    }

    std::size_t bucketCount() const { return buckets_.size(); }
    std::size_t stripeCount() const { return stripes_; }

private:
    std::size_t bucketOf(const std::string& k) const {
        return hashOf(k) % buckets_.size();
    }
    // Bucket to stripe. Buckets sharing a stripe serialise against each other,
    // which is the price of not holding one mutex per bucket.
    std::size_t stripeOf(std::size_t bucket) const { return bucket % stripes_; }

    mutable std::vector<AVLTree> buckets_;
    std::size_t stripes_;
    mutable std::vector<PaddedLock> locks_;
};

}  // namespace fieldstone

#endif  // CONCURRENT_HASH_TABLE_H
