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
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func TestDelete(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	testDelete(t, vec)
}

func TestDeleteWithCollisions(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }
	vec.hashAddByte = func(_ uint64, _ byte) uint64 { return 1 }
	testDelete(t, vec)
}

func TestDeleteWithConstraints(t *testing.T) {
	vec := V2.NewGaugeVec(GaugeVecOpts{
		GaugeOpts: GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		VariableLabels: ConstrainedLabels{
			{Name: "l1"},
			{Name: "l2", Constraint: func(s string) string { return "x" + s }},
		},
	})
	testDelete(t, vec)
}

func testDelete(t *testing.T, vec *GaugeVec) {
	if got, want := vec.Delete(Labels{"l1": "v1", "l2": "v2"}), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	vec.With(Labels{"l1": "v1", "l2": "v2"}).Set(42)
	if got, want := vec.Delete(Labels{"l1": "v1", "l2": "v2"}), true; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := vec.Delete(Labels{"l1": "v1", "l2": "v2"}), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	vec.With(Labels{"l1": "v1", "l2": "v2"}).Set(42)
	if got, want := vec.Delete(Labels{"l2": "v2", "l1": "v1"}), true; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := vec.Delete(Labels{"l2": "v2", "l1": "v1"}), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	vec.With(Labels{"l1": "v1", "l2": "v2"}).Set(42)
	if got, want := vec.Delete(Labels{"l2": "v1", "l1": "v2"}), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := vec.Delete(Labels{"l1": "v1"}), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestDeleteLabelValues(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	testDeleteLabelValues(t, vec)
}

func TestDeleteLabelValuesWithCollisions(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }
	vec.hashAddByte = func(_ uint64, _ byte) uint64 { return 1 }
	testDeleteLabelValues(t, vec)
}

func TestDeleteLabelValuesWithConstraints(t *testing.T) {
	vec := V2.NewGaugeVec(GaugeVecOpts{
		GaugeOpts: GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		VariableLabels: ConstrainedLabels{
			{Name: "l1"},
			{Name: "l2", Constraint: func(s string) string { return "x" + s }},
		},
	})
	testDeleteLabelValues(t, vec)
}

func testDeleteLabelValues(t *testing.T, vec *GaugeVec) {
	if got, want := vec.DeleteLabelValues("v1", "v2"), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	vec.With(Labels{"l1": "v1", "l2": "v2"}).Set(42)
	vec.With(Labels{"l1": "v1", "l2": "v3"}).Set(42) // Add junk data for collision.
	if got, want := vec.DeleteLabelValues("v1", "v2"), true; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := vec.DeleteLabelValues("v1", "v2"), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := vec.DeleteLabelValues("v1", "v3"), true; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	vec.With(Labels{"l1": "v1", "l2": "v2"}).Set(42)
	// Delete out of order.
	if got, want := vec.DeleteLabelValues("v2", "v1"), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := vec.DeleteLabelValues("v1"), false; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestDeletePartialMatch(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2", "l3"},
	)
	testDeletePartialMatch(t, vec)
}

func TestDeletePartialMatchWithConstraints(t *testing.T) {
	vec := V2.NewGaugeVec(GaugeVecOpts{
		GaugeOpts: GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		VariableLabels: ConstrainedLabels{
			{Name: "l1"},
			{Name: "l2", Constraint: func(s string) string { return "x" + s }},
			{Name: "l3"},
		},
	})
	testDeletePartialMatch(t, vec)
}

func TestDeletePartialMatchWithCollisions(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }
	vec.hashAddByte = func(_ uint64, _ byte) uint64 { return 1 }

	remainingValues := func() [][]string {
		var values [][]string
		for _, metrics := range vec.metrics {
			for _, metric := range metrics {
				values = append(values, metric.values)
			}
		}
		return values
	}

	// All three metrics share one hash bucket. The first one does not match
	// the partial labels, the other two do.
	vec.With(Labels{"l1": "other", "l2": "v2"}).Set(3)
	vec.With(Labels{"l1": "v1", "l2": "v2"}).Set(1)
	vec.With(Labels{"l1": "v1", "l2": "v3"}).Set(2)

	if got, want := vec.DeletePartialMatch(Labels{"l1": "v1"}), 2; got != want {
		t.Errorf("DeletePartialMatch() = %d, want %d", got, want)
	}
	if got, want := remainingValues(), [][]string{{"other", "v2"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("remaining metrics = %v, want %v (the non-matching metric in the same bucket must survive)", got, want)
	}
	if got, want := vec.DeletePartialMatch(Labels{"l2": "v2"}), 1; got != want {
		t.Errorf("DeletePartialMatch() = %d, want %d", got, want)
	}
	if got := remainingValues(); len(got) != 0 {
		t.Errorf("remaining metrics = %v, want none", got)
	}
}

// TestDeletePartialMatchReleasesMemory checks that deleting most series from a
// vector releases the memory that held them. Go maps never shrink on delete,
// so the vector has to give up the oversized map itself.
func TestDeletePartialMatchReleasesMemory(t *testing.T) {
	heapAlloc := func() uint64 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}

	vec := NewCounterVec(CounterOpts{Name: "test", Help: "helpless"}, []string{"group", "id"})
	before := heapAlloc()
	const n = 100_000
	for i := range n {
		vec.WithLabelValues("expired", strconv.Itoa(i)).Inc()
	}
	vec.WithLabelValues("live", "0").Inc()
	full := heapAlloc()

	if got := vec.DeletePartialMatch(Labels{"group": "expired"}); got != n {
		t.Fatalf("DeletePartialMatch() = %d, want %d", got, n)
	}
	after := heapAlloc()
	runtime.KeepAlive(vec)

	// The series took up full-before bytes. Allow 1% of that to stay
	// behind for the surviving series and runtime noise.
	if retained, limit := int64(after)-int64(before), int64(full-before)/100; retained > limit {
		t.Errorf("%d bytes still held after deleting %d of %d series, want at most %d", retained, n, n+1, limit)
	}
}

