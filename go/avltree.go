// Package hashtable provides an AVL tree and a concurrent, striped hash table
// that chains with it.
//
// Ported from the original C++ (Hash-Table-with-AVL-Tree, Feb 2023). Two bugs
// in that version are fixed here and are called out at the site of each fix,
// because both were found by testing rather than by reading the code.
package hashtable

// node is a single AVL node. height is stored rather than recomputed so that
// balance checks stay O(1).
type node struct {
	key         string
	value       int
	left, right *node
	height      int
}

// AVLTree is a balanced binary search tree keyed by string.
//
// It is deliberately NOT safe for concurrent use. Synchronisation belongs to
// the container that owns it: see StripedMap, which gives each bucket a lock.
// Building the locking into the tree would force one lock per bucket and remove
// the choice of granularity.
type AVLTree struct {
	root *node
	size int
}

func height(n *node) int {
	if n == nil {
		return 0
	}
	return n.height
}

func balanceOf(n *node) int {
	if n == nil {
		return 0
	}
	return height(n.left) - height(n.right)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func recalc(n *node) {
	n.height = 1 + maxInt(height(n.left), height(n.right))
}

func rotateRight(y *node) *node {
	x := y.left
	y.left = x.right
	x.right = y
	recalc(y)
	recalc(x)
	return x
}

func rotateLeft(x *node) *node {
	y := x.right
	x.right = y.left
	y.left = x
	recalc(x)
	recalc(y)
	return y
}

func rebalance(n *node) *node {
	recalc(n)
	b := balanceOf(n)
	switch {
	case b > 1 && balanceOf(n.left) >= 0: // left left
		return rotateRight(n)
	case b > 1: // left right
		n.left = rotateLeft(n.left)
		return rotateRight(n)
	case b < -1 && balanceOf(n.right) <= 0: // right right
		return rotateLeft(n)
	case b < -1: // right left
		n.right = rotateRight(n.right)
		return rotateLeft(n)
	}
	return n
}

// Insert adds a key, or updates its value if already present.
//
// The C++ original returned early on an existing key without touching value:
//
//	else { return node; }
//
// so Insert("k",1); Insert("k",2); Get("k") yielded 1. A map should upsert.
// Comparing against the built-in map is what surfaced this.
func (t *AVLTree) Insert(key string, value int) {
	var inserted bool
	t.root, inserted = insertNode(t.root, key, value)
	if inserted {
		t.size++
	}
}

func insertNode(n *node, key string, value int) (*node, bool) {
	if n == nil {
		return &node{key: key, value: value, height: 1}, true
	}
	var inserted bool
	switch {
	case key < n.key:
		n.left, inserted = insertNode(n.left, key, value)
	case key > n.key:
		n.right, inserted = insertNode(n.right, key, value)
	default:
		n.value = value // upsert
		return n, false
	}
	return rebalance(n), inserted
}

// Get returns the value and whether the key was present. The C++ version
// returned a bare int, so a missing key was indistinguishable from a stored
// value.
func (t *AVLTree) Get(key string) (int, bool) {
	n := t.root
	for n != nil {
		switch {
		case key < n.key:
			n = n.left
		case key > n.key:
			n = n.right
		default:
			return n.value, true
		}
	}
	return 0, false
}

func (t *AVLTree) Contains(key string) bool {
	_, ok := t.Get(key)
	return ok
}

// Delete removes a key and reports whether it was present.
//
// The C++ original decremented size unconditionally:
//
//	void remove(string key) { root = deleteNode(root, key); size--; }
//
// so erasing an absent key corrupted the count. Under a random workload
// containing misses the counter went negative, and a negative int summed into
// a size_t surfaced as 18446744073709551525.
func (t *AVLTree) Delete(key string) bool {
	var removed bool
	t.root, removed = deleteNode(t.root, key)
	if removed {
		t.size--
	}
	return removed
}

func deleteNode(n *node, key string) (*node, bool) {
	if n == nil {
		return nil, false
	}
	var removed bool
	switch {
	case key < n.key:
		n.left, removed = deleteNode(n.left, key)
	case key > n.key:
		n.right, removed = deleteNode(n.right, key)
	default:
		removed = true
		switch {
		case n.left == nil:
			return n.right, true
		case n.right == nil:
			return n.left, true
		}
		// Two children: replace with the in-order successor.
		succ := n.right
		for succ.left != nil {
			succ = succ.left
		}
		n.key, n.value = succ.key, succ.value
		n.right, _ = deleteNode(n.right, succ.key)
	}
	if n == nil {
		return nil, removed
	}
	return rebalance(n), removed
}

func (t *AVLTree) Len() int { return t.size }

// Height is exposed for tests asserting the balance invariant.
func (t *AVLTree) Height() int { return height(t.root) }

// IsBalanced reports whether |balance| <= 1 at every node, which is the
// invariant that makes lookups O(log n). Used by the property tests.
func (t *AVLTree) IsBalanced() bool { return checkBalanced(t.root) }

func checkBalanced(n *node) bool {
	if n == nil {
		return true
	}
	if b := balanceOf(n); b < -1 || b > 1 {
		return false
	}
	return checkBalanced(n.left) && checkBalanced(n.right)
}

// InOrder returns keys in sorted order, the other AVL invariant worth testing.
func (t *AVLTree) InOrder() []string {
	out := make([]string, 0, t.size)
	var walk func(*node)
	walk = func(n *node) {
		if n == nil {
			return
		}
		walk(n.left)
		out = append(out, n.key)
		walk(n.right)
	}
	walk(t.root)
	return out
}
