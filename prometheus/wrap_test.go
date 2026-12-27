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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
)

// uncheckedCollector wraps a Collector but its Describe method yields no Desc.
type uncheckedCollector struct {
	c Collector
}

func (u uncheckedCollector) Describe(_ chan<- *Desc) {}
func (u uncheckedCollector) Collect(c chan<- Metric) {
	u.c.Collect(c)
}

// orderedCollector collects its collectors one after another, in order.
type orderedCollector []Collector

func (o orderedCollector) Describe(ch chan<- *Desc) {
	for _, c := range o {
		c.Describe(ch)
	}
}

func (o orderedCollector) Collect(ch chan<- Metric) {
	for _, c := range o {
		c.Collect(ch)
	}
}

func toMetricFamilies(cs ...Collector) []*dto.MetricFamily {
	reg := NewRegistry()
	reg.MustRegister(cs...)
	out, err := reg.Gather()
	if err != nil {
		panic(err)
	}
	return out
}

func TestWrapRegisterer(t *testing.T) {
	now := time.Now()
	nowFn := func() time.Time { return now }
	simpleCnt := NewCounter(CounterOpts{
		Name: "simpleCnt",
		Help: "helpSimpleCnt",
		now:  nowFn,
	})
	simpleCnt.Inc()

	simpleGge := NewGauge(GaugeOpts{
		Name: "simpleGge",
		Help: "helpSimpleGge",
	})
	simpleGge.Set(3.14)

	preCnt := NewCounter(CounterOpts{
		Name: "pre_simpleCnt",
		Help: "helpSimpleCnt",
		now:  nowFn,
	})
	preCnt.Inc()

	barLabeledCnt := NewCounter(CounterOpts{
		Name:        "simpleCnt",
		Help:        "helpSimpleCnt",
		ConstLabels: Labels{"foo": "bar"},
		now:         nowFn,
	})
	barLabeledCnt.Inc()

	bazLabeledCnt := NewCounter(CounterOpts{
		Name:        "simpleCnt",
		Help:        "helpSimpleCnt",
		ConstLabels: Labels{"foo": "baz"},
		now:         nowFn,
	})
	bazLabeledCnt.Inc()

	labeledPreCnt := NewCounter(CounterOpts{
		Name:        "pre_simpleCnt",
		Help:        "helpSimpleCnt",
		ConstLabels: Labels{"foo": "bar"},
		now:         nowFn,
	})
	labeledPreCnt.Inc()

	twiceLabeledPreCnt := NewCounter(CounterOpts{
		Name:        "pre_simpleCnt",
		Help:        "helpSimpleCnt",
		ConstLabels: Labels{"foo": "bar", "dings": "bums"},
		now:         nowFn,
	})
	twiceLabeledPreCnt.Inc()

	// Vectors with three children, so that an outer wrapper, which receives
	// the inner wrapper's lazily wrapped first child, still reuses a Desc.
	newGgeVec := func(prefix string, constLabels Labels) *GaugeVec {
		gv := NewGaugeVec(GaugeOpts{
			Name:        prefix + "simpleGgeVec",
			Help:        "helpSimpleGgeVec",
			ConstLabels: constLabels,
		}, []string{"code"})
		gv.WithLabelValues("200").Set(1)
		gv.WithLabelValues("404").Set(2)
		gv.WithLabelValues("500").Set(3)
		return gv
	}
	ggeVec := newGgeVec("", nil)
	barLabeledGgeVec := newGgeVec("", Labels{"foo": "bar"})
	barLabeledPreGgeVec := newGgeVec("pre_", Labels{"foo": "bar"})

	newCntVec := func(prefix string, constLabels Labels) *CounterVec {
		cv := NewCounterVec(CounterOpts{
			Name:        prefix + "simpleCntVec",
			Help:        "helpSimpleCntVec",
			ConstLabels: constLabels,
			now:         nowFn,
		}, []string{"code"})
		cv.WithLabelValues("200").Inc()
		cv.WithLabelValues("404").Inc()
		cv.WithLabelValues("500").Inc()
		return cv
	}
	cntVec := newCntVec("", nil)
	barLabeledCntVec := newCntVec("", Labels{"foo": "bar"})
	barLabeledPreCntVec := newCntVec("pre_", Labels{"foo": "bar"})

	barLabeledUncheckedCollector := uncheckedCollector{barLabeledCnt}

	scenarios := map[string]struct {
		prefix      string // First wrap with this prefix.
		labels      Labels // Then wrap the result with these labels.
		labels2     Labels // If any, wrap the prefix-wrapped one again.
		preRegister []Collector
		toRegister  []struct { // If there are any labels2, register every other with that one.
			collector         Collector
			registrationFails bool
		}
		gatherFails bool
		output      []Collector
	}{
		"wrap nothing": {
			prefix: "pre_",
			labels: Labels{"foo": "bar"},
		},
		"wrap with nothing": {
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}},
			output: []Collector{simpleGge, simpleCnt},
		},
		"wrap counter with prefix": {
			prefix:      "pre_",
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}},
			output: []Collector{simpleGge, preCnt},
		},
		"wrap counter with label pair": {
			labels:      Labels{"foo": "bar"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}},
			output: []Collector{simpleGge, barLabeledCnt},
		},
		"wrap counter with label pair and prefix": {
			prefix:      "pre_",
			labels:      Labels{"foo": "bar"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}},
			output: []Collector{simpleGge, labeledPreCnt},
		},
		"wrap counter with invalid prefix": {
			prefix:      "1\x801",
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, true}},
			output: []Collector{simpleGge},
		},
		"wrap counter with invalid label": {
			preRegister: []Collector{simpleGge},
			labels:      Labels{"\x80": "bar"},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, true}},
			output: []Collector{simpleGge},
		},
		"counter registered twice but wrapped with different label values": {
			labels:  Labels{"foo": "bar"},
			labels2: Labels{"foo": "baz"},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}, {simpleCnt, false}},
			output: []Collector{barLabeledCnt, bazLabeledCnt},
		},
		"counter registered twice but wrapped with different inconsistent label values": {
			labels:  Labels{"foo": "bar"},
			labels2: Labels{"bar": "baz"},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}, {simpleCnt, true}},
			output: []Collector{barLabeledCnt},
		},
		"wrap counter with prefix and two labels": {
			prefix:      "pre_",
			labels:      Labels{"foo": "bar", "dings": "bums"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{simpleCnt, false}},
			output: []Collector{simpleGge, twiceLabeledPreCnt},
		},
		"wrap labeled counter with prefix and another label": {
			prefix:      "pre_",
			labels:      Labels{"dings": "bums"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledCnt, false}},
			output: []Collector{simpleGge, twiceLabeledPreCnt},
		},
		"wrap labeled counter with prefix and inconsistent label": {
			prefix:      "pre_",
			labels:      Labels{"foo": "bums"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledCnt, true}},
			output: []Collector{simpleGge},
		},
		"wrap labeled counter with prefix and the same label again": {
			prefix:      "pre_",
			labels:      Labels{"foo": "bar"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledCnt, true}},
			output: []Collector{simpleGge},
		},
		"wrap labeled unchecked collector with prefix and another label": {
			prefix:      "pre_",
			labels:      Labels{"dings": "bums"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledUncheckedCollector, false}},
			output: []Collector{simpleGge, twiceLabeledPreCnt},
		},
		"wrap labeled unchecked collector with prefix and inconsistent label": {
			prefix:      "pre_",
			labels:      Labels{"foo": "bums"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledUncheckedCollector, false}},
			gatherFails: true,
			output:      []Collector{simpleGge},
		},
		"wrap labeled unchecked collector with prefix and the same label again": {
			prefix:      "pre_",
			labels:      Labels{"foo": "bar"},
			preRegister: []Collector{simpleGge},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledUncheckedCollector, false}},
			gatherFails: true,
			output:      []Collector{simpleGge},
		},
		"wrap labeled unchecked collector with prefix and another label resulting in collision with pre-registered counter": {
			prefix:      "pre_",
			labels:      Labels{"dings": "bums"},
			preRegister: []Collector{twiceLabeledPreCnt},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{barLabeledUncheckedCollector, false}},
			gatherFails: true,
			output:      []Collector{twiceLabeledPreCnt},
		},
		"wrap two vectors one after another with label pair": {
			labels: Labels{"foo": "bar"},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{orderedCollector{ggeVec, cntVec}, false}},
			output: []Collector{barLabeledGgeVec, barLabeledCntVec},
		},
		"wrap two vectors one after another with prefix and label pair": {
			prefix: "pre_",
			labels: Labels{"foo": "bar"},
			toRegister: []struct {
				collector         Collector
				registrationFails bool
			}{{orderedCollector{ggeVec, cntVec}, false}},
			output: []Collector{barLabeledPreGgeVec, barLabeledPreCntVec},
		},
	}

	for n, s := range scenarios {
		t.Run(n, func(t *testing.T) {
			reg := NewPedanticRegistry()
			for _, c := range s.preRegister {
				if err := reg.Register(c); err != nil {
					t.Fatal("error registering with unwrapped registry:", err)
				}
			}
			preReg := WrapRegistererWithPrefix(s.prefix, reg)
			lReg := WrapRegistererWith(s.labels, preReg)
			l2Reg := WrapRegistererWith(s.labels2, preReg)
			for i, tr := range s.toRegister {
				var err error
				if i%2 != 0 && len(s.labels2) != 0 {
					err = l2Reg.Register(tr.collector)
				} else {
					err = lReg.Register(tr.collector)
				}
				if tr.registrationFails && err == nil {
					t.Fatalf("registration with wrapping registry unexpectedly succeeded for collector #%d", i)
				}
				if !tr.registrationFails && err != nil {
					t.Fatalf("registration with wrapping registry failed for collector #%d: %s", i, err)
				}
			}
			wantMF := toMetricFamilies(s.output...)
			gotMF, err := reg.Gather()
			if s.gatherFails && err == nil {
				t.Fatal("gathering unexpectedly succeeded")
			}
			if !s.gatherFails && err != nil {
				t.Fatal("gathering failed:", err)
			}
			assertEqualMFs(t, wantMF, gotMF)
		})
	}
}

