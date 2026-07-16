// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views

import (
	"bytes"
	"fmt"

	"github.com/fxamacker/cbor/v2"

	"github.com/sourcenetwork/defradb/client"
)

// InvalidationReason identifies why a view rebuild was requested.
type InvalidationReason string

const (
	InvalidationReasonTruncate   InvalidationReason = "truncate"
	InvalidationReasonDefinition InvalidationReason = "definition"
	InvalidationReasonRepair     InvalidationReason = "repair"
)

// InvalidationPhase identifies whether the invalidating operation is still active.
type InvalidationPhase string

const (
	InvalidationPhaseDeleting InvalidationPhase = "deleting"
	InvalidationPhaseReady    InvalidationPhase = "ready"
)

// Invalidation is one durable collection- or view-wide rebuild request.
type Invalidation struct {
	Reason           InvalidationReason
	Timestamp        int64
	Phase            InvalidationPhase
	DependencyCursor []byte
}

// EncodeInvalidation encodes an invalidation as one version byte followed by canonical CBOR.
func EncodeInvalidation(invalidation Invalidation) ([]byte, error) {
	if err := invalidation.validate(); err != nil {
		return nil, err
	}
	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}
	body, err := em.Marshal([]any{
		string(invalidation.Reason),
		invalidation.Timestamp,
		string(invalidation.Phase),
		invalidation.DependencyCursor,
	})
	if err != nil {
		return nil, fmt.Errorf("encode invalidation: %w", err)
	}
	return append([]byte{codecVersion}, body...), nil
}

// DecodeInvalidation decodes a strictly canonical, versioned invalidation.
func DecodeInvalidation(data []byte) (Invalidation, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return Invalidation{}, err
	}
	items, err := decodeArray(body, 4, "invalidation")
	if err != nil {
		return Invalidation{}, err
	}

	result := Invalidation{}
	var reason string
	reason, err = decodeRequired[string](items[0])
	if err != nil {
		return Invalidation{}, fmt.Errorf("decode invalidation reason: %w", err)
	}
	result.Reason = InvalidationReason(reason)
	result.Timestamp, err = decodeRequired[int64](items[1])
	if err != nil {
		return Invalidation{}, fmt.Errorf("decode invalidation timestamp: %w", err)
	}
	var phase string
	phase, err = decodeRequired[string](items[2])
	if err != nil {
		return Invalidation{}, fmt.Errorf("decode invalidation phase: %w", err)
	}
	result.Phase = InvalidationPhase(phase)
	if err := cbor.Unmarshal(items[3], &result.DependencyCursor); err != nil {
		return Invalidation{}, fmt.Errorf("decode invalidation dependency cursor: %w", err)
	}
	if err := result.validate(); err != nil {
		return Invalidation{}, err
	}

	canonical, err := EncodeInvalidation(result)
	if err != nil {
		return Invalidation{}, err
	}
	if !bytes.Equal(data, canonical) {
		return Invalidation{}, fmt.Errorf("invalidation is not canonically encoded")
	}
	return result, nil
}

func (invalidation Invalidation) validate() error {
	switch invalidation.Reason {
	case InvalidationReasonTruncate, InvalidationReasonDefinition, InvalidationReasonRepair:
	default:
		return fmt.Errorf("invalid invalidation reason %q", invalidation.Reason)
	}
	switch invalidation.Phase {
	case InvalidationPhaseDeleting, InvalidationPhaseReady:
	default:
		return fmt.Errorf("invalid invalidation phase %q", invalidation.Phase)
	}
	return nil
}
