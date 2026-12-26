// Copyright 2016 The Prometheus Authors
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

package promhttp

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"go.uber.org/goleak"

	"github.com/prometheus/client_golang/prometheus"
	_ "github.com/prometheus/client_golang/prometheus/promhttp/zstd"
)

type errorCollector struct{}

const acceptTextPlain = "text/plain"

func (e errorCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- prometheus.NewDesc("invalid_metric", "not helpful", nil, nil)
}

func (e errorCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.NewInvalidMetric(
		prometheus.NewDesc("invalid_metric", "not helpful", nil, nil),
		errors.New("collect error"),
	)
}

type blockingCollector struct {
	CollectStarted, Block chan struct{}
}

func (b blockingCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- prometheus.NewDesc("dummy_desc", "not helpful", nil, nil)
}

func (b blockingCollector) Collect(_ chan<- prometheus.Metric) {
	select {
	case b.CollectStarted <- struct{}{}:
	default:
	}
	// Collects nothing, just waits for a channel receive.
	<-b.Block
}

type mockTransactionGatherer struct {
	g             prometheus.Gatherer
	gatherInvoked int
	doneInvoked   int
}

func (g *mockTransactionGatherer) Gather() (_ []*dto.MetricFamily, done func(), err error) {
	g.gatherInvoked++
	mfs, err := g.g.Gather()
	return mfs, func() { g.doneInvoked++ }, err
}

func readCompressedBody(r io.Reader, comp Compression) (string, error) {
	switch comp {
	case Gzip:
		reader, err := gzip.NewReader(r)
		if err != nil {
			return "", err
		}
		defer reader.Close()
		got, err := io.ReadAll(reader)
		return string(got), err
	case Zstd:
		reader, err := zstd.NewReader(r)
		if err != nil {
			return "", err
		}
		defer reader.Close()
		got, err := io.ReadAll(reader)
		return string(got), err
	}
	return "", errors.New("Unsupported compression")
}

func TestHandlerErrorHandling(t *testing.T) {
	// Create a registry that collects a MetricFamily with two elements,
	// another with one, and reports an error. Further down, we'll use the
	// same registry in the HandlerOpts.
	reg := prometheus.NewRegistry()

	cnt := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "the_count",
		Help: "Ah-ah-ah! Thunder and lightning!",
	})
	reg.MustRegister(cnt)

	cntVec := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "name",
			Help:        "docstring",
			ConstLabels: prometheus.Labels{"constname": "constvalue"},
		},
		[]string{"labelname"},
	)
	cntVec.WithLabelValues("val1").Inc()
	cntVec.WithLabelValues("val2").Inc()
	reg.MustRegister(cntVec)

	reg.MustRegister(errorCollector{})

	logBuf := &bytes.Buffer{}
	logger := log.New(logBuf, "", 0)

	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add("Accept", "test/plain")

	mReg := &mockTransactionGatherer{g: reg}
	errorHandler := HandlerForTransactional(mReg, HandlerOpts{
		ErrorLog:      logger,
		ErrorHandling: HTTPErrorOnError,
		Registry:      reg,
	})
	continueHandler := HandlerForTransactional(mReg, HandlerOpts{
		ErrorLog:      logger,
		ErrorHandling: ContinueOnError,
		Registry:      reg,
	})
	panicHandler := HandlerForTransactional(mReg, HandlerOpts{
		ErrorLog:      logger,
		ErrorHandling: PanicOnError,
		Registry:      reg,
	})
	// Expect gatherer not touched.
	if got := mReg.gatherInvoked; got != 0 {
		t.Fatalf("unexpected number of gather invokes, want 0, got %d", got)
	}
	if got := mReg.doneInvoked; got != 0 {
		t.Fatalf("unexpected number of done invokes, want 0, got %d", got)
	}

	wantMsg := `error gathering metrics: error collecting metric Desc{fqName: "invalid_metric", help: "not helpful", unit: "", constLabels: {}, variableLabels: {}}: collect error
`
	wantErrorBody := `An error has occurred while serving metrics:

error collecting metric Desc{fqName: "invalid_metric", help: "not helpful", unit: "", constLabels: {}, variableLabels: {}}: collect error
`
	wantOKBody1 := `# HELP name docstring
# TYPE name counter
name{constname="constvalue",labelname="val1"} 1
name{constname="constvalue",labelname="val2"} 1
# HELP promhttp_metric_handler_errors_total Total number of internal errors encountered by the promhttp metric handler.
# TYPE promhttp_metric_handler_errors_total counter
promhttp_metric_handler_errors_total{cause="encoding"} 0
promhttp_metric_handler_errors_total{cause="gathering"} 1
# HELP the_count Ah-ah-ah! Thunder and lightning!
# TYPE the_count counter
the_count 0
`
	// It might happen that counting the gathering error makes it to the
	// promhttp_metric_handler_errors_total counter before it is gathered
	// itself. Thus, we have to bodies that are acceptable for the test.
	wantOKBody2 := `# HELP name docstring
# TYPE name counter
name{constname="constvalue",labelname="val1"} 1
name{constname="constvalue",labelname="val2"} 1
# HELP promhttp_metric_handler_errors_total Total number of internal errors encountered by the promhttp metric handler.
# TYPE promhttp_metric_handler_errors_total counter
promhttp_metric_handler_errors_total{cause="encoding"} 0
promhttp_metric_handler_errors_total{cause="gathering"} 2
# HELP the_count Ah-ah-ah! Thunder and lightning!
# TYPE the_count counter
the_count 0
`

	errorHandler.ServeHTTP(writer, request)
	if got := mReg.gatherInvoked; got != 1 {
		t.Fatalf("unexpected number of gather invokes, want 1, got %d", got)
	}
	if got := mReg.doneInvoked; got != 1 {
		t.Fatalf("unexpected number of done invokes, want 1, got %d", got)
	}
	if got, want := writer.Code, http.StatusInternalServerError; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}
	if got, want := logBuf.String(), wantMsg; got != want {
		t.Errorf("got log buf %q, want %q", got, want)
	}
	if got, want := writer.Body.String(), wantErrorBody; got != want {
		t.Errorf("got body %q, want %q", got, want)
	}

	logBuf.Reset()
	writer.Body.Reset()
	writer.Code = http.StatusOK

	continueHandler.ServeHTTP(writer, request)

	if got := mReg.gatherInvoked; got != 2 {
		t.Fatalf("unexpected number of gather invokes, want 2, got %d", got)
	}
	if got := mReg.doneInvoked; got != 2 {
		t.Fatalf("unexpected number of done invokes, want 2, got %d", got)
	}
	if got, want := writer.Code, http.StatusOK; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}
	if got, want := logBuf.String(), wantMsg; got != want {
		t.Errorf("got log buf %q, want %q", got, want)
	}
	if got := writer.Body.String(); got != wantOKBody1 && got != wantOKBody2 {
		t.Errorf("got body %q, want either %q or %q", got, wantOKBody1, wantOKBody2)
	}

	defer func() {
		if err := recover(); err == nil {
			t.Error("expected panic from panicHandler")
		}
		if got := mReg.gatherInvoked; got != 3 {
			t.Fatalf("unexpected number of gather invokes, want 3, got %d", got)
		}
		if got := mReg.doneInvoked; got != 3 {
			t.Fatalf("unexpected number of done invokes, want 3, got %d", got)
		}
	}()
	panicHandler.ServeHTTP(writer, request)
}

func TestInstrumentMetricHandler(t *testing.T) {
	reg := prometheus.NewRegistry()
	mReg := &mockTransactionGatherer{g: reg}
	handler := InstrumentMetricHandler(reg, HandlerForTransactional(mReg, HandlerOpts{}))
	// Do it again to test idempotency.
	InstrumentMetricHandler(reg, HandlerForTransactional(mReg, HandlerOpts{}))
	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, acceptTextPlain)

	handler.ServeHTTP(writer, request)
	if got := mReg.gatherInvoked; got != 1 {
		t.Fatalf("unexpected number of gather invokes, want 1, got %d", got)
	}
	if got := mReg.doneInvoked; got != 1 {
		t.Fatalf("unexpected number of done invokes, want 1, got %d", got)
	}

	if got, want := writer.Code, http.StatusOK; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}

	if got, want := writer.Header().Get(contentEncodingHeader), ""; got != want {
		t.Errorf("got HTTP content encoding header %s, want %s", got, want)
	}

	want := "promhttp_metric_handler_requests_in_flight 1\n"
	if got := writer.Body.String(); !strings.Contains(got, want) {
		t.Errorf("got body %q, does not contain %q", got, want)
	}
	want = "promhttp_metric_handler_requests_total{code=\"200\"} 0\n"
	if got := writer.Body.String(); !strings.Contains(got, want) {
		t.Errorf("got body %q, does not contain %q", got, want)
	}

	for i := range 100 {
		writer.Body.Reset()
		handler.ServeHTTP(writer, request)

		if got, want := mReg.gatherInvoked, i+2; got != want {
			t.Fatalf("unexpected number of gather invokes, want %d, got %d", want, got)
		}
		if got, want := mReg.doneInvoked, i+2; got != want {
			t.Fatalf("unexpected number of done invokes, want %d, got %d", want, got)
		}
		if got, want := writer.Code, http.StatusOK; got != want {
			t.Errorf("got HTTP status code %d, want %d", got, want)
		}

		want := "promhttp_metric_handler_requests_in_flight 1\n"
		if got := writer.Body.String(); !strings.Contains(got, want) {
			t.Errorf("got body %q, does not contain %q", got, want)
		}
		want = fmt.Sprintf("promhttp_metric_handler_requests_total{code=\"200\"} %d\n", i+1)
		if got := writer.Body.String(); !strings.Contains(got, want) {
			t.Errorf("got body %q, does not contain %q", got, want)
		}
	}
}