func assertEqualMFs(t *testing.T, wantMF, gotMF []*dto.MetricFamily) {
	t.Helper()

	if len(wantMF) != len(gotMF) {
		t.Fatalf("Expected %d metricFamilies, got %d", len(wantMF), len(gotMF))
	}
	for i := range gotMF {
		if !proto.Equal(gotMF[i], wantMF[i]) {
			var want, got []string

			for i, mf := range wantMF {
				want = append(want, fmt.Sprintf("%3d: %s", i, mf))
			}
			for i, mf := range gotMF {
				got = append(got, fmt.Sprintf("%3d: %s", i, mf))
			}

			t.Fatalf(
				"unexpected output of gathering:\n\nWANT:\n%s\n\nGOT:\n%s\n",
				strings.Join(want, "\n"),
				strings.Join(got, "\n"),
			)
		}
	}
}

func TestNil(t *testing.T) {
	// A wrapped nil registerer should be treated as a no-op, and not panic.
	c := NewCounter(CounterOpts{Name: "test"})
	err := WrapRegistererWith(Labels{"foo": "bar"}, nil).Register(c)
	if err != nil {
		t.Fatal("registering failed:", err)
	}
}

func TestWrapCollector(t *testing.T) {
	t.Run("can be registered and un-registered", func(t *testing.T) {
		inner := NewPedanticRegistry()
		g := NewGauge(GaugeOpts{Name: "testing"})
		g.Set(42)
		err := inner.Register(g)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		wrappedWithLabels := WrapCollectorWith(Labels{"lbl": "1"}, inner)
		wrappedWithPrefix := WrapCollectorWithPrefix("prefix", inner)
		reg := NewPedanticRegistry()
		err = reg.Register(wrappedWithLabels)
		if err != nil {
			t.Fatal("registering failed:", err)
		}
		err = reg.Register(wrappedWithPrefix)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		gathered, err := reg.Gather()
		if err != nil {
			t.Fatal("gathering failed:", err)
		}

		lg := NewGauge(GaugeOpts{Name: "testing", ConstLabels: Labels{"lbl": "1"}})
		lg.Set(42)
		pg := NewGauge(GaugeOpts{Name: "prefixtesting"})
		pg.Set(42)
		expected := toMetricFamilies(lg, pg)
		assertEqualMFs(t, expected, gathered)

		if !reg.Unregister(wrappedWithLabels) {
			t.Fatal("unregistering failed")
		}
		if !reg.Unregister(wrappedWithPrefix) {
			t.Fatal("unregistering failed")
		}

		gathered, err = reg.Gather()
		if err != nil {
			t.Fatal("gathering failed:", err)
		}
		if len(gathered) != 0 {
			t.Fatalf("expected 0 metric families, got %d", len(gathered))
		}
	})

	t.Run("can wrap same collector twice", func(t *testing.T) {
		inner := NewPedanticRegistry()
		g := NewGauge(GaugeOpts{Name: "testing"})
		g.Set(42)
		err := inner.Register(g)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		wrapped := WrapCollectorWith(Labels{"lbl": "1"}, inner)
		reg := NewPedanticRegistry()
		err = reg.Register(wrapped)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		wrapped2 := WrapCollectorWith(Labels{"lbl": "2"}, inner)
		err = reg.Register(wrapped2)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		gathered, err := reg.Gather()
		if err != nil {
			t.Fatal("gathering failed:", err)
		}

		lg := NewGauge(GaugeOpts{Name: "testing", ConstLabels: Labels{"lbl": "1"}})
		lg.Set(42)
		lg2 := NewGauge(GaugeOpts{Name: "testing", ConstLabels: Labels{"lbl": "2"}})
		lg2.Set(42)
		expected := toMetricFamilies(lg, lg2)
		assertEqualMFs(t, expected, gathered)
	})

	t.Run("can be registered again after un-registering", func(t *testing.T) {
		inner := NewPedanticRegistry()
		g := NewGauge(GaugeOpts{Name: "testing"})
		g.Set(42)
		err := inner.Register(g)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		wrapped := WrapCollectorWith(Labels{"lbl": "1"}, inner)
		reg := NewPedanticRegistry()
		err = reg.Register(wrapped)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		if !reg.Unregister(wrapped) {
			t.Fatal("unregistering failed")
		}
		err = reg.Register(wrapped)
		if err != nil {
			t.Fatal("registering failed:", err)
		}

		gathered, err := reg.Gather()
		if err != nil {
			t.Fatal("gathering failed:", err)
		}

		lg := NewGauge(GaugeOpts{Name: "testing", ConstLabels: Labels{"lbl": "1"}})
		lg.Set(42)
		expected := toMetricFamilies(lg)
		assertEqualMFs(t, expected, gathered)
	})
}

