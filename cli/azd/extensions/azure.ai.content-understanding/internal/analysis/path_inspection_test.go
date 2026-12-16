// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aliasStat makes alias report the identity of target, as an NTFS 8.3, case,
// or Unicode alias of an existing entry would.
func aliasStat(alias, target string, next statFunc) statFunc {
	return func(path string) (os.FileInfo, error) {
		clean := filepath.Clean(path)
		if clean == alias || strings.HasPrefix(clean, alias+string(filepath.Separator)) {
			return next(target + clean[len(alias):])
		}
		return next(path)
	}
}

func countingClient(calls *atomic.Int32) fakeAnalysisClient {
	return fakeAnalysisClient{analyze: func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		calls.Add(1)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(terminal)}, nil
	}}
}

func readResultReport(t *testing.T, path string) resultReport {
	t.Helper()
	body, err := localio.Read(path)
	require.NoError(t, err)
	var report resultReport
	require.NoError(t, json.Unmarshal(body, &report))
	require.Equal(t, "cu-cli/analyze-report/v2", report.Schema)
	return report
}

func caseSensitive(string) localio.NameSemantics {
	return localio.NameSemantics{CaseDistinct: true, NormalizationDistinct: true}
}

func TestComparePathsIsTriState(t *testing.T) {
	root := testutil.TempDir(t)
	reserved := filepath.Join(root, "D", "x.json")
	require.NoError(t, os.MkdirAll(reserved, 0o700)) // A directory took the reserved name.
	alias := filepath.Join(root, "D", "X~1.JSO")
	stat := aliasStat(alias, reserved, os.Stat)

	t.Run("identity of an existing ancestor is overlap", func(t *testing.T) {
		covered, err := comparePaths(reserved, filepath.Join(alias, "next.json"), true, true, caseSensitive, stat)
		require.NoError(t, err)
		assert.True(t, covered)
		overlap, err := comparePaths(filepath.Join(alias, "next.json"), reserved, false, false, caseSensitive, stat)
		require.NoError(t, err)
		assert.True(t, overlap)
		assert.False(t, pathComponentsOverlap(reserved, filepath.Join(alias, "next.json"), true, true, caseSensitive),
			"the lexical comparison alone misses this alias")
	})
	t.Run("distinct existing siblings prove separation", func(t *testing.T) {
		require.NoError(t, os.Mkdir(filepath.Join(root, "other"), 0o700))
		probe := func(path string) (os.FileInfo, error) {
			if strings.Contains(path, "deep") {
				return nil, fs.ErrPermission // Deeper components are never needed.
			}
			return os.Stat(path)
		}
		overlap, err := comparePaths(
			filepath.Join(root, "D", "deep", "a.json"), filepath.Join(root, "other", "deep", "a.json"),
			false, false, caseSensitive, probe,
		)
		require.NoError(t, err)
		assert.False(t, overlap)
	})
	t.Run("an uninspectable divergence is neither", func(t *testing.T) {
		denied := func(path string) (os.FileInfo, error) {
			if filepath.Clean(path) == filepath.Join(root, "D", "Y~1") {
				return nil, fs.ErrPermission
			}
			return os.Stat(path)
		}
		overlap, err := comparePaths(
			filepath.Join(root, "D", "y", "a.json"), filepath.Join(root, "D", "Y~1", "a.json"),
			false, false, caseSensitive, denied,
		)
		require.ErrorIs(t, err, fs.ErrPermission)
		assert.False(t, overlap)
		assert.False(t, inspectionFailedSide(err, 0))
		assert.True(t, inspectionFailedSide(err, 1))
	})
}

// R1-01: an alias of an existing reserved directory blocks allocation in
// planning and under the locked claim, before the serial loop.
func TestURLAllocationRejectsAliasOfReservedDirectory(t *testing.T) {
	workDir := testutil.TempDir(t)
	index := newURLIndex(workDir, testutil.TempDir(t))
	first, err := describeURL("https://example.com/first.pdf")
	require.NoError(t, err)
	second, err := describeURL("https://example.com/second.pdf")
	require.NoError(t, err)
	reserved := filepath.Join(workDir, "D", "x.json")
	_, err = index.claim(t.Context(), first, "file:"+pathKey(reserved), fixedURLEntry(first, "", reserved), false)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(reserved, 0o700)) // The saved file was replaced by a directory.
	alias := filepath.Join(workDir, "D", "X~1.JSO")
	index.stat = aliasStat(alias, reserved, os.Stat)

	state, key, err := index.load()
	require.NoError(t, err)
	scope := "dir:" + pathKey(alias)
	_, err = chooseURLEntryWithStat(
		t.Context(), state.Entries, urlEntryID(key, second, scope), second, alias, "", nil, index.stat,
	)
	require.ErrorContains(t, err, "blocks URL result allocation")

	_, err = index.planEntry(t.Context(), state.Entries, urlEntryID(key, second, scope), second, scope,
		alias, "", nil, false)
	require.ErrorContains(t, err, "blocks URL result allocation")

	before, err := localio.Read(index.path)
	require.NoError(t, err)
	_, err = index.claim(t.Context(), second, scope,
		urlEntry{Path: filepath.Join(alias, "example_com_second.pdf.result.json"), Name: "example_com_second.pdf"},
		true)
	require.ErrorContains(t, err, "blocks URL result allocation")
	after, err := localio.Read(index.path)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the locked claim must not reserve beneath another reservation")

	// A planned (in-batch) reservation is checked the same way.
	_, err = chooseURLEntryWithStat(
		t.Context(), nil, "current", second, alias, "", []string{reserved}, index.stat,
	)
	require.ErrorContains(t, err, "blocks URL result allocation")
}

