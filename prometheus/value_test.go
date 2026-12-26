// Copyright 2018 The Prometheus Authors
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
	"strconv"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNewConstMetricInvalidLabelValues(t *testing.T) {
	testCases := []struct {
		desc   string
		labels Labels
	}{
		{
			desc:   "non utf8 label value",
			labels: Labels{"a": "\xFF"},
		},
		{
			desc:   "not enough label values",
			labels: Labels{},
		},
		{
			desc:   "too many label values",
			labels: Labels{"a": "1", "b": "2"},
		},
	}

	for _, test := range testCases {
		metricDesc := NewDesc(
			"sample_value",
			"sample value",
			[]string{"a"},
			Labels{},
		)

		expectPanic(t, func() {
			MustNewConstMetric(metricDesc, CounterValue, 0.3, "\xFF")
		}, "WithLabelValues: expected panic because: "+test.desc)

		if _, err := NewConstMetric(metricDesc, CounterValue, 0.3, "\xFF"); err == nil {
			t.Errorf("NewConstMetric: expected error because: %s", test.desc)
		}
	}
}

func TestNewConstMetricWithCreatedTimestamp(t *testing.T) {
	now := time.Now()

	for _, tcase := range []struct {
		desc             string
		metricType       ValueType
		createdTimestamp time.Time
		expecErr         bool
		expectedCt       *timestamppb.Timestamp
	}{
		{
			desc:             "gauge with CT",
			metricType:       GaugeValue,
			createdTimestamp: now,
			expecErr:         true,
			expectedCt:       nil,
		},
		{
			desc:             "counter with CT",
			metricType:       CounterValue,
			createdTimestamp: now,
			expecErr:         false,
			expectedCt:       timestamppb.New(now),
		},
	} {
		t.Run(tcase.desc, func(t *testing.T) {
			metricDesc := NewDesc(
				"sample_value",
				"sample value",
				nil,
				nil,
			)
			m, err := NewConstMetricWithCreatedTimestamp(metricDesc, tcase.metricType, float64(1), tcase.createdTimestamp)
			if tcase.expecErr && err == nil {
				t.Errorf("Expected error is test %s, got no err", tcase.desc)
			}
			if !tcase.expecErr && err != nil {
				t.Errorf("Didn't expect error in test %s, got %s", tcase.desc, err.Error())
			}

			if tcase.expectedCt != nil {
				var metric dto.Metric
				m.Write(&metric)
				if metric.Counter.CreatedTimestamp.AsTime() != tcase.expectedCt.AsTime() {
					t.Errorf("Expected timestamp %v, got %v", tcase.expectedCt, &metric.Counter.CreatedTimestamp)
				}
			}
		})
	}
}

