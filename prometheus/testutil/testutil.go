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

// Package testutil provides helpers to test code using the prometheus package
// of client_golang.
//
// While writing unit tests to verify correct instrumentation of your code, it's
// a common mistake to mostly test the instrumentation library instead of your
// own code. Rather than verifying that a prometheus.Counter's value has changed
// as expected or that it shows up in the exposition after registration, it is
// in general more robust and more faithful to the concept of unit tests to use
// mock implementations of the prometheus.Counter and prometheus.Registerer
// interfaces that simply assert that the Add or Register methods have been
// called with the expected arguments. However, this might be overkill in simple
// scenarios. The ToFloat64 function is provided for simple inspection of a
// single-value metric, but it has to be used with caution.
//
// End-to-end tests to verify all or larger parts of the metrics exposition can
// be implemented with the CollectAndCompare or GatherAndCompare functions. The
// most appropriate use is not so much testing instrumentation of your code, but
// testing custom prometheus.Collector implementations and in particular whole
// exporters, i.e. programs that retrieve telemetry data from a 3rd party source
// and convert it into Prometheus metrics. CollectAndFormat and GatherAndFormat
// return the same exposition bytes when you need to inspect a subset without a
// full expected fixture.
//
// In a similar pattern, CollectAndLint and GatherAndLint can be used to detect
// metrics that have issues with their name, type, or metadata without being
// necessarily invalid, e.g. a counter with a name missing the “_total” suffix.
package testutil

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"

	"github.com/kylelemons/godebug/diff"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/internal"
)

// ToFloat64 collects all Metrics from the provided Collector. It expects that
// this results in exactly one Metric being collected, which must be a Gauge,
// Counter, or Untyped. In all other cases, ToFloat64 panics. ToFloat64 returns
// the value of the collected Metric.
//
// The Collector provided is typically a simple instance of Gauge or Counter, or
// – less commonly – a GaugeVec or CounterVec with exactly one element. But any
// Collector fulfilling the prerequisites described above will do.
//
// Use this function with caution. It is computationally very expensive and thus
// not suited at all to read values from Metrics in regular code. This is really
// only for testing purposes, and even for testing, other approaches are often
// more appropriate (see this package's documentation).
//
// A clear anti-pattern would be to use a metric type from the prometheus
// package to track values that are also needed for something else than the
// exposition of Prometheus metrics. For example, you would like to track the
// number of items in a queue because your code should reject queuing further
// items if a certain limit is reached. It is tempting to track the number of
// items in a prometheus.Gauge, as it is then easily available as a metric for
// exposition, too. However, then you would need to call ToFloat64 in your
// regular code, potentially quite often. The recommended way is to track the
// number of items conventionally (in the way you would have done it without
// considering Prometheus metrics) and then expose the number with a
// prometheus.GaugeFunc.
func ToFloat64(c prometheus.Collector) float64 {
	var (
		m      prometheus.Metric
		mCount int
		mChan  = make(chan prometheus.Metric)
		done   = make(chan struct{})
	)

	go func() {
		for m = range mChan {
			mCount++
		}
		close(done)
	}()

	c.Collect(mChan)
	close(mChan)
	<-done

	if mCount != 1 {
		panic(fmt.Errorf("collected %d metrics instead of exactly 1", mCount))
	}

	pb := &dto.Metric{}
	if err := m.Write(pb); err != nil {
		panic(fmt.Errorf("error happened while collecting metrics: %w", err))
	}
	if pb.Gauge != nil {
		return pb.Gauge.GetValue()
	}
	if pb.Counter != nil {
		return pb.Counter.GetValue()
	}
	if pb.Untyped != nil {
		return pb.Untyped.GetValue()
	}
	panic(fmt.Errorf("collected a non-gauge/counter/untyped metric: %s", pb))
}

// CollectAndCount registers the provided Collector with a newly created
// pedantic Registry. It then calls GatherAndCount with that Registry and with
// the provided metricNames. In the unlikely case that the registration or the
// gathering fails, this function panics. (This is inconsistent with the other
// CollectAnd… functions in this package and has historical reasons. Changing
// the function signature would be a breaking change and will therefore only
// happen with the next major version bump.)
func CollectAndCount(c prometheus.Collector, metricNames ...string) int {
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		panic(fmt.Errorf("registering collector failed: %w", err))
	}
	result, err := GatherAndCount(reg, metricNames...)
	if err != nil {
		panic(err)
	}
	return result
}

