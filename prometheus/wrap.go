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
	"cmp"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
)

const (
	capWrappedMetricChan  = 64
	maxWrappingMetricSlab = 256
)

var dollarByteSlice = []byte{'$'}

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
	pairs, valid := makeWrappedLabelPairs(labels)
	if r, ok := reg.(*wrappingRegisterer); ok && valid && r.labelsValid &&
		(r.prefix == "" || len(pairs) == 0) && !labelPairsOverlap(r.labelPairs, pairs) {
		return &wrappingRegisterer{
			wrappedRegisterer: r.wrappedRegisterer,
			prefix:            r.prefix,
			labelPairs:        mergeSortedLabelPairs(r.labelPairs, pairs),
			labelsValid:       true,
		}
	}
	return &wrappingRegisterer{
		wrappedRegisterer: reg,
		labelPairs:        pairs,
		labelsValid:       valid,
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
	if r, ok := reg.(*wrappingRegisterer); ok && r.labelsValid &&
		utf8.ValidString(prefix) && utf8.ValidString(r.prefix) {
		return &wrappingRegisterer{
			wrappedRegisterer: r.wrappedRegisterer,
			prefix:            r.prefix + prefix,
			labelPairs:        r.labelPairs,
			labelsValid:       true,
		}
	}
	return &wrappingRegisterer{
		wrappedRegisterer: reg,
		prefix:            prefix,
		labelsValid:       true,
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
	pairs, valid := makeWrappedLabelPairs(labels)
	if wc, ok := c.(*wrappingCollector); ok && valid && wc.labelsValid &&
		utf8.ValidString(wc.prefix) && !labelPairsOverlap(wc.labelPairs, pairs) {
		return &wrappingCollector{
			wrappedCollector: wc.wrappedCollector,
			prefix:           wc.prefix,
			labelPairs:       mergeSortedLabelPairs(wc.labelPairs, pairs),
			labelsValid:      true,
		}
	}
	return &wrappingCollector{
		wrappedCollector: c,
		labelPairs:       pairs,
		labelsValid:      valid,
	}
}

// WrapCollectorWithPrefix returns a Collector wrapping the provided Collector. The
// wrapped Collector will add the provided prefix to the name of all Metrics it collects.
//
// See the documentation of WrapCollectorWith for more details on the use case.
func WrapCollectorWithPrefix(prefix string, c Collector) Collector {
	if wc, ok := c.(*wrappingCollector); ok && wc.labelsValid &&
		utf8.ValidString(prefix) && utf8.ValidString(wc.prefix) &&
		(len(wc.labelPairs) == 0 || prefix == "") {
		return &wrappingCollector{
			wrappedCollector: wc.wrappedCollector,
			prefix:           prefix + wc.prefix,
			labelPairs:       wc.labelPairs,
			labelsValid:      true,
		}
	}
	return &wrappingCollector{
		wrappedCollector: c,
		prefix:           prefix,
		labelsValid:      true,
	}
}

type wrappingRegisterer struct {
	wrappedRegisterer Registerer
	prefix            string
	labelPairs        []*dto.LabelPair
	labelsValid       bool
}

func (r *wrappingRegisterer) Register(c Collector) error {
	if r.wrappedRegisterer == nil {
		return nil
	}
	return r.wrappedRegisterer.Register(&wrappingCollector{
		wrappedCollector: c,
		prefix:           r.prefix,
		labelPairs:       r.labelPairs,
		labelsValid:      r.labelsValid,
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
		labelPairs:       r.labelPairs,
		labelsValid:      r.labelsValid,
	})
}

type wrappingCollector struct {
	wrappedCollector Collector
	prefix           string
	labelPairs       []*dto.LabelPair
	labelsValid      bool
}

func (c *wrappingCollector) Collect(ch chan<- Metric) {
	wrappedCh := make(chan Metric, capWrappedMetricChan)
	go func() {
		c.wrappedCollector.Collect(wrappedCh)
		close(wrappedCh)
	}()
	// Metrics sharing a Desc, like the children of a MetricVec, usually arrive
	// one after another, so a Desc that repeats the previous one is wrapped
	// once here and reused. The first metric of a run keeps wrapping lazily in
	// Desc, i.e. in the goroutine that consumes ch: moving that work here
	// would serialize it with this loop and slow down collectors that create
	// a new Desc per metric. The memo lives for this Collect call only, as
	// collectors that create new Descs on every Collect would make a
	// longer-lived cache grow.
	var (
		lastDesc, lastWrappedDesc *Desc
		slab                      []wrappingMetric
		nextSlabCap               = 1
	)
	for m := range wrappedCh {
		if m == nil {
			ch <- nil
			continue
		}
		if len(slab) == 0 {
			slab = make([]wrappingMetric, nextSlabCap)
			if nextSlabCap < maxWrappingMetricSlab {
				nextSlabCap = min(nextSlabCap*4, maxWrappingMetricSlab)
			}
		}
		wm := &slab[0]
		slab = slab[1:]
		wm.wrappedMetric = m
		wm.wrapper = c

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
				lastWrappedDesc = wrapDesc(desc, c.prefix, c.labelPairs, c.labelsValid)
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
		c.wrappedCollector.Describe(wrappedCh)
		close(wrappedCh)
	}()
	for desc := range wrappedCh {
		ch <- wrapDesc(desc, c.prefix, c.labelPairs, c.labelsValid)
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
	wrapper       *wrappingCollector
	desc          *Desc // Wrapped Desc precomputed by Collect, if any.
}

func (m *wrappingMetric) Desc() *Desc {
	if m.desc != nil {
		return m.desc
	}
	return wrapDesc(m.wrappedMetric.Desc(), m.wrapper.prefix, m.wrapper.labelPairs, m.wrapper.labelsValid)
}

func (m *wrappingMetric) Write(out *dto.Metric) error {
	if err := m.wrappedMetric.Write(out); err != nil {
		return err
	}
	extra := m.wrapper.labelPairs
	if len(extra) == 0 {
		// No wrapping labels.
		return nil
	}
	if len(out.Label) == 0 {
		// Hand out a capacity-capped view so callers cannot append into our backing array.
		out.Label = slices.Clip(extra)
		return nil
	}
	// The wrapped metric may share its label slice with other scrapes.
	// Merge into a fresh slice so we never mutate out.Label's backing array.
	out.Label = mergeLabelPairs(out.Label, extra)
	return nil
}

func compareLabelPairs(a, b *dto.LabelPair) int {
	return cmp.Compare(a.GetName(), b.GetName())
}

// makeWrappedLabelPairs snapshots labels into a sorted, immutable slice of DTO
// label pairs backed by contiguous storage and reports whether every name and
// value passes NewDesc validation.
func makeWrappedLabelPairs(labels Labels) ([]*dto.LabelPair, bool) {
	if len(labels) == 0 {
		return nil, true
	}
	type pairStorage struct {
		pair  dto.LabelPair
		name  string
		value string
	}
	backing := make([]pairStorage, len(labels))
	ptrs := make([]*dto.LabelPair, len(labels))
	valid := true
	i := 0
	for ln, lv := range labels {
		if valid && (!checkLabelName(ln) || !utf8.ValidString(lv)) {
			valid = false
		}
		backing[i].name = ln
		backing[i].value = lv
		backing[i].pair.Name = &backing[i].name
		backing[i].pair.Value = &backing[i].value
		ptrs[i] = &backing[i].pair
		i++
	}
	slices.SortFunc(ptrs, compareLabelPairs)
	return ptrs, valid
}

func labelPairsOverlap(a, b []*dto.LabelPair) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		c := cmp.Compare(a[i].GetName(), b[j].GetName())
		switch {
		case c == 0:
			return true
		case c < 0:
			i++
		default:
			j++
		}
	}
	return false
}

