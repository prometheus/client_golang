// Copyright 2024 The Prometheus Authors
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

package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	writev2 "github.com/prometheus/client_golang/exp/api/remote/genproto/v2"
)

func TestAddDurations(t *testing.T) {
	tc := []struct {
		name     string
		a, b     time.Duration
		expected time.Duration
	}{
		{name: "small values", a: time.Second, b: 2 * time.Second, expected: 3 * time.Second},
		{name: "zero Retry-After", a: time.Second, expected: time.Second},
		{name: "one second and the largest Retry-After that is parsed would overflow", a: time.Second, b: 9223372036 * time.Second, expected: math.MaxInt64},
		{name: "Retry-After that leaves room for the backoff", a: time.Second, b: 9223372035 * time.Second, expected: 9223372036 * time.Second},
		{name: "sum would overflow", a: 10 * time.Second, b: math.MaxInt64 - time.Second, expected: math.MaxInt64},
		{name: "largest duration", a: time.Second, b: math.MaxInt64, expected: math.MaxInt64},
	}
	for _, c := range tc {
		if got := addDurations(c.a, c.b); got != c.expected {
			t.Fatalf("%s: expected %v, got %v", c.name, c.expected, got)
		}
	}
}

func TestRetryAfterDuration(t *testing.T) {
	// The bubble clock starts at a fixed time, so a date can be an exact distance away.
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		tc := []struct {
			name     string
			tInput   string
			expected time.Duration
		}{
			{
				name:     "seconds",
				tInput:   "120",
				expected: 120 * time.Second,
			},
			{
				name:     "negative seconds",
				tInput:   "-30",
				expected: 0,
			},
			{
				name:     "negative seconds that would overflow",
				tInput:   "-10000000000",
				expected: 0,
			},
			{
				name:     "seconds that would overflow",
				tInput:   "10000000000",
				expected: 0,
			},
			{
				name:     "largest seconds that fit",
				tInput:   "9223372036",
				expected: 9223372036 * time.Second,
			},
			{
				name:     "date in the future",
				tInput:   now.Add(90 * time.Second).UTC().Format(http.TimeFormat),
				expected: 90 * time.Second,
			},
			{
				name:     "date in the past",
				tInput:   now.Add(-time.Hour).UTC().Format(http.TimeFormat),
				expected: 0,
			},
			{
				name:     "date-time default",
				tInput:   time.RFC1123, // Expected layout is http.TimeFormat, hence an error.
				expected: 0,
			},
			{
				name:     "retry-after not provided",
				tInput:   "", // Expected layout is http.TimeFormat, hence an error.
				expected: 0,
			},
		}
		for _, c := range tc {
			if got := retryAfterDuration(c.tInput); got != c.expected {
				t.Fatalf("%s: expected %v, got %v", c.name, c.expected, got)
			}
		}
	})
}

type storeFunc func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error)

func (f storeFunc) Store(r *http.Request, msgType WriteMessageType, mode WriteMode) (*WriteResponse, error) {
	return f(r, msgType, mode)
}

func TestWriteHandler_StatsHeaders(t *testing.T) {
	tLogger := slog.Default()

	for _, tc := range []struct {
		name            string
		msgType         WriteMessageType
		store           storeFunc
		expectedHeaders map[string]string
	}{
		{
			name:    "v1 unconfirmed does not add stats headers",
			msgType: WriteV1MessageType,
			store: func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
				return NewWriteResponse(), nil
			},
			expectedHeaders: nil,
		},
		{
			name:    "v1 confirmed adds stats headers",
			msgType: WriteV1MessageType,
			store: func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
				resp := NewWriteResponse()
				resp.Add(WriteResponseStats{Samples: 42, Histograms: 10, Exemplars: 5})
				return resp, nil
			},
			expectedHeaders: map[string]string{
				writtenSamplesHeader:    "42",
				writtenHistogramsHeader: "10",
				writtenExemplarsHeader:  "5",
			},
		},
		{
			name:    "v2 unconfirmed adds stats headers with zeroes",
			msgType: WriteV2MessageType,
			store: func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
				return NewWriteResponse(), nil
			},
			expectedHeaders: map[string]string{
				writtenSamplesHeader:    "0",
				writtenHistogramsHeader: "0",
				writtenExemplarsHeader:  "0",
			},
		},
		{
			name:    "v2 confirmed adds stats headers",
			msgType: WriteV2MessageType,
			store: func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
				resp := NewWriteResponse()
				resp.Add(WriteResponseStats{Samples: 42, Histograms: 10, Exemplars: 5})
				return resp, nil
			},
			expectedHeaders: map[string]string{
				writtenSamplesHeader:    "42",
				writtenHistogramsHeader: "10",
				writtenExemplarsHeader:  "5",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewWriteHandler(tc.store, MessageTypes{WriteV2MessageType, WriteV1MessageType}, WithWriteHandlerLogger(tLogger))

			body := "test"
			bodyBytes := snappy.Encode(nil, []byte(body))
			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", ContentTypeHeader(tc.msgType, WriteModeNone))
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("expected status code 204, got %d with body %s", rec.Code, rec.Body.String())
			}

			if tc.expectedHeaders == nil {
				if got := rec.Header().Get(writtenSamplesHeader); got != "" {
					t.Fatalf("expected no written samples header, got %q", got)
				}
				if got := rec.Header().Get(writtenHistogramsHeader); got != "" {
					t.Fatalf("expected no written histograms header, got %q", got)
				}
				if got := rec.Header().Get(writtenExemplarsHeader); got != "" {
					t.Fatalf("expected no written exemplars header, got %q", got)
				}
			} else {
				for hdr, want := range tc.expectedHeaders {
					if got := rec.Header().Get(hdr); got != want {
						t.Fatalf("expected header %s = %q, got %q", hdr, want, got)
					}
				}
			}
		})
	}
}

