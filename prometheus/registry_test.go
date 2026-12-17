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

// Copyright (c) 2013, The Prometheus Authors
// All rights reserved.
//
// Use of this source code is governed by a BSD-style license that can be found
// in the LICENSE file.

package prometheus_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"go.uber.org/goleak"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// uncheckedCollector wraps a Collector but its Describe method yields no Desc.
type uncheckedCollector struct {
	c prometheus.Collector
}

func (u uncheckedCollector) Describe(_ chan<- *prometheus.Desc) {}
func (u uncheckedCollector) Collect(c chan<- prometheus.Metric) {
	u.c.Collect(c)
}

func testHandler(t testing.TB) {
	// TODO(beorn7): This test is a bit too "end-to-end". It tests quite a
	// few moving parts that are not strongly coupled. They could/should be
	// tested separately. However, the changes planned for v2 will
	// require a major rework of this test anyway, at which time I will
	// structure it in a better way.

	metricVec := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "name",
			Help:        "docstring",
			ConstLabels: prometheus.Labels{"constname": "constvalue"},
		},
		[]string{"labelname"},
	)

	metricVec.WithLabelValues("val1").Inc()
	metricVec.WithLabelValues("val2").Inc()

	externalMetricFamily := &dto.MetricFamily{
		Name: new("externalname"),
		Help: new("externaldocstring"),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("externalconstname"),
						Value: new("externalconstvalue"),
					},
					{
						Name:  new("externallabelname"),
						Value: new("externalval1"),
					},
				},
				Counter: &dto.Counter{
					Value: proto.Float64(1),
				},
			},
		},
	}
	externalBuf := &bytes.Buffer{}
	enc := expfmt.NewEncoder(externalBuf, expfmt.NewFormat(expfmt.TypeProtoDelim))
	if err := enc.Encode(externalMetricFamily); err != nil {
		t.Fatal(err)
	}
	externalMetricFamilyAsBytes := externalBuf.Bytes()
	externalMetricFamilyAsText := []byte(`# HELP externalname externaldocstring
# TYPE externalname counter
externalname{externalconstname="externalconstvalue",externallabelname="externalval1"} 1
`)
	externalMetricFamilyAsProtoText := []byte(`name: "externalname"
help: "externaldocstring"
type: COUNTER
metric: <
  label: <
    name: "externalconstname"
    value: "externalconstvalue"
  >
  label: <
    name: "externallabelname"
    value: "externalval1"
  >
  counter: <
    value: 1
  >
>

`)
	externalMetricFamilyAsProtoCompactText := []byte(`name:"externalname" help:"externaldocstring" type:COUNTER metric:<label:<name:"externalconstname" value:"externalconstvalue" > label:<name:"externallabelname" value:"externalval1" > counter:<value:1 > >`)
	externalMetricFamilyAsProtoCompactText = append(externalMetricFamilyAsProtoCompactText, []byte(" \n")...)

	expectedMetricFamily := &dto.MetricFamily{
		Name: new("name"),
		Help: new("docstring"),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("constname"),
						Value: new("constvalue"),
					},
					{
						Name:  new("labelname"),
						Value: new("val1"),
					},
				},
				Counter: &dto.Counter{
					Value:            proto.Float64(1),
					CreatedTimestamp: timestamppb.New(time.Now()),
				},
			},
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("constname"),
						Value: new("constvalue"),
					},
					{
						Name:  new("labelname"),
						Value: new("val2"),
					},
				},
				Counter: &dto.Counter{
					Value:            proto.Float64(1),
					CreatedTimestamp: timestamppb.New(time.Now()),
				},
			},
		},
	}
	buf := &bytes.Buffer{}
	enc = expfmt.NewEncoder(buf, expfmt.NewFormat(expfmt.TypeProtoDelim))
	if err := enc.Encode(expectedMetricFamily); err != nil {
		t.Fatal(err)
	}
	expectedMetricFamilyAsBytes := buf.Bytes()
	expectedMetricFamilyAsText := []byte(`# HELP name docstring
# TYPE name counter
name{constname="constvalue",labelname="val1"} 1
name{constname="constvalue",labelname="val2"} 1
`)
	expectedMetricFamilyAsProtoText := []byte(`name: "name"
help: "docstring"
type: COUNTER
metric: <
  label: <
    name: "constname"
    value: "constvalue"
  >
  label: <
    name: "labelname"
    value: "val1"
  >
  counter: <
    value: 1
  >
>
metric: <
  label: <
    name: "constname"
    value: "constvalue"
  >
  label: <
    name: "labelname"
    value: "val2"
  >
  counter: <
    value: 1
  >
>

`)
	expectedMetricFamilyAsProtoCompactText := []byte(`name:"name" help:"docstring" type:COUNTER metric:<label:<name:"constname" value:"constvalue" > label:<name:"labelname" value:"val1" > counter:<value:1 > > metric:<label:<name:"constname" value:"constvalue" > label:<name:"labelname" value:"val2" > counter:<value:1 > >`)
	expectedMetricFamilyAsProtoCompactText = append(expectedMetricFamilyAsProtoCompactText, []byte(" \n")...)

	externalMetricFamilyWithSameName := &dto.MetricFamily{
		Name: new("name"),
		Help: new("docstring"),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("constname"),
						Value: new("constvalue"),
					},
					{
						Name:  new("labelname"),
						Value: new("different_val"),
					},
				},
				Counter: &dto.Counter{
					Value: proto.Float64(42),
				},
			},
		},
	}

	expectedMetricFamilyMergedWithExternalAsProtoCompactText := []byte(`name:"name" help:"docstring" type:COUNTER metric:<label:<name:"constname" value:"constvalue" > label:<name:"labelname" value:"different_val" > counter:<value:42 > > metric:<label:<name:"constname" value:"constvalue" > label:<name:"labelname" value:"val1" > counter:<value:1 > > metric:<label:<name:"constname" value:"constvalue" > label:<name:"labelname" value:"val2" > counter:<value:1 > >`)
	expectedMetricFamilyMergedWithExternalAsProtoCompactText = append(expectedMetricFamilyMergedWithExternalAsProtoCompactText, []byte(" \n")...)

	externalMetricFamilyWithInvalidLabelValue := &dto.MetricFamily{
		Name: new("name"),
		Help: new("docstring"),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("constname"),
						Value: new("\xFF"),
					},
					{
						Name:  new("labelname"),
						Value: new("different_val"),
					},
				},
				Counter: &dto.Counter{
					Value: proto.Float64(42),
				},
			},
		},
	}

	expectedMetricFamilyInvalidLabelValueAsText := []byte(`An error has occurred while serving metrics:

collected metric "name" { label:<name:"constname" value:"\377" > label:<name:"labelname" value:"different_val" > counter:<value:42 > } has a label named "constname" whose value is not utf8: "\xff"
`)

	summary := prometheus.NewSummary(prometheus.SummaryOpts{
		Name:       "complex",
		Help:       "A metric to check collisions with _sum and _count.",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001},
	})
	summaryAsText := []byte(`# HELP complex A metric to check collisions with _sum and _count.
# TYPE complex summary
complex{quantile="0.5"} NaN
complex{quantile="0.9"} NaN
complex{quantile="0.99"} NaN
complex_sum 0
complex_count 0
`)
	histogram := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "complex",
		Help: "A metric to check collisions with _sun, _count, and _bucket.",
	})
	externalMetricFamilyWithBucketSuffix := &dto.MetricFamily{
		Name: new("complex_bucket"),
		Help: new("externaldocstring"),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Counter: &dto.Counter{
					Value: proto.Float64(1),
				},
			},
		},
	}
	externalMetricFamilyWithBucketSuffixAsText := []byte(`# HELP complex_bucket externaldocstring
# TYPE complex_bucket counter
complex_bucket 1
`)
	externalMetricFamilyWithCountSuffix := &dto.MetricFamily{
		Name: new("complex_count"),
		Help: new("externaldocstring"),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Counter: &dto.Counter{
					Value: proto.Float64(1),
				},
			},
		},
	}
	bucketCollisionMsg := []byte(`An error has occurred while serving metrics:

collected metric named "complex_bucket" collides with previously collected histogram named "complex"
`)
	summaryCountCollisionMsg := []byte(`An error has occurred while serving metrics:

collected metric named "complex_count" collides with previously collected summary named "complex"
`)
	histogramCountCollisionMsg := []byte(`An error has occurred while serving metrics:

collected metric named "complex_count" collides with previously collected histogram named "complex"
`)
	externalMetricFamilyWithDuplicateLabel := &dto.MetricFamily{
		Name: new("broken_metric"),
		Help: new("The registry should detect the duplicate label."),
		Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("foo"),
						Value: new("bar"),
					},
					{
						Name:  new("foo"),
						Value: new("baz"),
					},
				},
				Counter: &dto.Counter{
					Value: new(2.7),
				},
			},
		},
	}
	duplicateLabelMsg := []byte(`An error has occurred while serving metrics:

collected metric "broken_metric" { label:<name:"foo" value:"bar" > label:<name:"foo" value:"baz" > counter:<value:2.7 > } has two or more labels with the same name: foo
`)

	type output struct {
		headers map[string]string
		body    []byte
	}

	scenarios := []struct {
		headers    map[string]string
		out        output
		collector  prometheus.Collector
		externalMF []*dto.MetricFamily
	}{
		{ // 0
			headers: map[string]string{
				"Accept": "foo/bar;q=0.2, dings/bums;q=0.8",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: []byte{},
			},
		},
		{ // 1
			headers: map[string]string{
				"Accept": "foo/bar;q=0.2, application/quark;q=0.8",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: []byte{},
			},
		},
		{ // 2
			headers: map[string]string{
				"Accept": "foo/bar;q=0.2, application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=bla;q=0.8",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: []byte{},
			},
		},
		{ // 3
			headers: map[string]string{
				"Accept": "text/plain;q=0.2, application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.8",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=underscores`,
				},
				body: []byte{},
			},
		},
		{ // 4
			headers: map[string]string{
				"Accept": "application/json",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: expectedMetricFamilyAsText,
			},
			collector: metricVec,
		},
		{ // 5
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=underscores`,
				},
				body: expectedMetricFamilyAsBytes,
			},
			collector: metricVec,
		},
		{ // 6
			headers: map[string]string{
				"Accept": "application/json",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: externalMetricFamilyAsText,
			},
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 7
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=underscores`,
				},
				body: externalMetricFamilyAsBytes,
			},
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 8
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						externalMetricFamilyAsBytes,
						expectedMetricFamilyAsBytes,
					},
					[]byte{},
				),
			},
			collector:  metricVec,
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 9
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: []byte{},
			},
		},
		{ // 10
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=bla;q=0.2, text/plain;q=0.5",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: expectedMetricFamilyAsText,
			},
			collector: metricVec,
		},
		{ // 11
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=bla;q=0.2, text/plain;q=0.5;version=0.0.4",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						externalMetricFamilyAsText,
						expectedMetricFamilyAsText,
					},
					[]byte{},
				),
			},
			collector:  metricVec,
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 12
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.2, text/plain;q=0.5;version=0.0.2",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						externalMetricFamilyAsBytes,
						expectedMetricFamilyAsBytes,
					},
					[]byte{},
				),
			},
			collector:  metricVec,
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 13
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=text;q=0.5, application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.4",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=text; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						externalMetricFamilyAsProtoText,
						expectedMetricFamilyAsProtoText,
					},
					[]byte{},
				),
			},
			collector:  metricVec,
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 14
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=compact-text",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=compact-text; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						externalMetricFamilyAsProtoCompactText,
						expectedMetricFamilyAsProtoCompactText,
					},
					[]byte{},
				),
			},
			collector:  metricVec,
			externalMF: []*dto.MetricFamily{externalMetricFamily},
		},
		{ // 15
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=compact-text",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=compact-text; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						externalMetricFamilyAsProtoCompactText,
						expectedMetricFamilyMergedWithExternalAsProtoCompactText,
					},
					[]byte{},
				),
			},
			collector: metricVec,
			externalMF: []*dto.MetricFamily{
				externalMetricFamily,
				externalMetricFamilyWithSameName,
			},
		},
		{ // 16
			headers: map[string]string{
				"Accept": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=compact-text",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; charset=utf-8`,
				},
				body: expectedMetricFamilyInvalidLabelValueAsText,
			},
			collector: metricVec,
			externalMF: []*dto.MetricFamily{
				externalMetricFamily,
				externalMetricFamilyWithInvalidLabelValue,
			},
		},
		{ // 17
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: expectedMetricFamilyAsText,
			},
			collector: uncheckedCollector{metricVec},
		},
		{ // 18
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; charset=utf-8`,
				},
				body: histogramCountCollisionMsg,
			},
			collector: histogram,
			externalMF: []*dto.MetricFamily{
				externalMetricFamilyWithCountSuffix,
			},
		},
		{ // 19
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; charset=utf-8`,
				},
				body: bucketCollisionMsg,
			},
			collector: histogram,
			externalMF: []*dto.MetricFamily{
				externalMetricFamilyWithBucketSuffix,
			},
		},
		{ // 20
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; charset=utf-8`,
				},
				body: summaryCountCollisionMsg,
			},
			collector: summary,
			externalMF: []*dto.MetricFamily{
				externalMetricFamilyWithCountSuffix,
			},
		},
		{ // 21
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; version=0.0.4; charset=utf-8; escaping=underscores`,
				},
				body: bytes.Join(
					[][]byte{
						summaryAsText,
						externalMetricFamilyWithBucketSuffixAsText,
					},
					[]byte{},
				),
			},
			collector: summary,
			externalMF: []*dto.MetricFamily{
				externalMetricFamilyWithBucketSuffix,
			},
		},
		{ // 22
			headers: map[string]string{
				"Accept": "text/plain",
			},
			out: output{
				headers: map[string]string{
					"Content-Type": `text/plain; charset=utf-8`,
				},
				body: duplicateLabelMsg,
			},
			externalMF: []*dto.MetricFamily{
				externalMetricFamilyWithDuplicateLabel,
			},
		},
	}
	for i, scenario := range scenarios {
		registry := prometheus.NewPedanticRegistry()
		gatherer := prometheus.Gatherer(registry)
		if scenario.externalMF != nil {
			gatherer = prometheus.Gatherers{
				registry,
				prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
					return scenario.externalMF, nil
				}),
			}
		}

		if scenario.collector != nil {
			registry.MustRegister(scenario.collector)
		}
		writer := httptest.NewRecorder()
		handler := promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{})
		request, _ := http.NewRequest(http.MethodGet, "/", nil)
		for key, value := range scenario.headers {
			request.Header.Add(key, value)
		}
		handler.ServeHTTP(writer, request)

		for key, value := range scenario.out.headers {
			if writer.Header().Get(key) != value {
				t.Errorf(
					"%d. expected %q for header %q, got %q",
					i, value, key, writer.Header().Get(key),
				)
			}
		}

		var outMF dto.MetricFamily
		var writerMF dto.MetricFamily
		proto.Unmarshal(scenario.out.body, &outMF)
		proto.Unmarshal(writer.Body.Bytes(), &writerMF)
		if !proto.Equal(&outMF, &writerMF) {
			t.Errorf(
				"%d. expected body:\n%s\ngot body:\n%s\n",
				i, scenario.out.body, writer.Body.Bytes(),
			)
		}
	}
}