func testDeletePartialMatch(t *testing.T, baseVec *GaugeVec) {
	assertNoMetric := func(t *testing.T) {
		if n := len(baseVec.metrics); n != 0 {
			t.Error("expected no metrics, got", n)
		}
	}

	// No metric value is set.
	if got, want := baseVec.DeletePartialMatch(Labels{"l1": "v1", "l2": "v2"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	baseVec.With(Labels{"l1": "baseValue1", "l2": "baseValue2", "l3": "baseValue3"}).Inc()
	baseVec.With(Labels{"l1": "multiDeleteV1", "l2": "diff1BaseValue2", "l3": "v3"}).Set(42)
	baseVec.With(Labels{"l1": "multiDeleteV1", "l2": "diff2BaseValue2", "l3": "v3"}).Set(84)
	baseVec.With(Labels{"l1": "multiDeleteV1", "l2": "diff3BaseValue2", "l3": "v3"}).Set(168)

	curriedVec := baseVec.MustCurryWith(Labels{"l2": "curriedValue2"})
	curriedVec.WithLabelValues("curriedValue1", "curriedValue3").Inc()
	curriedVec.WithLabelValues("curriedValue1", "differentCurriedValue3").Inc()
	curriedVec.WithLabelValues("differentCurriedValue1", "differentCurriedValue3").Inc()
	// Shares l1 with the curried vector but not the curried l2, so the curried
	// vector must not see it.
	baseVec.With(Labels{"l1": "curriedValue1", "l2": "otherValue2", "l3": "curriedValue3"}).Inc()

	chainedVec := baseVec.MustCurryWith(Labels{"l2": "chainedValue2"}).MustCurryWith(Labels{"l3": "chainedValue3"})
	chainedVec.WithLabelValues("chainedValue1").Inc()
	baseVec.With(Labels{"l1": "chainedValue1", "l2": "chainedValue2", "l3": "otherValue3"}).Inc()
	baseVec.With(Labels{"l1": "chainedValue1", "l2": "otherValue2", "l3": "chainedValue3"}).Inc()

	// Try to delete nonexistent label with existent value from curried vector.
	if got, want := curriedVec.DeletePartialMatch(Labels{"lx": "curriedValue1"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Try to delete valid label with nonexistent value from curried vector.
	if got, want := curriedVec.DeletePartialMatch(Labels{"l1": "badValue1"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Try to delete from a curried vector based on labels which were curried.
	// This operation succeeds when run against the base vector below.
	if got, want := curriedVec.DeletePartialMatch(Labels{"l2": "curriedValue2"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Try to delete from a curried vector based on labels which were curried,
	// but the value actually exists in the base vector.
	if got, want := curriedVec.DeletePartialMatch(Labels{"l2": "baseValue2"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Delete multiple matching metrics from a curried vector based on partial values.
	if got, want := curriedVec.DeletePartialMatch(Labels{"l1": "curriedValue1"}), 2; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// A vector curried twice only deletes metrics carrying both curried values.
	if got, want := chainedVec.DeletePartialMatch(Labels{"l1": "chainedValue1"}), 1; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// The metrics outside of the curried vectors are still in the base vector.
	if got, want := baseVec.DeletePartialMatch(Labels{"l2": "otherValue2"}), 2; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := baseVec.DeletePartialMatch(Labels{"l1": "chainedValue1"}), 1; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Try to delete nonexistent label with existent value from base vector.
	if got, want := baseVec.DeletePartialMatch(Labels{"lx": "curriedValue1"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Try to delete partially invalid labels from base vector.
	if got, want := baseVec.DeletePartialMatch(Labels{"l1": "baseValue1", "l2": "badValue2"}), 0; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Delete from the base vector based on values which were curried.
	// This operation fails when run against a curried vector above.
	if got, want := baseVec.DeletePartialMatch(Labels{"l2": "curriedValue2"}), 1; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Delete multiple metrics from the base vector based on a single valid label.
	if got, want := baseVec.DeletePartialMatch(Labels{"l1": "multiDeleteV1"}), 3; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// Delete from the base vector based on values which were not curried.
	if got, want := baseVec.DeletePartialMatch(Labels{"l3": "baseValue3"}), 1; got != want {
		t.Errorf("got %v, want %v", got, want)
	}

	// All metrics should have been deleted now.
	assertNoMetric(t)
}

func TestMetricVec(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	testMetricVec(t, vec)
}

func TestMetricVecWithCollisions(t *testing.T) {
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"l1", "l2"},
	)
	vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }
	vec.hashAddByte = func(_ uint64, _ byte) uint64 { return 1 }
	testMetricVec(t, vec)
}

func testMetricVec(t *testing.T, vec *GaugeVec) {
	vec.Reset() // Actually test Reset now!

	var pair [2]string
	// Keep track of metrics.
	expected := map[[2]string]int{}

	for i := range 1000 {
		pair[0], pair[1] = strconv.Itoa(i%4), strconv.Itoa(i%5) // Varying combinations multiples.
		expected[pair]++
		vec.WithLabelValues(pair[0], pair[1]).Inc()

		expected[[2]string{"v1", "v2"}]++
		vec.WithLabelValues("v1", "v2").Inc()
	}

	var total int
	for _, metrics := range vec.metrics {
		for _, metric := range metrics {
			total++
			copy(pair[:], metric.values)

			var metricOut dto.Metric
			if err := metric.metric.Write(&metricOut); err != nil {
				t.Fatal(err)
			}
			actual := *metricOut.Gauge.Value

			var actualPair [2]string
			for i, label := range metricOut.Label {
				actualPair[i] = *label.Value
			}

			// Test output pair against metric.values to ensure we've selected
			// the right one. We check this to ensure the below check means
			// anything at all.
			if actualPair != pair {
				t.Fatalf("unexpected pair association in metric map: %v != %v", actualPair, pair)
			}

			if actual != float64(expected[pair]) {
				t.Fatalf("incorrect counter value for %v: %v != %v", pair, actual, expected[pair])
			}
		}
	}

	if total != len(expected) {
		t.Fatalf("unexpected number of metrics: %v != %v", total, len(expected))
	}

	vec.Reset()

	if len(vec.metrics) > 0 {
		t.Fatalf("reset failed")
	}
}

func TestMetricVecHashing(t *testing.T) {
	for _, value := range []string{"", "short", strings.Repeat("a", 8), strings.Repeat("a", 9), strings.Repeat("a", 16), strings.Repeat("a", 17), strings.Repeat("a", 256), strings.Repeat("a", 257), strings.Repeat("日", 100)} {
		t.Run(fmt.Sprintf("bytes=%d", len(value)), func(t *testing.T) {
			for _, override := range []string{"none", "string", "byte", "both"} {
				t.Run(override, func(t *testing.T) {
					vec := NewGaugeVec(GaugeOpts{Name: "test", Help: "helpless"}, []string{"first", "middle", "last"})
					if override == "string" || override == "both" {
						vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }
					}
					if override == "byte" || override == "both" {
						vec.hashAddByte = func(_ uint64, _ byte) uint64 { return 1 }
					}
					values := []string{value, "short", value + "suffix"}
					labels := Labels{"first": values[0], "middle": values[1], "last": values[2]}
					want := vec.WithLabelValues(values...)
					if override != "none" {
						vec.WithLabelValues(value+"other", values[1], values[2])
						if len(vec.metrics) != 1 {
							t.Fatal("hash override did not force a collision")
						}
						vec.DeleteLabelValues(value+"other", values[1], values[2])
					}
					if got := vec.With(labels); got != want {
						t.Fatal("map and slice lookups returned different metrics")
					}
					curried := vec.MustCurryWith(Labels{"last": values[2]}).MustCurryWith(Labels{"middle": values[1]})
					if got := curried.WithLabelValues(values[0]); got != want {
						t.Fatal("curried slice lookup returned a different metric")
					}
					if got := curried.With(Labels{"first": values[0]}); got != want {
						t.Fatal("curried map lookup returned a different metric")
					}
					if !curried.Delete(Labels{"first": values[0]}) {
						t.Fatal("curried map deletion failed")
					}
					if got := vec.With(labels); got == want {
						t.Fatal("lookup returned the deleted metric")
					}
					if !curried.DeleteLabelValues(values[0]) || collectCount(vec) != 0 {
						t.Fatal("curried slice deletion failed")
					}
				})
			}
		})
	}
}

func TestMetricVecWithConstraints(t *testing.T) {
	constraint := func(s string) string { return "x" + s }
	vec := V2.NewGaugeVec(GaugeVecOpts{
		GaugeOpts: GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		VariableLabels: ConstrainedLabels{
			{Name: "l1"},
			{Name: "l2", Constraint: constraint},
		},
	})
	testConstrainedMetricVec(t, vec, constraint)
}

func testConstrainedMetricVec(t *testing.T, vec *GaugeVec, constrain func(string) string) {
	vec.Reset() // Actually test Reset now!

	var pair [2]string
	// Keep track of metrics.
	expected := map[[2]string]int{}

	for i := range 1000 {
		pair[0], pair[1] = strconv.Itoa(i%4), strconv.Itoa(i%5) // Varying combinations multiples.
		expected[[2]string{pair[0], constrain(pair[1])}]++
		vec.WithLabelValues(pair[0], pair[1]).Inc()

		expected[[2]string{"v1", constrain("v2")}]++
		vec.WithLabelValues("v1", "v2").Inc()
	}

	var total int
	for _, metrics := range vec.metrics {
		for _, metric := range metrics {
			total++
			copy(pair[:], metric.values)

			var metricOut dto.Metric
			if err := metric.metric.Write(&metricOut); err != nil {
				t.Fatal(err)
			}
			actual := *metricOut.Gauge.Value

			var actualPair [2]string
			for i, label := range metricOut.Label {
				actualPair[i] = *label.Value
			}

			// Test output pair against metric.values to ensure we've selected
			// the right one. We check this to ensure the below check means
			// anything at all.
			if actualPair != pair {
				t.Fatalf("unexpected pair association in metric map: %v != %v", actualPair, pair)
			}

			if actual != float64(expected[pair]) {
				t.Fatalf("incorrect counter value for %v: %v != %v", pair, actual, expected[pair])
			}
		}
	}

	if total != len(expected) {
		t.Fatalf("unexpected number of metrics: %v != %v", total, len(expected))
	}

	vec.Reset()

	if len(vec.metrics) > 0 {
		t.Fatalf("reset failed")
	}
}

func TestCounterVecEndToEndWithCollision(t *testing.T) {
	vec := NewCounterVec(
		CounterOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"labelname"},
	)
	vec.WithLabelValues("77kepQFQ8Kl").Inc()
	vec.WithLabelValues("!0IC=VloaY").Add(2)

	m := &dto.Metric{}
	if err := vec.WithLabelValues("77kepQFQ8Kl").Write(m); err != nil {
		t.Fatal(err)
	}
	if got, want := m.GetLabel()[0].GetValue(), "77kepQFQ8Kl"; got != want {
		t.Errorf("got label value %q, want %q", got, want)
	}
	if got, want := m.GetCounter().GetValue(), 1.; got != want {
		t.Errorf("got value %f, want %f", got, want)
	}
	m.Reset()
	if err := vec.WithLabelValues("!0IC=VloaY").Write(m); err != nil {
		t.Fatal(err)
	}
	if got, want := m.GetLabel()[0].GetValue(), "!0IC=VloaY"; got != want {
		t.Errorf("got label value %q, want %q", got, want)
	}
	if got, want := m.GetCounter().GetValue(), 2.; got != want {
		t.Errorf("got value %f, want %f", got, want)
	}
}

func TestCurryVec(t *testing.T) {
	vec := NewCounterVec(
		CounterOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"one", "two", "three"},
	)
	testCurryVec(t, vec)
}

func TestCurryVecWithCollisions(t *testing.T) {
	vec := NewCounterVec(
		CounterOpts{
			Name: "test",
			Help: "helpless",
		},
		[]string{"one", "two", "three"},
	)
	vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }
	vec.hashAddByte = func(_ uint64, _ byte) uint64 { return 1 }
	testCurryVec(t, vec)
}

func TestCurryVecWithConstraints(t *testing.T) {
	constraint := func(s string) string { return "x" + s }
	t.Run("constrainedLabels overlap variableLabels", func(t *testing.T) {
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts: CounterOpts{
				Name: "test",
				Help: "helpless",
			},
			VariableLabels: ConstrainedLabels{
				{Name: "one"},
				{Name: "two"},
				{Name: "three", Constraint: constraint},
			},
		})
		testCurryVec(t, vec)
	})
	t.Run("constrainedLabels reducing cardinality", func(t *testing.T) {
		constraint := func(_ string) string { return "x" }
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts: CounterOpts{
				Name: "test",
				Help: "helpless",
			},
			VariableLabels: ConstrainedLabels{
				{Name: "one"},
				{Name: "two"},
				{Name: "three", Constraint: constraint},
			},
		})
		testConstrainedCurryVec(t, vec, constraint)
	})
	t.Run("constraint producing invalid UTF-8", func(t *testing.T) {
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts: CounterOpts{
				Name: "test",
				Help: "helpless",
			},
			VariableLabels: ConstrainedLabels{
				{Name: "one"},
				{Name: "two"},
				{Name: "three", Constraint: func(s string) string { return s + "\xff" }},
			},
		})
		if _, err := vec.CurryWith(Labels{"three": "3"}); err == nil {
			t.Error("currying unexpectedly succeeded")
		} else if err.Error() != `label three: value "3\xff" is not valid UTF-8` {
			t.Error("currying returned unexpected error:", err)
		}
	})
	t.Run("wrong number of label values", func(t *testing.T) {
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts: CounterOpts{
				Name: "test",
				Help: "helpless",
			},
			VariableLabels: ConstrainedLabels{
				{Name: "one"},
				{Name: "two"},
				{Name: "three", Constraint: constraint},
			},
		})
		for _, tc := range []struct {
			name    string
			curried string
			lvs     []string
		}{
			{name: "first label curried, too few values", curried: "one", lvs: []string{"2"}},
			{name: "middle label curried, too few values", curried: "two", lvs: []string{"1"}},
			{name: "last label curried, too few values", curried: "three", lvs: []string{"1"}},
			{name: "last label curried, no values", curried: "three"},
			{name: "first label curried, too many values", curried: "one", lvs: []string{"2", "3", "4"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				curried := vec.MustCurryWith(Labels{tc.curried: "c"})
				if _, err := curried.GetMetricWithLabelValues(tc.lvs...); err == nil {
					t.Error("GetMetricWithLabelValues() succeeded, want an error")
				}
				if curried.DeleteLabelValues(tc.lvs...) {
					t.Error("DeleteLabelValues() = true, want false")
				}
			})
		}
	})
}

