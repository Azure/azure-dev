// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package ux

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/ux/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Select tests ---

func TestNewSelect_with_choices(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Pick one",
		Choices: []*SelectChoice{
			{Value: "a", Label: "Option A"},
			{Value: "b", Label: "Option B"},
		},
	})
	require.NotNil(t, s)
	assert.Len(t, s.choices, 2)
	assert.Len(t, s.filteredChoices, 2)
	assert.Equal(t, "Pick one", s.options.Message)
}

func TestNewSelect_default_hint(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Pick one",
		Choices: []*SelectChoice{
			{Value: "a", Label: "A"},
		},
	})
	assert.Contains(t, s.options.Hint, "Use arrows to move")
	assert.Contains(t, s.options.Hint, "type to filter")
}

func TestNewSelect_hint_no_filter(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:          io.Discard,
		Message:         "Pick one",
		Choices:         []*SelectChoice{{Value: "a", Label: "A"}},
		EnableFiltering: new(false),
	})
	assert.Contains(t, s.options.Hint, "Use arrows to move")
	assert.NotContains(t, s.options.Hint, "type to filter")
}

func TestNewSelect_custom_hint(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Pick one",
		Choices: []*SelectChoice{{Value: "a", Label: "A"}},
		Hint:    "[my hint]",
	})
	assert.Equal(t, "[my hint]", s.options.Hint)
}

func TestSelectRestoresCursorAfterWrappedFilter(t *testing.T) {
	const columns = 40
	filter := strings.Repeat("x", 35)
	s := NewSelect(&SelectOptions{
		Writer:        io.Discard,
		Choices:       []*SelectChoice{{Value: filter, Label: filter}},
		FitToTerminal: func() (int, int) { return columns, 20 },
	})
	s.filter = filter
	printer := newPrinterAtWidth(io.Discard, columns)

	require.NoError(t, s.Render(printer))
	require.NotNil(t, printer.cursorPosition)
	assert.Equal(t, CursorPosition{Row: 4, Col: 5}, *printer.cursorPosition)
}

func TestSelect_Render_initial(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "a", Label: "Alpha"},
			{Value: "b", Label: "Bravo"},
			{Value: "c", Label: "Charlie"},
		},
	})

	err := s.Render(printer)
	require.NoError(t, err)

	output := specialTextRegex.ReplaceAllString(buf.String(), "")
	assert.Contains(t, output, "Choose")
	assert.Contains(t, output, "  > Alpha\n    Bravo\n    Charlie\n")
}

type fixedSizeSelectPrinter struct {
	Printer
	height int
}

func (p fixedSizeSelectPrinter) refreshTerminalSize() int {
	return p.height
}

func newFixedSizeSelectPrinter(w io.Writer, width, height int) fixedSizeSelectPrinter {
	p := &printer{Cursor: internal.NewCursor(w), writer: w, size: newCanvasSize()}
	p.consoleWidth.Store(int64(width))
	return fixedSizeSelectPrinter{Printer: p, height: height}
}

func TestSelect_Render_choiceDetails(t *testing.T) {
	t.Run("unnumbered", func(t *testing.T) {
		var buf bytes.Buffer
		s := NewSelect(&SelectOptions{
			Writer:  &buf,
			Message: "Choose",
			Choices: []*SelectChoice{
				{Value: "a", Label: "Alpha", Detail: "First choice"},
				{Value: "b", Label: "Bravo", Detail: "Second choice"},
				{Value: "c", Label: "Charlie"},
			},
		})

		require.NoError(t, s.Render(newFixedSizeSelectPrinter(&buf, 80, 24)))
		rendered := specialTextRegex.ReplaceAllString(buf.String(), "")
		assert.Contains(
			t,
			rendered,
			"  > Alpha\n      First choice\n\n    Bravo\n      Second choice\n\n    Charlie\n",
		)

		s.complete = true
		buf.Reset()
		require.NoError(t, s.Render(newFixedSizeSelectPrinter(&buf, 80, 24)))
		assert.NotContains(t, buf.String(), "First choice")
		assert.NotContains(t, buf.String(), "Second choice")
	})

	t.Run("numbered", func(t *testing.T) {
		var buf bytes.Buffer
		s := NewSelect(&SelectOptions{
			Writer:         &buf,
			Message:        "Choose",
			DisplayNumbers: new(true),
			Choices: []*SelectChoice{
				{Value: "a", Label: "Alpha", Detail: "First choice"},
				{Value: "b", Label: "Bravo", Detail: "Second choice"},
				{Value: "c", Label: "Charlie"},
			},
		})

		require.NoError(t, s.Render(newFixedSizeSelectPrinter(&buf, 80, 24)))
		rendered := specialTextRegex.ReplaceAllString(buf.String(), "")
		assert.Contains(
			t,
			rendered,
			"  > 1. Alpha\n         First choice\n\n    2. Bravo\n         Second choice\n\n    3. Charlie\n",
		)
	})

	t.Run("last visible hint before ellipsis", func(t *testing.T) {
		var buf bytes.Buffer
		s := NewSelect(&SelectOptions{
			Writer:       &buf,
			Message:      "Choose",
			DisplayCount: 2,
			Choices: []*SelectChoice{
				{Value: "a", Label: "Alpha", Detail: "First choice"},
				{Value: "b", Label: "Bravo", Detail: "Second choice"},
				{Value: "c", Label: "Charlie", Detail: "Third choice"},
			},
		})
		require.NoError(t, s.Render(newFixedSizeSelectPrinter(&buf, 80, 24)))
		rendered := specialTextRegex.ReplaceAllString(buf.String(), "")
		assert.Contains(t, rendered, "First choice\n\n    Bravo\n      Second choice\n    ...\n")
		assert.NotContains(t, rendered, "Third choice")
	})
}

