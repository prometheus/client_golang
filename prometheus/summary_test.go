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
	"errors"
	"math"
	"math/rand"
	randv2 "math/rand/v2"
	"sort"
	"sync"
	"testing"
	"testing/quick"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func TestSummaryWithDefaultObjectives(t *testing.T) {
	now := time.Now()

	reg := NewRegistry()
	summaryWithDefaultObjectives := NewSummary(SummaryOpts{
		Name: "default_objectives",
		Help: "Test help.",
		now:  func() time.Time { return now },
	})
	if err := reg.Register(summaryWithDefaultObjectives); err != nil {
		t.Error(err)
	}

	m := &dto.Metric{}
	if err := summaryWithDefaultObjectives.Write(m); err != nil {
		t.Error(err)
	}
	if len(m.GetSummary().Quantile) != 0 {
		t.Error("expected no objectives in summary")
	}

	if !m.Summary.CreatedTimestamp.AsTime().Equal(now) {
		t.Errorf("expected created timestamp %s, got %s", now, m.Summary.CreatedTimestamp.AsTime())
	}
}

func TestSummaryWithoutObjectives(t *testing.T) {
	reg := NewRegistry()
	summaryWithEmptyObjectives := NewSummary(SummaryOpts{
		Name:       "empty_objectives",
		Help:       "Test help.",
		Objectives: map[float64]float64{},
	})
	if err := reg.Register(summaryWithEmptyObjectives); err != nil {
		t.Error(err)
	}
	summaryWithEmptyObjectives.Observe(3)
	summaryWithEmptyObjectives.Observe(0.14)

	m := &dto.Metric{}
	if err := summaryWithEmptyObjectives.Write(m); err != nil {
		t.Error(err)
	}
	if got, want := m.GetSummary().GetSampleSum(), 3.14; got != want {
		t.Errorf("got sample sum %f, want %f", got, want)
	}
	if got, want := m.GetSummary().GetSampleCount(), uint64(2); got != want {
		t.Errorf("got sample sum %d, want %d", got, want)
	}
	if len(m.GetSummary().Quantile) != 0 {
		t.Error("expected no objectives in summary")
	}
}

func TestSummaryWithQuantileLabel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func()
	}{
		{
			name: "Summary with quantile in ConstLabels",
			create: func() {
				_ = NewSummary(SummaryOpts{
					Name:        "test_summary",
					Help:        "less",
					ConstLabels: Labels{"quantile": "test"},
				})
			},
		},
		{
			name: "SummaryVec with quantile as a variable label",
			create: func() {
				_ = NewSummaryVec(SummaryOpts{
					Name: "test_summary",
					Help: "less",
				}, []string{"quantile"})
			},
		},
		{
			name: "SummaryVec with quantile in ConstLabels",
			create: func() {
				_ = NewSummaryVec(SummaryOpts{
					Name:        "test_summary",
					Help:        "less",
					ConstLabels: Labels{"quantile": "test"},
				}, []string{"code"})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				err, _ := recover().(error)
				if !errors.Is(err, errQuantileLabelNotAllowed) {
					t.Errorf("got panic %v, want %v", err, errQuantileLabelNotAllowed)
				}
			}()
			tc.create()
		})
	}
}

func TestSummaryObjectivesRange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		quantile  float64
		wantPanic bool
	}{
		{name: "zero", quantile: 0},
		{name: "one", quantile: 1},
		{name: "above one", quantile: 1.5, wantPanic: true},
		{name: "negative", quantile: -0.1, wantPanic: true},
		{name: "NaN", quantile: math.NaN(), wantPanic: true},
	} {
		opts := SummaryOpts{
			Name:       "test_summary",
			Help:       "less",
			Objectives: map[float64]float64{tc.quantile: 0.01},
		}
		for _, constructor := range []struct {
			name string
			fn   func()
		}{
			{name: "Summary", fn: func() { NewSummary(opts) }},
			{name: "SummaryVec", fn: func() { NewSummaryVec(opts, []string{"label"}) }},
		} {
			t.Run(tc.name+"/"+constructor.name, func(t *testing.T) {
				defer func() {
					r := recover()
					if tc.wantPanic && r == nil {
						t.Error("Expected a panic for an objective quantile out of range.")
					}
					if !tc.wantPanic && r != nil {
						t.Errorf("unexpected panic: %v", r)
					}
				}()
				constructor.fn()
			})
		}
	}
}

