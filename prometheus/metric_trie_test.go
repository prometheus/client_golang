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
	"runtime"
	"strconv"
	"testing"
)

func TestMetricVecHashPrefixes(t *testing.T) {
	for _, labels := range []bool{false, true} {
		t.Run(strconv.FormatBool(labels), func(t *testing.T) {
			vec := newHashPrefixVec()
			get := func(code string) Gauge {
				if labels {
					return vec.With(Labels{"code": code})
				}
				return vec.WithLabelValues(code)
			}
			codes := []string{"0", "9223372036854775808", "18446744073709551615"}
			for shift := uint(0); shift < 64; shift += 4 {
				codes = append(codes, strconv.FormatUint(uint64(1)<<shift, 10))
			}
			for range 2 {
				previous := make(map[string]Gauge)
				for _, code := range codes {
					previous[code] = get(code)
					previous[code].Set(7)
				}
				for i, code := range codes {
					if get(code) != previous[code] {
						t.Fatal("lookup replaced a live child")
					}
					if i%2 == 0 {
						if !vec.Delete(Labels{"code": code}) {
							t.Fatal("could not remove child")
						}
						fresh := get(code)
						if fresh == previous[code] {
							t.Fatal("lookup returned a removed child")
						}
						fresh.Set(3)
					}
				}
				if vec.metrics.size != len(codes) {
					t.Fatalf("stored count %d, want %d", vec.metrics.size, len(codes))
				}
				if got := collectCount(vec); got != len(codes) {
					t.Fatalf("collected %d, want %d", got, len(codes))
				}
				for _, code := range codes {
					if !vec.DeleteLabelValues(code) {
						t.Fatal("could not empty vector")
					}
				}
				if vec.metrics.size != 0 {
					t.Fatalf("stored count %d, want zero", vec.metrics.size)
				}
				if got := collectCount(vec); got != 0 {
					t.Fatalf("collected %d after deletion", got)
				}
				// Drop the runtime's temporary cache too, then exercise the allocation fallback.
				runtime.GC()
				runtime.GC()
				for _, code := range codes {
					if fresh := get(code); fresh == previous[code] {
						t.Fatal("recreation reused a detached metric")
					}
				}
				vec.Reset()
				if vec.metrics.size != 0 {
					t.Fatalf("stored count %d, want zero", vec.metrics.size)
				}
				if got := collectCount(vec); got != 0 {
					t.Fatalf("collected %d after reset", got)
				}
			}
		})
	}
}

func TestMetricVecNilFactoryResult(t *testing.T) {
	for _, typed := range []bool{false, true} {
		t.Run(strconv.FormatBool(typed), func(t *testing.T) {
			calls := 0
			var want Metric
			if typed {
				want = (*gauge)(nil)
			}
			vec := NewMetricVec(NewDesc("nil_factory", "Nil factory.", []string{"code"}, nil), func(...string) Metric { calls++; return want })
			for cycle := 1; cycle <= 2; cycle++ {
				got, err := vec.GetMetricWithLabelValues("200")
				if err != nil || got != want {
					t.Fatalf("got %v, %v", got, err)
				}
				got, err = vec.GetMetricWith(Labels{"code": "200"})
				if err != nil || got != want || calls != cycle {
					t.Fatalf("got %v, %v; constructor calls %d", got, err, calls)
				}
				if !vec.DeleteLabelValues("200") {
					t.Fatal("nil child was not stored")
				}
			}
		})
	}
}

func newHashPrefixVec() *GaugeVec {
	vec := NewGaugeVec(GaugeOpts{Name: "prefix", Help: "Hash prefixes."}, []string{"code"})
	vec.hashAdd = func(_ uint64, s string) uint64 {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			panic(err)
		}
		return n
	}
	vec.hashAddByte = func(h uint64, _ byte) uint64 { return h }
	return vec
}

func TestMetricTrieRetiredBranches(t *testing.T) {
	vec := newHashPrefixVec()
	for _, s := range []string{"0", "64", "1"} {
		vec.WithLabelValues(s)
	}
	outer := vec.metrics.root.Load().value.(*metricTrieBranch)
	inner := outer.children[0].Load().value.(*metricTrieBranch)
	retired, next, done, checked := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	errors := make(chan string, 1)
	go func() {
		defer close(done)
		branches := []*metricTrieBranch{outer, inner}
		<-retired
		for _, branch := range branches {
			for i := range branch.children {
				if branch.children[i].Load() != nil {
					errors <- "retired branch retained a child"
					close(checked)
					return
				}
			}
		}
		close(checked)
		<-next
		for _, branch := range branches {
			if branch.node.value != branch {
				errors <- "recycled branch header changed"
				return
			}
		}
	}()
	for _, s := range []string{"0", "64", "1"} {
		if !vec.DeleteLabelValues(s) {
			t.Fatal("delete failed")
		}
	}
	close(retired)
	<-checked
	for _, s := range []string{"0", "128", "1"} {
		vec.WithLabelValues(s)
	}
	close(next)
	<-done
	select {
	case err := <-errors:
		t.Fatal(err)
	default:
	}
}
