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
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/common/model"
)

// MetricVec is a Collector to bundle metrics of the same name that differ in
// their label values. MetricVec is not used directly but as a building block
// for implementations of vectors of a given metric type, like GaugeVec,
// CounterVec, SummaryVec, and HistogramVec. It is exported so that it can be
// used for custom Metric implementations.
//
// To create a FooVec for custom Metric Foo, embed a pointer to MetricVec in
// FooVec and initialize it with NewMetricVec. Implement wrappers for
// GetMetricWithLabelValues and GetMetricWith that return (Foo, error) rather
// than (Metric, error). Similarly, create a wrapper for CurryWith that returns
// (*FooVec, error) rather than (*MetricVec, error). It is recommended to also
// add the convenience methods WithLabelValues, With, and MustCurryWith, which
// panic instead of returning errors. See also the MetricVec example.
type MetricVec struct {
	*metricMap

	curry []curriedLabelValue

	// If non-nil, hashAdd and hashAddByte override the default hashing for
	// testing collision handling.
	hashAdd     func(h uint64, s string) uint64
	hashAddByte func(h uint64, b byte) uint64
}

// MetricVecOpts bundles the options to create a MetricVec.
type MetricVecOpts struct {
	Desc      *Desc
	NewMetric func(lvs ...string) Metric
	// TTL, if greater than zero, enables per-metric expiration. Metrics that
	// have not been accessed for longer than TTL are omitted from Collect and
	// removed by CleanupExpired, which Registry.Gather invokes automatically.
	// If metrics are not scraped, call CleanupExpired periodically to reclaim
	// expired metrics. There is no background cleaner.
	//
	// TTL values less than or equal to zero disable expiration.
	//
	// GetMetricWith and GetMetricWithLabelValues refresh a metric's TTL. If the
	// metric has already expired, these methods create a new metric instead.
	// Mutating a cached CounterVec, GaugeVec, HistogramVec, or SummaryVec metric
	// also refreshes its TTL until the metric is removed or replaced. Mutations
	// on cached custom metrics do not refresh TTL; look up the metric again to
	// keep it active.
	//
	// As with Delete, if a metric is removed or replaced after expiration, a
	// previously cached reference can still be used, but its updates will no
	// longer be exported. This remains true even if a new metric with the same
	// label values is created later. Use the new metric to export updates.
	TTL time.Duration
}

// NewMetricVec returns an initialized MetricVec with no TTL.
func NewMetricVec(desc *Desc, newMetric func(lvs ...string) Metric) *MetricVec {
	return V2.NewMetricVec(MetricVecOpts{Desc: desc, NewMetric: newMetric})
}

// NewMetricVec returns an initialized MetricVec. See MetricVecOpts.
func (v2) NewMetricVec(opts MetricVecOpts) *MetricVec {
	if opts.TTL > 0 {
		newMetric := opts.NewMetric
		opts.NewMetric = func(lvs ...string) Metric {
			metric := newMetric(lvs...)
			if _, ok := metric.(ttlMetric); ok {
				return metric
			}
			return newTTLMetric(metric)
		}
	}
	return &MetricVec{
		metricMap: &metricMap{
			metrics:   map[uint64][]metricWithLabelValues{},
			desc:      opts.Desc,
			newMetric: opts.NewMetric,
			ttl:       opts.TTL,
		},
	}
}

// CleanupExpired removes all metrics that have not been accessed within the
// configured TTL. It returns the number of metrics removed. If TTL is less than
// or equal to zero, this is a no-op and returns 0.
//
// Registry.Gather invokes CleanupExpired for collectors implementing
// ExpiredCleaner. If scrapes are rare or absent, call CleanupExpired periodically
// yourself; client_golang does not start a background cleaner.
func (m *MetricVec) CleanupExpired() int {
	return m.cleanupExpired()
}

func (m *MetricVec) ttlEnabled() bool {
	return m.ttl > 0
}

