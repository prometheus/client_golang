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
	"strconv"
	"sync"
	"testing"
)

// contentionLevels are the goroutine counts used by the CAS contention
// benchmarks.
var contentionLevels = []int{1, 2, 4, 8, 16, 32, 64, 128}

// benchmarkContendedAdd measures add calls performed by goroutines
// goroutines sharing the same atomic state. Exactly b.N calls are
// performed: the remainder of b.N divided by goroutines is assigned to the
// first goroutine. Goroutines are spawned and parked on a start channel
// before the timer starts so that goroutine creation is not measured.
func benchmarkContendedAdd(b *testing.B, goroutines int, add func()) {
	b.ReportAllocs()

	var wg sync.WaitGroup
	start := make(chan struct{})
	perGoroutine := b.N / goroutines
	extra := b.N % goroutines

	for i := range goroutines {
		wg.Go(func() {
			<-start
			n := perGoroutine
			if i == 0 {
				n += extra
			}
			for range n {
				add()
			}
		})
	}

	b.ResetTimer()
	close(start)
	wg.Wait()
}

// TestAtomicAddFloatConcurrent verifies that atomicAddFloat produces correct
// results under high contention.
func TestAtomicAddFloatConcurrent(t *testing.T) {
	const (
		goroutines = 100
		additions  = 1000
		addValue   = 1.5
	)

	var valBits uint64
	var wg sync.WaitGroup

	for range goroutines {
		wg.Go(func() {
			for range additions {
				atomicAddFloat(&valBits, addValue)
			}
		})
	}

	wg.Wait()

	expected := float64(goroutines * additions * addValue)
	got := math.Float64frombits(valBits)

	if got != expected {
		t.Errorf("Expected %f, got %f", expected, got)
	}
}

// BenchmarkAtomicAddFloatContention benchmarks atomicAddFloat under various
// contention levels to verify it performs well in both low and high contention.
func BenchmarkAtomicAddFloatContention(b *testing.B) {
	for _, goroutines := range contentionLevels {
		b.Run("goroutines="+strconv.Itoa(goroutines), func(b *testing.B) {
			var valBits uint64
			benchmarkContendedAdd(b, goroutines, func() {
				atomicAddFloat(&valBits, 1.5)
			})
		})
	}
}

// BenchmarkCounterHighContention benchmarks Counter.Add under high contention.
func BenchmarkCounterHighContention(b *testing.B) {
	for _, goroutines := range contentionLevels {
		b.Run("goroutines="+strconv.Itoa(goroutines), func(b *testing.B) {
			c := NewCounter(CounterOpts{
				Name: "benchmark_counter",
				Help: "A counter to benchmark it.",
			})
			benchmarkContendedAdd(b, goroutines, func() {
				c.Add(1.5)
			})
		})
	}
}

// BenchmarkGaugeHighContention benchmarks Gauge.Add under high contention.
func BenchmarkGaugeHighContention(b *testing.B) {
	for _, goroutines := range contentionLevels {
		b.Run("goroutines="+strconv.Itoa(goroutines), func(b *testing.B) {
			g := NewGauge(GaugeOpts{
				Name: "benchmark_gauge",
				Help: "A gauge to benchmark it.",
			})
			benchmarkContendedAdd(b, goroutines, func() {
				g.Add(1.5)
			})
		})
	}
}
