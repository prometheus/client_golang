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

package v1

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/common/model"

	"github.com/prometheus/client_golang/api"
)

// Response bodies in the shape Prometheus sends for stats=all.
const (
	instantVectorWithStats = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up","job":"a"},"value":[1700000000,"1"]}],"stats":{"timings":{"evalTotalTime":0.000253,"resultSortTime":0,"queryPreparationTime":0.0001,"innerEvalTime":0.000125,"execQueueTime":0.000004,"execTotalTime":0.000259},"samples":{"totalQueryableSamplesPerStep":[[1700000000,2]],"totalQueryableSamples":2,"samplesReadPerStep":[[1700000000,3]],"samplesRead":3,"seriesTouched":1,"peakSamples":2}}}}`

	rangeMatrixWithStats = `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[[1700000000,"1"],[1700000015.5,"1"]]}],"stats":{"timings":{"evalTotalTime":1.5,"resultSortTime":0.25,"queryPreparationTime":0.5,"innerEvalTime":0.75,"execQueueTime":0,"execTotalTime":1.5},"samples":{"totalQueryableSamplesPerStep":[[1700000000,4],[1700000015.5,6]],"totalQueryableSamples":10,"peakSamples":6}}}}`

	// A server from before samplesRead, seriesTouched and per-step reads.
	oldServerStats = `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"1"],"stats":{"timings":{"evalTotalTime":0.5},"samples":{"totalQueryableSamples":7,"peakSamples":3}}}}`

	noStats = `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"1"]}}`
)

