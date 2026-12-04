// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/mattn/go-runewidth"
)

func TestDeployProgressTracker_NonInteractive(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, false, []string{"web", "api", "worker"})

	tracker.Update("web", phasePackaging, "building container")
	tracker.Update("api", phasePackaging, "")
	tracker.Update("web", phaseDone, "")

	output := buf.String()
	assert.Contains(t, output, "web: Packaging (building container)")
	assert.Contains(t, output, "api: Packaging")
	assert.Contains(t, output, "web: Done")
}

func TestDeployProgressTracker_Interactive_Render(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web", "api"})

	tracker.Update("web", phasePackaging, "zip")
	tracker.Render()

	output := buf.String()
	assert.Contains(t, output, "Service")
	assert.Contains(t, output, "Phase")
	assert.Contains(t, output, "web")
	assert.Contains(t, output, "Packaging")
	assert.Contains(t, output, "api")
	assert.Contains(t, output, "Waiting")
}

func TestDeployProgressTracker_Interactive_RenderOverwrite(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"svc1"})

	tracker.Render()
	first := buf.Len()
	require.Greater(t, first, 0)

	// Second render should include cursor-up escape
	tracker.Update("svc1", phaseDeploying, "uploading")
	tracker.Render()
	output := buf.String()[first:]
	assert.Contains(t, output, "\033[") // ANSI escape present
}

func TestDeployProgressTracker_RenderFinal(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web", "api"})

	tracker.Update("web", phaseDone, "")
	tracker.Update("api", phaseFailed, "")
	tracker.RenderFinal()

	output := buf.String()
	assert.Contains(t, output, "Service")
	assert.Contains(t, output, "Status")
	assert.Contains(t, output, "Duration")
	assert.Contains(t, output, "●") // done icon
	assert.Contains(t, output, "✗") // failed icon
}

func TestDeployProgressTracker_FailureSurvivesSkippedSteps(t *testing.T) {
	tests := []struct {
		name         string
		failedPhase  deployPhase
		skippedSteps int
		interactive  bool
	}{
		{"package_noninteractive", phasePackaging, 2, false},
		{"publish_noninteractive", phasePublish, 1, false},
		{"package_interactive", phasePackaging, 2, true},
		{"publish_interactive", phasePublish, 1, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			tracker := newDeployProgressTracker(&buf, tt.interactive, []string{"web", "api"})
			detail := string(tt.failedPhase) + " failed"

			tracker.Update("web", tt.failedPhase, "")
			tracker.Update("web", phaseFailed, detail)
			failedStatus := *tracker.services[0]
			failedOutput := buf.String()

			for range tt.skippedSteps {
				tracker.Update("web", phaseSkipped, "")
				assert.Equal(t, failedStatus, *tracker.services[0],
					"skipped follow-up steps must preserve the failure, detail, and timing")
				assert.Equal(t, failedOutput, buf.String(),
					"skipped follow-up steps must not emit a contradictory status")
			}

			tracker.Update("api", phaseSkipped, "")
			assert.Equal(t, phaseSkipped, tracker.services[1].phase)

			if tt.interactive {
				tracker.Render()
				assert.Contains(t, buf.String(), detail)
				buf.Reset()
				tracker.RenderFinal()
				assert.Regexp(t, `web\s+Failed`, buf.String())
				assert.Regexp(t, `api\s+Skipped`, buf.String())
			} else {
				assert.Contains(t, buf.String(), "web: Failed ("+detail+")")
				assert.NotContains(t, buf.String(), "web: Skipped")
				assert.Contains(t, buf.String(), "api: Skipped")
			}
		})
	}
}

func TestDeployProgressTracker_Elapsed(t *testing.T) {
	svc := &serviceStatus{
		name:      "test",
		phase:     phasePackaging,
		startedAt: time.Now().Add(-5 * time.Second),
	}
	elapsed := svc.elapsed()
	assert.GreaterOrEqual(t, elapsed.Seconds(), 4.0)
	assert.LessOrEqual(t, elapsed.Seconds(), 7.0)
}

func TestDeployProgressTracker_ElapsedCompleted(t *testing.T) {
	start := time.Now().Add(-10 * time.Second)
	end := start.Add(5 * time.Second)
	svc := &serviceStatus{
		name:      "test",
		phase:     phaseDone,
		startedAt: start,
		endedAt:   end,
	}
	assert.Equal(t, 5*time.Second, svc.elapsed())
}

func TestDeployProgressTracker_UnknownService(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, false, []string{"web"})

	// Should not panic
	tracker.Update("nonexistent", phasePackaging, "")
	assert.Empty(t, buf.String())
}

