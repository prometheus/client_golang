// Copyright 2026 The Prometheus Authors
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
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"go.uber.org/goleak"

	"github.com/prometheus/client_golang/prometheus"
)

type ctxKey struct{}

// unchecked turns f into an unchecked Collector. Registering it does not call f.
func unchecked(f func(ch chan<- prometheus.Metric)) prometheus.Collector {
	return uncheckedCollector{c: prometheus.CollectorFunc(f)}
}

// plainGatherer is a Gatherer that does not know about contexts.
type plainGatherer struct {
	calls atomic.Int32
	mfs   []*dto.MetricFamily
}

func (g *plainGatherer) Gather() ([]*dto.MetricFamily, error) {
	g.calls.Add(1)
	return g.mfs, nil
}

// ctxGatherer is a GathererWithContext that records which method was called
// and the value it found in the context.
type ctxGatherer struct {
	gatherCalls    atomic.Int32
	gatherCtxCalls atomic.Int32
	lastCtxValue   atomic.Value
	mfsFromPlain   []*dto.MetricFamily
	mfsFromWithCtx func(ctx context.Context) []*dto.MetricFamily
	errFromWithCtx error
	waitForCtxDone bool
}

func (g *ctxGatherer) Gather() ([]*dto.MetricFamily, error) {
	g.gatherCalls.Add(1)
	return g.mfsFromPlain, nil
}

func (g *ctxGatherer) GatherWithContext(ctx context.Context) ([]*dto.MetricFamily, error) {
	g.gatherCtxCalls.Add(1)
	if v, ok := ctx.Value(ctxKey{}).(string); ok {
		g.lastCtxValue.Store(v)
	}
	if g.waitForCtxDone {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if g.mfsFromWithCtx != nil {
		return g.mfsFromWithCtx(ctx), g.errFromWithCtx
	}
	return nil, g.errFromWithCtx
}

func gaugeFamily(name string, v float64) *dto.MetricFamily {
	typ := dto.MetricType_GAUGE
	return &dto.MetricFamily{
		Name:   &name,
		Help:   new("Help."),
		Type:   &typ,
		Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: &v}}},
	}
}

func familyNames(mfs []*dto.MetricFamily) []string {
	names := make([]string, 0, len(mfs))
	for _, mf := range mfs {
		names = append(names, mf.GetName())
	}
	return names
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// blockingCollector is a Collector whose Collect blocks until release is
// closed. started is closed when Collect is entered for the first time.
type blockingCollector struct {
	desc    *prometheus.Desc
	started chan struct{}
	release chan struct{}
	once    atomic.Bool
}

func newBlockingCollector(name string) *blockingCollector {
	return &blockingCollector{
		desc:    prometheus.NewDesc(name, "Help.", nil, nil),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *blockingCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *blockingCollector) Collect(ch chan<- prometheus.Metric) {
	if c.once.CompareAndSwap(false, true) {
		close(c.started)
	}
	<-c.release
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1)
}

func TestRegistryGatherWithContext(t *testing.T) {
	canceled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	expired := func() (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	}

	for _, tc := range []struct {
		name string
		// ctx builds the context handed to GatherWithContext.
		ctx func() (context.Context, context.CancelFunc)
		// wantErr is nil if gathering is expected to succeed.
		wantErr error
		// collectCalls is the number of times the plain collector is
		// expected to have been called.
		collectCalls int32
	}{
		{
			name: "background",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
			collectCalls: 1,
		},
		{
			name:    "canceled before gathering",
			ctx:     canceled,
			wantErr: context.Canceled,
		},
		{
			name:    "deadline exceeded before gathering",
			ctx:     expired,
			wantErr: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t)

			var calls atomic.Int32
			desc := prometheus.NewDesc("plain", "Help.", nil, nil)
			reg := prometheus.NewRegistry()
			reg.MustRegister(unchecked(func(ch chan<- prometheus.Metric) {
				calls.Add(1)
				ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1)
			}))

			ctx, cancel := tc.ctx()
			defer cancel()

			mfs, err := reg.GatherWithContext(ctx)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if mfs != nil {
					t.Errorf("got %d metric families, want none along with a context error", len(mfs))
				}
			} else if got := familyNames(mfs); !equalStrings(got, []string{"plain"}) {
				t.Errorf("got metric families %v, want [plain]", got)
			}
			if got := calls.Load(); got != tc.collectCalls {
				t.Errorf("got %d Collect calls, want %d", got, tc.collectCalls)
			}
		})
	}
}

