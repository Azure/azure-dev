// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"encoding/json"
	"fmt"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
)

const maxSavedResultBytes = 256 * 1024 * 1024

type savedResult struct {
	raw json.RawMessage
}

func readSavedResult(
	ctx context.Context, path string, input Input, analyzer string, reservation *urlReservation,
) (savedResult, error) {
	if err := ctx.Err(); err != nil {
		return savedResult{}, err
	}
	data, info, err := localio.ReadBounded(path, maxSavedResultBytes)
	if err != nil {
		return savedResult{}, savedResultError(path, "could not be read as a bounded UTF-8 file", err)
	}
	recoverPending := false
	if reservation != nil {
		if path != reservation.entry.Path {
			return savedResult{}, savedResultError(path, "does not match the reserved path", nil)
		}
		recoverPending, err = reservation.entry.verifyResult(data)
		if err != nil {
			return savedResult{}, savedResultError(path, "does not match the indexed result fingerprint", err)
		}
	}
	var envelope struct {
		Result *struct {
			AnalyzerID string            `json:"analyzerId"`
			Contents   []json.RawMessage `json:"contents"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil ||
		envelope.Result == nil || envelope.Result.Contents == nil || envelope.Result.AnalyzerID == "" {
		return savedResult{}, savedResultError(path, "is not a complete CU analysis response", nil)
	}
	if envelope.Result.AnalyzerID != analyzer {
		return savedResult{}, savedResultError(path, "was produced by a different analyzer", nil)
	}
	if input.Path != "" {
		file, err := input.Open()
		if err != nil {
			return savedResult{}, err
		}
		source, statErr := file.Stat()
		closeErr := file.Close()
		if statErr != nil || closeErr != nil {
			return savedResult{}, savedResultError(path, "could not be compared with the source", nil)
		}
		if source.ModTime().After(info.ModTime()) {
			return savedResult{}, savedResultError(path, "is older than the source", nil)
		}
	}
	if recoverPending {
		if err := reservation.complete(ctx); err != nil {
			return savedResult{}, savedResultError(path, "matched but the index could not be completed; retry with -u", err)
		}
	}
	return savedResult{raw: data}, nil
}

func savedResultError(path, reason string, cause error) error {
	return &cuclient.Error{
		Kind: cuclient.ErrorValidation, Code: "invalid_saved_result",
		Message:    fmt.Sprintf("Saved result %q %s.", path, reason),
		Suggestion: "Use -f/--force to analyze again if needed; this may incur charges.",
		Cause:      cause,
	}
}