// GatherAndCount gathers all metrics from the provided Gatherer and counts
// them. It returns the number of metric children in all gathered metric
// families together. If any metricNames are provided, only metrics with those
// names are counted.
func GatherAndCount(g prometheus.Gatherer, metricNames ...string) (int, error) {
	got, err := g.Gather()
	if err != nil {
		return 0, fmt.Errorf("gathering metrics failed: %w", err)
	}
	if metricNames != nil {
		got = filterMetrics(got, metricNames)
	}

	result := 0
	for _, mf := range got {
		result += len(mf.GetMetric())
	}
	return result, nil
}

// ScrapeAndCompare calls a remote exporter's endpoint which is expected to return some metrics in
// plain text format. Then it compares it with the results that the `expected` would return.
// If the `metricNames` is not empty it would filter the comparison only to the given metric names.
//
// NOTE: Be mindful of accidental discrepancies between expected and metricNames; metricNames filter
// both expected and scraped metrics. See https://github.com/prometheus/client_golang/issues/1351.
func ScrapeAndCompare(url string, expected io.Reader, metricNames ...string) error {
	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("scraping metrics failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the scraping target returned a status code other than 200: %d",
			resp.StatusCode)
	}

	scraped, err := convertReaderToMetricFamily(resp.Body)
	if err != nil {
		return err
	}

	wanted, err := convertReaderToMetricFamily(expected)
	if err != nil {
		return err
	}

	return compareMetricFamilies(scraped, wanted, metricNames...)
}

// CompareOption allows configuring metric comparison behavior.
type CompareOption func(*compareOptions)

type compareOptions struct {
	metricNames              []string
	filterMetricNames        bool
	format                   expfmt.Format
	ignoreExemplarTimestamps bool
}

// WithMetricNames configures comparison to only consider metrics with the given names.
func WithMetricNames(metricNames ...string) CompareOption {
	return func(o *compareOptions) {
		o.filterMetricNames = true
		o.metricNames = append(o.metricNames, metricNames...)
	}
}

// WithFormat configures the exposition format used to parse the expected output
// and format the compared metric families (e.g. OpenMetrics for exemplar testing).
func WithFormat(format expfmt.Format) CompareOption {
	return func(o *compareOptions) {
		o.format = format
	}
}

// WithIgnoreExemplarTimestamps configures comparison to ignore timestamps on exemplars.
func WithIgnoreExemplarTimestamps() CompareOption {
	return func(o *compareOptions) {
		o.ignoreExemplarTimestamps = true
	}
}

// CollectAndCompareWithOptions collects all metrics from the provided Collector and compares
// it to an expected output read from the provided Reader, configured with CompareOption(s).
func CollectAndCompareWithOptions(c prometheus.Collector, expected io.Reader, opts ...CompareOption) error {
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		return fmt.Errorf("registering collector failed: %w", err)
	}
	return GatherAndCompareWithOptions(reg, expected, opts...)
}

// CollectAndCompare collects the metrics identified by `metricNames` and compares them in the Prometheus text
// exposition format to the data read from expected.
//
// NOTE: Be mindful of accidental discrepancies between expected and metricNames; metricNames filter
// both expected and collected metrics. See https://github.com/prometheus/client_golang/issues/1351.
func CollectAndCompare(c prometheus.Collector, expected io.Reader, metricNames ...string) error {
	var opts []CompareOption
	if metricNames != nil {
		opts = append(opts, WithMetricNames(metricNames...))
	}
	return CollectAndCompareWithOptions(c, expected, opts...)
}

// GatherAndCompareWithOptions gathers all metrics from the provided Gatherer and compares
// it to an expected output read from the provided Reader, configured with CompareOption(s).
func GatherAndCompareWithOptions(g prometheus.Gatherer, expected io.Reader, opts ...CompareOption) error {
	return TransactionalGatherAndCompareWithOptions(prometheus.ToTransactionalGatherer(g), expected, opts...)
}