func TestHandler(t *testing.T) {
	testHandler(t)
}

func BenchmarkHandler(b *testing.B) {
	for b.Loop() {
		testHandler(b)
	}
}

// BenchmarkGatherMetricVec measures Registry.Gather on a registry with one MetricVec of the given size.
//
// https://github.com/prometheus/client_golang/issues/2147.
func BenchmarkGatherMetricVec(b *testing.B) {
	// Gauge is the worst case for Collect, its Write is almost free.
	cases := []struct {
		kind     string
		children int
	}{
		{"gauge", 10},
		{"gauge", 900},
		{"gauge", 2000},
		{"gauge", 5000},
		{"histogram", 10},
		{"histogram", 900},
		{"histogram", 2000},
		{"histogram", 5000},
	}
	for _, c := range cases {
		b.Run(fmt.Sprintf("%s/children=%d", c.kind, c.children), func(b *testing.B) {
			var vec prometheus.Collector
			switch c.kind {
			case "gauge":
				gv := prometheus.NewGaugeVec(prometheus.GaugeOpts{
					Name: "test_gauge",
					Help: "A test gauge.",
				}, []string{"id"})
				for i := range c.children {
					gv.WithLabelValues(strconv.Itoa(i)).Set(1)
				}
				vec = gv
			case "histogram":
				hv := prometheus.NewHistogramVec(prometheus.HistogramOpts{
					Name: "test_histogram",
					Help: "A test histogram.",
				}, []string{"id"})
				for i := range c.children {
					hv.WithLabelValues(strconv.Itoa(i)).Observe(0.1)
				}
				vec = hv
			}
			reg := prometheus.NewRegistry()
			reg.MustRegister(vec)

			b.ReportAllocs()
			for b.Loop() {
				if _, err := reg.Gather(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestAlreadyRegistered(t *testing.T) {
	original := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "test",
			Help:        "help",
			ConstLabels: prometheus.Labels{"const": "label"},
		},
		[]string{"foo", "bar"},
	)
	equalButNotSame := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "test",
			Help:        "help",
			ConstLabels: prometheus.Labels{"const": "label"},
		},
		[]string{"foo", "bar"},
	)
	originalWithoutConstLabel := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "test",
			Help: "help",
		},
		[]string{"foo", "bar"},
	)
	equalButNotSameWithoutConstLabel := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "test",
			Help: "help",
		},
		[]string{"foo", "bar"},
	)

	scenarios := []struct {
		name              string
		originalCollector prometheus.Collector
		registerWith      func(prometheus.Registerer) prometheus.Registerer
		newCollector      prometheus.Collector
		reRegisterWith    func(prometheus.Registerer) prometheus.Registerer
	}{
		{
			"RegisterNormallyReregisterNormally",
			original,
			func(r prometheus.Registerer) prometheus.Registerer { return r },
			equalButNotSame,
			func(r prometheus.Registerer) prometheus.Registerer { return r },
		},
		{
			"RegisterNormallyReregisterWrapped",
			original,
			func(r prometheus.Registerer) prometheus.Registerer { return r },
			equalButNotSameWithoutConstLabel,
			func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWith(prometheus.Labels{"const": "label"}, r)
			},
		},
		{
			"RegisterWrappedReregisterWrapped",
			originalWithoutConstLabel,
			func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWith(prometheus.Labels{"const": "label"}, r)
			},
			equalButNotSameWithoutConstLabel,
			func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWith(prometheus.Labels{"const": "label"}, r)
			},
		},
		{
			"RegisterWrappedReregisterNormally",
			originalWithoutConstLabel,
			func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWith(prometheus.Labels{"const": "label"}, r)
			},
			equalButNotSame,
			func(r prometheus.Registerer) prometheus.Registerer { return r },
		},
		{
			"RegisterDoublyWrappedReregisterDoublyWrapped",
			originalWithoutConstLabel,
			func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWithPrefix(
					"wrap_",
					prometheus.WrapRegistererWith(prometheus.Labels{"const": "label"}, r),
				)
			},
			equalButNotSameWithoutConstLabel,
			func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWithPrefix(
					"wrap_",
					prometheus.WrapRegistererWith(prometheus.Labels{"const": "label"}, r),
				)
			},
		},
	}

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			var err error
			reg := prometheus.NewRegistry()
			if err = s.registerWith(reg).Register(s.originalCollector); err != nil {
				t.Fatal(err)
			}
			if err = s.reRegisterWith(reg).Register(s.newCollector); err == nil {
				t.Fatal("expected error when registering new collector")
			}
			are := &prometheus.AlreadyRegisteredError{}
			if errors.As(err, are) {
				if are.ExistingCollector != s.originalCollector {
					t.Error("expected original collector but got something else")
				}
				if are.ExistingCollector == s.newCollector {
					t.Error("expected original collector but got new one")
				}
			} else {
				t.Error("unexpected error:", err)
			}
		})
	}
}

