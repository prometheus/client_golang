// Copyright 2026 The Prometheus Authors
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

package prometheus_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/prometheus/client_golang/prometheus"
)

type tenantKey struct{}

// tenantGatherer reports a metric for the tenant found in the context of the
// request that triggered the gathering.
type tenantGatherer struct{}

func (g tenantGatherer) Gather() ([]*dto.MetricFamily, error) {
	return g.GatherWithContext(context.Background())
}

func (tenantGatherer) GatherWithContext(ctx context.Context) ([]*dto.MetricFamily, error) {
	tenant, ok := ctx.Value(tenantKey{}).(string)
	if !ok {
		return nil, nil
	}
	gauge := dto.MetricType_GAUGE
	return []*dto.MetricFamily{{
		Name: new("tenant_active_sessions"),
		Help: new("Number of active sessions of the tenant that is scraping."),
		Type: &gauge,
		Metric: []*dto.Metric{{
			Label: []*dto.LabelPair{{Name: new("tenant"), Value: new(tenant)}},
			Gauge: &dto.Gauge{Value: new(float64(3))},
		}},
	}}, nil
}

// This example shows a request-scoped value reaching a Gatherer. The static
// metrics come from a Registry, which does not look at the values in the
// context, and the per-tenant metrics from a custom GathererWithContext.
// Gatherers hands the context to the members that accept one.
func ExampleGatherWithContext() {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "build_info_gauge",
		Help: "Always 1.",
	}))
	gatherer := prometheus.Gatherers{reg, tenantGatherer{}}

	ctx := context.WithValue(context.Background(), tenantKey{}, "acme")
	mfs, err := prometheus.GatherWithContext(ctx, gatherer)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	for _, mf := range mfs {
		fmt.Print(mf.GetName())
		for _, lp := range mf.GetMetric()[0].GetLabel() {
			fmt.Printf(" %s=%s", lp.GetName(), lp.GetValue())
		}
		fmt.Println()
	}
	// Output:
	// build_info_gauge
	// tenant_active_sessions tenant=acme
}

// This example shows a deadline that is shorter than a Collector needs.
// GatherWithContext returns as soon as the deadline has passed, instead of
// waiting for the Collector. As Collect cannot be interrupted, the Collector
// still runs to its end in the background.
func ExampleRegistry_GatherWithContext() {
	release := make(chan struct{})
	desc := prometheus.NewDesc("slow_metric", "Collected from a slow backend.", nil, nil)

	// Registering an unchecked Collector does not call Collect.
	reg := prometheus.NewRegistry()
	reg.MustRegister(unchecked(func(ch chan<- prometheus.Metric) {
		<-release
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1)
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	_, err := reg.GatherWithContext(ctx)
	fmt.Println(err, errors.Is(err, context.DeadlineExceeded))

	close(release)
	// Output:
	// context deadline exceeded true
}
