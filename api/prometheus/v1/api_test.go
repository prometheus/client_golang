// Copyright 2017 The Prometheus Authors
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
	gojson "encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jsoniter "github.com/json-iterator/go"

	"github.com/prometheus/common/model"

	"github.com/prometheus/client_golang/api"
)

type apiTest struct {
	do           func() (any, Warnings, Infos, error)
	inWarnings   []string
	inInfos      []string
	inErr        error
	inStatusCode int
	inRes        any

	reqPath   string
	reqMethod string
	res       any
	err       error
}

type apiTestClient struct {
	*testing.T
	curTest apiTest
}

func (c *apiTestClient) URL(ep string, args map[string]string) *url.URL {
	path := ep
	for k, v := range args {
		path = strings.ReplaceAll(path, ":"+k, v)
	}
	u := &url.URL{
		Host: "test:9090",
		Path: path,
	}
	return u
}

func (c *apiTestClient) Do(_ context.Context, req *http.Request, into any) (*http.Response, Warnings, Infos, error) {
	test := c.curTest

	if req.URL.Path != test.reqPath {
		c.Errorf("unexpected request path: want %s, got %s", test.reqPath, req.URL.Path)
	}
	if req.Method != test.reqMethod {
		c.Errorf("unexpected request method: want %s, got %s", test.reqMethod, req.Method)
	}

	b, err := gojson.Marshal(test.inRes)
	if err != nil {
		c.Fatal(err)
	}

	resp := &http.Response{}
	if test.inStatusCode != 0 {
		resp.StatusCode = test.inStatusCode
	} else if test.inErr != nil {
		resp.StatusCode = http.StatusUnprocessableEntity
	} else {
		resp.StatusCode = http.StatusOK
	}

	if test.inErr == nil {
		// In non-error cases, unmarshal into the target object.
		if into == nil {
			into = &gojson.RawMessage{}
		}
		if err := gojson.Unmarshal(b, into); err != nil {
			return nil, nil, nil, err
		}
	}

	return resp, test.inWarnings, test.inInfos, test.inErr
}

func (c *apiTestClient) DoGetFallback(ctx context.Context, u *url.URL, args url.Values, into any) (*http.Response, Warnings, Infos, error) {
	encodedArgs := args.Encode()
	req, err := http.NewRequest(http.MethodPost, u.String(), strings.NewReader(encodedArgs))
	if err != nil {
		return nil, nil, nil, err
	}

	resp, w, i, err := c.Do(ctx, req, into)
	// Match GET fallback implementation.
	if resp != nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented) {
		u.RawQuery = encodedArgs
		req, err = http.NewRequest(http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, w, i, err
		}
		return c.Do(ctx, req, into)
	}

	return resp, w, i, err
}