// TestRegisterUnregisterCollector ensures registering and unregistering a
// collector doesn't leave any dangling metrics.
// We use NewGoCollector as a nice concrete example of a collector with
// multiple metrics.
func TestRegisterUnregisterCollector(t *testing.T) {
	col := prometheus.NewGoCollector()

	reg := prometheus.NewRegistry()
	reg.MustRegister(col)
	reg.Unregister(col)
	if metrics, err := reg.Gather(); err != nil {
		t.Error("error gathering sample metric")
	} else if len(metrics) != 0 {
		t.Error("should have unregistered metric")
	}
}

func TestRegistryUnregisterConcurrentInvariants(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "return_value"
		if replace {
			name = "descriptor_tracking"
		}
		t.Run(name, func(t *testing.T) {
			for range 100 {
				reg := prometheus.NewPedanticRegistry()
				original := prometheus.NewCounter(prometheus.CounterOpts{Name: "unregister_shared", Help: "A shared descriptor."})
				reg.MustRegister(original)
				const workers = 16
				start := make(chan struct{})
				results := make(chan bool, workers)
				var ready sync.WaitGroup
				ready.Add(workers)
				for range workers {
					go func() {
						ready.Done()
						<-start
						results <- reg.Unregister(original)
					}()
				}
				ready.Wait()
				close(start)
				successes := 0
				if <-results {
					successes++
				}
				if replace {
					replacement := prometheus.NewRegistry()
					replacement.MustRegister(original, prometheus.NewCounter(prometheus.CounterOpts{Name: "unregister_other", Help: "Another descriptor."}))
					reg.MustRegister(replacement)
				}
				for range workers - 1 {
					if <-results {
						successes++
					}
				}
				if !replace && successes != 1 {
					t.Fatalf("Unregister returned true %d times, want once", successes)
				}
				if replace {
					if _, err := reg.Gather(); err != nil {
						t.Fatalf("replacement collector lost its descriptors: %v", err)
					}
					overlapping := prometheus.NewRegistry()
					overlapping.MustRegister(original, prometheus.NewCounter(prometheus.CounterOpts{Name: "unregister_third", Help: "A third descriptor."}))
					if err := reg.Register(overlapping); err == nil {
						t.Fatal("registered a collector with a descriptor still in use")
					}
				}
			}
		})
	}
}

// reentrantCollector is a Collector that calls back into the registry it is
// registered with from within Describe and Collect. The callback runs at most
// once, and only after the collector has been armed, so that it does not run
// while the collector is being registered. A Describe or Collect call that
// re-enters the collector while the callback is still running, for example
// through Unregister or Gather, returns right away.
type reentrantCollector struct {
	desc     *prometheus.Desc
	armed    bool
	entered  atomic.Bool
	callback func()
}

func (c *reentrantCollector) Describe(ch chan<- *prometheus.Desc) {
	c.reenter()
	ch <- c.desc
}

func (c *reentrantCollector) Collect(ch chan<- prometheus.Metric) {
	c.reenter()
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1)
}

func (c *reentrantCollector) reenter() {
	if c.armed && c.entered.CompareAndSwap(false, true) {
		c.callback()
	}
}

