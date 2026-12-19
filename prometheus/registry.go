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
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus/internal"

	"github.com/cespare/xxhash/v2"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

const (
	// Capacity for the channel to collect metrics and descriptors.
	capMetricChan = 1000
	capDescChan   = 10
)

var xxhashPool = sync.Pool{
	New: func() any {
		return xxhash.New()
	},
}

// metricHashesPool holds the maps of metric hashes used for the duplicate
// check. The map never leaves a Gather call, so it can be cleared and reused.
var metricHashesPool sync.Pool

// getMetricHashes returns an empty map of metric hashes, which the caller
// returns with putMetricHashes. sizeHint is used if the pool is empty.
func getMetricHashes(sizeHint int) map[uint64]struct{} {
	if m, ok := metricHashesPool.Get().(map[uint64]struct{}); ok {
		return m
	}
	return make(map[uint64]struct{}, sizeHint)
}

func putMetricHashes(m map[uint64]struct{}) {
	clear(m)
	metricHashesPool.Put(m)
}

// Registry.Gather returns its dto.Metric to the caller, so they can't be
// reused, but allocating them in chunks saves one allocation per metric. A
// caller that keeps a single metric keeps its whole chunk alive, so chunks
// hold at most maxMetricChunk metrics. They are sized by the number of
// metrics the previous Gather returned, so a small registry doesn't allocate
// more than it needs.
const (
	minMetricChunk = 8
	maxMetricChunk = 128
)

// metricAllocator hands out the dto.Metric of one Gather call.
type metricAllocator struct {
	chunk []dto.Metric
	// expected is the number of metrics the Gather call is expected to
	// return; it counts down as metrics are handed out.
	expected int
}

func (a *metricAllocator) next() *dto.Metric {
	if len(a.chunk) == 0 {
		a.chunk = make([]dto.Metric, min(max(a.expected, minMetricChunk), maxMetricChunk))
	}
	a.expected--
	m := &a.chunk[0]
	a.chunk = a.chunk[1:]
	return m
}

// DefaultRegisterer and DefaultGatherer are the implementations of the
// Registerer and Gatherer interface a number of convenience functions in this
// package act on. Initially, both variables point to the same Registry, which
// has a process collector (currently on Linux only, see NewProcessCollector)
// and a Go collector (see NewGoCollector, in particular the note about
// stop-the-world implication with Go versions older than 1.9) already
// registered. This approach to keep default instances as global state mirrors
// the approach of other packages in the Go standard library. Note that there
// are caveats. Change the variables with caution and only if you understand the
// consequences. Users who want to avoid global state altogether should not use
// the convenience functions and act on custom instances instead.
var (
	defaultRegistry              = NewRegistry()
	DefaultRegisterer Registerer = defaultRegistry
	DefaultGatherer   Gatherer   = defaultRegistry
)

func init() {
	MustRegister(NewProcessCollector(ProcessCollectorOpts{}))
	MustRegister(NewGoCollector())
}

// NewRegistry creates a new vanilla Registry without any Collectors
// pre-registered.
func NewRegistry() *Registry {
	return &Registry{
		collectorsByID:      map[uint64]Collector{},
		expiredCleanersByID: map[uint64]ExpiredCleaner{},
		descIDs:             map[uint64]struct{}{},
		dimHashesByName:     map[string]uint64{},
	}
}

// NewPedanticRegistry returns a registry that checks during collection if each
// collected Metric is consistent with its reported Desc, and if the Desc has
// actually been registered with the registry. Unchecked Collectors (those whose
// Describe method does not yield any descriptors) are excluded from the check.
//
// Usually, a Registry will be happy as long as the union of all collected
// Metrics is consistent and valid even if some metrics are not consistent with
// their own Desc or a Desc provided by their registered Collector. Well-behaved
// Collectors and Metrics will only provide consistent Descs. This Registry is
// useful to test the implementation of Collectors and Metrics.
func NewPedanticRegistry() *Registry {
	r := NewRegistry()
	r.pedanticChecksEnabled = true
	return r
}

// Registerer is the interface for the part of a registry in charge of
// registering and unregistering. Users of custom registries should use
// Registerer as type for registration purposes (rather than the Registry type
// directly). In that way, they are free to use custom Registerer implementation
// (e.g. for testing purposes).
//
// A Registerer is typically shared as a global object. Therefore, all its
// methods must be safe to call concurrently from multiple goroutines, and
// custom implementations are expected to uphold that.
type Registerer interface {
	// Register registers a new Collector to be included in metrics
	// collection. It returns an error if the descriptors provided by the
	// Collector are invalid or if they — in combination with descriptors of
	// already registered Collectors — do not fulfill the consistency and
	// uniqueness criteria described in the documentation of metric.Desc.
	//
	// If the provided Collector is equal to a Collector already registered
	// (which includes the case of re-registering the same Collector), the
	// returned error is an instance of AlreadyRegisteredError, which
	// contains the previously registered Collector.
	//
	// A Collector whose Describe method does not yield any Desc is treated
	// as unchecked. Registration will always succeed. No check for
	// re-registering (see previous paragraph) is performed. Thus, the
	// caller is responsible for not double-registering the same unchecked
	// Collector, and for providing a Collector that will not cause
	// inconsistent metrics on collection. (This would lead to scrape
	// errors.)
	Register(Collector) error
	// MustRegister works like Register but registers any number of
	// Collectors and panics upon the first registration that causes an
	// error.
	MustRegister(...Collector)
	// Unregister unregisters the Collector that equals the Collector passed
	// in as an argument.  (Two Collectors are considered equal if their
	// Describe method yields the same set of descriptors.) The function
	// returns whether a Collector was unregistered. Note that an unchecked
	// Collector cannot be unregistered (as its Describe method does not
	// yield any descriptor).
	//
	// Note that even after unregistering, it will not be possible to
	// register a new Collector that is inconsistent with the unregistered
	// Collector, e.g. a Collector collecting metrics with the same name but
	// a different help string. The rationale here is that the same registry
	// instance must only collect consistent metrics throughout its
	// lifetime.
	Unregister(Collector) bool
}