func TestAPIs(t *testing.T) {
	testTime := time.Now()

	tc := &apiTestClient{
		T: t,
	}
	promAPI := &httpAPI{
		client: tc,
	}

	doAlertManagers := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.AlertManagers(context.Background())
			return v, nil, nil, err
		}
	}

	doCleanTombstones := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return nil, nil, nil, promAPI.CleanTombstones(context.Background())
		}
	}

	doConfig := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Config(context.Background())
			return v, nil, nil, err
		}
	}

	doDeleteSeries := func(matcher string, startTime, endTime time.Time) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return nil, nil, nil, promAPI.DeleteSeries(context.Background(), []string{matcher}, startTime, endTime)
		}
	}

	doFlags := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Flags(context.Background())
			return v, nil, nil, err
		}
	}

	doBuildinfo := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Buildinfo(context.Background())
			return v, nil, nil, err
		}
	}

	doRuntimeinfo := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Runtimeinfo(context.Background())
			return v, nil, nil, err
		}
	}

	doLabelNames := func(matches []string, startTime, endTime time.Time, opts ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return promAPI.LabelNames(context.Background(), matches, startTime, endTime, opts...)
		}
	}

	doLabelValues := func(matches []string, label string, startTime, endTime time.Time, opts ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return promAPI.LabelValues(context.Background(), label, matches, startTime, endTime, opts...)
		}
	}

	doQuery := func(q string, ts time.Time, opts ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return promAPI.Query(context.Background(), q, ts, opts...)
		}
	}

	doQueryRange := func(q string, rng Range, opts ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return promAPI.QueryRange(context.Background(), q, rng, opts...)
		}
	}

	doSeries := func(matcher string, startTime, endTime time.Time, opts ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			return promAPI.Series(context.Background(), []string{matcher}, startTime, endTime, opts...)
		}
	}

	doSnapshot := func(skipHead bool) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Snapshot(context.Background(), skipHead)
			return v, nil, nil, err
		}
	}

	doRules := func(matches []string) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Rules(context.Background(), matches)
			return v, nil, nil, err
		}
	}

	doTargets := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Targets(context.Background())
			return v, nil, nil, err
		}
	}

	doTargetsMetadata := func(matchTarget, metric, limit string) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.TargetsMetadata(context.Background(), matchTarget, metric, limit)
			return v, nil, nil, err
		}
	}

	doMetadata := func(metric, limit string) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.Metadata(context.Background(), metric, limit)
			return v, nil, nil, err
		}
	}

	doTSDB := func(opts ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.TSDB(context.Background(), opts...)
			return v, nil, nil, err
		}
	}

	doTSDBBlocks := func(_ ...Option) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.TSDBBlocks(context.Background())
			return v, nil, nil, err
		}
	}

	doWalReply := func() func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.WalReplay(context.Background())
			return v, nil, nil, err
		}
	}

	doQueryExemplars := func(query string, startTime, endTime time.Time) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.QueryExemplars(context.Background(), query, startTime, endTime)
			return v, nil, nil, err
		}
	}

	doFormatQuery := func(query string) func() (any, Warnings, Infos, error) {
		return func() (any, Warnings, Infos, error) {
			v, err := promAPI.FormatQuery(context.Background(), query)
			return v, nil, nil, err
		}
	}

	queryTests := []apiTest{
		{
			do: doQuery(`"foo"`, testTime),
			inRes: &queryResult{
				Type: model.ValString,
				Result: &model.String{
					Value:     "foo",
					Timestamp: model.TimeFromUnix(testTime.Unix()),
				},
			},

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			res: &model.String{
				Value:     "foo",
				Timestamp: model.TimeFromUnix(testTime.Unix()),
			},
		},
		{
			do: doQuery("2", testTime, WithTimeout(5*time.Second)),
			inRes: &queryResult{
				Type: model.ValScalar,
				Result: &model.Scalar{
					Value:     2,
					Timestamp: model.TimeFromUnix(testTime.Unix()),
				},
			},

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			res: &model.Scalar{
				Value:     2,
				Timestamp: model.TimeFromUnix(testTime.Unix()),
			},
		},
		{
			do:    doQuery("2", testTime),
			inErr: errors.New("some error"),

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			err:       errors.New("some error"),
		},
		{
			do:           doQuery("2", testTime),
			inRes:        "some body",
			inStatusCode: 500,
			inErr: &Error{
				Type:   ErrServer,
				Msg:    "server error: 500",
				Detail: "some body",
			},

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			err:       errors.New("server_error: server error: 500"),
		},
		{
			do:           doQuery("2", testTime),
			inRes:        "some body",
			inStatusCode: 404,
			inErr: &Error{
				Type:   ErrClient,
				Msg:    "client error: 404",
				Detail: "some body",
			},

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			err:       errors.New("client_error: client error: 404"),
		},
		// Warning only.
		{
			do:         doQuery("2", testTime),
			inWarnings: []string{"warning"},
			inRes: &queryResult{
				Type: model.ValScalar,
				Result: &model.Scalar{
					Value:     2,
					Timestamp: model.TimeFromUnix(testTime.Unix()),
				},
			},

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			res: &model.Scalar{
				Value:     2,
				Timestamp: model.TimeFromUnix(testTime.Unix()),
			},
		},
		// Warning + error.
		{
			do:           doQuery("2", testTime),
			inWarnings:   []string{"warning"},
			inRes:        "some body",
			inStatusCode: 404,
			inErr: &Error{
				Type:   ErrClient,
				Msg:    "client error: 404",
				Detail: "some body",
			},

			reqMethod: "POST",
			reqPath:   "/api/v1/query",
			err:       errors.New("client_error: client error: 404"),
		},

		{
			do: doQueryRange("2", Range{
				Start: testTime.Add(-time.Minute),
				End:   testTime,
				Step:  1 * time.Minute,
			}, WithTimeout(5*time.Second)),
			inErr: errors.New("some error"),

			reqMethod: "POST",
			reqPath:   "/api/v1/query_range",
			err:       errors.New("some error"),
		},

		{
			do:        doLabelNames(nil, testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "POST",
			reqPath:   "/api/v1/labels",
			res:       model.LabelNames{"val1", "val2"},
		},
		{
			do:         doLabelNames(nil, testTime.Add(-100*time.Hour), testTime),
			inRes:      []string{"val1", "val2"},
			inWarnings: []string{"a"},
			reqMethod:  "POST",
			reqPath:    "/api/v1/labels",
			res:        model.LabelNames{"val1", "val2"},
		},

		{
			do:        doLabelNames(nil, testTime.Add(-100*time.Hour), testTime),
			inErr:     errors.New("some error"),
			reqMethod: "POST",
			reqPath:   "/api/v1/labels",
			err:       errors.New("some error"),
		},
		{
			do:         doLabelNames(nil, testTime.Add(-100*time.Hour), testTime),
			inErr:      errors.New("some error"),
			inWarnings: []string{"a"},
			reqMethod:  "POST",
			reqPath:    "/api/v1/labels",
			err:        errors.New("some error"),
		},
		{
			do:        doLabelNames([]string{"up"}, testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "POST",
			reqPath:   "/api/v1/labels",
			res:       model.LabelNames{"val1", "val2"},
		},

		{
			do:        doLabelValues(nil, "mylabel", testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "GET",
			reqPath:   "/api/v1/label/mylabel/values",
			res:       model.LabelValues{"val1", "val2"},
		},
		{
			do:         doLabelValues(nil, "mylabel", testTime.Add(-100*time.Hour), testTime),
			inRes:      []string{"val1", "val2"},
			inWarnings: []string{"a"},
			reqMethod:  "GET",
			reqPath:    "/api/v1/label/mylabel/values",
			res:        model.LabelValues{"val1", "val2"},
		},

		{
			do:        doLabelValues(nil, "mylabel", testTime.Add(-100*time.Hour), testTime),
			inErr:     errors.New("some error"),
			reqMethod: "GET",
			reqPath:   "/api/v1/label/mylabel/values",
			err:       errors.New("some error"),
		},
		{
			do:         doLabelValues(nil, "mylabel", testTime.Add(-100*time.Hour), testTime),
			inErr:      errors.New("some error"),
			inWarnings: []string{"a"},
			reqMethod:  "GET",
			reqPath:    "/api/v1/label/mylabel/values",
			err:        errors.New("some error"),
		},
		{
			do:        doLabelValues([]string{"up"}, "mylabel", testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "GET",
			reqPath:   "/api/v1/label/mylabel/values",
			res:       model.LabelValues{"val1", "val2"},
		},
		{
			do:        doLabelValues(nil, "service.name", testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "GET",
			reqPath:   "/api/v1/label/service.name/values",
			res:       model.LabelValues{"val1", "val2"},
		},
		{
			do:        doLabelValues(nil, "app.kubernetes.io/name", testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "GET",
			reqPath:   "/api/v1/label/U__app_2e_kubernetes_2e_io_2f_name/values",
			res:       model.LabelValues{"val1", "val2"},
		},
		{
			do:        doLabelValues(nil, ".", testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "GET",
			reqPath:   "/api/v1/label/U___2e_/values",
			res:       model.LabelValues{"val1", "val2"},
		},
		{
			do:        doLabelValues(nil, "..", testTime.Add(-100*time.Hour), testTime),
			inRes:     []string{"val1", "val2"},
			reqMethod: "GET",
			reqPath:   "/api/v1/label/U___2e__2e_/values",
			res:       model.LabelValues{"val1", "val2"},
		},

		{
			do: doSeries("up", testTime.Add(-time.Minute), testTime),
			inRes: []map[string]string{
				{
					"__name__": "up",
					"job":      "prometheus",
					"instance": "localhost:9090",
				},
			},
			reqMethod: "POST",
			reqPath:   "/api/v1/series",
			res: []model.LabelSet{
				{
					"__name__": "up",
					"job":      "prometheus",
					"instance": "localhost:9090",
				},
			},
		},
		// Series with data + warning.
		{
			do: doSeries("up", testTime.Add(-time.Minute), testTime),
			inRes: []map[string]string{
				{
					"__name__": "up",
					"job":      "prometheus",
					"instance": "localhost:9090",
				},
			},
			inWarnings: []string{"a"},
			reqMethod:  "POST",
			reqPath:    "/api/v1/series",
			res: []model.LabelSet{
				{
					"__name__": "up",
					"job":      "prometheus",
					"instance": "localhost:9090",
				},
			},
		},

		{
			do:        doSeries("up", testTime.Add(-time.Minute), testTime),
			inErr:     errors.New("some error"),
			reqMethod: "POST",
			reqPath:   "/api/v1/series",
			err:       errors.New("some error"),
		},
		// Series with error and warning.
		{
			do:         doSeries("up", testTime.Add(-time.Minute), testTime),
			inErr:      errors.New("some error"),
			inWarnings: []string{"a"},
			reqMethod:  "POST",
			reqPath:    "/api/v1/series",
			err:        errors.New("some error"),
		},

		{
			do: doSnapshot(true),
			inRes: map[string]string{
				"name": "20171210T211224Z-2be650b6d019eb54",
			},
			reqMethod: "POST",
			reqPath:   "/api/v1/admin/tsdb/snapshot",
			res: SnapshotResult{
				Name: "20171210T211224Z-2be650b6d019eb54",
			},
		},

		{
			do:        doSnapshot(true),
			inErr:     errors.New("some error"),
			reqMethod: "POST",
			reqPath:   "/api/v1/admin/tsdb/snapshot",
			err:       errors.New("some error"),
		},

		{
			do:        doCleanTombstones(),
			reqMethod: "POST",
			reqPath:   "/api/v1/admin/tsdb/clean_tombstones",
		},

		{
			do:        doCleanTombstones(),
			inErr:     errors.New("some error"),
			reqMethod: "POST",
			reqPath:   "/api/v1/admin/tsdb/clean_tombstones",
			err:       errors.New("some error"),
		},

		{
			do: doDeleteSeries("up", testTime.Add(-time.Minute), testTime),
			inRes: []map[string]string{
				{
					"__name__": "up",
					"job":      "prometheus",
					"instance": "localhost:9090",
				},
			},
			reqMethod: "POST",
			reqPath:   "/api/v1/admin/tsdb/delete_series",
		},

		{
			do:        doDeleteSeries("up", testTime.Add(-time.Minute), testTime),
			inErr:     errors.New("some error"),
			reqMethod: "POST",
			reqPath:   "/api/v1/admin/tsdb/delete_series",
			err:       errors.New("some error"),
		},

		{
			do:        doConfig(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/config",
			inRes: map[string]string{
				"yaml": "<content of the loaded config file in YAML>",
			},
			res: ConfigResult{
				YAML: "<content of the loaded config file in YAML>",
			},
		},

		{
			do:        doConfig(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/config",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doFlags(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/flags",
			inRes: map[string]string{
				"alertmanager.notification-queue-capacity": "10000",
				"alertmanager.timeout":                     "10s",
				"log.level":                                "info",
				"query.lookback-delta":                     "5m",
				"query.max-concurrency":                    "20",
			},
			res: FlagsResult{
				"alertmanager.notification-queue-capacity": "10000",
				"alertmanager.timeout":                     "10s",
				"log.level":                                "info",
				"query.lookback-delta":                     "5m",
				"query.max-concurrency":                    "20",
			},
		},

		{
			do:        doFlags(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/flags",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doBuildinfo(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/buildinfo",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doBuildinfo(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/buildinfo",
			inRes: map[string]any{
				"version":   "2.23.0",
				"revision":  "26d89b4b0776fe4cd5a3656dfa520f119a375273",
				"branch":    "HEAD",
				"buildUser": "root@37609b3a0a21",
				"buildDate": "20201126-10:56:17",
				"goVersion": "go1.15.5",
			},
			res: BuildinfoResult{
				Version:   "2.23.0",
				Revision:  "26d89b4b0776fe4cd5a3656dfa520f119a375273",
				Branch:    "HEAD",
				BuildUser: "root@37609b3a0a21",
				BuildDate: "20201126-10:56:17",
				GoVersion: "go1.15.5",
			},
		},

		{
			do:        doRuntimeinfo(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/runtimeinfo",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doRuntimeinfo(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/runtimeinfo",
			inRes: map[string]any{
				"startTime":           "2020-05-18T15:52:53.4503113Z",
				"CWD":                 "/prometheus",
				"hostname":            "prometheus-host",
				"serverTime":          "2020-05-18T15:53:05Z",
				"reloadConfigSuccess": true,
				"lastConfigTime":      "2020-05-18T15:52:56Z",
				"corruptionCount":     0,
				"goroutineCount":      217,
				"GOMAXPROCS":          2,
				"GOMEMLIMIT":          int64(math.MaxInt64),
				"GOGC":                "100",
				"GODEBUG":             "allocfreetrace",
				"storageRetention":    "1d",
			},
			res: RuntimeinfoResult{
				StartTime:           time.Date(2020, 5, 18, 15, 52, 53, 450311300, time.UTC),
				CWD:                 "/prometheus",
				Hostname:            "prometheus-host",
				ServerTime:          time.Date(2020, 5, 18, 15, 53, 5, 0, time.UTC),
				ReloadConfigSuccess: true,
				LastConfigTime:      time.Date(2020, 5, 18, 15, 52, 56, 0, time.UTC),
				CorruptionCount:     0,
				GoroutineCount:      217,
				GOMAXPROCS:          2,
				GOMEMLIMIT:          math.MaxInt64,
				GOGC:                "100",
				GODEBUG:             "allocfreetrace",
				StorageRetention:    "1d",
			},
		},

		{
			do:        doRuntimeinfo(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/runtimeinfo",
			inRes: map[string]any{
				"startTime":           "2020-05-18T15:52:53.4503113Z",
				"CWD":                 "/prometheus",
				"reloadConfigSuccess": true,
				"lastConfigTime":      "2020-05-18T15:52:56Z",
				"corruptionCount":     0,
				"goroutineCount":      217,
				"GOMAXPROCS":          2,
				"GOGC":                "100",
				"GODEBUG":             "allocfreetrace",
				"storageRetention":    "1d",
			},
			res: RuntimeinfoResult{
				StartTime:           time.Date(2020, 5, 18, 15, 52, 53, 450311300, time.UTC),
				CWD:                 "/prometheus",
				ReloadConfigSuccess: true,
				LastConfigTime:      time.Date(2020, 5, 18, 15, 52, 56, 0, time.UTC),
				CorruptionCount:     0,
				GoroutineCount:      217,
				GOMAXPROCS:          2,
				GOGC:                "100",
				GODEBUG:             "allocfreetrace",
				StorageRetention:    "1d",
			},
		},

		{
			do:        doAlertManagers(),
			reqMethod: "GET",
			reqPath:   "/api/v1/alertmanagers",
			inRes: map[string]any{
				"activeAlertManagers": []map[string]string{
					{
						"url": "http://127.0.0.1:9091/api/v1/alerts",
					},
				},
				"droppedAlertManagers": []map[string]string{
					{
						"url": "http://127.0.0.1:9092/api/v1/alerts",
					},
				},
			},
			res: AlertManagersResult{
				Active: []AlertManager{
					{
						URL: "http://127.0.0.1:9091/api/v1/alerts",
					},
				},
				Dropped: []AlertManager{
					{
						URL: "http://127.0.0.1:9092/api/v1/alerts",
					},
				},
			},
		},

		{
			do:        doAlertManagers(),
			reqMethod: "GET",
			reqPath:   "/api/v1/alertmanagers",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doRules(nil),
			reqMethod: "GET",
			reqPath:   "/api/v1/rules",
			inRes: map[string]any{
				"groups": []map[string]any{
					{
						"file":     "/rules.yaml",
						"interval": 60,
						"name":     "example",
						"rules": []map[string]any{
							{
								"alerts": []map[string]any{
									{
										"activeAt": testTime.UTC().Format(time.RFC3339Nano),
										"annotations": map[string]any{
											"summary": "High request latency",
										},
										"labels": map[string]any{
											"alertname": "HighRequestLatency",
											"severity":  "page",
										},
										"state": "firing",
										"value": "1e+00",
									},
								},
								"annotations": map[string]any{
									"summary": "High request latency",
								},
								"duration": 600,
								"health":   "ok",
								"labels": map[string]any{
									"severity": "page",
								},
								"name":  "HighRequestLatency",
								"query": "job:request_latency_seconds:mean5m{job=\"myjob\"} > 0.5",
								"type":  "alerting",
							},
							{
								"health": "ok",
								"name":   "job:http_inprogress_requests:sum",
								"query":  "sum(http_inprogress_requests) by (job)",
								"type":   "recording",
							},
						},
					},
				},
			},
			res: RulesResult{
				Groups: []RuleGroup{
					{
						Name:     "example",
						File:     "/rules.yaml",
						Interval: 60,
						Rules: []any{
							AlertingRule{
								Alerts: []*Alert{
									{
										ActiveAt: testTime.UTC(),
										Annotations: model.LabelSet{
											"summary": "High request latency",
										},
										Labels: model.LabelSet{
											"alertname": "HighRequestLatency",
											"severity":  "page",
										},
										State: AlertStateFiring,
										Value: "1e+00",
									},
								},
								Annotations: model.LabelSet{
									"summary": "High request latency",
								},
								Labels: model.LabelSet{
									"severity": "page",
								},
								Duration:  600,
								Health:    RuleHealthGood,
								Name:      "HighRequestLatency",
								Query:     "job:request_latency_seconds:mean5m{job=\"myjob\"} > 0.5",
								LastError: "",
							},
							RecordingRule{
								Health:    RuleHealthGood,
								Name:      "job:http_inprogress_requests:sum",
								Query:     "sum(http_inprogress_requests) by (job)",
								LastError: "",
							},
						},
					},
				},
			},
		},

		// This has the newer API elements like lastEvaluation, evaluationTime, etc.
		{
			do:        doRules(nil),
			reqMethod: "GET",
			reqPath:   "/api/v1/rules",
			inRes: map[string]any{
				"groups": []map[string]any{
					{
						"file":     "/rules.yaml",
						"interval": 60,
						"name":     "example",
						"rules": []map[string]any{
							{
								"alerts": []map[string]any{
									{
										"activeAt": testTime.UTC().Format(time.RFC3339Nano),
										"annotations": map[string]any{
											"summary": "High request latency",
										},
										"labels": map[string]any{
											"alertname": "HighRequestLatency",
											"severity":  "page",
										},
										"state": "firing",
										"value": "1e+00",
									},
								},
								"annotations": map[string]any{
									"summary": "High request latency",
								},
								"duration": 600,
								"health":   "ok",
								"labels": map[string]any{
									"severity": "page",
								},
								"name":           "HighRequestLatency",
								"query":          "job:request_latency_seconds:mean5m{job=\"myjob\"} > 0.5",
								"type":           "alerting",
								"evaluationTime": 0.5,
								"lastEvaluation": "2020-05-18T15:52:53.4503113Z",
								"state":          "firing",
							},
							{
								"health":         "ok",
								"name":           "job:http_inprogress_requests:sum",
								"query":          "sum(http_inprogress_requests) by (job)",
								"type":           "recording",
								"evaluationTime": 0.3,
								"lastEvaluation": "2020-05-18T15:52:53.4503113Z",
							},
						},
					},
				},
			},
			res: RulesResult{
				Groups: []RuleGroup{
					{
						Name:     "example",
						File:     "/rules.yaml",
						Interval: 60,
						Rules: []any{
							AlertingRule{
								Alerts: []*Alert{
									{
										ActiveAt: testTime.UTC(),
										Annotations: model.LabelSet{
											"summary": "High request latency",
										},
										Labels: model.LabelSet{
											"alertname": "HighRequestLatency",
											"severity":  "page",
										},
										State: AlertStateFiring,
										Value: "1e+00",
									},
								},
								Annotations: model.LabelSet{
									"summary": "High request latency",
								},
								Labels: model.LabelSet{
									"severity": "page",
								},
								Duration:       600,
								Health:         RuleHealthGood,
								Name:           "HighRequestLatency",
								Query:          "job:request_latency_seconds:mean5m{job=\"myjob\"} > 0.5",
								LastError:      "",
								EvaluationTime: 0.5,
								LastEvaluation: time.Date(2020, 5, 18, 15, 52, 53, 450311300, time.UTC),
								State:          "firing",
							},
							RecordingRule{
								Health:         RuleHealthGood,
								Name:           "job:http_inprogress_requests:sum",
								Query:          "sum(http_inprogress_requests) by (job)",
								LastError:      "",
								EvaluationTime: 0.3,
								LastEvaluation: time.Date(2020, 5, 18, 15, 52, 53, 450311300, time.UTC),
							},
						},
					},
				},
			},
		},

		{
			do:        doRules([]string{`severity="info"`}),
			reqMethod: "GET",
			reqPath:   "/api/v1/rules",
			inRes: map[string]any{
				"groups": []map[string]any{
					{
						"file":     "/rules.yaml",
						"interval": 60,
						"name":     "example",
						"rules": []map[string]any{
							{
								"alerts": []map[string]any{},
								"annotations": map[string]any{
									"summary": "High request latency",
								},
								"duration": 600,
								"health":   "ok",
								"labels": map[string]any{
									"severity": "info",
								},
								"name":  "HighRequestLatency",
								"query": "job:request_latency_seconds:mean5m{job=\"myjob\"} > 0.5",
								"type":  "alerting",
							},
						},
					},
				},
			},
			res: RulesResult{
				Groups: []RuleGroup{
					{
						Name:     "example",
						File:     "/rules.yaml",
						Interval: 60,
						Rules: []any{
							AlertingRule{
								Alerts: []*Alert{},
								Annotations: model.LabelSet{
									"summary": "High request latency",
								},
								Labels: model.LabelSet{
									"severity": "info",
								},
								Duration:  600,
								Health:    RuleHealthGood,
								Name:      "HighRequestLatency",
								Query:     "job:request_latency_seconds:mean5m{job=\"myjob\"} > 0.5",
								LastError: "",
							},
						},
					},
				},
			},
		},

		{
			do:        doRules(nil),
			reqMethod: "GET",
			reqPath:   "/api/v1/rules",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doTargets(),
			reqMethod: "GET",
			reqPath:   "/api/v1/targets",
			inRes: map[string]any{
				"activeTargets": []map[string]any{
					{
						"discoveredLabels": map[string]string{
							"__address__":      "127.0.0.1:9090",
							"__metrics_path__": "/metrics",
							"__scheme__":       "http",
							"job":              "prometheus",
						},
						"labels": map[string]string{
							"instance": "127.0.0.1:9090",
							"job":      "prometheus",
						},
						"scrapePool":         "prometheus",
						"scrapeUrl":          "http://127.0.0.1:9090",
						"globalUrl":          "http://127.0.0.1:9090",
						"lastError":          "error while scraping target",
						"lastScrape":         testTime.UTC().Format(time.RFC3339Nano),
						"lastScrapeDuration": 0.001146115,
						"health":             "up",
					},
				},
				"droppedTargets": []map[string]any{
					{
						"discoveredLabels": map[string]string{
							"__address__":      "127.0.0.1:9100",
							"__metrics_path__": "/metrics",
							"__scheme__":       "http",
							"job":              "node",
						},
					},
				},
			},
			res: TargetsResult{
				Active: []ActiveTarget{
					{
						DiscoveredLabels: map[string]string{
							"__address__":      "127.0.0.1:9090",
							"__metrics_path__": "/metrics",
							"__scheme__":       "http",
							"job":              "prometheus",
						},
						Labels: model.LabelSet{
							"instance": "127.0.0.1:9090",
							"job":      "prometheus",
						},
						ScrapePool:         "prometheus",
						ScrapeURL:          "http://127.0.0.1:9090",
						GlobalURL:          "http://127.0.0.1:9090",
						LastError:          "error while scraping target",
						LastScrape:         testTime.UTC(),
						LastScrapeDuration: 0.001146115,
						Health:             HealthGood,
					},
				},
				Dropped: []DroppedTarget{
					{
						DiscoveredLabels: map[string]string{
							"__address__":      "127.0.0.1:9100",
							"__metrics_path__": "/metrics",
							"__scheme__":       "http",
							"job":              "node",
						},
					},
				},
			},
		},

		{
			do:        doTargets(),
			reqMethod: "GET",
			reqPath:   "/api/v1/targets",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do: doTargetsMetadata("{job=\"prometheus\"}", "go_goroutines", "1"),
			inRes: []map[string]any{
				{
					"target": map[string]any{
						"instance": "127.0.0.1:9090",
						"job":      "prometheus",
					},
					"type": "gauge",
					"help": "Number of goroutines that currently exist.",
					"unit": "",
				},
			},
			reqMethod: "GET",
			reqPath:   "/api/v1/targets/metadata",
			res: []MetricMetadata{
				{
					Target: map[string]string{
						"instance": "127.0.0.1:9090",
						"job":      "prometheus",
					},
					Type: "gauge",
					Help: "Number of goroutines that currently exist.",
					Unit: "",
				},
			},
		},

		{
			do:        doTargetsMetadata("{job=\"prometheus\"}", "go_goroutines", "1"),
			inErr:     errors.New("some error"),
			reqMethod: "GET",
			reqPath:   "/api/v1/targets/metadata",
			err:       errors.New("some error"),
		},

		{
			do: doMetadata("go_goroutines", "1"),
			inRes: map[string]any{
				"go_goroutines": []map[string]any{
					{
						"type": "gauge",
						"help": "Number of goroutines that currently exist.",
						"unit": "",
					},
				},
			},
			reqMethod: "GET",
			reqPath:   "/api/v1/metadata",
			res: map[string][]Metadata{
				"go_goroutines": {
					{
						Type: "gauge",
						Help: "Number of goroutines that currently exist.",
						Unit: "",
					},
				},
			},
		},

		{
			do:        doMetadata("", "1"),
			inErr:     errors.New("some error"),
			reqMethod: "GET",
			reqPath:   "/api/v1/metadata",
			err:       errors.New("some error"),
		},

		{
			do:        doTSDB(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/tsdb",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doTSDB(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/tsdb",
			inRes: map[string]any{
				"headStats": map[string]any{
					"numSeries":     18476,
					"numLabelPairs": 4301,
					"chunkCount":    72692,
					"minTime":       1634644800304,
					"maxTime":       1634650590304,
				},
				"seriesCountByMetricName": []any{
					map[string]any{
						"name":  "kubelet_http_requests_duration_seconds_bucket",
						"value": 1000,
					},
				},
				"labelValueCountByLabelName": []any{
					map[string]any{
						"name":  "__name__",
						"value": 200,
					},
				},
				"memoryInBytesByLabelName": []any{
					map[string]any{
						"name":  "id",
						"value": 4096,
					},
				},
				"seriesCountByLabelValuePair": []any{
					map[string]any{
						"name":  "job=kubelet",
						"value": 30000,
					},
				},
			},
			res: TSDBResult{
				HeadStats: TSDBHeadStats{
					NumSeries:     18476,
					NumLabelPairs: 4301,
					ChunkCount:    72692,
					MinTime:       1634644800304,
					MaxTime:       1634650590304,
				},
				SeriesCountByMetricName: []Stat{
					{
						Name:  "kubelet_http_requests_duration_seconds_bucket",
						Value: 1000,
					},
				},
				LabelValueCountByLabelName: []Stat{
					{
						Name:  "__name__",
						Value: 200,
					},
				},
				MemoryInBytesByLabelName: []Stat{
					{
						Name:  "id",
						Value: 4096,
					},
				},
				SeriesCountByLabelValuePair: []Stat{
					{
						Name:  "job=kubelet",
						Value: 30000,
					},
				},
			},
		},

		{
			do:        doTSDBBlocks(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/tsdb/blocks",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		// Empty blocks list.
		{
			do:        doTSDBBlocks(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/tsdb/blocks",
			inRes: map[string]any{
				"blocks": []any{},
			},
			res: TSDBBlocksResult{
				Blocks: []TSDBBlockMeta{},
			},
		},

		// A single success case covers the decode quirks in one round
		// trip: a fully populated block exercising every optional
		// stats and compaction field (including the compaction hint
		// Prometheus's OOO feature emits, CompactionHintFromOutOfOrder
		// upstream), plus a minimal uncompacted block with no stats
		// field at all.
		// The fully populated block's stats deliberately exceed 2^32:
		// narrowing any of the uint64 stats fields (which real blocks
		// do overflow past 32 bits) makes the expected literal below a
		// compile error and the decode a truncation failure. The
		// unknown fields must be ignored by the decoder: upstream grows
		// the block metadata over time (that history is why this
		// endpoint's types needed fixing), so older clients must
		// tolerate fields they don't know yet.
		{
			do:        doTSDBBlocks(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/tsdb/blocks",
			inRes: map[string]any{
				"blocks": []any{
					map[string]any{
						"ulid":    "01AAAAAAAAAAAAAAAAAAAAAA00",
						"minTime": 1750860000000,
						"maxTime": 1750867200000,
						"stats": map[string]any{
							"numSamples":                        9000000000,
							"numFloatSamples":                   5000000000,
							"numHistogramSamples":               4000000000,
							"numSeries":                         4400000000,
							"numChunks":                         4500000000,
							"numTombstones":                     4300000000,
							"someFutureStatUnknownToThisClient": 42,
						},
						"compaction": map[string]any{
							"level": 3,
							"sources": []any{
								"01AAAAAAAAAAAAAAAAAAAAAA01",
								"01AAAAAAAAAAAAAAAAAAAAAA02",
								"01AAAAAAAAAAAAAAAAAAAAAA03",
							},
							"deletable": true,
							"parents": []any{
								map[string]any{
									"ulid":    "01AAAAAAAAAAAAAAAAAAAAAA01",
									"minTime": 1750853000000,
									"maxTime": 1750860000000,
								},
								map[string]any{
									"ulid":    "01AAAAAAAAAAAAAAAAAAAAAA02",
									"minTime": 1750860000000,
									"maxTime": 1750867200000,
								},
							},
							"failed": true,
							"hints": []any{
								"from-out-of-order",
								"deduplication",
								"downsampling",
							},
						},
						"version":                            1,
						"someFutureFieldUnknownToThisClient": "ignored",
					},
					map[string]any{
						"ulid":    "01JZ8JKZY6XSK3PTDP9ZKRWT60",
						"minTime": 1750860620060,
						"maxTime": 1750867200000,
						"compaction": map[string]any{
							"level": 1,
							"sources": []any{
								"01JZ8JKZY6XSK3PTDP9ZKRWT60",
							},
						},
						"version": 1,
					},
				},
			},
			res: TSDBBlocksResult{
				Blocks: []TSDBBlockMeta{
					{
						ULID:    "01AAAAAAAAAAAAAAAAAAAAAA00",
						MinTime: 1750860000000,
						MaxTime: 1750867200000,
						Version: 1,
						Stats: TSDBBlockStats{
							NumSamples:          9000000000,
							NumFloatSamples:     5000000000,
							NumHistogramSamples: 4000000000,
							NumSeries:           4400000000,
							NumChunks:           4500000000,
							NumTombstones:       4300000000,
						},
						Compaction: TSDBBlockMetaCompaction{
							Level: 3,
							Sources: []string{
								"01AAAAAAAAAAAAAAAAAAAAAA01",
								"01AAAAAAAAAAAAAAAAAAAAAA02",
								"01AAAAAAAAAAAAAAAAAAAAAA03",
							},
							Deletable: true,
							Parents: []TSDBBlockDesc{
								{
									ULID:    "01AAAAAAAAAAAAAAAAAAAAAA01",
									MinTime: 1750853000000,
									MaxTime: 1750860000000,
								},
								{
									ULID:    "01AAAAAAAAAAAAAAAAAAAAAA02",
									MinTime: 1750860000000,
									MaxTime: 1750867200000,
								},
							},
							Failed: true,
							Hints:  []string{"from-out-of-order", "deduplication", "downsampling"},
						},
					},
					{
						ULID:    "01JZ8JKZY6XSK3PTDP9ZKRWT60",
						MinTime: 1750860620060,
						MaxTime: 1750867200000,
						Version: 1,
						Stats:   TSDBBlockStats{}, // zero values
						Compaction: TSDBBlockMetaCompaction{
							Level:   1,
							Sources: []string{"01JZ8JKZY6XSK3PTDP9ZKRWT60"},
						},
					},
				},
			},
		},

		{
			do:        doWalReply(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/walreplay",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doWalReply(),
			reqMethod: "GET",
			reqPath:   "/api/v1/status/walreplay",
			inRes: map[string]any{
				"min":     2,
				"max":     5,
				"current": 40,
			},
			res: WalReplayStatus{
				Min:     2,
				Max:     5,
				Current: 40,
			},
		},

		{
			do:        doQueryExemplars("tns_request_duration_seconds_bucket", testTime.Add(-1*time.Minute), testTime),
			reqMethod: "POST",
			reqPath:   "/api/v1/query_exemplars",
			inErr:     errors.New("some error"),
			err:       errors.New("some error"),
		},

		{
			do:        doQueryExemplars("tns_request_duration_seconds_bucket", testTime.Add(-1*time.Minute), testTime),
			reqMethod: "POST",
			reqPath:   "/api/v1/query_exemplars",
			inRes: []any{
				map[string]any{
					"seriesLabels": map[string]any{
						"__name__": "tns_request_duration_seconds_bucket",
						"instance": "app:80",
						"job":      "tns/app",
					},
					"exemplars": []any{
						map[string]any{
							"labels": map[string]any{
								"traceID": "19fd8c8a33975a23",
							},
							"value":     "0.003863295",
							"timestamp": model.TimeFromUnixNano(testTime.UnixNano()),
						},
						map[string]any{
							"labels": map[string]any{
								"traceID": "67f743f07cc786b0",
							},
							"value":     "0.001535405",
							"timestamp": model.TimeFromUnixNano(testTime.UnixNano()),
						},
					},
				},
			},
			res: []ExemplarQueryResult{
				{
					SeriesLabels: model.LabelSet{
						"__name__": "tns_request_duration_seconds_bucket",
						"instance": "app:80",
						"job":      "tns/app",
					},
					Exemplars: []Exemplar{
						{
							Labels:    model.LabelSet{"traceID": "19fd8c8a33975a23"},
							Value:     0.003863295,
							Timestamp: model.TimeFromUnixNano(testTime.UnixNano()),
						},
						{
							Labels:    model.LabelSet{"traceID": "67f743f07cc786b0"},
							Value:     0.001535405,
							Timestamp: model.TimeFromUnixNano(testTime.UnixNano()),
						},
					},
				},
			},
		},
		{
			do:        doFormatQuery("foo/bar"),
			reqMethod: "POST",
			reqPath:   "/api/v1/format_query",
			inRes:     "foo / bar",
			res:       "\"foo / bar\"",
		},
		{
			// FormatQuery returns the JSON-encoded string, so inner quotes are escaped.
			do:        doFormatQuery(`up{job="prometheus"}`),
			reqMethod: "POST",
			reqPath:   "/api/v1/format_query",
			inRes:     `up{job="prometheus"}`,
			res:       `"up{job=\"prometheus\"}"`,
		},
	}

	var tests []apiTest
	tests = append(tests, queryTests...)

	for i, test := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			tc.curTest = test

			res, warnings, infos, err := test.do()

			if (test.inWarnings == nil) != (warnings == nil) && !reflect.DeepEqual(test.inWarnings, warnings) {
				t.Fatalf("mismatch in warnings expected=%v actual=%v", test.inWarnings, warnings)
			}

			if (test.inInfos == nil) != (infos == nil) && !reflect.DeepEqual(test.inInfos, infos) {
				t.Fatalf("mismatch in infos expected=%v actual=%v", test.inInfos, infos)
			}

			if test.err != nil {
				if err == nil {
					t.Fatalf("expected error %q but got none", test.err)
				}
				if err.Error() != test.err.Error() {
					t.Errorf("unexpected error: want %s, got %s", test.err, err)
				}

				apiErr := &Error{}
				if ok := errors.As(err, &apiErr); ok {
					if apiErr.Detail != test.inRes {
						t.Errorf("%q should be %q", apiErr.Detail, test.inRes)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}

			if !reflect.DeepEqual(res, test.res) {
				t.Errorf("unexpected result: want %v, got %v", test.res, res)
			}
		})
	}
}

type testClient struct {
	*testing.T

	ch  chan apiClientTest
	req *http.Request
}

type apiClientTest struct {
	code             int
	response         any
	expectedBody     string
	expectedErr      *Error
	expectedWarnings Warnings
	expectedInfos    Infos
}

func (c *testClient) URL(_ string, _ map[string]string) *url.URL {
	return nil
}

func (c *testClient) Do(ctx context.Context, req *http.Request) (*http.Response, []byte, error) {
	if ctx == nil {
		c.Fatalf("context was not passed down")
	}
	if req != c.req {
		c.Fatalf("request was not passed down")
	}

	test := <-c.ch

	var b []byte
	var err error

	switch v := test.response.(type) {
	case string:
		b = []byte(v)
	default:
		b, err = gojson.Marshal(v)
		if err != nil {
			c.Fatal(err)
		}
	}

	resp := &http.Response{
		StatusCode: test.code,
	}

	return resp, b, nil
}

func TestAddOptionalURLParamsDurations(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		want url.Values
	}{
		{
			name: "whole seconds",
			opts: []Option{WithTimeout(5 * time.Second), WithLookbackDelta(2 * time.Minute)},
			want: url.Values{"timeout": {"5"}, "lookback_delta": {"120"}},
		},
		{
			name: "fractional seconds",
			opts: []Option{WithTimeout(1500 * time.Millisecond), WithLookbackDelta(2500 * time.Millisecond)},
			want: url.Values{"timeout": {"1.5"}, "lookback_delta": {"2.5"}},
		},
		{
			name: "microseconds",
			opts: []Option{WithTimeout(time.Microsecond)},
			want: url.Values{"timeout": {"0.000001"}},
		},
		{
			name: "unset",
			want: url.Values{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := addOptionalURLParams(url.Values{}, tc.opts)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("addOptionalURLParams() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAPIClientDo(t *testing.T) {
	tests := []apiClientTest{
		{
			code: http.StatusUnprocessableEntity,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`null`),
				ErrorType: ErrBadData,
				Error:     "failed",
			},
			expectedErr: &Error{
				Type: ErrBadData,
				Msg:  "failed",
			},
			expectedBody: `null`,
		},
		{
			code: http.StatusUnprocessableEntity,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`"test"`),
				ErrorType: ErrTimeout,
				Error:     "timed out",
			},
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
			expectedBody: `test`,
		},
		{
			code:     http.StatusInternalServerError,
			response: "500 error details",
			expectedErr: &Error{
				Type:   ErrServer,
				Msg:    "server error: 500",
				Detail: "500 error details",
			},
		},
		{
			code:     http.StatusNotFound,
			response: "404 error details",
			expectedErr: &Error{
				Type:   ErrClient,
				Msg:    "client error: 404",
				Detail: "404 error details",
			},
		},
		{
			code: http.StatusBadRequest,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`null`),
				ErrorType: ErrBadData,
				Error:     "end timestamp must not be before start time",
			},
			expectedErr: &Error{
				Type: ErrBadData,
				Msg:  "end timestamp must not be before start time",
			},
		},
		{
			code:     http.StatusUnprocessableEntity,
			response: "bad json",
			expectedErr: &Error{
				Type:   ErrClient,
				Msg:    "client error: 422",
				Detail: "bad json",
			},
		},
		{
			code: http.StatusUnprocessableEntity,
			response: &apiResponse{
				Status: "success",
				Data:   gojson.RawMessage(`"test"`),
			},
			expectedErr: &Error{
				Type: ErrBadResponse,
				Msg:  "inconsistent body for response code",
			},
		},
		{
			code: http.StatusUnprocessableEntity,
			response: &apiResponse{
				Status:    "success",
				Data:      gojson.RawMessage(`"test"`),
				ErrorType: ErrTimeout,
				Error:     "timed out",
			},
			expectedErr: &Error{
				Type: ErrBadResponse,
				Msg:  "inconsistent body for response code",
			},
		},
		{
			code: http.StatusOK,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`"test"`),
				ErrorType: ErrTimeout,
				Error:     "timed out",
			},
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
		},
		{
			code: http.StatusOK,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`"test"`),
				ErrorType: ErrTimeout,
				Error:     "timed out",
				Warnings:  []string{"a"},
			},
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
			expectedWarnings: []string{"a"},
		},
		{
			code: http.StatusOK,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`"test"`),
				ErrorType: ErrTimeout,
				Error:     "timed out",
				Infos:     []string{"b"},
			},
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
			expectedInfos: []string{"b"},
		},
		{
			code: http.StatusOK,
			response: &apiResponse{
				Status:    "error",
				Data:      gojson.RawMessage(`"test"`),
				ErrorType: ErrTimeout,
				Error:     "timed out",
				Warnings:  []string{"a"},
				Infos:     []string{"b"},
			},
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
			expectedWarnings: []string{"a"},
			expectedInfos:    []string{"b"},
		},
		{
			// A reverse proxy or auth gateway in front of Prometheus may
			// answer with a successful status code and an HTML page.
			code:     http.StatusOK,
			response: "<html><body>Please log in</body></html>",
			expectedErr: &Error{
				Type:   ErrBadResponse,
				Msg:    "invalid character '<' looking for beginning of value",
				Detail: "<html><body>Please log in</body></html>",
			},
		},
	}

	tc := &testClient{
		T:   t,
		ch:  make(chan apiClientTest, 1),
		req: &http.Request{},
	}
	client := &apiClientImpl{
		client: tc,
	}

	for i, test := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			tc.ch <- test

			into := gojson.RawMessage{}
			_, warnings, infos, err := client.Do(context.Background(), tc.req, &into)
			body := []byte(into)

			if test.expectedWarnings != nil {
				if !reflect.DeepEqual(test.expectedWarnings, warnings) {
					t.Fatalf("mismatch in warnings expected=%v actual=%v", test.expectedWarnings, warnings)
				}
			} else {
				if warnings != nil {
					t.Fatalf("unexpected warnings: %v", warnings)
				}
			}

			if test.expectedInfos != nil {
				if !reflect.DeepEqual(test.expectedInfos, infos) {
					t.Fatalf("mismatch in infos expected=%v actual=%v", test.expectedInfos, infos)
				}
			} else {
				if infos != nil {
					t.Fatalf("unexpected infos: %v", infos)
				}
			}

			if test.expectedErr != nil {
				if err == nil {
					t.Fatal("expected error, but got none")
				}

				if test.expectedErr.Error() != err.Error() {
					t.Fatalf("expected error:%v, but got:%v", test.expectedErr.Error(), err.Error())
				}

				if test.expectedErr.Detail != "" {
					apiErr := &Error{}
					if errors.As(err, &apiErr) {
						if apiErr.Detail != test.expectedErr.Detail {
							t.Fatalf("expected error detail :%v, but got:%v", apiErr.Detail, test.expectedErr.Detail)
						}
					} else {
						t.Fatalf("expected v1.Error instance, but got:%T", err)
					}
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error:%v", err)
			}
			if test.expectedBody != string(body) {
				t.Fatalf("expected body :%v, but got:%v", test.expectedBody, string(body))
			}
		})
	}
}

func TestSamplesJSONSerialization(t *testing.T) {
	tests := []struct {
		point    model.SamplePair
		expected string
	}{
		{
			point:    model.SamplePair{Timestamp: 0, Value: 0},
			expected: `[0,"0"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 1, Value: 20},
			expected: `[0.001,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 10, Value: 20},
			expected: `[0.01,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 100, Value: 20},
			expected: `[0.1,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 1001, Value: 20},
			expected: `[1.001,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 1010, Value: 20},
			expected: `[1.01,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 1100, Value: 20},
			expected: `[1.1,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 12345678123456555, Value: 20},
			expected: `[12345678123456.557,"20"]`, // stdlib json encoding loses float precision
		},
		{
			point:    model.SamplePair{Timestamp: -1, Value: 20},
			expected: `[-0.001,"20"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 0, Value: model.SampleValue(math.NaN())},
			expected: `[0,"NaN"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 0, Value: model.SampleValue(math.Inf(1))},
			expected: `[0,"+Inf"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 0, Value: model.SampleValue(math.Inf(-1))},
			expected: `[0,"-Inf"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 0, Value: model.SampleValue(1.2345678e6)},
			expected: `[0,"1234567.8"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 0, Value: 1.2345678e-6},
			expected: `[0,"0.0000012345678"]`,
		},
		{
			point:    model.SamplePair{Timestamp: 0, Value: 1.2345678e-67},
			expected: `[0,"0.00000000000000000000000000000000000000000000000000000000000000000012345678"]`, // stdlib json encoding does not write in exponent form
		},
	}

	for _, test := range tests {
		t.Run(test.expected, func(t *testing.T) {
			b, err := gojson.Marshal(test.point)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != test.expected {
				t.Fatalf("Mismatch marshal expected=%s actual=%s", test.expected, string(b))
			}

			// To test Unmarshal we will Unmarshal then re-Marshal this way we
			// can do a string compare, otherwise Nan values don't show equivalence
			// properly.
			var sp model.SamplePair
			if err = jsoniter.Unmarshal(b, &sp); err != nil {
				t.Fatal(err)
			}

			b, err = gojson.Marshal(sp)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != test.expected {
				t.Fatalf("Mismatch marshal expected=%s actual=%s", test.expected, string(b))
			}
		})
	}
}

func TestHistogramJSONSerialization(t *testing.T) {
	tests := []struct {
		name     string
		point    model.SampleHistogramPair
		expected string
	}{
		{
			name: "empty histogram",
			point: model.SampleHistogramPair{
				Timestamp: 0,
				Histogram: &model.SampleHistogram{},
			},
			expected: `[0,{"count":"0","sum":"0","buckets":null}]`, // buckets is not omitempty
		},
		{
			name: "histogram with NaN/Inf and no buckets",
			point: model.SampleHistogramPair{
				Timestamp: 0,
				Histogram: &model.SampleHistogram{
					Count: model.FloatString(math.NaN()),
					Sum:   model.FloatString(math.Inf(1)),
				},
			},
			expected: `[0,{"count":"NaN","sum":"+Inf","buckets":null}]`, // buckets is not omitempty
		},
		{
			name: "six-bucket histogram",
			point: model.SampleHistogramPair{
				Timestamp: 1,
				Histogram: &model.SampleHistogram{
					Count: 13.5,
					Sum:   3897.1,
					Buckets: model.HistogramBuckets{
						{
							Boundaries: 1,
							Lower:      -4870.992343051145,
							Upper:      -4466.7196729968955,
							Count:      1,
						},
						{
							Boundaries: 1,
							Lower:      -861.0779292198035,
							Upper:      -789.6119426088657,
							Count:      2,
						},
						{
							Boundaries: 1,
							Lower:      -558.3399591246119,
							Upper:      -512,
							Count:      3,
						},
						{
							Boundaries: 0,
							Lower:      2048,
							Upper:      2233.3598364984477,
							Count:      1.5,
						},
						{
							Boundaries: 0,
							Lower:      2896.3093757400984,
							Upper:      3158.4477704354626,
							Count:      2.5,
						},
						{
							Boundaries: 0,
							Lower:      4466.7196729968955,
							Upper:      4870.992343051145,
							Count:      3.5,
						},
					},
				},
			},
			expected: `[0.001,{"count":"13.5","sum":"3897.1","buckets":[[1,"-4870.992343051145","-4466.7196729968955","1"],[1,"-861.0779292198035","-789.6119426088657","2"],[1,"-558.3399591246119","-512","3"],[0,"2048","2233.3598364984477","1.5"],[0,"2896.3093757400984","3158.4477704354626","2.5"],[0,"4466.7196729968955","4870.992343051145","3.5"]]}]`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b, err := gojson.Marshal(test.point)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != test.expected {
				t.Fatalf("Mismatch marshal expected=%s actual=%s", test.expected, string(b))
			}

			// To test Unmarshal we will Unmarshal then re-Marshal. This way we
			// can do a string compare, otherwise NaN values don't show equivalence
			// properly.
			var sp model.SampleHistogramPair
			if err = jsoniter.Unmarshal(b, &sp); err != nil {
				t.Fatal(err)
			}

			b, err = gojson.Marshal(sp)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != test.expected {
				t.Fatalf("Mismatch marshal expected=%s actual=%s", test.expected, string(b))
			}
		})
	}
}

func TestSampleStreamJSONSerialization(t *testing.T) {
	floats, histograms := generateData(1, 5)

	tests := []struct {
		name         string
		stream       model.SampleStream
		expectedJSON string
	}{
		{
			"floats",
			*floats[0],
			`{"metric":{"__name__":"timeseries_0","foo":"bar"},"values":[[1677587259.055,"1"],[1677587244.055,"2"],[1677587229.055,"3"],[1677587214.055,"4"],[1677587199.055,"5"]]}`,
		},
		{
			"histograms",
			*histograms[0],
			`{"metric":{"__name__":"timeseries_0","foo":"bar"},"histograms":[[1677587259.055,{"count":"13.5","sum":"0.1","buckets":[[1,"-4870.992343051145","-4466.7196729968955","1"],[1,"-861.0779292198035","-789.6119426088657","2"],[1,"-558.3399591246119","-512","3"],[0,"2048","2233.3598364984477","1.5"],[0,"2896.3093757400984","3158.4477704354626","2.5"],[0,"4466.7196729968955","4870.992343051145","3.5"]]}],[1677587244.055,{"count":"27","sum":"0.2","buckets":[[1,"-4870.992343051145","-4466.7196729968955","2"],[1,"-861.0779292198035","-789.6119426088657","4"],[1,"-558.3399591246119","-512","6"],[0,"2048","2233.3598364984477","3"],[0,"2896.3093757400984","3158.4477704354626","5"],[0,"4466.7196729968955","4870.992343051145","7"]]}],[1677587229.055,{"count":"40.5","sum":"0.30000000000000004","buckets":[[1,"-4870.992343051145","-4466.7196729968955","3"],[1,"-861.0779292198035","-789.6119426088657","6"],[1,"-558.3399591246119","-512","9"],[0,"2048","2233.3598364984477","4.5"],[0,"2896.3093757400984","3158.4477704354626","7.5"],[0,"4466.7196729968955","4870.992343051145","10.5"]]}],[1677587214.055,{"count":"54","sum":"0.4","buckets":[[1,"-4870.992343051145","-4466.7196729968955","4"],[1,"-861.0779292198035","-789.6119426088657","8"],[1,"-558.3399591246119","-512","12"],[0,"2048","2233.3598364984477","6"],[0,"2896.3093757400984","3158.4477704354626","10"],[0,"4466.7196729968955","4870.992343051145","14"]]}],[1677587199.055,{"count":"67.5","sum":"0.5","buckets":[[1,"-4870.992343051145","-4466.7196729968955","5"],[1,"-861.0779292198035","-789.6119426088657","10"],[1,"-558.3399591246119","-512","15"],[0,"2048","2233.3598364984477","7.5"],[0,"2896.3093757400984","3158.4477704354626","12.5"],[0,"4466.7196729968955","4870.992343051145","17.5"]]}]]}`,
		},
		{
			"both",
			model.SampleStream{
				Metric:     floats[0].Metric,
				Values:     floats[0].Values,
				Histograms: histograms[0].Histograms,
			},
			`{"metric":{"__name__":"timeseries_0","foo":"bar"},"values":[[1677587259.055,"1"],[1677587244.055,"2"],[1677587229.055,"3"],[1677587214.055,"4"],[1677587199.055,"5"]],"histograms":[[1677587259.055,{"count":"13.5","sum":"0.1","buckets":[[1,"-4870.992343051145","-4466.7196729968955","1"],[1,"-861.0779292198035","-789.6119426088657","2"],[1,"-558.3399591246119","-512","3"],[0,"2048","2233.3598364984477","1.5"],[0,"2896.3093757400984","3158.4477704354626","2.5"],[0,"4466.7196729968955","4870.992343051145","3.5"]]}],[1677587244.055,{"count":"27","sum":"0.2","buckets":[[1,"-4870.992343051145","-4466.7196729968955","2"],[1,"-861.0779292198035","-789.6119426088657","4"],[1,"-558.3399591246119","-512","6"],[0,"2048","2233.3598364984477","3"],[0,"2896.3093757400984","3158.4477704354626","5"],[0,"4466.7196729968955","4870.992343051145","7"]]}],[1677587229.055,{"count":"40.5","sum":"0.30000000000000004","buckets":[[1,"-4870.992343051145","-4466.7196729968955","3"],[1,"-861.0779292198035","-789.6119426088657","6"],[1,"-558.3399591246119","-512","9"],[0,"2048","2233.3598364984477","4.5"],[0,"2896.3093757400984","3158.4477704354626","7.5"],[0,"4466.7196729968955","4870.992343051145","10.5"]]}],[1677587214.055,{"count":"54","sum":"0.4","buckets":[[1,"-4870.992343051145","-4466.7196729968955","4"],[1,"-861.0779292198035","-789.6119426088657","8"],[1,"-558.3399591246119","-512","12"],[0,"2048","2233.3598364984477","6"],[0,"2896.3093757400984","3158.4477704354626","10"],[0,"4466.7196729968955","4870.992343051145","14"]]}],[1677587199.055,{"count":"67.5","sum":"0.5","buckets":[[1,"-4870.992343051145","-4466.7196729968955","5"],[1,"-861.0779292198035","-789.6119426088657","10"],[1,"-558.3399591246119","-512","15"],[0,"2048","2233.3598364984477","7.5"],[0,"2896.3093757400984","3158.4477704354626","12.5"],[0,"4466.7196729968955","4870.992343051145","17.5"]]}]]}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b, err := jsoniter.Marshal(test.stream)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != test.expectedJSON {
				t.Fatalf("Mismatch marshal expected=%s actual=%s", test.expectedJSON, string(b))
			}

			var stream model.SampleStream
			if err = jsoniter.Unmarshal(b, &stream); err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(test.stream, stream) {
				t.Fatalf("Mismatch after unmarshal expected=%#v actual=%#v", test.stream, stream)
			}
		})
	}
}

type httpTestClient struct {
	client http.Client
}

func (c *httpTestClient) URL(_ string, _ map[string]string) *url.URL {
	return nil
}

func (c *httpTestClient) Do(ctx context.Context, req *http.Request) (*http.Response, []byte, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, nil, err
	}

	var body []byte
	done := make(chan struct{})
	go func() {
		body, err = io.ReadAll(resp.Body)
		close(done)
	}()

	select {
	case <-ctx.Done():
		<-done
		err = resp.Body.Close()
		if err == nil {
			err = ctx.Err()
		}
	case <-done:
	}

	return resp, body, err
}

func TestDoGetFallback(t *testing.T) {
	v := url.Values{"a": []string{"1", "2"}}

	type testResponse struct {
		Values string
		Method string
	}

	// Start a local HTTP server.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.ParseForm()
		testResp, _ := gojson.Marshal(&testResponse{
			Values: req.Form.Encode(),
			Method: req.Method,
		})

		apiResp := &apiResponse{
			Data: gojson.RawMessage(testResp),
		}

		body, _ := gojson.Marshal(apiResp)

		if req.Method == http.MethodPost {
			if req.URL.Path == "/blockPost403" {
				http.Error(w, string(body), http.StatusForbidden)
				return
			}
		}

		if req.Method == http.MethodPost {
			if req.URL.Path == "/blockPost405" {
				http.Error(w, string(body), http.StatusMethodNotAllowed)
				return
			}
		}

		if req.Method == http.MethodPost {
			if req.URL.Path == "/blockPost501" {
				http.Error(w, string(body), http.StatusNotImplemented)
				return
			}
		}

		w.Write(body)
	}))
	// Close the server when test finishes.
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &httpTestClient{client: *server.Client()}
	api := &apiClientImpl{
		client: client,
	}

	// Do a post, and ensure that the post succeeds.
	resp := &testResponse{}
	_, _, _, err = api.DoGetFallback(context.TODO(), u, v, resp)
	if err != nil {
		t.Fatalf("Error doing local request: %v", err)
	}
	if resp.Method != http.MethodPost {
		t.Fatalf("Mismatch method: %#v", resp)
	}
	if resp.Values != v.Encode() {
		t.Fatalf("Mismatch in values")
	}

	// Do a fallback to a get on 403.
	u.Path = "/blockPost403"
	resp = &testResponse{}
	_, _, _, err = api.DoGetFallback(context.TODO(), u, v, resp)
	if err != nil {
		t.Fatalf("Error doing local request: %v", err)
	}
	if resp.Method != http.MethodGet {
		t.Fatalf("Mismatch method")
	}
	if resp.Values != v.Encode() {
		t.Fatalf("Mismatch in values")
	}

	// Do a fallback to a get on 405.
	u.Path = "/blockPost405"
	resp = &testResponse{}
	_, _, _, err = api.DoGetFallback(context.TODO(), u, v, resp)
	if err != nil {
		t.Fatalf("Error doing local request: %v", err)
	}
	if resp.Method != http.MethodGet {
		t.Fatalf("Mismatch method")
	}
	if resp.Values != v.Encode() {
		t.Fatalf("Mismatch in values")
	}

	// Do a fallback to a get on 501.
	u.Path = "/blockPost501"
	resp = &testResponse{}
	_, _, _, err = api.DoGetFallback(context.TODO(), u, v, resp)
	if err != nil {
		t.Fatalf("Error doing local request: %v", err)
	}
	if resp.Method != http.MethodGet {
		t.Fatalf("Mismatch method")
	}
	if resp.Values != v.Encode() {
		t.Fatalf("Mismatch in values")
	}
}

func TestRulesResultReuse(t *testing.T) {
	const first = `{"groups":[{"name":"old","rules":[{"type":"recording","name":"old_rate"}]}]}`
	for _, next := range []string{
		`{"groups":[{"name":"new","rules":[{"type":"alerting","name":"Down"}]}]}`,
		`{"groups":[{"name":"new","rules":[]}]}`,
	} {
		var reused, fresh RulesResult
		if err := gojson.Unmarshal([]byte(first), &reused); err != nil {
			t.Fatal(err)
		}
		if err := gojson.Unmarshal([]byte(next), &reused); err != nil {
			t.Fatal(err)
		}
		if err := gojson.Unmarshal([]byte(next), &fresh); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(reused, fresh) {
			t.Errorf("decoding %s retained rules from the previous response: got %+v, want %+v", next, reused, fresh)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestAPIClientDoStream(t *testing.T) {
	tests := []struct {
		name                string
		code                int
		body                string
		into                func() any
		expectedErr         *Error
		expectedErrContains string
		expectedWarnings    Warnings
		expectedInfos       Infos
		checkInto           func(t *testing.T, into any)
	}{
		{
			name:             "200 matrix float streaming",
			code:             http.StatusOK,
			body:             `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[[1677587259.055,"1"],[1677587274.055,"2"]]}]},"warnings":["w1"],"infos":["i1"]}` + "\n  ",
			into:             func() any { return &queryResult{} },
			expectedWarnings: Warnings{"w1"},
			expectedInfos:    Infos{"i1"},
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				mv, ok := qr.v.(model.Matrix)
				if !ok {
					t.Fatalf("expected model.Matrix, got %T", qr.v)
				}
				if len(mv) != 1 || len(mv[0].Values) != 2 || mv[0].Values[1].Value != 2 {
					t.Fatalf("unexpected matrix: %#v", mv)
				}
			},
		},
		{
			name: "200 vector streaming",
			code: http.StatusOK,
			body: `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up"},"value":[1677587259,"1"]}]}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				vv, ok := qr.v.(model.Vector)
				if !ok || len(vv) != 1 || vv[0].Value != 1 {
					t.Fatalf("unexpected vector: %#v", qr.v)
				}
			},
		},
		{
			name: "200 scalar streaming",
			code: http.StatusOK,
			body: `{"status":"success","data":{"resultType":"scalar","result":[1677587259,"42"]}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				sv, ok := qr.v.(*model.Scalar)
				if !ok || sv.Value != 42 {
					t.Fatalf("unexpected scalar: %#v", qr.v)
				}
			},
		},
		{
			name: "200 string streaming",
			code: http.StatusOK,
			body: `{"status":"success","data":{"resultType":"string","result":[1677587259,"hello"]}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				sv, ok := qr.v.(*model.String)
				if !ok || sv.Value != "hello" {
					t.Fatalf("unexpected string: %#v", qr.v)
				}
			},
		},
		{
			name: "200 queryResult with result before resultType",
			code: http.StatusOK,
			body: `{"status":"success","data":{"result":[{"metric":{"__name__":"up"},"value":[1677587259,"3"]}],"resultType":"vector"}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				vv, ok := qr.v.(model.Vector)
				if !ok || len(vv) != 1 || vv[0].Value != 3 {
					t.Fatalf("unexpected vector: %#v", qr.v)
				}
			},
		},
		{
			name: "200 series slice streaming",
			code: http.StatusOK,
			body: `{"status":"success","data":[{"__name__":"up","job":"prom"},{"__name__":"down","job":"prom"}]}`,
			into: func() any { return &[]model.LabelSet{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				got := *into.(*[]model.LabelSet)
				if len(got) != 2 || got[0]["__name__"] != "up" || got[1]["__name__"] != "down" {
					t.Fatalf("unexpected series: %#v", got)
				}
			},
		},
		{
			name: "200 label values empty and unknown envelope field",
			code: http.StatusOK,
			body: `{"status":"success","extra":{"nested":[1,2,{"a":"b"}]},"data":[]}`,
			into: func() any { return &model.LabelValues{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				got := *into.(*model.LabelValues)
				if got == nil || len(got) != 0 {
					t.Fatalf("expected non-nil empty LabelValues, got: %#v", got)
				}
			},
		},
		{
			name: "204 no content with nil into",
			code: http.StatusNoContent,
			body: "",
			into: func() any { return nil },
		},
		{
			name: "200 nil into skips data",
			code: http.StatusOK,
			body: `{"status":"success","data":{"ignored":[1,2,3]}}`,
			into: func() any { return nil },
		},
		{
			name: "200 invalid resultType still captures trailing warnings and infos",
			code: http.StatusOK,
			body: `{"status":"success","data":{"resultType":"bogus","result":[]},"warnings":["warn-after-data"],"infos":["info-after-data"]}`,
			into: func() any { return &queryResult{} },
			expectedErr: &Error{
				Type: ErrBadResponse,
				Msg:  `unknown value type "bogus"`,
			},
			expectedWarnings: Warnings{"warn-after-data"},
			expectedInfos:    Infos{"info-after-data"},
		},
		{
			name: "200 invalid slice element still captures trailing warnings and infos",
			code: http.StatusOK,
			body: `{"status":"success","data":["ok",123,"still-ok"],"warnings":["w-slice"],"infos":["i-slice"]}`,
			into: func() any { return &model.LabelValues{} },
			expectedErr: &Error{
				Type: ErrBadResponse,
			},
			expectedErrContains: "cannot unmarshal number",
			expectedWarnings:    Warnings{"w-slice"},
			expectedInfos:       Infos{"i-slice"},
		},
		{
			name: "200 invalid LabelSet slice element still captures trailing warnings and infos",
			code: http.StatusOK,
			body: `{"status":"success","data":[{"__name__":"up"},{"":"bad"}],"warnings":["w-series"],"infos":["i-series"]}`,
			into: func() any { return &[]model.LabelSet{} },
			expectedErr: &Error{
				Type: ErrBadResponse,
			},
			expectedErrContains: "is not a valid label name",
			expectedWarnings:    Warnings{"w-series"},
			expectedInfos:       Infos{"i-series"},
		},
		{
			name: "200 trailing garbage rejected",
			code: http.StatusOK,
			body: `{"status":"success","data":null} garbage`,
			into: func() any { return &gojson.RawMessage{} },
			expectedErr: &Error{
				Type: ErrBadResponse,
				Msg:  "invalid character 'g' looking for beginning of value",
			},
		},
		{
			name: "200 non-JSON HTML response preserves detail",
			code: http.StatusOK,
			body: "<html><body>Please log in</body></html>",
			into: func() any { return &gojson.RawMessage{} },
			expectedErr: &Error{
				Type:   ErrBadResponse,
				Msg:    "invalid character '<' looking for beginning of value",
				Detail: "<html><body>Please log in</body></html>",
			},
		},
		{
			name: "422 api error",
			code: http.StatusUnprocessableEntity,
			body: `{"status":"error","errorType":"bad_data","error":"failed","warnings":["w"]}`,
			into: func() any { return &queryResult{} },
			expectedErr: &Error{
				Type: ErrBadData,
				Msg:  "failed",
			},
			expectedWarnings: Warnings{"w"},
		},
		{
			name: "422 bad json preserves detail",
			code: http.StatusUnprocessableEntity,
			body: "bad json",
			into: func() any { return &queryResult{} },
			expectedErr: &Error{
				Type:   ErrClient,
				Msg:    "client error: 422",
				Detail: "bad json",
			},
		},
		{
			name: "503 server error preserves detail",
			code: http.StatusServiceUnavailable,
			body: "service unavailable body",
			into: func() any { return &queryResult{} },
			expectedErr: &Error{
				Type:   ErrServer,
				Msg:    "server error: 503",
				Detail: "service unavailable body",
			},
		},
		{
			name: "200 status error with warnings and infos",
			code: http.StatusOK,
			body: `{"status":"error","errorType":"timeout","error":"timed out","warnings":["a"],"infos":["b"]}`,
			into: func() any { return &gojson.RawMessage{} },
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
			expectedWarnings: Warnings{"a"},
			expectedInfos:    Infos{"b"},
		},
		{
			name: "200 status error with data null into queryResult",
			code: http.StatusOK,
			body: `{"status":"error","errorType":"timeout","error":"timed out","data":null,"warnings":["w"]}`,
			into: func() any { return &queryResult{} },
			expectedErr: &Error{
				Type: ErrTimeout,
				Msg:  "timed out",
			},
			expectedWarnings: Warnings{"w"},
		},
		{
			name: "200 status success with data null into queryResult",
			code: http.StatusOK,
			body: `{"status":"success","data":null}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				if qr.v != nil {
					t.Fatalf("expected nil queryResult value, got %#v", qr.v)
				}
			},
		},
		{
			name: "200 top-level null",
			code: http.StatusOK,
			body: `null`,
			into: func() any { return &queryResult{} },
		},
		{
			name: "200 top-level null with trailing garbage rejected",
			code: http.StatusOK,
			body: `null garbage`,
			into: func() any { return &queryResult{} },
			expectedErr: &Error{
				Type: ErrBadResponse,
				Msg:  "invalid character 'g' looking for beginning of value",
			},
		},
		{
			name: "200 vector with null element",
			code: http.StatusOK,
			body: `{"status":"success","data":{"resultType":"vector","result":[null]}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				vv, ok := qr.v.(model.Vector)
				if !ok || len(vv) != 1 || vv[0] != nil {
					t.Fatalf("expected [nil] vector, got %#v", qr.v)
				}
			},
		},
		{
			name: "200 matrix with null element",
			code: http.StatusOK,
			body: `{"status":"success","data":{"resultType":"matrix","result":[null]}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				mv, ok := qr.v.(model.Matrix)
				if !ok || len(mv) != 1 || mv[0] != nil {
					t.Fatalf("expected [nil] matrix, got %#v", qr.v)
				}
			},
		},
		{
			name: "200 duplicate result key after resultType uses latest result",
			code: http.StatusOK,
			body: `{"status":"success","data":{"result":[{"metric":{"__name__":"old"},"value":[1677587259,"1"]}],"resultType":"vector","result":[{"metric":{"__name__":"new"},"value":[1677587259,"2"]}]}}`,
			into: func() any { return &queryResult{} },
			checkInto: func(t *testing.T, into any) {
				t.Helper()
				qr := into.(*queryResult)
				vv, ok := qr.v.(model.Vector)
				if !ok || len(vv) != 1 || vv[0].Metric[model.MetricNameLabel] != "new" || vv[0].Value != 2 {
					t.Fatalf("expected latest result 'new'=2, got %#v", qr.v)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var bodyClosed atomic.Bool
			baseClient, err := api.NewClient(api.Config{
				Address: "http://example.com",
				RoundTripper: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.code,
						Header:     make(http.Header),
						Body: &trackingReadCloser{
							Reader: strings.NewReader(tc.body),
							onClose: func() {
								bodyClosed.Store(true)
							},
						},
					}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}

			client := &apiClientImpl{client: baseClient}
			req, err := http.NewRequest(http.MethodGet, "http://example.com/api/v1/query", nil)
			if err != nil {
				t.Fatal(err)
			}

			into := tc.into()
			_, warnings, infos, err := client.Do(context.Background(), req, into)

			if !bodyClosed.Load() {
				t.Fatalf("expected response body to be closed")
			}
			if !reflect.DeepEqual(tc.expectedWarnings, warnings) {
				t.Fatalf("warnings = %v, want %v", warnings, tc.expectedWarnings)
			}
			if !reflect.DeepEqual(tc.expectedInfos, infos) {
				t.Fatalf("infos = %v, want %v", infos, tc.expectedInfos)
			}

			if tc.expectedErr != nil {
				if err == nil {
					t.Fatalf("expected error %v, got nil", tc.expectedErr)
				}
				var apiErr *Error
				if !errors.As(err, &apiErr) {
					t.Fatalf("expected *v1.Error, got %T: %v", err, err)
				}
				if apiErr.Type != tc.expectedErr.Type || apiErr.Detail != tc.expectedErr.Detail {
					t.Fatalf("error = %#v, want %#v", apiErr, tc.expectedErr)
				}
				if tc.expectedErrContains != "" {
					if !strings.Contains(apiErr.Msg, tc.expectedErrContains) {
						t.Fatalf("error msg = %q, want substring %q", apiErr.Msg, tc.expectedErrContains)
					}
				} else if apiErr.Msg != tc.expectedErr.Msg {
					t.Fatalf("error = %#v, want %#v", apiErr, tc.expectedErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.checkInto != nil {
				tc.checkInto(t, into)
			}
		})
	}
}

type trackingReadCloser struct {
	io.Reader
	onClose func()
}

func (r *trackingReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

type blockingStreamBody struct {
	readStarted chan struct{}
	closed      chan struct{}
	startOnce   sync.Once
	closeOnce   sync.Once
}

func (b *blockingStreamBody) Read(_ []byte) (int, error) {
	b.startOnce.Do(func() {
		close(b.readStarted)
	})
	<-b.closed
	return 0, io.EOF
}

func (b *blockingStreamBody) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
	})
	return nil
}

type errReader struct {
	err error
}

func (e errReader) Read(_ []byte) (int, error) { return 0, e.err }
func (e errReader) Close() error               { return nil }

func TestAPIClientStreamContextCancellation(t *testing.T) {
	t.Run("slow HTTP server cancels promptly", func(t *testing.T) {
		serverDone := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"success","data":`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-serverDone
		}))
		defer func() {
			close(serverDone)
			ts.Close()
		}()

		baseClient, err := api.NewClient(api.Config{Address: ts.URL})
		if err != nil {
			t.Fatal(err)
		}
		promAPI := NewAPI(baseClient)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, _, _, err = promAPI.Query(ctx, "up", time.Now())
		elapsed := time.Since(start)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Query did not return promptly on cancellation: took %v", elapsed)
		}
	})

	t.Run("custom RoundTripper ignoring req.Context cancels via AfterFunc", func(t *testing.T) {
		body := &blockingStreamBody{
			readStarted: make(chan struct{}),
			closed:      make(chan struct{}),
		}
		defer body.Close()

		baseClient, err := api.NewClient(api.Config{
			Address: "http://example.com",
			RoundTripper: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		promAPI := NewAPI(baseClient)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-body.readStarted:
				cancel()
			case <-ctx.Done():
			}
		}()

		errCh := make(chan error, 1)
		go func() {
			_, _, _, qErr := promAPI.Query(ctx, "up", time.Now())
			errCh <- qErr
		}()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Query did not return promptly after context cancellation")
		}
	})

	t.Run("underlying read error is returned unwrapped", func(t *testing.T) {
		sentinelErr := errors.New("connection reset by peer")
		baseClient, err := api.NewClient(api.Config{
			Address: "http://example.com",
			RoundTripper: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       errReader{err: sentinelErr},
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		promAPI := NewAPI(baseClient)

		_, _, _, err = promAPI.Query(context.Background(), "up", time.Now())
		if !errors.Is(err, sentinelErr) {
			t.Fatalf("expected %v, got: %v", sentinelErr, err)
		}
	})
}

func TestAPIClientStreamKeepAlive(t *testing.T) {
	var newConns atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1677587259,"1"]}}` + "\n"))
	}))
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	ts.Start()
	defer ts.Close()

	baseClient, err := api.NewClient(api.Config{
		Address: ts.URL,
		Client:  ts.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	promAPI := NewAPI(baseClient)

	for i := range 5 {
		v, _, _, err := promAPI.Query(context.Background(), "1", time.Now())
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if sv, ok := v.(*model.Scalar); !ok || sv.Value != 1 {
			t.Fatalf("request %d unexpected result: %#v", i, v)
		}
	}

	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 reused TCP connection across 5 requests, got %d", got)
	}
}