func TestSelect_Render_hintedChoicesFitTerminal(t *testing.T) {
	for _, tt := range []struct {
		name      string
		height    int
		selected  int
		active    string
		hidden    string
		ellipses  bool
		separated bool
	}{
		{name: "RoomForSeparators", height: 24, active: "Alpha", separated: true},
		{name: "CompactAllChoices", height: 20, active: "Alpha"},
		{name: "FirstPage", height: 16, active: "Alpha", hidden: "Charlie", ellipses: true},
		{name: "LastPage", height: 16, selected: 3, active: "Delta", hidden: "Bravo", ellipses: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const width = 80
			var buf bytes.Buffer
			hint := strings.Repeat("Long hint ", 9) + "end."
			s := NewSelect(&SelectOptions{
				Writer:        &buf,
				Message:       strings.Repeat("Choose ", 12) + "a method",
				SelectedIndex: new(tt.selected),
				Choices: []*SelectChoice{
					{Value: "a", Label: "Alpha", Detail: hint},
					{Value: "b", Label: "Bravo", Detail: hint},
					{Value: "c", Label: "Charlie", Detail: hint},
					{Value: "d", Label: "Delta", Detail: "Short hint"},
				},
			})
			printer := newFixedSizeSelectPrinter(&buf, width, tt.height)
			require.NoError(t, s.Render(printer))
			rendered := specialTextRegex.ReplaceAllString(buf.String(), "")
			assert.Contains(t, rendered, "  > "+tt.active+"\n")
			assert.Equal(t, tt.separated, strings.Contains(rendered, hint+"\n\n    "))
			assert.Equal(t, tt.ellipses, strings.Contains(rendered, "    ...\n"))
			if tt.hidden != "" {
				assert.NotContains(t, rendered, tt.hidden)
			} else {
				assert.Contains(t, rendered, "    Delta\n")
			}
			assert.LessOrEqual(t, printer.Size().Rows, tt.height)
		})
	}
}

func TestSelect_Render_hintedLayoutStaysStableAcrossSelections(t *testing.T) {
	const width = 80
	longDetail := "Detail: " + strings.Repeat("text ", 16) + "end."
	for _, tt := range []struct {
		name        string
		message     string
		height      int
		choices     []*SelectChoice
		count       int
		wantVisible int
	}{
		{
			name:    "WrappedQuestion",
			message: strings.Repeat("Choose ", 9) + "a method",
			height:  21,
			choices: []*SelectChoice{
				{Label: "Managed identity", Detail: longDetail},
				{Label: "Service principal", Detail: longDetail},
				{Label: "Client credentials", Detail: "Detail: Uses a secret."},
				{Label: "Skip", Detail: "Detail: Skip setup."},
			},
			count:       4,
			wantVisible: 4,
		},
		{
			name:    "ScrollMarkers",
			message: "Choose",
			height:  15,
			choices: []*SelectChoice{
				{Label: "Alpha", Detail: "Detail: A"},
				{Label: "Bravo", Detail: "Detail: B"},
				{Label: "Charlie", Detail: "Detail: C"},
				{Label: "Delta", Detail: "Detail: D"},
				{Label: "Echo", Detail: "Detail: E"},
			},
			count:       3,
			wantVisible: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := NewSelect(&SelectOptions{Message: tt.message, Choices: tt.choices, DisplayCount: tt.count})
			for i, choice := range s.choices {
				s.currentIndex = new(i)
				s.selectedChoice = choice
				var buf bytes.Buffer
				printer := newFixedSizeSelectPrinter(&buf, width, tt.height)
				require.NoError(t, s.Render(printer))
				rendered := specialTextRegex.ReplaceAllString(buf.String(), "")
				_, list, found := strings.Cut(rendered, "  Filter: Type to filter list\n\n")
				require.True(t, found, rendered)
				assert.Contains(t, list, "  > "+choice.Label+"\n")
				assert.Equal(t, tt.wantVisible, strings.Count(list, "\n      Detail:"), list)
				assert.NotContains(t, list, "\n\n    ", "should not add gaps to the compact choice window")
				assert.LessOrEqual(t, printer.Size().Rows, tt.height)
			}
		})
	}
}