func TestMakeLabelPairs(t *testing.T) {
	tests := []struct {
		name        string
		desc        *Desc
		labelValues []string
		want        []*dto.LabelPair
	}{
		{
			name:        "no labels",
			desc:        NewDesc("metric-1", "", nil, nil),
			labelValues: nil,
			want:        nil,
		},
		{
			name: "only constant labels",
			desc: NewDesc("metric-1", "", nil, map[string]string{
				"label-1": "1",
				"label-2": "2",
				"label-3": "3",
			}),
			labelValues: nil,
			want: []*dto.LabelPair{
				{Name: new("label-1"), Value: new("1")},
				{Name: new("label-2"), Value: new("2")},
				{Name: new("label-3"), Value: new("3")},
			},
		},
		{
			name:        "only variable labels",
			desc:        NewDesc("metric-1", "", []string{"var-label-1", "var-label-2", "var-label-3"}, nil),
			labelValues: []string{"1", "2", "3"},
			want: []*dto.LabelPair{
				{Name: new("var-label-1"), Value: new("1")},
				{Name: new("var-label-2"), Value: new("2")},
				{Name: new("var-label-3"), Value: new("3")},
			},
		},
		{
			name: "variable and const labels",
			desc: NewDesc("metric-1", "", []string{"var-label-1", "var-label-2", "var-label-3"}, map[string]string{
				"label-1": "1",
				"label-2": "2",
				"label-3": "3",
			}),
			labelValues: []string{"1", "2", "3"},
			want: []*dto.LabelPair{
				{Name: new("label-1"), Value: new("1")},
				{Name: new("label-2"), Value: new("2")},
				{Name: new("label-3"), Value: new("3")},
				{Name: new("var-label-1"), Value: new("1")},
				{Name: new("var-label-2"), Value: new("2")},
				{Name: new("var-label-3"), Value: new("3")},
			},
		},
		{
			name: "unsorted variable and const labels are sorted",
			desc: NewDesc("metric-1", "", []string{"var-label-3", "var-label-2", "var-label-1"}, map[string]string{
				"label-3": "3",
				"label-2": "2",
				"label-1": "1",
			}),
			labelValues: []string{"3", "2", "1"},
			want: []*dto.LabelPair{
				{Name: new("label-1"), Value: new("1")},
				{Name: new("label-2"), Value: new("2")},
				{Name: new("label-3"), Value: new("3")},
				{Name: new("var-label-1"), Value: new("1")},
				{Name: new("var-label-2"), Value: new("2")},
				{Name: new("var-label-3"), Value: new("3")},
			},
		},
		{
			name: "interleaved sorted variable and const labels",
			desc: NewDesc("metric-1", "", []string{"b", "d"}, map[string]string{
				"a": "const-a",
				"c": "const-c",
				"e": "const-e",
			}),
			labelValues: []string{"var-b", "var-d"},
			want: []*dto.LabelPair{
				{Name: new("a"), Value: new("const-a")},
				{Name: new("b"), Value: new("var-b")},
				{Name: new("c"), Value: new("const-c")},
				{Name: new("d"), Value: new("var-d")},
				{Name: new("e"), Value: new("const-e")},
			},
		},
		{
			name: "variable labels around const labels",
			desc: NewDesc("metric-1", "", []string{"z", "a"}, map[string]string{
				"n": "const-n",
				"m": "const-m",
			}),
			labelValues: []string{"var-z", "var-a"},
			want: []*dto.LabelPair{
				{Name: new("a"), Value: new("var-a")},
				{Name: new("m"), Value: new("const-m")},
				{Name: new("n"), Value: new("const-n")},
				{Name: new("z"), Value: new("var-z")},
			},
		},
		{
			name: "interleaved unsorted variable and const labels",
			desc: NewDesc("metric-1", "", []string{"d", "b"}, map[string]string{
				"e": "const-e",
				"c": "const-c",
				"a": "const-a",
			}),
			labelValues: []string{"var-d", "var-b"},
			want: []*dto.LabelPair{
				{Name: new("a"), Value: new("const-a")},
				{Name: new("b"), Value: new("var-b")},
				{Name: new("c"), Value: new("const-c")},
				{Name: new("d"), Value: new("var-d")},
				{Name: new("e"), Value: new("const-e")},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MakeLabelPairs(tt.desc, tt.labelValues); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("%v != %v", got, tt.want)
			}
		})
	}
}

var new1LabelDescFunc = func() *Desc {
	return NewDesc(
		"metric",
		"help",
		[]string{"var-label-1"},
		Labels{"const-label-1": "value"})
}

// new3LabelsDescFunc and new10LabelsDescFunc use unsorted label names, so
// NewDesc builds sortedIndices. The sorted variants below skip it.
var new3LabelsDescFunc = func() *Desc {
	return NewDesc(
		"metric",
		"help",
		[]string{"var-label-1", "var-label-3", "var-label-2"},
		Labels{"const-label-1": "value", "const-label-3": "value", "const-label-2": "value"})
}

var new10LabelsDescFunc = func() *Desc {
	return NewDesc(
		"metric",
		"help",
		[]string{"var-label-5", "var-label-1", "var-label-3", "var-label-2", "var-label-10", "var-label-4", "var-label-7", "var-label-8", "var-label-9", "var-label-6"},
		Labels{"const-label-4": "value", "const-label-1": "value", "const-label-7": "value", "const-label-2": "value", "const-label-9": "value", "const-label-8": "value", "const-label-10": "value", "const-label-3": "value", "const-label-6": "value", "const-label-5": "value"})
}

var new3SortedLabelsDescFunc = func() *Desc {
	return NewDesc(
		"metric",
		"help",
		[]string{"var-label-1", "var-label-2", "var-label-3"},
		Labels{"const-label-1": "value", "const-label-2": "value", "const-label-3": "value"})
}