func newStatsTestAPI(t *testing.T, h http.HandlerFunc) API {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := api.NewClient(api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewAPI(c)
}

func respondWith(body string, gotStats *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if gotStats != nil {
			*gotStats = r.FormValue("stats")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func TestWithStatsResultQuery(t *testing.T) {
	var sent string
	a := newStatsTestAPI(t, respondWith(instantVectorWithStats, &sent))

	var qs QueryStats
	val, _, _, err := a.Query(context.Background(), "up", time.Unix(1700000000, 0), WithStatsResult(&qs))
	if err != nil {
		t.Fatal(err)
	}
	if sent != "all" {
		t.Fatalf("stats parameter = %q, want %q", sent, "all")
	}
	if vec, ok := val.(model.Vector); !ok || len(vec) != 1 {
		t.Fatalf("unexpected result %v", val)
	}

	want := QueryStats{
		Timings: QueryTimings{
			EvalTotalTime:        253 * time.Microsecond,
			QueryPreparationTime: 100 * time.Microsecond,
			InnerEvalTime:        125 * time.Microsecond,
			ExecQueueTime:        4 * time.Microsecond,
			ExecTotalTime:        259 * time.Microsecond,
		},
		Samples: QuerySamples{
			TotalQueryableSamples:        2,
			TotalQueryableSamplesPerStep: []StepSamples{{Time: 1700000000000, Samples: 2}},
			SamplesRead:                  3,
			SamplesReadPerStep:           []StepSamples{{Time: 1700000000000, Samples: 3}},
			SeriesTouched:                1,
			PeakSamples:                  2,
		},
	}
	if !reflect.DeepEqual(qs, want) {
		t.Fatalf("stats mismatch\n got: %+v\nwant: %+v", qs, want)
	}
}

func TestWithStatsResultQueryRange(t *testing.T) {
	var sent string
	a := newStatsTestAPI(t, respondWith(rangeMatrixWithStats, &sent))

	var qs QueryStats
	_, _, _, err := a.QueryRange(context.Background(), "up", Range{
		Start: time.Unix(1700000000, 0),
		End:   time.Unix(1700000016, 0),
		Step:  15 * time.Second,
	}, WithStatsResult(&qs))
	if err != nil {
		t.Fatal(err)
	}
	if sent != "all" {
		t.Fatalf("stats parameter = %q, want %q", sent, "all")
	}

	if qs.Timings.EvalTotalTime != 1500*time.Millisecond || qs.Timings.ResultSortTime != 250*time.Millisecond {
		t.Fatalf("unexpected timings %+v", qs.Timings)
	}
	wantSteps := []StepSamples{{Time: 1700000000000, Samples: 4}, {Time: 1700000015500, Samples: 6}}
	if !reflect.DeepEqual(qs.Samples.TotalQueryableSamplesPerStep, wantSteps) {
		t.Fatalf("per step samples = %+v, want %+v", qs.Samples.TotalQueryableSamplesPerStep, wantSteps)
	}
	if qs.Samples.TotalQueryableSamples != 10 || qs.Samples.PeakSamples != 6 {
		t.Fatalf("unexpected samples %+v", qs.Samples)
	}
	if qs.Samples.SamplesReadPerStep != nil {
		t.Fatalf("samplesReadPerStep was not sent, got %+v", qs.Samples.SamplesReadPerStep)
	}
}

func TestWithStatsResultOldServer(t *testing.T) {
	a := newStatsTestAPI(t, respondWith(oldServerStats, nil))

	var qs QueryStats
	if _, _, _, err := a.Query(context.Background(), "1", time.Time{}, WithStatsResult(&qs)); err != nil {
		t.Fatal(err)
	}
	want := QueryStats{
		Timings: QueryTimings{EvalTotalTime: 500 * time.Millisecond},
		Samples: QuerySamples{TotalQueryableSamples: 7, PeakSamples: 3},
	}
	if !reflect.DeepEqual(qs, want) {
		t.Fatalf("stats mismatch\n got: %+v\nwant: %+v", qs, want)
	}
}

func TestWithStatsResultLeftUntouched(t *testing.T) {
	sentinel := QueryStats{Samples: QuerySamples{TotalQueryableSamples: 99}}

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{name: "no stats in response", status: 200, body: noStats},
		{name: "null stats", status: 200, body: `{"status":"success","data":{"resultType":"scalar","result":[1,"1"],"stats":null}}`},
		{name: "stats is a string", status: 200, body: `{"status":"success","data":{"resultType":"scalar","result":[1,"1"],"stats":"oops"}}`},
		{name: "timings of wrong type", status: 200, body: `{"status":"success","data":{"resultType":"scalar","result":[1,"1"],"stats":{"timings":{"evalTotalTime":"slow"}}}}`},
		{name: "malformed per step pair", status: 200, body: `{"status":"success","data":{"resultType":"scalar","result":[1,"1"],"stats":{"samples":{"totalQueryableSamplesPerStep":[[1]]}}}}`},
		{name: "undecodable result", status: 200, wantErr: true, body: `{"status":"success","data":{"resultType":"vector","result":"x","stats":{"samples":{"totalQueryableSamples":1}}}}`},
		{name: "server error", status: 500, wantErr: true, body: `{"status":"error","errorType":"internal","error":"boom","data":{"stats":{"samples":{"totalQueryableSamples":1}}}}`},
		{name: "bad request", status: 400, wantErr: true, body: `{"status":"error","errorType":"bad_data","error":"parse error"}`},
		// A 2xx response is decoded into the result before its status is
		// checked, so these reach the point where data.stats is read.
		{name: "error status with 200", status: 200, wantErr: true, body: `{"status":"error","errorType":"internal","error":"boom","data":{"resultType":"scalar","result":[1,"1"],"stats":{"samples":{"totalQueryableSamples":1}}}}`},
		{name: "envelope undecodable after data", status: 200, wantErr: true, body: `{"status":"success","data":{"resultType":"scalar","result":[1,"1"],"stats":{"samples":{"totalQueryableSamples":1}}},"warnings":5}`},
	}
	calls := []struct {
		name string
		do   func(a API, qs *QueryStats) error
	}{
		{name: "Query", do: func(a API, qs *QueryStats) error {
			_, _, _, err := a.Query(context.Background(), "1", time.Time{}, WithStatsResult(qs))
			return err
		}},
		{name: "QueryRange", do: func(a API, qs *QueryStats) error {
			_, _, _, err := a.QueryRange(context.Background(), "1", Range{Start: time.Unix(0, 0), End: time.Unix(60, 0), Step: time.Minute}, WithStatsResult(qs))
			return err
		}},
	}
	for _, call := range calls {
		for _, tc := range tests {
			t.Run(call.name+"/"+tc.name, func(t *testing.T) {
				a := newStatsTestAPI(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				})

				qs := sentinel
				err := call.do(a, &qs)
				if (err != nil) != tc.wantErr {
					t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
				}
				if !reflect.DeepEqual(qs, sentinel) {
					t.Fatalf("destination was modified: %+v", qs)
				}
			})
		}
	}
}

func TestWithStatsResultNil(t *testing.T) {
	var sent string
	a := newStatsTestAPI(t, respondWith(instantVectorWithStats, &sent))

	if _, _, _, err := a.Query(context.Background(), "up", time.Time{}, WithStatsResult(nil)); err != nil {
		t.Fatal(err)
	}
	if sent != "" {
		t.Fatalf("a nil destination must not request stats, got stats=%q", sent)
	}
}

func TestWithStatsResultOptionOrder(t *testing.T) {
	var sent string
	a := newStatsTestAPI(t, respondWith(instantVectorWithStats, &sent))

	// An explicit WithStats before the result option is overridden by it,
	// and the result still arrives.
	var qs QueryStats
	if _, _, _, err := a.Query(context.Background(), "up", time.Time{}, WithStats("none"), WithStatsResult(&qs), WithTimeout(time.Second)); err != nil {
		t.Fatal(err)
	}
	if sent != "all" || qs.Samples.TotalQueryableSamples != 2 {
		t.Fatalf("stats=%q, result=%+v", sent, qs)
	}

	// A WithStats after the result option replaces the parameter, but the
	// destination is still filled from whatever the server sends.
	qs = QueryStats{}
	if _, _, _, err := a.Query(context.Background(), "up", time.Time{}, WithStatsResult(&qs), WithStats("none")); err != nil {
		t.Fatal(err)
	}
	if sent != "none" || qs.Samples.TotalQueryableSamples != 2 {
		t.Fatalf("stats=%q, result=%+v", sent, qs)
	}
}

func TestWithStatsResultConcurrent(t *testing.T) {
	// The server derives the statistics from the query so each call can
	// check that it received its own.
	a := newStatsTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.FormValue("query"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"scalar","result":[1,"1"],"stats":{"samples":{"totalQueryableSamples":%d,"peakSamples":%d}}}}`, n, n*2)
	})

	const calls = 32
	var wg sync.WaitGroup
	results := make([]QueryStats, calls)
	errs := make([]error, calls)
	for i := range calls {
		wg.Go(func() {
			_, _, _, errs[i] = a.Query(context.Background(), strconv.Itoa(i), time.Time{}, WithStatsResult(&results[i]))
		})
	}
	wg.Wait()

	for i := range calls {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if got := results[i].Samples; got.TotalQueryableSamples != int64(i) || got.PeakSamples != int64(2*i) {
			t.Fatalf("call %d got another call's stats: %+v", i, got)
		}
	}
}

func TestDecodeQueryStats(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		want   QueryStats
		wantOK bool
	}{
		{name: "empty", in: ``},
		{name: "null", in: `null`},
		{name: "array", in: `[]`},
		{name: "empty object", in: `{}`, wantOK: true},
		{
			name:   "unknown fields are ignored",
			in:     `{"future":1,"samples":{"totalQueryableSamples":5,"somethingNew":[1,2]}}`,
			want:   QueryStats{Samples: QuerySamples{TotalQueryableSamples: 5}},
			wantOK: true,
		},
		{
			name: "quoted and float counts",
			in:   `{"samples":{"totalQueryableSamplesPerStep":[["10","3"],[11,"4.0"],[12,5e0]]}}`,
			want: QueryStats{Samples: QuerySamples{TotalQueryableSamplesPerStep: []StepSamples{
				{Time: 10000, Samples: 3}, {Time: 11000, Samples: 4}, {Time: 12000, Samples: 5},
			}}},
			wantOK: true,
		},
		{
			name:   "sub millisecond timestamps round",
			in:     `{"samples":{"totalQueryableSamplesPerStep":[[1.0006,1]]}}`,
			want:   QueryStats{Samples: QuerySamples{TotalQueryableSamplesPerStep: []StepSamples{{Time: 1001, Samples: 1}}}},
			wantOK: true,
		},
		{
			name:   "huge timing saturates",
			in:     `{"timings":{"execTotalTime":1e300,"evalTotalTime":-1e300}}`,
			want:   QueryStats{Timings: QueryTimings{ExecTotalTime: time.Duration(1<<63 - 1), EvalTotalTime: time.Duration(-1 << 63)}},
			wantOK: true,
		},
		{name: "step with non numeric time", in: `{"samples":{"totalQueryableSamplesPerStep":[["x",1]]}}`},
		{name: "step with non numeric count", in: `{"samples":{"totalQueryableSamplesPerStep":[[1,"x"]]}}`},
		{name: "step with three elements", in: `{"samples":{"totalQueryableSamplesPerStep":[[1,2,3]]}}`},
		{name: "step with one element", in: `{"samples":{"totalQueryableSamplesPerStep":[[1]]}}`},
		{name: "step with no elements", in: `{"samples":{"totalQueryableSamplesPerStep":[[]]}}`},
		{name: "step count out of int64 range", in: `{"samples":{"totalQueryableSamplesPerStep":[[1,1e30]]}}`},
		{name: "samples of wrong type", in: `{"samples":[]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := decodeQueryStats([]byte(tc.in))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