func TestSelectShowsDisabledReasonWhenFiltered(t *testing.T) {
	var buf bytes.Buffer
	s := NewSelect(&SelectOptions{
		Writer: io.Discard,
		Choices: []*SelectChoice{
			{Value: "a", Label: "Event Hubs", DisabledReason: "HOW COOL ARE PLATYPII!?"},
			{Value: "b", Label: "Service Bus"},
		},
	})
	s.filter = "hubs"
	require.NoError(t, s.Render(NewPrinter(&buf)))
	require.Contains(t, buf.String(), "Unavailable: HOW COOL ARE PLATYPII!?")
	require.NotContains(t, buf.String(), "Service Bus")
}

func TestSelect_Render_initial_withoutFilteringSeparatesPromptAndChoices(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	s := NewSelect(&SelectOptions{
		Writer:          io.Discard,
		Message:         "Choose",
		Choices:         []*SelectChoice{{Value: "a", Label: "Alpha"}},
		EnableFiltering: new(false),
	})

	require.NoError(t, s.Render(printer))

	output := buf.String()
	promptEnd := strings.Index(output, "\n")
	require.GreaterOrEqual(t, promptEnd, 0)
	assert.True(t, strings.HasPrefix(output[promptEnd:], "\n\n"), output)
	assert.Contains(t, output, "Alpha")
	assert.NotContains(t, output, "Filter:")
}

func TestSelect_Render_complete(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "a", Label: "Alpha"},
		},
	})
	s.complete = true
	s.selectedChoice = s.choices[0]

	err := s.Render(printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Choose")
	assert.Contains(t, output, "Alpha")
	// Options list should NOT appear when complete
	assert.NotContains(t, output, "Use arrows")
}

func TestSelect_Render_cancelled(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "a", Label: "Alpha"},
		},
	})
	s.cancelled = true

	err := s.Render(printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Cancelled")
}

func TestSelect_applyFilter_matches(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "apple", Label: "Apple"},
			{Value: "banana", Label: "Banana"},
			{Value: "apricot", Label: "Apricot"},
		},
	})
	// Initialize currentIndex (Render normally does this)
	s.currentIndex = new(0)
	s.filter = "ap"

	s.applyFilter()
	assert.Len(t, s.filteredChoices, 2)
}

func TestSelect_applyFilter_matchesDetail(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "msi", Label: "Federated Managed Identity", Detail: "Use a user-assigned managed identity."},
			{Value: "sp", Label: "Federated Service Principal", Detail: "Use a Microsoft Entra app registration."},
		},
	})
	s.currentIndex = new(0)
	s.filter = "entra"

	s.applyFilter()
	require.Len(t, s.filteredChoices, 1)
	assert.Equal(t, "sp", s.filteredChoices[0].Value)
}

func TestSelect_applyFilter_no_match(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "apple", Label: "Apple"},
			{Value: "banana", Label: "Banana"},
		},
	})
	s.currentIndex = new(0)
	s.filter = "xyz"

	s.applyFilter()
	assert.Empty(t, s.filteredChoices)
}

func TestSelect_applyFilter_empty_resets(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "a", Label: "A"},
			{Value: "b", Label: "B"},
		},
	})
	s.currentIndex = new(0)
	s.filter = ""

	s.applyFilter()
	assert.Len(t, s.filteredChoices, 2)
}

func TestSelect_applyFilter_by_number(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:         io.Discard,
		Message:        "Choose",
		DisplayNumbers: new(true),
		Choices: []*SelectChoice{
			{Value: "a", Label: "Alpha"},
			{Value: "b", Label: "Bravo"},
			{Value: "c", Label: "Charlie"},
		},
	})
	s.currentIndex = new(0)
	s.filter = "2"

	s.applyFilter()
	assert.Len(t, s.filteredChoices, 1)
	assert.Equal(t, "Bravo", s.filteredChoices[0].Label)
}