var new10SortedLabelsDescFunc = func() *Desc {
	return NewDesc(
		"metric",
		"help",
		[]string{"var-label-0", "var-label-1", "var-label-2", "var-label-3", "var-label-4", "var-label-5", "var-label-6", "var-label-7", "var-label-8", "var-label-9"},
		Labels{"const-label-0": "value", "const-label-1": "value", "const-label-2": "value", "const-label-3": "value", "const-label-4": "value", "const-label-5": "value", "const-label-6": "value", "const-label-7": "value", "const-label-8": "value", "const-label-9": "value"})
}

// benchLabelsName keeps the names of the unsorted cases stable so that results
// stay comparable with older benchmark runs.
func benchLabelsName(labels int, sorted bool) string {
	if sorted {
		return fmt.Sprintf("sorted-labels=%v", labels)
	}
	return fmt.Sprintf("labels=%v", labels)
}

// Recommended CLI invocation:
//
//	export bench=makeLabelPairs && go test ./prometheus -run '^$' -bench '^BenchmarkMakeLabelPairs$' -benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem | tee ${bench}.txt
func BenchmarkMakeLabelPairs(b *testing.B) {
	for _, bm := range []struct {
		sorted              bool
		desc                *Desc
		makeLabelPairValues []string
	}{
		{
			desc:                new1LabelDescFunc(),
			makeLabelPairValues: []string{"value"},
		},
		{
			desc:                new3LabelsDescFunc(),
			makeLabelPairValues: []string{"value", "value", "value"},
		},
		{
			desc:                new10LabelsDescFunc(),
			makeLabelPairValues: []string{"value", "value", "value", "value", "value", "value", "value", "value", "value", "value"},
		},
		{
			sorted:              true,
			desc:                new3SortedLabelsDescFunc(),
			makeLabelPairValues: []string{"value", "value", "value"},
		},
		{
			sorted:              true,
			desc:                new10SortedLabelsDescFunc(),
			makeLabelPairValues: []string{"value", "value", "value", "value", "value", "value", "value", "value", "value", "value"},
		},
	} {
		b.Run(benchLabelsName(len(bm.makeLabelPairValues), bm.sorted), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				MakeLabelPairs(bm.desc, bm.makeLabelPairValues)
			}
		})
	}
}

// Recommended CLI invocation:
//
//	export bench=constMetricFlow && go test ./prometheus -run '^$' -bench '^BenchmarkConstMetricFlow$' -benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem | tee ${bench}.txt
func BenchmarkConstMetricFlow(b *testing.B) {
	for _, bm := range []struct {
		sorted      bool
		descFunc    func() *Desc
		labelValues []string
	}{
		{
			descFunc:    new1LabelDescFunc,
			labelValues: []string{"value"},
		},
		{
			descFunc:    new3LabelsDescFunc,
			labelValues: []string{"value", "value", "value"},
		},
		{
			descFunc:    new10LabelsDescFunc,
			labelValues: []string{"value", "value", "value", "value", "value", "value", "value", "value", "value", "value"},
		},
		{
			sorted:      true,
			descFunc:    new3SortedLabelsDescFunc,
			labelValues: []string{"value", "value", "value"},
		},
		{
			sorted:      true,
			descFunc:    new10SortedLabelsDescFunc,
			labelValues: []string{"value", "value", "value", "value", "value", "value", "value", "value", "value", "value"},
		},
	} {
		b.Run(benchLabelsName(len(bm.labelValues), bm.sorted), func(b *testing.B) {
			for _, metricsToCreate := range []int{1, 2, 3, 5} {
				b.Run(fmt.Sprintf("metrics=%v", metricsToCreate), func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						desc := bm.descFunc()
						for range metricsToCreate {
							_, err := NewConstMetric(desc, GaugeValue, 1.0, bm.labelValues...)
							if err != nil {
								b.Fatal(err)
							}
						}
					}
				})
			}
		})
	}
}

type constMetricsCollector struct {
	desc        *Desc
	labelValues [][]string
}

func (c constMetricsCollector) Describe(ch chan<- *Desc) {
	ch <- c.desc
}