// invalidCollector signals its inability to describe and collect itself with
// an invalid Desc and an invalid Metric.
type invalidCollector struct {
	err error
}

func (c invalidCollector) Describe(ch chan<- *Desc) {
	ch <- NewInvalidDesc(c.err)
}

func (c invalidCollector) Collect(ch chan<- Metric) {
	ch <- NewInvalidMetric(NewInvalidDesc(c.err), c.err)
}

func TestWrapInvalidDesc(t *testing.T) {
	errInvalid := errors.New("collector is invalid")

	for _, tc := range []struct {
		name   string
		prefix string
		labels Labels
	}{
		{name: "labels", labels: Labels{"foo": "bar"}},
		{name: "prefix", prefix: "prefix_"},
		{name: "prefix and labels", prefix: "prefix_", labels: Labels{"foo": "bar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrap := func(r Registerer) Registerer {
				return WrapRegistererWithPrefix(tc.prefix, WrapRegistererWith(tc.labels, r))
			}

			t.Run("register", func(t *testing.T) {
				err := wrap(NewPedanticRegistry()).Register(invalidCollector{err: errInvalid})
				if !errors.Is(err, errInvalid) {
					t.Fatalf("expected error %q, got %v", errInvalid, err)
				}
			})

			t.Run("gather", func(t *testing.T) {
				reg := NewPedanticRegistry()
				if err := wrap(reg).Register(uncheckedCollector{c: invalidCollector{err: errInvalid}}); err != nil {
					t.Fatal("registering failed:", err)
				}
				_, err := reg.Gather()
				if !errors.Is(err, errInvalid) {
					t.Fatalf("expected error %q, got %v", errInvalid, err)
				}
			})
		})
	}
}