// Gatherer is the interface for the part of a registry in charge of gathering
// the collected metrics into a number of MetricFamilies. The Gatherer interface
// comes with the same general implication as described for the Registerer
// interface. In particular, Gather must be safe to call concurrently from
// multiple goroutines.
type Gatherer interface {
	// Gather calls the Collect method of the registered Collectors and then
	// gathers the collected metrics into a lexicographically sorted slice
	// of uniquely named MetricFamily protobufs. Gather ensures that the
	// returned slice is valid and self-consistent so that it can be used
	// for valid exposition. As an exception to the strict consistency
	// requirements described for metric.Desc, Gather will tolerate
	// different sets of label names for metrics of the same metric family.
	//
	// Even if an error occurs, Gather attempts to gather as many metrics as
	// possible. Hence, if a non-nil error is returned, the returned
	// MetricFamily slice could be nil (in case of a fatal error that
	// prevented any meaningful metric collection) or contain a number of
	// MetricFamily protobufs, some of which might be incomplete, and some
	// might be missing altogether. The returned error (which might be a
	// MultiError) explains the details. Note that this is mostly useful for
	// debugging purposes. If the gathered protobufs are to be used for
	// exposition in actual monitoring, it is almost always better to not
	// expose an incomplete result and instead disregard the returned
	// MetricFamily protobufs in case the returned error is non-nil.
	Gather() ([]*dto.MetricFamily, error)
}

// GathererWithContext is an optional extension of Gatherer for implementations
// that can honor a context.Context while gathering. Callers that hold a
// Gatherer and a context should use GatherWithContext instead of asserting this
// interface themselves.
//
// Implementations must keep Gather and GatherWithContext equivalent for a
// context that is never done.
type GathererWithContext interface {
	Gatherer

	// GatherWithContext behaves like Gather. If ctx is done before the
	// gathering is complete, it stops early and returns ctx.Err() (or an
	// error that wraps it). Implementations may also use ctx to carry
	// request-scoped values to the code producing the metrics.
	//
	// The MetricFamily slice returned together with a context error should be
	// disregarded.
	GatherWithContext(ctx context.Context) ([]*dto.MetricFamily, error)
}

// GatherWithContext gathers from g with ctx if g implements
// GathererWithContext. Otherwise, it calls g.Gather and ctx is ignored, which
// includes not checking whether it is already done.
func GatherWithContext(ctx context.Context, g Gatherer) ([]*dto.MetricFamily, error) {
	if gc, ok := g.(GathererWithContext); ok {
		return gc.GatherWithContext(ctx)
	}
	return g.Gather()
}

// Register registers the provided Collector with the DefaultRegisterer.
//
// Register is a shortcut for DefaultRegisterer.Register(c). See there for more
// details.
func Register(c Collector) error {
	return DefaultRegisterer.Register(c)
}

// MustRegister registers the provided Collectors with the DefaultRegisterer and
// panics if any error occurs.
//
// MustRegister is a shortcut for DefaultRegisterer.MustRegister(cs...). See
// there for more details.
func MustRegister(cs ...Collector) {
	DefaultRegisterer.MustRegister(cs...)
}

// Unregister removes the registration of the provided Collector from the
// DefaultRegisterer.
//
// Unregister is a shortcut for DefaultRegisterer.Unregister(c). See there for
// more details.
func Unregister(c Collector) bool {
	return DefaultRegisterer.Unregister(c)
}

// GathererFunc turns a function into a Gatherer.
type GathererFunc func() ([]*dto.MetricFamily, error)

// Gather implements Gatherer.
func (gf GathererFunc) Gather() ([]*dto.MetricFamily, error) {
	return gf()
}

// AlreadyRegisteredError is returned by the Register method if the Collector to
// be registered has already been registered before, or a different Collector
// that collects the same metrics has been registered before. Registration fails
// in that case, but you can detect from the kind of error what has
// happened. The error contains fields for the existing Collector and the
// (rejected) new Collector that equals the existing one. This can be used to
// find out if an equal Collector has been registered before and switch over to
// using the old one, as demonstrated in the example.
type AlreadyRegisteredError struct {
	ExistingCollector, NewCollector Collector
}

func (err AlreadyRegisteredError) Error() string {
	return "duplicate metrics collector registration attempted"
}

// MultiError is a slice of errors implementing the error interface. It is used
// by a Gatherer to report multiple errors during MetricFamily gathering.
type MultiError []error

// SafeMultiError is a thread-safe wrapper around MultiError using a mutex.
type SafeMultiError struct {
	mu   sync.Mutex
	errs MultiError
}

// Appends the provided error to the contained MultiError in a thread-safe way.
func (s *SafeMultiError) Append(err error) {
	s.mu.Lock()
	s.errs.Append(err)
	s.mu.Unlock()
}

// Error formats the contained errors as a bullet point list, preceded by the
// total number of errors. Note that this results in a multi-line string.
func (errs MultiError) Error() string {
	if len(errs) == 0 {
		return ""
	}
	buf := &bytes.Buffer{}
	fmt.Fprintf(buf, "%d error(s) occurred:", len(errs))
	for _, err := range errs {
		fmt.Fprintf(buf, "\n* %s", err)
	}
	return buf.String()
}

// Append appends the provided error if it is not nil.
func (errs *MultiError) Append(err error) {
	if err != nil {
		*errs = append(*errs, err)
	}
}

// MaybeUnwrap returns nil if len(errs) is 0. It returns the first and only
// contained error as error if len(errs is 1). In all other cases, it returns
// the MultiError directly. This is helpful for returning a MultiError in a way
// that only uses the MultiError if needed.
func (errs MultiError) MaybeUnwrap() error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return errs
	}
}

// Registry registers Prometheus collectors, collects their metrics, and gathers
// them into MetricFamilies for exposition. It implements Registerer, Gatherer,
// and Collector. The zero value is not usable. Create instances with
// NewRegistry or NewPedanticRegistry.
//
// All methods of a Registry are safe for concurrent use by multiple goroutines.
//
// Registry implements Collector to allow it to be used for creating groups of
// metrics. See the Grouping example for how this can be done.
type Registry struct {
	mtx                   sync.RWMutex
	collectorsByID        map[uint64]Collector      // ID is a hash of the descIDs.
	expiredCleanersByID   map[uint64]ExpiredCleaner // ID is a hash of the descIDs.
	expiredCleaners       []ExpiredCleaner          // Immutable snapshot of expiredCleanersByID and uncheckedCollectors.
	descIDs               map[uint64]struct{}
	dimHashesByName       map[string]uint64
	uncheckedCollectors   []Collector
	pedanticChecksEnabled bool

	// lastMetricCount is the number of metrics gathered by the previous
	// Gather call. It is used to presize the map of metric hashes.
	lastMetricCount atomic.Int64
}

