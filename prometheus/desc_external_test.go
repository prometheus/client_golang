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
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
)

func TestV2NewDescNilVariableLabels(t *testing.T) {
	for _, test := range []struct {
		name        string
		fqName      string
		constLabels prometheus.Labels
		opts        []prometheus.DescOpt
		wantErr     bool
	}{
		{name: "nil const labels", fqName: "sample_metric"},
		{name: "empty const labels", fqName: "sample_metric", constLabels: prometheus.Labels{}},
		{name: "const labels", fqName: "sample_metric", constLabels: prometheus.Labels{"service": "test"}},
		{name: "unit", fqName: "sample_metric_seconds", opts: []prometheus.DescOpt{prometheus.WithUnit("seconds")}},
		{name: "invalid name", wantErr: true},
		{name: "invalid const label name", fqName: "sample_metric", constLabels: prometheus.Labels{"__reserved": "test"}, wantErr: true},
		{name: "invalid const label value", fqName: "sample_metric", constLabels: prometheus.Labels{"service": "\xff"}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("NewDesc panicked: %v", r)
				}
			}()
			desc := prometheus.V2.NewDesc(test.fqName, "help", nil, test.constLabels, test.opts...)
			if (desc.Err() != nil) != test.wantErr {
				t.Fatalf("NewDesc error: got %v, want error: %v", desc.Err(), test.wantErr)
			}
			want := prometheus.V2.NewDesc(test.fqName, "help", prometheus.UnconstrainedLabels(nil), test.constLabels, test.opts...)
			var gotErr, wantErr string
			if err := desc.Err(); err != nil {
				gotErr = err.Error()
			}
			if err := want.Err(); err != nil {
				wantErr = err.Error()
			}
			if gotErr != wantErr || desc.String() != want.String() {
				t.Fatalf("nil and empty variable labels differ: got %s (%v), want %s (%v)", desc, desc.Err(), want, want.Err())
			}
			if test.wantErr {
				if _, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, 7); err == nil {
					t.Fatal("NewConstMetric accepted an invalid descriptor")
				}
				return
			}
			var gotMetric, wantMetric dto.Metric
			if err := prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 7).Write(&gotMetric); err != nil {
				t.Fatal(err)
			}
			if err := prometheus.MustNewConstMetric(want, prometheus.GaugeValue, 7).Write(&wantMetric); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(&gotMetric, &wantMetric) {
				t.Fatalf("nil and empty variable labels produce different metrics: got %s, want %s", &gotMetric, &wantMetric)
			}
		})
	}
}

func TestV2VecNilVariableLabels(t *testing.T) {
	for _, test := range []struct {
		name string
		new  func(time.Duration) *prometheus.MetricVec
		want string
	}{
		{
			name: "counter",
			new: func(ttl time.Duration) *prometheus.MetricVec {
				vec := prometheus.V2.NewCounterVec(prometheus.CounterVecOpts{
					CounterOpts: prometheus.CounterOpts{Name: "sample_total", Help: "help", ConstLabels: prometheus.Labels{"service": "test"}},
					TTL:         ttl,
				})
				vec.WithLabelValues().Inc()
				return vec.MetricVec
			},
			want: `
# HELP sample_total help
# TYPE sample_total counter
sample_total{service="test"} 1
`,
		},
		{
			name: "gauge",
			new: func(ttl time.Duration) *prometheus.MetricVec {
				vec := prometheus.V2.NewGaugeVec(prometheus.GaugeVecOpts{
					GaugeOpts: prometheus.GaugeOpts{Name: "sample", Help: "help", ConstLabels: prometheus.Labels{"service": "test"}},
					TTL:       ttl,
				})
				vec.WithLabelValues().Set(1)
				return vec.MetricVec
			},
			want: `
# HELP sample help
# TYPE sample gauge
sample{service="test"} 1
`,
		},
		{
			name: "summary",
			new: func(ttl time.Duration) *prometheus.MetricVec {
				vec := prometheus.V2.NewSummaryVec(prometheus.SummaryVecOpts{
					SummaryOpts: prometheus.SummaryOpts{Name: "sample", Help: "help", ConstLabels: prometheus.Labels{"service": "test"}},
					TTL:         ttl,
				})
				vec.WithLabelValues().Observe(1)
				return vec.MetricVec
			},
			want: `
# HELP sample help
# TYPE sample summary
sample_sum{service="test"} 1
sample_count{service="test"} 1
`,
		},
		{
			name: "summary with objectives",
			new: func(ttl time.Duration) *prometheus.MetricVec {
				vec := prometheus.V2.NewSummaryVec(prometheus.SummaryVecOpts{
					SummaryOpts: prometheus.SummaryOpts{Name: "sample", Help: "help", ConstLabels: prometheus.Labels{"service": "test"}, Objectives: map[float64]float64{0.5: 0.05}},
					TTL:         ttl,
				})
				vec.WithLabelValues().Observe(1)
				return vec.MetricVec
			},
			want: `
# HELP sample help
# TYPE sample summary
sample{service="test",quantile="0.5"} 1
sample_sum{service="test"} 1
sample_count{service="test"} 1
`,
		},
		{
			name: "histogram",
			new: func(ttl time.Duration) *prometheus.MetricVec {
				vec := prometheus.V2.NewHistogramVec(prometheus.HistogramVecOpts{
					HistogramOpts: prometheus.HistogramOpts{Name: "sample", Help: "help", ConstLabels: prometheus.Labels{"service": "test"}, Buckets: []float64{1}},
					TTL:           ttl,
				})
				vec.WithLabelValues().Observe(1)
				return vec.MetricVec
			},
			want: `
# HELP sample help
# TYPE sample histogram
sample_bucket{service="test",le="1"} 1
sample_bucket{service="test",le="+Inf"} 1
sample_sum{service="test"} 1
sample_count{service="test"} 1
`,
		},
	} {
		for _, ttl := range []time.Duration{0, time.Hour} {
			t.Run(test.name+"/"+ttl.String(), func(t *testing.T) {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("vector constructor or lookup panicked: %v", r)
					}
				}()
				vec := test.new(ttl)
				if _, err := vec.GetMetricWithLabelValues("unexpected"); err == nil {
					t.Fatal("lookup with an unexpected label value succeeded")
				}
				if _, err := vec.GetMetricWith(prometheus.Labels{"unexpected": "value"}); err == nil {
					t.Fatal("lookup with an unexpected label succeeded")
				}
				child, err := vec.GetMetricWithLabelValues()
				if err != nil {
					t.Fatal(err)
				}
				if got, err := vec.GetMetricWith(nil); err != nil || got != child {
					t.Fatalf("lookup after errors: got %v (%v), want original child %v", got, err, child)
				}
				if err := testutil.CollectAndCompare(vec, strings.NewReader(test.want)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