func testCurryVec(t *testing.T, vec *CounterVec) {
	assertMetrics := func(t *testing.T) {
		n := 0
		for _, m := range vec.metrics {
			n += len(m)
		}
		if n != 2 {
			t.Error("expected two metrics, got", n)
		}
		m := &dto.Metric{}
		c1, err := vec.GetMetricWithLabelValues("1", "2", "3")
		if err != nil {
			t.Fatal("unexpected error getting metric:", err)
		}
		c1.Write(m)
		if want, got := 1., m.GetCounter().GetValue(); want != got {
			t.Errorf("want %f as counter value, got %f", want, got)
		}
		m.Reset()
		c2, err := vec.GetMetricWithLabelValues("11", "22", "33")
		if err != nil {
			t.Fatal("unexpected error getting metric:", err)
		}
		c2.Write(m)
		if want, got := 1., m.GetCounter().GetValue(); want != got {
			t.Errorf("want %f as counter value, got %f", want, got)
		}
	}

	assertNoMetric := func(t *testing.T) {
		if n := len(vec.metrics); n != 0 {
			t.Error("expected no metrics, got", n)
		}
	}

	t.Run("zero labels", func(t *testing.T) {
		c1 := vec.MustCurryWith(nil)
		c2 := vec.MustCurryWith(nil)
		c1.WithLabelValues("1", "2", "3").Inc()
		c2.With(Labels{"one": "11", "two": "22", "three": "33"}).Inc()
		assertMetrics(t)
		if !c1.Delete(Labels{"one": "1", "two": "2", "three": "3"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("11", "22", "33") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("first label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"one": "1"})
		c2 := vec.MustCurryWith(Labels{"one": "11"})
		c1.WithLabelValues("2", "3").Inc()
		c2.With(Labels{"two": "22", "three": "33"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22", "three": "33"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("2", "3") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2", "three": "3"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("22", "33") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("middle label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"two": "2"})
		c2 := vec.MustCurryWith(Labels{"two": "22"})
		c1.WithLabelValues("1", "3").Inc()
		c2.With(Labels{"one": "11", "three": "33"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"one": "11", "three": "33"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("1", "3") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"one": "1", "three": "3"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("11", "33") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("last label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3"})
		c2 := vec.MustCurryWith(Labels{"three": "33"})
		c1.WithLabelValues("1", "2").Inc()
		c2.With(Labels{"one": "11", "two": "22"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22", "one": "11"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("1", "2") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2", "one": "1"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("11", "22") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("two labels", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3", "one": "1"})
		c2 := vec.MustCurryWith(Labels{"three": "33", "one": "11"})
		c1.WithLabelValues("2").Inc()
		c2.With(Labels{"two": "22"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("2") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("22") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("all labels", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3", "two": "2", "one": "1"})
		c2 := vec.MustCurryWith(Labels{"three": "33", "one": "11", "two": "22"})
		c1.WithLabelValues().Inc()
		c2.With(nil).Inc()
		assertMetrics(t)
		if !c1.Delete(Labels{}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues() {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("double curry", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3"}).MustCurryWith(Labels{"one": "1"})
		c2 := vec.MustCurryWith(Labels{"three": "33"}).MustCurryWith(Labels{"one": "11"})
		c1.WithLabelValues("2").Inc()
		c2.With(Labels{"two": "22"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("2") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("22") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("use already curried label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3"})
		if _, err := c1.GetMetricWithLabelValues("1", "2", "3"); err == nil {
			t.Error("expected error when using already curried label")
		}
		if _, err := c1.GetMetricWith(Labels{"one": "1", "two": "2", "three": "3"}); err == nil {
			t.Error("expected error when using already curried label")
		}
		assertNoMetric(t)
		c1.WithLabelValues("1", "2").Inc()
		if c1.Delete(Labels{"one": "1", "two": "2", "three": "3"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"one": "1", "two": "2"}) {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("curry already curried label", func(t *testing.T) {
		if _, err := vec.MustCurryWith(Labels{"three": "3"}).CurryWith(Labels{"three": "33"}); err == nil {
			t.Error("currying unexpectedly succeeded")
		} else if err.Error() != `label name "three" is already curried` {
			t.Error("currying returned unexpected error:", err)
		}
	})
	t.Run("unknown label", func(t *testing.T) {
		if _, err := vec.CurryWith(Labels{"foo": "bar"}); err == nil {
			t.Error("currying unexpectedly succeeded")
		} else if err.Error() != "1 unknown label(s) found during currying" {
			t.Error("currying returned unexpected error:", err)
		}
	})
	t.Run("invalid UTF-8 label value", func(t *testing.T) {
		if _, err := vec.CurryWith(Labels{"one": "\xff"}); err == nil {
			t.Error("currying with an invalid UTF-8 label value unexpectedly succeeded")
		} else if err.Error() != `label one: value "\xff" is not valid UTF-8` {
			t.Error("currying returned unexpected error:", err)
		}
		expectPanic(t, func() {
			vec.MustCurryWith(Labels{"one": "\xff"})
		}, "MustCurryWith with an invalid UTF-8 label value did not panic")
		assertNoMetric(t)
	})
}

func testConstrainedCurryVec(t *testing.T, vec *CounterVec, constraint func(string) string) {
	assertMetrics := func(t *testing.T) {
		n := 0
		for _, m := range vec.metrics {
			n += len(m)
		}
		if n != 2 {
			t.Error("expected two metrics, got", n)
		}
		m := &dto.Metric{}
		c1, err := vec.GetMetricWithLabelValues("1", "2", "3")
		if err != nil {
			t.Fatal("unexpected error getting metric:", err)
		}
		c1.Write(m)
		if want, got := 1., m.GetCounter().GetValue(); want != got {
			t.Errorf("want %f as counter value, got %f", want, got)
		}
		values := map[string]string{}
		for _, label := range m.Label {
			values[*label.Name] = *label.Value
		}
		if want, got := map[string]string{"one": "1", "two": "2", "three": constraint("3")}, values; !reflect.DeepEqual(want, got) {
			t.Errorf("want %v as label values, got %v", want, got)
		}
		m.Reset()
		c2, err := vec.GetMetricWithLabelValues("11", "22", "33")
		if err != nil {
			t.Fatal("unexpected error getting metric:", err)
		}
		c2.Write(m)
		if want, got := 1., m.GetCounter().GetValue(); want != got {
			t.Errorf("want %f as counter value, got %f", want, got)
		}
		values = map[string]string{}
		for _, label := range m.Label {
			values[*label.Name] = *label.Value
		}
		if want, got := map[string]string{"one": "11", "two": "22", "three": constraint("33")}, values; !reflect.DeepEqual(want, got) {
			t.Errorf("want %v as label values, got %v", want, got)
		}
	}

	assertNoMetric := func(t *testing.T) {
		if n := len(vec.metrics); n != 0 {
			t.Error("expected no metrics, got", n)
		}
	}

	t.Run("zero labels", func(t *testing.T) {
		c1 := vec.MustCurryWith(nil)
		c2 := vec.MustCurryWith(nil)
		c1.WithLabelValues("1", "2", "3").Inc()
		c2.With(Labels{"one": "11", "two": "22", "three": "33"}).Inc()
		assertMetrics(t)
		if !c1.Delete(Labels{"one": "1", "two": "2", "three": "3"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("11", "22", "33") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("first label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"one": "1"})
		c2 := vec.MustCurryWith(Labels{"one": "11"})
		c1.WithLabelValues("2", "3").Inc()
		c2.With(Labels{"two": "22", "three": "33"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22", "three": "33"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("2", "3") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2", "three": "3"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("22", "33") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("middle label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"two": "2"})
		c2 := vec.MustCurryWith(Labels{"two": "22"})
		c1.WithLabelValues("1", "3").Inc()
		c2.With(Labels{"one": "11", "three": "33"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"one": "11", "three": "33"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("1", "3") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"one": "1", "three": "3"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("11", "33") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("last label (constrained to static value)", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3"})
		c2 := vec.MustCurryWith(Labels{"three": "33"})
		c1.WithLabelValues("1", "2").Inc()
		c2.With(Labels{"one": "11", "two": "22"}).Inc()
		assertMetrics(t)
		if !c1.Delete(Labels{"two": "22", "one": "11"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("1", "2") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("two labels", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3", "one": "1"})
		c2 := vec.MustCurryWith(Labels{"three": "33", "one": "11"})
		c1.WithLabelValues("2").Inc()
		c2.With(Labels{"two": "22"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("2") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("22") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("all labels", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3", "two": "2", "one": "1"})
		c2 := vec.MustCurryWith(Labels{"three": "33", "one": "11", "two": "22"})
		c1.WithLabelValues().Inc()
		c2.With(nil).Inc()
		assertMetrics(t)
		if !c1.Delete(Labels{}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues() {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("double curry", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3"}).MustCurryWith(Labels{"one": "1"})
		c2 := vec.MustCurryWith(Labels{"three": "33"}).MustCurryWith(Labels{"one": "11"})
		c1.WithLabelValues("2").Inc()
		c2.With(Labels{"two": "22"}).Inc()
		assertMetrics(t)
		if c1.Delete(Labels{"two": "22"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if c2.DeleteLabelValues("2") {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"two": "2"}) {
			t.Error("deletion failed")
		}
		if !c2.DeleteLabelValues("22") {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("use already curried label", func(t *testing.T) {
		c1 := vec.MustCurryWith(Labels{"three": "3"})
		if _, err := c1.GetMetricWithLabelValues("1", "2", "3"); err == nil {
			t.Error("expected error when using already curried label")
		}
		if _, err := c1.GetMetricWith(Labels{"one": "1", "two": "2", "three": "3"}); err == nil {
			t.Error("expected error when using already curried label")
		}
		assertNoMetric(t)
		c1.WithLabelValues("1", "2").Inc()
		if c1.Delete(Labels{"one": "1", "two": "2", "three": "3"}) {
			t.Error("deletion unexpectedly succeeded")
		}
		if !c1.Delete(Labels{"one": "1", "two": "2"}) {
			t.Error("deletion failed")
		}
		assertNoMetric(t)
	})
	t.Run("curry already curried label", func(t *testing.T) {
		if _, err := vec.MustCurryWith(Labels{"three": "3"}).CurryWith(Labels{"three": "33"}); err == nil {
			t.Error("currying unexpectedly succeeded")
		} else if err.Error() != `label name "three" is already curried` {
			t.Error("currying returned unexpected error:", err)
		}
	})
	t.Run("unknown label", func(t *testing.T) {
		if _, err := vec.CurryWith(Labels{"foo": "bar"}); err == nil {
			t.Error("currying unexpectedly succeeded")
		} else if err.Error() != "1 unknown label(s) found during currying" {
			t.Error("currying returned unexpected error:", err)
		}
	})
	t.Run("invalid UTF-8 label value", func(t *testing.T) {
		// The constraint is applied before the UTF-8 check, so a value
		// that the constraint turns into valid UTF-8 is accepted.
		c1, err := vec.CurryWith(Labels{"three": "\xff"})
		if err != nil {
			t.Fatal("currying a constrained label with an invalid UTF-8 value failed:", err)
		}
		c1.WithLabelValues("1", "2").Inc()
		if !c1.DeleteLabelValues("1", "2") {
			t.Error("deletion failed")
		}
		if _, err := vec.CurryWith(Labels{"one": "\xff"}); err == nil {
			t.Error("currying an unconstrained label with an invalid UTF-8 value unexpectedly succeeded")
		} else if err.Error() != `label one: value "\xff" is not valid UTF-8` {
			t.Error("currying returned unexpected error:", err)
		}
		assertNoMetric(t)
	})
}

func BenchmarkMetricVecWithBasic(b *testing.B) {
	benchmarkMetricVecWith(b, Labels{
		"l1": "onevalue",
		"l2": "twovalue",
	})
}

func BenchmarkMetricVecWithLabelValuesBasic(b *testing.B) {
	benchmarkMetricVecWithLabelValues(b, map[string][]string{
		"l1": {"onevalue"},
		"l2": {"twovalue"},
	})
}

func BenchmarkMetricVecWithLabelValues2Keys10ValueCardinality(b *testing.B) {
	benchmarkMetricVecWithLabelValuesCardinality(b, 2, 10)
}

func BenchmarkMetricVecWithLabelValues4Keys10ValueCardinality(b *testing.B) {
	benchmarkMetricVecWithLabelValuesCardinality(b, 4, 10)
}

func BenchmarkMetricVecWithLabelValues2Keys100ValueCardinality(b *testing.B) {
	benchmarkMetricVecWithLabelValuesCardinality(b, 2, 100)
}

func BenchmarkMetricVecWithLabelValues10Keys100ValueCardinality(b *testing.B) {
	benchmarkMetricVecWithLabelValuesCardinality(b, 10, 100)
}

func BenchmarkMetricVecWithLabelValues10Keys1000ValueCardinality(b *testing.B) {
	benchmarkMetricVecWithLabelValuesCardinality(b, 10, 1000)
}

func benchmarkMetricVecWithLabelValuesCardinality(b *testing.B, nkeys, nvalues int) {
	labels := map[string][]string{}

	for i := range nkeys {
		var (
			k  = fmt.Sprintf("key-%v", i)
			vs = make([]string, 0, nvalues)
		)
		for j := range nvalues {
			vs = append(vs, fmt.Sprintf("value-%v", j))
		}
		labels[k] = vs
	}

	benchmarkMetricVecWithLabelValues(b, labels)
}

func benchmarkMetricVecWith(b *testing.B, labels map[string]string) {
	var keys []string
	for k := range labels {
		keys = append(keys, k)
	}

	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		keys,
	)

	b.ReportAllocs()
	for b.Loop() {
		vec.With(labels)
	}
}

func benchmarkMetricVecWithLabelValues(b *testing.B, labels map[string][]string) {
	var keys []string
	for k := range labels { // Map order dependent, who cares though.
		keys = append(keys, k)
	}

	values := make([]string, len(labels)) // Value cache for permutations.
	vec := NewGaugeVec(
		GaugeOpts{
			Name: "test",
			Help: "helpless",
		},
		keys,
	)

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		// Varies input across provide map entries based on key size.
		for j, k := range keys {
			candidates := labels[k]
			values[j] = candidates[i%len(candidates)]
		}

		vec.WithLabelValues(values...)
		i++
	}
}

func collectCount(c Collector) int {
	ch := make(chan Metric, 100)
	c.Collect(ch)
	close(ch)
	n := 0
	for range ch {
		n++
	}
	return n
}

func TestTTLCounterVec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 100 * time.Millisecond
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts:    CounterOpts{Name: "test_ttl_counter", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"code"}),
			TTL:            ttl,
		})

		vec.WithLabelValues("200").Add(1)
		vec.WithLabelValues("404").Add(1)

		if n := collectCount(vec); n != 2 {
			t.Fatalf("expected 2 metrics, got %d", n)
		}

		time.Sleep(ttl + 50*time.Millisecond)

		if n := collectCount(vec); n != 0 {
			t.Fatalf("expected 0 metrics after TTL, got %d", n)
		}

		cleaned := vec.CleanupExpired()
		if cleaned != 2 {
			t.Fatalf("expected 2 cleaned, got %d", cleaned)
		}
	})
}

func TestTTLGaugeVec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 100 * time.Millisecond
		vec := V2.NewGaugeVec(GaugeVecOpts{
			GaugeOpts:      GaugeOpts{Name: "test_ttl_gauge", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"method"}),
			TTL:            ttl,
		})

		vec.WithLabelValues("GET").Set(10)
		vec.WithLabelValues("POST").Set(20)

		if n := collectCount(vec); n != 2 {
			t.Fatalf("expected 2 metrics, got %d", n)
		}

		time.Sleep(ttl + 50*time.Millisecond)
		// Touch only one.
		vec.WithLabelValues("GET").Set(30)

		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 metric after partial TTL, got %d", n)
		}
		if got := metricValue(t, vec.WithLabelValues("GET")); got != 30 {
			t.Fatalf("expected surviving metric value 30, got %v", got)
		}

		cleaned := vec.CleanupExpired()
		if cleaned != 1 {
			t.Fatalf("expected 1 cleaned, got %d", cleaned)
		}
	})
}

func TestTTLHistogramVec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 100 * time.Millisecond
		vec := V2.NewHistogramVec(HistogramVecOpts{
			HistogramOpts:  HistogramOpts{Name: "test_ttl_histo", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"status"}),
			TTL:            ttl,
		})

		vec.WithLabelValues("ok").Observe(0.5)
		vec.WithLabelValues("err").Observe(1.5)

		if n := collectCount(vec); n != 2 {
			t.Fatalf("expected 2 metrics, got %d", n)
		}

		time.Sleep(ttl + 50*time.Millisecond)

		if n := collectCount(vec); n != 0 {
			t.Fatalf("expected 0 metrics after TTL, got %d", n)
		}
	})
}

func TestTTLCachedChildKeepsAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 100 * time.Millisecond
		vec := V2.NewHistogramVec(HistogramVecOpts{
			HistogramOpts:  HistogramOpts{Name: "test_ttl_cached", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"status"}),
			TTL:            ttl,
		})

		cached := vec.WithLabelValues("ok")
		cached.Observe(0.5)

		// Hot path: only Observe on the cached child (no WithLabelValues).
		for range 5 {
			time.Sleep(80 * time.Millisecond)
			cached.Observe(0.1)
		}

		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 metric still alive via cached Observe, got %d", n)
		}
	})
}

func TestTTLRefreshPreventsExpiration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 150 * time.Millisecond
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts:    CounterOpts{Name: "test_ttl_refresh", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"code"}),
			TTL:            ttl,
		})

		cached := vec.WithLabelValues("200")
		cached.Add(1)

		for range 5 {
			time.Sleep(80 * time.Millisecond)
			cached.Add(1)
		}

		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 metric still alive, got %d", n)
		}
	})
}

func TestMetricVecOptsTTLZeroAndNegative(t *testing.T) {
	desc := NewDesc("test", "help", []string{"l"}, nil)
	newMetric := func(_ ...string) Metric { return &counter{} }

	mv0 := V2.NewMetricVec(MetricVecOpts{Desc: desc, NewMetric: newMetric, TTL: 0})
	if mv0.ttl != 0 {
		t.Fatal("ttl==0 should leave metricMap.ttl at 0")
	}
	if cleaned := mv0.CleanupExpired(); cleaned != 0 {
		t.Fatalf("expected 0 cleaned, got %d", cleaned)
	}

	mvNegative := V2.NewMetricVec(MetricVecOpts{Desc: desc, NewMetric: newMetric, TTL: -time.Second})
	if cleaned := mvNegative.CleanupExpired(); cleaned != 0 {
		t.Fatalf("expected negative TTL to disable cleanup, got %d", cleaned)
	}

	reg := NewRegistry()
	reg.MustRegister(
		mv0,
		WrapCollectorWithPrefix("neg_", mvNegative),
		NewCounterVec(CounterOpts{Name: "no_ttl_counter", Help: "help"}, []string{"l"}),
	)
	if len(reg.expiredCleanersByID) != 0 {
		t.Fatalf("expected 0 expiredCleanersByID for vectors with TTL <= 0, got %d", len(reg.expiredCleanersByID))
	}

	withTTL := V2.NewCounterVec(CounterVecOpts{
		CounterOpts:    CounterOpts{Name: "with_ttl_counter", Help: "help"},
		VariableLabels: UnconstrainedLabels([]string{"l"}),
		TTL:            time.Minute,
	})
	reg.MustRegister(withTTL)
	if len(reg.expiredCleanersByID) != 1 {
		t.Fatalf("expected 1 expiredCleaner after registering TTL vector, got %d", len(reg.expiredCleanersByID))
	}
	if !reg.Unregister(withTTL) || len(reg.expiredCleanersByID) != 0 {
		t.Fatalf("expected 0 expiredCleanersByID after unregistering TTL vector, got %d", len(reg.expiredCleanersByID))
	}
}

func TestTTLZeroMeansNoExpiration(t *testing.T) {
	vec := NewCounterVec(CounterOpts{
		Name: "test_no_ttl",
		Help: "test",
	}, []string{"code"})

	vec.WithLabelValues("200").Add(1)

	cleaned := vec.CleanupExpired()
	if cleaned != 0 {
		t.Fatalf("expected 0 cleaned with no TTL, got %d", cleaned)
	}

	if n := collectCount(vec); n != 1 {
		t.Fatalf("expected 1 metric, got %d", n)
	}
}

func TestTTLWithGetMetricWith(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 100 * time.Millisecond
		vec := V2.NewGaugeVec(GaugeVecOpts{
			GaugeOpts:      GaugeOpts{Name: "test_ttl_getmetricwith", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"method"}),
			TTL:            ttl,
		})

		g, err := vec.GetMetricWith(Labels{"method": "GET"})
		if err != nil {
			t.Fatal(err)
		}
		g.Set(42)

		time.Sleep(ttl + 50*time.Millisecond)

		if n := collectCount(vec); n != 0 {
			t.Fatalf("expected 0 after TTL, got %d", n)
		}

		g, _ = vec.GetMetricWith(Labels{"method": "GET"})
		g.Set(99)

		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 after re-access, got %d", n)
		}
	})
}

func TestRegistryGatherCleansExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 80 * time.Millisecond
		reg := NewRegistry()
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts:    CounterOpts{Name: "ttl_reg_gather", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"code"}),
			TTL:            ttl,
		})
		reg.MustRegister(vec)

		vec.WithLabelValues("200").Add(1)
		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 metric before sleep, got %d", n)
		}

		time.Sleep(ttl + 40*time.Millisecond)

		if _, err := reg.Gather(); err != nil {
			t.Fatal(err)
		}

		if n := collectCount(vec); n != 0 {
			t.Fatalf("expected 0 metrics after Gather cleanup, got %d", n)
		}
		if cleaned := vec.CleanupExpired(); cleaned != 0 {
			t.Fatalf("expected nothing left to clean, got %d", cleaned)
		}
	})
}

func TestTTLZeroHasNoWrapper(t *testing.T) {
	vec := NewCounterVec(CounterOpts{Name: "ttl_zero_wrap", Help: "test"}, []string{"code"})
	c := vec.WithLabelValues("200")
	if _, ok := c.(*ttlCounter); ok {
		t.Fatal("TTL==0 must not wrap children in ttlCounter")
	}
	if _, ok := c.(*counter); !ok {
		t.Fatalf("TTL==0 child should be *counter, got %T", c)
	}
}

func TestTTLWrapsChildren(t *testing.T) {
	vec := V2.NewCounterVec(CounterVecOpts{
		CounterOpts:    CounterOpts{Name: "ttl_wrap", Help: "test"},
		VariableLabels: UnconstrainedLabels([]string{"code"}),
		TTL:            time.Minute,
	})
	c := vec.WithLabelValues("200")
	if _, ok := c.(*ttlCounter); !ok {
		t.Fatalf("TTL>0 child should be *ttlCounter, got %T", c)
	}

	gvec := V2.NewGaugeVec(GaugeVecOpts{
		GaugeOpts:      GaugeOpts{Name: "ttl_wrap_g", Help: "test"},
		VariableLabels: UnconstrainedLabels([]string{"code"}),
		TTL:            time.Minute,
	})
	if _, ok := gvec.WithLabelValues("200").(*ttlGauge); !ok {
		t.Fatal("expected *ttlGauge")
	}

	hvec := V2.NewHistogramVec(HistogramVecOpts{
		HistogramOpts:  HistogramOpts{Name: "ttl_wrap_h", Help: "test"},
		VariableLabels: UnconstrainedLabels([]string{"code"}),
		TTL:            time.Minute,
	})
	if _, ok := hvec.WithLabelValues("200").(*ttlHistogram); !ok {
		t.Fatal("expected *ttlHistogram")
	}

	svec := V2.NewSummaryVec(SummaryVecOpts{
		SummaryOpts:    SummaryOpts{Name: "ttl_wrap_s", Help: "test"},
		VariableLabels: UnconstrainedLabels([]string{"code"}),
		TTL:            time.Minute,
	})
	if _, ok := svec.WithLabelValues("200").(*ttlSummary); !ok {
		t.Fatal("expected *ttlSummary")
	}
}

func TestTTLCustomMetricVecPreservesMetric(t *testing.T) {
	desc := NewDesc("ttl_custom", "help", []string{"l"}, nil)
	child := &counter{}
	mv := V2.NewMetricVec(MetricVecOpts{
		Desc:      desc,
		NewMetric: func(_ ...string) Metric { return child },
		TTL:       time.Minute,
	})
	metric, err := mv.GetMetricWithLabelValues("x")
	if err != nil {
		t.Fatal(err)
	}
	if metric != child {
		t.Fatalf("expected original custom child, got %T", metric)
	}
}

func TestTTLOrphanedCachedHandleAfterCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 50 * time.Millisecond
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts:    CounterOpts{Name: "ttl_orphan", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"code"}),
			TTL:            ttl,
		})

		cached := vec.WithLabelValues("200")
		cached.Add(1)

		time.Sleep(ttl + 20*time.Millisecond)
		if n := vec.CleanupExpired(); n != 1 {
			t.Fatalf("expected 1 cleaned, got %d", n)
		}

		// Cached handle is detached: updates are not exported.
		cached.Add(5)
		if n := collectCount(vec); n != 0 {
			t.Fatalf("expected 0 exported after orphan update, got %d", n)
		}

		// Re-lookup creates a fresh child.
		fresh := vec.WithLabelValues("200")
		if fresh == cached {
			t.Fatal("expected a new child metric after cleanup")
		}
		fresh.Add(1)
		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 after re-lookup, got %d", n)
		}
		if got := metricValue(t, fresh); got != 1 {
			t.Fatalf("expected fresh metric value 1, got %v", got)
		}
	})
}