// mergeSortedLabelPairs merges two sorted slices into a new sorted slice,
// reusing the non-empty slice directly when the other is empty.
func mergeSortedLabelPairs(a, b []*dto.LabelPair) []*dto.LabelPair {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	merged := make([]*dto.LabelPair, len(a)+len(b))
	i, j, k := 0, 0, 0
	for i < len(a) && j < len(b) {
		if a[i].GetName() <= b[j].GetName() {
			merged[k] = a[i]
			i++
		} else {
			merged[k] = b[j]
			j++
		}
		k++
	}
	k += copy(merged[k:], a[i:])
	copy(merged[k:], b[j:])
	return merged
}

// mergeLabelPairs merges existing (nearly always sorted) with sorted extra into
// a freshly allocated sorted slice, falling back to slices.SortFunc if a custom
// Metric returned unsorted labels.
func mergeLabelPairs(existing, extra []*dto.LabelPair) []*dto.LabelPair {
	merged := make([]*dto.LabelPair, len(existing)+len(extra))
	i, j, k := 0, 0, 0
	var prev string
	for i < len(existing) && j < len(extra) {
		en := existing[i].GetName()
		if i > 0 && en < prev {
			k += copy(merged[k:], existing[i:])
			copy(merged[k:], extra[j:])
			slices.SortFunc(merged, compareLabelPairs)
			return merged
		}
		if en <= extra[j].GetName() {
			merged[k] = existing[i]
			prev = en
			i++
		} else {
			merged[k] = extra[j]
			j++
		}
		k++
	}
	for ; i < len(existing); i++ {
		en := existing[i].GetName()
		if i > 0 && en < prev {
			copy(merged[k:], existing[i:])
			slices.SortFunc(merged, compareLabelPairs)
			return merged
		}
		merged[k] = existing[i]
		prev = en
		k++
	}
	copy(merged[k:], extra[j:])
	return merged
}