// Register implements Registerer.
func (r *Registry) Register(c Collector) error {
	var (
		descChan           = make(chan *Desc, capDescChan)
		newDescIDs         = map[uint64]struct{}{}
		newDimHashesByName = map[string]uint64{}
		collectorID        uint64 // All desc IDs XOR'd together.
		duplicateDescErr   error
	)
	go func() {
		c.Describe(descChan)
		close(descChan)
	}()
	r.mtx.Lock()
	defer func() {
		// Drain channel in case of premature return to not leak a goroutine.
		for range descChan {
			continue
		}
		r.mtx.Unlock()
	}()
	// Conduct various tests...
	for desc := range descChan {

		// Is the descriptor valid at all?
		if desc.err != nil {
			return fmt.Errorf("descriptor %s is invalid: %w", desc, desc.err)
		}

		// Is the descID unique?
		// (In other words: Is the fqName + constLabel combination unique?)
		if _, exists := r.descIDs[desc.id]; exists {
			duplicateDescErr = fmt.Errorf("descriptor %s already exists with the same fully-qualified name and const label values", desc)
		}
		// If it is not a duplicate desc in this collector, XOR it to
		// the collectorID.  (We allow duplicate descs within the same
		// collector, but their existence must be a no-op.)
		if _, exists := newDescIDs[desc.id]; !exists {
			newDescIDs[desc.id] = struct{}{}
			collectorID ^= desc.id
		}

		// Are all the label names and the help string consistent with
		// previous descriptors of the same name?
		// First check existing descriptors...
		if dimHash, exists := r.dimHashesByName[desc.fqName]; exists {
			if dimHash != desc.dimHash {
				return fmt.Errorf("a previously registered descriptor with the same fully-qualified name as %s has different label names or a different help string", desc)
			}
			continue
		}

		// ...then check the new descriptors already seen.
		if dimHash, exists := newDimHashesByName[desc.fqName]; exists {
			if dimHash != desc.dimHash {
				return fmt.Errorf("descriptors reported by collector have inconsistent label names or help strings for the same fully-qualified name, offender is %s", desc)
			}
			continue
		}
		newDimHashesByName[desc.fqName] = desc.dimHash
	}
	// A Collector yielding no Desc at all is considered unchecked.
	if len(newDescIDs) == 0 {
		r.uncheckedCollectors = append(r.uncheckedCollectors, c)
		if unwrapExpiredCleaner(c) != nil {
			r.updateExpiredCleaners()
		}
		return nil
	}
	if existing, exists := r.collectorsByID[collectorID]; exists {
		switch e := existing.(type) {
		case *wrappingCollector:
			return AlreadyRegisteredError{
				ExistingCollector: e.unwrapRecursively(),
				NewCollector:      c,
			}
		default:
			return AlreadyRegisteredError{
				ExistingCollector: e,
				NewCollector:      c,
			}
		}
	}
	// If the collectorID is new, but at least one of the descs existed
	// before, we are in trouble.
	if duplicateDescErr != nil {
		return duplicateDescErr
	}

	// Only after all tests have passed, actually register.
	r.collectorsByID[collectorID] = c
	for hash := range newDescIDs {
		r.descIDs[hash] = struct{}{}
	}
	maps.Copy(r.dimHashesByName, newDimHashesByName)
	if cleaner := unwrapExpiredCleaner(c); cleaner != nil {
		r.expiredCleanersByID[collectorID] = cleaner
		r.updateExpiredCleaners()
	}
	return nil
}

// Unregister implements Registerer.
func (r *Registry) Unregister(c Collector) bool {
	var (
		descChan    = make(chan *Desc, capDescChan)
		descIDs     = map[uint64]struct{}{}
		collectorID uint64 // All desc IDs XOR'd together.
	)
	go func() {
		c.Describe(descChan)
		close(descChan)
	}()
	for desc := range descChan {
		if _, exists := descIDs[desc.id]; !exists {
			collectorID ^= desc.id
			descIDs[desc.id] = struct{}{}
		}
	}

	r.mtx.RLock()
	if _, exists := r.collectorsByID[collectorID]; !exists {
		r.mtx.RUnlock()
		return false
	}
	r.mtx.RUnlock()

	r.mtx.Lock()
	defer r.mtx.Unlock()

	if _, exists := r.collectorsByID[collectorID]; !exists {
		return false
	}

	delete(r.collectorsByID, collectorID)
	if _, exists := r.expiredCleanersByID[collectorID]; exists {
		delete(r.expiredCleanersByID, collectorID)
		r.updateExpiredCleaners()
	}
	for id := range descIDs {
		delete(r.descIDs, id)
	}
	// dimHashesByName is left untouched as those must be consistent
	// throughout the lifetime of a program.
	return true
}

// updateExpiredCleaners rebuilds the immutable cleaner snapshot while holding
// the registry lock. CleanupExpired reads this snapshot before releasing the
// lock and invoking cleaner callbacks.
func (r *Registry) updateExpiredCleaners() {
	cleaners := make([]ExpiredCleaner, 0, len(r.expiredCleanersByID)+len(r.uncheckedCollectors))
	for _, cleaner := range r.expiredCleanersByID {
		cleaners = append(cleaners, cleaner)
	}
	for _, c := range r.uncheckedCollectors {
		if cleaner := unwrapExpiredCleaner(c); cleaner != nil {
			cleaners = append(cleaners, cleaner)
		}
	}
	r.expiredCleaners = cleaners
}

// MustRegister implements Registerer.
func (r *Registry) MustRegister(cs ...Collector) {
	for _, c := range cs {
		if err := r.Register(c); err != nil {
			panic(err)
		}
	}
}

// MustGather implements Gatherer.
// Wraps around Gather and panics if Gather fails for any reason.
func (r *Registry) MustGather() []*dto.MetricFamily {
	mfs, err := r.Gather()
	if err != nil {
		panic(err)
	}
	return mfs
}

// Gather implements Gatherer.
//
// Before Collect, Gather calls CleanupExpired on registered collectors that
// implement ExpiredCleaner, so expired Vec metrics can be reclaimed on scrape.
// This includes collectors registered through wrapping collectors and nested
// registries. Cleanup panics are recovered and reported as collection errors.
func (r *Registry) Gather() ([]*dto.MetricFamily, error) {
	return r.GatherWithContext(context.Background())
}