// TestRegistryReentrantCallbacks verifies that a collector may call Register,
// MustRegister, or Unregister on the registry it is registered with from
// within its Describe or Collect method without deadlocking. The registry is
// exercised both directly and as a grouped collector registered in another
// registry.
func TestRegistryReentrantCallbacks(t *testing.T) {
	// The callbacks below finish in well under a millisecond, so hitting the
	// timeout means the registry lock is held across a collector callback.
	const timeout = 10 * time.Second

	for _, tc := range []struct {
		name string
		// reenter calls back into the registry from within Describe or Collect.
		reenter func(reg *prometheus.Registry, c prometheus.Collector) error
		// wantGathered is the number of metric families expected to be gathered
		// once the callback has run.
		wantGathered int
	}{
		{
			name: "Register",
			reenter: func(reg *prometheus.Registry, _ prometheus.Collector) error {
				return reg.Register(prometheus.NewGauge(prometheus.GaugeOpts{Name: "lazy", Help: "Lazily registered."}))
			},
			wantGathered: 2,
		},
		{
			name: "MustRegister",
			reenter: func(reg *prometheus.Registry, _ prometheus.Collector) error {
				reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "lazy", Help: "Lazily registered."}))
				return nil
			},
			wantGathered: 2,
		},
		{
			name: "Unregister",
			reenter: func(reg *prometheus.Registry, c prometheus.Collector) error {
				if !reg.Unregister(c) {
					return errors.New("Unregister returned false, want true")
				}
				return nil
			},
			wantGathered: 0,
		},
	} {
		for _, method := range []string{"Describe", "Collect"} {
			for _, grouped := range []bool{false, true} {
				name := method + "/" + tc.name
				if grouped {
					name += "/grouped"
				}
				t.Run(name, func(t *testing.T) {
					reg := prometheus.NewRegistry()
					var (
						c          *reentrantCollector
						reenterErr error
					)
					c = &reentrantCollector{
						desc:     prometheus.NewDesc("reentrant", "A collector calling back into its registry.", nil, nil),
						callback: func() { reenterErr = tc.reenter(reg, c) },
					}
					reg.MustRegister(c)
					gather := reg.Gather
					var outer *prometheus.Registry
					if grouped {
						outer = prometheus.NewRegistry()
						outer.MustRegister(reg)
						gather = outer.Gather
					}
					c.armed = true

					// describeOrCollect describes or collects from reg, directly or
					// via outer, and returns the number of descriptors, metrics, or
					// metric families received.
					describeOrCollect := func() (int, error) {
						switch {
						case method == "Describe" && grouped:
							ch := make(chan *prometheus.Desc, 8)
							outer.Describe(ch)
							return len(ch), nil
						case method == "Describe":
							ch := make(chan *prometheus.Desc, 8)
							reg.Describe(ch)
							return len(ch), nil
						case grouped:
							mfs, err := outer.Gather()
							return len(mfs), err
						default:
							ch := make(chan prometheus.Metric, 8)
							reg.Collect(ch)
							return len(ch), nil
						}
					}

					var (
						got  int
						err  error
						done = make(chan struct{})
					)
					go func() {
						defer close(done)
						got, err = describeOrCollect()
					}()
					select {
					case <-done:
					case <-time.After(timeout):
						t.Fatalf("%s deadlocked with a collector calling %s on its own registry", method, tc.name)
					}
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if reenterErr != nil {
						t.Fatalf("callback failed: %v", reenterErr)
					}
					// The collectors are snapshotted before the callbacks run, so the
					// first round only yields the reentrant collector itself.
					if want := 1; got != want {
						t.Errorf("first round yielded %d descriptors, metrics, or metric families, want %d", got, want)
					}

					mfs, err := gather()
					if err != nil {
						t.Fatalf("unexpected error after %s: %v", tc.name, err)
					}
					if len(mfs) != tc.wantGathered {
						t.Errorf("gathered %d metric families after %s, want %d", len(mfs), tc.name, tc.wantGathered)
					}
				})
			}
		}
	}
}

// TestRegistryCallbackWithConcurrentRegister verifies that a collector calling
// Gather or CleanupExpired on the registry it is registered with from within
// its Describe or Collect method does not deadlock with a Register call from
// another goroutine. If a Registry holds its lock for reading across a
// collector callback, the pending Register call blocks the nested read lock.
func TestRegistryCallbackWithConcurrentRegister(t *testing.T) {
	// Each round takes well under a millisecond, so hitting the timeout means
	// the registry lock is held across a collector callback.
	const timeout = 10 * time.Second

	for _, method := range []string{"Describe", "Collect"} {
		for _, tc := range []struct {
			name string
			// read acquires the registry lock for reading.
			read func(reg *prometheus.Registry)
		}{
			{"Gather", func(reg *prometheus.Registry) { _, _ = reg.Gather() }},
			{"CleanupExpired", func(reg *prometheus.Registry) { reg.CleanupExpired() }},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				reg := prometheus.NewRegistry()
				start := make(chan struct{})
				stop := make(chan struct{})
				registered := make(chan struct{})
				var registrations atomic.Int64

				c := &reentrantCollector{
					desc: prometheus.NewDesc("reentrant", "A collector calling back into its registry.", nil, nil),
					callback: func() {
						close(start)
						// Keep reading until the other goroutine has completed a
						// registration. That never happens if the registry lock is
						// held for reading across this callback, because the
						// pending Register call then blocks the nested read lock.
						for registrations.Load() == 0 {
							tc.read(reg)
						}
					},
				}
				reg.MustRegister(c)
				c.armed = true

				// Keep registering and unregistering a collector until the
				// callback has returned.
				go func() {
					defer close(registered)
					<-start
					for {
						select {
						case <-stop:
							return
						default:
						}
						extra := prometheus.NewGauge(prometheus.GaugeOpts{Name: "concurrent", Help: "Concurrently registered."})
						reg.MustRegister(extra)
						registrations.Add(1)
						reg.Unregister(extra)
					}
				}()

				done := make(chan struct{})
				go func() {
					defer close(done)
					if method == "Describe" {
						reg.Describe(make(chan *prometheus.Desc, 1))
					} else {
						reg.Collect(make(chan prometheus.Metric, 1))
					}
				}()

				select {
				case <-done:
				case <-time.After(timeout):
					t.Fatalf("%s deadlocked with a collector calling %s while another goroutine registers", method, tc.name)
				}
				close(stop)
				select {
				case <-registered:
				case <-time.After(timeout):
					t.Fatalf("concurrent registration did not finish after %s", method)
				}
			})
		}
	}
}

// TestHistogramVecRegisterGatherConcurrency is an end-to-end test that
// concurrently calls Observe on random elements of a HistogramVec while the
// same HistogramVec is registered concurrently and the Gather method of the
// registry is called concurrently.

type blockingWriteMetric struct {
	desc       *prometheus.Desc
	labelPairs []*dto.LabelPair
	entered    chan struct{} // Closed by the first Write of any such metric.
	enterOnce  *sync.Once    // Shared by all metrics that close entered.
	release    chan struct{}
}

func (m *blockingWriteMetric) Desc() *prometheus.Desc { return m.desc }

func (m *blockingWriteMetric) Write(out *dto.Metric) error {
	m.enterOnce.Do(func() { close(m.entered) })
	<-m.release
	out.Label = m.labelPairs
	out.Gauge = &dto.Gauge{Value: proto.Float64(1)}
	return nil
}