func sortedVariableLabelName(vl *compiledLabels, i int) string {
	if vl.sortedIndices != nil {
		return vl.names[vl.sortedIndices[i]]
	}
	return vl.names[i]
}

func hasVariableLabelOverlap(labelPairs []*dto.LabelPair, vl *compiledLabels) bool {
	i, j := 0, 0
	nVar := len(vl.names)
	for i < len(labelPairs) && j < nVar {
		c := cmp.Compare(labelPairs[i].GetName(), sortedVariableLabelName(vl, j))
		switch {
		case c == 0:
			return true
		case c < 0:
			i++
		default:
			j++
		}
	}
	return false
}

// compareConstAndVarLabel compares constName against "$" + varName lexicographically
// without allocating the prefixed string.
func compareConstAndVarLabel(constName, varName string) int {
	if len(constName) > 0 && constName[0] == '$' {
		return cmp.Compare(constName[1:], varName)
	}
	return cmp.Compare(constName, "$")
}

func hashDimLabelNames(xxh *xxhash.Digest, constLabelPairs []*dto.LabelPair, vl *compiledLabels) {
	ci, vi := 0, 0
	nConst := len(constLabelPairs)
	nVar := len(vl.names)
	for ci < nConst && vi < nVar {
		cname := constLabelPairs[ci].GetName()
		vname := sortedVariableLabelName(vl, vi)
		if compareConstAndVarLabel(cname, vname) <= 0 {
			xxh.WriteString(cname)
			xxh.Write(separatorByteSlice)
			ci++
		} else {
			xxh.Write(dollarByteSlice)
			xxh.WriteString(vname)
			xxh.Write(separatorByteSlice)
			vi++
		}
	}
	for ; ci < nConst; ci++ {
		xxh.WriteString(constLabelPairs[ci].GetName())
		xxh.Write(separatorByteSlice)
	}
	for ; vi < nVar; vi++ {
		xxh.Write(dollarByteSlice)
		xxh.WriteString(sortedVariableLabelName(vl, vi))
		xxh.Write(separatorByteSlice)
	}
}

