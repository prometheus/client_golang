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
	"runtime"
	"sort"

	"github.com/prometheus/client_golang/prometheus/internal"

	dto "github.com/prometheus/client_model/go"
)

// WrapRegistererWith returns a Registerer wrapping the provided
// Registerer. Collectors registered with the returned Registerer will be
// registered with the wrapped Registerer in a modified way. The modified
// Collector adds the provided Labels to all Metrics it collects (as
// ConstLabels). The Metrics collected by the unmodified Collector must not
// duplicate any of those labels. Wrapping a nil value is valid, resulting
// in a no-op Registerer.
//
// WrapRegistererWith provides a way to add fixed labels to a subset of
// Collectors. It should not be used to add fixed labels to all metrics
// exposed. See also
// https://prometheus.io/docs/instrumenting/writing_exporters/#target-labels-not-static-scraped-labels
//
// Conflicts between Collectors registered through the original Registerer with
// Collectors registered through the wrapping Registerer will still be
// detected. Any AlreadyRegisteredError returned by the Register method of
// either Registerer will contain the ExistingCollector in the form it was
// provided to the respective registry.
//
// The Collector example demonstrates a use of WrapRegistererWith.
func WrapRegistererWith(labels Labels, reg Registerer) Registerer {
	return &wrappingRegisterer{
		wrappedRegisterer: reg,
		labels:            labels,
	}
}

// WrapRegistererWithPrefix returns a Registerer wrapping the provided
// Registerer. Collectors registered with the returned Registerer will be
// registered with the wrapped Registerer in a modified way. The modified
// Collector adds the provided prefix to the name of all Metrics it collects.
// Wrapping a nil value is valid, resulting in a no-op Registerer.
//
// WrapRegistererWithPrefix is useful to have one place to prefix all metrics of
// a sub-system. To make this work, register metrics of the sub-system with the
// wrapping Registerer returned by WrapRegistererWithPrefix. It is rarely useful
// to use the same prefix for all metrics exposed. In particular, do not prefix
// metric names that are standardized across applications, as that would break
// horizontal monitoring, for example the metrics provided by the Go collector
// (see NewGoCollector) and the process collector (see NewProcessCollector). (In
// fact, those metrics are already prefixed with "go_" or "process_",
// respectively.)
//
// Conflicts between Collectors registered through the original Registerer with
// Collectors registered through the wrapping Registerer will still be
// detected. Any AlreadyRegisteredError returned by the Register method of
// either Registerer will contain the ExistingCollector in the form it was
// provided to the respective registry.
func WrapRegistererWithPrefix(prefix string, reg Registerer) Registerer {
	return &wrappingRegisterer{
		wrappedRegisterer: reg,
		prefix:            prefix,
	}
}

// WrapCollectorWith returns a Collector wrapping the provided Collector. The
// wrapped Collector will add the provided Labels to all Metrics it collects (as
// ConstLabels). The Metrics collected by the unmodified Collector must not
// duplicate any of those labels.
//
// WrapCollectorWith can be useful to work with multiple instances of a third
// party library that does not expose enough flexibility on the lifecycle of its
// registered metrics.
// For example, let's say you have a foo.New(reg Registerer) constructor that
// registers metrics but never unregisters them, and you want to create multiple
// instances of foo.Foo with different labels.
// The way to achieve that, is to create a new Registry, pass it to foo.New,
// then use WrapCollectorWith to wrap that Registry with the desired labels and
// register that as a collector in your main Registry.
// Then you can un-register the wrapped collector effectively un-registering the
// metrics registered by foo.New.
func WrapCollectorWith(labels Labels, c Collector) Collector {
	return &wrappingCollector{
		wrappedCollector: c,
		labels:           labels,
	}
}

// WrapCollectorWithPrefix returns a Collector wrapping the provided Collector. The
// wrapped Collector will add the provided prefix to the name of all Metrics it collects.
//
// See the documentation of WrapCollectorWith for more details on the use case.
func WrapCollectorWithPrefix(prefix string, c Collector) Collector {
	return &wrappingCollector{
		wrappedCollector: c,
		prefix:           prefix,
	}
}

type wrappingRegisterer struct {
	wrappedRegisterer Registerer
	prefix            string
	labels            Labels
}

func (r *wrappingRegisterer) Register(c Collector) error {
	if r.wrappedRegisterer == nil {
		return nil
	}
	return r.wrappedRegisterer.Register(&wrappingCollector{
		wrappedCollector: c,
		prefix:           r.prefix,
		labels:           r.labels,
	})
}

func (r *wrappingRegisterer) MustRegister(cs ...Collector) {
	if r.wrappedRegisterer == nil {
		return
	}
	for _, c := range cs {
		if err := r.Register(c); err != nil {
			panic(err)
		}
	}
}

func (r *wrappingRegisterer) Unregister(c Collector) bool {
	if r.wrappedRegisterer == nil {
		return false
	}
	return r.wrappedRegisterer.Unregister(&wrappingCollector{
		wrappedCollector: c,
		prefix:           r.prefix,
		labels:           r.labels,
	})
}

type wrappingCollector struct {
	wrappedCollector Collector
	prefix           string
	labels           Labels
}