// GatherAndCompare gathers all metrics from the provided Gatherer and compares
// it to an expected output read from the provided Reader in the Prometheus text
// exposition format. If any metricNames are provided, only metrics with those
// names are compared.
//
// NOTE: Be mindful of accidental discrepancies between expected and metricNames; metricNames filter
// both expected and gathered metrics. See https://github.com/prometheus/client_golang/issues/1351.
func GatherAndCompare(g prometheus.Gatherer, expected io.Reader, metricNames ...string) error {
	var opts []CompareOption
	if metricNames != nil {
		opts = append(opts, WithMetricNames(metricNames...))
	}
	return GatherAndCompareWithOptions(g, expected, opts...)
}

// TransactionalGatherAndCompareWithOptions gathers all metrics from the provided TransactionalGatherer
// and compares it to an expected output read from the provided Reader, configured with CompareOption(s).
func TransactionalGatherAndCompareWithOptions(g prometheus.TransactionalGatherer, expected io.Reader, opts ...CompareOption) error {
	var options compareOptions
	for _, opt := range opts {
		opt(&options)
	}
	if options.format != "" && options.format.FormatType() == expfmt.TypeUnknown {
		return fmt.Errorf("unsupported exposition format %q", options.format)
	}

	got, done, err := g.Gather()
	defer done()
	if err != nil {
		return fmt.Errorf("gathering metrics failed: %w", err)
	}

	wanted, err := convertReaderToMetricFamilyWithOptions(expected, options.format)
	if err != nil {
		return err
	}

	return compareMetricFamiliesWithOptions(got, wanted, options)
}

// TransactionalGatherAndCompare gathers all metrics from the provided Gatherer and compares
// it to an expected output read from the provided Reader in the Prometheus text
// exposition format. If any metricNames are provided, only metrics with those
// names are compared.
//
// NOTE: Be mindful of accidental discrepancies between expected and metricNames; metricNames filter
// both expected and gathered metrics. See https://github.com/prometheus/client_golang/issues/1351.
func TransactionalGatherAndCompare(g prometheus.TransactionalGatherer, expected io.Reader, metricNames ...string) error {
	var opts []CompareOption
	if metricNames != nil {
		opts = append(opts, WithMetricNames(metricNames...))
	}
	return TransactionalGatherAndCompareWithOptions(g, expected, opts...)
}

// CollectAndFormat collects the metrics identified by `metricNames` and returns them in the given format.
// If no metricNames are provided, all collected metrics are returned.
func CollectAndFormat(c prometheus.Collector, format expfmt.FormatType, metricNames ...string) ([]byte, error) {
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		return nil, fmt.Errorf("registering collector failed: %w", err)
	}
	return GatherAndFormat(reg, format, metricNames...)
}

// GatherAndFormat gathers metrics from the provided Gatherer, optionally
// filtered to metricNames, and returns them encoded in the given format.
//
// Unlike CollectAndFormat, this works with any Gatherer, so tests can inspect
// metrics that were registered elsewhere (for example prometheus.DefaultGatherer)
// without holding a reference to the Collector.
func GatherAndFormat(g prometheus.Gatherer, format expfmt.FormatType, metricNames ...string) ([]byte, error) {
	gotFiltered, err := g.Gather()
	if err != nil {
		return nil, fmt.Errorf("gathering metrics failed: %w", err)
	}

	if metricNames != nil {
		gotFiltered = filterMetrics(gotFiltered, metricNames)
	}

	var gotFormatted bytes.Buffer
	enc := expfmt.NewEncoder(&gotFormatted, expfmt.NewFormat(format))
	for _, mf := range gotFiltered {
		if err := enc.Encode(mf); err != nil {
			return nil, fmt.Errorf("encoding gathered metrics failed: %w", err)
		}
	}
	if closer, ok := enc.(expfmt.Closer); ok {
		if err := closer.Close(); err != nil {
			return nil, fmt.Errorf("finalizing gathered metrics failed: %w", err)
		}
	}

	return gotFormatted.Bytes(), nil
}

// convertReaderToMetricFamily would read from a io.Reader object and convert it to a slice of
// dto.MetricFamily.
func convertReaderToMetricFamily(reader io.Reader) ([]*dto.MetricFamily, error) {
	return convertReaderToMetricFamilyWithOptions(reader, "")
}