func TestHandlerMaxRequestsInFlight(t *testing.T) {
	reg := prometheus.NewRegistry()
	handler := HandlerFor(reg, HandlerOpts{MaxRequestsInFlight: 1})
	w1 := httptest.NewRecorder()
	w2 := httptest.NewRecorder()
	w3 := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, acceptTextPlain)

	c := blockingCollector{Block: make(chan struct{}), CollectStarted: make(chan struct{}, 1)}
	reg.MustRegister(c)

	rq1Done := make(chan struct{})
	go func() {
		handler.ServeHTTP(w1, request)
		close(rq1Done)
	}()
	<-c.CollectStarted

	handler.ServeHTTP(w2, request)

	if got, want := w2.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}
	if got, want := w2.Body.String(), "Limit of concurrent requests reached (1), try again later.\n"; got != want {
		t.Errorf("got body %q, want %q", got, want)
	}

	close(c.Block)
	<-rq1Done

	handler.ServeHTTP(w3, request)

	if got, want := w3.Code, http.StatusOK; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}
}

func TestHandlerTimeout(t *testing.T) {
	reg := prometheus.NewRegistry()
	handler := HandlerFor(reg, HandlerOpts{Timeout: time.Millisecond})
	w := httptest.NewRecorder()

	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add("Accept", "test/plain")

	c := blockingCollector{Block: make(chan struct{}), CollectStarted: make(chan struct{}, 1)}
	reg.MustRegister(c)

	handler.ServeHTTP(w, request)

	if got, want := w.Code, http.StatusServiceUnavailable; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}
	if got, want := w.Body.String(), "Exceeded configured timeout of 1ms.\n"; got != want {
		t.Errorf("got body %q, want %q", got, want)
	}

	close(c.Block) // To not leak a goroutine.
}

func TestInstrumentMetricHandlerWithCompression(t *testing.T) {
	reg := prometheus.NewRegistry()
	mReg := &mockTransactionGatherer{g: reg}
	handler := InstrumentMetricHandler(reg, HandlerForTransactional(mReg, HandlerOpts{DisableCompression: false}))
	compression := Zstd
	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, acceptTextPlain)
	request.Header.Add(acceptEncodingHeader, string(compression))

	handler.ServeHTTP(writer, request)
	if got := mReg.gatherInvoked; got != 1 {
		t.Fatalf("unexpected number of gather invokes, want 1, got %d", got)
	}
	if got := mReg.doneInvoked; got != 1 {
		t.Fatalf("unexpected number of done invokes, want 1, got %d", got)
	}

	if got, want := writer.Code, http.StatusOK; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}

	if got, want := writer.Header().Get(contentEncodingHeader), string(compression); got != want {
		t.Errorf("got HTTP content encoding header %s, want %s", got, want)
	}

	body, err := readCompressedBody(writer.Body, compression)
	want := "promhttp_metric_handler_requests_in_flight 1\n"
	if got := body; !strings.Contains(got, want) {
		t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
	}

	want = "promhttp_metric_handler_requests_total{code=\"200\"} 0\n"
	if got := body; !strings.Contains(got, want) {
		t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
	}

	for i := range 100 {
		writer.Body.Reset()
		handler.ServeHTTP(writer, request)

		if got, want := mReg.gatherInvoked, i+2; got != want {
			t.Fatalf("unexpected number of gather invokes, want %d, got %d", want, got)
		}
		if got, want := mReg.doneInvoked, i+2; got != want {
			t.Fatalf("unexpected number of done invokes, want %d, got %d", want, got)
		}
		if got, want := writer.Code, http.StatusOK; got != want {
			t.Errorf("got HTTP status code %d, want %d", got, want)
		}
		body, err := readCompressedBody(writer.Body, compression)

		want := "promhttp_metric_handler_requests_in_flight 1\n"
		if got := body; !strings.Contains(got, want) {
			t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
		}

		want = fmt.Sprintf("promhttp_metric_handler_requests_total{code=\"200\"} %d\n", i+1)
		if got := body; !strings.Contains(got, want) {
			t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
		}
	}

	// Test with Zstd
	compression = Zstd
	request.Header.Set(acceptEncodingHeader, string(compression))

	handler.ServeHTTP(writer, request)

	if got, want := writer.Code, http.StatusOK; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}

	if got, want := writer.Header().Get(contentEncodingHeader), string(compression); got != want {
		t.Errorf("got HTTP content encoding header %s, want %s", got, want)
	}

	body, err = readCompressedBody(writer.Body, compression)
	want = "promhttp_metric_handler_requests_in_flight 1\n"
	if got := body; !strings.Contains(got, want) {
		t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
	}

	want = "promhttp_metric_handler_requests_total{code=\"200\"} 101\n"
	if got := body; !strings.Contains(got, want) {
		t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
	}

	for i := 101; i < 201; i++ {
		writer.Body.Reset()
		handler.ServeHTTP(writer, request)

		if got, want := mReg.gatherInvoked, i+2; got != want {
			t.Fatalf("unexpected number of gather invokes, want %d, got %d", want, got)
		}
		if got, want := mReg.doneInvoked, i+2; got != want {
			t.Fatalf("unexpected number of done invokes, want %d, got %d", want, got)
		}
		if got, want := writer.Code, http.StatusOK; got != want {
			t.Errorf("got HTTP status code %d, want %d", got, want)
		}
		body, err := readCompressedBody(writer.Body, compression)

		want := "promhttp_metric_handler_requests_in_flight 1\n"
		if got := body; !strings.Contains(got, want) {
			t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
		}

		want = fmt.Sprintf("promhttp_metric_handler_requests_total{code=\"200\"} %d\n", i+1)
		if got := body; !strings.Contains(got, want) {
			t.Errorf("got body %q, does not contain %q, err: %v", got, want, err)
		}
	}
}

