// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package testutil

import (
	"fmt"
	"strconv"
)

// MalformedAnalysisResponses supplies the same bad typed values to fresh,
// local reuse/skip, and pending URL recovery tests.
func MalformedAnalysisResponses(analyzer string) []struct{ Name, Body string } {
	const content = `[{"kind":"document","markdown":"Example"}]`
	envelope := func(result, extra string) string {
		return `{"status":"Succeeded","result":` + result + extra + `}`
	}
	result := func(contents, extra string) string {
		return `{"analyzerId":` + strconv.Quote(analyzer) + `,"contents":` + contents + extra + `}`
	}
	cases := []struct{ Name, Body string }{
		{"id", envelope(result(content, ""), `,"id":false`)},
		{"status", `{"status":false,"result":` + result(content, "") + `}`},
		{"analyzerId", envelope(`{"analyzerId":false,"contents":`+content+`}`, "")},
		{"apiVersion", envelope(result(content, `,"apiVersion":false`), "")},
		{"createdAt type", envelope(result(content, `,"createdAt":false`), "")},
		{"createdAt format", envelope(result(content, `,"createdAt":"not a timestamp"`), "")},
		{"contents", envelope(result(`{}`, ""), "")},
		{"content kind", envelope(result(`[{"kind":false}]`, ""), "")},
		{"content mimeType", envelope(result(`[{"kind":"document","mimeType":false}]`, ""), "")},
		{"content markdown", envelope(result(`[{"kind":"document","markdown":false}]`, ""), "")},
		{"content fields", envelope(result(`[{"kind":"document","fields":[]}]`, ""), "")},
		{"warnings element", envelope(result(content, `,"warnings":[false]`), "")},
		{"warning code", envelope(result(content, `,"warnings":[{"code":false}]`), "")},
		{"warning message", envelope(result(content, `,"warnings":[{"message":false}]`), "")},
		{"info target", envelope(result(content, `,"infos":[{"target":false}]`), "")},
		{"info details", envelope(result(content, `,"infos":[{"details":{}}]`), "")},
		{"nested diagnostic", envelope(result(content, `,"infos":[{"details":[{"message":false}]}]`), "")},
		{"usage", envelope(result(content, ""), `,"usage":[]`)},
		{"usage tokens values", envelope(result(content, ""), `,"usage":{"tokens":{"input":false}}`)},
	}
	for _, field := range []string{
		"documentPagesMinimal", "documentPagesBasic", "documentPagesStandard",
		"documentPagesMinimalInline", "documentPagesBasicInline", "documentPagesStandardInline",
		"audioHours", "videoHours", "contextualizationTokens", "advancedContextualizationTokens", "tokens",
	} {
		cases = append(cases, struct{ Name, Body string }{
			"usage " + field, envelope(result(content, ""), fmt.Sprintf(`,"usage":{%q:false}`, field)),
		})
	}
	return cases
}