// R1-01/R1-02: when a reserved ancestor cannot be inspected, allocation stops
// with a staged error instead of allocating or looping.
func TestURLAllocationStopsWhenReservedAncestorIsUninspectable(t *testing.T) {
	root := testutil.TempDir(t)
	reserved := filepath.Join(root, "D", "x.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(reserved), 0o700))
	alias := filepath.Join(root, "D", "X~1.JSO")
	stat := func(path string) (os.FileInfo, error) {
		if filepath.Clean(path) == alias {
			return nil, fs.ErrPermission
		}
		return os.Stat(path)
	}
	source, err := describeURL("https://example.com/second.pdf")
	require.NoError(t, err)
	entry, err := chooseURLEntryWithStat(
		t.Context(), map[string]urlEntry{"other": {Path: reserved, Name: "x"}}, "current", source, alias, "", nil, stat,
	)
	var check *destinationCheckError
	require.ErrorAs(t, err, &check)
	assert.Equal(t, alias, check.path)
	assert.Equal(t, "save-result-json", check.stage)
	require.ErrorIs(t, err, fs.ErrPermission)
	// R2-02: the failure keeps the serial-0 candidate as the planned destination.
	candidate := filepath.Join(alias, "example_com_second.pdf.result.json")
	assert.Equal(t, urlEntry{Path: candidate, Name: "example_com_second.pdf"}, entry)
	assert.Contains(t, err.Error(), "this input's planned result destination "+strconv.Quote(candidate))
}

// R2-02: when the pre-loop reserved-ancestor inspection fails in planning or
// under the locked runtime claim, the v2 report keeps the planned serial-0
// result and output paths, stage save-result-json, and names the checked path
// as part of this input's destination or of another URL's reservation.
func TestUninspectableReservedAncestorKeepsV2PlannedPaths(t *testing.T) {
	for _, phase := range []string{"planning", "runtime claim"} {
		for _, tc := range []struct {
			name, denied, owner string
		}{
			{"this input's directory", filepath.Join("D", "y"), "part of this input's planned result destination"},
			{"another URL's reservation", filepath.Join("D", "x.json"), "part of the path reserved by another URL"},
		} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				workDir := testutil.TempDir(t)
				t.Chdir(workDir)
				require.NoError(t, os.Mkdir("D", 0o700))
				reserved, denied := filepath.Join(workDir, "D", "x.json"), filepath.Join(workDir, tc.denied)
				resultDir, outDir := filepath.Join(workDir, "D", "y"), filepath.Join(workDir, "out")
				report := filepath.Join(workDir, "report.json")
				stat := func(path string) (os.FileInfo, error) {
					if filepath.Clean(path) == denied {
						return nil, fs.ErrPermission
					}
					return os.Stat(path)
				}
				reserveFirst := func() {
					t.Helper()
					inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/first.pdf"}})
					require.NoError(t, err)
					first, err := PlanResults(t.Context(), inputs, ResultOptions{
						OutputOptions: OutputOptions{Existing: "error"}, ResultFile: reserved,
					})
					require.NoError(t, err)
					require.NoError(t, first.targets[0].err)
					remote := first.targets[0].remote
					_, err = remote.reserve(t.Context(), *first.targets[0].resultPath, false)
					require.NoError(t, err)
				}
				if phase == "planning" {
					reserveFirst()
				}
				inputs, err := Discover(t.Context(), InputOptions{URLs: []string{"https://example.com/second.pdf"}})
				require.NoError(t, err)
				plan, err := PlanResults(t.Context(), inputs, ResultOptions{
					OutputOptions:   OutputOptions{Existing: "error", Directory: outDir, Report: report},
					ResultDirectory: resultDir,
					stat:            stat,
				})
				require.NoError(t, err)
				require.NoError(t, plan.reportErr)
				if phase == "planning" {
					require.Error(t, plan.targets[0].err)
				} else {
					require.NoError(t, plan.targets[0].err)
					reserveFirst()
				}

				var calls atomic.Int32
				_, err = Execute(t.Context(), countingClient(&calls), plan, runOptions())
				requireCode(t, err, "analysis_failed")
				assert.Zero(t, calls.Load())

				summary := readResultReport(t, report)
				require.Len(t, summary.Results, 1)
				record := summary.Results[0]
				t.Logf("v2 record error: %s", record.Error)
				wantResult := filepath.Join(resultDir, "example_com_second.pdf.result.json")
				wantOutput := filepath.Join(outDir, "example_com_second.pdf.result.json")
				assert.Equal(t, "failed", record.Status)
				assert.Equal(t, "save-result-json", record.Stage)
				assert.Equal(t, &wantResult, record.ResultPath)
				assert.Equal(t, &wantOutput, record.Output)
				assert.Contains(t, record.Error, "cannot inspect destination "+strconv.Quote(denied))
				assert.Contains(t, record.Error, tc.owner)
				assert.Contains(t, record.Error, strconv.Quote(wantResult), "the planned destination is named")
				assert.Contains(t, record.Error, strconv.Quote(reserved), "the other URL's reservation is named")
				assert.NotContains(t, record.Error, "conflict")
				assert.NoFileExists(t, wantResult)
				assert.NoFileExists(t, wantOutput)
			})
		}
	}
}

