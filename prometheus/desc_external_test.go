// Copyright The Prometheus Authors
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

package prometheus_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

type descOnlyCollector struct {
	descs []*prometheus.Desc
}

func (c descOnlyCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.descs {
		ch <- d
	}
}

func (descOnlyCollector) Collect(chan<- prometheus.Metric) {}

func TestDescDimensionHashDollarPrefixLabels(t *testing.T) {
	t.Run("rejects inconsistent constant and variable label splits", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			first  prometheus.Collector
			second prometheus.Collector
		}{
			{
				name: "const dollar label vs variable label",
				first: prometheus.NewCounter(prometheus.CounterOpts{
					Name:        "dollar_collision_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"$env": "prod"},
				}),
				second: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name: "dollar_collision_total",
					Help: "Help.",
				}, []string{"env"}),
			},
			{
				name: "swapped const dollar label and variable label with same const value",
				first: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name:        "dollar_swap_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"$a": "1"},
				}, []string{"b"}),
				second: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name:        "dollar_swap_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"$b": "1"},
				}, []string{"a"}),
			},
			{
				name: "extra const dollar label vs variable label alongside shared const label",
				first: prometheus.NewCounter(prometheus.CounterOpts{
					Name:        "dollar_shared_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"$a": "1", "b": "2"},
				}),
				second: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name:        "dollar_shared_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"b": "2"},
				}, []string{"a"}),
			},
			{
				name: "plain ASCII const labels {a, b} vs const {a} and variable {b}",
				first: prometheus.NewCounter(prometheus.CounterOpts{
					Name:        "ascii_split_shift_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"a": "1", "b": "2"},
				}),
				second: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name:        "ascii_split_shift_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"a": "1"},
				}, []string{"b"}),
			},
			{
				name: "plain ASCII const {a, b} + variable {c} vs const {a} + variable {b, c}",
				first: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name:        "ascii_split_shift_three_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"a": "1", "b": "2"},
				}, []string{"c"}),
				second: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name:        "ascii_split_shift_three_total",
					Help:        "Help.",
					ConstLabels: prometheus.Labels{"a": "1"},
				}, []string{"b", "c"}),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reg := prometheus.NewPedanticRegistry()
				if err := reg.Register(tc.first); err != nil {
					t.Fatalf("failed to register first collector: %v", err)
				}
				err := reg.Register(tc.second)
				if err == nil {
					t.Fatal("expected inconsistent descriptor error, got nil")
				}
				if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
					t.Fatalf("expected inconsistent descriptor error, got AlreadyRegisteredError: %v", err)
				}
				if !strings.Contains(err.Error(), "different label names or a different help string") {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		}
	})

	t.Run("rejects inconsistent descriptors within one collector", func(t *testing.T) {
		reg := prometheus.NewPedanticRegistry()
		err := reg.Register(descOnlyCollector{
			descs: []*prometheus.Desc{
				prometheus.NewDesc("single_collector_total", "Help.", nil, prometheus.Labels{"$env": "prod"}),
				prometheus.NewDesc("single_collector_total", "Help.", []string{"env"}, nil),
			},
		})
		if err == nil {
			t.Fatal("expected inconsistent descriptor error, got nil")
		}
		if !strings.Contains(err.Error(), "inconsistent label names or help strings") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("accepts consistent descriptors with dollar labels regardless of variable label order", func(t *testing.T) {
		reg := prometheus.NewPedanticRegistry()
		first := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "consistent_dollar_total",
			Help:        "Help.",
			ConstLabels: prometheus.Labels{"$scope": "a"},
		}, []string{"b", "$a"})
		second := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "consistent_dollar_total",
			Help:        "Help.",
			ConstLabels: prometheus.Labels{"$scope": "b"},
		}, []string{"$a", "b"})

		if err := reg.Register(first); err != nil {
			t.Fatalf("failed to register first collector: %v", err)
		}
		if err := reg.Register(second); err != nil {
			t.Fatalf("failed to register second collector: %v", err)
		}
	})

	t.Run("rejects duplicate label names across constant and variable labels", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			varLabels   []string
			constLabels prometheus.Labels
		}{
			{
				name:        "const with empty value and variable",
				varLabels:   []string{"a"},
				constLabels: prometheus.Labels{"a": ""},
			},
			{
				name:      "sorted duplicate variable labels",
				varLabels: []string{"a", "a"},
			},
			{
				name:      "unsorted duplicate variable labels",
				varLabels: []string{"b", "a", "b"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				desc := prometheus.NewDesc("dup_labels_total", "Help.", tc.varLabels, tc.constLabels)
				if desc.Err() == nil {
					t.Fatal("expected duplicate label names error, got nil")
				}
			})
		}
	})
}

func TestV2VecNilVariableLabels(t *testing.T) {
	for _, test := range []struct {
		name string
		new  func() *prometheus.MetricVec
	}{
		{"counter", func() *prometheus.MetricVec {
			return prometheus.V2.NewCounterVec(prometheus.CounterVecOpts{
				CounterOpts: prometheus.CounterOpts{Name: "counter"},
			}).MetricVec
		}},
		{"gauge", func() *prometheus.MetricVec {
			return prometheus.V2.NewGaugeVec(prometheus.GaugeVecOpts{
				GaugeOpts: prometheus.GaugeOpts{Name: "gauge"},
			}).MetricVec
		}},
		{"histogram", func() *prometheus.MetricVec {
			return prometheus.V2.NewHistogramVec(prometheus.HistogramVecOpts{
				HistogramOpts: prometheus.HistogramOpts{Name: "histogram"},
			}).MetricVec
		}},
		{"summary", func() *prometheus.MetricVec {
			return prometheus.V2.NewSummaryVec(prometheus.SummaryVecOpts{
				SummaryOpts: prometheus.SummaryOpts{Name: "summary"},
			}).MetricVec
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := test.new().GetMetricWithLabelValues(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