// DeleteLabelValues removes the metric where the variable labels are the same
// as those passed in as labels (same order as the VariableLabels in Desc). It
// returns true if a metric was deleted.
//
// It is not an error if the number of label values is not the same as the
// number of VariableLabels in Desc. However, such inconsistent label count can
// never match an actual metric, so the method will always return false in that
// case.
//
// Note that for more than one label value, this method is prone to mistakes
// caused by an incorrect order of arguments. Consider Delete(Labels) as an
// alternative to avoid that type of mistake. For higher label numbers, the
// latter has a much more readable (albeit more verbose) syntax, but it comes
// with a performance overhead (for creating and processing the Labels map).
// See also the CounterVec example.
//
// If a metric is deleted, a previously cached reference can still be used, but
// its updates will no longer be exported. This remains true even if a new metric
// with the same label values is created later. Use the new metric to export updates.
func (m *MetricVec) DeleteLabelValues(lvs ...string) bool {
	lvs = constrainLabelValues(m.desc, lvs, m.curry)

	h, err := m.hashLabelValues(lvs)
	if err != nil {
		return false
	}

	return m.deleteByHashWithLabelValues(h, lvs, m.curry)
}

// Delete deletes the metric where the variable labels are the same as those
// passed in as labels. It returns true if a metric was deleted.
//
// It is not an error if the number and names of the Labels are inconsistent
// with those of the VariableLabels in Desc. However, such inconsistent Labels
// can never match an actual metric, so the method will always return false in
// that case.
//
// This method is used for the same purpose as DeleteLabelValues(...string). See
// there for pros and cons of the two methods and the behavior of cached metrics.
func (m *MetricVec) Delete(labels Labels) bool {
	labels, closer := constrainLabels(m.desc, labels)
	defer closer()

	h, err := m.hashLabels(labels)
	if err != nil {
		return false
	}

	return m.deleteByHashWithLabels(h, labels, m.curry)
}

// DeletePartialMatch deletes all metrics where the variable labels contain all of those
// passed in as labels. The order of the labels does not matter.
// It returns the number of metrics deleted.
//
// On a curried vector, only metrics that carry the curried label values are
// deleted. Curried labels cannot be used for matching there. To match on a
// curried label, call DeletePartialMatch on the base vector.
func (m *MetricVec) DeletePartialMatch(labels Labels) int {
	labels, closer := constrainLabels(m.desc, labels)
	defer closer()

	return m.deleteByLabels(labels, m.curry)
}

// Without explicit forwarding of Describe, Collect, Reset, those methods won't
// show up in GoDoc.

// Describe implements Collector.
func (m *MetricVec) Describe(ch chan<- *Desc) { m.metricMap.Describe(ch) }

// Collect implements Collector.
func (m *MetricVec) Collect(ch chan<- Metric) { m.metricMap.Collect(ch) }

// Reset deletes all metrics in this vector.
func (m *MetricVec) Reset() { m.metricMap.Reset() }

// CurryWith returns a vector curried with the provided labels, i.e. the
// returned vector has those labels pre-set for all labeled operations performed
// on it. The cardinality of the curried vector is reduced accordingly. The
// order of the remaining labels stays the same (just with the curried labels
// taken out of the sequence – which is relevant for the
// (GetMetric)WithLabelValues methods). It is possible to curry a curried
// vector, but only with labels not yet used for currying before.
//
// The metrics contained in the MetricVec are shared between the curried and
// uncurried vectors. They are just accessed differently. Curried and uncurried
// vectors behave identically in terms of collection. Only one must be
// registered with a given registry (usually the uncurried version). The Reset
// method deletes all metrics, even if called on a curried vector.
//
// Note that CurryWith is usually not called directly but through a wrapper
// around MetricVec, implementing a vector for a specific Metric
// implementation, for example GaugeVec.
func (m *MetricVec) CurryWith(labels Labels) (*MetricVec, error) {
	var (
		newCurry []curriedLabelValue
		oldCurry = m.curry
		iCurry   int
	)
	for i, labelName := range m.desc.variableLabels.names {
		val, ok := labels[labelName]
		if iCurry < len(oldCurry) && oldCurry[iCurry].index == i {
			if ok {
				return nil, fmt.Errorf("label name %q is already curried", labelName)
			}
			newCurry = append(newCurry, oldCurry[iCurry])
			iCurry++
		} else {
			if !ok {
				continue // Label stays uncurried.
			}
			newCurry = append(newCurry, curriedLabelValue{
				i,
				m.desc.variableLabels.constrain(labelName, val),
			})
		}
	}
	if l := len(oldCurry) + len(labels) - len(newCurry); l > 0 {
		return nil, fmt.Errorf("%d unknown label(s) found during currying", l)
	}

	return &MetricVec{
		metricMap:   m.metricMap,
		curry:       newCurry,
		hashAdd:     m.hashAdd,
		hashAddByte: m.hashAddByte,
	}, nil
}