func TestHandlerSetsVaryHeader(t *testing.T) {
	testCases := []struct {
		name               string
		disableCompression bool
		want               string
	}{
		{
			name: "compression enabled",
			want: "Accept, Accept-Encoding",
		},
		{
			name:               "compression disabled",
			disableCompression: true,
			want:               "Accept",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			handler := HandlerFor(prometheus.NewRegistry(), HandlerOpts{DisableCompression: tc.disableCompression})
			writer := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/", nil)

			handler.ServeHTTP(writer, request)

			if got := strings.Join(writer.Header().Values(varyHeader), ", "); got != tc.want {
				t.Errorf("got Vary header %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNegotiateEncodingWriter(t *testing.T) {
	var defaultCompressions []string

	for _, comp := range defaultCompressionFormats() {
		defaultCompressions = append(defaultCompressions, string(comp))
	}

	testCases := []struct {
		name                string
		offeredCompressions []string
		acceptEncoding      string
		expectedCompression string
		err                 error
	}{
		{
			name:                "test without compression enabled",
			offeredCompressions: []string{},
			acceptEncoding:      "",
			expectedCompression: "identity",
			err:                 nil,
		},
		{
			name:                "test with compression enabled with empty accept-encoding header",
			offeredCompressions: defaultCompressions,
			acceptEncoding:      "",
			expectedCompression: "identity",
			err:                 nil,
		},
		{
			name:                "test with gzip compression requested",
			offeredCompressions: defaultCompressions,
			acceptEncoding:      "gzip",
			expectedCompression: "gzip",
			err:                 nil,
		},
		{
			name:                "test with gzip, zstd compression requested",
			offeredCompressions: defaultCompressions,
			acceptEncoding:      "gzip,zstd",
			expectedCompression: "gzip",
			err:                 nil,
		},
		{
			name:                "test with zstd, gzip compression requested",
			offeredCompressions: defaultCompressions,
			acceptEncoding:      "zstd,gzip",
			expectedCompression: "gzip",
			err:                 nil,
		},
	}

	for _, test := range testCases {
		request, _ := http.NewRequest(http.MethodGet, "/", nil)
		request.Header.Add(acceptEncodingHeader, test.acceptEncoding)
		rr := httptest.NewRecorder()
		w, encodingHeader, closeWriter, err := negotiateEncodingWriter(request, rr, test.offeredCompressions)

		if !errors.Is(err, test.err) {
			t.Errorf("got error: %v, expected: %v", err, test.err)
		}

		if encodingHeader != test.expectedCompression {
			t.Errorf("got different compression type: %v, expected: %v", encodingHeader, test.expectedCompression)
		}

		if encodingHeader == string(Gzip) {
			w.Write([]byte("test"))
			closeWriter()
			// Per RFC 1952, XFL 4 in the gzip header means the fastest level.
			if got := rr.Body.Bytes()[8]; got != 4 {
				t.Errorf("got gzip XFL byte %d, expected 4 (gzip.BestSpeed)", got)
			}
		}
	}
}

func TestHandlerWithUnit(t *testing.T) {
	reg := prometheus.NewRegistry()

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "http_request_duration_seconds_total",
		Help: "Total time spent handling HTTP requests.",
		Unit: "seconds",
	})
	reg.MustRegister(counter)
	counter.Add(42)

	expectedOpenMetricsOutput := `# HELP http_request_duration_seconds Total time spent handling HTTP requests.
# TYPE http_request_duration_seconds counter
# UNIT http_request_duration_seconds seconds
http_request_duration_seconds_total 42.0
# EOF
`

	handler := HandlerFor(reg, HandlerOpts{EnableOpenMetrics: true})
	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, "application/openmetrics-text")

	handler.ServeHTTP(writer, request)

	if got, want := writer.Header().Get(contentTypeHeader), "application/openmetrics-text; version=0.0.1; charset=utf-8; escaping=underscores"; got != want {
		t.Errorf("expected Content-Type %q, got %q", want, got)
	}

	if got := writer.Body.String(); got != expectedOpenMetricsOutput {
		t.Errorf("expected body:\n%s\ngot:\n%s", expectedOpenMetricsOutput, got)
	}

	// The unit must also be kept when the registry is wrapped in Gatherers.
	writer = httptest.NewRecorder()
	HandlerFor(prometheus.Gatherers{reg}, HandlerOpts{EnableOpenMetrics: true}).ServeHTTP(writer, request)
	if got := writer.Body.String(); got != expectedOpenMetricsOutput {
		t.Errorf("expected body through Gatherers:\n%s\ngot:\n%s", expectedOpenMetricsOutput, got)
	}
}

func TestHandlerWithEmptyUnit(t *testing.T) {
	reg := prometheus.NewRegistry()

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total number of HTTP requests.",
		// Unit intentionally left empty
	})
	reg.MustRegister(counter)
	counter.Add(10)

	expectedOpenMetricsOutput := `# HELP http_requests Total number of HTTP requests.
# TYPE http_requests counter
http_requests_total 10.0
# EOF
`

	handler := HandlerFor(reg, HandlerOpts{EnableOpenMetrics: true})
	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, "application/openmetrics-text")

	handler.ServeHTTP(writer, request)

	if got := writer.Body.String(); got != expectedOpenMetricsOutput {
		t.Errorf("expected body:\n%s\ngot:\n%s", expectedOpenMetricsOutput, got)
	}
}

func TestHandlerWithLongUnit(t *testing.T) {
	reg := prometheus.NewRegistry()

	// A very long unit string to test edge case handling
	longUnit := "verylongunitnamethatexceedsnormallengthexpectationsbutistoleratednethelessbecausewedonotvalidateit"

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "test_metric_total",
		Help: "Test metric with a very long unit.",
		Unit: longUnit,
	})
	reg.MustRegister(counter)
	counter.Add(1)

	expectedOpenMetricsOutput := `# HELP test_metric Test metric with a very long unit.
# TYPE test_metric counter
test_metric_total 1.0
# EOF
`

	handler := HandlerFor(reg, HandlerOpts{EnableOpenMetrics: true})
	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, "application/openmetrics-text")

	handler.ServeHTTP(writer, request)

	if got := writer.Body.String(); got != expectedOpenMetricsOutput {
		t.Errorf("expected body:\n%s\ngot:\n%s", expectedOpenMetricsOutput, got)
	}
}

func TestHandlerWithEmojiUnit(t *testing.T) {
	reg := prometheus.NewRegistry()

	emojiUnit := "🚀速度"

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rocket_launches_total",
		Help: "Total rocket launches with emoji unit.",
		Unit: emojiUnit,
	})
	reg.MustRegister(counter)
	counter.Add(3)

	expectedOpenMetricsOutput := `# HELP rocket_launches Total rocket launches with emoji unit.
# TYPE rocket_launches counter
rocket_launches_total 3.0
# EOF
`

	handler := HandlerFor(reg, HandlerOpts{EnableOpenMetrics: true})
	writer := httptest.NewRecorder()
	request, _ := http.NewRequest(http.MethodGet, "/", nil)
	request.Header.Add(acceptHeader, "application/openmetrics-text")

	handler.ServeHTTP(writer, request)

	if got := writer.Body.String(); got != expectedOpenMetricsOutput {
		t.Errorf("expected body:\n%s\ngot:\n%s", expectedOpenMetricsOutput, got)
	}
}

func TestHandlerUnitWithDifferentOpenMetricsVersions(t *testing.T) {
	reg := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Requests.",
		Unit: "seconds",
	})
	reg.MustRegister(counter)
	counter.Inc()

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	// Each scrape receives the same family to catch in-place mutation.
	gatherer := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) { return families, nil })
	handler := HandlerFor(gatherer, HandlerOpts{
		AcceptedFormats: []expfmt.Format{
			expfmt.FmtOpenMetrics_0_0_1, expfmt.FmtOpenMetrics_1_0_0, expfmt.FmtOpenMetrics_2_0_0,
		},
	})

	for _, tt := range []struct {
		version  string
		wantUnit bool
	}{
		{version: "0.0.1"},
		{version: "1.0.0"},
		{version: "2.0.0", wantUnit: true},
	} {
		t.Run(tt.version, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set(acceptHeader, "application/openmetrics-text;version="+tt.version)
			handler.ServeHTTP(w, req)
			if got := expfmt.Format(w.Header().Get(contentTypeHeader)).Version(); got != tt.version {
				t.Fatalf("negotiated version %q, want %q", got, tt.version)
			}
			body := w.Body.String()
			if got := strings.Contains(body, "# UNIT "); got != tt.wantUnit {
				t.Errorf("unit present = %t, want %t in:\n%s", got, tt.wantUnit, body)
			}
			if !strings.Contains(body, "http_requests_total 1.0") {
				t.Errorf("missing counter sample in:\n%s", body)
			}
			if got := families[0].GetUnit(); got != "seconds" {
				t.Errorf("gathered unit changed to %q", got)
			}
		})
	}
}

func TestHandlerOpenMetricsNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name                string
		accept              string
		enableOpenMetrics   bool
		acceptedFormats     []expfmt.Format
		expectedContentType string
		expectedBodyPattern string
		expectedBody        string
	}{
		{
			name:                "OpenMetrics 2.0-rc explicit accept with EnableOpenMetrics",
			accept:              "application/openmetrics-text;version=2.0.0-rc",
			enableOpenMetrics:   true,
			expectedContentType: "application/openmetrics-text; version=2.0.0-rc; charset=utf-8; escaping=allow-utf-8",
			expectedBodyPattern: `^# HELP http_requests_total Total number of HTTP requests\.
# TYPE http_requests_total counter
http_requests_total 10\.0 st@\d+(\.\d+)?
# EOF
$`,
		},
		{
			name:                "OpenMetrics 2.0-rc preferred by q-value over 1.0.0 with EnableOpenMetrics",
			accept:              "application/openmetrics-text;version=2.0.0-rc;q=0.9, application/openmetrics-text;version=1.0.0;q=0.8",
			enableOpenMetrics:   true,
			expectedContentType: "application/openmetrics-text; version=2.0.0-rc; charset=utf-8; escaping=allow-utf-8",
			expectedBodyPattern: `^# HELP http_requests_total Total number of HTTP requests\.
# TYPE http_requests_total counter
http_requests_total 10\.0 st@\d+(\.\d+)?
# EOF
$`,
		},
		{
			name:                "OpenMetrics 1.0.0 preferred by q-value over 2.0.0-rc with EnableOpenMetrics",
			accept:              "application/openmetrics-text;version=1.0.0;q=0.9, application/openmetrics-text;version=2.0.0-rc;q=0.8",
			enableOpenMetrics:   true,
			expectedContentType: "application/openmetrics-text; version=1.0.0; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests Total number of HTTP requests.
# TYPE http_requests counter
http_requests_total 10.0
# EOF
`,
		},
		{
			name:                "OpenMetrics 2.0-rc requested but EnableOpenMetrics is false",
			accept:              "application/openmetrics-text;version=2.0.0-rc",
			enableOpenMetrics:   false,
			expectedContentType: "text/plain; version=0.0.4; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests_total Total number of HTTP requests.
# TYPE http_requests_total counter
http_requests_total 10
`,
		},
		{
			name:                "OpenMetrics 2.0 explicit accept via AcceptedFormats",
			accept:              "application/openmetrics-text;version=2.0.0",
			acceptedFormats:     []expfmt.Format{expfmt.FmtOpenMetrics_2_0_0},
			expectedContentType: "application/openmetrics-text; version=2.0.0; charset=utf-8; escaping=allow-utf-8",
			expectedBodyPattern: `^# HELP http_requests_total Total number of HTTP requests\.
# TYPE http_requests_total counter
http_requests_total 10\.0 st@\d+(\.\d+)?
# EOF
$`,
		},
		{
			name:                "OpenMetrics 2.0 preferred by q-value over 1.0.0 via AcceptedFormats",
			accept:              "application/openmetrics-text;version=2.0.0;q=0.9, application/openmetrics-text;version=1.0.0;q=0.8",
			acceptedFormats:     []expfmt.Format{expfmt.FmtOpenMetrics_2_0_0, expfmt.FmtOpenMetrics_1_0_0},
			expectedContentType: "application/openmetrics-text; version=2.0.0; charset=utf-8; escaping=allow-utf-8",
			expectedBodyPattern: `^# HELP http_requests_total Total number of HTTP requests\.
# TYPE http_requests_total counter
http_requests_total 10\.0 st@\d+(\.\d+)?
# EOF
$`,
		},
		{
			name:                "OpenMetrics 1.0.0 preferred by q-value over 2.0.0 via AcceptedFormats",
			accept:              "application/openmetrics-text;version=1.0.0;q=0.9, application/openmetrics-text;version=2.0.0;q=0.8",
			acceptedFormats:     []expfmt.Format{expfmt.FmtOpenMetrics_2_0_0, expfmt.FmtOpenMetrics_1_0_0},
			expectedContentType: "application/openmetrics-text; version=1.0.0; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests Total number of HTTP requests.
# TYPE http_requests counter
http_requests_total 10.0
# EOF
`,
		},
		{
			name:                "OpenMetrics 1.0.0 explicit accept with EnableOpenMetrics",
			accept:              "application/openmetrics-text;version=1.0.0",
			enableOpenMetrics:   true,
			expectedContentType: "application/openmetrics-text; version=1.0.0; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests Total number of HTTP requests.
# TYPE http_requests counter
http_requests_total 10.0
# EOF
`,
		},
		{
			name:                "OpenMetrics 2.0 requested falls back to text when AcceptedFormats is unset",
			accept:              "application/openmetrics-text;version=2.0.0",
			enableOpenMetrics:   true,
			expectedContentType: "text/plain; version=0.0.4; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests_total Total number of HTTP requests.
# TYPE http_requests_total counter
http_requests_total 10
`,
		},
		{
			name:                "OpenMetrics 2.0 requested but EnableOpenMetrics is false",
			accept:              "application/openmetrics-text;version=2.0.0",
			enableOpenMetrics:   false,
			expectedContentType: "text/plain; version=0.0.4; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests_total Total number of HTTP requests.
# TYPE http_requests_total counter
http_requests_total 10
`,
		},
		{
			name:                "OpenMetrics 2.0 via AcceptedFormats with fallback to text",
			accept:              "text/plain",
			acceptedFormats:     []expfmt.Format{expfmt.FmtOpenMetrics_2_0_0, expfmt.FmtText},
			expectedContentType: "text/plain; version=0.0.4; charset=utf-8; escaping=underscores",
			expectedBody: `# HELP http_requests_total Total number of HTTP requests.
# TYPE http_requests_total counter
http_requests_total 10
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			counter := prometheus.NewCounter(prometheus.CounterOpts{
				Name: "http_requests_total",
				Help: "Total number of HTTP requests.",
			})
			reg.MustRegister(counter)
			counter.Add(10)

			handler := HandlerFor(reg, HandlerOpts{
				EnableOpenMetrics: tc.enableOpenMetrics,
				AcceptedFormats:   tc.acceptedFormats,
			})
			writer := httptest.NewRecorder()
			request, err := http.NewRequest(http.MethodGet, "/", nil)
			if err != nil {
				t.Fatalf("unexpected error creating request: %v", err)
			}
			request.Header.Add(acceptHeader, tc.accept)

			handler.ServeHTTP(writer, request)

			if got := writer.Header().Get(contentTypeHeader); got != tc.expectedContentType {
				t.Errorf("expected Content-Type %q, got %q", tc.expectedContentType, got)
			}

			if tc.expectedBodyPattern != "" {
				matched, err := regexp.MatchString(tc.expectedBodyPattern, writer.Body.String())
				if err != nil {
					t.Fatalf("invalid regexp pattern %q: %v", tc.expectedBodyPattern, err)
				}
				if !matched {
					t.Errorf("expected body matching pattern:\n%s\ngot:\n%s", tc.expectedBodyPattern, writer.Body.String())
				}
			} else if got := writer.Body.String(); got != tc.expectedBody {
				t.Errorf("expected body:\n%s\ngot:\n%s", tc.expectedBody, got)
			}
		})
	}
}

func TestHandlerExemplarTruncation(t *testing.T) {
	bigVal := strings.Repeat("a", 80)
	oversizedLabels := prometheus.Labels{
		"trace_id":   "4bf92f3577b34da6a3ce929d0e0e4736", // 8 + 32 = 40 runes.
		"span_id":    "00f067aa0ba902b7",                 // 7 + 16 = 23 runes.
		"attr_big":   bigVal,                             // 8 + 80 = 88 runes (exceeds remaining 65 runes).
		"attr_small": "ok",                               // 10 + 2 = 12 runes (fits in remaining 65 runes).
	}

	for _, tc := range []struct {
		name              string
		accept            string
		exemplarLabels    prometheus.Labels
		wantSubstrings    []string
		wantNotSubstrings []string
	}{
		{
			name:           "OM 1.0 truncates oversized exemplar prioritizing trace_id and span_id",
			accept:         "application/openmetrics-text;version=1.0.0",
			exemplarLabels: oversizedLabels,
			wantSubstrings: []string{
				`# {trace_id="4bf92f3577b34da6a3ce929d0e0e4736",span_id="00f067aa0ba902b7",attr_small="ok"} 1.0`,
				`# {trace_id="4bf92f3577b34da6a3ce929d0e0e4736",span_id="00f067aa0ba902b7",attr_small="ok"} 0.5`,
			},
			wantNotSubstrings: []string{
				"attr_big",
			},
		},
		{
			name:           "OM 0.0.1 truncates oversized exemplar prioritizing trace_id and span_id",
			accept:         "application/openmetrics-text;version=0.0.1",
			exemplarLabels: oversizedLabels,
			wantSubstrings: []string{
				`# {trace_id="4bf92f3577b34da6a3ce929d0e0e4736",span_id="00f067aa0ba902b7",attr_small="ok"} 1.0`,
			},
			wantNotSubstrings: []string{
				"attr_big",
			},
		},
		{
			name:   "OM 1.0 omits exemplar when single label exceeds 128 runes",
			accept: "application/openmetrics-text;version=1.0.0",
			exemplarLabels: prometheus.Labels{
				"huge": strings.Repeat("x", 130),
			},
			wantSubstrings: []string{
				"http_requests_total 1.0\n",
			},
			wantNotSubstrings: []string{
				"huge",
				"# {",
			},
		},
		{
			name:           "OM 2.0 preserves full exemplar above 128 runes",
			accept:         "application/openmetrics-text;version=2.0.0",
			exemplarLabels: oversizedLabels,
			wantSubstrings: []string{
				`attr_big="` + bigVal + `"`,
				`attr_small="ok"`,
				`span_id="00f067aa0ba902b7"`,
				`trace_id="4bf92f3577b34da6a3ce929d0e0e4736"`,
			},
		},
		{
			name:           "Protobuf text preserves full exemplar above 128 runes",
			accept:         "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=text",
			exemplarLabels: oversizedLabels,
			wantSubstrings: []string{
				bigVal,
				"4bf92f3577b34da6a3ce929d0e0e4736",
				"00f067aa0ba902b7",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			counter := prometheus.NewCounter(prometheus.CounterOpts{
				Name: "http_requests_total",
				Help: "Total number of HTTP requests.",
			})
			hist := prometheus.NewHistogram(prometheus.HistogramOpts{
				Name:    "http_request_duration_seconds",
				Help:    "HTTP request duration.",
				Buckets: []float64{1.0},
			})
			reg.MustRegister(counter, hist)

			counter.(prometheus.ExemplarAdder).AddWithExemplar(1, tc.exemplarLabels)
			hist.(prometheus.ExemplarObserver).ObserveWithExemplar(0.5, tc.exemplarLabels)

			handler := HandlerFor(reg, HandlerOpts{
				AcceptedFormats: []expfmt.Format{
					expfmt.FmtOpenMetrics_2_0_0,
					expfmt.FmtOpenMetrics_1_0_0,
					expfmt.FmtOpenMetrics_0_0_1,
					expfmt.FmtProtoText,
					expfmt.FmtText,
				},
			})

			writer := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodGet, "/", nil)
			if err != nil {
				t.Fatalf("unexpected error creating request: %v", err)
			}
			req.Header.Set(acceptHeader, tc.accept)
			handler.ServeHTTP(writer, req)

			body := writer.Body.String()
			for _, sub := range tc.wantSubstrings {
				if !strings.Contains(body, sub) {
					t.Errorf("expected body to contain %q, got:\n%s", sub, body)
				}
			}
			for _, sub := range tc.wantNotSubstrings {
				if strings.Contains(body, sub) {
					t.Errorf("expected body not to contain %q, got:\n%s", sub, body)
				}
			}
		})
	}

	t.Run("OM 1.0 truncation does not mutate stored exemplar for subsequent OM 2.0 scrape", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		counter := prometheus.NewCounter(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total number of HTTP requests.",
		})
		reg.MustRegister(counter)
		counter.(prometheus.ExemplarAdder).AddWithExemplar(1, oversizedLabels)

		handler := HandlerFor(reg, HandlerOpts{
			AcceptedFormats: []expfmt.Format{
				expfmt.FmtOpenMetrics_2_0_0,
				expfmt.FmtOpenMetrics_1_0_0,
			},
		})

		// First scrape with OM 1.0 (truncates exemplar).
		w1 := httptest.NewRecorder()
		req1, _ := http.NewRequest(http.MethodGet, "/", nil)
		req1.Header.Set(acceptHeader, "application/openmetrics-text;version=1.0.0")
		handler.ServeHTTP(w1, req1)
		if strings.Contains(w1.Body.String(), "attr_big") {
			t.Fatalf("expected OM 1.0 response to drop attr_big, got:\n%s", w1.Body.String())
		}

		// Second scrape with OM 2.0 must still see attr_big.
		w2 := httptest.NewRecorder()
		req2, _ := http.NewRequest(http.MethodGet, "/", nil)
		req2.Header.Set(acceptHeader, "application/openmetrics-text;version=2.0.0")
		handler.ServeHTTP(w2, req2)
		if !strings.Contains(w2.Body.String(), `attr_big="`+bigVal+`"`) {
			t.Fatalf("expected OM 2.0 response after OM 1.0 scrape to retain attr_big, got:\n%s", w2.Body.String())
		}
	})

	t.Run("coalesced OM 1.0 and OM 2.0 scrapes do not race or leak truncated exemplars", func(t *testing.T) {
		defer goleak.VerifyNone(t)

		reg := prometheus.NewRegistry()
		counter := prometheus.NewCounter(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total number of HTTP requests.",
		})
		hist := prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                        "http_request_duration_seconds",
			Help:                        "HTTP request duration.",
			Buckets:                     []float64{1.0},
			NativeHistogramBucketFactor: 1.1,
		})
		block := make(chan struct{})
		started := make(chan struct{}, 1)
		reg.MustRegister(counter, hist, blockingCollector{CollectStarted: started, Block: block})

		counter.(prometheus.ExemplarAdder).AddWithExemplar(1, oversizedLabels)
		hist.(prometheus.ExemplarObserver).ObserveWithExemplar(0.5, oversizedLabels)

		cg := &coalescingGatherer{g: &syncGatherCounter{g: reg}}
		handler := HandlerForTransactional(cg, HandlerOpts{
			AcceptedFormats: []expfmt.Format{
				expfmt.FmtOpenMetrics_2_0_0,
				expfmt.FmtOpenMetrics_1_0_0,
				expfmt.FmtProtoText,
			},
		})

		w1 := httptest.NewRecorder()
		req1, _ := http.NewRequest(http.MethodGet, "/", nil)
		req1.Header.Set(acceptHeader, "application/openmetrics-text;version=1.0.0")

		w2 := httptest.NewRecorder()
		req2, _ := http.NewRequest(http.MethodGet, "/", nil)
		req2.Header.Set(acceptHeader, "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=text")

		var wg sync.WaitGroup
		wg.Go(func() {
			handler.ServeHTTP(w1, req1)
		})
		<-started
		wg.Go(func() {
			handler.ServeHTTP(w2, req2)
		})
		waitForRefs(t, cg, 2)
		close(block)
		wg.Wait()

		if strings.Contains(w1.Body.String(), "attr_big") {
			t.Fatalf("expected coalesced OM 1.0 response to drop attr_big, got:\n%s", w1.Body.String())
		}
		if !strings.Contains(w2.Body.String(), bigVal) {
			t.Fatalf("expected coalesced Protobuf response to retain attr_big, got:\n%s", w2.Body.String())
		}
	})
}