func convertReaderToMetricFamilyWithOptions(reader io.Reader, format expfmt.Format) ([]*dto.MetricFamily, error) {
	if format == "" || format.FormatType() == expfmt.TypeTextPlain {
		tp := expfmt.NewTextParser(model.UTF8Validation)
		notNormalized, err := tp.TextToMetricFamilies(reader)
		if err != nil {
			return nil, fmt.Errorf("converting reader to metric families failed: %w", err)
		}

		// The text protocol handles empty help fields inconsistently. When
		// encoding, any non-nil value, include the empty string, produces a
		// "# HELP" line. But when decoding, the help field is only set to a
		// non-nil value if the "# HELP" line contains a non-empty value.
		//
		// Because metrics in a registry always have non-nil help fields, populate
		// any nil help fields in the parsed metrics with the empty string so that
		// when we compare text encodings, the results are consistent.
		for _, metric := range notNormalized {
			if metric.Help == nil {
				metric.Help = new("")
			}
		}

		return internal.NormalizeMetricFamilies(notNormalized), nil
	}

	decoder := expfmt.NewDecoder(reader, format)
	byName := make(map[string]*dto.MetricFamily)
	for {
		var mf dto.MetricFamily
		err := decoder.Decode(&mf)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("converting reader to metric families failed: %w", err)
		}
		if existing, ok := byName[mf.GetName()]; ok {
			existing.Metric = append(existing.Metric, mf.Metric...)
		} else {
			byName[mf.GetName()] = &mf
		}
	}

	sortMetricFamilyLabels(byName)
	return internal.NormalizeMetricFamilies(byName), nil
}

// compareMetricFamilies would compare 2 slices of metric families, and optionally filters both of
// them to the `metricNames` provided.
func compareMetricFamilies(got, expected []*dto.MetricFamily, metricNames ...string) error {
	var opts compareOptions
	if metricNames != nil {
		opts.filterMetricNames = true
		opts.metricNames = metricNames
	}
	return compareMetricFamiliesWithOptions(got, expected, opts)
}

func compareMetricFamiliesWithOptions(got, expected []*dto.MetricFamily, options compareOptions) error {
	if options.filterMetricNames {
		got = filterMetrics(got, options.metricNames)
		expectedNames := options.metricNames
		if options.format != "" {
			scheme := options.format.ToEscapingScheme()
			expectedNames = make([]string, len(options.metricNames))
			for i, name := range options.metricNames {
				expectedNames[i] = model.EscapeName(name, scheme)
			}
		}
		expected = filterMetrics(expected, expectedNames)
	}

	return compareWithOptions(got, expected, options)
}

// compareWithOptions encodes both provided slices of metric families into the configured format,
// compares their string message, and returns an error if they do not match.
// The error contains the encoded text of both the desired and the actual result.
func compareWithOptions(got, want []*dto.MetricFamily, options compareOptions) error {
	if options.format != "" && options.format.FormatType() == expfmt.TypeUnknown {
		return fmt.Errorf("unsupported exposition format %q", options.format)
	}
	format := options.format
	if format == "" {
		format = expfmt.NewFormat(expfmt.TypeTextPlain).WithEscapingScheme(model.NoEscaping)
	}

	if options.ignoreExemplarTimestamps {
		got = stripExemplarTimestamps(got)
		want = stripExemplarTimestamps(want)
	}

	var gotBuf, wantBuf bytes.Buffer
	enc := expfmt.NewEncoder(&gotBuf, format)
	for _, mf := range got {
		if err := enc.Encode(mf); err != nil {
			return fmt.Errorf("encoding gathered metrics failed: %w", err)
		}
	}
	if closer, ok := enc.(expfmt.Closer); ok {
		if err := closer.Close(); err != nil {
			return fmt.Errorf("finalizing gathered metrics failed: %w", err)
		}
	}

	enc = expfmt.NewEncoder(&wantBuf, format)
	for _, mf := range want {
		if err := enc.Encode(mf); err != nil {
			return fmt.Errorf("encoding expected metrics failed: %w", err)
		}
	}
	if closer, ok := enc.(expfmt.Closer); ok {
		if err := closer.Close(); err != nil {
			return fmt.Errorf("finalizing expected metrics failed: %w", err)
		}
	}

	if diffErr := diff.Diff(gotBuf.String(), wantBuf.String()); diffErr != "" {
		return errors.New(diffErr)
	}
	if format.FormatType() == expfmt.TypeOpenMetrics {
		if err := compareOpenMetricsExemplars(got, want, format.ToEscapingScheme(), options.ignoreExemplarTimestamps); err != nil {
			return err
		}
	}
	return nil
}