func TestTTLWithCollisions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vec := V2.NewCounterVec(CounterVecOpts{
			CounterOpts:    CounterOpts{Name: "ttl_collision", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"code"}),
			TTL:            50 * time.Millisecond,
		})
		vec.hashAdd = func(_ uint64, _ string) uint64 { return 1 }

		vec.WithLabelValues("old").Add(1)
		survivor := vec.WithLabelValues("survivor")
		survivor.Add(2)
		time.Sleep(30 * time.Millisecond)

		fresh := vec.WithLabelValues("survivor")
		if fresh != survivor {
			t.Fatal("lookup replaced the live surviving metric")
		}
		fresh.Add(3)
		time.Sleep(30 * time.Millisecond)

		if cleaned := vec.CleanupExpired(); cleaned != 1 {
			t.Fatalf("expected one collided metric to be cleaned, got %d", cleaned)
		}
		if got := metricValue(t, fresh); got != 5 {
			t.Fatalf("expected surviving metric value 5, got %v", got)
		}
		if got := collectCount(vec); got != 1 {
			t.Fatalf("expected one surviving collided metric, got %d", got)
		}
		for _, bucket := range vec.metrics {
			if len(bucket) != 1 {
				t.Fatalf("expected one entry after compaction, got %d", len(bucket))
			}
			if tail := bucket[:cap(bucket)][1]; tail.metric != nil || tail.values != nil {
				t.Fatal("compaction retained references to an expired metric")
			}
		}

		// Verify expired lookup replacement (WithLabelValues and With) in a bucket with collisions.
		expLV := vec.WithLabelValues("exp_lv")
		expLV.Add(10)
		expMap := vec.With(Labels{"code": "exp_map"})
		expMap.Add(20)
		time.Sleep(30 * time.Millisecond)

		fresh.Add(1)
		time.Sleep(30 * time.Millisecond)

		replacedLV := vec.WithLabelValues("exp_lv")
		if replacedLV == expLV || metricValue(t, replacedLV) != 0 {
			t.Fatal("expected expired collided metric to be replaced by WithLabelValues")
		}
		replacedMap := vec.With(Labels{"code": "exp_map"})
		if replacedMap == expMap || metricValue(t, replacedMap) != 0 {
			t.Fatal("expected expired collided metric to be replaced by With")
		}
		if got := metricValue(t, fresh); got != 6 {
			t.Fatalf("expected surviving collided metric value 6, got %v", got)
		}

		time.Sleep(60 * time.Millisecond)
		if cleaned := vec.CleanupExpired(); cleaned != 3 {
			t.Fatalf("expected all 3 collided metrics cleaned, got %d", cleaned)
		}
		if len(vec.metrics) != 0 {
			t.Fatalf("expected empty metrics map after cleaning all collided entries, got %d buckets", len(vec.metrics))
		}
	})
}