func TestRegistryGatherWithContextSameAsGather(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "a", Help: "Help."}, func() float64 { return 1 }))
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "b_total", Help: "Help."}, func() float64 { return 2 }))
	// An unchecked collector that causes a consistency error.
	reg.MustRegister(unchecked(func(ch chan<- prometheus.Metric) {
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("c", "Help.", nil, nil), prometheus.GaugeValue, 3)
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("c", "Other help.", nil, nil), prometheus.GaugeValue, 4)
	}))

	want, wantErr := reg.Gather()
	got, gotErr := reg.GatherWithContext(context.Background())
	if wantErr == nil {
		t.Fatal("expected a consistency error from Gather")
	}
	if gotErr == nil || gotErr.Error() != wantErr.Error() {
		t.Errorf("got error %v, want %v", gotErr, wantErr)
	}
	if !equalStrings(familyNames(got), familyNames(want)) {
		t.Errorf("got metric families %v, want %v", familyNames(got), familyNames(want))
	}
}

func TestRegistryGatherWithContextCanceledWhileCollecting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		stop    func(cancel context.CancelFunc)
		wantErr error
		// wrap registers the collectors through a wrapping Registerer.
		wrap bool
	}{
		{
			name: "cancel",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
			stop:    func(cancel context.CancelFunc) { cancel() },
			wantErr: context.Canceled,
		},
		{
			name: "deadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
			stop:    func(context.CancelFunc) {},
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "cancel with wrapped registerer",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
			stop:    func(cancel context.CancelFunc) { cancel() },
			wantErr: context.Canceled,
			wrap:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t)

			reg := prometheus.NewRegistry()
			var r prometheus.Registerer = reg
			if tc.wrap {
				r = prometheus.WrapRegistererWithPrefix("wrapped_", prometheus.WrapRegistererWith(prometheus.Labels{"l": "v"}, reg))
			}

			slow := newBlockingCollector("slow")
			r.MustRegister(slow)
			// Enough other collectors that some are still queued when
			// the context is done.
			var later atomic.Int32
			for i := range 20 {
				desc := prometheus.NewDesc("other_"+string(rune('a'+i)), "Help.", nil, nil)
				r.MustRegister(unchecked(func(ch chan<- prometheus.Metric) {
					later.Add(1)
					<-slow.release
					ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1)
				}))
			}

			ctx, cancel := tc.ctx()
			defer cancel()

			type result struct {
				mfs []*dto.MetricFamily
				err error
			}
			resCh := make(chan result, 1)
			go func() {
				mfs, err := reg.GatherWithContext(ctx)
				resCh <- result{mfs, err}
			}()

			<-slow.started
			tc.stop(cancel)

			select {
			case res := <-resCh:
				if !errors.Is(res.err, tc.wantErr) {
					t.Errorf("got error %v, want %v", res.err, tc.wantErr)
				}
				if res.mfs != nil {
					t.Errorf("got %d metric families, want none along with a context error", len(res.mfs))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("GatherWithContext did not return while a Collect was still running")
			}

			// Let the stuck Collect calls finish. goleak then verifies
			// that nothing is left behind, which includes the
			// goroutines that discard the late metrics.
			close(slow.release)
		})
	}
}