func TestSummaryQuantileZeroAndOne(t *testing.T) {
	// Regression test for https://github.com/prometheus/client_golang/issues/2326:
	// once the CKMS stream has flushed, the targeted invariant in
	// beorn7/perks cannot bound quantile 0 and compresses away every sample
	// except the largest, so quantile 0 used to report the maximum.
	r := randv2.New(randv2.NewPCG(1, 2))
	values := make([]float64, 10_000)
	lo, hi := math.Inf(1), math.Inf(-1)
	for i := range values {
		values[i] = math.Round(math.Exp(8 + r.NormFloat64()))
		lo, hi = min(lo, values[i]), max(hi, values[i])
	}
	repeated := make([]float64, 1000)
	for i := range repeated {
		repeated[i] = float64(i%201 - 100)
	}

	for _, tc := range []struct {
		name       string
		objectives map[float64]float64
		values     []float64
		lo, hi     float64
	}{
		{
			name:       "min and max objectives",
			objectives: map[float64]float64{0: 0.001, 1: 0.001},
			values:     values,
			lo:         lo,
			hi:         hi,
		},
		{
			name:       "min objective only",
			objectives: map[float64]float64{0: 0.001},
			values:     values,
			lo:         lo,
			hi:         hi,
		},
		{
			name:       "max objective only",
			objectives: map[float64]float64{1: 0.001},
			values:     values,
			lo:         lo,
			hi:         hi,
		},
		{
			name:       "min and max next to a median objective",
			objectives: map[float64]float64{0: 0.001, 0.5: 0.05, 1: 0.001},
			values:     values,
			lo:         lo,
			hi:         hi,
		},
		{
			name:       "negative and repeated values",
			objectives: map[float64]float64{0: 0.001, 1: 0.001},
			values:     repeated,
			lo:         -100,
			hi:         100,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSummary(SummaryOpts{
				Name:       "test_summary",
				Help:       "helpless",
				Objectives: tc.objectives,
			})
			for _, v := range tc.values {
				s.Observe(v)
			}
			out := &dto.Metric{}
			if err := s.Write(out); err != nil {
				t.Fatal(err)
			}
			for _, q := range out.GetSummary().GetQuantile() {
				switch q.GetQuantile() {
				case 0:
					if got := q.GetValue(); got != tc.lo {
						t.Errorf("quantile 0 = %v, want the minimum %v", got, tc.lo)
					}
				case 1:
					if got := q.GetValue(); got != tc.hi {
						t.Errorf("quantile 1 = %v, want the maximum %v", got, tc.hi)
					}
				}
			}
		})
	}
}

func TestSummaryQuantileZeroAndOneDecay(t *testing.T) {
	const maxAge = 100 * time.Millisecond
	now := time.Now()
	s := NewSummary(SummaryOpts{
		Name:       "test_summary",
		Help:       "helpless",
		MaxAge:     maxAge,
		AgeBuckets: 10,
		Objectives: map[float64]float64{0: 0.001, 0.5: 0.05, 1: 0.001},
		now:        func() time.Time { return now },
	})
	write := func() []*dto.Quantile {
		t.Helper()
		out := &dto.Metric{}
		if err := s.Write(out); err != nil {
			t.Fatal(err)
		}
		return out.GetSummary().GetQuantile()
	}

	s.Observe(-5)
	s.Observe(0)
	s.Observe(10)
	qs := write()
	if got := qs[0].GetValue(); got != -5 {
		t.Errorf("quantile 0 = %v, want -5", got)
	}
	if got := qs[2].GetValue(); got != 10 {
		t.Errorf("quantile 1 = %v, want 10", got)
	}

	// Let all observations expire. Stale extrema must not be reported.
	now = now.Add(2 * maxAge)
	for _, q := range write() {
		if !math.IsNaN(q.GetValue()) {
			t.Errorf("quantile %v = %v, want NaN after expiration", q.GetQuantile(), q.GetValue())
		}
	}

	// Extrema must be reset together with the expired age buckets.
	s.Observe(3)
	s.Observe(7)
	qs = write()
	if got := qs[0].GetValue(); got != 3 {
		t.Errorf("quantile 0 = %v, want 3", got)
	}
	if got := qs[2].GetValue(); got != 7 {
		t.Errorf("quantile 1 = %v, want 7", got)
	}
}