// TestMetricVecCollectWithBlockedGather verifies that a MetricVec stays usable while Registry.Gather is stuck in one of its Metric.Write calls.
//
// See https://github.com/prometheus/client_golang/issues/2147.
func TestMetricVecCollectWithBlockedGather(t *testing.T) {
	// More children than Registry.Gather buffers, so Collect cannot finish before the stuck Write returns.
	const children = 2000

	var (
		desc        = prometheus.NewDesc("test_blocking_write", "A test metric.", []string{"id"}, nil)
		entered     = make(chan struct{})
		release     = make(chan struct{})
		enterOnce   sync.Once
		releaseOnce sync.Once
	)
	releaseWrites := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseWrites)

	vec := prometheus.NewMetricVec(desc, func(lvs ...string) prometheus.Metric {
		return &blockingWriteMetric{
			desc:       desc,
			labelPairs: prometheus.MakeLabelPairs(desc, lvs),
			entered:    entered,
			enterOnce:  &enterOnce,
			release:    release,
		}
	})
	for i := range children {
		if _, err := vec.GetMetricWithLabelValues(strconv.Itoa(i)); err != nil {
			t.Fatal("creating metric failed:", err)
		}
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(vec)

	type gatherResult struct {
		mfs []*dto.MetricFamily
		err error
	}
	gathered := make(chan gatherResult, 1)
	go func() {
		mfs, err := reg.Gather()
		gathered <- gatherResult{mfs, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Gather did not reach Metric.Write")
	}

	for _, lv := range []string{"new", "0"} {
		done := make(chan error, 1)
		go func() {
			_, err := vec.GetMetricWithLabelValues(lv)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("GetMetricWithLabelValues(%q) failed: %v", lv, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("GetMetricWithLabelValues(%q) blocked while Gather was stuck in Metric.Write", lv)
		}
	}

	releaseWrites()
	select {
	case res := <-gathered:
		if res.err != nil {
			t.Fatal("gathering failed:", res.err)
		}
		// The child created above is not part of the snapshot of this Gather, all children that existed before it must be.
		if len(res.mfs) != 1 || len(res.mfs[0].GetMetric()) != children {
			t.Fatalf("expected one metric family with %d metrics, got %v", children, res.mfs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Gather did not finish after releasing Metric.Write")
	}
}

func TestHistogramVecRegisterGatherConcurrency(t *testing.T) {
	labelNames := make([]string, 16) // Need at least 13 to expose #512.
	for i := range labelNames {
		labelNames[i] = fmt.Sprint("label_", i)
	}

	var (
		reg = prometheus.NewPedanticRegistry()
		hv  = prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:        "test_histogram",
				Help:        "This helps testing.",
				ConstLabels: prometheus.Labels{"foo": "bar"},
			},
			labelNames,
		)
		labelValues = []string{"a", "b", "c", "alpha", "beta", "gamma", "aleph", "beth", "gimel"}
		quit        = make(chan struct{})
		wg          sync.WaitGroup
	)

	observe := func() {
		defer wg.Done()
		for {
			select {
			case <-quit:
				return
			default:
				obs := rand.NormFloat64()*.1 + .2
				values := make([]string, 0, len(labelNames))
				for range labelNames {
					values = append(values, labelValues[rand.Intn(len(labelValues))])
				}
				hv.WithLabelValues(values...).Observe(obs)
			}
		}
	}

	register := func() {
		defer wg.Done()
		for {
			select {
			case <-quit:
				return
			default:
				if err := reg.Register(hv); err != nil {
					if !errors.As(err, &prometheus.AlreadyRegisteredError{}) {
						t.Error("Registering failed:", err)
					}
				}
				time.Sleep(7 * time.Millisecond)
			}
		}
	}

	gather := func() {
		defer wg.Done()
		for {
			select {
			case <-quit:
				return
			default:
				if g, err := reg.Gather(); err != nil {
					t.Error("Gathering failed:", err)
				} else {
					if len(g) == 0 {
						continue
					}
					if len(g) != 1 {
						t.Error("Gathered unexpected number of metric families:", len(g))
					}
					if len(g[0].Metric[0].Label) != len(labelNames)+1 {
						t.Error("Gathered unexpected number of label pairs:", len(g[0].Metric[0].Label))
					}
				}
				time.Sleep(4 * time.Millisecond)
			}
		}
	}

	wg.Add(10)
	go observe()
	go observe()
	go register()
	go observe()
	go gather()
	go observe()
	go register()
	go observe()
	go gather()
	go observe()

	time.Sleep(time.Second)
	close(quit)
	wg.Wait()
}

func TestWriteToTextfile(t *testing.T) {
	expectedOut := `# HELP test_counter test counter
# TYPE test_counter counter
test_counter{name="qux"} 1
# HELP test_gauge test gauge
# TYPE test_gauge gauge
test_gauge{name="baz"} 1.1
# HELP test_hist test histogram
# TYPE test_hist histogram
test_hist_bucket{name="bar",le="0.005"} 0
test_hist_bucket{name="bar",le="0.01"} 0
test_hist_bucket{name="bar",le="0.025"} 0
test_hist_bucket{name="bar",le="0.05"} 0
test_hist_bucket{name="bar",le="0.1"} 0
test_hist_bucket{name="bar",le="0.25"} 0
test_hist_bucket{name="bar",le="0.5"} 0
test_hist_bucket{name="bar",le="1"} 1
test_hist_bucket{name="bar",le="2.5"} 1
test_hist_bucket{name="bar",le="5"} 2
test_hist_bucket{name="bar",le="10"} 2
test_hist_bucket{name="bar",le="+Inf"} 2
test_hist_sum{name="bar"} 3.64
test_hist_count{name="bar"} 2
# HELP test_summary test summary
# TYPE test_summary summary
test_summary{name="foo",quantile="0.5"} 10
test_summary{name="foo",quantile="0.9"} 20
test_summary{name="foo",quantile="0.99"} 20
test_summary_sum{name="foo"} 30
test_summary_count{name="foo"} 2
`

	registry := prometheus.NewRegistry()

	summary := prometheus.NewSummaryVec(
		prometheus.SummaryOpts{
			Name: "test_summary",
			Help: "test summary",
			Objectives: map[float64]float64{
				0.5:  0.05,
				0.9:  0.01,
				0.99: 0.001,
			},
		},
		[]string{"name"},
	)

	histogram := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "test_hist",
			Help: "test histogram",
		},
		[]string{"name"},
	)

	gauge := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "test_gauge",
			Help: "test gauge",
		},
		[]string{"name"},
	)

	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "test_counter",
			Help: "test counter",
		},
		[]string{"name"},
	)

	registry.MustRegister(summary)
	registry.MustRegister(histogram)
	registry.MustRegister(gauge)
	registry.MustRegister(counter)

	summary.With(prometheus.Labels{"name": "foo"}).Observe(10)
	summary.With(prometheus.Labels{"name": "foo"}).Observe(20)
	histogram.With(prometheus.Labels{"name": "bar"}).Observe(0.93)
	histogram.With(prometheus.Labels{"name": "bar"}).Observe(2.71)
	gauge.With(prometheus.Labels{"name": "baz"}).Set(1.1)
	counter.With(prometheus.Labels{"name": "qux"}).Inc()

	tmpfile, err := os.CreateTemp("", "prom_registry_test")
	if err != nil {
		t.Fatal(err)
	}
	// Close the file before WriteToTextfile: on Windows, os.Rename fails
	// with "Access is denied" if the target path is held open by another
	// handle. Name() is safe to call after Close() — it returns the stored
	// path string, not a file descriptor.
	tmpfile.Close()
	t.Cleanup(func() { os.Remove(tmpfile.Name()) })

	if err := prometheus.WriteToTextfile(tmpfile.Name(), registry); err != nil {
		t.Fatal(err)
	}

	fileBytes, err := os.ReadFile(tmpfile.Name())
	if err != nil {
		t.Fatal(err)
	}
	fileContents := string(fileBytes)

	if fileContents != expectedOut {
		t.Errorf(
			"files don't match, got:\n%s\nwant:\n%s",
			fileContents, expectedOut,
		)
	}
}

// collidingCollector is a collection of prometheus.Collectors,
// and is itself a prometheus.Collector.
type collidingCollector struct {
	i    int
	name string

	a, b, c, d prometheus.Collector
}

// Describe satisfies part of the prometheus.Collector interface.
func (m *collidingCollector) Describe(desc chan<- *prometheus.Desc) {
	m.a.Describe(desc)
	m.b.Describe(desc)
	m.c.Describe(desc)
	m.d.Describe(desc)
}

// Collect satisfies part of the prometheus.Collector interface.
func (m *collidingCollector) Collect(metric chan<- prometheus.Metric) {
	m.a.Collect(metric)
	m.b.Collect(metric)
	m.c.Collect(metric)
	m.d.Collect(metric)
}

// TestAlreadyRegistered will fail with the old, weaker hash function.  It is
// taken from https://play.golang.org/p/HpV7YE6LI_4 , authored by @awilliams.
func TestAlreadyRegisteredCollision(t *testing.T) {
	reg := prometheus.NewRegistry()

	for i := range 10000 {
		// A collector should be considered unique if its name and const
		// label values are unique.

		name := fmt.Sprintf("test-collector-%010d", i)

		collector := collidingCollector{
			i:    i,
			name: name,

			a: prometheus.NewCounter(prometheus.CounterOpts{
				Name: "my_collector_a",
				ConstLabels: prometheus.Labels{
					"name": name,
					"type": "test",
				},
			}),
			b: prometheus.NewCounter(prometheus.CounterOpts{
				Name: "my_collector_b",
				ConstLabels: prometheus.Labels{
					"name": name,
					"type": "test",
				},
			}),
			c: prometheus.NewCounter(prometheus.CounterOpts{
				Name: "my_collector_c",
				ConstLabels: prometheus.Labels{
					"name": name,
					"type": "test",
				},
			}),
			d: prometheus.NewCounter(prometheus.CounterOpts{
				Name: "my_collector_d",
				ConstLabels: prometheus.Labels{
					"name": name,
					"type": "test",
				},
			}),
		}

		// Register should not fail, since each collector has a unique
		// set of sub-collectors, determined by their names and const label values.
		if err := reg.Register(&collector); err != nil {
			are := &prometheus.AlreadyRegisteredError{}
			if !errors.As(err, are) {
				t.Fatal(err)
			}

			previous := are.ExistingCollector.(*collidingCollector)
			current := are.NewCollector.(*collidingCollector)

			t.Errorf("Unexpected registration error: %q\nprevious collector: %s (i=%d)\ncurrent collector %s (i=%d)", are, previous.name, previous.i, current.name, current.i)
		}
	}
}