// GetMetricWithLabelValues returns the Metric for the given slice of label
// values (same order as the variable labels in Desc). If that combination of
// label values is accessed for the first time, a new Metric is created (by
// calling the newMetric function provided during construction of the
// MetricVec).
//
// It is possible to call this method without using the returned Metric to only
// create the new Metric but leave it in its initial state.
//
// Keeping the Metric for later use is possible (and should be considered if
// performance is critical), but Reset, DeleteLabelValues, Delete, or TTL cleanup
// can remove it from the MetricVec. Looking up an expired metric also replaces it.
// If a metric is removed or replaced, a previously cached reference can still be
// used, but its updates will no longer be exported. This remains true even if a
// new metric with the same label values is created later. Use the new metric to
// export updates.
//
// An error is returned if the number of label values is not the same as the
// number of variable labels in Desc (minus any curried labels).
//
// Note that for more than one label value, this method is prone to mistakes
// caused by an incorrect order of arguments. Consider GetMetricWith(Labels) as
// an alternative to avoid that type of mistake. For higher label numbers, the
// latter has a much more readable (albeit more verbose) syntax, but it comes
// with a performance overhead (for creating and processing the Labels map).
//
// Note that GetMetricWithLabelValues is usually not called directly but through
// a wrapper around MetricVec, implementing a vector for a specific Metric
// implementation, for example GaugeVec.
func (m *MetricVec) GetMetricWithLabelValues(lvs ...string) (Metric, error) {
	lvs = constrainLabelValues(m.desc, lvs, m.curry)
	h, err := m.hashLabelValues(lvs)
	if err != nil {
		return nil, err
	}

	return m.getOrCreateMetricWithLabelValues(h, lvs, m.curry), nil
}

// GetMetricWith returns the Metric for the given Labels map (the label names
// must match those of the variable labels in Desc). If that label map is
// accessed for the first time, a new Metric is created. Implications of
// creating a Metric without using it and keeping the Metric for later use
// are the same as for GetMetricWithLabelValues.
//
// An error is returned if the number and names of the Labels are inconsistent
// with those of the variable labels in Desc (minus any curried labels).
//
// This method is used for the same purpose as
// GetMetricWithLabelValues(...string). See there for pros and cons of the two
// methods.
//
// Note that GetMetricWith is usually not called directly but through a wrapper
// around MetricVec, implementing a vector for a specific Metric implementation,
// for example GaugeVec.
func (m *MetricVec) GetMetricWith(labels Labels) (Metric, error) {
	labels, closer := constrainLabels(m.desc, labels)
	defer closer()

	h, err := m.hashLabels(labels)
	if err != nil {
		return nil, err
	}

	return m.getOrCreateMetricWithLabels(h, labels, m.curry), nil
}

func (m *MetricVec) hashLabelValues(vals []string) (uint64, error) {
	if err := validateLabelValues(vals, len(m.desc.variableLabels.names)-len(m.curry)); err != nil {
		return 0, err
	}

	var (
		val           string
		h             = hashNew()
		curry         = m.curry
		iVals, iCurry int
	)
	for i := 0; i < len(m.desc.variableLabels.names); i++ {
		if iCurry < len(curry) && curry[iCurry].index == i {
			val = curry[iCurry].value
			iCurry++
		} else {
			val = vals[iVals]
			iVals++
		}

		// FNV is cheaper for the shortest label values.
		if m.hashAdd != nil {
			h = m.hashAdd(h, val)
		} else if len(val) > 8 {
			h ^= xxhash.Sum64String(val)
		} else {
			h = hashAdd(h, val)
		}
		if m.hashAddByte != nil {
			h = m.hashAddByte(h, model.SeparatorByte)
		} else {
			h = hashAddByte(h, model.SeparatorByte)
		}
	}
	return h, nil
}