func TestSummaryMaxAgeShorterThanAgeBuckets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		objectives map[float64]float64
		maxAge     time.Duration
		ageBuckets uint32
		wantPanic  bool
	}{
		{
			// MaxAge/AgeBuckets is 0, so Observe would loop forever.
			name:       "default age buckets",
			objectives: map[float64]float64{0.5: 0.05},
			maxAge:     2,
			wantPanic:  true,
		},
		{
			name:       "explicit age buckets",
			objectives: map[float64]float64{0.5: 0.05},
			maxAge:     9 * time.Nanosecond,
			ageBuckets: 10,
			wantPanic:  true,
		},
		{
			name:       "one nanosecond per age bucket",
			objectives: map[float64]float64{0.5: 0.05},
			maxAge:     10 * time.Nanosecond,
			ageBuckets: 10,
		},
		{
			// MaxAge does not apply to a summary without objectives.
			name:   "no objectives",
			maxAge: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); (r != nil) != tc.wantPanic {
					t.Errorf("got panic %v, want panic %t", r, tc.wantPanic)
				}
			}()
			_ = NewSummary(SummaryOpts{
				Name:       "test_summary",
				Help:       "less",
				Objectives: tc.objectives,
				MaxAge:     tc.maxAge,
				AgeBuckets: tc.ageBuckets,
			})
		})
	}
}

func benchmarkSummaryObserve(w int, b *testing.B) {
	b.StopTimer()

	wg := new(sync.WaitGroup)
	wg.Add(w)

	g := new(sync.WaitGroup)
	g.Add(1)

	s := NewSummary(SummaryOpts{})

	for range w {
		go func() {
			g.Wait()

			for i := 0; i < b.N; i++ {
				s.Observe(float64(i))
			}

			wg.Done()
		}()
	}

	b.StartTimer()
	g.Done()
	wg.Wait()
}

func BenchmarkSummaryObserve1(b *testing.B) {
	benchmarkSummaryObserve(1, b)
}

func BenchmarkSummaryObserve2(b *testing.B) {
	benchmarkSummaryObserve(2, b)
}

func BenchmarkSummaryObserve4(b *testing.B) {
	benchmarkSummaryObserve(4, b)
}

func BenchmarkSummaryObserve8(b *testing.B) {
	benchmarkSummaryObserve(8, b)
}

func benchmarkSummaryWrite(w int, b *testing.B) {
	b.StopTimer()

	wg := new(sync.WaitGroup)
	wg.Add(w)

	g := new(sync.WaitGroup)
	g.Add(1)

	s := NewSummary(SummaryOpts{})

	for i := range 1000000 {
		s.Observe(float64(i))
	}

	for range w {
		outs := make([]dto.Metric, b.N)

		go func(o []dto.Metric) {
			g.Wait()

			for i := 0; i < b.N; i++ {
				s.Write(&o[i])
			}

			wg.Done()
		}(outs)
	}

	b.StartTimer()
	g.Done()
	wg.Wait()
}

func BenchmarkSummaryWrite1(b *testing.B) {
	benchmarkSummaryWrite(1, b)
}

func BenchmarkSummaryWrite2(b *testing.B) {
	benchmarkSummaryWrite(2, b)
}

func BenchmarkSummaryWrite4(b *testing.B) {
	benchmarkSummaryWrite(4, b)
}

func BenchmarkSummaryWrite8(b *testing.B) {
	benchmarkSummaryWrite(8, b)
}

func TestSummaryConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	rand.New(rand.NewSource(42))
	objMap := map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001}

	it := func(n uint32) bool {
		mutations := int(n%1e4 + 1e4)
		concLevel := int(n%5 + 1)
		total := mutations * concLevel

		var start, end sync.WaitGroup
		start.Add(1)
		end.Add(concLevel)

		sum := NewSummary(SummaryOpts{
			Name:       "test_summary",
			Help:       "helpless",
			Objectives: objMap,
		})

		allVars := make([]float64, total)
		var sampleSum float64
		for i := range concLevel {
			vals := make([]float64, mutations)
			for j := range mutations {
				v := rand.NormFloat64()
				vals[j] = v
				allVars[i*mutations+j] = v
				sampleSum += v
			}

			go func(vals []float64) {
				start.Wait()
				for _, v := range vals {
					sum.Observe(v)
				}
				end.Done()
			}(vals)
		}
		sort.Float64s(allVars)
		start.Done()
		end.Wait()

		m := &dto.Metric{}
		sum.Write(m)
		if got, want := int(*m.Summary.SampleCount), total; got != want {
			t.Errorf("got sample count %d, want %d", got, want)
		}
		if got, want := *m.Summary.SampleSum, sampleSum; math.Abs((got-want)/want) > 0.001 {
			t.Errorf("got sample sum %f, want %f", got, want)
		}

		objSlice := make([]float64, 0, len(objMap))
		for qu := range objMap {
			objSlice = append(objSlice, qu)
		}
		sort.Float64s(objSlice)

		for i, wantQ := range objSlice {
			ε := objMap[wantQ]
			gotQ := *m.Summary.Quantile[i].Quantile
			gotV := *m.Summary.Quantile[i].Value
			minBound, maxBound := getBounds(allVars, wantQ, ε)
			if gotQ != wantQ {
				t.Errorf("got quantile %f, want %f", gotQ, wantQ)
			}
			if gotV < minBound || gotV > maxBound {
				t.Errorf("got %f for quantile %f, want [%f,%f]", gotV, gotQ, minBound, maxBound)
			}
		}
		return true
	}

	if err := quick.Check(it, nil); err != nil {
		t.Error(err)
	}
}

func TestSummaryVecConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	rand.New(rand.NewSource(42))
	objMap := map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001}

	objSlice := make([]float64, 0, len(objMap))
	for qu := range objMap {
		objSlice = append(objSlice, qu)
	}
	sort.Float64s(objSlice)

	it := func(n uint32) bool {
		mutations := int(n%1e4 + 1e4)
		concLevel := int(n%7 + 1)
		vecLength := int(n%3 + 1)

		var start, end sync.WaitGroup
		start.Add(1)
		end.Add(concLevel)

		sum := NewSummaryVec(
			SummaryOpts{
				Name:       "test_summary",
				Help:       "helpless",
				Objectives: objMap,
			},
			[]string{"label"},
		)

		allVars := make([][]float64, vecLength)
		sampleSums := make([]float64, vecLength)
		for range concLevel {
			vals := make([]float64, mutations)
			picks := make([]int, mutations)
			for j := range mutations {
				v := rand.NormFloat64()
				vals[j] = v
				pick := rand.Intn(vecLength)
				picks[j] = pick
				allVars[pick] = append(allVars[pick], v)
				sampleSums[pick] += v
			}

			go func(vals []float64) {
				start.Wait()
				for i, v := range vals {
					sum.WithLabelValues(string('A' + rune(picks[i]))).Observe(v)
				}
				end.Done()
			}(vals)
		}
		for _, vars := range allVars {
			sort.Float64s(vars)
		}
		start.Done()
		end.Wait()

		for i := range vecLength {
			m := &dto.Metric{}
			s := sum.WithLabelValues(string('A' + rune(i)))
			s.(Summary).Write(m)
			if got, want := int(*m.Summary.SampleCount), len(allVars[i]); got != want {
				t.Errorf("got sample count %d for label %c, want %d", got, 'A'+i, want)
			}
			if got, want := *m.Summary.SampleSum, sampleSums[i]; math.Abs((got-want)/want) > 0.001 {
				t.Errorf("got sample sum %f for label %c, want %f", got, 'A'+i, want)
			}
			for j, wantQ := range objSlice {
				ε := objMap[wantQ]
				gotQ := *m.Summary.Quantile[j].Quantile
				gotV := *m.Summary.Quantile[j].Value
				minBound, maxBound := getBounds(allVars[i], wantQ, ε)
				if gotQ != wantQ {
					t.Errorf("got quantile %f for label %c, want %f", gotQ, 'A'+i, wantQ)
				}
				if gotV < minBound || gotV > maxBound {
					t.Errorf("got %f for quantile %f for label %c, want [%f,%f]", gotV, gotQ, 'A'+i, minBound, maxBound)
				}
			}
		}
		return true
	}

	if err := quick.Check(it, nil); err != nil {
		t.Error(err)
	}
}

func TestSummaryDecay(t *testing.T) {
	now := time.Now()

	sum := NewSummary(SummaryOpts{
		Name:       "test_summary",
		Help:       "helpless",
		MaxAge:     100 * time.Millisecond,
		Objectives: map[float64]float64{0.1: 0.001},
		AgeBuckets: 10,
		now: func() time.Time {
			return now
		},
	})

	m := &dto.Metric{}
	for i := 1; i <= 1000; i++ {
		now = now.Add(time.Millisecond)
		sum.Observe(float64(i))
		if i%10 == 0 {
			sum.Write(m)
			got := *m.Summary.Quantile[0].Value
			want := math.Max(float64(i)/10, float64(i-90))
			if math.Abs(got-want) > 20 {
				t.Errorf("%d. got %f, want %f", i, got, want)
			}
			m.Reset()
		}
	}

	// Simulate waiting for MaxAge without observations
	now = now.Add(100 * time.Millisecond)
	sum.Write(m)
	if got := *m.Summary.Quantile[0].Value; !math.IsNaN(got) {
		t.Errorf("got %f, want NaN after expiration", got)
	}
}

