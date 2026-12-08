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
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
)

func TestWrappedMetricLabels(t *testing.T) {
	for _, wrap := range []struct {
		name     string
		register func(*prometheus.Registry, prometheus.Collector)
	}{
		{"registerer", func(r *prometheus.Registry, c prometheus.Collector) {
			prometheus.WrapRegistererWith(prometheus.Labels{"a": "wrapped-a", "z": "wrapped-z"}, r).MustRegister(c)
		}},
		{"collector", func(r *prometheus.Registry, c prometheus.Collector) {
			r.MustRegister(prometheus.WrapCollectorWith(prometheus.Labels{"a": "wrapped-a", "z": "wrapped-z"}, c))
		}},
	} {
		for n := 1; n <= 6; n++ {
			for _, spare := range []int{0, 1, 3} {
				t.Run(fmt.Sprintf("%s/labels=%d/spare=%d", wrap.name, n, spare), func(t *testing.T) {
					names := make([]string, n)
					labels := make([]*dto.LabelPair, 0, n+spare)
					for i := range names {
						names[i] = fmt.Sprintf("b%d", i)
						labels = append(labels, &dto.LabelPair{Name: new(names[i]), Value: new(strconv.Itoa(i))})
					}
					// Include spare slots in the snapshot to catch append-only mutations too.
					backing := slices.Clone(labels[:cap(labels)])
					want := &dto.Metric{Label: append([]*dto.LabelPair{{Name: new("a"), Value: new("wrapped-a")}}, labels...), Gauge: &dto.Gauge{Value: new(1.0)}}
					want.Label = append(want.Label, &dto.LabelPair{Name: new("z"), Value: new("wrapped-z")})
					metric := interleavedLabelsMetric{
						desc: prometheus.NewDesc("wrapped_labels", "help", names, nil), labels: labels,
					}
					reg := prometheus.NewPedanticRegistry()
					wrap.register(reg, prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) { ch <- metric }))

					gather := func() error {
						mfs, err := reg.Gather()
						if err != nil {
							return fmt.Errorf("Gather failed: %w", err)
						}
						if len(mfs) != 1 || len(mfs[0].Metric) != 1 {
							return fmt.Errorf("Gather returned unexpected families: %v", mfs)
						}
						if got := mfs[0].Metric[0]; !proto.Equal(got, want) {
							return fmt.Errorf("Gather returned %v, want %v", got, want)
						}
						return nil
					}
					for range 3 {
						if err := gather(); err != nil {
							t.Fatal(err)
						}
					}
					if !slices.Equal(labels[:cap(labels)], backing) {
						t.Fatalf("wrapped metric's label backing array changed: got %v, want %v", labels[:cap(labels)], backing)
					}

					var wg sync.WaitGroup
					for range 4 {
						wg.Go(func() {
							for range 10 {
								if err := gather(); err != nil {
									t.Error(err)
									return
								}
							}
						})
					}
					wg.Wait()
					if !slices.Equal(labels[:cap(labels)], backing) {
						t.Fatalf("wrapped metric's label backing array changed after concurrent gathers")
					}
				})
			}
		}
	}
}

func BenchmarkWrappedMetricWrite(b *testing.B) {
	for _, wrapping := range []prometheus.Labels{{"a": "wrapped-a"}, {"a": "wrapped-a", "z": "wrapped-z"}} {
		for _, n := range []int{0, 1, 6} {
			b.Run(fmt.Sprintf("wrapping=%d/labels=%d", len(wrapping), n), func(b *testing.B) {
				names := make([]string, n)
				values := make([]string, n)
				for i := range names {
					names[i], values[i] = fmt.Sprintf("b%d", i), "value"
				}
				metric := prometheus.MustNewConstMetric(prometheus.NewDesc("wrapped_labels", "help", names, nil), prometheus.GaugeValue, 1, values...)
				collector := prometheus.WrapCollectorWith(wrapping, prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) { ch <- metric }))
				ch := make(chan prometheus.Metric, 1)
				collector.Collect(ch)
				wrapped := <-ch
				var out dto.Metric
				b.ReportAllocs()
				for b.Loop() {
					if err := wrapped.Write(&out); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