func TestGatherWithContextHelper(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("plain gatherer ignores the context", func(t *testing.T) {
		g := &plainGatherer{mfs: []*dto.MetricFamily{gaugeFamily("plain", 1)}}
		mfs, err := prometheus.GatherWithContext(canceled, g)
		if err != nil {
			t.Fatal(err)
		}
		if g.calls.Load() != 1 || !equalStrings(familyNames(mfs), []string{"plain"}) {
			t.Errorf("got %d calls and families %v, want 1 call and [plain]", g.calls.Load(), familyNames(mfs))
		}
	})
	t.Run("gatherer func is a plain gatherer", func(t *testing.T) {
		g := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
			return []*dto.MetricFamily{gaugeFamily("func", 1)}, nil
		})
		mfs, err := prometheus.GatherWithContext(canceled, g)
		if err != nil || !equalStrings(familyNames(mfs), []string{"func"}) {
			t.Errorf("got families %v and error %v, want [func] and nil", familyNames(mfs), err)
		}
	})
	t.Run("context gatherer is called with the context", func(t *testing.T) {
		g := &ctxGatherer{mfsFromWithCtx: func(ctx context.Context) []*dto.MetricFamily {
			return []*dto.MetricFamily{gaugeFamily("from_"+ctx.Value(ctxKey{}).(string), 1)}
		}}
		ctx := context.WithValue(context.Background(), ctxKey{}, "ctx")
		mfs, err := prometheus.GatherWithContext(ctx, g)
		if err != nil || !equalStrings(familyNames(mfs), []string{"from_ctx"}) {
			t.Errorf("got families %v and error %v, want [from_ctx] and nil", familyNames(mfs), err)
		}
		if g.gatherCalls.Load() != 0 || g.gatherCtxCalls.Load() != 1 {
			t.Errorf("got %d Gather and %d GatherWithContext calls, want 0 and 1", g.gatherCalls.Load(), g.gatherCtxCalls.Load())
		}
	})
}

func TestGatherersGatherWithContext(t *testing.T) {
	tagged := context.WithValue(context.Background(), ctxKey{}, "tagged")
	canceled, cancel := context.WithCancel(tagged)
	cancel()

	newGatherers := func() (prometheus.Gatherers, *plainGatherer, *ctxGatherer, *plainGatherer) {
		first := &plainGatherer{mfs: []*dto.MetricFamily{gaugeFamily("first", 1)}}
		mid := &ctxGatherer{
			mfsFromPlain: []*dto.MetricFamily{gaugeFamily("mid_plain", 1)},
			mfsFromWithCtx: func(_ context.Context) []*dto.MetricFamily {
				return []*dto.MetricFamily{gaugeFamily("mid_ctx", 1)}
			},
		}
		last := &plainGatherer{mfs: []*dto.MetricFamily{gaugeFamily("last", 1)}}
		return prometheus.Gatherers{first, mid, last}, first, mid, last
	}

	for _, tc := range []struct {
		name string
		call func(gs prometheus.Gatherers) ([]*dto.MetricFamily, error)
		// Expected calls: first, mid.Gather, mid.GatherWithContext, last.
		wantCalls [4]int32
		wantNames []string
		wantErr   error
		wantValue string
	}{
		{
			name: "Gather does not use the context aware method",
			call: func(gs prometheus.Gatherers) ([]*dto.MetricFamily, error) {
				return gs.Gather()
			},
			wantCalls: [4]int32{1, 1, 0, 1},
			wantNames: []string{"first", "last", "mid_plain"},
		},
		{
			name: "GatherWithContext mixes both kinds",
			call: func(gs prometheus.Gatherers) ([]*dto.MetricFamily, error) {
				return gs.GatherWithContext(tagged)
			},
			wantCalls: [4]int32{1, 0, 1, 1},
			wantNames: []string{"first", "last", "mid_ctx"},
			wantValue: "tagged",
		},
		{
			name: "canceled before the first member",
			call: func(gs prometheus.Gatherers) ([]*dto.MetricFamily, error) {
				return gs.GatherWithContext(canceled)
			},
			wantErr: context.Canceled,
		},
		{
			name: "GatherWithContext as GathererWithContext through the helper",
			call: func(gs prometheus.Gatherers) ([]*dto.MetricFamily, error) {
				return prometheus.GatherWithContext(tagged, gs)
			},
			wantCalls: [4]int32{1, 0, 1, 1},
			wantNames: []string{"first", "last", "mid_ctx"},
			wantValue: "tagged",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gs, first, mid, last := newGatherers()
			mfs, err := tc.call(gs)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil && mfs != nil {
				t.Errorf("got %d metric families, want none along with a context error", len(mfs))
			}
			if tc.wantErr == nil && !equalStrings(familyNames(mfs), tc.wantNames) {
				t.Errorf("got metric families %v, want %v", familyNames(mfs), tc.wantNames)
			}
			got := [4]int32{first.calls.Load(), mid.gatherCalls.Load(), mid.gatherCtxCalls.Load(), last.calls.Load()}
			if got != tc.wantCalls {
				t.Errorf("got calls %v, want %v", got, tc.wantCalls)
			}
			if v, _ := mid.lastCtxValue.Load().(string); v != tc.wantValue {
				t.Errorf("member saw context value %q, want %q", v, tc.wantValue)
			}
		})
	}

	t.Run("canceled while a member gathers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		blocking := &ctxGatherer{waitForCtxDone: true}
		after := &plainGatherer{}
		gs := prometheus.Gatherers{blocking, after}

		go func() {
			for blocking.gatherCtxCalls.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		mfs, err := gs.GatherWithContext(ctx)
		if !errors.Is(err, context.Canceled) || mfs != nil {
			t.Errorf("got %v and %v, want no families and context.Canceled", mfs, err)
		}
		if after.calls.Load() != 0 {
			t.Error("a member after the canceled one was gathered")
		}
	})
}