func (m *MetricVec) hashLabels(labels Labels) (uint64, error) {
	if err := validateValuesInLabels(labels, len(m.desc.variableLabels.names)-len(m.curry)); err != nil {
		return 0, err
	}

	var (
		h      = hashNew()
		curry  = m.curry
		iCurry int
	)
	for i, labelName := range m.desc.variableLabels.names {
		val, ok := labels[labelName]
		if iCurry < len(curry) && curry[iCurry].index == i {
			if ok {
				return 0, fmt.Errorf("label name %q is already curried", labelName)
			}
			val = curry[iCurry].value
			iCurry++
		} else {
			if !ok {
				return 0, fmt.Errorf("label name %q missing in label map", labelName)
			}
		}

		if m.hashAdd != nil {
			h = m.hashAdd(h, val)
		} else if len(val) > 8 {
			h ^= xxhash.Sum64String(val)
		} else {
			h = hashAdd(h, val)
		}
		if m.hashAddByte != nil {
			h = m.hashAddByte(h, model.SeparatorByte)
		} else {
			h = hashAddByte(h, model.SeparatorByte)
		}
	}
	return h, nil
}

// metricWithLabelValues provides the metric and its label values for
// disambiguation on hash collision.
type metricWithLabelValues struct {
	values []string
	metric Metric
}

// curriedLabelValue sets the curried value for a label at the given index.
type curriedLabelValue struct {
	index int
	value string
}

// metricMap is a helper for metricVec and shared between differently curried
// metricVecs.
type metricMap struct {
	mtx       sync.RWMutex // Protects metrics.
	metrics   map[uint64][]metricWithLabelValues
	maxLen    int // Largest len(metrics) since metrics was last allocated.
	desc      *Desc
	newMetric func(labelValues ...string) Metric
	ttl       time.Duration // 0 disables TTL; see MetricVecOpts.TTL.
}

// Describe implements Collector. It will send exactly one Desc to the provided
// channel.
func (m *metricMap) Describe(ch chan<- *Desc) {
	ch <- m.desc
}

// Collect implements Collector.
func (m *metricMap) Collect(ch chan<- Metric) {
	for _, metric := range m.snapshot() {
		ch <- metric
	}
}

// snapshot releases the read lock before Collect sends any metrics.
func (m *metricMap) snapshot() []Metric {
	m.mtx.RLock()
	defer m.mtx.RUnlock()

	total := 0
	for _, metrics := range m.metrics {
		total += len(metrics)
	}
	snapshot := make([]Metric, 0, total)
	var deadline int64
	if m.ttl > 0 {
		deadline = time.Now().Add(-m.ttl).UnixMilli()
	}
	for _, metrics := range m.metrics {
		for _, metric := range metrics {
			if m.ttl > 0 {
				if tm, ok := metric.metric.(ttlMetric); ok && tm.lastAccessed() < deadline {
					continue
				}
			}
			snapshot = append(snapshot, unwrapTTLMetric(metric.metric))
		}
	}
	return snapshot
}

func (m *metricMap) cleanupExpired() int {
	if m.ttl <= 0 {
		return 0
	}
	deadline := time.Now().Add(-m.ttl).UnixMilli()
	m.mtx.Lock()
	defer m.mtx.Unlock()

	var numDeleted int
	for h, metrics := range m.metrics {
		origLen := len(metrics)
		remaining := slices.DeleteFunc(metrics, func(metric metricWithLabelValues) bool {
			tm, ok := metric.metric.(ttlMetric)
			return ok && tm.lastAccessed() < deadline
		})
		numDeleted += origLen - len(remaining)
		if len(remaining) == 0 {
			delete(m.metrics, h)
		} else if len(remaining) < origLen {
			m.metrics[h] = remaining
		}
	}
	m.shrinkIfSparse()
	return numDeleted
}

// Refresh a live metric or return false if it has expired.
// The caller must hold m.mtx for reading or writing.
func (m *metricMap) keepOrTouch(metric Metric) (Metric, bool) {
	if m.ttl <= 0 {
		return metric, true
	}
	if tm, ok := metric.(ttlMetric); ok {
		if tm.lastAccessed() < time.Now().Add(-m.ttl).UnixMilli() {
			return nil, false
		}
		tm.touch()
	}
	return unwrapTTLMetric(metric), true
}