// R1-02: pairwise validation stages an inspection failure only for the side
// that failed; a confirmed overlap still fails both owners.
func TestValidateResultPathsAttributesInspectionFailures(t *testing.T) {
	dir := testutil.TempDir(t)
	t.Chdir(dir)
	inputs := discoverFiles(t, "a.pdf", "b.pdf")
	plan, err := PlanResults(t.Context(), inputs, ResultOptions{
		OutputOptions:   OutputOptions{Existing: "error", Report: "report.json"},
		ResultDirectory: "results",
	})
	require.NoError(t, err)
	failing := func(match string, side int) pathComparer {
		return func(a string, ar bool, b string, br bool) (bool, error) {
			path := [2]string{a, b}[side]
			if strings.Contains(path, match) {
				return false, inspectionError(side, path, fs.ErrPermission)
			}
			return pathsConflict(a, ar, b, br)
		}
	}
	for _, tc := range []struct {
		name  string
		side  int
		match string
	}{
		{"later input fails", 0, "b.pdf"},
		{"earlier input fails", 1, "a.pdf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := plan
			candidate.targets = make([]resultTarget, len(plan.targets))
			for n := range plan.targets {
				candidate.targets[n] = plan.targets[n]
				candidate.targets[n].err = nil
			}
			candidate.reportErr = nil
			require.NoError(t, validateResultPaths(t.Context(), &candidate, failing(tc.match, tc.side)))
			require.NoError(t, candidate.reportErr, "an input inspection failure is not a report error")
			for n, target := range candidate.targets {
				if strings.Contains(*target.resultPath, tc.match) {
					var check *destinationCheckError
					require.ErrorAs(t, target.err, &check, n)
					assert.Equal(t, "save-result-json", check.stage)
					assert.Contains(t, check.path, tc.match)
					assert.NotContains(t, target.err.Error(), "conflict")
				} else {
					assert.NoError(t, target.err, "an inspectable peer is not implicated")
				}
			}
		})
	}

	t.Run("report-side inspection failure", func(t *testing.T) {
		candidate := plan
		candidate.targets = append([]resultTarget(nil), plan.targets...)
		require.NoError(t, validateResultPaths(t.Context(), &candidate, failing("report.json", 0)))
		require.Error(t, candidate.reportErr)
		assert.Contains(t, candidate.reportErr.Error(), "cannot inspect report destination")
		assert.NotContains(t, candidate.reportErr.Error(), "conflicts with")
		for _, target := range candidate.targets {
			assert.NoError(t, target.err)
		}
	})
	t.Run("confirmed report alias stays fatal", func(t *testing.T) {
		candidate := plan
		candidate.targets = append([]resultTarget(nil), plan.targets...)
		candidate.Report = *plan.targets[0].resultPath
		require.NoError(t, validateResultPaths(t.Context(), &candidate, pathsConflict))
		require.ErrorContains(t, candidate.reportErr, "report path conflicts with")
	})
	// R2-04 wording only: an uninspectable private index state is named as such.
	privateFails := func(a string, ar bool, b string, br bool) (bool, error) {
		if b == filepath.Clean(plan.index.path) || strings.HasPrefix(b, filepath.Dir(plan.index.path)) {
			return false, inspectionError(1, b, fs.ErrPermission)
		}
		return pathsConflict(a, ar, b, br)
	}
	t.Run("uninspectable private index state is named", func(t *testing.T) {
		candidate := plan
		candidate.targets = make([]resultTarget, len(plan.targets))
		for n := range plan.targets {
			candidate.targets[n] = plan.targets[n]
			candidate.targets[n].err = nil
		}
		candidate.reportErr = nil
		require.NoError(t, validateResultPaths(t.Context(), &candidate, privateFails))
		require.ErrorContains(t, candidate.reportErr, "cannot inspect private CLI URL index state")
		for n, target := range candidate.targets {
			var check *destinationCheckError
			require.ErrorAs(t, target.err, &check, n)
			assert.Equal(t, *target.resultPath, check.path)
			assert.Contains(t, target.err.Error(), "the uninspectable path is private CLI URL index state")
		}
	})
}