func TestTransactionalGatherWithContext(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("plain transactional gatherer is a fallback", func(t *testing.T) {
		tg := plainTransactional{mfs: []*dto.MetricFamily{gaugeFamily("t", 1)}}
		mfs, done, err := prometheus.TransactionalGatherWithContext(canceled, &tg)
		defer done()
		if err != nil || !equalStrings(familyNames(mfs), []string{"t"}) {
			t.Errorf("got families %v and error %v, want [t] and nil", familyNames(mfs), err)
		}
	})

	t.Run("ToTransactionalGatherer passes the context on", func(t *testing.T) {
		g := &ctxGatherer{mfsFromWithCtx: func(_ context.Context) []*dto.MetricFamily {
			return []*dto.MetricFamily{gaugeFamily("ctx", 1)}
		}}
		ctx := context.WithValue(context.Background(), ctxKey{}, "tagged")
		mfs, done, err := prometheus.TransactionalGatherWithContext(ctx, prometheus.ToTransactionalGatherer(g))
		defer done()
		if err != nil || !equalStrings(familyNames(mfs), []string{"ctx"}) {
			t.Errorf("got families %v and error %v, want [ctx] and nil", familyNames(mfs), err)
		}
		if v, _ := g.lastCtxValue.Load().(string); v != "tagged" {
			t.Errorf("gatherer saw context value %q, want tagged", v)
		}
	})

	t.Run("ToTransactionalGatherer with a plain gatherer", func(t *testing.T) {
		g := &plainGatherer{mfs: []*dto.MetricFamily{gaugeFamily("p", 1)}}
		mfs, done, err := prometheus.TransactionalGatherWithContext(canceled, prometheus.ToTransactionalGatherer(g))
		defer done()
		if err != nil || !equalStrings(familyNames(mfs), []string{"p"}) {
			t.Errorf("got families %v and error %v, want [p] and nil", familyNames(mfs), err)
		}
	})

	t.Run("MultiTRegistry", func(t *testing.T) {
		newMulti := func() (*prometheus.MultiTRegistry, *plainTransactional, *plainTransactional) {
			a := &plainTransactional{mfs: []*dto.MetricFamily{gaugeFamily("b", 1)}}
			b := &plainTransactional{mfs: []*dto.MetricFamily{gaugeFamily("a", 1)}}
			c := prometheus.ToTransactionalGatherer(&ctxGatherer{
				mfsFromPlain:   []*dto.MetricFamily{gaugeFamily("c", 1)},
				mfsFromWithCtx: func(context.Context) []*dto.MetricFamily { return []*dto.MetricFamily{gaugeFamily("c", 1)} },
			})
			return prometheus.NewMultiTRegistry(a, c, b), a, b
		}

		multi, a, b := newMulti()
		mfs, done, err := multi.GatherWithContext(context.Background())
		done()
		if err != nil || !equalStrings(familyNames(mfs), []string{"a", "b", "c"}) {
			t.Errorf("got families %v and error %v, want [a b c] and nil", familyNames(mfs), err)
		}
		if a.done.Load() != 1 || b.done.Load() != 1 {
			t.Errorf("got %d and %d done calls, want 1 and 1", a.done.Load(), b.done.Load())
		}

		// Canceled before the first member: nothing to release.
		multi, a, _ = newMulti()
		mfs, done, err = multi.GatherWithContext(canceled)
		done()
		if !errors.Is(err, context.Canceled) || mfs != nil || a.calls.Load() != 0 {
			t.Errorf("got %v, %v and %d calls, want no families, context.Canceled and no calls", mfs, err, a.calls.Load())
		}

		// Gather keeps calling Gather on every member.
		multi, a, b = newMulti()
		mfs, done, err = multi.Gather()
		done()
		if err != nil || len(mfs) != 3 || a.calls.Load() != 1 || b.calls.Load() != 1 {
			t.Errorf("got %d families and error %v, want 3 and nil", len(mfs), err)
		}
	})

	t.Run("MultiTRegistry releases members gathered before cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := &plainTransactional{mfs: []*dto.MetricFamily{gaugeFamily("first", 1)}}
		second := &cancelingTransactional{cancel: cancel}
		third := &plainTransactional{}
		multi := prometheus.NewMultiTRegistry(first, second, third)

		mfs, done, err := multi.GatherWithContext(ctx)
		done()
		if !errors.Is(err, context.Canceled) || mfs != nil {
			t.Errorf("got %v and %v, want no families and context.Canceled", mfs, err)
		}
		if first.done.Load() != 1 || second.done.Load() != 1 {
			t.Errorf("got %d and %d done calls, want 1 and 1", first.done.Load(), second.done.Load())
		}
		if third.calls.Load() != 0 {
			t.Error("a member after the canceled one was gathered")
		}
	})
}