// Recommended CLI invocation:
//
//	export bench=trunc && go test ./prometheus/promhttp/... \
//		-run '^$' -bench '^BenchmarkTruncateMetricFamilyExemplars' \
//		-benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem \
//		| tee ${bench}.txt
func BenchmarkTruncateMetricFamilyExemplars(b *testing.B) {
	const metricCount = 100
	withinLimitLabels := prometheus.Labels{
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
		"span_id":  "00f067aa0ba902b7",
	}
	oversizedLabels := prometheus.Labels{
		"trace_id":   "4bf92f3577b34da6a3ce929d0e0e4736",
		"span_id":    "00f067aa0ba902b7",
		"attr_big":   strings.Repeat("a", 80),
		"attr_small": "ok",
	}
	singleOversizedLabels := prometheus.Labels{
		"huge": strings.Repeat("x", 130),
	}

	buildMetricFamily := func(tb testing.TB, labelsForIdx func(i int) prometheus.Labels) *dto.MetricFamily {
		tb.Helper()
		reg := prometheus.NewRegistry()
		cv := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total number of HTTP requests.",
		}, []string{"series"})
		reg.MustRegister(cv)
		for i := range metricCount {
			c := cv.WithLabelValues(fmt.Sprintf("s_%d", i))
			if l := labelsForIdx(i); l != nil {
				c.(prometheus.ExemplarAdder).AddWithExemplar(1, l)
			} else {
				c.Inc()
			}
		}
		mfs, err := reg.Gather()
		if err != nil || len(mfs) != 1 {
			tb.Fatalf("unexpected gather result: len=%d, err=%v", len(mfs), err)
		}
		return mfs[0]
	}

	for _, tc := range []struct {
		name         string
		labelsForIdx func(i int) prometheus.Labels
	}{
		{
			name:         "exemplar=none",
			labelsForIdx: func(int) prometheus.Labels { return nil },
		},
		{
			name:         "exemplar=within_limit",
			labelsForIdx: func(int) prometheus.Labels { return withinLimitLabels },
		},
		{
			name: "exemplar=1_of_100_oversized",
			labelsForIdx: func(i int) prometheus.Labels {
				if i == metricCount-1 {
					return oversizedLabels
				}
				return withinLimitLabels
			},
		},
		{
			name:         "exemplar=all_oversized",
			labelsForIdx: func(int) prometheus.Labels { return oversizedLabels },
		},
		{
			name:         "exemplar=all_single_oversized_dropped",
			labelsForIdx: func(int) prometheus.Labels { return singleOversizedLabels },
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			mf := buildMetricFamily(b, tc.labelsForIdx)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_ = truncateMetricFamilyExemplars(mf, openMetrics1ExemplarMaxRunes)
			}
		})
	}
}

func BenchmarkCompression(b *testing.B) {
	benchmarks := []struct {
		name            string
		compressionType string
	}{
		{
			name:            "test with gzip compression",
			compressionType: "gzip",
		},
		{
			name:            "test with zstd compression",
			compressionType: "zstd",
		},
		{
			name:            "test with no compression",
			compressionType: "identity",
		},
	}
	sizes := []struct {
		name         string
		metricCount  int
		labelCount   int
		labelLength  int
		metricLength int
	}{
		{
			name:         "small",
			metricCount:  50,
			labelCount:   5,
			labelLength:  5,
			metricLength: 5,
		},
		{
			name:         "medium",
			metricCount:  500,
			labelCount:   10,
			labelLength:  5,
			metricLength: 10,
		},
		{
			name:         "large",
			metricCount:  5000,
			labelCount:   10,
			labelLength:  5,
			metricLength: 10,
		},
		{
			name:         "extra-large",
			metricCount:  50000,
			labelCount:   20,
			labelLength:  5,
			metricLength: 10,
		},
	}

	for _, size := range sizes {
		reg := prometheus.NewRegistry()
		handler := HandlerFor(reg, HandlerOpts{})

		// Generate Metrics
		// Original source: https://github.com/prometheus-community/avalanche/blob/main/metrics/serve.go
		labelKeys := make([]string, size.labelCount)
		for idx := 0; idx < size.labelCount; idx++ {
			labelKeys[idx] = fmt.Sprintf("label_key_%s_%v", strings.Repeat("k", size.labelLength), idx)
		}
		labelValues := make([]string, size.labelCount)
		for idx := 0; idx < size.labelCount; idx++ {
			labelValues[idx] = fmt.Sprintf("label_val_%s_%v", strings.Repeat("v", size.labelLength), idx)
		}
		metrics := make([]*prometheus.GaugeVec, size.metricCount)
		for idx := 0; idx < size.metricCount; idx++ {
			gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{
				Name: fmt.Sprintf("avalanche_metric_%s_%v_%v", strings.Repeat("m", size.metricLength), 0, idx),
				Help: "A tasty metric morsel",
			}, append([]string{"series_id", "cycle_id"}, labelKeys...))
			reg.MustRegister(gauge)
			metrics[idx] = gauge
			// Families without series are not exposed, so give each one a series.
			gauge.WithLabelValues(append([]string{strconv.Itoa(idx), "0"}, labelValues...)...).Set(float64(idx))
		}

		for _, benchmark := range benchmarks {
			b.Run("op="+benchmark.name+",size="+size.name, func(b *testing.B) {
				var bodyBytes int
				for b.Loop() {
					writer := httptest.NewRecorder()
					request, _ := http.NewRequest(http.MethodGet, "/", nil)
					request.Header.Add(acceptEncodingHeader, benchmark.compressionType)
					handler.ServeHTTP(writer, request)
					bodyBytes = writer.Body.Len()
				}
				b.ReportMetric(float64(bodyBytes), "body-bytes")
			})
		}
	}
}