func metricValue(t *testing.T, metric Metric) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := metric.Write(m); err != nil {
		t.Fatal(err)
	}
	if m.Gauge != nil {
		return m.GetGauge().GetValue()
	}
	return m.GetCounter().GetValue()
}

func TestTTLSummaryVec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ttl := 100 * time.Millisecond
		vec := V2.NewSummaryVec(SummaryVecOpts{
			SummaryOpts:    SummaryOpts{Name: "test_ttl_summary", Help: "test"},
			VariableLabels: UnconstrainedLabels([]string{"code"}),
			TTL:            ttl,
		})

		cached := vec.WithLabelValues("ok")
		cached.Observe(0.5)

		for range 5 {
			time.Sleep(80 * time.Millisecond)
			cached.Observe(0.1)
		}
		if n := collectCount(vec); n != 1 {
			t.Fatalf("expected 1 metric via cached Observe, got %d", n)
		}

		time.Sleep(ttl + 50*time.Millisecond)
		if n := collectCount(vec); n != 0 {
			t.Fatalf("expected 0 after idle TTL, got %d", n)
		}
	})
}

// cleanupCallSpy tracks whether Gather invoked CleanupExpired.
type cleanupCallSpy struct {
	selfCollector
	desc  *Desc
	calls int
}

func (s *cleanupCallSpy) Desc() *Desc { return s.desc }

func (s *cleanupCallSpy) Write(out *dto.Metric) error {
	return populateMetric(GaugeValue, 0, nil, nil, out, nil)
}

func (s *cleanupCallSpy) CleanupExpired() int {
	s.calls++
	return 0
}

func TestRegistryGatherCallsCleanup(t *testing.T) {
	reg := NewRegistry()

	direct := &cleanupCallSpy{desc: NewDesc("spy_direct", "help", nil, nil)}
	direct.init(direct)
	wrapped := &cleanupCallSpy{desc: NewDesc("spy_wrapped", "help", nil, nil)}
	wrapped.init(wrapped)

	reg.MustRegister(direct, WrapCollectorWith(Labels{"scope": "wrapped"}, wrapped))
	if _, err := reg.Gather(); err != nil {
		t.Fatal(err)
	}
	if direct.calls != 1 {
		t.Fatalf("Gather must CleanupExpired on direct collectors, got %d calls", direct.calls)
	}
	if wrapped.calls != 1 {
		t.Fatalf("Gather must CleanupExpired through wrapping collectors, got %d calls", wrapped.calls)
	}
}