// Reset deletes all metrics in this vector.
func (m *metricMap) Reset() {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	m.metrics = map[uint64][]metricWithLabelValues{}
	m.maxLen = 0
}

// add appends metric to the hash bucket h. The caller must hold m.mtx for
// writing.
func (m *metricMap) add(h uint64, metric metricWithLabelValues) {
	m.metrics[h] = append(m.metrics[h], metric)
	m.maxLen = max(m.maxLen, len(m.metrics))
}

// shrinkIfSparse copies the remaining metrics into a new map once fewer than a
// quarter of the buckets the map once held are left. Go maps keep their memory
// after deletes, so without this a vector that once held many metrics would
// hold on to that memory after those metrics are deleted. The caller must hold
// m.mtx for writing.
func (m *metricMap) shrinkIfSparse() {
	if len(m.metrics) >= m.maxLen/4 {
		return
	}
	metrics := make(map[uint64][]metricWithLabelValues, len(m.metrics))
	maps.Copy(metrics, m.metrics)
	m.metrics = metrics
	m.maxLen = len(metrics)
}

// deleteByHashWithLabelValues removes the metric from the hash bucket h. If
// there are multiple matches in the bucket, use lvs to select a metric and
// remove only that metric.
func (m *metricMap) deleteByHashWithLabelValues(
	h uint64, lvs []string, curry []curriedLabelValue,
) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	return m.deleteByHashWithLabelValuesLocked(h, lvs, curry)
}

func (m *metricMap) deleteByHashWithLabelValuesLocked(
	h uint64, lvs []string, curry []curriedLabelValue,
) bool {
	metrics, ok := m.metrics[h]
	if !ok {
		return false
	}

	i := findMetricWithLabelValues(metrics, lvs, curry)
	if i >= len(metrics) {
		return false
	}

	if len(metrics) > 1 {
		old := metrics
		m.metrics[h] = append(metrics[:i], metrics[i+1:]...)
		old[len(old)-1] = metricWithLabelValues{}
	} else {
		delete(m.metrics, h)
		m.shrinkIfSparse()
	}
	return true
}

// deleteByHashWithLabels removes the metric from the hash bucket h. If there
// are multiple matches in the bucket, use lvs to select a metric and remove
// only that metric.
func (m *metricMap) deleteByHashWithLabels(
	h uint64, labels Labels, curry []curriedLabelValue,
) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	return m.deleteByHashWithLabelsLocked(h, labels, curry)
}

func (m *metricMap) deleteByHashWithLabelsLocked(
	h uint64, labels Labels, curry []curriedLabelValue,
) bool {
	metrics, ok := m.metrics[h]
	if !ok {
		return false
	}
	i := findMetricWithLabels(m.desc, metrics, labels, curry)
	if i >= len(metrics) {
		return false
	}

	if len(metrics) > 1 {
		old := metrics
		m.metrics[h] = append(metrics[:i], metrics[i+1:]...)
		old[len(old)-1] = metricWithLabelValues{}
	} else {
		delete(m.metrics, h)
		m.shrinkIfSparse()
	}
	return true
}

// deleteByLabels deletes all metrics whose label values partially match the
// given labels and returns the number of deleted metrics. Metrics that share
// a hash bucket with a matching metric but do not match themselves are kept.
func (m *metricMap) deleteByLabels(labels Labels, curry []curriedLabelValue) int {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	var numDeleted int

	for h, metrics := range m.metrics {
		remaining := slices.DeleteFunc(metrics, func(metric metricWithLabelValues) bool {
			return matchPartialLabels(m.desc, metric.values, labels, curry)
		})
		numDeleted += len(metrics) - len(remaining)
		if len(remaining) == 0 {
			delete(m.metrics, h)
		} else if len(remaining) < len(metrics) {
			m.metrics[h] = remaining
		}
	}
	m.shrinkIfSparse()
	return numDeleted
}

// indexOf searches the given slice of strings for the target string and returns
// the index or len(items) as well as a boolean whether the search succeeded.
func indexOf(target string, items []string) (int, bool) {
	for i, l := range items {
		if l == target {
			return i, true
		}
	}
	return len(items), false
}

