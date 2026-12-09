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
	"github.com/prometheus/client_golang/prometheus"
	"testing"
)

func BenchmarkGatherMetricFamilies(b *testing.B) {
	for _, unit := range []string{"", "seconds"} {
		for _, n := range []int{1, 32, 128, 1024} {
			b.Run(fmt.Sprintf("unit=%t/families=%d", unit != "", n), func(b *testing.B) {
				reg := prometheus.NewRegistry()
				for i := range n {
					gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: fmt.Sprintf("family_%d", i), Help: "A benchmark gauge.", Unit: unit})
					gauge.Set(float64(i))
					reg.MustRegister(gauge)
				}
				if _, err := reg.Gather(); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := reg.Gather(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkGatherDefaultCollectors(b *testing.B) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGoCollector(), prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	if _, err := reg.Gather(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := reg.Gather(); err != nil {
			b.Fatal(err)
		}
	}
}
