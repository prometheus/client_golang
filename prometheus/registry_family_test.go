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
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unsafe"
	"weak"

	"github.com/prometheus/client_golang/prometheus"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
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

func TestGatherReturnsDistinctMetricFamilies(t *testing.T) {
	for _, mode := range []string{"checked", "unchecked", "pedantic", "wrapped"} {
		t.Run(mode, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			if mode == "pedantic" {
				reg = prometheus.NewPedanticRegistry()
			}
			types := []dto.MetricType{dto.MetricType_GAUGE, dto.MetricType_COUNTER, dto.MetricType_UNTYPED, dto.MetricType_SUMMARY, dto.MetricType_HISTOGRAM}
			var metrics []prometheus.Metric
			var want []*dto.MetricFamily
			// Cross metric, type, and gauge-value block boundaries.
			for i := range 5 * 65 {
				name, help := fmt.Sprintf("family_%03d", i), fmt.Sprintf("Help for family %d.", i)
				if i%4 != 0 {
					name += strings.Repeat("n", 30+i%4-len(name))
				}
				// Mix absent and present units, including units first appearing mid-chunk.
				unit := []string{"", "s", "seconds", "12345678", "123456789"}[i%5]
				desc := prometheus.V2.NewDesc(name, help, prometheus.UnconstrainedLabels{"id"}, nil, prometheus.WithUnit(unit))
				typ := types[i%len(types)]
				mf := &dto.MetricFamily{Name: new(name), Help: new(help), Type: typ.Enum()}
				if unit != "" {
					mf.Unit = new(unit)
				}
				for _, label := range []string{"a", "b"} {
					var m prometheus.Metric
					switch typ {
					case dto.MetricType_GAUGE:
						g := prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help, Unit: unit, ConstLabels: prometheus.Labels{"id": label}})
						g.Set(float64(i))
						m = g
					case dto.MetricType_COUNTER:
						m = prometheus.MustNewConstMetric(desc, prometheus.CounterValue, float64(i), label)
					case dto.MetricType_UNTYPED:
						m = prometheus.MustNewConstMetric(desc, prometheus.UntypedValue, float64(i), label)
					case dto.MetricType_SUMMARY:
						m = prometheus.MustNewConstSummary(desc, 1, float64(i), nil, label)
					case dto.MetricType_HISTOGRAM:
						m = prometheus.MustNewConstHistogram(desc, 1, float64(i), nil, label)
					}
					metrics = append(metrics, m)
					out := &dto.Metric{}
					if err := m.Write(out); err != nil {
						t.Fatal(err)
					}
					mf.Metric = append(mf.Metric, out)
				}
				want = append(want, mf)
			}
			bad := interleavedLabelsMetric{
				desc:   prometheus.V2.NewDesc("invalid_family", "A rejected family.", prometheus.UnconstrainedLabels{"id"}, nil, prometheus.WithUnit("seconds")),
				labels: []*dto.LabelPair{{Name: new("id"), Value: new("a")}, {Name: new("id"), Value: new("b")}},
			}
			includeBad := true
			var collector prometheus.Collector = prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
				if includeBad {
					ch <- bad
				}
				for _, m := range metrics {
					ch <- m
				}
			})
			if mode == "unchecked" {
				collector = uncheckedCollector{collector}
			}
			if mode == "wrapped" {
				collector = prometheus.WrapCollectorWithPrefix("wrapped_", collector)
				for _, mf := range want {
					*mf.Name = "wrapped_" + mf.GetName()
				}
			}
			reg.MustRegister(collector)
			check := func(got []*dto.MetricFamily) {
				t.Helper()
				if len(got) != len(want) {
					t.Fatalf("got %d families, want %d", len(got), len(want))
				}
				for i, mf := range got {
					if !proto.Equal(mf, want[i]) {
						t.Fatalf("family %d: got %s, want %s", i, mf, want[i])
					}
				}
			}
			for range 2 {
				includeBad = true
				got, err := reg.Gather()
				if err == nil || !strings.Contains(err.Error(), "two or more labels with the same name") {
					t.Fatalf("got %v, want a duplicate-label error", err)
				}
				check(got)
				includeBad = false
				// A returned family may be retained while another Gather runs.
				done := make(chan struct{})
				read := make(chan []*dto.MetricFamily)
				go func(old []*dto.MetricFamily) { <-done; read <- old }(got)
				next, err := reg.Gather()
				close(done)
				old := <-read
				if err != nil {
					t.Fatal(err)
				}
				check(old)
				check(next)
				for i, mf := range got {
					*mf.Name, *mf.Help, *mf.Type = "changed", "changed", dto.MetricType_UNTYPED
					if mf.Unit != nil {
						*mf.Unit = "changed"
					}
					if mf.Metric[0].Gauge != nil {
						*mf.Metric[0].Gauge.Value = -1
					}
					mf.Metric[0] = nil
					for j := i + 1; j < len(got); j++ {
						if !proto.Equal(got[j], want[j]) {
							t.Fatalf("mutating family %d changed family %d", i, j)
						}
					}
				}
				check(next)
				// The failed scrape must not leak families into smaller or empty scrapes.
				all := metrics
				metrics = metrics[:1]
				small, err := reg.Gather()
				if err != nil {
					t.Fatal(err)
				}
				expected := proto.Clone(want[0]).(*dto.MetricFamily)
				expected.Metric = expected.Metric[:1]
				if len(small) != 1 || !proto.Equal(small[0], expected) {
					t.Fatalf("unexpected smaller scrape: %v", small)
				}
				metrics = nil
				includeBad = true
				rejected, err := reg.Gather()
				if err == nil || len(rejected) != 0 || cap(rejected) != 0 {
					t.Fatalf("got %v, capacity %d, %v for rejected-only scrape", rejected, cap(rejected), err)
				}
				includeBad = false
				empty, err := reg.Gather()
				if err != nil || len(empty) != 0 {
					t.Fatalf("got %v, %v for empty scrape", empty, err)
				}
				metrics = all
			}
		})
	}
}