func wrapDescSlow(desc *Desc, prefix string, labelPairs []*dto.LabelPair) *Desc {
	constLabels := make(Labels, len(desc.constLabelPairs)+len(labelPairs))
	for _, lp := range desc.constLabelPairs {
		constLabels[*lp.Name] = *lp.Value
	}
	for _, lp := range labelPairs {
		constLabels[*lp.Name] = *lp.Value
	}
	return V2.NewDesc(prefix+desc.fqName, desc.help, desc.variableLabels, constLabels, WithUnit(desc.unit))
}

func wrapDesc(desc *Desc, prefix string, labelPairs []*dto.LabelPair, labelsValid bool) *Desc {
	if desc.err != nil {
		// An invalid Desc (e.g. created by NewInvalidDesc) might lack
		// the fields NewDesc needs. Desc is immutable, so return it as
		// is to propagate its error.
		return desc
	}
	if prefix == "" && len(labelPairs) == 0 {
		return desc
	}

	// Detect const-label collisions in sorted order before invoking any metric
	// name or label validation, matching the original error precedence.
	if len(desc.constLabelPairs) > 0 && len(labelPairs) > 0 {
		i, j := 0, 0
		for i < len(desc.constLabelPairs) && j < len(labelPairs) {
			dn := desc.constLabelPairs[i].GetName()
			ln := labelPairs[j].GetName()
			switch {
			case dn == ln:
				return &Desc{
					fqName:          desc.fqName,
					help:            desc.help,
					unit:            desc.unit,
					variableLabels:  desc.variableLabels,
					constLabelPairs: desc.constLabelPairs,
					err:             fmt.Errorf("attempted wrapping with already existing label name %q", ln),
				}
			case dn < ln:
				i++
			default:
				j++
			}
		}
	}

	if !labelsValid {
		return wrapDescSlow(desc, prefix, labelPairs)
	}

	vl := desc.variableLabels

	fqName := desc.fqName
	if prefix != "" {
		fqName = prefix + fqName
		if !model.UTF8Validation.IsValidMetricName(fqName) {
			return &Desc{
				fqName:         fqName,
				help:           desc.help,
				unit:           desc.unit,
				variableLabels: vl,
				err:            fmt.Errorf("%q is not a valid metric name", fqName),
			}
		}
	}

	if len(labelPairs) > 0 && hasVariableLabelOverlap(labelPairs, vl) {
		return &Desc{
			fqName:         fqName,
			help:           desc.help,
			unit:           desc.unit,
			variableLabels: vl,
			err:            fmt.Errorf("duplicate label names in constant and variable labels for metric %q", fqName),
		}
	}

	constLabelPairs := mergeSortedLabelPairs(desc.constLabelPairs, labelPairs)

	var xxh xxhash.Digest
	xxh.Reset()
	xxh.WriteString(fqName)
	xxh.Write(separatorByteSlice)
	for _, lp := range constLabelPairs {
		xxh.WriteString(lp.GetValue())
		xxh.Write(separatorByteSlice)
	}
	id := xxh.Sum64()

	dimHash := desc.dimHash
	if len(labelPairs) > 0 {
		xxh.Reset()
		xxh.WriteString(desc.help)
		xxh.Write(separatorByteSlice)
		xxh.WriteString(desc.unit)
		xxh.Write(separatorByteSlice)
		hashDimLabelNames(&xxh, constLabelPairs, vl)
		dimHash = xxh.Sum64()
	}

	return &Desc{
		fqName:          fqName,
		help:            desc.help,
		unit:            desc.unit,
		constLabelPairs: constLabelPairs,
		variableLabels:  vl,
		id:              id,
		dimHash:         dimHash,
	}
}