func getBounds(vars []float64, q, ε float64) (minBound, maxBound float64) {
	// TODO(beorn7): This currently tolerates an error of up to 2*ε. The
	// error must be at most ε, but for some reason, it's sometimes slightly
	// higher. That's a bug.
	n := float64(len(vars))
	lower := int((q - 2*ε) * n)
	upper := int(math.Ceil((q + 2*ε) * n))
	minBound = vars[0]
	if lower > 1 {
		minBound = vars[lower-1]
	}
	maxBound = vars[len(vars)-1]
	if upper < len(vars) {
		maxBound = vars[upper-1]
	}
	return minBound, maxBound
}

func TestSummaryVecCreatedTimestampWithDeletes(t *testing.T) {
	for _, tcase := range []struct {
		desc       string
		objectives map[float64]float64
	}{
		{desc: "summary with objectives", objectives: map[float64]float64{1.0: 1.0}},
		{desc: "no objectives summary", objectives: nil},
	} {
		now := time.Now()
		t.Run(tcase.desc, func(t *testing.T) {
			summaryVec := NewSummaryVec(SummaryOpts{
				Name:       "test",
				Help:       "test help",
				Objectives: tcase.objectives,
				now:        func() time.Time { return now },
			}, []string{"label"})

			// First use of "With" should populate CT.
			summaryVec.WithLabelValues("1")
			expected := map[string]time.Time{"1": now}

			now = now.Add(1 * time.Hour)
			expectCTsForMetricVecValues(t, summaryVec.MetricVec, dto.MetricType_SUMMARY, expected)

			// Two more labels at different times.
			summaryVec.WithLabelValues("2")
			expected["2"] = now

			now = now.Add(1 * time.Hour)

			summaryVec.WithLabelValues("3")
			expected["3"] = now

			now = now.Add(1 * time.Hour)
			expectCTsForMetricVecValues(t, summaryVec.MetricVec, dto.MetricType_SUMMARY, expected)

			// Recreate metric instance should reset created timestamp to now.
			summaryVec.DeleteLabelValues("1")
			summaryVec.WithLabelValues("1")
			expected["1"] = now

			now = now.Add(1 * time.Hour)
			expectCTsForMetricVecValues(t, summaryVec.MetricVec, dto.MetricType_SUMMARY, expected)
		})
	}
}

func TestNewConstSummaryWithCreatedTimestamp(t *testing.T) {
	metricDesc := NewDesc(
		"sample_value",
		"sample value",
		nil,
		nil,
	)
	quantiles := map[float64]float64{50: 200.12, 99: 500.342}
	createdTs := time.Unix(1719670764, 123)

	s, err := NewConstSummaryWithCreatedTimestamp(metricDesc, 100, 200, quantiles, createdTs)
	if err != nil {
		t.Fatal(err)
	}

	var metric dto.Metric
	if err := s.Write(&metric); err != nil {
		t.Fatal(err)
	}

	if metric.Summary.CreatedTimestamp.AsTime().UnixMicro() != createdTs.UnixMicro() {
		t.Errorf("Expected created timestamp %v, got %v", createdTs, &metric.Summary.CreatedTimestamp)
	}
}

// TestSummaryWritePanicCausesCooldownDeadlock is a regression test for
// https://github.com/prometheus/client_golang/issues/2147.
func TestSummaryWritePanicCausesCooldownDeadlock(t *testing.T) {
	s := NewSummary(SummaryOpts{
		Name: "test_request_duration_seconds",
		Help: "Request duration in seconds.",
	}).(*noObjectivesSummary)
	s.Observe(0.5)

	// Trigger a panic inside Write after flipping countAndHotIdx (e.g. out == nil,
	// which panics at `out.Summary = sum`). Because coldCounts is merged into
	// hotCounts right after cooldown, counts[0] is still merged into counts[1]
	// before `defer s.writeMtx.Unlock()` runs.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic from Write(nil)")
			}
		}()
		_ = s.Write(nil)
	}()

	writeDone := make(chan error, 1)
	var out dto.Metric
	go func() {
		writeDone <- s.Write(&out)
	}()

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("unexpected Write error: %v", err)
		}
		if got := out.GetSummary().GetSampleCount(); got != 1 {
			t.Fatalf("expected sample count 1, got %d", got)
		}
	case <-time.After(time.Second):
		t.Fatal("Write timed out spinning in cooldown")
	}
}