func (c constMetricsCollector) Collect(ch chan<- Metric) {
	for _, lvs := range c.labelValues {
		ch <- MustNewConstMetric(c.desc, GaugeValue, 1, lvs...)
	}
}

// Recommended CLI invocation:
//
//	export bench=registryGatherConstMetrics && go test ./prometheus -run '^$' -bench '^BenchmarkRegistryGatherConstMetrics$' -benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem | tee ${bench}.txt
func BenchmarkRegistryGatherConstMetrics(b *testing.B) {
	for _, bm := range []struct {
		sorted      bool
		descFunc    func() *Desc
		labelValues []string
	}{
		{
			descFunc:    new1LabelDescFunc,
			labelValues: []string{"value"},
		},
		{
			descFunc:    new3LabelsDescFunc,
			labelValues: []string{"value", "value", "value"},
		},
		{
			descFunc:    new10LabelsDescFunc,
			labelValues: []string{"value", "value", "value", "value", "value", "value", "value", "value", "value", "value"},
		},
		{
			sorted:      true,
			descFunc:    new3SortedLabelsDescFunc,
			labelValues: []string{"value", "value", "value"},
		},
		{
			sorted:      true,
			descFunc:    new10SortedLabelsDescFunc,
			labelValues: []string{"value", "value", "value", "value", "value", "value", "value", "value", "value", "value"},
		},
	} {
		b.Run(benchLabelsName(len(bm.labelValues), bm.sorted), func(b *testing.B) {
			c := constMetricsCollector{desc: bm.descFunc(), labelValues: make([][]string, 1000)}
			for i := range c.labelValues {
				lvs := append([]string(nil), bm.labelValues...)
				lvs[0] = strconv.Itoa(i)
				c.labelValues[i] = lvs
			}
			reg := NewRegistry()
			reg.MustRegister(c)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := reg.Gather(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestNewConstMetricWrite(t *testing.T) {
	desc := NewDesc("sample_value", "sample value", []string{"label"}, Labels{"const": "c"})

	for _, tc := range []struct {
		valueType               ValueType
		counter, gauge, untyped bool
	}{
		{valueType: CounterValue, counter: true},
		{valueType: GaugeValue, gauge: true},
		{valueType: UntypedValue, untyped: true},
	} {
		t.Run(tc.valueType.ToDTO().String(), func(t *testing.T) {
			m, err := NewConstMetric(desc, tc.valueType, 42, "l")
			if err != nil {
				t.Fatal(err)
			}

			// Reuse a message with every type set to check that Write clears the others.
			out := &dto.Metric{
				Counter:   &dto.Counter{},
				Gauge:     &dto.Gauge{},
				Untyped:   &dto.Untyped{},
				Histogram: &dto.Histogram{},
				Summary:   &dto.Summary{},
			}
			if err := m.Write(out); err != nil {
				t.Fatal(err)
			}

			if got := out.GetLabel(); len(got) != 2 ||
				got[0].GetName() != "const" || got[0].GetValue() != "c" ||
				got[1].GetName() != "label" || got[1].GetValue() != "l" {
				t.Fatalf("unexpected label pairs: %v", got)
			}
			if (out.Counter != nil) != tc.counter || (out.Gauge != nil) != tc.gauge || (out.Untyped != nil) != tc.untyped ||
				out.Histogram != nil || out.Summary != nil {
				t.Fatalf("unexpected types set: %v", out)
			}
			value := out.GetCounter().GetValue() + out.GetGauge().GetValue() + out.GetUntyped().GetValue()
			if value != 42 {
				t.Errorf("expected value 42, got %v", value)
			}
		})
	}

	if _, err := NewConstMetric(desc, ValueType(99), 42, "l"); err == nil {
		t.Error("expected error for unknown value type")
	}
}

var constMetricSink Metric

func TestNewConstMetricAllocs(t *testing.T) {
	desc := NewDesc("sample_value", "sample value", nil, nil)

	// The metric, its dto message and the value share one allocation.
	allocs := testing.AllocsPerRun(100, func() {
		constMetricSink = MustNewConstMetric(desc, GaugeValue, 1)
	})
	if allocs != 1 {
		t.Errorf("expected 1 allocation, got %v", allocs)
	}
}