type tGatherer struct {
	done bool
	err  error
}

func (g *tGatherer) Gather() (_ []*dto.MetricFamily, done func(), err error) {
	name := "g1"
	val := 1.0
	return []*dto.MetricFamily{
		{Name: &name, Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: &val}}}},
	}, func() { g.done = true }, g.err
}

func TestNewMultiTRegistry(t *testing.T) {
	treg := &tGatherer{}

	t.Run("one registry", func(t *testing.T) {
		m := prometheus.NewMultiTRegistry(treg)
		ret, done, err := m.Gather()
		if err != nil {
			t.Error("gather failed:", err)
		}
		done()
		if len(ret) != 1 {
			t.Error("unexpected number of metric families, expected 1, got", ret)
		}
		if !treg.done {
			t.Error("inner transactional registry not marked as done")
		}
	})

	reg := prometheus.NewRegistry()
	if err := reg.Register(prometheus.NewCounter(prometheus.CounterOpts{Name: "c1", Help: "help c1"})); err != nil {
		t.Error("registration failed:", err)
	}

	// Note on purpose two registries will have exactly same metric family name (but with different string).
	// This behaviour is undefined at the moment.
	if err := reg.Register(prometheus.NewGauge(prometheus.GaugeOpts{Name: "g1", Help: "help g1"})); err != nil {
		t.Error("registration failed:", err)
	}
	treg.done = false

	t.Run("two registries", func(t *testing.T) {
		m := prometheus.NewMultiTRegistry(prometheus.ToTransactionalGatherer(reg), treg)
		ret, done, err := m.Gather()
		if err != nil {
			t.Error("gather failed:", err)
		}
		done()
		if len(ret) != 3 {
			t.Error("unexpected number of metric families, expected 3, got", ret)
		}
		if !treg.done {
			t.Error("inner transactional registry not marked as done")
		}
	})

	treg.done = false
	// Inject error.
	treg.err = errors.New("test err")

	t.Run("two registries, one with error", func(t *testing.T) {
		m := prometheus.NewMultiTRegistry(prometheus.ToTransactionalGatherer(reg), treg)
		ret, done, err := m.Gather()
		if !errors.Is(err, treg.err) {
			t.Error("unexpected error:", err)
		}
		done()
		if len(ret) != 3 {
			t.Error("unexpected number of metric families, expected 3, got", ret)
		}
		// Still on error, we expect done to be triggered.
		if !treg.done {
			t.Error("inner transactional registry not marked as done")
		}
	})
}

// This example shows how to use multiple registries for registering and
// unregistering groups of metrics.
func ExampleRegistry_grouping() {
	// Create a global registry.
	globalReg := prometheus.NewRegistry()

	// Spawn 10 workers, each of which will have their own group of metrics.
	for i := range 10 {
		// Create a new registry for each worker, which acts as a group of
		// worker-specific metrics.
		workerReg := prometheus.NewRegistry()
		globalReg.Register(workerReg)

		go func(workerID int) {
			// Once the worker is done, it can unregister itself.
			defer globalReg.Unregister(workerReg)

			workTime := prometheus.NewCounter(prometheus.CounterOpts{
				Name: "worker_total_work_time_milliseconds",
				ConstLabels: prometheus.Labels{
					// Generate a label unique to this worker so its metric doesn't
					// collide with the metrics from other workers.
					"worker_id": strconv.Itoa(workerID),
				},
			})
			workerReg.MustRegister(workTime)

			start := time.Now()
			time.Sleep(time.Millisecond * time.Duration(rand.Intn(100)))
			workTime.Add(float64(time.Since(start).Milliseconds()))
		}(i)
	}
}

type customCollector struct {
	desc        *prometheus.Desc
	collectFunc func(ch chan<- prometheus.Metric)
}

func (co *customCollector) Describe(ch chan<- *prometheus.Desc) {
	if co.desc != nil {
		ch <- co.desc
	}
}

func (co *customCollector) Collect(ch chan<- prometheus.Metric) {
	co.collectFunc(ch)
}

type panicWriteMetric struct {
	prometheus.Metric
	entered chan<- struct{}
}

func (m panicWriteMetric) Write(*dto.Metric) error {
	close(m.entered)
	panic("metric write panic")
}

func TestGatherDrainsAfterWritePanic(t *testing.T) {
	for _, tc := range []struct {
		name      string
		checked   bool
		unchecked bool
		panicSide string
	}{
		{"checked", true, false, "checked"},
		{"unchecked", false, true, "unchecked"},
		{"mixed_checked_panic", true, true, "checked"},
		{"mixed_unchecked_panic", true, true, "unchecked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			panicking, emit := false, true
			entered := make(chan struct{})
			done := make(chan struct{}, 2)
			owners := 0
			for _, side := range []string{"checked", "unchecked"} {
				if side == "checked" && !tc.checked || side == "unchecked" && !tc.unchecked {
					continue
				}
				owners++
				desc := prometheus.NewDesc("panic_write_"+side, "help", []string{"id"}, nil)
				c := &customCollector{collectFunc: func(ch chan<- prometheus.Metric) {
					defer func() { done <- struct{}{} }()
					if !emit {
						return
					}
					m := prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, "first")
					if panicking {
						if side == tc.panicSide {
							ch <- panicWriteMetric{m, entered}
						}
						// Keep both channels busy beyond their 1,000-metric buffers.
						for i := range 2001 {
							ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, strconv.Itoa(i))
						}
						return
					}
					ch <- m
				}}
				if side == "checked" {
					c.desc = desc
				}
				reg.MustRegister(c)
			}
			checkGather := func(want int) {
				t.Helper()
				mfs, err := reg.Gather()
				if err != nil || len(mfs) != want {
					t.Fatalf("expected %d metric families, got %v, %v", want, mfs, err)
				}
				for _, mf := range mfs {
					if len(mf.Metric) != 1 || mf.Metric[0].GetGauge().GetValue() != 1 {
						t.Fatalf("unexpected metrics: %v", mf)
					}
				}
				for range owners {
					<-done
				}
			}
			checkGather(owners)
			panicking = true
			returned := make(chan any, 1)
			go func() {
				defer func() { returned <- recover() }()
				_, _ = reg.Gather()
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Gather did not reach Metric.Write")
			}
			select {
			case got := <-returned:
				if got != "metric write panic" {
					t.Fatalf("expected Write panic, got %v", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Gather did not propagate the Write panic")
			}
			for range owners {
				select {
				case <-done:
				default:
					t.Fatal("Gather returned before draining the collector")
				}
			}
			panicking = false
			checkGather(owners)
			emit = false
			checkGather(0)
		})
	}
}

// TestCollectorOnMetricPanic ensures that if a collector panics while collecting a metric,
// the panic is recovered and the error is returned by Gather. It also checks that the metric
// collected before the panic is still present in the gathered metrics. Additionally,
// it verifies that if a collector does not panic, Gather returns the collected metrics without error.
func TestCollectorOnMetricPanic(t *testing.T) {
	reg := prometheus.NewRegistry()

	desc := prometheus.NewDesc("metric_a", "", nil, nil)
	metric := prometheus.MustNewConstMetric(desc, prometheus.CounterValue, 1)
	timestamp := time.Now()

	panicCollector := &customCollector{
		collectFunc: func(ch chan<- prometheus.Metric) {
			ch <- prometheus.NewMetricWithTimestamp(timestamp, metric)
			panic("test panic message") // Panic during metric collection
		},
	}
	reg.MustRegister(panicCollector)

	mfs, err := reg.Gather()
	if err == nil {
		t.Error("metric should return error instead of nil")
	}

	// Check if metric_a is there
	if len(mfs) != 1 || mfs[0].GetName() != "metric_a" {
		t.Error("expected metric_a to be present in the gathered metrics")
	}
	if !strings.Contains(err.Error(), "test panic message") {
		t.Errorf("expected panic message in error, got: %v", err)
	}

	reg = prometheus.NewRegistry()
	desc = prometheus.NewDesc("metric_b", "", nil, nil)
	metric = prometheus.MustNewConstMetric(desc, prometheus.CounterValue, 1)
	timestamp = time.Now()

	nonPanicCollector := &customCollector{
		collectFunc: func(ch chan<- prometheus.Metric) {
			ch <- prometheus.NewMetricWithTimestamp(timestamp, metric)
		},
	}
	reg.MustRegister(nonPanicCollector)
	_, err2 := reg.Gather()
	if err2 != nil {
		t.Error("metric should not return error:", err2)
	}
}

