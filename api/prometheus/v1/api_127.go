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

//go:build go1.27

// Package v1 provides bindings to the Prometheus HTTP API v1:
// http://prometheus.io/docs/querying/api/
package v1

import (
	"encoding/json"
	"fmt"

	"github.com/prometheus/common/model"
)

func (qr *queryResult) UnmarshalJSON(b []byte) error {
	v := struct {
		Type   model.ValueType `json:"resultType"`
		Result json.RawMessage `json:"result"`
	}{}

	err := json.Unmarshal(b, &v)
	if err != nil {
		return err
	}

	return qr.decodeResultRaw(v.Type, v.Result)
}

func (qr *queryResult) decodeResultRaw(valType model.ValueType, raw json.RawMessage) error {
	var err error
	switch valType {
	case model.ValScalar:
		var sv model.Scalar
		err = json.Unmarshal(raw, &sv)
		qr.v = &sv

	case model.ValString:
		var strv model.String
		err = json.Unmarshal(raw, &strv)
		qr.v = &strv

	case model.ValVector:
		var vv model.Vector
		err = json.Unmarshal(raw, &vv)
		qr.v = vv

	case model.ValMatrix:
		var mv model.Matrix
		err = json.Unmarshal(raw, &mv)
		qr.v = mv

	default:
		err = fmt.Errorf("unexpected value type %q", valType)
	}
	return err
}

func (qr *queryResult) decodeResultStream(dec *json.Decoder, valType model.ValueType) error {
	switch valType {
	case model.ValScalar:
		var sv model.Scalar
		err := dec.Decode(&sv)
		qr.v = &sv
		return err

	case model.ValString:
		var strv model.String
		err := dec.Decode(&strv)
		qr.v = &strv
		return err

	case model.ValVector:
		var vv model.Vector
		err := decodeSlice(dec, (*[]*model.Sample)(&vv))
		qr.v = vv
		return err

	case model.ValMatrix:
		var mv model.Matrix
		err := decodeSlice(dec, (*[]*model.SampleStream)(&mv))
		qr.v = mv
		return err

	default:
		if err := skipJSONValue(dec); err != nil {
			return err
		}
		return fmt.Errorf("unexpected value type %q", valType)
	}
}