func TestDeployProgressTracker_StartTicker(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})

	cancel := tracker.StartTicker(t.Context())

	// Let the ticker fire at least once
	time.Sleep(1500 * time.Millisecond)
	cancel()

	output := buf.String()
	assert.Contains(t, output, "web")
	assert.Contains(t, output, "Service")
}

func TestDeployProgressTracker_PauseErasesTableAndSuppressesRender(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})
	tracker.termWidth = func() int { return 120 }

	tracker.Render()
	buf.Reset()

	tracker.PauseRendering()
	// Header + divider + one service row.
	assert.Equal(t, "\033[3A\033[J", buf.String(), "pause must erase the rendered table")

	buf.Reset()
	tracker.Update("web", phaseDeploying, "")
	tracker.Render()
	assert.Empty(t, buf.String(), "no output while paused")

	tracker.ResumeRendering()
	output := buf.String()
	// Resume starts on a new row so output that ends mid-line or with "\r" is kept.
	assert.True(t, strings.HasPrefix(output, "\r\n"), "resume must start on a new row")
	assert.Contains(t, output, "Deploying")
	assert.NotContains(t, output, "\033[3A", "resume must draw below the prompt, not over it")
}

func TestDeployProgressTracker_PauseErasesWrappedRows(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})
	// On a 20-column terminal the 41-column header and 55-column divider wrap onto 3 rows
	// each and the 37-column service row onto 2 rows.
	tracker.termWidth = func() int { return 20 }

	tracker.Render()
	buf.Reset()

	tracker.PauseRendering()
	assert.Equal(t, "\033[8A\033[J", buf.String(), "pause must erase every wrapped row")
}

func TestDeployProgressTracker_PadsExactWidthRows(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})
	// The 55-column divider ends exactly at the right edge. It is padded so it wraps onto a
	// second row on every console, whether the console wraps immediately or defers the wrap.
	tracker.termWidth = func() int { return 55 }

	tracker.Render()
	assert.Contains(t, buf.String(), "─ \n", "exact-width rows must be padded")
	buf.Reset()

	tracker.PauseRendering()
	assert.Equal(t, "\033[4A\033[J", buf.String())
}

func TestDeployProgressTracker_RedrawClearsWrappedRows(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})
	tracker.termWidth = func() int { return 20 }

	tracker.Update("web", phaseDeploying, strings.Repeat("x", 30))
	tracker.Render()
	buf.Reset()

	tracker.Update("web", phaseDeploying, "")
	tracker.Render()
	// The previous render took 10 rows (3 + 3 + 4); the whole region is erased before redrawing
	// so characters left on wrapped rows don't linger.
	assert.True(t, strings.HasPrefix(buf.String(), "\033[10A\033[J"), "redraw must erase the previous table")
}

func TestDeployProgressTracker_TabsCountedAsSpaces(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"a\tb"})
	tracker.termWidth = func() int { return 120 }

	tracker.Render()
	assert.NotContains(t, buf.String(), "\t", "tabs must be written as spaces")
}

func TestDeployProgressTracker_RecountsRowsAfterResize(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})
	width := 20
	tracker.termWidth = func() int { return width }

	tracker.Render() // 8 rows at 20 columns
	buf.Reset()

	// After widening, reflowing terminals show the table on 3 rows.
	width = 120
	tracker.PauseRendering()
	assert.Equal(t, "\033[3A\033[J", buf.String(), "pause must erase only the reflowed rows")
}

func TestDeployProgressTracker_MultilineDetail(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})
	tracker.termWidth = func() int { return 120 }

	tracker.Update("web", phaseDeploying, "first\nsecond")
	tracker.Render()
	assert.Contains(t, buf.String(), "first second", "detail must render on one line")
	buf.Reset()

	tracker.PauseRendering()
	assert.Equal(t, "\033[3A\033[J", buf.String())
}

func TestPhysicalRows_EastAsianAmbiguousWidth(t *testing.T) {
	// In CJK locales, ambiguous characters such as the "─" used by the divider are two
	// columns wide.
	original := runewidth.DefaultCondition
	t.Cleanup(func() { runewidth.DefaultCondition = original })
	cond := runewidth.NewCondition()
	cond.EastAsianWidth = true
	runewidth.DefaultCondition = cond

	assert.Equal(t, 2, physicalRows(strings.Repeat("─", 30), 40))
	assert.Equal(t, 1, physicalRows(strings.Repeat("a", 30), 40))
}