// panickingDescMetric is a Metric whose Desc panics.
type panickingDescMetric struct {
	Metric
}

func (panickingDescMetric) Desc() *Desc {
	panic("Desc panicked")
}

// panickingDescCollector collects three metrics whose Desc panics.
type panickingDescCollector struct{}

func (panickingDescCollector) Describe(chan<- *Desc) {}

func (panickingDescCollector) Collect(ch chan<- Metric) {
	for range 3 {
		ch <- panickingDescMetric{}
	}
}

// gatherRecoveringPanic gathers g and reports a panic of Gather as an error.
func gatherRecoveringPanic(g Gatherer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("gather panicked: %v", r)
		}
	}()
	_, err = g.Gather()
	return err
}

func TestWrapPanickingDesc(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(Registerer) Registerer
	}{
		{
			name: "unwrapped",
			wrap: func(r Registerer) Registerer { return r },
		},
		{
			name: "with label pair",
			wrap: func(r Registerer) Registerer { return WrapRegistererWith(Labels{"foo": "bar"}, r) },
		},
		{
			name: "nested with prefix and label pair",
			wrap: func(r Registerer) Registerer {
				return WrapRegistererWithPrefix("pre_", WrapRegistererWith(Labels{"foo": "bar"}, r))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// synctest.Test fails if a goroutine started in the bubble stays blocked.
			synctest.Test(t, func(t *testing.T) {
				reg := NewRegistry()
				tc.wrap(reg).MustRegister(panickingDescCollector{})
				// Wrapping must not change how a panicking Desc surfaces:
				// the panic reaches the caller of Gather, as without a wrapper.
				err := gatherRecoveringPanic(reg)
				if want := "gather panicked: Desc panicked"; err == nil || err.Error() != want {
					t.Fatalf("got error %v, want %q", err, want)
				}
			})
		})
	}
}

type customLabelsMetric struct {
	desc   *Desc
	labels []*dto.LabelPair
	err    error
}

func (m customLabelsMetric) Desc() *Desc { return m.desc }

func (m customLabelsMetric) Write(out *dto.Metric) error {
	if m.err != nil {
		return m.err
	}
	out.Label = m.labels
	out.Gauge = &dto.Gauge{Value: new(1.0)}
	return nil
}