func TestHandlerWithMetricFilter(t *testing.T) {
	reg := prometheus.NewRegistry()

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "test_counter",
		Help: "A test counter.",
	})
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "test_gauge",
		Help: "A test gauge.",
	})
	histogram := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "test_histogram",
		Help: "A test histogram.",
	})

	reg.MustRegister(counter, gauge, histogram)
	counter.Inc()
	gauge.Set(42)
	histogram.Observe(3.14)

	testCases := []struct {
		name             string
		url              string
		shouldContain    []string
		shouldNotContain []string
	}{
		{
			name:             "single metric filter",
			url:              "/?name[]=test_counter",
			shouldContain:    []string{"test_counter"},
			shouldNotContain: []string{"test_gauge", "test_histogram"},
		},
		{
			name:             "multiple metric filters",
			url:              "/?name[]=test_counter&name[]=test_gauge",
			shouldContain:    []string{"test_counter", "test_gauge"},
			shouldNotContain: []string{"test_histogram"},
		},
		{
			name:             "no filter returns all metrics",
			url:              "/",
			shouldContain:    []string{"test_counter", "test_gauge", "test_histogram"},
			shouldNotContain: []string{},
		},
		{
			name:             "non-matching filter returns empty",
			url:              "/?name[]=nonexistent_metric",
			shouldContain:    []string{},
			shouldNotContain: []string{"test_counter", "test_gauge", "test_histogram"},
		},
		{
			name:             "empty name[] value",
			url:              "/?name[]=",
			shouldContain:    []string{},
			shouldNotContain: []string{"test_counter", "test_gauge", "test_histogram"},
		},
		{
			name:             "duplicate name[] values",
			url:              "/?name[]=test_counter&name[]=test_counter",
			shouldContain:    []string{"test_counter"},
			shouldNotContain: []string{"test_gauge", "test_histogram"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mReg := &mockTransactionGatherer{g: reg}

			writer := httptest.NewRecorder()
			request, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}

			request.Header.Add(acceptHeader, acceptTextPlain)

			handler := HandlerForTransactional(mReg, HandlerOpts{})
			handler.ServeHTTP(writer, request)

			if got, want := writer.Code, http.StatusOK; got != want {
				t.Errorf("got HTTP status code %d, want %d", got, want)
			}

			body := writer.Body.String()
			for _, expected := range tc.shouldContain {
				if !strings.Contains(body, expected) {
					t.Errorf("expected body to contain %q, got: %s", expected, body)
				}
			}
			for _, notExpected := range tc.shouldNotContain {
				if strings.Contains(body, notExpected) {
					t.Errorf("expected body to NOT contain %q, got: %s", notExpected, body)
				}
			}

			// Verify that Gather and done are called even with filtering.
			if got := mReg.gatherInvoked; got != 1 {
				t.Errorf("unexpected number of gather invokes, want 1, got %d", got)
			}
			if got := mReg.doneInvoked; got != 1 {
				t.Errorf("unexpected number of done invokes, want 1, got %d", got)
			}
		})
	}
}

func TestHandlerWithNilRequestURL(t *testing.T) {
	reg := prometheus.NewRegistry()

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "test_counter",
		Help: "A test counter.",
	})
	reg.MustRegister(counter)
	counter.Inc()

	writer := httptest.NewRecorder()
	handler := HandlerFor(reg, HandlerOpts{ErrorHandling: ContinueOnError})
	handler.ServeHTTP(writer, &http.Request{})

	if got, want := writer.Code, http.StatusOK; got != want {
		t.Errorf("got HTTP status code %d, want %d", got, want)
	}
	if body := writer.Body.String(); !strings.Contains(body, "test_counter") {
		t.Errorf("expected body to contain test_counter, got: %s", body)
	}
}

// syncGatherCounter is a thread-safe TransactionalGatherer wrapper that counts
// Gather and done invocations. Safe for concurrent use from multiple goroutines,
// unlike mockTransactionGatherer whose counters are not race-safe.
type syncGatherCounter struct {
	g            prometheus.Gatherer
	gatherCalled atomic.Int64
	doneCalled   atomic.Int64
}

func (m *syncGatherCounter) Gather() ([]*dto.MetricFamily, func(), error) {
	m.gatherCalled.Add(1)
	mfs, err := m.g.Gather()
	return mfs, func() { m.doneCalled.Add(1) }, err
}

// TestCoalesceGatherSequentialInvariant verifies that sequential requests each
// trigger exactly one Gather call and one done call.
func TestCoalesceGatherSequentialInvariant(t *testing.T) {
	reg := prometheus.NewRegistry()
	counter := &syncGatherCounter{g: reg}
	handler := HandlerForTransactional(counter, HandlerOpts{CoalesceGather: true})
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Header.Add(acceptHeader, acceptTextPlain)

	const n = 3
	for i := range n {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if got, want := w.Code, http.StatusOK; got != want {
			t.Fatalf("request %d: HTTP status %d, want %d", i+1, got, want)
		}
	}
	if got, want := counter.gatherCalled.Load(), int64(n); got != want {
		t.Errorf("Gather called %d times, want %d", got, want)
	}
	if got, want := counter.doneCalled.Load(), int64(n); got != want {
		t.Errorf("done called %d times, want %d", got, want)
	}
}

// TestCoalesceGatherDoneCalledExactlyOnce verifies that when a second request
// joins an in-flight Gather cycle, exactly one Gather and one done call occur.
func TestCoalesceGatherDoneCalledExactlyOnce(t *testing.T) {
	defer goleak.VerifyNone(t)

	reg := prometheus.NewRegistry()
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	reg.MustRegister(blockingCollector{CollectStarted: started, Block: block})

	// Wrap explicitly so the test can observe when request 2 has joined the
	// in-flight cycle. HandlerForTransactional with CoalesceGather builds an
	// equivalent wrapper internally but keeps it hidden from the test.
	counter := &syncGatherCounter{g: reg}
	cg := &coalescingGatherer{g: counter}
	handler := HandlerForTransactional(cg, HandlerOpts{})
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Header.Add(acceptHeader, acceptTextPlain)

	// Start request 1 in background; it blocks in Collect.
	w1 := httptest.NewRecorder()
	req1Done := make(chan struct{})
	go func() {
		handler.ServeHTTP(w1, req)
		close(req1Done)
	}()
	<-started // Gather 1 is now in-flight and blocked in Collect.

	// Start request 2; it will join the in-flight Gather cycle.
	w2 := httptest.NewRecorder()
	req2Done := make(chan struct{})
	go func() {
		handler.ServeHTTP(w2, req)
		close(req2Done)
	}()

	// Wait until request 2 has joined the cycle (refs == 2) before releasing,
	// so coalescing is guaranteed rather than dependent on goroutine timing.
	waitForRefs(t, cg, 2)
	close(block)
	<-req1Done
	<-req2Done

	// With request 2 joining an in-flight cycle, both share one Gather and one done.
	if got := counter.gatherCalled.Load(); got != 1 {
		t.Errorf("Gather called %d times for 2 coalesced requests, want exactly 1", got)
	}
	if got := counter.doneCalled.Load(); got != 1 {
		t.Errorf("done called %d times, want exactly 1", got)
	}
	for i, w := range []*httptest.ResponseRecorder{w1, w2} {
		if got, want := w.Code, http.StatusOK; got != want {
			t.Errorf("request %d: HTTP status %d, want %d", i+1, got, want)
		}
	}
}

