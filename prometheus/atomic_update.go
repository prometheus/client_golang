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
	"math"
	"sync/atomic"
)

// casContentionThreshold is the number of consecutive failed CAS attempts
// after which a contended float update yields the processor via
// runtime.Gosched instead of spinning.
const casContentionThreshold = 32

// atomicAddFloat adds the provided float atomically to another float
// represented by the bit pattern the bits pointer is pointing to.
//
// It must stay cheap enough to be inlined into hot paths such as
// histogramCounts.observe, so it deliberately contains no calls: callers
// that need backoff under sustained contention implement the retry loop
// themselves (see counter.Add and gauge.Add).
func atomicAddFloat(bits *uint64, v float64) {
	for {
		loadedBits := atomic.LoadUint64(bits)
		newBits := math.Float64bits(math.Float64frombits(loadedBits) + v)
		if atomic.CompareAndSwapUint64(bits, loadedBits, newBits) {
			return
		}
	}
}