func TestSelect_WithCanvas(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{{Value: "a", Label: "A"}},
	})
	var buf bytes.Buffer
	c := NewCanvas().WithWriter(&buf)
	defer c.Close()

	result := s.WithCanvas(c)
	assert.Equal(t, s, result)
}

func TestSelect_validationText_no_matches(t *testing.T) {
	s := NewSelect(&SelectOptions{
		Writer:  io.Discard,
		Message: "Choose",
		Choices: []*SelectChoice{
			{Value: "a", Label: "A"},
		},
	})
	s.filteredChoices = []*indexedSelectChoice{}

	assert.Contains(t, s.validationText(), "No options found")
	assert.True(t, s.hasValidationError)
}

// --- MultiSelect tests ---

func TestNewMultiSelect_with_choices(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
			{Value: "b", Label: "Bravo"},
		},
	})
	require.NotNil(t, ms)
	assert.Len(t, ms.choices, 2)
	assert.Empty(t, ms.selectedChoices)
}

func TestNewMultiSelect_preselected(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha", Selected: true},
			{Value: "b", Label: "Bravo"},
			{Value: "c", Label: "Charlie", Selected: true},
		},
	})
	assert.Len(t, ms.selectedChoices, 2)
	assert.Contains(t, ms.selectedChoices, "a")
	assert.Contains(t, ms.selectedChoices, "c")
}

func TestMultiSelect_Render_initial(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
			{Value: "b", Label: "Bravo"},
		},
	})

	err := ms.Render(printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Pick many")
	assert.Contains(t, output, "Alpha")
	assert.Contains(t, output, "Bravo")
}

func TestMultiSelect_Render_complete(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha", Selected: true},
			{Value: "b", Label: "Bravo"},
		},
	})
	ms.complete = true

	err := ms.Render(printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Alpha")
	// Footer should NOT appear when complete
	assert.NotContains(t, output, "Use arrows")
}

func TestMultiSelect_Render_cancelled(t *testing.T) {
	var buf bytes.Buffer
	printer := NewPrinter(&buf)

	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
		},
	})
	ms.cancelled = true

	err := ms.Render(printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Cancelled")
}

func TestMultiSelect_validate_no_selection(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
		},
	})
	ms.submitted = true
	ms.validate()

	assert.True(t, ms.hasValidationError)
	assert.Contains(t,
		ms.validationMessage, "At least one option",
	)
}

func TestMultiSelect_validate_no_selection_allowed(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
		},
		AllowEmptySelection: new(true),
	})
	ms.submitted = true
	ms.validate()

	assert.False(t, ms.hasValidationError)
	assert.Empty(t, ms.validationMessage)
}

func TestMultiSelect_validate_with_selection(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha", Selected: true},
		},
	})
	ms.submitted = true
	ms.validate()

	assert.False(t, ms.hasValidationError)
}

func TestMultiSelect_validate_empty_filter(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
		},
	})
	ms.filteredChoices = []*indexedMultiSelectChoice{}
	ms.validate()

	assert.True(t, ms.hasValidationError)
	assert.Contains(t,
		ms.validationMessage, "No options found",
	)
}

func TestMultiSelect_sortSelectedChoices(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick many",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "Alpha"},
			{Value: "b", Label: "Bravo"},
			{Value: "c", Label: "Charlie"},
		},
	})
	// Select in reverse order
	ms.selectedChoices["c"] = ms.choices[2]
	ms.selectedChoices["a"] = ms.choices[0]

	sorted := ms.sortSelectedChoices()
	require.Len(t, sorted, 2)
	assert.Equal(t, "Alpha", sorted[0].Label)
	assert.Equal(t, "Charlie", sorted[1].Label)
}

func TestMultiSelect_applyFilter(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick",
		Choices: []*MultiSelectChoice{
			{Value: "apple", Label: "Apple"},
			{Value: "banana", Label: "Banana"},
			{Value: "apricot", Label: "Apricot"},
		},
	})
	ms.currentIndex = new(0)
	ms.filter = "ap"

	ms.applyFilter()
	assert.Len(t, ms.filteredChoices, 2)
}

func TestMultiSelect_WithCanvas(t *testing.T) {
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick",
		Choices: []*MultiSelectChoice{
			{Value: "a", Label: "A"},
		},
	})
	var buf bytes.Buffer
	c := NewCanvas().WithWriter(&buf)
	defer c.Close()

	result := ms.WithCanvas(c)
	assert.Equal(t, ms, result)
}

