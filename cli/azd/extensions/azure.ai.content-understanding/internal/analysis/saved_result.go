// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Validates and renders a saved analysis response without submitting a new request.

package analysis

import (
	"context"
	"encoding/json"
	"fmt"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
)

const maxSavedResultBytes = 256 * 1024 * 1024

func reuseSavedResult(
	ctx context.Context, path string, input Input, analyzer, apiVersion string, reservation *urlReservation,
	llm, includeUsage bool,
) (any, json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	data, info, err := localio.ReadBounded(path, maxSavedResultBytes)
	if err != nil {
		return nil, nil, savedResultError(path, "could not be read as a bounded UTF-8 file", err)
	}
	recoverPending := false
	if reservation != nil {
		if path != reservation.entry.Path {
			return nil, nil, savedResultError(path, "does not match the reserved path", nil)
		}
		recoverPending, err = reservation.entry.verifyResult(data)
		if err != nil {
			return nil, nil, savedResultError(path, "does not match the indexed result fingerprint", err)
		}
	}
	envelope, err := analysisEnvelope(data)
	if err != nil {
		return nil, nil, savedResultError(path, "is not a complete CU analysis response", nil)
	}
	savedAnalyzer, savedVersion, err := cuclient.SavedAnalysisIdentity(data, envelope)
	if err != nil {
		return nil, nil, savedResultError(path, "is not a complete CU analysis response", nil)
	}
	if savedAnalyzer != analyzer {
		return nil, nil, savedResultError(path, "was produced by a different analyzer", nil)
	}
	if savedVersion == "" {
		return nil, nil, savedResultError(path, "does not record the API version it was produced with", nil)
	}
	if savedVersion != apiVersion {
		return nil, nil, savedResultError(path,
			fmt.Sprintf("was produced with API version %s, not the selected %s", savedVersion, apiVersion), nil)
	}
	if input.Path != "" {
		file, err := input.Open()
		if err != nil {
			return nil, nil, err
		}
		source, statErr := file.Stat()
		closeErr := file.Close()
		if statErr != nil || closeErr != nil {
			return nil, nil, savedResultError(path, "could not be compared with the source", nil)
		}
		if source.ModTime().After(info.ModTime()) {
			return nil, nil, savedResultError(path, "is older than the source", nil)
		}
	}
	// Validate the selected presentation before changing pending state; return
	// the payload to the caller only once recovery is durable.
	payload, usage, err := presentEnvelope(cuclient.AnalyzeResponse{JSON: data}, envelope, llm, includeUsage, true)
	if err != nil {
		return nil, nil, savedResultError(path, "cannot be rendered as requested", err)
	}
	if recoverPending {
		if err := reservation.complete(ctx); err != nil {
			return nil, nil, savedResultError(path, "matched but the index could not be completed; retry with -u", err)
		}
	}
	return payload, usage, nil
}

func savedResultError(path, reason string, cause error) error {
	return &cuclient.Error{
		Kind: cuclient.ErrorValidation, Code: "invalid_saved_result",
		Message:    fmt.Sprintf("Saved result %s %s.", localio.QuotePath(path), reason),
		Suggestion: "Use -f/--force to analyze again if needed; this may incur charges.",
		Cause:      cause,
	}
}