func TestWriteHandler_StatusCode(t *testing.T) {
	withCode := func(code int) *WriteResponse {
		w := NewWriteResponse()
		w.SetStatusCode(code)
		return w
	}
	storeErr := errors.New("storage error")

	for _, tc := range []struct {
		name     string
		resp     *WriteResponse
		err      error
		expected int
	}{
		{name: "success with default response", resp: NewWriteResponse(), expected: http.StatusNoContent},
		{name: "success with nil response", resp: nil, expected: http.StatusNoContent},
		{name: "success with zero value response", resp: &WriteResponse{}, expected: http.StatusNoContent},
		{name: "success with explicit status", resp: withCode(http.StatusOK), expected: http.StatusOK},
		{name: "error with default response", resp: NewWriteResponse(), err: storeErr, expected: http.StatusInternalServerError},
		{name: "error with nil response", resp: nil, err: storeErr, expected: http.StatusInternalServerError},
		{name: "error with zero value response", resp: &WriteResponse{}, err: storeErr, expected: http.StatusInternalServerError},
		{name: "error with explicit 2xx status", resp: withCode(http.StatusOK), err: storeErr, expected: http.StatusInternalServerError},
		{name: "error with explicit 4xx status", resp: withCode(http.StatusBadRequest), err: storeErr, expected: http.StatusBadRequest},
		{name: "error with explicit 5xx status", resp: withCode(http.StatusServiceUnavailable), err: storeErr, expected: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewWriteHandler(storeFunc(func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
				return tc.resp, tc.err
			}), MessageTypes{WriteV2MessageType})

			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(snappy.Encode(nil, nil)))
			req.Header.Set("Content-Type", ContentTypeHeader(WriteV2MessageType, WriteModeNone))
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, req)

			if rec.Code != tc.expected {
				t.Fatalf("expected status code %d, got %d with body %q", tc.expected, rec.Code, rec.Body.String())
			}
			if tc.err != nil && !strings.Contains(rec.Body.String(), tc.err.Error()) {
				t.Fatalf("expected body to contain %q, got %q", tc.err.Error(), rec.Body.String())
			}
		})
	}

	t.Run("non-POST returns 405 with Allow header", func(t *testing.T) {
		h := NewWriteHandler(storeFunc(func(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
			t.Fatal("store must not be called for non-POST requests")
			return nil, nil
		}), MessageTypes{WriteV2MessageType}, WithWriteHandlerMiddlewares())

		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			req := httptest.NewRequest(method, "/api/v1/write", nil)
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s: expected status 405, got %d", method, rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != http.MethodPost {
				t.Errorf("%s: Allow header mismatch: want %q, got %q", method, http.MethodPost, got)
			}
		}
	})
}

type mockStorage struct {
	v2Reqs []*writev2.Request
	protos []WriteMessageType
	modes  []WriteMode

	mockCode *int
	mockErr  error
}