// GatherWithContext implements GathererWithContext. It behaves like Gather
// unless ctx is done.
//
// Collect has no context parameter, so a Collector that is already running
// cannot be interrupted. If ctx is done before all Collectors have finished,
// GatherWithContext does not start the Collectors that are still waiting,
// returns nil and ctx.Err() without waiting for the running ones, and discards
// whatever they still send. A running Collect that never returns therefore
// keeps its goroutine, as it would with Gather. The context is not passed on to
// the Collectors.
func (r *Registry) GatherWithContext(ctx context.Context) ([]*dto.MetricFamily, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.mtx.RLock()

	if len(r.collectorsByID) == 0 && len(r.uncheckedCollectors) == 0 {
		// Fast path.
		r.mtx.RUnlock()
		return nil, nil
	}

	xxh := xxhashPool.Get().(*xxhash.Digest)
	defer xxhashPool.Put(xxh)

	var (
		checkedMetricChan   = make(chan Metric, capMetricChan)
		uncheckedMetricChan = make(chan Metric, capMetricChan)
		lastMetricCount     = int(r.lastMetricCount.Load())
		metricHashes        = getMetricHashes(lastMetricCount)
		metrics             = metricAllocator{expected: lastMetricCount}
		wg                  sync.WaitGroup
		safeErrs            = &SafeMultiError{} // To collect errors in a threadsafe way
		registeredDescIDs   map[uint64]struct{} // Only used for pedantic checks
		skipped             atomic.Bool         // Set if a collector was not run because ctx is done
	)

	goroutineBudget := len(r.collectorsByID) + len(r.uncheckedCollectors)
	metricFamiliesByName := make(map[string]*dto.MetricFamily, len(r.dimHashesByName))
	checkedCollectors := make(chan Collector, len(r.collectorsByID))
	uncheckedCollectors := make(chan Collector, len(r.uncheckedCollectors))
	for _, collector := range r.collectorsByID {
		checkedCollectors <- collector
	}
	for _, collector := range r.uncheckedCollectors {
		uncheckedCollectors <- collector
	}
	// In case pedantic checks are enabled, we have to copy the map before
	// giving up the RLock.
	if r.pedanticChecksEnabled {
		registeredDescIDs = make(map[uint64]struct{}, len(r.descIDs))
		for id := range r.descIDs {
			registeredDescIDs[id] = struct{}{}
		}
	}
	r.mtx.RUnlock()

	defer putMetricHashes(metricHashes)

	wg.Add(goroutineBudget)

	collectWorker := func() {
		for {
			select {
			case collector := <-checkedCollectors:
				// Once ctx is done, run through the remaining
				// collectors without collecting so that wg
				// still reaches zero.
				if ctx.Err() == nil {
					safeErrs.Append(safeCollect(collector, checkedMetricChan))
				} else {
					skipped.Store(true)
				}
			case collector := <-uncheckedCollectors:
				if ctx.Err() == nil {
					safeErrs.Append(safeCollect(collector, uncheckedMetricChan))
				} else {
					skipped.Store(true)
				}
			default:
				return
			}
			wg.Done()
		}
	}

	// Start the first worker now to make sure at least one is running.
	go collectWorker()
	goroutineBudget--

	// Close checkedMetricChan and uncheckedMetricChan once all collectors
	// are collected.
	go func() {
		wg.Wait()
		close(checkedMetricChan)
		close(uncheckedMetricChan)
	}()

	// Drain both channels together in case of premature return. Collectors on
	// either channel must be able to finish before the channels can be closed.
	// If ctx is done, do not wait for them: drain in the background instead.
	var gatherErr error
	defer func(checked, unchecked <-chan Metric) {
		drain := func() {
			for checked != nil || unchecked != nil {
				select {
				case _, ok := <-checked:
					if !ok {
						checked = nil
					}
				case _, ok := <-unchecked:
					if !ok {
						unchecked = nil
					}
				}
			}
		}
		if gatherErr != nil {
			go drain()
			return
		}
		drain()
	}(checkedMetricChan, uncheckedMetricChan)

	// Copy the channel references so we can nil them out later to remove
	// them from the select statements below.
	cmc := checkedMetricChan
	umc := uncheckedMetricChan

	done := ctx.Done()
collect:
	for {
		select {
		case <-done:
			gatherErr = ctx.Err()
			break collect
		case metric, ok := <-cmc:
			if !ok {
				cmc = nil
				break
			}
			safeErrs.Append(processMetric(
				metric, metricFamiliesByName,
				metricHashes,
				registeredDescIDs,
				xxh,
				&metrics,
			))
		case metric, ok := <-umc:
			if !ok {
				umc = nil
				break
			}
			safeErrs.Append(processMetric(
				metric, metricFamiliesByName,
				metricHashes,
				nil,
				xxh,
				&metrics,
			))
		default:
			if goroutineBudget <= 0 || len(checkedCollectors)+len(uncheckedCollectors) == 0 {
				// All collectors are already being worked on or
				// we have already as many goroutines started as
				// there are collectors. Do the same as above,
				// just without the default.
				select {
				case <-done:
					gatherErr = ctx.Err()
					break collect
				case metric, ok := <-cmc:
					if !ok {
						cmc = nil
						break
					}
					safeErrs.Append(processMetric(
						metric, metricFamiliesByName,
						metricHashes,
						registeredDescIDs,
						xxh,
						&metrics,
					))
				case metric, ok := <-umc:
					if !ok {
						umc = nil
						break
					}
					safeErrs.Append(processMetric(
						metric, metricFamiliesByName,
						metricHashes,
						nil,
						xxh,
						&metrics,
					))
				}
				break
			}
			// Start more workers.
			go collectWorker()
			goroutineBudget--
			runtime.Gosched()
		}
		// Once both checkedMetricChan and uncheckedMetricChan are closed
		// and drained, the contraption above will nil out cmc and umc,
		// and then we can leave the collect loop here.
		if cmc == nil && umc == nil {
			break
		}
	}
	// Closed channels can win the select against ctx.Done(), so a gather
	// that skipped collectors must still report the cancellation.
	if gatherErr == nil && skipped.Load() {
		gatherErr = ctx.Err()
	}
	if gatherErr != nil {
		// The running workers skip the collectors that are still queued,
		// so wg reaches zero and the channels get closed and drained.
		return nil, gatherErr
	}

	r.lastMetricCount.Store(int64(len(metricHashes)))
	return internal.NormalizeMetricFamilies(metricFamiliesByName), safeErrs.errs.MaybeUnwrap()
}

// Describe implements Collector.
func (r *Registry) Describe(ch chan<- *Desc) {
	r.mtx.RLock()
	defer r.mtx.RUnlock()

	// Only report the checked Collectors; unchecked collectors don't report any
	// Desc.
	for _, c := range r.collectorsByID {
		c.Describe(ch)
	}
}

// Helper wrapper around Collector.Collect.
// It tries to collect from the channel, recovers on panic and
// if it has recovered from a panic, then it sends an InvalidMetric into
// the channel with an InvalidDesc, and an error that includes a stack trace.
func safeCollect(c Collector, ch chan<- Metric) (err error) {
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 64<<10) //	64 KB
			n := runtime.Stack(buf, false)
			err = fmt.Errorf("prometheus collector panic recovered: type=%T: error=%v\nstack trace=%s", c, r, buf[:n])
			ch <- NewInvalidMetric(NewInvalidDesc(err), err)
		}
	}()
	cleanupWrappedExpired(c)
	c.Collect(ch)

	return err
}