func refWrapDesc(desc *Desc, prefix string, labels Labels) *Desc {
	if desc.err != nil {
		return desc
	}
	constLabels := make(Labels, len(desc.constLabelPairs)+len(labels))
	for _, lp := range desc.constLabelPairs {
		constLabels[*lp.Name] = *lp.Value
	}
	for ln, lv := range labels {
		if _, alreadyUsed := constLabels[ln]; alreadyUsed {
			return &Desc{
				fqName:          desc.fqName,
				help:            desc.help,
				unit:            desc.unit,
				variableLabels:  desc.variableLabels,
				constLabelPairs: desc.constLabelPairs,
				err:             fmt.Errorf("attempted wrapping with already existing label name %q", ln),
			}
		}
		constLabels[ln] = lv
	}
	return V2.NewDesc(prefix+desc.fqName, desc.help, desc.variableLabels, constLabels, WithUnit(desc.unit))
}

func describeOne(c Collector) *Desc {
	ch := make(chan *Desc, 1)
	c.Describe(ch)
	close(ch)
	return <-ch
}

func assertDescsEqual(t *testing.T, got, want *Desc) {
	t.Helper()
	if (got.err == nil) != (want.err == nil) {
		t.Fatalf("err mismatch: got %v, want %v", got.err, want.err)
	}
	if got.err != nil {
		if got.err.Error() != want.err.Error() {
			t.Fatalf("err text mismatch: got %q, want %q", got.err.Error(), want.err.Error())
		}
		return
	}
	if got.fqName != want.fqName || got.help != want.help || got.unit != want.unit {
		t.Fatalf("metadata mismatch: got (%q,%q,%q), want (%q,%q,%q)",
			got.fqName, got.help, got.unit, want.fqName, want.help, want.unit)
	}
	if got.id != want.id {
		t.Fatalf("id mismatch for %q: got %d, want %d", got.fqName, got.id, want.id)
	}
	if got.dimHash != want.dimHash {
		t.Fatalf("dimHash mismatch for %q: got %d, want %d", got.fqName, got.dimHash, want.dimHash)
	}
	if len(got.constLabelPairs) != len(want.constLabelPairs) {
		t.Fatalf("constLabelPairs len mismatch: got %d, want %d", len(got.constLabelPairs), len(want.constLabelPairs))
	}
	for i := range got.constLabelPairs {
		if !proto.Equal(got.constLabelPairs[i], want.constLabelPairs[i]) {
			t.Fatalf("constLabelPairs[%d] mismatch: got %v, want %v", i, got.constLabelPairs[i], want.constLabelPairs[i])
		}
	}
}

type singleDescCollector struct {
	desc *Desc
}

func (c singleDescCollector) Describe(ch chan<- *Desc) { ch <- c.desc }
func (c singleDescCollector) Collect(chan<- Metric)    {}

func TestWrapDescDifferentialParity(t *testing.T) {
	baseDescs := []struct {
		name string
		desc *Desc
	}{
		{"plain", NewDesc("req_total", "requests", nil, nil)},
		{"unit_and_sorted_vars", V2.NewDesc("lat", "latency", UnconstrainedLabels([]string{"a", "m", "z"}), Labels{"env": "prod"}, WithUnit("seconds"))},
		{"unsorted_vars", V2.NewDesc("unsorted", "help", UnconstrainedLabels([]string{"z", "a", "m"}), Labels{"c": "3", "b": "2"}, WithUnit("bytes"))},
		{"constrained_vars", V2.NewDesc("cons", "help", ConstrainedLabels{{Name: "z", Constraint: strings.ToLower}, {Name: "a"}}, Labels{"k": "v"})},
		{"utf8_dollar_and_bang", V2.NewDesc("utf8_metric", "h", UnconstrainedLabels([]string{"b", "d"}), Labels{"!first": "1", "$c": "2", "$a": "0", "λ": "3"})},
		{"bang_only_const_with_vars", V2.NewDesc("bang_only", "h", UnconstrainedLabels([]string{"b", "d"}), Labels{"!first": "1"})},
		{"invalid_desc", NewInvalidDesc(errors.New("broken"))},
		{"bare_metric", NewDesc("bare_metric", "", nil, nil)},
	}
	wrappers := []struct {
		name   string
		prefix string
		labels Labels
	}{
		{"noop", "", nil},
		{"prefix_only", "app_", nil},
		{"invalid_prefix", "bad\x80_", nil},
		{"one_label", "", Labels{"tenant": "t1"}},
		{"multi_labels", "", Labels{"z_end": "z", "a_start": "a", "m_mid": "m"}},
		{"utf8_labels", "sub_", Labels{"!bang": "1", "$b": "2", "λ2": "3"}},
		{"bang_only_label", "", Labels{"!wrap": "1"}},
		{"const_conflict", "app_", Labels{"env": "staging"}},
		{"var_conflict", "app_", Labels{"m": "override"}},
		{"invalid_label_name", "app_", Labels{"\x80": "v"}},
		{"reserved_label_name", "", Labels{"__reserved": "v"}},
		{"invalid_label_value", "", Labels{"tenant": "bad\xffval"}},
	}

	for _, bd := range baseDescs {
		for _, w := range wrappers {
			t.Run(bd.name+"/"+w.name, func(t *testing.T) {
				col := WrapCollectorWith(w.labels, WrapCollectorWithPrefix(w.prefix, singleDescCollector{desc: bd.desc}))
				got := describeOne(col)
				want := refWrapDesc(bd.desc, w.prefix, w.labels)
				assertDescsEqual(t, got, want)
			})
		}
	}
}