func (m *mockStorage) Store(req *http.Request, msgType WriteMessageType, mode WriteMode) (*WriteResponse, error) {
	w := NewWriteResponse()
	if m.mockErr != nil {
		if m.mockCode != nil {
			w.SetStatusCode(*m.mockCode)
		}
		return w, m.mockErr
	}

	// Read the request body.
	serializedRequest, err := io.ReadAll(req.Body)
	if err != nil {
		w.SetStatusCode(http.StatusBadRequest)
		return w, err
	}

	// This test expects v2 only.
	r := &writev2.Request{}
	if err := proto.Unmarshal(serializedRequest, r); err != nil {
		w.SetStatusCode(http.StatusInternalServerError)
		return w, err
	}
	m.v2Reqs = append(m.v2Reqs, r)
	m.protos = append(m.protos, msgType)
	m.modes = append(m.modes, mode)

	// Set stats in response headers.
	w.Add(stats(r))
	w.SetStatusCode(http.StatusNoContent)

	return w, nil
}

func testV2() *writev2.Request {
	s := writev2.NewSymbolTable()
	return &writev2.Request{
		Timeseries: []*writev2.TimeSeries{
			{
				Metadata: &writev2.Metadata{
					Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
					HelpRef: s.Symbolize("My lovely counter"),
				},
				LabelsRefs: s.SymbolizeLabels([]string{"__name__", "metric1", "foo", "bar1"}, nil),
				Samples: []*writev2.Sample{
					{Value: 1.1, Timestamp: 1214141},
					{Value: 1.5, Timestamp: 1214180},
				},
			},
			{
				Metadata: &writev2.Metadata{
					Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
					HelpRef: s.Symbolize("My lovely counter"),
				},
				LabelsRefs: s.SymbolizeLabels([]string{"__name__", "metric1", "foo", "bar2"}, nil),
				Samples: []*writev2.Sample{
					{Value: 1231311, Timestamp: 1214141},
					{Value: 1310001, Timestamp: 1214180},
				},
			},
		},
	}
}

func stats(req *writev2.Request) (s WriteResponseStats) {
	s.confirmed = true
	for _, ts := range req.Timeseries {
		s.Samples += len(ts.Samples)
		s.Histograms += len(ts.Histograms)
		s.Exemplars += len(ts.Exemplars)
	}
	return s
}