// Unwrap collectors before cleaning up expired metrics.
// When called by safeCollect, cleanup panics are recovered there.
func cleanupWrappedExpired(c Collector) int {
	if cleaner := unwrapExpiredCleaner(c); cleaner != nil {
		return cleaner.CleanupExpired()
	}
	return 0
}

// Unwrap collectors before checking for ExpiredCleaner.
func unwrapExpiredCleaner(c Collector) ExpiredCleaner {
	if wc, ok := c.(*wrappingCollector); ok {
		c = wc.unwrapRecursively()
	}
	cleaner, ok := c.(ExpiredCleaner)
	if !ok {
		return nil
	}
	if tc, ok := cleaner.(ttlChecker); ok && !tc.ttlEnabled() {
		return nil
	}
	return cleaner
}

// CleanupExpired calls CleanupExpired on registered collectors that implement
// ExpiredCleaner, including wrapped collectors and nested registries. It returns
// the total number of metrics removed. Gather calls this automatically on each
// registered collector; callers can also use this method without gathering metrics.
// It is safe to call concurrently with registration, collection, and cleanup.
// Unlike Gather, this method does not recover panics from collectors.
func (r *Registry) CleanupExpired() int {
	r.mtx.RLock()
	cleaners := r.expiredCleaners
	r.mtx.RUnlock()

	// Release the registry lock before invoking user-defined cleanup methods.
	var removed int
	for _, cleaner := range cleaners {
		removed += cleaner.CleanupExpired()
	}
	return removed
}

// Collect implements Collector.
func (r *Registry) Collect(ch chan<- Metric) {
	r.mtx.RLock()
	defer r.mtx.RUnlock()

	for _, c := range r.collectorsByID {
		c.Collect(ch)
	}
	for _, c := range r.uncheckedCollectors {
		c.Collect(ch)
	}
}

// WriteToTextfile calls Gather on the provided Gatherer, encodes the result in the
// Prometheus text format, and writes it to a temporary file. Upon success, the
// temporary file is renamed to the provided filename.
//
// This is intended for use with the textfile collector of the node exporter.
// Note that the node exporter expects the filename to be suffixed with ".prom".
func WriteToTextfile(filename string, g Gatherer) error {
	tmp, err := os.CreateTemp(filepath.Dir(filename), filepath.Base(filename))
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	mfs, err := g.Gather()
	if err != nil {
		_ = tmp.Close()
		return err
	}
	for _, mf := range mfs {
		if _, err := expfmt.MetricFamilyToText(tmp, mf); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filename)
}

// processMetric is an internal helper method only used by the Gather method.
func processMetric(
	metric Metric,
	metricFamiliesByName map[string]*dto.MetricFamily,
	metricHashes map[uint64]struct{},
	registeredDescIDs map[uint64]struct{},
	xxh *xxhash.Digest,
	metrics *metricAllocator,
) error {
	if metric == nil {
		return errors.New("collected nil metric")
	}
	desc := metric.Desc()
	// Wrapped metrics collected by an unchecked Collector can have an
	// invalid Desc.
	if desc.err != nil {
		return desc.err
	}
	dtoMetric := metrics.next()
	if err := metric.Write(dtoMetric); err != nil {
		return fmt.Errorf("error collecting metric %v: %w", desc, err)
	}
	metricFamily, ok := metricFamiliesByName[desc.fqName]
	if ok { // Existing name.
		if metricFamily.GetHelp() != desc.help {
			return fmt.Errorf(
				"collected metric %s %s has help %q but should have %q",
				desc.fqName, dtoMetric, desc.help, metricFamily.GetHelp(),
			)
		}
		// TODO(beorn7): Simplify switch once Desc has type.
		switch metricFamily.GetType() {
		case dto.MetricType_COUNTER:
			if dtoMetric.Counter == nil {
				return fmt.Errorf(
					"collected metric %s %s should be a Counter",
					desc.fqName, dtoMetric,
				)
			}
		case dto.MetricType_GAUGE:
			if dtoMetric.Gauge == nil {
				return fmt.Errorf(
					"collected metric %s %s should be a Gauge",
					desc.fqName, dtoMetric,
				)
			}
		case dto.MetricType_SUMMARY:
			if dtoMetric.Summary == nil {
				return fmt.Errorf(
					"collected metric %s %s should be a Summary",
					desc.fqName, dtoMetric,
				)
			}
		case dto.MetricType_UNTYPED:
			if dtoMetric.Untyped == nil {
				return fmt.Errorf(
					"collected metric %s %s should be Untyped",
					desc.fqName, dtoMetric,
				)
			}
		case dto.MetricType_HISTOGRAM:
			if dtoMetric.Histogram == nil {
				return fmt.Errorf(
					"collected metric %s %s should be a Histogram",
					desc.fqName, dtoMetric,
				)
			}
		default:
			panic("encountered MetricFamily with invalid type")
		}
	} else { // New name.
		metricFamily = &dto.MetricFamily{}
		metricFamily.Name = new(desc.fqName)
		metricFamily.Help = new(desc.help)
		if desc.unit != "" {
			metricFamily.Unit = new(desc.unit)
		}
		// TODO(beorn7): Simplify switch once Desc has type.
		switch {
		case dtoMetric.Gauge != nil:
			metricFamily.Type = dto.MetricType_GAUGE.Enum()
		case dtoMetric.Counter != nil:
			metricFamily.Type = dto.MetricType_COUNTER.Enum()
		case dtoMetric.Summary != nil:
			metricFamily.Type = dto.MetricType_SUMMARY.Enum()
		case dtoMetric.Untyped != nil:
			metricFamily.Type = dto.MetricType_UNTYPED.Enum()
		case dtoMetric.Histogram != nil:
			metricFamily.Type = dto.MetricType_HISTOGRAM.Enum()
		default:
			return fmt.Errorf("empty metric collected: %s", dtoMetric)
		}
		if err := checkSuffixCollisions(metricFamily, metricFamiliesByName); err != nil {
			return err
		}
		metricFamiliesByName[desc.fqName] = metricFamily
	}
	if err := checkMetricConsistency(metricFamily, dtoMetric, metricHashes, xxh); err != nil {
		return err
	}
	if registeredDescIDs != nil {
		// Is the desc registered at all?
		if _, exist := registeredDescIDs[desc.id]; !exist {
			return fmt.Errorf(
				"collected metric %s %s with unregistered descriptor %s",
				metricFamily.GetName(), dtoMetric, desc,
			)
		}
		if err := checkDescConsistency(metricFamily, dtoMetric, desc); err != nil {
			return err
		}
	}
	metricFamily.Metric = append(metricFamily.Metric, dtoMetric)
	return nil
}