// TestCoalesceGatherGoroutineLeakFree verifies that concurrent requests with a
// slow collector do not leak goroutines when CoalesceGather is enabled.
func TestCoalesceGatherGoroutineLeakFree(t *testing.T) {
	defer goleak.VerifyNone(t)

	reg := prometheus.NewRegistry()
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	reg.MustRegister(blockingCollector{CollectStarted: started, Block: block})

	handler := HandlerForTransactional(
		&syncGatherCounter{g: reg},
		HandlerOpts{CoalesceGather: true},
	)
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Header.Add(acceptHeader, acceptTextPlain)

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			handler.ServeHTTP(httptest.NewRecorder(), req)
		})
	}
	<-started
	close(block)
	wg.Wait()
	// goleak.VerifyNone (deferred above) asserts no goroutines leaked.
}

// TestCoalesceGatherNewCycleAfterCompletion verifies that once all handlers of a
// cycle have released, the next request starts a fresh Gather.
func TestCoalesceGatherNewCycleAfterCompletion(t *testing.T) {
	reg := prometheus.NewRegistry()
	counter := &syncGatherCounter{g: reg}
	handler := HandlerForTransactional(counter, HandlerOpts{CoalesceGather: true})
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Header.Add(acceptHeader, acceptTextPlain)

	// Cycle 1.
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got, want := counter.gatherCalled.Load(), int64(1); got != want {
		t.Fatalf("after cycle 1: Gather called %d times, want %d", got, want)
	}
	if got, want := counter.doneCalled.Load(), int64(1); got != want {
		t.Fatalf("after cycle 1: done called %d times, want %d", got, want)
	}

	// Cycle 2: previous cycle is complete so a fresh Gather must run.
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got, want := counter.gatherCalled.Load(), int64(2); got != want {
		t.Errorf("after cycle 2: Gather called %d times, want %d", got, want)
	}
	if got, want := counter.doneCalled.Load(), int64(2); got != want {
		t.Errorf("after cycle 2: done called %d times, want %d", got, want)
	}
}

// TestCoalesceGatherNewCycleAfterGather verifies that a request arriving after
// the in-flight Gather has finished starts a new Gather, even while a handler of
// the finished cycle has not released it yet, e.g. because it is still writing
// the response to a slow client.
func TestCoalesceGatherNewCycleAfterGather(t *testing.T) {
	reg := prometheus.NewRegistry()
	cnt := prometheus.NewCounter(prometheus.CounterOpts{Name: "c_total", Help: "help"})
	reg.MustRegister(cnt)
	counter := &syncGatherCounter{g: reg}
	cg := &coalescingGatherer{g: counter}

	_, done1, err := cg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	cnt.Inc()
	mfs, done2, err := cg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := counter.gatherCalled.Load(), int64(2); got != want {
		t.Errorf("Gather called %d times, want %d", got, want)
	}
	if got, want := mfs[0].GetMetric()[0].GetCounter().GetValue(), 1.0; got != want {
		t.Errorf("second caller got counter value %v, want %v", got, want)
	}

	// Each cycle calls its done once, when its own caller releases it.
	if got, want := counter.doneCalled.Load(), int64(0); got != want {
		t.Fatalf("before any release: done called %d times, want %d", got, want)
	}
	done2()
	if got, want := counter.doneCalled.Load(), int64(1); got != want {
		t.Fatalf("after releasing cycle 2: done called %d times, want %d", got, want)
	}
	done1()
	if got, want := counter.doneCalled.Load(), int64(2); got != want {
		t.Errorf("after releasing cycle 1: done called %d times, want %d", got, want)
	}
}

// TestCoalesceGatherReleaseDuringNextGather verifies that releasing a finished
// cycle while the next Gather is still running calls only the finished cycle's
// done and leaves the running cycle in place for new requests to join.
func TestCoalesceGatherReleaseDuringNextGather(t *testing.T) {
	defer goleak.VerifyNone(t)

	reg := prometheus.NewRegistry()
	counter := &syncGatherCounter{g: reg}
	cg := &coalescingGatherer{g: counter}

	_, done1, err := cg.Gather()
	if err != nil {
		t.Fatal(err)
	}

	block := make(chan struct{})
	started := make(chan struct{}, 1)
	reg.MustRegister(blockingCollector{CollectStarted: started, Block: block})

	type result struct {
		done func()
		err  error
	}
	results := make(chan result, 2)
	gather := func() {
		_, done, err := cg.Gather()
		results <- result{done, err}
	}
	go gather()
	<-started // Cycle 2 is now in flight and blocked in Collect.

	done1()
	if got, want := counter.doneCalled.Load(), int64(1); got != want {
		t.Fatalf("after releasing cycle 1: done called %d times, want %d", got, want)
	}
	if got, want := cg.inflightRefs(), 1; got != want {
		t.Fatalf("after releasing cycle 1: cycle 2 has %d refs, want %d", got, want)
	}

	// A request arriving now must still join cycle 2.
	go gather()
	waitForRefs(t, cg, 2)
	close(block)

	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		r.done()
	}
	if got, want := counter.gatherCalled.Load(), int64(2); got != want {
		t.Errorf("Gather called %d times, want %d", got, want)
	}
	if got, want := counter.doneCalled.Load(), int64(2); got != want {
		t.Errorf("done called %d times, want %d", got, want)
	}
}

// inflightRefs reports how many callers currently share the in-flight cycle.
// It lives in the test file so production code carries no test-only hooks; tests
// use it to wait deterministically until a joiner has entered the cycle.
func (c *coalescingGatherer) inflightRefs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cycle == nil {
		return 0
	}
	return c.cycle.refs
}

// waitForRefs blocks until cg reports at least want in-flight refs, failing the
// test if that does not happen within a short deadline. It must be called from
// the test goroutine, as it reports failure via t.Fatalf.
func waitForRefs(t *testing.T, cg *coalescingGatherer, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := cg.inflightRefs()
		if got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d in-flight refs, have %d", want, got)
		}
		time.Sleep(time.Millisecond)
	}
}

// panicGatherer is a TransactionalGatherer whose Gather panics after signaling
// that it started and waiting to be released. A panicking Collector cannot reach
// the panic guard in coalescingGatherer because Registry.Gather recovers
// Collector panics into errors, so the panic is raised at the gatherer level.
type panicGatherer struct {
	started chan struct{}
	block   chan struct{}
}

func (p *panicGatherer) Gather() ([]*dto.MetricFamily, func(), error) {
	close(p.started)
	<-p.block
	panic("boom")
}

// TestCoalesceGatherPanicUnblocksJoinersWithError verifies that when the wrapped
// gatherer panics, a request that joined the same cycle receives errGatherPanicked
// instead of a nil error with an empty response, the leader's panic still
// propagates, and the cycle is cleared afterward.
func TestCoalesceGatherPanicUnblocksJoinersWithError(t *testing.T) {
	defer goleak.VerifyNone(t)

	p := &panicGatherer{started: make(chan struct{}), block: make(chan struct{})}
	cg := &coalescingGatherer{g: p}

	// Leader creates the cycle and panics once released; recover so the test
	// goroutine survives, mirroring net/http's per-request panic recovery.
	leaderPanicked := make(chan any, 1)
	go func() {
		defer func() { leaderPanicked <- recover() }()
		_, done, _ := cg.Gather()
		if done != nil {
			done()
		}
	}()
	<-p.started

	// Joiner joins the in-flight cycle and blocks on <-cy.ready.
	type joinResult struct {
		done func()
		err  error
	}
	joined := make(chan joinResult, 1)
	go func() {
		_, done, err := cg.Gather()
		joined <- joinResult{done: done, err: err}
	}()

	// Ensure the joiner has joined the cycle before releasing the panic.
	waitForRefs(t, cg, 2)
	close(p.block)

	if r := <-leaderPanicked; r == nil {
		t.Error("leader Gather did not panic; want the panic to propagate")
	}
	res := <-joined
	if !errors.Is(res.err, errGatherPanicked) {
		t.Errorf("joiner err = %v, want errGatherPanicked", res.err)
	}
	if res.done != nil {
		res.done() // must be safe to call: no panic, no double-done.
	}
	// inflightRefs reports 0 once c.cycle is detached, which the leader does on
	// the panic path. This confirms the coalescer starts a fresh cycle next
	// time; it does not track the orphaned cycle's own ref count (the leader's
	// ref is intentionally never released there).
	if got := cg.inflightRefs(); got != 0 {
		t.Errorf("cycle not detached after panic: inflightRefs = %d, want 0", got)
	}
}