func TestWrapNestedOrderingAndFlatteningParity(t *testing.T) {
	t.Run("double prefix ordering registerer vs collector", func(t *testing.T) {
		// Registerer: outer WrapRegistererWithPrefix applies innermost, so inner prefix comes first.
		reg := NewPedanticRegistry()
		r1 := WrapRegistererWithPrefix("outer_", reg)
		r2 := WrapRegistererWithPrefix("inner_", r1)
		g1 := NewGauge(GaugeOpts{Name: "m"})
		g1.Set(1)
		r2.MustRegister(g1)

		// Collector: outer WrapCollectorWithPrefix applies outermost, so outer prefix comes first.
		g2 := NewGauge(GaugeOpts{Name: "m2"})
		g2.Set(2)
		c1 := WrapCollectorWithPrefix("inner_", g2)
		c2 := WrapCollectorWithPrefix("outer_", c1)
		reg.MustRegister(c2)

		mfs, err := reg.Gather()
		if err != nil {
			t.Fatalf("Gather failed: %v", err)
		}
		if len(mfs) != 2 || mfs[0].GetName() != "outer_inner_m" || mfs[1].GetName() != "outer_inner_m2" {
			t.Fatalf("unexpected metric names: %v", mfs)
		}

		// Registerer Unregister and AlreadyRegisteredError unwrap to the original collector.
		if err := r2.Register(g1); err == nil {
			t.Fatal("expected AlreadyRegisteredError")
		} else {
			var are AlreadyRegisteredError
			if !errors.As(err, &are) || are.ExistingCollector != g1 {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if !r2.Unregister(g1) {
			t.Fatal("Unregister through flattened registerer failed")
		}
	})

	t.Run("nested labels merge and conflict detection", func(t *testing.T) {
		g := NewGauge(GaugeOpts{Name: "m"})
		g.Set(5)

		// Non-overlapping labels flatten cleanly in both ascending and descending label orders.
		reg := NewPedanticRegistry()
		r := WrapRegistererWith(Labels{"b": "2"}, WrapRegistererWith(Labels{"a": "1"}, reg))
		r.MustRegister(WrapCollectorWith(Labels{"c": "3"}, WrapCollectorWith(Labels{"d": "4"}, g)))
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatalf("Gather failed: %v", err)
		}
		got := mfs[0].GetMetric()[0].GetLabel()
		wantNames := []string{"a", "b", "c", "d"}
		if len(got) != len(wantNames) {
			t.Fatalf("got %d labels, want %d", len(got), len(wantNames))
		}
		for i, wn := range wantNames {
			if got[i].GetName() != wn {
				t.Fatalf("label[%d] = %q, want %q", i, got[i].GetName(), wn)
			}
		}

		// MustRegister panics on duplicate registration through a wrapping registerer.
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			r.MustRegister(WrapCollectorWith(Labels{"c": "3"}, WrapCollectorWith(Labels{"d": "4"}, g)))
		}()
		if !panicked {
			t.Fatal("expected MustRegister to panic on duplicate registration")
		}

		// Overlapping labels must still fail with duplicate label error.
		conflictCol := WrapCollectorWith(Labels{"a": "2"}, WrapCollectorWith(Labels{"a": "1"}, g))
		if err := NewPedanticRegistry().Register(conflictCol); err == nil || !strings.Contains(err.Error(), "already existing label name") {
			t.Fatalf("expected conflict error on collector, got %v", err)
		}
		conflictReg := WrapRegistererWith(Labels{"a": "2"}, WrapRegistererWith(Labels{"a": "1"}, NewPedanticRegistry()))
		if err := conflictReg.Register(g); err == nil || !strings.Contains(err.Error(), "already existing label name") {
			t.Fatalf("expected conflict error on registerer, got %v", err)
		}

		// Wrapping a nil registerer remains a no-op even when nested.
		nilReg := WrapRegistererWithPrefix("p_", WrapRegistererWith(Labels{"a": "1"}, nil))
		nilReg.MustRegister(g)
		if nilReg.Unregister(g) {
			t.Fatal("expected Unregister on nil registerer to return false")
		}
	})

	t.Run("prefix on labels collector stays exact and nested inner wrappingMetric path works", func(t *testing.T) {
		cv := NewCounterVec(CounterOpts{Name: "hits", Help: "h"}, []string{"k"})
		cv.WithLabelValues("1").Inc()
		cv.WithLabelValues("2").Inc()
		cv.WithLabelValues("3").Inc()

		// WrapCollectorWithPrefix around WrapCollectorWith exercises nested wrappingMetric
		// (inner.desc reuse) and recursive unwrap.
		c := WrapCollectorWithPrefix("pre_", WrapCollectorWith(Labels{"env": "prod"}, cv))
		reg := NewPedanticRegistry()
		reg.MustRegister(c)
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatalf("Gather failed: %v", err)
		}
		if len(mfs) != 1 || mfs[0].GetName() != "pre_hits" || len(mfs[0].GetMetric()) != 3 {
			t.Fatalf("unexpected MetricFamilies: %v", mfs)
		}
		if err := reg.Register(c); err == nil {
			t.Fatal("expected AlreadyRegisteredError")
		}
	})

	t.Run("unsorted custom metric labels, nil metric, write error, and slab growth", func(t *testing.T) {
		desc := NewDesc("unsorted_m", "h", []string{"b", "c"}, nil)
		// Case 1: unsorted detected while merging (j < len(extra)).
		m1 := customLabelsMetric{
			desc: desc,
			labels: []*dto.LabelPair{
				{Name: new("c"), Value: new("3")},
				{Name: new("b"), Value: new("2")},
			},
		}
		// Case 2: unsorted detected in existing tail after extra exhausted (j == len(extra)).
		m2 := customLabelsMetric{
			desc: desc,
			labels: []*dto.LabelPair{
				{Name: new("d"), Value: new("4")},
				{Name: new("c"), Value: new("3")},
			},
		}
		// Case 3: write error propagation.
		errBoom := errors.New("write boom")
		mErr := customLabelsMetric{desc: desc, err: errBoom}

		col := WrapCollectorWith(Labels{"a": "1", "e": "5"}, CollectorFunc(func(ch chan<- Metric) {
			ch <- nil
			ch <- m1
			ch <- m2
			ch <- mErr
			// Emit 300 metrics to exercise exponential slab growth up to maxWrappingMetricSlab.
			for range 300 {
				ch <- MustNewConstMetric(NewDesc("slab_m", "h", nil, nil), GaugeValue, 1)
			}
		}))

		ch := make(chan Metric, 310)
		col.Collect(ch)
		close(ch)

		var got []Metric
		for m := range ch {
			got = append(got, m)
		}
		if len(got) != 304 || got[0] != nil {
			t.Fatalf("got %d metrics (first=%v), want 304 with leading nil", len(got), got[0])
		}

		var out1 dto.Metric
		if err := got[1].Write(&out1); err != nil {
			t.Fatalf("m1 Write failed: %v", err)
		}
		want1 := []string{"a", "b", "c", "e"}
		for i, wn := range want1 {
			if out1.Label[i].GetName() != wn {
				t.Fatalf("m1 label[%d] = %q, want %q", i, out1.Label[i].GetName(), wn)
			}
		}

		// Wrap with only "a" so extra is exhausted before the unsorted tail ["d", "c"].
		colTail := WrapCollectorWith(Labels{"a": "1"}, CollectorFunc(func(ch chan<- Metric) { ch <- m2 }))
		chTail := make(chan Metric, 1)
		colTail.Collect(chTail)
		var out2 dto.Metric
		if err := (<-chTail).Write(&out2); err != nil {
			t.Fatalf("m2 Write failed: %v", err)
		}
		want2 := []string{"a", "c", "d"}
		for i, wn := range want2 {
			if out2.Label[i].GetName() != wn {
				t.Fatalf("m2 label[%d] = %q, want %q", i, out2.Label[i].GetName(), wn)
			}
		}

		if err := got[3].Write(&dto.Metric{}); !errors.Is(err, errBoom) {
			t.Fatalf("expected %v, got %v", errBoom, err)
		}

		// Capacity-capped empty-label fast path must not corrupt backing array on caller append.
		var outSlab dto.Metric
		if err := got[4].Write(&outSlab); err != nil {
			t.Fatalf("slab Write failed: %v", err)
		}
		if cap(outSlab.Label) != len(outSlab.Label) {
			t.Fatalf("expected capacity-capped slice, got len=%d cap=%d", len(outSlab.Label), cap(outSlab.Label))
		}
		_ = append(outSlab.Label, &dto.LabelPair{Name: new("mut"), Value: new("x")})
		var outSlab2 dto.Metric
		if err := got[5].Write(&outSlab2); err != nil {
			t.Fatalf("slab2 Write failed: %v", err)
		}
		if len(outSlab2.Label) != 2 || outSlab2.Label[0].GetName() != "a" || outSlab2.Label[1].GetName() != "e" {
			t.Fatalf("backing labelPairs corrupted: %v", outSlab2.Label)
		}
	})
}