// buildMultiSelectChoices returns n placeholder choices for exercising the
// length-based behavior of MultiSelect (the filter/footer thresholds).
func buildMultiSelectChoices(n int) []*MultiSelectChoice {
	choices := make([]*MultiSelectChoice, n)
	for i := range choices {
		choices[i] = &MultiSelectChoice{
			Value: fmt.Sprintf("v%d", i),
			Label: fmt.Sprintf("Option %d", i),
		}
	}
	return choices
}

func TestMultiSelect_filteringEnabled(t *testing.T) {
	// Requested by the caller but the list is shorter than the threshold.
	short := NewMultiSelect(&MultiSelectOptions{
		Writer:          io.Discard,
		Choices:         buildMultiSelectChoices(multiSelectFilterThreshold - 1),
		EnableFiltering: new(true),
	})
	assert.False(t, short.filteringEnabled(),
		"filtering should be off below the threshold")

	// Requested and the list is long enough.
	long := NewMultiSelect(&MultiSelectOptions{
		Writer:          io.Discard,
		Choices:         buildMultiSelectChoices(multiSelectFilterThreshold),
		EnableFiltering: new(true),
	})
	assert.True(t, long.filteringEnabled(),
		"filtering should be on at or above the threshold")

	// Explicitly disabled: off regardless of length.
	disabled := NewMultiSelect(&MultiSelectOptions{
		Writer:          io.Discard,
		Choices:         buildMultiSelectChoices(multiSelectFilterThreshold + 2),
		EnableFiltering: new(false),
	})
	assert.False(t, disabled.filteringEnabled(),
		"filtering should be off when the caller disables it")
}

func TestMultiSelect_renderFooter_shortList_hidesNoneAll(t *testing.T) {
	var buf bytes.Buffer
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick",
		Choices: buildMultiSelectChoices(multiSelectFilterThreshold - 1),
	})

	ms.renderFooter(NewPrinter(&buf))

	out := buf.String()
	assert.Contains(t, out, "Move")
	assert.Contains(t, out, "Select")
	assert.Contains(t, out, "Confirm")
	// The None/All shortcut is hidden for short, easy-to-scan lists.
	assert.NotContains(t, out, "None/All")
}

func TestMultiSelect_renderFooter_longList_showsNoneAll(t *testing.T) {
	var buf bytes.Buffer
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick",
		Choices: buildMultiSelectChoices(multiSelectFilterThreshold),
	})

	ms.renderFooter(NewPrinter(&buf))

	out := buf.String()
	assert.Contains(t, out, "None/All")
	assert.Contains(t, out, "Move")
}

func TestMultiSelect_renderFooter_help(t *testing.T) {
	// A help message adds a "? Help" shortcut to the footer.
	var withHelp bytes.Buffer
	NewMultiSelect(&MultiSelectOptions{
		Writer:      io.Discard,
		Message:     "Pick",
		Choices:     buildMultiSelectChoices(2),
		HelpMessage: "some help",
	}).renderFooter(NewPrinter(&withHelp))
	assert.Contains(t, withHelp.String(), "Help")

	// Without a help message the shortcut is omitted.
	var noHelp bytes.Buffer
	NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick",
		Choices: buildMultiSelectChoices(2),
	}).renderFooter(NewPrinter(&noHelp))
	assert.NotContains(t, noHelp.String(), "Help")
}

func TestMultiSelect_renderFooter_skippedWhenComplete(t *testing.T) {
	var buf bytes.Buffer
	ms := NewMultiSelect(&MultiSelectOptions{
		Writer:  io.Discard,
		Message: "Pick",
		Choices: buildMultiSelectChoices(multiSelectFilterThreshold),
	})
	ms.complete = true

	ms.renderFooter(NewPrinter(&buf))

	assert.Empty(t, buf.String(), "footer must not render once complete")
}

func TestMultiSelect_renderMessage_filter(t *testing.T) {
	// Long list with filtering enabled shows the filter prompt.
	var long bytes.Buffer
	NewMultiSelect(&MultiSelectOptions{
		Writer:          io.Discard,
		Message:         "Pick",
		Choices:         buildMultiSelectChoices(multiSelectFilterThreshold),
		EnableFiltering: new(true),
	}).renderMessage(NewPrinter(&long))
	assert.Contains(t, long.String(), "Filter:")
	assert.Contains(t, long.String(), "Type to filter list")

	// Short list hides the filter prompt even when filtering is requested.
	var short bytes.Buffer
	NewMultiSelect(&MultiSelectOptions{
		Writer:          io.Discard,
		Message:         "Pick",
		Choices:         buildMultiSelectChoices(multiSelectFilterThreshold - 1),
		EnableFiltering: new(true),
	}).renderMessage(NewPrinter(&short))
	assert.NotContains(t, short.String(), "Filter:")
}