type plainTransactional struct {
	calls atomic.Int32
	done  atomic.Int32
	mfs   []*dto.MetricFamily
}

func (g *plainTransactional) Gather() ([]*dto.MetricFamily, func(), error) {
	g.calls.Add(1)
	return g.mfs, func() { g.done.Add(1) }, nil
}

// cancelingTransactional cancels the context while it gathers.
type cancelingTransactional struct {
	cancel context.CancelFunc
	done   atomic.Int32
}

func (g *cancelingTransactional) Gather() ([]*dto.MetricFamily, func(), error) {
	g.cancel()
	return nil, func() { g.done.Add(1) }, nil
}

func TestRegistryGatherWithContextCanceledByCollector(t *testing.T) {
	defer goleak.VerifyNone(t)

	// The first Collect that runs cancels the context, while the registry may
	// still be starting workers for the other collectors. The collectors that
	// are skipped must not leave the goroutine behind that waits for all of
	// them.
	const collectors = 20
	for range 500 {
		ctx, cancel := context.WithCancel(context.Background())
		reg := prometheus.NewRegistry()
		var collected atomic.Int32
		for i := range collectors {
			desc := prometheus.NewDesc("cancel_"+string(rune('a'+i)), "Help.", nil, nil)
			reg.MustRegister(unchecked(func(ch chan<- prometheus.Metric) {
				collected.Add(1)
				cancel()
				ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1)
			}))
		}
		mfs, err := reg.GatherWithContext(ctx)
		cancel()
		// Collectors still queued when the context is done are skipped. The
		// gather must not look successful then, whatever the order in which
		// the main loop sees the closed channels and ctx.Done().
		if err == nil {
			if n := collected.Load(); n != collectors || len(mfs) != collectors {
				t.Fatalf("got nil error with %d families and %d of %d collectors run", len(mfs), n, collectors)
			}
			continue
		}
		if !errors.Is(err, context.Canceled) || mfs != nil {
			t.Fatalf("got %v and %v, want no families and context.Canceled", mfs, err)
		}
	}
}