func sortLabelPairs(labels []*dto.LabelPair) {
	slices.SortFunc(labels, func(a, b *dto.LabelPair) int {
		return cmp.Compare(a.GetName(), b.GetName())
	})
}

func sortMetricFamilyLabels(mfs map[string]*dto.MetricFamily) {
	for _, mf := range mfs {
		for _, m := range mf.Metric {
			sortLabelPairs(m.Label)
			if m.Counter != nil && m.Counter.Exemplar != nil {
				sortLabelPairs(m.Counter.Exemplar.Label)
			}
			if m.Histogram != nil {
				for _, b := range m.Histogram.Bucket {
					if b.Exemplar != nil {
						sortLabelPairs(b.Exemplar.Label)
					}
				}
				for _, e := range m.Histogram.Exemplars {
					if e != nil {
						sortLabelPairs(e.Label)
					}
				}
			}
		}
	}
}

func stripExemplarTimestamps(mfs []*dto.MetricFamily) []*dto.MetricFamily {
	cloned := make([]*dto.MetricFamily, 0, len(mfs))
	for _, mf := range mfs {
		if mf == nil {
			continue
		}
		mfCopy := proto.Clone(mf).(*dto.MetricFamily)
		for _, m := range mfCopy.Metric {
			if m.Counter != nil && m.Counter.Exemplar != nil {
				m.Counter.Exemplar.Timestamp = nil
			}
			if m.Histogram != nil {
				for _, b := range m.Histogram.Bucket {
					if b.Exemplar != nil {
						b.Exemplar.Timestamp = nil
					}
				}
				for _, e := range m.Histogram.Exemplars {
					if e != nil {
						e.Timestamp = nil
					}
				}
			}
		}
		cloned = append(cloned, mfCopy)
	}
	return cloned
}

