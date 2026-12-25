// Copyright 2026 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validations

import (
	"fmt"
	"strings"

	dto "github.com/prometheus/client_model/go"
)

// reservedLabelPrefix is the prefix reserved for internal Prometheus use, per
// the data model: https://prometheus.io/docs/concepts/data_model/.
const reservedLabelPrefix = "__"

// LintReservedLabelPrefix detects label names that begin with the reserved
// "__" prefix, which the Prometheus data model reserves for internal use.
func LintReservedLabelPrefix(mf *dto.MetricFamily) []error {
	var problems []error

	for _, m := range mf.GetMetric() {
		for _, l := range m.GetLabel() {
			ln := l.GetName()
			if strings.HasPrefix(ln, reservedLabelPrefix) {
				problems = append(problems, fmt.Errorf("label name %q must not begin with the reserved %q prefix", ln, reservedLabelPrefix))
			}
		}
	}

	return problems
}