// Gatherers is a slice of Gatherer instances that implements the Gatherer
// interface itself. Its Gather method calls Gather on all Gatherers in the
// slice in order and returns the merged results. Errors returned from the
// Gather calls are all returned in a flattened MultiError. Duplicate and
// inconsistent Metrics are skipped (first occurrence in slice order wins) and
// reported in the returned error.
//
// Gatherers can be used to merge the Gather results from multiple
// Registries. It also provides a way to directly inject existing MetricFamily
// protobufs into the gathering by creating a custom Gatherer with a Gather
// method that simply returns the existing MetricFamily protobufs. Note that no
// registration is involved (in contrast to Collector registration), so
// obviously registration-time checks cannot happen. Any inconsistencies between
// the gathered MetricFamilies are reported as errors by the Gather method, and
// inconsistent Metrics are dropped. Invalid parts of the MetricFamilies
// (e.g. syntactically invalid metric or label names) will go undetected.
type Gatherers []Gatherer

// Gather implements Gatherer. It calls Gather on every member, also on those
// that implement GathererWithContext.
func (gs Gatherers) Gather() ([]*dto.MetricFamily, error) {
	return gs.gather(context.Background(), false)
}

// GatherWithContext implements GathererWithContext. It behaves like Gather,
// but calls GatherWithContext with ctx on the members that implement
// GathererWithContext and Gather on the others. If ctx is done, it stops before
// the next member and returns nil and ctx.Err(), whatever the members have
// reported so far.
func (gs Gatherers) GatherWithContext(ctx context.Context) ([]*dto.MetricFamily, error) {
	return gs.gather(ctx, true)
}