// TestCheckMetricConsistency
func TestCheckMetricConsistency(t *testing.T) {
	reg := prometheus.NewRegistry()
	timestamp := time.Now()

	desc := prometheus.NewDesc("metric_a", "", nil, nil)
	metric := prometheus.MustNewConstMetric(desc, prometheus.CounterValue, 1)

	validCollector := &customCollector{
		collectFunc: func(ch chan<- prometheus.Metric) {
			ch <- prometheus.NewMetricWithTimestamp(timestamp.Add(-1*time.Minute), metric)
			ch <- prometheus.NewMetricWithTimestamp(timestamp, metric)
		},
	}
	reg.MustRegister(validCollector)
	_, err := reg.Gather()
	if err != nil {
		t.Error("metric validation should succeed:", err)
	}
	reg.Unregister(validCollector)

	invalidCollector := &customCollector{
		collectFunc: func(ch chan<- prometheus.Metric) {
			ch <- prometheus.NewMetricWithTimestamp(timestamp, metric)
			ch <- prometheus.NewMetricWithTimestamp(timestamp, metric)
		},
	}
	reg.MustRegister(invalidCollector)
	_, err = reg.Gather()
	if err == nil {
		t.Error("metric validation should return an error")
	}
	reg.Unregister(invalidCollector)
}

// Duplicated label names must be rejected no matter in which order the label
// pairs appear. Every other label check is independent of that order, and a
// metric family with duplicated labels results in invalid exposition.
func TestGatherRejectsDuplicateLabelNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		labels []*dto.LabelPair
	}{
		{
			name: "duplicates are adjacent",
			labels: []*dto.LabelPair{
				{Name: new("foo"), Value: new("bar")},
				{Name: new("foo"), Value: new("baz")},
			},
		},
		{
			name: "duplicates are not adjacent",
			labels: []*dto.LabelPair{
				{Name: new("foo"), Value: new("bar")},
				{Name: new("interloper"), Value: new("value")},
				{Name: new("foo"), Value: new("baz")},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gatherer := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
				return []*dto.MetricFamily{{
					Name: new("broken_metric"),
					Help: new("The registry should detect the duplicate label."),
					Type: dto.MetricType_COUNTER.Enum(),
					Metric: []*dto.Metric{{
						Label:   tc.labels,
						Counter: &dto.Counter{Value: new(2.7)},
					}},
				}}, nil
			})

			_, err := prometheus.Gatherers{gatherer}.Gather()
			if err == nil {
				t.Fatal("expected an error for the duplicated label name, got none")
			}
			if want := `has two or more labels with the same name: foo`; !strings.Contains(err.Error(), want) {
				t.Fatalf("unexpected error, want it to contain %q: %v", want, err)
			}
		})
	}
}

// The text formats add an "le" label to the bucket samples of a histogram and a
// "quantile" label to the quantile samples of a summary. Const metrics and
// wrapping Registerers do not check for these labels, so Gather must reject a
// metric that already has one. Otherwise the samples carry the label twice.
func TestGatherRejectsReservedLabelNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		register func(reg prometheus.Registerer)
		wantErr  string // Empty if Gather must succeed.
	}{
		{
			name: "const histogram with an le label",
			register: func(reg prometheus.Registerer) {
				desc := prometheus.NewDesc("test_histogram", "Test help.", []string{"le"}, nil)
				reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
					ch <- prometheus.MustNewConstHistogram(desc, 1, 0.5, map[float64]uint64{1: 1}, "x")
				}))
			},
			wantErr: `must not have an explicit "le" label`,
		},
		{
			name: "histogram wrapped with an le label",
			register: func(reg prometheus.Registerer) {
				h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test_histogram", Help: "Test help."})
				prometheus.WrapRegistererWith(prometheus.Labels{"le": "x"}, reg).MustRegister(h)
			},
			wantErr: `must not have an explicit "le" label`,
		},
		{
			name: "summary wrapped with a quantile label",
			register: func(reg prometheus.Registerer) {
				s := prometheus.NewSummary(prometheus.SummaryOpts{Name: "test_summary", Help: "Test help."})
				prometheus.WrapRegistererWith(prometheus.Labels{"quantile": "x"}, reg).MustRegister(s)
			},
			wantErr: `must not have an explicit "quantile" label`,
		},
		{
			name: "histogram with a quantile label",
			register: func(reg prometheus.Registerer) {
				h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test_histogram", Help: "Test help."})
				prometheus.WrapRegistererWith(prometheus.Labels{"quantile": "x"}, reg).MustRegister(h)
			},
		},
		{
			name: "summary with an le label",
			register: func(reg prometheus.Registerer) {
				s := prometheus.NewSummary(prometheus.SummaryOpts{Name: "test_summary", Help: "Test help."})
				prometheus.WrapRegistererWith(prometheus.Labels{"le": "x"}, reg).MustRegister(s)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			tc.register(reg)
			_, err := reg.Gather()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error containing %q, got none", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("unexpected error, want it to contain %q: %v", tc.wantErr, err)
			}
		})
	}
}

func TestGatherDoesNotLeakGoroutines(t *testing.T) {
	// Use goleak to verify that no unexpected goroutines are leaked during the test.
	defer goleak.VerifyNone(t)

	// Create a new Prometheus registry without any default collectors.
	reg := prometheus.NewRegistry()

	// Register 100 simple Gauge metrics with distinct names and constant labels.
	for i := range 100 {
		reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "test_metric_" + string(rune(i)),
			Help:        "Test metric",
			ConstLabels: prometheus.Labels{"id": string(rune(i))},
		}))
	}

	// Call Gather repeatedly to simulate stress and check for potential goroutine leaks.
	for range 1000 {
		_, err := reg.Gather()
		if err != nil {
			t.Fatalf("unexpected error from Gather: %v", err)
		}
	}
}

type interleavedLabelsMetric struct {
	desc   *prometheus.Desc
	labels []*dto.LabelPair
}

func (m interleavedLabelsMetric) Desc() *prometheus.Desc { return m.desc }

func (m interleavedLabelsMetric) Write(out *dto.Metric) error {
	out.Label = m.labels
	out.Gauge = &dto.Gauge{Value: proto.Float64(1)}
	return nil
}

func TestGatherInterleavedConstAndVariableLabels(t *testing.T) {
	desc := prometheus.NewDesc("interleaved", "help", []string{"d", "b"}, prometheus.Labels{
		"e": "const-e",
		"c": "const-c",
		"a": "const-a",
	})
	pair := func(name, value string) *dto.LabelPair {
		return &dto.LabelPair{Name: new(name), Value: new(value)}
	}

	t.Run("consistent", func(t *testing.T) {
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, "var-d", "var-b")
		}))

		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, lp := range mfs[0].GetMetric()[0].GetLabel() {
			got = append(got, lp.GetName()+"="+lp.GetValue())
		}
		want := []string{"a=const-a", "b=var-b", "c=const-c", "d=var-d", "e=const-e"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("got labels %v, want %v", got, want)
		}
	})

	for _, tc := range []struct {
		name   string
		labels []*dto.LabelPair
	}{
		{
			name:   "wrong const label value",
			labels: []*dto.LabelPair{pair("a", "const-a"), pair("b", "var-b"), pair("c", "var-c"), pair("d", "var-d"), pair("e", "const-e")},
		},
		{
			name:   "variable label in place of const label",
			labels: []*dto.LabelPair{pair("a", "const-a"), pair("b", "var-b"), pair("d", "var-d"), pair("e", "const-e"), pair("f", "var-f")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
				ch <- interleavedLabelsMetric{desc: desc, labels: tc.labels}
			}))

			if _, err := reg.Gather(); err == nil {
				t.Error("expected inconsistency error, got nil")
			}
		})
	}
}

type nilMetricCollector struct {
	desc  *prometheus.Desc
	valid prometheus.Metric
}

