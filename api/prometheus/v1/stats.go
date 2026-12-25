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
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/prometheus/common/model"
)

// QueryStats holds the statistics Prometheus reports for a query when it is
// asked for them with the stats=all parameter. See WithStatsResult.
//
// Only fields that the server sent are populated. Servers that predate a
// field leave it at its zero value.
type QueryStats struct {
	Timings QueryTimings
	Samples QuerySamples
}

// QueryTimings holds the time Prometheus spent in each phase of a query.
type QueryTimings struct {
	// EvalTotalTime is the total time spent evaluating the query, including
	// query preparation, inner evaluation and sorting of the result.
	EvalTotalTime time.Duration
	// ResultSortTime is the time spent sorting the result.
	ResultSortTime time.Duration
	// QueryPreparationTime is the time spent preparing the query, for
	// example selecting series from storage.
	QueryPreparationTime time.Duration
	// InnerEvalTime is the time spent in the evaluation of the expression.
	InnerEvalTime time.Duration
	// ExecQueueTime is the time the query waited in the execution queue.
	ExecQueueTime time.Duration
	// ExecTotalTime is the total time the query took, including the time
	// spent waiting in the execution queue.
	ExecTotalTime time.Duration
}

// QuerySamples holds sample counts for a query.
type QuerySamples struct {
	// TotalQueryableSamples is the number of samples that were available to
	// the query, counted per step.
	TotalQueryableSamples int64
	// TotalQueryableSamplesPerStep is TotalQueryableSamples broken down by
	// evaluation step. It is empty unless the server tracked steps.
	TotalQueryableSamplesPerStep []StepSamples
	// SamplesRead is the number of samples read from storage.
	SamplesRead int64
	// SamplesReadPerStep is SamplesRead broken down by evaluation step.
	SamplesReadPerStep []StepSamples
	// SeriesTouched is the number of series the query read from.
	SeriesTouched int64
	// PeakSamples is the highest number of samples the query held in memory
	// at one time.
	PeakSamples int64
}

// StepSamples is a sample count at one evaluation step of a query.
type StepSamples struct {
	Time    model.Time
	Samples int64
}

// WithStatsResult asks Prometheus for the query statistics (it implies
// WithStats(AllStatsValue)) and copies them into dst once the response has
// been decoded successfully, so Query and QueryRange keep their signatures.
//
// dst is left untouched if the call fails, if the response carries no
// statistics (for example because the server does not support them) or if
// the statistics cannot be decoded. A query result is never discarded because
// its statistics are unreadable. A nil dst makes the option a no-op.
//
// dst is written by the goroutine that makes the call, before the call
// returns. Do not share one QueryStats between calls that run concurrently,
// and use a fresh value per call if you need to tell "no statistics" from
// statistics left over by an earlier call.
//
// If a later WithStats option is given it replaces the stats parameter, but
// dst is still filled if the server sends statistics.
func WithStatsResult(dst *QueryStats) Option {
	return func(o *apiOptions) {
		if dst == nil {
			return
		}
		o.stats = AllStatsValue
		o.statsResult = dst
	}
}

// wireQueryStats is the JSON form of data.stats in a query response.
type wireQueryStats struct {
	Timings *struct {
		EvalTotalTime        float64 `json:"evalTotalTime"`
		ResultSortTime       float64 `json:"resultSortTime"`
		QueryPreparationTime float64 `json:"queryPreparationTime"`
		InnerEvalTime        float64 `json:"innerEvalTime"`
		ExecQueueTime        float64 `json:"execQueueTime"`
		ExecTotalTime        float64 `json:"execTotalTime"`
	} `json:"timings"`
	Samples *struct {
		TotalQueryableSamples        int64          `json:"totalQueryableSamples"`
		TotalQueryableSamplesPerStep []wireStepStat `json:"totalQueryableSamplesPerStep"`
		SamplesRead                  int64          `json:"samplesRead"`
		SamplesReadPerStep           []wireStepStat `json:"samplesReadPerStep"`
		SeriesTouched                int64          `json:"seriesTouched"`
		PeakSamples                  int64          `json:"peakSamples"`
	} `json:"samples"`
}