// TestGatherReleasesUnretainedFamilyStorage checks that a retained field or small
// family does not keep another family's variable-sized metric slice alive.
func TestGatherReleasesUnretainedFamilyStorage(t *testing.T) {
	for _, tc := range []struct {
		field string
		limit int
	}{{"type", 16}, {"value", 128}} {
		t.Run("scalar backing/"+tc.field, func(t *testing.T) {
			gather := func() (any, []weak.Pointer[dto.MetricType], []weak.Pointer[float64]) {
				reg := prometheus.NewRegistry()
				for i := range 4096 {
					reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: fmt.Sprintf("scalar_%04d", i), Help: "A gauge."}))
				}
				// Warm the metric-count hint so gauge values use full batches.
				if _, err := reg.Gather(); err != nil {
					t.Fatal(err)
				}
				families, err := reg.Gather()
				if err != nil {
					t.Fatal(err)
				}
				var types []weak.Pointer[dto.MetricType]
				var values []weak.Pointer[float64]
				if tc.field == "type" {
					for _, mf := range families {
						types = append(types, weak.Make(mf.Type))
					}
					return families[0].Type, types, nil
				}
				for _, mf := range families {
					values = append(values, weak.Make(mf.Metric[0].Gauge.Value))
				}
				return families[0].Metric[0].Gauge.Value, nil, values
			}
			kept, types, values := gather()
			runtime.GC()
			live := 0
			for _, p := range types {
				if p.Value() != nil {
					live++
				}
			}
			for _, p := range values {
				if p.Value() != nil {
					live++
				}
			}
			if live > tc.limit {
				t.Errorf("retaining one %s kept %d scalar slots alive, want at most %d", tc.field, live, tc.limit)
			}
			runtime.KeepAlive(kept)
		})
	}
	for _, field := range []string{"family", "name", "help", "unit", "type", "first metric slice"} {
		t.Run(field, func(t *testing.T) {
			gather := func() (any, weak.Pointer[dto.MetricFamily], weak.Pointer[*dto.Metric], weak.Pointer[byte]) {
				reg := prometheus.NewRegistry()
				small := prometheus.NewDesc("a_small", "A small family.", nil, nil)
				help := strings.Repeat("h", 1<<20)
				large := prometheus.V2.NewDesc("z_large", help, prometheus.UnconstrainedLabels{"id"}, nil, prometheus.WithUnit("bytes"))
				reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
					ch <- prometheus.MustNewConstMetric(small, prometheus.GaugeValue, 1)
					for i := range 1024 {
						ch <- interleavedLabelsMetric{desc: large, labels: []*dto.LabelPair{{Name: new("id"), Value: new(strconv.Itoa(i))}}}
					}
				}))
				if _, err := reg.Gather(); err != nil {
					t.Fatal(err)
				}
				mfs, err := reg.Gather()
				if err != nil {
					t.Fatal(err)
				}
				if len(mfs) != 2 || len(mfs[1].Metric) != 1024 {
					t.Fatalf("unexpected families: %v", mfs)
				}
				var kept any
				switch field {
				case "family":
					kept = mfs[0]
				case "name":
					kept = mfs[1].Name
				case "help":
					kept = mfs[1].Help
				case "unit":
					kept = mfs[1].Unit
				case "type":
					kept = mfs[1].Type
				case "first metric slice":
					kept = mfs[0].Metric
				}
				var helpBacking weak.Pointer[byte]
				if field != "help" {
					helpBacking = weak.Make(unsafe.StringData(help))
				}
				return kept, weak.Make(mfs[1]), weak.Make(&mfs[1].Metric[0]), helpBacking
			}
			kept, family, backing, helpBacking := gather()
			runtime.GC()
			if family.Value() != nil || backing.Value() != nil || helpBacking.Value() != nil {
				t.Error("retaining a field or small family kept a large family's storage alive")
			}
			runtime.KeepAlive(kept)
		})
	}
	t.Run("neighboring unit backing", func(t *testing.T) {
		gather := func() (*string, weak.Pointer[byte]) {
			reg := prometheus.NewRegistry()
			backing := strings.Repeat("x", 1<<20) + "12345678"
			reg.MustRegister(
				prometheus.NewGauge(prometheus.GaugeOpts{Name: "a_first", Help: "A gauge.", Unit: "seconds"}),
				prometheus.NewGauge(prometheus.GaugeOpts{Name: "z_second", Help: "A gauge.", Unit: backing[len(backing)-8:]}),
			)
			mfs, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			if len(mfs) != 2 || mfs[0].GetUnit() != "seconds" || mfs[1].GetUnit() != "12345678" {
				t.Fatalf("unexpected families: %v", mfs)
			}
			return mfs[0].Unit, weak.Make(unsafe.StringData(backing))
		}
		kept, backing := gather()
		runtime.GC()
		if backing.Value() != nil {
			t.Error("retaining one unit kept a neighboring unit's input backing alive")
		}
		runtime.KeepAlive(kept)
	})

	t.Run("first metric slice help", func(t *testing.T) {
		gather := func() ([]*dto.Metric, weak.Pointer[byte]) {
			reg := prometheus.NewRegistry()
			help := strings.Repeat("h", 1<<20)
			first := prometheus.NewDesc("a_first", help, nil, nil)
			other := prometheus.NewDesc("z_other", "Another family.", nil, nil)
			reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
				ch <- interleavedLabelsMetric{desc: first}
				ch <- interleavedLabelsMetric{desc: other}
			}))
			if _, err := reg.Gather(); err != nil {
				t.Fatal(err)
			}
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			return families[0].Metric, weak.Make(unsafe.StringData(help))
		}
		kept, backing := gather()
		runtime.GC()
		if backing.Value() != nil {
			t.Error("retaining a metric slice kept its family's help backing alive")
		}
		runtime.KeepAlive(kept)
	})
	t.Run("neighboring name backing", func(t *testing.T) {
		gather := func() (*string, weak.Pointer[byte]) {
			reg := prometheus.NewRegistry()
			backing := strings.Repeat("x", 1<<20) + "z_second"
			first := prometheus.NewDesc("a_first", "A gauge.", nil, nil)
			other := prometheus.NewDesc(backing[len(backing)-8:], "A gauge.", nil, nil)
			reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
				ch <- interleavedLabelsMetric{desc: first}
				ch <- interleavedLabelsMetric{desc: other}
			}))
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			return families[0].Name, weak.Make(unsafe.StringData(backing))
		}
		kept, backing := gather()
		runtime.GC()
		if backing.Value() != nil {
			t.Error("retaining one name kept a neighboring name's input backing alive")
		}
		runtime.KeepAlive(kept)
	})
	for _, downstream := range []bool{false, true} {
		for _, field := range []string{"name", "unit", "gauge", "value", "value-own"} {
			t.Run(fmt.Sprintf("post-return/downstream=%t/%s", downstream, field), func(t *testing.T) {
				gather := func() (any, weak.Pointer[byte]) {
					reg := prometheus.NewRegistry()
					for i := range 4 {
						reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: fmt.Sprintf("retained_%02d", i), Help: "A gauge.", Unit: "seconds"}))
					}
					if _, err := reg.Gather(); err != nil {
						t.Fatal(err)
					}
					families, err := reg.Gather()
					if err != nil {
						t.Fatal(err)
					}
					var backing weak.Pointer[byte]
					switch field {
					case "name", "unit":
						data := strings.Repeat("x", 1<<20)
						backing = weak.Make(unsafe.StringData(data))
						if field == "name" {
							*families[1].Name = data[:1]
						} else {
							*families[1].Unit = data[:1]
						}
					default:
						data := protowire.AppendTag(nil, 100, protowire.BytesType)
						data = protowire.AppendBytes(data, make([]byte, 1<<20))
						backing = weak.Make(&data[0])
						index := 1
						if field == "value-own" {
							index = 0
						}
						families[index].Metric[0].Gauge.ProtoReflect().SetUnknown(data)
					}
					if downstream {
						first := families[0]
						families, err = (prometheus.Gatherers{prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
							return []*dto.MetricFamily{first}, nil
						})}).Gather()
						if err != nil {
							t.Fatal(err)
						}
					}
					switch field {
					case "name":
						return families[0].Name, backing
					case "unit":
						return families[0].Unit, backing
					case "gauge":
						return families[0].Metric[0].Gauge, backing
					default:
						return families[0].Metric[0].Gauge.Value, backing
					}
				}
				kept, backing := gather()
				runtime.GC()
				if backing.Value() != nil {
					t.Error("retaining a field kept discarded post-return backing alive")
				}
				runtime.KeepAlive(kept)
			})
		}
	}
}