// gather implements Gather and GatherWithContext. If withCtx is false, it calls
// Gather on all members and ignores ctx.
func (gs Gatherers) gather(ctx context.Context, withCtx bool) ([]*dto.MetricFamily, error) {
	var (
		metricFamiliesByName = map[string]*dto.MetricFamily{}
		errs                 MultiError // The collected errors to return in the end.
		mfsByGatherer        = make([][]*dto.MetricFamily, len(gs))
		errsByGatherer       = make([]error, len(gs))
		metricCount          int
	)

	xxh := xxhashPool.Get().(*xxhash.Digest)
	defer xxhashPool.Put(xxh)

	// Gather from all Gatherers first, so that the map of metric hashes can
	// be presized with the total number of metrics.
	for i, g := range gs {
		if !withCtx {
			mfsByGatherer[i], errsByGatherer[i] = g.Gather()
		} else {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			mfsByGatherer[i], errsByGatherer[i] = GatherWithContext(ctx, g)
		}
		for _, mf := range mfsByGatherer[i] {
			metricCount += len(mf.Metric)
		}
	}
	if withCtx {
		// The last member may have been the one that ran into ctx.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	metricHashes := getMetricHashes(metricCount)
	defer putMetricHashes(metricHashes)

	for i, mfs := range mfsByGatherer {
		if err := errsByGatherer[i]; err != nil {
			multiErr := MultiError{}
			if errors.As(err, &multiErr) {
				for _, err := range multiErr {
					errs = append(errs, fmt.Errorf("[from Gatherer #%d] %w", i+1, err))
				}
			} else {
				errs = append(errs, fmt.Errorf("[from Gatherer #%d] %w", i+1, err))
			}
		}
		for _, mf := range mfs {
			existingMF, exists := metricFamiliesByName[mf.GetName()]
			if exists {
				if existingMF.GetHelp() != mf.GetHelp() {
					errs = append(errs, fmt.Errorf(
						"gathered metric family %s has help %q but should have %q",
						mf.GetName(), mf.GetHelp(), existingMF.GetHelp(),
					))
					continue
				}
				if existingMF.GetType() != mf.GetType() {
					errs = append(errs, fmt.Errorf(
						"gathered metric family %s has type %s but should have %s",
						mf.GetName(), mf.GetType(), existingMF.GetType(),
					))
					continue
				}
			} else {
				existingMF = &dto.MetricFamily{}
				existingMF.Name = mf.Name
				existingMF.Help = mf.Help
				existingMF.Type = mf.Type
				existingMF.Unit = mf.Unit
				if err := checkSuffixCollisions(existingMF, metricFamiliesByName); err != nil {
					errs = append(errs, err)
					continue
				}
				metricFamiliesByName[mf.GetName()] = existingMF
			}
			for _, m := range mf.Metric {
				if err := checkMetricConsistency(existingMF, m, metricHashes, xxh); err != nil {
					errs = append(errs, err)
					continue
				}
				existingMF.Metric = append(existingMF.Metric, m)
			}
		}
	}
	return internal.NormalizeMetricFamilies(metricFamiliesByName), errs.MaybeUnwrap()
}

// checkSuffixCollisions checks for collisions with the “magic” suffixes the
// Prometheus text format and the internal metric representation of the
// Prometheus server add while flattening Summaries and Histograms.
func checkSuffixCollisions(mf *dto.MetricFamily, mfs map[string]*dto.MetricFamily) error {
	var (
		newName              = mf.GetName()
		newType              = mf.GetType()
		newNameWithoutSuffix = ""
	)
	switch {
	case strings.HasSuffix(newName, "_count"):
		newNameWithoutSuffix = newName[:len(newName)-6]
	case strings.HasSuffix(newName, "_sum"):
		newNameWithoutSuffix = newName[:len(newName)-4]
	case strings.HasSuffix(newName, "_bucket"):
		newNameWithoutSuffix = newName[:len(newName)-7]
	}
	if newNameWithoutSuffix != "" {
		if existingMF, ok := mfs[newNameWithoutSuffix]; ok {
			switch existingMF.GetType() {
			case dto.MetricType_SUMMARY:
				if !strings.HasSuffix(newName, "_bucket") {
					return fmt.Errorf(
						"collected metric named %q collides with previously collected summary named %q",
						newName, newNameWithoutSuffix,
					)
				}
			case dto.MetricType_HISTOGRAM:
				return fmt.Errorf(
					"collected metric named %q collides with previously collected histogram named %q",
					newName, newNameWithoutSuffix,
				)
			}
		}
	}
	if newType == dto.MetricType_SUMMARY || newType == dto.MetricType_HISTOGRAM {
		if _, ok := mfs[newName+"_count"]; ok {
			return fmt.Errorf(
				"collected histogram or summary named %q collides with previously collected metric named %q",
				newName, newName+"_count",
			)
		}
		if _, ok := mfs[newName+"_sum"]; ok {
			return fmt.Errorf(
				"collected histogram or summary named %q collides with previously collected metric named %q",
				newName, newName+"_sum",
			)
		}
	}
	if newType == dto.MetricType_HISTOGRAM {
		if _, ok := mfs[newName+"_bucket"]; ok {
			return fmt.Errorf(
				"collected histogram named %q collides with previously collected metric named %q",
				newName, newName+"_bucket",
			)
		}
	}
	return nil
}

// checkMetricConsistency checks if the provided Metric is consistent with the
// provided MetricFamily. It also hashes the Metric labels and the MetricFamily
// name. If the resulting hash is already in the provided metricHashes, an error
// is returned. If not, it is added to metricHashes.
func checkMetricConsistency(
	metricFamily *dto.MetricFamily,
	dtoMetric *dto.Metric,
	metricHashes map[uint64]struct{},
	xxh *xxhash.Digest,
) error {
	name := metricFamily.GetName()

	// Type consistency with metric family.
	if metricFamily.GetType() == dto.MetricType_GAUGE && dtoMetric.Gauge == nil ||
		metricFamily.GetType() == dto.MetricType_COUNTER && dtoMetric.Counter == nil ||
		metricFamily.GetType() == dto.MetricType_SUMMARY && dtoMetric.Summary == nil ||
		metricFamily.GetType() == dto.MetricType_HISTOGRAM && dtoMetric.Histogram == nil ||
		metricFamily.GetType() == dto.MetricType_UNTYPED && dtoMetric.Untyped == nil {
		return fmt.Errorf(
			"collected metric %q { %s} is not a %s",
			name, dtoMetric, metricFamily.GetType(),
		)
	}

	// Make sure label pairs are sorted. We depend on it for the consistency
	// check below, in particular to detect duplicated label names, which are
	// only adjacent to each other in a sorted list.
	if !slices.IsSortedFunc(dtoMetric.Label, compareLabelPairNames) {
		// We cannot sort dtoMetric.Label in place as it is immutable by contract.
		copiedLabels := make([]*dto.LabelPair, len(dtoMetric.Label))
		copy(copiedLabels, dtoMetric.Label)
		sort.Sort(internal.LabelPairSorter(copiedLabels))
		dtoMetric.Label = copiedLabels
	}

	previousLabelName := ""
	for _, labelPair := range dtoMetric.GetLabel() {
		labelName := labelPair.GetName()
		if labelName == previousLabelName {
			return fmt.Errorf(
				"collected metric %q { %s} has two or more labels with the same name: %s",
				name, dtoMetric, labelName,
			)
		}
		if !checkLabelName(labelName) {
			return fmt.Errorf(
				"collected metric %q { %s} has a label with an invalid name: %s",
				name, dtoMetric, labelName,
			)
		}
		if dtoMetric.Summary != nil && labelName == quantileLabel {
			return fmt.Errorf(
				"collected metric %q { %s} must not have an explicit %q label",
				name, dtoMetric, quantileLabel,
			)
		}
		if dtoMetric.Histogram != nil && labelName == bucketLabel {
			return fmt.Errorf(
				"collected metric %q { %s} must not have an explicit %q label",
				name, dtoMetric, bucketLabel,
			)
		}
		if !utf8.ValidString(labelPair.GetValue()) {
			return fmt.Errorf(
				"collected metric %q { %s} has a label named %q whose value is not utf8: %#v",
				name, dtoMetric, labelName, labelPair.GetValue(),
			)
		}
		previousLabelName = labelName
	}

	// Is the metric unique (i.e. no other metric with the same name and the same labels)?
	xxh.Reset()
	xxh.WriteString(name)
	xxh.Write(separatorByteSlice)
	for _, lp := range dtoMetric.Label {
		xxh.WriteString(lp.GetName())
		xxh.Write(separatorByteSlice)
		xxh.WriteString(lp.GetValue())
		xxh.Write(separatorByteSlice)
	}
	if dtoMetric.TimestampMs != nil {
		xxh.WriteString(strconv.FormatInt(*dtoMetric.TimestampMs, 10))
		xxh.Write(separatorByteSlice)
	}
	hSum := xxh.Sum64()
	if _, exists := metricHashes[hSum]; exists {
		return fmt.Errorf(
			"collected metric %q { %s} was collected before with the same name and label values",
			name, dtoMetric,
		)
	}
	metricHashes[hSum] = struct{}{}
	return nil
}

func checkDescConsistency(
	metricFamily *dto.MetricFamily,
	dtoMetric *dto.Metric,
	desc *Desc,
) error {
	// Desc help consistency with metric family help.
	if metricFamily.GetHelp() != desc.help {
		return fmt.Errorf(
			"collected metric %s %s has help %q but should have %q",
			metricFamily.GetName(), dtoMetric, metricFamily.GetHelp(), desc.help,
		)
	}

	// Is the desc consistent with the content of the metric?
	// Note that checkMetricConsistency has already verified dtoMetric.Label is sorted by name.
	names := desc.variableLabels.names
	sortedIdx := desc.variableLabels.sortedIndices
	if len(desc.constLabelPairs)+len(names) != len(dtoMetric.Label) {
		return fmt.Errorf(
			"labels in collected metric %s %s are inconsistent with descriptor %s",
			metricFamily.GetName(), dtoMetric, desc,
		)
	}
	cIdx, vIdx := 0, 0
	for _, lpFromMetric := range dtoMetric.Label {
		name := lpFromMetric.GetName()
		if cIdx < len(desc.constLabelPairs) && desc.constLabelPairs[cIdx].GetName() == name {
			if desc.constLabelPairs[cIdx].GetValue() != lpFromMetric.GetValue() {
				return fmt.Errorf(
					"labels in collected metric %s %s are inconsistent with descriptor %s",
					metricFamily.GetName(), dtoMetric, desc,
				)
			}
			cIdx++
			continue
		}
		if vIdx < len(names) {
			vi := vIdx
			if sortedIdx != nil {
				vi = sortedIdx[vIdx]
			}
			if names[vi] == name {
				vIdx++
				continue
			}
		}
		return fmt.Errorf(
			"labels in collected metric %s %s are inconsistent with descriptor %s",
			metricFamily.GetName(), dtoMetric, desc,
		)
	}
	return nil
}

// compareLabelPairNames orders label pairs like internal.LabelPairSorter
// without boxing the slice into an interface.
func compareLabelPairNames(a, b *dto.LabelPair) int {
	return strings.Compare(a.GetName(), b.GetName())
}

var (
	_ TransactionalGatherer            = &MultiTRegistry{}
	_ TransactionalGathererWithContext = &MultiTRegistry{}
	_ TransactionalGathererWithContext = &noTransactionGatherer{}
	_ GathererWithContext              = &Registry{}
	_ GathererWithContext              = Gatherers{}
)

// MultiTRegistry is a TransactionalGatherer that joins gathered metrics from multiple
// transactional gatherers.
//
// It is caller responsibility to ensure two registries have mutually exclusive metric families,
// no deduplication will happen.
type MultiTRegistry struct {
	tGatherers []TransactionalGatherer
}

// NewMultiTRegistry creates MultiTRegistry.
func NewMultiTRegistry(tGatherers ...TransactionalGatherer) *MultiTRegistry {
	return &MultiTRegistry{
		tGatherers: tGatherers,
	}
}

// Gather implements TransactionalGatherer interface. It calls Gather on every
// member, also on those that implement TransactionalGathererWithContext.
func (r *MultiTRegistry) Gather() (mfs []*dto.MetricFamily, done func(), err error) {
	return r.gather(context.Background(), false)
}

// GatherWithContext implements TransactionalGathererWithContext. It behaves
// like Gather, but calls GatherWithContext with ctx on the members that
// implement TransactionalGathererWithContext and Gather on the others. If ctx
// is done, it stops before the next member and returns nil and ctx.Err(). The
// returned done function still releases what the members gathered so far.
func (r *MultiTRegistry) GatherWithContext(ctx context.Context) (mfs []*dto.MetricFamily, done func(), err error) {
	return r.gather(ctx, true)
}

// gather implements Gather and GatherWithContext. If withCtx is false, it calls
// Gather on all members and ignores ctx.
func (r *MultiTRegistry) gather(ctx context.Context, withCtx bool) (mfs []*dto.MetricFamily, done func(), err error) {
	errs := MultiError{}

	dFns := make([]func(), 0, len(r.tGatherers))
	callDone := func() {
		for _, d := range dFns {
			d()
		}
	}
	// TODO(bwplotka): Implement concurrency for those?
	for _, g := range r.tGatherers {
		var (
			m []*dto.MetricFamily
			d func()
			e error
		)
		// TODO(bwplotka): Check for duplicates?
		if !withCtx {
			m, d, e = g.Gather()
		} else {
			if err := ctx.Err(); err != nil {
				return nil, callDone, err
			}
			m, d, e = TransactionalGatherWithContext(ctx, g)
		}
		errs.Append(e)

		mfs = append(mfs, m...)
		dFns = append(dFns, d)
	}
	if withCtx {
		if err := ctx.Err(); err != nil {
			return nil, callDone, err
		}
	}

	// TODO(bwplotka): Consider sort in place, given metric family in gather is sorted already.
	sort.Slice(mfs, func(i, j int) bool {
		return *mfs[i].Name < *mfs[j].Name
	})
	return mfs, callDone, errs.MaybeUnwrap()
}

// TransactionalGatherer represents transactional gatherer that can be triggered to notify gatherer that memory
// used by metric family is no longer used by a caller. This allows implementations with cache.
type TransactionalGatherer interface {
	// Gather returns metrics in a lexicographically sorted slice
	// of uniquely named MetricFamily protobufs. Gather ensures that the
	// returned slice is valid and self-consistent so that it can be used
	// for valid exposition. As an exception to the strict consistency
	// requirements described for metric.Desc, Gather will tolerate
	// different sets of label names for metrics of the same metric family.
	//
	// Even if an error occurs, Gather attempts to gather as many metrics as
	// possible. Hence, if a non-nil error is returned, the returned
	// MetricFamily slice could be nil (in case of a fatal error that
	// prevented any meaningful metric collection) or contain a number of
	// MetricFamily protobufs, some of which might be incomplete, and some
	// might be missing altogether. The returned error (which might be a
	// MultiError) explains the details. Note that this is mostly useful for
	// debugging purposes. If the gathered protobufs are to be used for
	// exposition in actual monitoring, it is almost always better to not
	// expose an incomplete result and instead disregard the returned
	// MetricFamily protobufs in case the returned error is non-nil.
	//
	// Important: done is expected to be triggered (even if the error occurs!)
	// once caller does not need returned slice of dto.MetricFamily.
	Gather() (_ []*dto.MetricFamily, done func(), err error)
}

// TransactionalGathererWithContext is an optional extension of
// TransactionalGatherer for implementations that can honor a context.Context
// while gathering. It is to TransactionalGatherer what GathererWithContext is
// to Gatherer, and the same rules apply. Callers should use
// TransactionalGatherWithContext instead of asserting this interface themselves.
type TransactionalGathererWithContext interface {
	TransactionalGatherer

	// GatherWithContext behaves like Gather. If ctx is done before the
	// gathering is complete, it stops early and returns ctx.Err() (or an
	// error that wraps it). As for Gather, done must be called even if an
	// error is returned.
	GatherWithContext(ctx context.Context) (_ []*dto.MetricFamily, done func(), err error)
}

// TransactionalGatherWithContext gathers from g with ctx if g implements
// TransactionalGathererWithContext. Otherwise, it calls g.Gather and ctx is
// ignored, which includes not checking whether it is already done.
func TransactionalGatherWithContext(ctx context.Context, g TransactionalGatherer) ([]*dto.MetricFamily, func(), error) {
	if gc, ok := g.(TransactionalGathererWithContext); ok {
		return gc.GatherWithContext(ctx)
	}
	return g.Gather()
}

// ToTransactionalGatherer transforms Gatherer to transactional one with noop as done function.
func ToTransactionalGatherer(g Gatherer) TransactionalGatherer {
	return &noTransactionGatherer{g: g}
}

type noTransactionGatherer struct {
	g Gatherer
}

// Gather implements TransactionalGatherer interface.
func (g *noTransactionGatherer) Gather() (_ []*dto.MetricFamily, done func(), err error) {
	mfs, err := g.g.Gather()
	return mfs, func() {}, err
}

// GatherWithContext implements TransactionalGathererWithContext interface. It
// gathers with ctx if the wrapped Gatherer implements GathererWithContext.
func (g *noTransactionGatherer) GatherWithContext(ctx context.Context) (_ []*dto.MetricFamily, done func(), err error) {
	mfs, err := GatherWithContext(ctx, g.g)
	return mfs, func() {}, err
}