func TestRemoteAPI_Write_GenericProtoResetsPooledBuffer(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		compressed, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		got, err = snappy.Decode(nil, compressed)
		if err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	client, err := NewAPI(srv.URL, WithAPIHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	client.bufPool = sync.Pool{New: func() any {
		b := []byte("stale")
		return &b
	}}

	msg := timestamppb.New(time.Unix(123, 456))
	want, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(context.Background(), WriteV1MessageType, WriteModeNone, msg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("unexpected payload: got %x, want %x", got, want)
	}
}

func TestRemoteAPI_Write_WithHandler(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		tLogger := slog.Default()
		mStore := &mockStorage{}
		srv := httptest.NewServer(NewWriteHandler(mStore, MessageTypes{WriteV2MessageType}, WithWriteHandlerLogger(tLogger)))
		t.Cleanup(srv.Close)

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPILogger(tLogger),
			WithAPIPath("api/v1/write"),
		)
		if err != nil {
			t.Fatal(err)
		}

		req := testV2()
		s, err := client.Write(context.Background(), WriteV2MessageType, WriteModeNone, req)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(stats(req), s, cmpopts.IgnoreUnexported(WriteResponseStats{})); diff != "" {
			t.Fatal("unexpected stats", diff)
		}
		if len(mStore.v2Reqs) != 1 {
			t.Fatal("expected 1 v2 request stored, got", mStore.v2Reqs)
		}
		if diff := cmp.Diff(req, mStore.v2Reqs[0], protocmp.Transform()); diff != "" {
			t.Fatal("unexpected request received", diff)
		}
		if mStore.modes[0] != WriteModeNone {
			t.Fatalf("expected mode %q, got %q", WriteModeNone, mStore.modes[0])
		}
	})

	t.Run("success with modes", func(t *testing.T) {
		for _, mode := range []WriteMode{WriteModeNone, WriteModeStateless, WriteModeStatelessST} {
			t.Run("mode="+string(mode), func(t *testing.T) {
				tLogger := slog.Default()
				mStore := &mockStorage{}
				srv := httptest.NewServer(NewWriteHandler(mStore, MessageTypes{WriteV2MessageType},
					WithWriteHandlerLogger(tLogger),
					WithWriteHandlerAcceptedModes(WriteModes{mode}),
				))
				t.Cleanup(srv.Close)

				client, err := NewAPI(srv.URL,
					WithAPIHTTPClient(srv.Client()),
					WithAPILogger(tLogger),
					WithAPIPath("api/v1/write"),
				)
				if err != nil {
					t.Fatal(err)
				}

				req := testV2()
				s, err := client.Write(context.Background(), WriteV2MessageType, mode, req)
				if err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(stats(req), s, cmpopts.IgnoreUnexported(WriteResponseStats{})); diff != "" {
					t.Fatal("unexpected stats", diff)
				}
				if len(mStore.modes) != 1 || mStore.modes[0] != mode {
					t.Fatalf("expected stored mode %q, got %v", mode, mStore.modes)
				}
			})
		}
	})

	t.Run("unsupported mode returns 415 with RFC 7694 headers", func(t *testing.T) {
		tLogger := slog.Default()
		mStore := &mockStorage{}
		h := NewWriteHandler(mStore, MessageTypes{WriteV2MessageType, WriteV1MessageType},
			WithWriteHandlerLogger(tLogger),
			WithWriteHandlerAcceptedModes(WriteModes{WriteModeNone, WriteModeStatelessST}),
		)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(snappy.Encode(nil, nil)))
		req.Header.Set("Content-Type", ContentTypeHeader(WriteV2MessageType, WriteModeStateless))
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("expected status 415, got %d: %s", rec.Code, rec.Body.String())
		}
		wantAccept := "application/x-protobuf, application/x-protobuf;proto=prometheus.WriteRequest, application/x-protobuf;proto=io.prometheus.write.v2.Request, application/x-protobuf;proto=io.prometheus.write.v2.Request;mode=none, application/x-protobuf;proto=io.prometheus.write.v2.Request;mode=stateless-st"
		if got := rec.Header().Get("Accept"); got != wantAccept {
			t.Errorf("Accept header mismatch: want %q, got %q", wantAccept, got)
		}
		if got := rec.Header().Get("Accept-Encoding"); got != "" {
			t.Errorf("expected no Accept-Encoding header on mode rejection, got %q", got)
		}
	})

	t.Run("storage error", func(t *testing.T) {
		tLogger := slog.Default()
		mockCode := http.StatusInternalServerError
		mStore := &mockStorage{
			mockErr:  errors.New("storage error"),
			mockCode: &mockCode,
		}
		srv := httptest.NewServer(NewWriteHandler(mStore, MessageTypes{WriteV2MessageType}, WithWriteHandlerLogger(tLogger)))
		t.Cleanup(srv.Close)

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPILogger(tLogger),
			WithAPIPath("api/v1/write"),
			WithAPIBackoff(BackoffConfig{
				Min:        1 * time.Second,
				Max:        1 * time.Second,
				MaxRetries: 2,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		req := testV2()
		_, err = client.Write(context.Background(), WriteV2MessageType, WriteModeNone, req)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "storage error") {
			t.Fatalf("expected error to contain 'storage error', got %v", err)
		}
	})

	t.Run("retry callback invoked on retries", func(t *testing.T) {
		tLogger := slog.Default()
		mockCode := http.StatusInternalServerError
		mStore := &mockStorage{
			mockErr:  errors.New("storage error"),
			mockCode: &mockCode,
		}
		srv := httptest.NewServer(NewWriteHandler(mStore, MessageTypes{WriteV2MessageType}, WithWriteHandlerLogger(tLogger)))
		t.Cleanup(srv.Close)

		var retryCount int
		var retryErrors []error

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPILogger(tLogger),
			WithAPIPath("api/v1/write"),
			WithAPIBackoff(BackoffConfig{
				Min:        1 * time.Millisecond,
				Max:        1 * time.Millisecond,
				MaxRetries: 3,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		req := testV2()
		_, err = client.Write(context.Background(), WriteV2MessageType, WriteModeNone, req,
			WithWriteRetryCallback(func(err error) {
				retryCount++
				retryErrors = append(retryErrors, err)
			}),
		)
		if err == nil {
			t.Fatal("expected error, got nil")
		}

		// Verify callback was invoked for each retry.
		expectedRetries := 3
		if retryCount != expectedRetries {
			t.Fatalf("expected %d retry callback invocations, got %d", expectedRetries, retryCount)
		}

		// Verify errors were passed correctly.
		for i, retryErr := range retryErrors {
			if retryErr == nil {
				t.Fatalf("expected non-nil error for retry %d", i)
			}
			if !strings.Contains(retryErr.Error(), "storage error") {
				t.Fatalf("expected error to contain 'storage error', got %v", retryErr)
			}
		}
	})

	t.Run("context canceled during backoff keeps accumulated stats", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Partial write: two samples were stored before the failure.
			w.Header().Set(writtenSamplesHeader, "2")
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPIBackoff(BackoffConfig{
				Min:        time.Minute,
				Max:        time.Minute,
				MaxRetries: 3,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var retries int
		stats, err := client.Write(ctx, WriteV2MessageType, WriteModeNone, testV2(),
			WithWriteRetryCallback(func(error) {
				// The first attempt failed; cancel while Write waits to retry.
				retries++
				cancel()
			}),
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if retries != 1 {
			t.Fatalf("expected 1 retry callback invocation, got %d", retries)
		}
		if stats.Samples != 2 {
			t.Fatalf("expected 2 samples written by the failed attempt, got %+v", stats)
		}
	})

	t.Run("retry callback not invoked on success", func(t *testing.T) {
		tLogger := slog.Default()
		mStore := &mockStorage{}
		srv := httptest.NewServer(NewWriteHandler(mStore, MessageTypes{WriteV2MessageType}, WithWriteHandlerLogger(tLogger)))
		t.Cleanup(srv.Close)

		callbackInvoked := false
		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPILogger(tLogger),
			WithAPIPath("api/v1/write"),
		)
		if err != nil {
			t.Fatal(err)
		}

		req := testV2()
		_, err = client.Write(context.Background(), WriteV2MessageType, WriteModeNone, req,
			WithWriteRetryCallback(func(_ error) {
				callbackInvoked = true
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		// Verify callback was not invoked for successful request.
		if callbackInvoked {
			t.Fatal("retry callback should not be invoked on successful request")
		}
	})

	t.Run("async 202 Accepted without written headers succeeds", func(t *testing.T) {
		tLogger := slog.Default()
		srv := httptest.NewServer(NewWriteHandler(&asyncResponseStore{}, MessageTypes{WriteV2MessageType}, WithWriteHandlerLogger(tLogger)))
		t.Cleanup(srv.Close)

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPILogger(tLogger),
			WithAPIPath("api/v1/write"),
		)
		if err != nil {
			t.Fatal(err)
		}

		req := testV2()
		s, err := client.Write(context.Background(), WriteV2MessageType, WriteModeNone, req)
		if err != nil {
			t.Fatalf("expected no error on 202 Accepted without written headers, got %v", err)
		}
		if !s.Async {
			t.Fatal("expected Async to be true on 202 Accepted response")
		}
		if s.Confirmed() {
			t.Fatal("expected Confirmed() to be false when written headers were omitted")
		}
		if !s.NoDataWritten() {
			t.Fatalf("expected 0 written counts when headers were omitted, got %+v", s)
		}
	})

	t.Run("204 No Content without written headers fails as unconfirmed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPIPath("api/v1/write"),
		)
		if err != nil {
			t.Fatal(err)
		}

		_, err = client.Write(context.Background(), WriteV2MessageType, WriteModeNone, testV2())
		if err == nil {
			t.Fatal("expected error when 204 response omits PRW 2.0 written headers, got nil")
		}
	})

	t.Run("retry logging records context and summary", func(t *testing.T) {
		type logEntry struct {
			level slog.Level
			msg   string
			attrs map[string]any
		}
		var mu sync.Mutex
		var logs []logEntry

		handler := &testLogHandler{
			onRecord: func(r slog.Record) {
				mu.Lock()
				defer mu.Unlock()
				attrs := make(map[string]any)
				r.Attrs(func(a slog.Attr) bool {
					attrs[a.Key] = a.Value.Any()
					return true
				})
				logs = append(logs, logEntry{level: r.Level, msg: r.Message, attrs: attrs})
			},
		}
		tLogger := slog.New(handler)

		var attempts int
		mStore := &retryThenSucceedStorage{
			failTimes: 1,
			attempts:  &attempts,
		}
		srv := httptest.NewServer(NewWriteHandler(mStore, MessageTypes{WriteV2MessageType}, WithWriteHandlerLogger(tLogger)))
		t.Cleanup(srv.Close)

		client, err := NewAPI(srv.URL,
			WithAPIHTTPClient(srv.Client()),
			WithAPILogger(tLogger),
			WithAPIPath("api/v1/write"),
			WithAPIBackoff(BackoffConfig{
				Min:        1 * time.Millisecond,
				Max:        1 * time.Millisecond,
				MaxRetries: 3,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		req := testV2()
		_, err = client.Write(context.Background(), WriteV2MessageType, WriteModeNone, req)
		if err != nil {
			t.Fatalf("expected write to succeed after retry, got %v", err)
		}

		mu.Lock()
		defer mu.Unlock()

		var foundErrorLog, foundDebugLog bool
		for _, entry := range logs {
			if entry.level == slog.LevelError && entry.msg == "failed to send remote write request; retrying after backoff" {
				if r, ok := entry.attrs["retries"]; ok && (r == int64(1) || r == 1) {
					foundErrorLog = true
				}
			}
			if entry.level == slog.LevelDebug && entry.msg == "successfully sent remote write request after retries" {
				if r, ok := entry.attrs["retries"]; ok && (r == int64(1) || r == 1) {
					foundDebugLog = true
				}
			}
		}

		if !foundErrorLog {
			t.Errorf("expected error log with retries attribute during backoff, got logs: %+v", logs)
		}
		if !foundDebugLog {
			t.Errorf("expected debug log with retries summary after retry success, got logs: %+v", logs)
		}
	})

	t.Run("retries exhausted is logged only when the retry limit is reached", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			cancel  bool
			wantLog bool
		}{
			{name: "retry limit reached", wantLog: true},
			{name: "context canceled", cancel: true, wantLog: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var messages []string
				tLogger := slog.New(&testLogHandler{onRecord: func(r slog.Record) {
					mu.Lock()
					defer mu.Unlock()
					messages = append(messages, r.Message)
				}})

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// Every attempt gets a retryable 500. In the canceled case the
				// context is canceled before the response comes back, so the
				// backoff stops because of ctx and not because of the limit.
				transport := roundTripperFunc(func(*http.Request) (*http.Response, error) {
					if tc.cancel {
						cancel()
					}
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Status:     "500 Internal Server Error",
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				})

				client, err := NewAPI("http://example.com",
					WithAPIHTTPClient(&http.Client{Transport: transport}),
					WithAPILogger(tLogger),
					WithAPIBackoff(BackoffConfig{
						Min:        1 * time.Millisecond,
						Max:        1 * time.Millisecond,
						MaxRetries: 1,
					}),
				)
				if err != nil {
					t.Fatal(err)
				}

				_, err = client.Write(ctx, WriteV2MessageType, WriteModeNone, testV2())
				if err == nil {
					t.Fatal("expected write to fail")
				}

				mu.Lock()
				defer mu.Unlock()
				logged := false
				for _, m := range messages {
					if m == "remote write request failed; retries exhausted" {
						logged = true
					}
				}
				if logged != tc.wantLog {
					t.Errorf("retries exhausted logged = %v, want %v; logs: %v", logged, tc.wantLog, messages)
				}
			})
		}
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type retryThenSucceedStorage struct {
	failTimes int
	attempts  *int
}

func (s *retryThenSucceedStorage) Store(req *http.Request, _ WriteMessageType, _ WriteMode) (*WriteResponse, error) {
	*s.attempts++
	w := NewWriteResponse()
	if *s.attempts <= s.failTimes {
		w.SetStatusCode(http.StatusInternalServerError)
		return w, errors.New("temporary storage error")
	}
	serializedRequest, err := io.ReadAll(req.Body)
	if err != nil {
		w.SetStatusCode(http.StatusBadRequest)
		return w, err
	}
	r := &writev2.Request{}
	if err := proto.Unmarshal(serializedRequest, r); err != nil {
		w.SetStatusCode(http.StatusInternalServerError)
		return w, err
	}
	w.Add(stats(r))
	w.SetStatusCode(http.StatusNoContent)
	return w, nil
}

type testLogHandler struct {
	onRecord func(slog.Record)
}

func (h *testLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *testLogHandler) Handle(_ context.Context, r slog.Record) error {
	if h.onRecord != nil {
		h.onRecord(r)
	}
	return nil
}
func (h *testLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *testLogHandler) WithGroup(_ string) slog.Handler      { return h }

type asyncResponseStore struct{}

func (*asyncResponseStore) Store(*http.Request, WriteMessageType, WriteMode) (*WriteResponse, error) {
	w := NewWriteResponse()
	w.SetStatusCode(http.StatusAccepted)
	return w, nil
}

func TestSnappyDecodeMiddleware(t *testing.T) {
	tLogger := slog.Default()

	var gotRequest *writev2.Request
	successHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}
		gotRequest = &writev2.Request{}
		if err := proto.Unmarshal(b, gotRequest); err != nil {
			t.Fatalf("failed to unmarshal request: %v", err)
		}

		w.WriteHeader(http.StatusOK)
	})

	mw := SnappyDecodeMiddleware(tLogger)(successHandler)

	t.Run("success", func(t *testing.T) {
		expReq := testV2()
		serializedExpReq, err := proto.Marshal(expReq)
		if err != nil {
			t.Fatal(err)
		}
		compressedExpReq := snappy.Encode(nil, serializedExpReq)

		for _, tc := range []struct {
			name    string
			headers []string
		}{
			{name: "lowercase snappy", headers: []string{"snappy"}},
			{name: "uppercase SNAPPY", headers: []string{"SNAPPY"}},
			{name: "mixed-case Snappy", headers: []string{"Snappy"}},
			{name: "whitespace around snappy", headers: []string{" \tsnappy\t "}},
			{name: "empty list elements with snappy", headers: []string{", snappy, "}},
			{name: "empty header line plus snappy line", headers: []string{"", "snappy"}},
			{name: "omitted Content-Encoding header", headers: nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Populated by successHandler.
				gotRequest = nil

				r := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(compressedExpReq))
				for _, h := range tc.headers {
					r.Header.Add("Content-Encoding", h)
				}
				rw := httptest.NewRecorder()

				mw.ServeHTTP(rw, r)

				if rw.Code != http.StatusOK {
					t.Fatalf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
				}
				if diff := cmp.Diff(expReq, gotRequest, protocmp.Transform()); diff != "" {
					t.Fatalf("unexpected request after decoding: %s", diff)
				}
			})
		}
	})

	t.Run("unsupported encoding returns 415 with Accept-Encoding", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			headers []string
		}{
			{name: "gzip", headers: []string{"gzip"}},
			{name: "identity", headers: []string{"identity"}},
			{name: "parameterized snappy", headers: []string{"snappy;q=1"}},
			{name: "comma-separated snappy and gzip", headers: []string{"snappy, gzip"}},
			{name: "duplicate snappy", headers: []string{"snappy, snappy"}},
			{name: "multiple header lines snappy then gzip", headers: []string{"snappy", "gzip"}},
			{name: "multiple header lines empty then gzip", headers: []string{"", "gzip"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader([]byte("test")))
				for _, h := range tc.headers {
					r.Header.Add("Content-Encoding", h)
				}
				rw := httptest.NewRecorder()

				mw.ServeHTTP(rw, r)

				if rw.Code != http.StatusUnsupportedMediaType {
					t.Fatalf("expected status 415, got %d", rw.Code)
				}
				if got := rw.Header().Get("Accept-Encoding"); got != string(SnappyBlockCompression) {
					t.Errorf("Accept-Encoding header mismatch: want %q, got %q", SnappyBlockCompression, got)
				}
			})
		}
	})

	t.Run("crafted_decode_len", func(t *testing.T) {
		// Snappy format: varint(decoded_len) + compressed_data
		// For a claimed size of 33MB (exceeds 32MB limit), we need varint encoding
		dst := make([]byte, binary.MaxVarintLen64)
		binary.PutUvarint(dst, uint64(33*1024*1024))
		// Add some dummy compressed data. Doesn't need to be valid.
		dst = append(dst, []byte{0x00, 0x01, 0x02}...)

		r := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(dst))
		r.Header.Set("Content-Encoding", "snappy")
		rw := httptest.NewRecorder()

		mw.ServeHTTP(rw, r)

		if rw.Code != http.StatusBadRequest {
			t.Fatalf("expected status 400, got %d", rw.Code)
		}

		body := rw.Body.String()
		if !strings.Contains(body, "decoded size exceeds the") {
			t.Fatalf("expected decoded size exceeds error, got: %s", body)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		// Completely invalid snappy data
		invalidData := []byte{0xff, 0xff, 0xff, 0xff}

		r := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(invalidData))
		r.Header.Set("Content-Encoding", "snappy")
		rw := httptest.NewRecorder()

		mw.ServeHTTP(rw, r)

		if rw.Code != http.StatusBadRequest {
			t.Fatalf("expected status 400, got %d", rw.Code)
		}

		body := rw.Body.String()
		if !strings.Contains(body, "corrupt input") {
			t.Fatalf("expected error message about corrupt input, got: %s", body)
		}
	})

	t.Run("updates content length after decompression", func(t *testing.T) {
		sym := writev2.NewSymbolTable()
		longVal := strings.Repeat("compressible_label_value_", 32)
		expReq := &writev2.Request{
			Timeseries: []*writev2.TimeSeries{
				{
					Metadata: &writev2.Metadata{
						Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
						HelpRef: sym.Symbolize("My lovely counter"),
					},
					LabelsRefs: sym.SymbolizeLabels([]string{"__name__", "metric1", "long_label", longVal}, nil),
					Samples: []*writev2.Sample{
						{Value: 1.1, Timestamp: 1214141},
					},
				},
			},
			Symbols: sym.Symbols(),
		}
		serializedExpReq, err := proto.Marshal(expReq)
		if err != nil {
			t.Fatal(err)
		}
		compressedExpReq := snappy.Encode(nil, serializedExpReq)
		if len(compressedExpReq) == len(serializedExpReq) {
			t.Fatalf("test setup expected compressed length (%d) to differ from decompressed length (%d)", len(compressedExpReq), len(serializedExpReq))
		}

		for _, tc := range []struct {
			name              string
			contentLength     int64
			transferEncoding  []string
			contentLenHeaders []string
			wantHeader        []string
		}{
			{
				name:          "standard server request without Content-Length header",
				contentLength: int64(len(compressedExpReq)),
				wantHeader:    nil,
			},
			{
				name:              "request with explicit stale Content-Length header",
				contentLength:     int64(len(compressedExpReq)),
				contentLenHeaders: []string{strconv.Itoa(len(compressedExpReq))},
				wantHeader:        []string{strconv.Itoa(len(serializedExpReq))},
			},
			{
				name:             "chunked request with unknown incoming length",
				contentLength:    -1,
				transferEncoding: []string{"chunked"},
				wantHeader:       nil,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotContentLength int64
				var gotTransferEncoding []string
				var gotContentLengthHeaders []string
				var gotContentEncoding string
				var gotBody []byte

				downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotContentLength = r.ContentLength
					gotTransferEncoding = append([]string(nil), r.TransferEncoding...)
					gotContentLengthHeaders = append([]string(nil), r.Header.Values("Content-Length")...)
					gotContentEncoding = r.Header.Get("Content-Encoding")
					var readErr error
					gotBody, readErr = io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
					if readErr != nil {
						t.Fatalf("failed to read body: %v", readErr)
					}
					w.WriteHeader(http.StatusOK)
				})

				r := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(compressedExpReq))
				r.ContentLength = tc.contentLength
				r.TransferEncoding = append([]string(nil), tc.transferEncoding...)
				r.Header.Set("Content-Encoding", "snappy")
				for _, h := range tc.contentLenHeaders {
					r.Header.Add("Content-Length", h)
				}
				rw := httptest.NewRecorder()

				SnappyDecodeMiddleware(tLogger)(downstream).ServeHTTP(rw, r)

				if rw.Code != http.StatusOK {
					t.Fatalf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
				}
				if gotContentLength != int64(len(serializedExpReq)) {
					t.Fatalf("expected downstream r.ContentLength=%d, got %d", len(serializedExpReq), gotContentLength)
				}
				if len(gotTransferEncoding) != 0 {
					t.Fatalf("expected empty downstream TransferEncoding, got %v", gotTransferEncoding)
				}
				if diff := cmp.Diff(tc.wantHeader, gotContentLengthHeaders); diff != "" {
					t.Fatalf("unexpected downstream Content-Length header values: %s", diff)
				}
				if gotContentEncoding != "" {
					t.Fatalf("expected empty downstream Content-Encoding header, got %q", gotContentEncoding)
				}
				if !bytes.Equal(gotBody, serializedExpReq) {
					t.Fatalf("expected %d decoded bytes, got %d", len(serializedExpReq), len(gotBody))
				}
				var decoded writev2.Request
				if err := proto.Unmarshal(gotBody, &decoded); err != nil {
					t.Fatalf("failed to unmarshal bounded body: %v", err)
				}
				if diff := cmp.Diff(expReq, &decoded, protocmp.Transform()); diff != "" {
					t.Fatalf("decoded protobuf mismatch: %s", diff)
				}
				if len(decoded.Symbols) == 0 || decoded.Symbols[0] != "" {
					t.Fatalf("expected valid symbol table starting with empty string, got %v", decoded.Symbols)
				}
				gotLabels, err := writev2.DesymbolizeLabels(decoded.Timeseries[0].LabelsRefs, decoded.Symbols, nil)
				if err != nil {
					t.Fatalf("failed to desymbolize labels: %v", err)
				}
				if diff := cmp.Diff([]string{"__name__", "metric1", "long_label", longVal}, gotLabels); diff != "" {
					t.Fatalf("unexpected desymbolized labels: %s", diff)
				}
				// Verify caller's original request metadata was not mutated in place.
				if r.ContentLength != tc.contentLength {
					t.Fatalf("expected caller r.ContentLength=%d preserved, got %d", tc.contentLength, r.ContentLength)
				}
				if diff := cmp.Diff(tc.transferEncoding, r.TransferEncoding); diff != "" {
					t.Fatalf("expected caller TransferEncoding preserved: %s", diff)
				}
				if diff := cmp.Diff(tc.contentLenHeaders, r.Header.Values("Content-Length")); diff != "" {
					t.Fatalf("expected caller Content-Length header preserved: %s", diff)
				}
				if got := r.Header.Get("Content-Encoding"); got != "snappy" {
					t.Fatalf("expected caller Content-Encoding preserved as %q, got %q", "snappy", got)
				}
			})
		}
	})
}
