// Copyright The Prometheus Authors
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

//go:build promnoexpvar

package prometheus_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	// The packages below are imported for their side effects. With the
	// promnoexpvar build tag, none of them may link the expvar package, whose
	// init function registers /debug/vars on http.DefaultServeMux.
	_ "github.com/prometheus/client_golang/prometheus"
	_ "github.com/prometheus/client_golang/prometheus/collectors"
	_ "github.com/prometheus/client_golang/prometheus/promhttp"
)

func TestPromNoExpvarOmitsDebugVarsHandler(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/debug/vars", nil)
	if _, pattern := http.DefaultServeMux.Handler(req); pattern != "" {
		t.Errorf("http.DefaultServeMux has a handler for %q (pattern %q), want none with the promnoexpvar build tag.", req.URL.Path, pattern)
	}
}