// TestCoalesceGatherCallersGetDistinctSlices verifies that callers sharing one
// cycle each receive their own slice header, so one caller reordering or
// filtering its slice cannot race another caller of the same cycle.
func TestCoalesceGatherCallersGetDistinctSlices(t *testing.T) {
	defer goleak.VerifyNone(t)

	reg := prometheus.NewRegistry()
	cnt := prometheus.NewCounter(prometheus.CounterOpts{Name: "c_total", Help: "help"})
	cnt.Inc()
	reg.MustRegister(cnt)
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	reg.MustRegister(blockingCollector{CollectStarted: started, Block: block})

	cg := &coalescingGatherer{g: &syncGatherCounter{g: reg}}

	type result struct {
		mfs  []*dto.MetricFamily
		done func()
	}
	got := make(chan result, 2)
	call := func() {
		mfs, done, err := cg.Gather()
		if err != nil {
			t.Errorf("Gather returned error: %v", err)
		}
		got <- result{mfs: mfs, done: done}
	}

	go call()
	<-started             // leader is in-flight, blocked in Collect.
	go call()             // second caller joins the same cycle.
	waitForRefs(t, cg, 2) // both callers share the cycle before release.
	close(block)

	r1 := <-got
	r2 := <-got
	defer r1.done()
	defer r2.done()

	if len(r1.mfs) == 0 || len(r2.mfs) == 0 {
		t.Fatalf("expected non-empty metric families, got %d and %d", len(r1.mfs), len(r2.mfs))
	}
	// Distinct backing arrays: clearing one caller's slot must not affect the
	// other. This fails if the coalescer hands out the shared slice directly.
	r1.mfs[0] = nil
	if r2.mfs[0] == nil {
		t.Error("callers share a slice backing array; each caller must get its own copy")
	}
}

type panicAfterNResponseWriter struct {
	header      http.Header
	panicOnCall int
	writeCalls  int
	panicVal    any
}

func (w *panicAfterNResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *panicAfterNResponseWriter) WriteHeader(int) {}

func (w *panicAfterNResponseWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	if w.writeCalls >= w.panicOnCall {
		panic(w.panicVal)
	}
	return len(p), nil
}

type errResponseWriter struct {
	header http.Header
	err    error
}

func (w *errResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *errResponseWriter) WriteHeader(int) {}

func (w *errResponseWriter) Write([]byte) (int, error) {
	return 0, w.err
}

// TestHandlerForTransactionalGzipPanicDoesNotCloseOrRepool verifies that when
// writing to a gzip response panics mid-encode in HandlerForTransactional,
// defer unwinding does not invoke gz.Close() on the potentially inconsistent
// flate state (avoiding secondary panics in compress/flate) and does not return
// the writer to gzipPool.
func TestHandlerForTransactionalGzipPanicDoesNotCloseOrRepool(t *testing.T) {
	reg := prometheus.NewRegistry()
	gv := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gzip_panic_regression_metric",
		Help: "Large metric payload to force multiple gzip writes.",
	}, []string{"series"})
	reg.MustRegister(gv)
	// Generate enough distinct label values to exceed flate's internal buffer
	// and trigger multiple underlying ResponseWriter.Write calls during Encode
	// before gz.Close is reached.
	for i := range 2500 {
		gv.WithLabelValues(fmt.Sprintf("s_%d_%x_%x", i, i*2654435761, i*2246822519)).Set(float64(i))
	}

	handler := HandlerForTransactional(&syncGatherCounter{g: reg}, HandlerOpts{
		OfferedCompressions: []Compression{Gzip},
	})

	t.Run("mid-write panic skips gz.Close on unwind", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set(acceptHeader, string(expfmt.NewFormat(expfmt.TypeProtoDelim)))
		req.Header.Set(acceptEncodingHeader, string(Gzip))

		// Panic on the second Write call (after the 10-byte gzip header has been
		// written, while flate is actively deflating metric blocks).
		sentinel := errors.New("simulated mid-write panic")
		pw := &panicAfterNResponseWriter{
			panicOnCall: 2,
			panicVal:    sentinel,
		}

		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			handler.ServeHTTP(pw, req)
		}()

		if errVal, ok := recovered.(error); !ok || !errors.Is(errVal, sentinel) {
			t.Fatalf("recovered panic = %v, want %v", recovered, sentinel)
		}
		if pw.writeCalls != 2 {
			t.Errorf("Write called %d times, want 2 (gz.Close must not run during panic unwinding)", pw.writeCalls)
		}

		// Subsequent gzip scrapes must succeed cleanly and decompress properly.
		textReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		textReq.Header.Set(acceptHeader, acceptTextPlain)
		textReq.Header.Set(acceptEncodingHeader, string(Gzip))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, textReq)
		if got, want := rr.Code, http.StatusOK; got != want {
			t.Fatalf("subsequent scrape status = %d, want %d", got, want)
		}
		body, err := readCompressedBody(rr.Body, Gzip)
		if err != nil {
			t.Fatalf("failed to decompress subsequent gzip scrape: %v", err)
		}
		if !strings.Contains(body, "gzip_panic_regression_metric") {
			t.Errorf("subsequent scrape body missing expected metric")
		}
	})

	t.Run("PanicOnError with failing ResponseWriter propagates original error", func(t *testing.T) {
		panicHandler := HandlerForTransactional(&syncGatherCounter{g: reg}, HandlerOpts{
			OfferedCompressions: []Compression{Gzip},
			ErrorHandling:       PanicOnError,
		})
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set(acceptHeader, acceptTextPlain)
		req.Header.Set(acceptEncodingHeader, string(Gzip))

		writeErr := errors.New("broken pipe")
		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			panicHandler.ServeHTTP(&errResponseWriter{err: writeErr}, req)
		}()

		errVal, ok := recovered.(error)
		if !ok || !errors.Is(errVal, writeErr) {
			t.Fatalf("recovered panic = %v, want error wrapping %v", recovered, writeErr)
		}
	})
}

// TestNegotiateEncodingWriterGzipErrorDoesNotRepool verifies that a pooled
// *gzip.Writer whose Close returns a write error is not returned to gzipPool.
func TestNegotiateEncodingWriterGzipErrorDoesNotRepool(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set(acceptEncodingHeader, string(Gzip))

	failRW := &errResponseWriter{err: errors.New("broken pipe")}
	w, enc, closeWriter, err := negotiateEncodingWriter(req, failRW, []string{string(Gzip)})
	if err != nil {
		t.Fatalf("negotiateEncodingWriter returned error: %v", err)
	}
	if enc != string(Gzip) {
		t.Fatalf("encoding = %q, want %q", enc, Gzip)
	}
	erroredGZ, ok := w.(*gzip.Writer)
	if !ok {
		t.Fatalf("writer type = %T, want *gzip.Writer", w)
	}
	if _, err := w.Write([]byte("metric_value 1\n")); err == nil {
		t.Fatal("expected write error from failing ResponseWriter, got nil")
	}
	closeWriter()

	// Drain any pooled writers and verify the errored writer was not re-pooled.
	for range 8 {
		next := gzipPool.Get().(*gzip.Writer)
		if next == erroredGZ {
			t.Fatal("errored *gzip.Writer was returned to gzipPool")
		}
	}
}

// TestHandlerForTransactionalConcurrentGzipScrapes exercises concurrent gzip
// scrapes mixing normal responses, write errors, and mid-write panics under
// -race to verify there are no data races or pool-corruption panics.
func TestHandlerForTransactionalConcurrentGzipScrapes(t *testing.T) {
	reg := prometheus.NewRegistry()
	gv := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "concurrent_gzip_metric",
		Help: "Metric for concurrent gzip scrape stress test.",
	}, []string{"id"})
	reg.MustRegister(gv)
	for i := range 100 {
		gv.WithLabelValues(fmt.Sprintf("id_%03d_%s", i, strings.Repeat("y", 48))).Set(float64(i))
	}

	handler := HandlerForTransactional(&syncGatherCounter{g: reg}, HandlerOpts{
		OfferedCompressions: []Compression{Gzip},
		ErrorHandling:       HTTPErrorOnError,
	})

	const workers = 12
	const iters = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for worker := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
				req.Header.Set(acceptHeader, acceptTextPlain)
				req.Header.Set(acceptEncodingHeader, string(Gzip))

				switch (id + i) % 4 {
				case 0:
					// Mid-write panic path.
					sentinel := errors.New("concurrent write panic")
					pw := &panicAfterNResponseWriter{panicOnCall: 2, panicVal: sentinel}
					func() {
						defer func() {
							r := recover()
							if errVal, ok := r.(error); !ok || !errors.Is(errVal, sentinel) {
								errCh <- fmt.Errorf("worker %d iter %d: recovered %v, want %w", id, i, r, sentinel)
							}
						}()
						handler.ServeHTTP(pw, req)
					}()
				case 1:
					// Write error path.
					ew := &errResponseWriter{err: errors.New("connection reset")}
					handler.ServeHTTP(ew, req)
				default:
					// Healthy gzip scrape path.
					rr := httptest.NewRecorder()
					handler.ServeHTTP(rr, req)
					if rr.Code != http.StatusOK {
						errCh <- fmt.Errorf("worker %d iter %d: status %d, want 200", id, i, rr.Code)
						continue
					}
					body, err := readCompressedBody(rr.Body, Gzip)
					if err != nil {
						errCh <- fmt.Errorf("worker %d iter %d: decompress error: %w", id, i, err)
						continue
					}
					if !strings.Contains(body, "concurrent_gzip_metric") {
						errCh <- fmt.Errorf("worker %d iter %d: missing expected metric in decompressed body", id, i)
					}
				}
			}
		}(worker)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
