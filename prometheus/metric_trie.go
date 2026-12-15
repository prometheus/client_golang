// Copyright 2014 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package prometheus

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

// metricTrie stores pre-hashed metric buckets. Its writer holds metricMap.mtx.
// Readers follow atomically published edges. Singleton leaves are immutable;
// collision entries are protected by metricMap.mtx.
type metricTrie struct {
	root   atomic.Pointer[metricTrieNode]
	pool   sync.Pool
	pooled bool
	size   int
}

// A singleton holds its hash, label slice, and Metric interface in one allocation.
// Value is a Metric (including nil), a collision bucket, or an internal branch.
type metricTrieNode struct {
	hash   uint64
	values []string
	value  any
}

// Collision entries are accessed only while holding metricMap.mtx.
type metricTrieCollision struct{ metrics []metricWithLabelValues }

type metricTrieBranch struct {
	node     metricTrieNode
	children [64]atomic.Pointer[metricTrieNode]
	mask     uint64 // Accessed only under metricMap.mtx.
}

func (t *metricTrie) load(hash uint64) *metricTrieNode {
	n := t.root.Load()
	for shift := uint(0); n != nil; shift += 6 {
		branch, ok := n.value.(*metricTrieBranch)
		if !ok {
			if n.hash == hash {
				return n
			}
			return nil
		}
		n = branch.children[hash>>shift&63].Load()
	}
	return nil
}

// Store replaces a bucket. The caller must hold the writer mutex.
func (t *metricTrie) Store(hash uint64, metrics []metricWithLabelValues) {
	if n := t.load(hash); n != nil {
		if bucket, ok := n.value.(*metricTrieCollision); ok {
			t.size += len(metrics) - len(bucket.metrics)
			bucket.metrics = metrics
			return
		}
	}
	if len(metrics) == 1 {
		t.storeMetric(hash, metrics[0])
		return
	}
	t.store(&metricTrieNode{hash: hash, value: &metricTrieCollision{metrics: metrics}})
}

func (t *metricTrie) storeMetric(hash uint64, metric metricWithLabelValues) {
	t.store(&metricTrieNode{hash: hash, values: metric.values, value: metric.metric})
}

func (t *metricTrie) store(leaf *metricTrieNode) {
	edge := &t.root
	var parent *metricTrieBranch
	for shift := uint(0); ; shift += 6 {
		n := edge.Load()
		if n == nil {
			t.size += leaf.len()
			if parent != nil {
				parent.mask |= 1 << (leaf.hash >> (shift - 6) & 63)
			}
			edge.Store(leaf)
			return
		}
		if branch, ok := n.value.(*metricTrieBranch); ok {
			parent = branch
			edge = &branch.children[leaf.hash>>shift&63]
			continue
		}
		if n.hash == leaf.hash {
			t.size += leaf.len() - n.len()
			edge.Store(leaf)
			return
		}

		// Build the differing suffix privately, then publish a single edge.
		t.size += leaf.len()
		branch := t.newBranch()
		replacement := &branch.node
		for n.hash>>shift&63 == leaf.hash>>shift&63 {
			child := t.newBranch()
			branch.mask = 1 << (leaf.hash >> shift & 63)
			branch.children[leaf.hash>>shift&63].Store(&child.node)
			branch = child
			shift += 6
		}
		branch.mask = 1<<(n.hash>>shift&63) | 1<<(leaf.hash>>shift&63)
		branch.children[n.hash>>shift&63].Store(n)
		branch.children[leaf.hash>>shift&63].Store(leaf)
		edge.Store(replacement)
		return
	}
}

func (t *metricTrie) Delete(hash uint64) {
	edge := &t.root
	var parents [11]*metricTrieBranch
	var edges [12]*atomic.Pointer[metricTrieNode]
	edges[0] = edge
	depth := 0
	for n := edge.Load(); n != nil; n = edge.Load() {
		branch, ok := n.value.(*metricTrieBranch)
		if !ok {
			if n.hash != hash {
				return
			}
			t.size -= n.len()
			edge.Store(nil)
			for depth > 0 {
				depth--
				parents[depth].mask &^= 1 << (hash >> uint(depth*6) & 63)
				if parents[depth].mask != 0 {
					return
				}
				edges[depth].Store(nil)
				t.releaseBranch(parents[depth])
			}
			return
		}
		parents[depth] = branch
		edge = &branch.children[hash>>uint(depth*6)&63]
		depth++
		edges[depth] = edge
	}
}

func (t *metricTrie) Clear() { t.root.Store(nil); t.size = 0 }

func (t *metricTrie) Range(yield func(uint64, *metricTrieNode) bool) {
	var walk func(*metricTrieNode) bool
	walk = func(n *metricTrieNode) bool {
		if n == nil {
			return true
		}
		if branch, ok := n.value.(*metricTrieBranch); ok {
			for mask := branch.mask; mask != 0; {
				i := bits.Len64(mask) - 1
				mask &^= uint64(1) << i
				if !walk(branch.children[i].Load()) {
					return false
				}
			}
			return true
		}
		return yield(n.hash, n)
	}
	walk(t.root.Load())
}

func (n *metricTrieNode) metric() Metric {
	metric, _ := n.value.(Metric)
	return metric
}

func (t *metricTrie) appendMetric(hash uint64, metric metricWithLabelValues) {
	node := t.load(hash)
	if node == nil {
		t.storeMetric(hash, metric)
		return
	}
	if bucket, ok := node.value.(*metricTrieCollision); ok {
		bucket.metrics = append(bucket.metrics, metric)
		t.size++
		return
	}
	metrics := make([]metricWithLabelValues, 1, 2)
	metrics[0] = metricWithLabelValues{values: node.values, metric: node.metric()}
	metrics = append(metrics, metric)
	t.Store(hash, metrics)
}

// The per-vector pool contains only empty, fixed-size branches. A branch's
// header remains immutable even if a reader still holds it while it is reused.
func (t *metricTrie) newBranch() *metricTrieBranch {
	if t.pooled {
		if value := t.pool.Get(); value != nil {
			return value.(*metricTrieBranch)
		}
		t.pooled = false
	}
	b := &metricTrieBranch{}
	b.node.value = b
	return b
}

func (t *metricTrie) releaseBranch(b *metricTrieBranch) { t.pool.Put(b); t.pooled = true }

func (n *metricTrieNode) len() int {
	if bucket, ok := n.value.(*metricTrieCollision); ok {
		return len(bucket.metrics)
	}
	return 1
}