// compareOpenMetricsExemplars verifies exemplar details that expfmt's OpenMetrics
// encoder drops or truncates in v0.73.0 (empty-label exemplars and nanosecond timestamps).
func compareOpenMetricsExemplars(got, want []*dto.MetricFamily, scheme model.EscapingScheme, ignoreTimestamps bool) error {
	indexByName := func(mfs []*dto.MetricFamily) map[string]*dto.MetricFamily {
		byName := make(map[string]*dto.MetricFamily, len(mfs))
		for _, mf := range mfs {
			if mf == nil || len(mf.Metric) == 0 {
				continue
			}
			escaped := proto.Clone(model.EscapeMetricFamily(mf, scheme)).(*dto.MetricFamily)
			name := escaped.GetName()
			if existing, ok := byName[name]; ok {
				existing.Metric = append(existing.Metric, escaped.Metric...)
			} else {
				byName[name] = escaped
			}
		}
		sortMetricFamilyLabels(byName)
		return byName
	}

	gotMap := indexByName(got)
	wantMap := indexByName(want)
	gotSorted := internal.NormalizeMetricFamilies(gotMap)
	wantSorted := internal.NormalizeMetricFamilies(wantMap)
	if len(gotSorted) != len(wantSorted) {
		return fmt.Errorf("metric family count mismatch: got %d, want %d", len(gotSorted), len(wantSorted))
	}
	for i := range gotSorted {
		gmf, wmf := gotSorted[i], wantSorted[i]
		if len(gmf.Metric) != len(wmf.Metric) {
			return fmt.Errorf("metric count mismatch for %q: got %d, want %d", gmf.GetName(), len(gmf.Metric), len(wmf.Metric))
		}
		for j := range gmf.Metric {
			gm, wm := gmf.Metric[j], wmf.Metric[j]
			if gm.Counter != nil && wm.Counter != nil {
				if err := compareExemplar(gmf.GetName(), "counter", gm.Counter.Exemplar, wm.Counter.Exemplar, ignoreTimestamps); err != nil {
					return err
				}
			}
			if gm.Histogram != nil && wm.Histogram != nil {
				gotBuckets := make(map[float64]*dto.Exemplar, len(gm.Histogram.Bucket))
				wantBuckets := make(map[float64]*dto.Exemplar, len(wm.Histogram.Bucket))
				boundsMap := make(map[float64]struct{})
				for _, b := range gm.Histogram.Bucket {
					if b.Exemplar != nil {
						gotBuckets[b.GetUpperBound()] = b.Exemplar
						boundsMap[b.GetUpperBound()] = struct{}{}
					}
				}
				for _, b := range wm.Histogram.Bucket {
					if b.Exemplar != nil {
						wantBuckets[b.GetUpperBound()] = b.Exemplar
						boundsMap[b.GetUpperBound()] = struct{}{}
					}
				}
				bounds := make([]float64, 0, len(boundsMap))
				for ub := range boundsMap {
					bounds = append(bounds, ub)
				}
				slices.Sort(bounds)
				for _, ub := range bounds {
					if err := compareExemplar(gmf.GetName(), fmt.Sprintf("bucket(le=%g)", ub), gotBuckets[ub], wantBuckets[ub], ignoreTimestamps); err != nil {
						return err
					}
				}
				// Native histogram exemplars cannot be represented in
				// OpenMetrics 1.0 text, so an empty expected list means
				// "not specified" rather than "none expected".
				if len(wm.Histogram.Exemplars) > 0 {
					if len(gm.Histogram.Exemplars) != len(wm.Histogram.Exemplars) {
						return fmt.Errorf("native histogram exemplar count mismatch for %q: got %d, want %d", gmf.GetName(), len(gm.Histogram.Exemplars), len(wm.Histogram.Exemplars))
					}
					for k := range gm.Histogram.Exemplars {
						if err := compareExemplar(gmf.GetName(), fmt.Sprintf("native[%d]", k), gm.Histogram.Exemplars[k], wm.Histogram.Exemplars[k], ignoreTimestamps); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

func compareExemplar(metricName, loc string, got, want *dto.Exemplar, ignoreTimestamps bool) error {
	if got == nil && want == nil {
		return nil
	}
	if got == nil || want == nil {
		return fmt.Errorf("exemplar presence mismatch for %s %s: got %v, want %v", metricName, loc, got != nil, want != nil)
	}
	if gotVal, wantVal := got.GetValue(), want.GetValue(); gotVal != wantVal && !(math.IsNaN(gotVal) && math.IsNaN(wantVal)) {
		return fmt.Errorf("exemplar value mismatch for %s %s: got %v, want %v", metricName, loc, gotVal, wantVal)
	}
	if len(got.Label) != len(want.Label) {
		return fmt.Errorf("exemplar label count mismatch for %s %s: got %d, want %d", metricName, loc, len(got.Label), len(want.Label))
	}
	for i := range got.Label {
		if got.Label[i].GetName() != want.Label[i].GetName() || got.Label[i].GetValue() != want.Label[i].GetValue() {
			return fmt.Errorf("exemplar label mismatch for %s %s: got %s=%q, want %s=%q", metricName, loc, got.Label[i].GetName(), got.Label[i].GetValue(), want.Label[i].GetName(), want.Label[i].GetValue())
		}
	}
	if !ignoreTimestamps && !timestampsEqual(got.Timestamp, want.Timestamp) {
		return fmt.Errorf("exemplar timestamp mismatch for %s %s: got %v, want %v", metricName, loc, got.Timestamp, want.Timestamp)
	}
	return nil
}

func timestampsEqual(a, b *timestamppb.Timestamp) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.GetSeconds() == b.GetSeconds() && a.GetNanos() == b.GetNanos()
}

func filterMetrics(metrics []*dto.MetricFamily, names []string) []*dto.MetricFamily {
	var filtered []*dto.MetricFamily
	for _, m := range metrics {
		if slices.Contains(names, m.GetName()) {
			filtered = append(filtered, m)
		}
	}
	return filtered
}