// wireStepStat is a [timestamp in seconds, count] pair. Prometheus encodes
// the count as a number, but older versions and proxies may quote it, so both
// forms are accepted.
type wireStepStat StepSamples

func (s *wireStepStat) UnmarshalJSON(b []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(b, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("query stats step has %d elements, want 2", len(pair))
	}
	ts, err := strconv.ParseFloat(string(bytes.Trim(pair[0], `"`)), 64)
	if err != nil {
		return err
	}
	n, err := strconv.ParseInt(string(bytes.Trim(pair[1], `"`)), 10, 64)
	if err != nil {
		// Tolerate a count written as a float such as 3.0 or 1e3.
		f, ferr := strconv.ParseFloat(string(bytes.Trim(pair[1], `"`)), 64)
		// Reject values that do not fit in an int64 rather than rely on the
		// implementation-defined float conversion.
		if ferr != nil || math.IsNaN(f) || f < -(1<<63) || f >= 1<<63 {
			return err
		}
		n = int64(f)
	}
	s.Time = model.Time(math.Round(ts * 1000))
	s.Samples = n
	return nil
}

// secondsToDuration converts fractional seconds to a Duration, saturating
// instead of overflowing.
func secondsToDuration(s float64) time.Duration {
	d := math.Round(s * float64(time.Second))
	switch {
	case d >= math.MaxInt64:
		return time.Duration(math.MaxInt64)
	case d <= math.MinInt64:
		return time.Duration(math.MinInt64)
	}
	return time.Duration(d)
}

func stepSamples(in []wireStepStat) []StepSamples {
	if len(in) == 0 {
		return nil
	}
	out := make([]StepSamples, len(in))
	for i, s := range in {
		out[i] = StepSamples(s)
	}
	return out
}

// decodeQueryStats decodes data.stats. It reports false if raw is absent,
// null, or not a statistics object.
func decodeQueryStats(raw []byte) (QueryStats, bool) {
	var qs QueryStats
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return qs, false
	}
	var w wireQueryStats
	if err := json.Unmarshal(raw, &w); err != nil {
		return qs, false
	}
	if t := w.Timings; t != nil {
		qs.Timings = QueryTimings{
			EvalTotalTime:        secondsToDuration(t.EvalTotalTime),
			ResultSortTime:       secondsToDuration(t.ResultSortTime),
			QueryPreparationTime: secondsToDuration(t.QueryPreparationTime),
			InnerEvalTime:        secondsToDuration(t.InnerEvalTime),
			ExecQueueTime:        secondsToDuration(t.ExecQueueTime),
			ExecTotalTime:        secondsToDuration(t.ExecTotalTime),
		}
	}
	if s := w.Samples; s != nil {
		qs.Samples = QuerySamples{
			TotalQueryableSamples:        s.TotalQueryableSamples,
			TotalQueryableSamplesPerStep: stepSamples(s.TotalQueryableSamplesPerStep),
			SamplesRead:                  s.SamplesRead,
			SamplesReadPerStep:           stepSamples(s.SamplesReadPerStep),
			SeriesTouched:                s.SeriesTouched,
			PeakSamples:                  s.PeakSamples,
		}
	}
	return qs, true
}

// decodeStats keeps data.stats on qr if WithStatsResult asked for them. It
// must only be called after the query result itself was decoded
// successfully. It does not touch the WithStatsResult destination: the
// envelope around data, including its status, is checked only after data has
// been decoded, so the call can still fail at this point.
func (qr *queryResult) decodeStats(raw []byte) {
	if !qr.wantStats {
		return
	}
	if qs, ok := decodeQueryStats(raw); ok {
		qr.stats = &qs
	}
}

// storeStats copies the statistics kept by decodeStats into dst. Query and
// QueryRange call it only when the whole call succeeded, so that a failed
// call leaves dst untouched.
func (qr *queryResult) storeStats(dst *QueryStats) {
	if dst != nil && qr.stats != nil {
		*dst = *qr.stats
	}
}