func TestGaugeWriteReturnsIndependentValues(t *testing.T) {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "write_metric", Help: "A gauge.", ConstLabels: prometheus.Labels{"label": "value"}})
	out := &dto.Metric{Counter: &dto.Counter{Value: new(float64(4))}, Summary: &dto.Summary{}, Histogram: &dto.Histogram{}, Untyped: &dto.Untyped{}, TimestampMs: new(int64(99))}
	g.Set(1)
	if err := g.Write(out); err != nil {
		t.Fatal(err)
	}
	old := out.Gauge
	g.Set(2)
	if err := g.Write(out); err != nil {
		t.Fatal(err)
	}
	if old.GetValue() != 1 || out.Gauge.GetValue() != 2 || out.Counter.GetValue() != 4 || out.Summary == nil || out.Histogram == nil || out.Untyped == nil || out.GetTimestampMs() != 99 || len(out.Label) != 1 || out.Label[0].GetValue() != "value" {
		t.Fatalf("reused output changed: %v", out)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("writing a nil metric did not panic")
			}
		}()
		_ = g.Write(nil)
	}()
	g.Set(3)
	if err := g.Write(out); err != nil || out.Gauge.GetValue() != 3 || old.GetValue() != 1 {
		t.Fatalf("write after nil output: %v, %v", out, err)
	}
}