func (c nilMetricCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c nilMetricCollector) Collect(ch chan<- prometheus.Metric) {
	if c.valid != nil {
		ch <- c.valid
	}
	ch <- nil
}

func TestGatherHandlesNilMetric(t *testing.T) {
	desc := prometheus.NewDesc("valid_metric", "help", nil, nil)
	validMetric := prometheus.MustNewConstMetric(desc, prometheus.CounterValue, 1)

	cases := []struct {
		name      string
		collector prometheus.Collector
	}{
		{
			name: "checked collector",
			collector: nilMetricCollector{
				desc:  desc,
				valid: validMetric,
			},
		},
		{
			name: "unchecked collector",
			collector: &customCollector{
				collectFunc: func(ch chan<- prometheus.Metric) {
					ch <- validMetric
					ch <- nil
				},
			},
		},
		{
			name: "wrapped collector",
			collector: prometheus.WrapCollectorWith(
				prometheus.Labels{"env": "test"},
				nilMetricCollector{
					desc:  desc,
					valid: validMetric,
				},
			),
		},
		{
			name: "metric with timestamp",
			collector: &customCollector{
				collectFunc: func(ch chan<- prometheus.Metric) {
					ch <- prometheus.NewMetricWithTimestamp(time.Now(), validMetric)
					ch <- prometheus.NewMetricWithTimestamp(time.Now(), nil)
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			if err := reg.Register(tc.collector); err != nil {
				t.Fatalf("failed to register collector: %v", err)
			}

			mfs, err := reg.Gather()
			if err == nil {
				t.Fatal("expected error from Gather when collector emits nil metric, got nil")
			}
			if !strings.Contains(err.Error(), "collected nil metric") {
				t.Fatalf("expected 'collected nil metric' error, got %v", err)
			}
			if len(mfs) != 1 || mfs[0].GetName() != "valid_metric" {
				t.Fatalf("expected valid_metric to still be gathered alongside nil metric, got %v", mfs)
			}
		})
	}
}

// constMetricsCollector emits n const gauges with two variable labels on every
// Collect, similar to exporters that build their metrics during collection.
type constMetricsCollector struct {
	desc   *prometheus.Desc
	values []string
}

func newConstMetricsCollector(name string, n int) *constMetricsCollector {
	c := &constMetricsCollector{
		desc: prometheus.NewDesc(
			name, "A const gauge to benchmark Gather.",
			[]string{"instance", "mode"}, nil,
		),
		values: make([]string, n),
	}
	for i := range c.values {
		c.values[i] = strconv.Itoa(i)
	}
	return c
}

func (c *constMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *constMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	for _, v := range c.values {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1, v, "idle")
	}
}

func BenchmarkRegistryGather(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("metrics=%d", n), func(b *testing.B) {
			reg := prometheus.NewRegistry()
			reg.MustRegister(newConstMetricsCollector("benchmark_gauge", n))

			if _, err := reg.Gather(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := reg.Gather(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkGatherersGather(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("metrics=%d", n), func(b *testing.B) {
			reg1 := prometheus.NewRegistry()
			reg1.MustRegister(newConstMetricsCollector("benchmark_gauge_one", n/2))
			reg2 := prometheus.NewRegistry()
			reg2.MustRegister(newConstMetricsCollector("benchmark_gauge_two", n/2))
			gatherers := prometheus.Gatherers{reg1, reg2}

			b.ReportAllocs()
			for b.Loop() {
				if _, err := gatherers.Gather(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// freshDescCollector emits one const gauge per value on every Collect, each
// with a Desc created during that Collect, like exporters that build their
// Descs on the fly. It is an unchecked collector, so Describe sends nothing.
type freshDescCollector struct {
	values []string
}

func (c *freshDescCollector) Describe(chan<- *prometheus.Desc) {}

func (c *freshDescCollector) Collect(ch chan<- prometheus.Metric) {
	for _, v := range c.values {
		desc := prometheus.NewDesc(
			"benchmark_gauge", "A const gauge to benchmark Gather.",
			[]string{"instance"}, prometheus.Labels{"mode": "idle"},
		)
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, v)
	}
}

// BenchmarkRegistryGatherWrapped measures Registry.Gather of 1000 metrics
// registered directly, through WrapRegistererWith, and through
// WrapRegistererWithPrefix around WrapRegistererWith, once for a MetricVec,
// whose children share one Desc, and once for a collector that creates a new
// Desc per metric.
func BenchmarkRegistryGatherWrapped(b *testing.B) {
	values := make([]string, 1000)
	for i := range values {
		values[i] = strconv.Itoa(i)
	}
	for _, c := range []struct {
		name         string
		newCollector func() prometheus.Collector
	}{
		{"vec", func() prometheus.Collector {
			cv := prometheus.NewCounterVec(prometheus.CounterOpts{
				Name: "benchmark_counter_total",
				Help: "A counter to benchmark Gather.",
			}, []string{"instance"})
			for _, v := range values {
				cv.WithLabelValues(v).Inc()
			}
			return cv
		}},
		{"fresh_desc", func() prometheus.Collector {
			return &freshDescCollector{values: values}
		}},
	} {
		for _, wrap := range []struct {
			name string
			wrap func(prometheus.Registerer) prometheus.Registerer
		}{
			{"none", func(r prometheus.Registerer) prometheus.Registerer { return r }},
			{"labels", func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWith(prometheus.Labels{"tenant": "a"}, r)
			}},
			{"nested", func(r prometheus.Registerer) prometheus.Registerer {
				return prometheus.WrapRegistererWithPrefix("app_", prometheus.WrapRegistererWith(prometheus.Labels{"tenant": "a"}, r))
			}},
		} {
			b.Run(fmt.Sprintf("%s/wrap=%s", c.name, wrap.name), func(b *testing.B) {
				reg := prometheus.NewRegistry()
				wrap.wrap(reg).MustRegister(c.newCollector())

				b.ReportAllocs()
				for b.Loop() {
					if _, err := reg.Gather(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// TestGatherReturnsDistinctMetrics checks that Gather hands out a separate
// dto.Metric per metric, so changing one doesn't change another or a later
// Gather.
func TestGatherReturnsDistinctMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	gauges := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_gauge", Help: "help"}, []string{"i"})
	reg.MustRegister(gauges)
	for i := range 300 {
		gauges.WithLabelValues(strconv.Itoa(i)).Set(float64(i))
	}

	for range 2 {
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		metrics := mfs[0].GetMetric()
		if len(metrics) != 300 {
			t.Fatalf("got %d metrics, want 300", len(metrics))
		}
		seen := make(map[*dto.Metric]struct{}, len(metrics))
		for _, m := range metrics {
			if _, ok := seen[m]; ok {
				t.Fatal("Gather returned the same dto.Metric twice")
			}
			seen[m] = struct{}{}
			i, err := strconv.Atoi(m.GetLabel()[0].GetValue())
			if err != nil {
				t.Fatal(err)
			}
			if got := m.GetGauge().GetValue(); got != float64(i) {
				t.Fatalf("metric %d has value %v", i, got)
			}
		}
		// Changing the returned metrics must not affect the next Gather.
		for _, m := range metrics {
			m.Gauge.Value = proto.Float64(-1)
		}
	}
}

// TestGatherAlternatingRegistries checks that the duplicate check of one
// Gather doesn't see the metrics of an earlier Gather of another registry with
// the same metrics.
func TestGatherAlternatingRegistries(t *testing.T) {
	newReg := func(n int) *prometheus.Registry {
		reg := prometheus.NewRegistry()
		gauges := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_gauge", Help: "help"}, []string{"i"})
		reg.MustRegister(gauges)
		for i := range n {
			gauges.WithLabelValues(strconv.Itoa(i)).Set(1)
		}
		return reg
	}
	big, small := newReg(1000), newReg(10)

	for range 5 {
		for _, tc := range []struct {
			g    prometheus.Gatherer
			want int
		}{
			{big, 1000},
			{small, 10},
			{prometheus.Gatherers{small}, 10},
			{prometheus.Gatherers{big}, 1000},
		} {
			mfs, err := tc.g.Gather()
			if err != nil {
				t.Fatal(err)
			}
			got := 0
			for _, mf := range mfs {
				got += len(mf.GetMetric())
			}
			if got != tc.want {
				t.Fatalf("got %d metrics, want %d", got, tc.want)
			}
		}
	}
}