func TestWrapAllocations(t *testing.T) {
	t.Run("Write zero existing labels zero allocs", func(t *testing.T) {
		m := MustNewConstMetric(NewDesc("m", "h", nil, nil), GaugeValue, 1)
		col := WrapCollectorWith(Labels{"a": "1", "z": "2"}, CollectorFunc(func(ch chan<- Metric) { ch <- m }))
		ch := make(chan Metric, 1)
		col.Collect(ch)
		wrapped := <-ch
		var out dto.Metric
		allocs := testing.AllocsPerRun(100, func() {
			if err := wrapped.Write(&out); err != nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("expected 0 allocs/op, got %v", allocs)
		}
	})

	t.Run("Write with existing labels single alloc", func(t *testing.T) {
		m := MustNewConstMetric(
			NewDesc("m", "h", []string{"b1", "b2", "b3", "b4", "b5", "b6"}, nil),
			GaugeValue, 1, "1", "2", "3", "4", "5", "6",
		)
		col := WrapCollectorWith(Labels{"a": "1", "z": "2"}, CollectorFunc(func(ch chan<- Metric) { ch <- m }))
		ch := make(chan Metric, 1)
		col.Collect(ch)
		wrapped := <-ch
		var out dto.Metric
		allocs := testing.AllocsPerRun(100, func() {
			if err := wrapped.Write(&out); err != nil {
				t.Fatal(err)
			}
		})
		if allocs > 1 {
			t.Fatalf("expected <= 1 alloc/op, got %v", allocs)
		}
	})

	t.Run("Desc wrapping with labels bounded allocs", func(t *testing.T) {
		desc := V2.NewDesc("req", "help", UnconstrainedLabels([]string{"z", "a"}), Labels{"mode": "idle"}, WithUnit("seconds"))
		m := MustNewConstMetric(desc, GaugeValue, 1, "v1", "v2")
		col := WrapCollectorWith(Labels{"tenant": "a", "zone": "us"}, CollectorFunc(func(ch chan<- Metric) { ch <- m }))
		ch := make(chan Metric, 1)
		col.Collect(ch)
		wrapped := <-ch
		allocs := testing.AllocsPerRun(100, func() {
			if d := wrapped.Desc(); d.err != nil {
				t.Fatal(d.err)
			}
		})
		// Expect only &Desc{} and merged constLabelPairs slice (baseline allocates 20+).
		if allocs > 2 {
			t.Fatalf("expected <= 2 allocs/op, got %v", allocs)
		}
	})

	t.Run("Desc wrapping prefix-only bounded allocs", func(t *testing.T) {
		desc := NewDesc("req", "help", []string{"instance"}, Labels{"mode": "idle"})
		m := MustNewConstMetric(desc, GaugeValue, 1, "i1")
		col := WrapCollectorWithPrefix("app_", CollectorFunc(func(ch chan<- Metric) { ch <- m }))
		ch := make(chan Metric, 1)
		col.Collect(ch)
		wrapped := <-ch
		allocs := testing.AllocsPerRun(100, func() {
			if d := wrapped.Desc(); d.err != nil {
				t.Fatal(d.err)
			}
		})
		// Expect only &Desc{} and prefix+fqName string (baseline allocates 11+).
		if allocs > 2 {
			t.Fatalf("expected <= 2 allocs/op, got %v", allocs)
		}
	})

	t.Run("Nested registerer gather bounded allocs", func(t *testing.T) {
		cv := NewCounterVec(CounterOpts{Name: "cnt", Help: "h"}, []string{"i"})
		for i := range 200 {
			cv.WithLabelValues(strconv.Itoa(i)).Inc()
		}
		reg := NewRegistry()
		WrapRegistererWithPrefix("app_", WrapRegistererWith(Labels{"tenant": "a"}, reg)).MustRegister(cv)
		if _, err := reg.Gather(); err != nil {
			t.Fatal(err)
		}
		allocs := testing.AllocsPerRun(20, func() {
			if _, err := reg.Gather(); err != nil {
				t.Fatal(err)
			}
		})
		// Baseline allocates ~1,850 objects for 200 wrapped vec metrics; optimized path allocates ~650.
		if allocs > 800 {
			t.Fatalf("expected <= 800 allocs/op, got %v", allocs)
		}
	})
}