func TestPhysicalRows(t *testing.T) {
	tests := []struct {
		name  string
		line  string
		width int
		want  int
	}{
		{"Empty", "", 20, 1},
		{"FitsExactly", strings.Repeat("a", 20), 20, 1},
		{"Wraps", strings.Repeat("a", 21), 20, 2},
		{"IgnoresAnsi", "\033[2K" + strings.Repeat("a", 20), 20, 1},
		// The wide glyph doesn't fit in the last column, so it wraps early: 19 + (2+18) + 1.
		{"WideGlyphWrapsEarly", strings.Repeat("a", 19) + "界" + strings.Repeat("a", 19), 20, 3},
		{"UnknownWidth", strings.Repeat("a", 50), 0, 1},
		{"LineBreaks", "first\nsecond", 20, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, physicalRows(tt.line, tt.width))
		})
	}
}

// Regression test for https://github.com/Azure/azure-dev/issues/10252: an interactive
// prompt displayed while the ticker runs must not be overwritten by periodic redraws.
func TestDeployProgressTracker_StartTicker_PausedDuringInteraction(t *testing.T) {
	w := &lockedBuffer{}
	tracker := newDeployProgressTracker(w, true, []string{"web"})
	stop := tracker.StartTicker(t.Context())
	defer stop()

	endInteraction := input.BeginInteraction()
	_, _ = w.Write([]byte("? Select a deployment target\n"))
	promptEnd := w.Len()

	// Wait for at least one tick while the prompt is active.
	time.Sleep(1500 * time.Millisecond)
	assert.Equal(t, promptEnd, w.Len(), "tracker must not write while a prompt is active")

	endInteraction()
	assert.Contains(t, w.String()[promptEnd:], "web", "tracker must redraw after the prompt completes")
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDeployProgressTracker_StartTicker_NonInteractive(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, false, []string{"web"})

	cancel := tracker.StartTicker(t.Context())
	defer cancel()

	// Non-interactive ticker is a no-op
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, buf.String()) // no automatic rendering
}

func TestPhaseIcons(t *testing.T) {
	tests := []struct {
		phase deployPhase
		icon  string
	}{
		{phaseWaiting, "○"},
		{phasePackaging, "◐"},
		{phasePublish, "◐"},
		{phaseDeploying, "◐"},
		{phaseDone, "●"},
		{phaseFailed, "✗"},
		{phaseSkipped, "⊘"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.icon, phaseIcon(tt.phase), "icon for %s", tt.phase)
	}
}

func TestDeployProgressTracker_DetailTruncation(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web"})

	longDetail := strings.Repeat("x", 50)
	tracker.Update("web", phasePackaging, longDetail)
	tracker.Render()

	output := buf.String()
	assert.Contains(t, output, "...")
	// Should not contain the full 50-char string
	assert.NotContains(t, output, longDetail)
}

func TestDeployProgressTracker_ServiceNameWithANSI(t *testing.T) {
	// Security: service names come from azure.yaml and could contain
	// ANSI escape codes that hijack terminal output. The progress
	// tracker should strip them to prevent terminal manipulation.
	ansiName := "\033[31mevil\033[0m"
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, false, []string{ansiName})

	tracker.Update(ansiName, phasePackaging, "building")
	output := buf.String()
	assert.Contains(t, output, "evil: Packaging")
	assert.NotContains(t, output, "\033[")
}

func TestSanitizeServiceName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "web-api", "web-api"},
		{"ansi_color", "\033[31mred\033[0m", "red"},
		{"ansi_csi_bold", "\033[1mbold\033[22m", "bold"},
		{"csi_tilde_final", "\033[15~keypress", "keypress"},
		{"osc_title", "\033]0;title\x07rest", "rest"},
		{"osc_st_terminator", "\033]0;title\033\\rest", "rest"},
		{"null_bytes", "svc\x00name", "svcname"},
		{"control_chars", "hello\x01\x02world", "helloworld"},
		{"tab_preserved", "svc\tname", "svc\tname"},
		{"unicode_printable", "café-svc", "café-svc"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sanitizeServiceName(tt.in))
		})
	}
}

func TestDeployProgressTracker_EmptyServiceList(t *testing.T) {
	// Edge case: no services should not panic.
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{})

	tracker.Render()
	tracker.RenderFinal()
	// No panic = pass
}

func TestDeployProgressTracker_HasActivity(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{"web", "api"})

	// Initially no activity — all services are in Waiting.
	assert.False(t, tracker.HasActivity())

	// Moving a service to Packaging counts as activity.
	tracker.Update("web", phasePackaging, "")
	assert.True(t, tracker.HasActivity())
}

func TestDeployProgressTracker_HasActivity_NoServices(t *testing.T) {
	var buf bytes.Buffer
	tracker := newDeployProgressTracker(&buf, true, []string{})

	// Empty tracker has no activity.
	assert.False(t, tracker.HasActivity())
}