// matchPartialLabels searches the current metric and returns whether all of the target label:value pairs are present.
func matchPartialLabels(desc *Desc, values []string, labels Labels, curry []curriedLabelValue) bool {
	// A curried vector only sees the metrics that carry its curried values.
	for _, cv := range curry {
		if values[cv.index] != cv.value {
			return false
		}
	}
	for l, v := range labels {
		// Check if the target label exists in our metrics and get the index.
		varLabelIndex, validLabel := indexOf(l, desc.variableLabels.names)
		// We don't consider curried values in partial matches.
		if !validLabel || isCurried(varLabelIndex, curry) || values[varLabelIndex] != v {
			return false
		}
	}
	return true
}

// isCurried reports whether the label at index was curried.
func isCurried(index int, curry []curriedLabelValue) bool {
	for _, cv := range curry {
		if cv.index == index {
			return true
		}
	}
	return false
}

func (m *metricMap) lookupWithLabelValues(
	hash uint64, lvs []string, curry []curriedLabelValue,
) (Metric, bool) {
	m.mtx.RLock()
	defer m.mtx.RUnlock()

	metric, ok := m.getMetricWithHashAndLabelValues(hash, lvs, curry)
	if !ok {
		return nil, false
	}
	return m.keepOrTouch(metric)
}

// getOrCreateMetricWithLabelValues retrieves the metric by hash and label value
// or creates it and returns the new one.
func (m *metricMap) getOrCreateMetricWithLabelValues(
	hash uint64, lvs []string, curry []curriedLabelValue,
) Metric {
	if metric, ok := m.lookupWithLabelValues(hash, lvs, curry); ok {
		return metric
	}

	m.mtx.Lock()
	defer m.mtx.Unlock()
	metric, ok := m.getMetricWithHashAndLabelValues(hash, lvs, curry)
	if ok {
		if metric, ok = m.keepOrTouch(metric); ok {
			return metric
		}
		m.deleteByHashWithLabelValuesLocked(hash, lvs, curry)
	}
	inlinedLVs := inlineLabelValues(lvs, curry)
	metric = m.newMetric(inlinedLVs...)
	m.add(hash, metricWithLabelValues{values: inlinedLVs, metric: metric})
	return unwrapTTLMetric(metric)
}

func (m *metricMap) lookupWithLabels(
	hash uint64, labels Labels, curry []curriedLabelValue,
) (Metric, bool) {
	m.mtx.RLock()
	defer m.mtx.RUnlock()

	metric, ok := m.getMetricWithHashAndLabels(hash, labels, curry)
	if !ok {
		return nil, false
	}
	return m.keepOrTouch(metric)
}

// getOrCreateMetricWithLabels retrieves the metric by hash and label value
// or creates it and returns the new one.
func (m *metricMap) getOrCreateMetricWithLabels(
	hash uint64, labels Labels, curry []curriedLabelValue,
) Metric {
	if metric, ok := m.lookupWithLabels(hash, labels, curry); ok {
		return metric
	}

	m.mtx.Lock()
	defer m.mtx.Unlock()
	metric, ok := m.getMetricWithHashAndLabels(hash, labels, curry)
	if ok {
		if metric, ok = m.keepOrTouch(metric); ok {
			return metric
		}
		m.deleteByHashWithLabelsLocked(hash, labels, curry)
	}
	lvs := extractLabelValues(m.desc, labels, curry)
	metric = m.newMetric(lvs...)
	m.add(hash, metricWithLabelValues{values: lvs, metric: metric})
	return unwrapTTLMetric(metric)
}

// getMetricWithHashAndLabelValues gets a metric while handling possible
// collisions in the hash space. Must be called while holding the read mutex.
func (m *metricMap) getMetricWithHashAndLabelValues(
	h uint64, lvs []string, curry []curriedLabelValue,
) (Metric, bool) {
	metrics, ok := m.metrics[h]
	if ok {
		if i := findMetricWithLabelValues(metrics, lvs, curry); i < len(metrics) {
			return metrics[i].metric, true
		}
	}
	return nil, false
}

// getMetricWithHashAndLabels gets a metric while handling possible collisions in
// the hash space. Must be called while holding read mutex.
func (m *metricMap) getMetricWithHashAndLabels(
	h uint64, labels Labels, curry []curriedLabelValue,
) (Metric, bool) {
	metrics, ok := m.metrics[h]
	if ok {
		if i := findMetricWithLabels(m.desc, metrics, labels, curry); i < len(metrics) {
			return metrics[i].metric, true
		}
	}
	return nil, false
}

