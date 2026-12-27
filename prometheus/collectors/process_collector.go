// Copyright 2021 The Prometheus Authors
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

package collectors

import "github.com/prometheus/client_golang/prometheus"

// ProcessCollectorOpts defines the behavior of a process metrics collector
// created with NewProcessCollector.
type ProcessCollectorOpts struct {
	// PidFn returns the PID of the process the collector collects metrics
	// for. It is called upon each collection. By default, the PID of the
	// current process is used, as determined on construction time by
	// calling os.Getpid().
	PidFn func() (int, error)
	// If non-empty, each of the collected metrics is prefixed by the
	// provided string and an underscore ("_").
	Namespace string
	// If true, any error encountered during collection is reported as an
	// invalid metric (see NewInvalidMetric). Otherwise, errors are ignored
	// and the collected metrics will be incomplete. (Possibly, no metrics
	// will be collected at all.) While that's usually not desired, it is
	// appropriate for the common "mix-in" of process metrics, where process
	// metrics are nice to have, but failing to collect them should not
	// disrupt the collection of the remaining metrics.
	ReportErrors bool
}

// NewProcessCollector returns a collector which exports the current state of
// process metrics including CPU, memory and file descriptor usage as well as
// the process start time. The detailed behavior is defined by the provided
// ProcessCollectorOpts. The zero value of ProcessCollectorOpts creates a
// collector for the current process with an empty namespace string and no error
// reporting.
//
// The collector only works on operating systems with a Linux-style proc
// filesystem, on Microsoft Windows and on macOS. On other operating systems, it
// will not collect any metrics.
//
// On macOS, the first collection opens a socket and starts a goroutine to count
// the network traffic of the process. Both are shared by all process collectors
// and stay until the process exits. If a sandbox denies access to the socket,
// the network metrics are left out without reporting an error. The goroutine has
// the following consequences:
//
//   - It wakes up for every connection closed by any process on the machine, which
//     costs a few percent of a CPU core at hundreds of closed connections per
//     second.
//   - Connections closed before the first collection are not counted. The traffic
//     of closed connections may also be missing if the process closes thousands of
//     them while it is starved of CPU time.
//   - Tests using go.uber.org/goleak have to ignore the goroutine with
//     goleak.IgnoreAnyFunction("github.com/prometheus/client_golang/prometheus.(*nstatClient).readLoop").
//   - Tests using testing/synctest must not run the first collection of the
//     process inside of a bubble, as the bubble would wait for the goroutine
//     forever.
func NewProcessCollector(opts ProcessCollectorOpts) prometheus.Collector {
	//nolint:staticcheck // Ignore SA1019 until v2.
	return prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{
		PidFn:        opts.PidFn,
		Namespace:    opts.Namespace,
		ReportErrors: opts.ReportErrors,
	})
}
