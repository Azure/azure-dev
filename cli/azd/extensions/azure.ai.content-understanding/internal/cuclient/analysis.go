// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Validates analysis content types and decodes fresh and saved service responses.

package cuclient

import (
	"bytes"
	"encoding/json"
	"mime"
	"strings"
	"time"

	restclient "azure.ai.content-understanding/cu-rest-client"
)

func validateContentType(contentType string) (string, error) {
	if contentType == "" {
		return "", nil
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.Contains(mediaType, "/") || strings.ContainsAny(contentType, "\r\n") {
		return "", validationError("invalid_content_type", "Specify a valid input MIME type.")
	}
	return contentType, nil
}

func parseAnalysisResult(body json.RawMessage, analyzerID, apiVersion string) (AnalysisResult, error) {
	result, err := decodeAnalysisResult(body)
	if err != nil {
		return AnalysisResult{}, err
	}
	if (result.AnalyzerID != "" && result.AnalyzerID != analyzerID) ||
		(result.APIVersion != "" && result.APIVersion != apiVersion) {
		return AnalysisResult{}, malformedResponse()
	}
	return result, nil
}

// SavedAnalysisIdentity validates saved CLI data with the fresh response decoders
// and returns its analyzer ID and API version; the API version may be empty.
// envelope is the exact-key view of raw that will be used for rendering.
func SavedAnalysisIdentity(
	raw json.RawMessage, envelope map[string]json.RawMessage,
) (analyzerID, apiVersion string, err error) {
	var wire restclient.AnalyzeResponse
	if !exactAnalysisFields(envelope, "status", "result") || json.Unmarshal(raw, &wire) != nil {
		return "", "", malformedResponse()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(wire.Result, &fields) != nil || !exactAnalysisFields(fields, "analyzerId", "contents") {
		return "", "", malformedResponse()
	}
	result, err := decodeAnalysisResult(wire.Result)
	if err != nil || result.AnalyzerID == "" {
		return "", "", malformedResponse()
	}
	if _, err = parseUsage(wire.Usage); err != nil {
		return "", "", err
	}
	// If a case-variant key also appeared, validate the exact usage value
	// that presentation reads, even if it wasn't the one the decoder selected.
	if usage := envelope["usage"]; usage != nil && !bytes.Equal(usage, wire.Usage) {
		if _, err = parseUsage(usage); err != nil {
			return "", "", err
		}
	}
	return result.AnalyzerID, result.APIVersion, nil
}

// Required fields must be present at their exact spelling, and a tagged Go
// decoder must not be able to read a different value via a case-variant key.
func exactAnalysisFields(object map[string]json.RawMessage, required ...string) bool {
	for _, field := range required {
		exact, present := object[field]
		if !present {
			return false
		}
		for key, value := range object {
			if key != field && strings.EqualFold(key, field) && !bytes.Equal(value, exact) {
				return false
			}
		}
	}
	return true
}

func decodeAnalysisResult(body json.RawMessage) (AnalysisResult, error) {
	var wire struct {
		AnalyzerID string            `json:"analyzerId"`
		APIVersion string            `json:"apiVersion"`
		CreatedAt  time.Time         `json:"createdAt"`
		Contents   []json.RawMessage `json:"contents"`
		Warnings   []wireDiagnostic  `json:"warnings"`
		Infos      []wireDiagnostic  `json:"infos"`
	}
	if err := decodeWire(body, &wire); err != nil {
		return AnalysisResult{}, err
	}
	if wire.Contents == nil {
		return AnalysisResult{}, malformedResponse()
	}
	contents := make([]Content, 0, len(wire.Contents))
	for _, raw := range wire.Contents {
		var content struct {
			Kind     string                     `json:"kind"`
			MIMEType string                     `json:"mimeType"`
			Markdown string                     `json:"markdown"`
			Fields   map[string]json.RawMessage `json:"fields"`
		}
		if err := decodeWire(raw, &content); err != nil {
			return AnalysisResult{}, err
		}
		if content.Kind == "" {
			return AnalysisResult{}, malformedResponse()
		}
		contents = append(contents, Content{
			Kind: content.Kind, Markdown: content.Markdown, Fields: content.Fields, JSON: raw,
		})
	}
	return AnalysisResult{
		AnalyzerID: wire.AnalyzerID, APIVersion: wire.APIVersion, CreatedAt: wire.CreatedAt,
		Contents: contents, Warnings: diagnostics(wire.Warnings, false), Infos: diagnostics(wire.Infos, false),
		JSON: body,
	}, nil
}
