// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizationAndCaseAreIndependent(t *testing.T) {
	root := testutil.TempDir(t)
	for _, tc := range []struct {
		name, a, b string
		rules      localio.NameSemantics
		want       bool
	}{
		{"normalization only", "café.json", "cafe\u0301.json", localio.NameSemantics{CaseDistinct: true}, true},
		{"case only", "café.json", "CAFÉ.json", localio.NameSemantics{NormalizationDistinct: true}, true},
		{"canonical but distinct", "café.json", "cafe\u0301.json",
			localio.NameSemantics{NormalizationDistinct: true}, false},
		{"case distinct", "café.json", "CAFE\u0301.json", localio.NameSemantics{CaseDistinct: true}, false},
		{"both fold", "café.json", "CAFE\u0301.json", localio.NameSemantics{}, true},
		{"missing parent", "café/result.json", "cafe\u0301/result.json", localio.NameSemantics{CaseDistinct: true}, true},
		{"ancestor conflict", "café.json", "cafe\u0301.json/next", localio.NameSemantics{}, true},
		{"not canonically equivalent", "cafe.json", "café.json", localio.NameSemantics{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pathComponentsOverlap(
				filepath.Join(root, filepath.FromSlash(tc.a)), filepath.Join(root, filepath.FromSlash(tc.b)),
				false, false, func(string) localio.NameSemantics { return tc.rules },
			)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestComparePathsDetectsAliasedParents(t *testing.T) {
	root := testutil.TempDir(t)
	longParent := filepath.Join(root, "LongDirectory")
	require.NoError(t, os.Mkdir(longParent, 0o700))
	parentInfo, err := os.Stat(longParent)
	require.NoError(t, err)

	longPath := filepath.Join(longParent, "saved.json")
	shortPath := filepath.Join(root, "LONGDI~1", "saved.json")
	stat := func(path string) (os.FileInfo, error) {
		switch filepath.Clean(path) {
		case filepath.Join(root, "LongDirectory"), filepath.Join(root, "LONGDI~1"):
			return parentInfo, nil
		default:
			return os.Stat(path)
		}
	}
	semantics := func(string) localio.NameSemantics {
		return localio.NameSemantics{CaseDistinct: true, NormalizationDistinct: true}
	}

	conflict, err := comparePaths(longPath, shortPath, false, false, semantics, stat)
	require.NoError(t, err)
	assert.True(t, conflict, "the same absent leaf under an aliased parent conflicts")
	conflict, err = comparePaths(
		longPath, filepath.Join(root, "LONGDI~1", "other.json"), false, false, semantics, stat,
	)
	require.NoError(t, err)
	assert.False(t, conflict, "different leaves in a case-sensitive directory remain distinct")
}

// Guarded writes publish by link or rename and never write through an existing
// inode, so hard links are independent destinations wherever they live.
func TestHardLinkedDestinationsAreIndependent(t *testing.T) {
	for _, tc := range []struct{ name, other string }{
		{"same directory", "other.json"},
		{"different directories", filepath.Join("elsewhere", "saved.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.TempDir(t)
			first := filepath.Join(root, "saved.json")
			second := filepath.Join(root, tc.other)
			require.NoError(t, os.MkdirAll(filepath.Dir(second), 0o700))
			require.NoError(t, os.WriteFile(first, []byte("first"), 0o600))
			if err := os.Link(first, second); err != nil {
				t.Skipf("hard links are unavailable: %v", err)
			}

			conflict, err := pathsConflict(first, false, second, false)
			require.NoError(t, err)
			assert.False(t, conflict)

			require.NoError(t, localio.Write(second, []byte("second"), true))
			body, err := os.ReadFile(first) // #nosec G304 -- Reads the test-created file.
			require.NoError(t, err)
			assert.Equal(t, "first", string(body), "replacing one link leaves the other entry intact")
		})
	}
}

func TestComparePathsAttributesInspectionFailure(t *testing.T) {
	root := testutil.TempDir(t)
	longParent := filepath.Join(root, "LongDirectory")
	require.NoError(t, os.Mkdir(longParent, 0o700))
	longPath := filepath.Join(longParent, "saved.json")
	shortPath := filepath.Join(root, "LONGDI~1", "saved.json")
	stat := func(path string) (os.FileInfo, error) {
		if filepath.Clean(path) == filepath.Join(root, "LONGDI~1") {
			return nil, fs.ErrPermission
		}
		return os.Stat(path)
	}

	_, err := comparePaths(longPath, shortPath, false, false, localio.DirectoryNameSemantics, stat)
	require.ErrorIs(t, err, fs.ErrPermission)
	var inspection *pathInspectionError
	require.ErrorAs(t, err, &inspection)
	path, cause := inspection.failure(1)
	assert.Equal(t, filepath.Join(root, "LONGDI~1"), path)
	assert.ErrorIs(t, cause, fs.ErrPermission)
	_, cause = inspection.failure(0)
	assert.NoError(t, cause, "the inspectable side is not implicated")
}

func TestAbsentNormalizedLocalDestinations(t *testing.T) {
	for _, tc := range []struct {
		name, saved, output string
		simulated           bool
		llm                 bool
	}{
		{"simulated normalization-insensitive Markdown", "missing/café.json", "missing/cafe\u0301.json", true, true},
		{"simulated normalization-insensitive JSON", "café/result.json", "cafe\u0301/result.json", true, false},
		{"native leaf", "missing/café.json", "missing/cafe\u0301.json", false, true},
		{"native parents", "café/result.json", "cafe\u0301/result.json", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.TempDir(t)
			t.Chdir(dir)
			distinct := !tc.simulated && localio.DirectoryNameSemantics(dir).NormalizationDistinct
			if !tc.simulated {
				// Independently observe the storage in test setup, before running
				// read-only preflight with neither destination nor parent present.
				require.NoError(t, localio.Write("café.witness", []byte("witness"), false))
				_, err := os.Stat("cafe\u0301.witness")
				require.True(t, err == nil || errors.Is(err, fs.ErrNotExist), "%v", err)
				if distinct {
					require.ErrorIs(t, err, fs.ErrNotExist)
				}
				require.NoError(t, os.Remove("café.witness"))
			}
			t.Logf("canonical spellings treated as distinct: %t", distinct)
			inputs := discoverFiles(t, "input.pdf")
			opts := ResultOptions{
				ResultFile: filepath.FromSlash(tc.saved),
				OutputOptions: OutputOptions{
					Existing: "reanalyze", File: filepath.FromSlash(tc.output), LLMInput: tc.llm,
				},
			}
			plan, err := PlanResults(t.Context(), inputs, opts)
			require.NoError(t, err)
			if tc.simulated {
				require.NoError(t, validateResultPaths(t.Context(), &plan,
					func(a string, ar bool, b string, br bool) (bool, error) {
						return pathsConflictWithSemantics(a, ar, b, br,
							func(string) localio.NameSemantics {
								return localio.NameSemantics{CaseDistinct: true}
							}, os.Stat,
						)
					}))
			}
			assert.False(t, sharedResult(plan.Outputs[0], plan.targets[0], &plan),
				"canonically equivalent spellings are not an intentional shared JSON target")
			wantStatus := "failed"
			if distinct {
				wantStatus = "analyzed"
			}
			preview, err := plan.PreviewResults(runOptions().Analyzer)
			require.NoError(t, err)
			require.Len(t, preview.Outputs, 1)
			assert.Equal(t, wantStatus, preview.Outputs[0].Status)
			assert.NoDirExists(t, filepath.Dir(opts.ResultFile))
			assert.NoDirExists(t, filepath.Dir(opts.File))

			var calls int
			execution, err := Execute(t.Context(), fakeAnalysisClient{analyze: func(
				context.Context, cuclient.AnalyzeRequest,
			) (cuclient.AnalyzeResponse, error) {
				calls++
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
			}}, plan, runOptions())
			require.Len(t, execution.Records, 1)
			assert.Equal(t, wantStatus, execution.Records[0].Status)
			if !distinct {
				require.ErrorContains(t, err, "conflict")
				assert.Zero(t, calls)
				assert.NoDirExists(t, filepath.Dir(opts.ResultFile))
				assert.NoDirExists(t, filepath.Dir(opts.File))
				assert.NoDirExists(t, "cu-results")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			body, err := localio.Read(opts.ResultFile)
			require.NoError(t, err)
			assert.Equal(t, terminal, string(body))
			body, err = localio.Read(opts.File)
			require.NoError(t, err)
			assert.NotEmpty(t, body)
			assert.False(t, json.Valid(body), "Markdown must not replace the exact JSON destination")
		})
	}
}