type nonStreamingClient struct {
	baseURL *url.URL
	status  int
	body    []byte
	doCalls int
}

func (c *nonStreamingClient) URL(ep string, _ map[string]string) *url.URL {
	u := *c.baseURL
	u.Path = ep
	return &u
}

func (c *nonStreamingClient) Do(_ context.Context, _ *http.Request) (*http.Response, []byte, error) {
	c.doCalls++
	return &http.Response{StatusCode: c.status}, c.body, nil
}

func TestAPIClientNonStreamingFallback(t *testing.T) {
	u, err := url.Parse("http://example.com")
	if err != nil {
		t.Fatal(err)
	}

	// Ensure nonStreamingClient does NOT implement api.StreamClient.
	var c api.Client = &nonStreamingClient{
		baseURL: u,
		status:  http.StatusOK,
		body:    []byte(`{"status":"success","data":{"resultType":"scalar","result":[1677587259,"7"]}}`),
	}
	if _, ok := c.(api.StreamClient); ok {
		t.Fatal("nonStreamingClient must not implement api.StreamClient")
	}

	promAPI := NewAPI(c)
	v, _, _, err := promAPI.Query(context.Background(), "7", time.Now())
	if err != nil {
		t.Fatalf("Query with non-streaming client failed: %v", err)
	}
	if sv, ok := v.(*model.Scalar); !ok || sv.Value != 7 {
		t.Fatalf("unexpected result: %#v", v)
	}
	if c.(*nonStreamingClient).doCalls != 1 {
		t.Fatalf("expected 1 Do call, got %d", c.(*nonStreamingClient).doCalls)
	}
}