func (c *wrappingCollector) Collect(ch chan<- Metric) {
	wrappedCh := make(chan Metric)
	go func() {
		defer close(wrappedCh)
		defer func() {
			// The wrapped Collect runs in its own goroutine, so a panic
			// here cannot be recovered by safeCollect in the Registry (a
			// recover only catches panics from the same goroutine). Recover
			// it locally and surface it as an invalid metric, mirroring how
			// safeCollect handles panics from unwrapped collectors. Without
			// this, a single misbehaving collector wrapped via
			// WrapRegistererWith crashes the whole process during Gather.
			if r := recover(); r != nil {
				buf := make([]byte, 64<<10) // 64 KB
				n := runtime.Stack(buf, false)
				err := fmt.Errorf("prometheus collector panic recovered: type=%T: error=%v\nstack trace=%s", c.wrappedCollector, r, buf[:n])
				wrappedCh <- NewInvalidMetric(NewInvalidDesc(err), err)
			}
		}()
		c.wrappedCollector.Collect(wrappedCh)
	}()
	// Metrics sharing a Desc, like the children of a MetricVec, usually arrive
	// one after another, so a Desc that repeats the previous one is wrapped
	// once here and reused. The first metric of a run keeps wrapping lazily in
	// Desc, i.e. in the goroutine that consumes ch: moving that work here
	// would serialize it with this loop and slow down collectors that create
	// a new Desc per metric. The memo lives for this Collect call only, as
	// collectors that create new Descs on every Collect would make a
	// longer-lived cache grow.
	var lastDesc, lastWrappedDesc *Desc
	for m := range wrappedCh {
		if m == nil {
			ch <- nil
			continue
		}
		wm := &wrappingMetric{
			wrappedMetric: m,
			prefix:        c.prefix,
			labels:        c.labels,
		}
		var desc *Desc
		if inner, ok := m.(*wrappingMetric); ok {
			// Use only a Desc the inner wrapper already built; calling Desc
			// on a lazy one would build it here and again when consumed.
			desc = inner.desc
		} else {
			desc = descOrNil(m)
		}
		if desc == nil || desc != lastDesc {
			lastDesc, lastWrappedDesc = desc, nil
		} else {
			if lastWrappedDesc == nil {
				lastWrappedDesc = wrapDesc(desc, c.prefix, c.labels)
			}
			wm.desc = lastWrappedDesc
		}
		ch <- wm
	}
}

// descOrNil returns m.Desc(), or nil if it panics. Collect must not panic
// there: under nested wrappers it runs in a goroutine started by the outer
// wrapper's Collect, where a panic would crash the process. The panic is not
// lost, as the metric then gets no precomputed Desc, and wrappingMetric.Desc
// calls m.Desc again in the goroutine that consumes the metrics, so the panic
// reaches the caller of Gather as it does for an unwrapped metric.
func descOrNil(m Metric) (desc *Desc) {
	defer func() {
		if recover() != nil {
			desc = nil
		}
	}()
	return m.Desc()
}

func (c *wrappingCollector) Describe(ch chan<- *Desc) {
	wrappedCh := make(chan *Desc)
	go func() {
		defer close(wrappedCh)
		defer func() {
			// As in Collect, the wrapped Describe runs in its own goroutine,
			// so a panic here would crash the process and cannot be recovered
			// by the caller. Recover it locally and surface it as an invalid
			// Desc carrying the error, consistent with how invalid
			// descriptors are reported elsewhere.
			if r := recover(); r != nil {
				buf := make([]byte, 64<<10) // 64 KB
				n := runtime.Stack(buf, false)
				err := fmt.Errorf("prometheus collector panic recovered: type=%T: error=%v\nstack trace=%s", c.wrappedCollector, r, buf[:n])
				wrappedCh <- NewInvalidDesc(err)
			}
		}()
		c.wrappedCollector.Describe(wrappedCh)
	}()
	for desc := range wrappedCh {
		ch <- wrapDesc(desc, c.prefix, c.labels)
	}
}

func (c *wrappingCollector) unwrapRecursively() Collector {
	switch wc := c.wrappedCollector.(type) {
	case *wrappingCollector:
		return wc.unwrapRecursively()
	default:
		return wc
	}
}

type wrappingMetric struct {
	wrappedMetric Metric
	prefix        string
	labels        Labels
	desc          *Desc // Wrapped Desc precomputed by Collect, if any.
}

func (m *wrappingMetric) Desc() *Desc {
	if m.desc != nil {
		return m.desc
	}
	return wrapDesc(m.wrappedMetric.Desc(), m.prefix, m.labels)
}

func (m *wrappingMetric) Write(out *dto.Metric) error {
	if err := m.wrappedMetric.Write(out); err != nil {
		return err
	}
	if len(m.labels) == 0 {
		// No wrapping labels.
		return nil
	}
	// The wrapped metric may share its label slice with other scrapes.
	// Copy it before appending and sorting so we only mutate our own slice.
	labels := make([]*dto.LabelPair, len(out.Label), len(out.Label)+len(m.labels))
	copy(labels, out.Label)
	out.Label = labels
	for ln, lv := range m.labels {
		out.Label = append(out.Label, &dto.LabelPair{
			Name:  new(ln),
			Value: new(lv),
		})
	}
	sort.Sort(internal.LabelPairSorter(out.Label))
	return nil
}

func wrapDesc(desc *Desc, prefix string, labels Labels) *Desc {
	if desc.err != nil {
		// An invalid Desc (e.g. created by NewInvalidDesc) might lack
		// the fields NewDesc needs. Desc is immutable, so return it as
		// is to propagate its error.
		return desc
	}
	constLabels := Labels{}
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
	// NewDesc will do remaining validations.
	return V2.NewDesc(prefix+desc.fqName, desc.help, desc.variableLabels, constLabels, WithUnit(desc.unit))
}
