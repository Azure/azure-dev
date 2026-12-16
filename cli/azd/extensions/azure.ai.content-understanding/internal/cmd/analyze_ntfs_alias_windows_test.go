// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var getShortPathNameW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW")

func TestAnalyzeRejectsNTFSParentAliases(t *testing.T) {
	for _, kind := range []string{"result-output", "report-result", "report-output"} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dry-run=%t", kind, dryRun), func(t *testing.T) {
				f := savedResultFixture(t)
				require.NoError(t, os.WriteFile("invoice.pdf", []byte("%PDF-1.7\n"), 0o600))
				longParent := filepath.Join(".", "LongDirectory")
				require.NoError(t, os.Mkdir(longParent, 0o700))
				longParent, err := filepath.Abs(longParent)
				require.NoError(t, err)

				shortParent, err := getWindowsShortPath(longParent)
				require.NoError(t, err, "query the directory alias using GetShortPathNameW")
				if filepath.Clean(shortParent) == filepath.Clean(longParent) ||
					filepath.Base(shortParent) == filepath.Base(longParent) {
					t.Skip("the test volume does not provide an 8.3 alias for the test directory")
				}
				longInfo, err := os.Stat(longParent)
				require.NoError(t, err)
				shortInfo, err := os.Stat(shortParent)
				require.NoError(t, err)
				require.True(t, os.SameFile(longInfo, shortInfo),
					"the Windows API alias must identify the directory created by this test")

				result, output, report := filepath.Join(longParent, "saved.json"),
					filepath.Join(t.TempDir(), "presentation.md"), ""
				switch kind {
				case "result-output":
					output = filepath.Join(shortParent, filepath.Base(result))
				case "report-result":
					report = filepath.Join(shortParent, filepath.Base(result))
				case "report-output":
					result = filepath.Join(t.TempDir(), "result.json")
					output = filepath.Join(longParent, "presentation.md")
					report = filepath.Join(shortParent, filepath.Base(output))
				}
				require.NoFileExists(t, result)
				require.NoFileExists(t, output)
				if report != "" {
					require.NoFileExists(t, report)
				}

				args := []string{
					"invoice.pdf", "--force", "--result-json-file", result, "--output-file", output,
				}
				if report != "" {
					args = append(args, "--report-file", report)
				}
				if dryRun {
					args = append(args, "--dry-run")
				}
				stdout, stderr, err := f.execute(t.Context(), args...)
				if report != "" {
					require.ErrorContains(t, err, "report path conflicts")
					assert.Contains(t, stderr, "Report destination: "+strconv.Quote(report))
				} else if !dryRun {
					require.ErrorContains(t, err, "conflict")
				} else {
					require.NoError(t, err)
				}
				assert.Zero(t, f.client.calls.Load())
				assert.Empty(t, f.prompts)
				wantOpens := 0
				if dryRun {
					wantOpens = 1 // The preview needs the resolved analyzer name.
				}
				assert.Equal(t, wantOpens, f.opens, "normal execution rejects conflicts before opening a session")
				assert.Equal(t, []string{"invoice.pdf"}, analyzeArtifactPaths(t))
				directory, err := os.Open(longParent) // #nosec G304 -- Opens only the test-created directory.
				require.NoError(t, err)
				entries, err := directory.Readdirnames(1)
				assert.Empty(t, entries, "no result, output, or staging artifact was created")
				assert.ErrorIs(t, err, io.EOF)
				assert.NoError(t, directory.Close())
				assert.NoDirExists(t, "cu-results")

				if !dryRun {
					assert.Empty(t, stdout)
					return
				}
				var preview struct {
					Outputs []struct {
						Status         string  `json:"status"`
						ResultJSONPath *string `json:"result_json_path"`
						Output         *string `json:"output"`
					} `json:"outputs"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
				require.Len(t, preview.Outputs, 1)
				assert.Equal(t, new(result), preview.Outputs[0].ResultJSONPath)
				assert.Equal(t, new(output), preview.Outputs[0].Output)
				if report == "" {
					assert.Equal(t, "failed", preview.Outputs[0].Status)
				} else {
					assert.Equal(t, "analyzed", preview.Outputs[0].Status,
						"report alias blocks execution without changing the per-input plan")
				}
			})
		}
	}
}

func getWindowsShortPath(path string) (string, error) {
	input, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	buffer := make([]uint16, 32768)
	length, _, callErr := getShortPathNameW.Call(
		uintptr(unsafe.Pointer(input)),      // #nosec G103 -- Required by GetShortPathNameW.
		uintptr(unsafe.Pointer(&buffer[0])), // #nosec G103 -- Required by GetShortPathNameW.
		uintptr(len(buffer)),
	)
	if length == 0 {
		return "", callErr
	}
	if length >= uintptr(len(buffer)) {
		return "", fmt.Errorf("GetShortPathNameW returned a path exceeding the buffer")
	}
	return syscall.UTF16ToString(buffer[:length]), nil
}