// findMetricWithLabelValues returns the index of the matching metric or
// len(metrics) if not found.
func findMetricWithLabelValues(
	metrics []metricWithLabelValues, lvs []string, curry []curriedLabelValue,
) int {
	for i, metric := range metrics {
		if matchLabelValues(metric.values, lvs, curry) {
			return i
		}
	}
	return len(metrics)
}

// findMetricWithLabels returns the index of the matching metric or len(metrics)
// if not found.
func findMetricWithLabels(
	desc *Desc, metrics []metricWithLabelValues, labels Labels, curry []curriedLabelValue,
) int {
	for i, metric := range metrics {
		if matchLabels(desc, metric.values, labels, curry) {
			return i
		}
	}
	return len(metrics)
}

func matchLabelValues(values, lvs []string, curry []curriedLabelValue) bool {
	if len(values) != len(lvs)+len(curry) {
		return false
	}
	var iLVs, iCurry int
	for i, v := range values {
		if iCurry < len(curry) && curry[iCurry].index == i {
			if v != curry[iCurry].value {
				return false
			}
			iCurry++
			continue
		}
		if v != lvs[iLVs] {
			return false
		}
		iLVs++
	}
	return true
}

func matchLabels(desc *Desc, values []string, labels Labels, curry []curriedLabelValue) bool {
	if len(values) != len(labels)+len(curry) {
		return false
	}
	iCurry := 0
	for i, k := range desc.variableLabels.names {
		if iCurry < len(curry) && curry[iCurry].index == i {
			if values[i] != curry[iCurry].value {
				return false
			}
			iCurry++
			continue
		}
		if values[i] != labels[k] {
			return false
		}
	}
	return true
}

func extractLabelValues(desc *Desc, labels Labels, curry []curriedLabelValue) []string {
	labelValues := make([]string, len(labels)+len(curry))
	iCurry := 0
	for i, k := range desc.variableLabels.names {
		if iCurry < len(curry) && curry[iCurry].index == i {
			labelValues[i] = curry[iCurry].value
			iCurry++
			continue
		}
		labelValues[i] = labels[k]
	}
	return labelValues
}

func inlineLabelValues(lvs []string, curry []curriedLabelValue) []string {
	labelValues := make([]string, len(lvs)+len(curry))
	var iCurry, iLVs int
	for i := range labelValues {
		if iCurry < len(curry) && curry[iCurry].index == i {
			labelValues[i] = curry[iCurry].value
			iCurry++
			continue
		}
		labelValues[i] = lvs[iLVs]
		iLVs++
	}
	return labelValues
}

var labelsPool = &sync.Pool{
	New: func() any {
		return make(Labels)
	},
}

func constrainLabels(desc *Desc, labels Labels) (Labels, func()) {
	if len(desc.variableLabels.labelConstraints) == 0 {
		// Fast path when there's no constraints
		return labels, func() {}
	}

	constrainedLabels := labelsPool.Get().(Labels)
	for l, v := range labels {
		constrainedLabels[l] = desc.variableLabels.constrain(l, v)
	}

	return constrainedLabels, func() {
		for k := range constrainedLabels {
			delete(constrainedLabels, k)
		}
		labelsPool.Put(constrainedLabels)
	}
}

func constrainLabelValues(desc *Desc, lvs []string, curry []curriedLabelValue) []string {
	if len(desc.variableLabels.labelConstraints) == 0 {
		// Fast path when there's no constraints
		return lvs
	}

	if len(lvs)+len(curry) != len(desc.variableLabels.names) {
		// Constraining would index lvs out of range on a curried vector. The
		// wrong number of values is reported by the caller's validation.
		return lvs
	}

	constrainedValues := make([]string, len(lvs))
	var iCurry, iLVs int
	for i, name := range desc.variableLabels.names {
		if iCurry < len(curry) && curry[iCurry].index == i {
			iCurry++
			continue
		}

		constrainedValues[iLVs] = desc.variableLabels.constrain(name, lvs[iLVs])
		iLVs++
	}
	return constrainedValues
}
