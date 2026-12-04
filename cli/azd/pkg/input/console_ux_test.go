// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package input

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	surveyterm "github.com/AlecAivazis/survey/v2/terminal"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	uxlib "github.com/azure/azure-dev/cli/azd/pkg/ux"
	"github.com/azure/azure-dev/cli/azd/test/snapshot"
	"github.com/mattn/go-colorable"
	"github.com/stretchr/testify/require"
)

// newTestAskerConsole builds a non-terminal AskerConsole suitable for exercising
// the ux helper plumbing (spinner pausing, result bookkeeping) without a TTY.
func newTestAskerConsole(t *testing.T) *AskerConsole {
	t.Helper()

	formatter, err := output.NewFormatter(string(output.NoneFormat))
	require.NoError(t, err)

	buf := &bytes.Buffer{}
	c := NewConsole(
		false,
		false,
		Writers{Output: buf},
		ConsoleHandles{Stderr: io.Discard, Stdin: strings.NewReader(""), Stdout: buf},
		formatter,
		nil,
	)

	asker, ok := c.(*AskerConsole)
	require.True(t, ok)
	return asker
}

// fakeUxComponent is a test double for the ux prompt components used by runComponent.
type fakeUxComponent[T any] struct {
	result T
	err    error
}

func (f fakeUxComponent[T]) Ask(ctx context.Context) (T, error) {
	return f.result, f.err
}

func TestMapUxCancel(t *testing.T) {
	t.Run("nil passes through", func(t *testing.T) {
		require.NoError(t, mapUxCancel(nil))
	})

	t.Run("ErrCancelled maps to InterruptErr", func(t *testing.T) {
		require.ErrorIs(t, mapUxCancel(uxlib.ErrCancelled), surveyterm.InterruptErr)
	})

	t.Run("wrapped ErrCancelled maps to InterruptErr", func(t *testing.T) {
		wrapped := fmt.Errorf("reading input: %w", uxlib.ErrCancelled)
		require.ErrorIs(t, mapUxCancel(wrapped), surveyterm.InterruptErr)
	})

	t.Run("other errors pass through unchanged", func(t *testing.T) {
		other := errors.New("boom")
		require.Equal(t, other, mapUxCancel(other))
	})
}

func TestOptionLabel(t *testing.T) {
	t.Run("no details returns plain option", func(t *testing.T) {
		options := ConsoleOptions{Options: []string{"alpha", "beta"}}
		require.Equal(t, "alpha", optionLabel(options, 0))
		require.Equal(t, "beta", optionLabel(options, 1))
	})

	t.Run("detail is appended", func(t *testing.T) {
		options := ConsoleOptions{
			Options:       []string{"alpha"},
			OptionDetails: []string{"the first"},
		}
		require.Contains(t, optionLabel(options, 0), "alpha")
		require.Contains(t, optionLabel(options, 0), "the first")
	})

	t.Run("empty detail is ignored", func(t *testing.T) {
		options := ConsoleOptions{
			Options:       []string{"alpha", "beta"},
			OptionDetails: []string{"", "second"},
		}
		require.Equal(t, "alpha", optionLabel(options, 0))
		require.Contains(t, optionLabel(options, 1), "second")
	})

	t.Run("details shorter than options does not panic", func(t *testing.T) {
		options := ConsoleOptions{
			Options:       []string{"alpha", "beta"},
			OptionDetails: []string{"only first"},
		}
		require.Contains(t, optionLabel(options, 0), "only first")
		require.Equal(t, "beta", optionLabel(options, 1))
	})
}

func TestSelectChoices(t *testing.T) {
	t.Run("maps options to choices with default index 0", func(t *testing.T) {
		options := ConsoleOptions{Options: []string{"alpha", "beta", "gamma"}}
		choices, selectedIndex := selectChoices(options)

		require.Len(t, choices, 3)
		require.Equal(t, "alpha", choices[0].Value)
		require.Equal(t, "alpha", choices[0].Label)
		require.Equal(t, "gamma", choices[2].Value)
		require.Equal(t, 0, selectedIndex)
	})

	t.Run("default value selects matching index", func(t *testing.T) {
		options := ConsoleOptions{
			Options:      []string{"alpha", "beta", "gamma"},
			DefaultValue: "gamma",
		}
		_, selectedIndex := selectChoices(options)
		require.Equal(t, 2, selectedIndex)
	})

	t.Run("default value not in options falls back to 0", func(t *testing.T) {
		options := ConsoleOptions{
			Options:      []string{"alpha", "beta"},
			DefaultValue: "missing",
		}
		_, selectedIndex := selectChoices(options)
		require.Equal(t, 0, selectedIndex)
	})

	t.Run("non-string default falls back to 0", func(t *testing.T) {
		options := ConsoleOptions{
			Options:      []string{"alpha", "beta"},
			DefaultValue: 42,
		}
		_, selectedIndex := selectChoices(options)
		require.Equal(t, 0, selectedIndex)
	})

	t.Run("labels include option details", func(t *testing.T) {
		options := ConsoleOptions{
			Options:       []string{"alpha"},
			OptionDetails: []string{"detail"},
		}
		choices, _ := selectChoices(options)
		require.Equal(t, "alpha", choices[0].Value)
		require.Contains(t, choices[0].Label, "detail")
	})

	t.Run("details below labels stay separate from the label and value", func(t *testing.T) {
		options := ConsoleOptions{
			Options:                []string{"alpha", "beta"},
			OptionDetails:          []string{"First choice"},
			ShowOptionDetailsBelow: true,
			DefaultValue:           "beta",
		}
		choices, selectedIndex := selectChoices(options)
		require.Equal(t, 1, selectedIndex)
		require.Equal(t, []*uxlib.SelectChoice{
			{Value: "alpha", Label: "alpha", Detail: "First choice"},
			{Value: "beta", Label: "beta"},
		}, choices)
	})
}

func TestMultiSelectChoices(t *testing.T) {
	t.Run("maps options with none selected by default", func(t *testing.T) {
		options := ConsoleOptions{Options: []string{"alpha", "beta"}}
		choices := multiSelectChoices(options)

		require.Len(t, choices, 2)
		require.Equal(t, "alpha", choices[0].Value)
		require.False(t, choices[0].Selected)
		require.False(t, choices[1].Selected)
	})

	t.Run("default values mark choices selected", func(t *testing.T) {
		options := ConsoleOptions{
			Options:      []string{"alpha", "beta", "gamma"},
			DefaultValue: []string{"alpha", "gamma"},
		}
		choices := multiSelectChoices(options)

		require.True(t, choices[0].Selected)
		require.False(t, choices[1].Selected)
		require.True(t, choices[2].Selected)
	})

	t.Run("non-slice default selects nothing", func(t *testing.T) {
		options := ConsoleOptions{
			Options:      []string{"alpha", "beta"},
			DefaultValue: "alpha",
		}
		choices := multiSelectChoices(options)
		require.False(t, choices[0].Selected)
		require.False(t, choices[1].Selected)
	})

	t.Run("labels include option details", func(t *testing.T) {
		options := ConsoleOptions{
			Options:       []string{"alpha"},
			OptionDetails: []string{"detail"},
		}
		choices := multiSelectChoices(options)
		require.Contains(t, choices[0].Label, "detail")
	})
}

func TestMultiSelectValues(t *testing.T) {
	t.Run("maps choices back to values", func(t *testing.T) {
		selected := []*uxlib.MultiSelectChoice{
			{Value: "alpha"},
			{Value: "gamma"},
		}
		require.Equal(t, []string{"alpha", "gamma"}, multiSelectValues(selected))
	})

	t.Run("empty selection returns empty slice", func(t *testing.T) {
		require.Empty(t, multiSelectValues(nil))
		require.Empty(t, multiSelectValues([]*uxlib.MultiSelectChoice{}))
	})
}

func TestValidateMultiSelectResponse(t *testing.T) {
	tests := []struct {
		name                string
		response            []string
		allowEmptySelection *bool
		expectError         bool
	}{
		{name: "historical default allows empty"},
		{name: "explicitly allows empty", allowEmptySelection: new(true)},
		{name: "requires selection", allowEmptySelection: new(false), expectError: true},
		{name: "accepts selection", response: []string{"alpha"}, allowEmptySelection: new(false)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateMultiSelectResponse(test.response, test.allowEmptySelection)
			if test.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNewPromptOptions(t *testing.T) {
	buf := &bytes.Buffer{}
	opts := newPromptOptions(buf, ConsoleOptions{
		Message:      "message",
		Help:         "help",
		DefaultValue: "default",
		IsPassword:   true,
	})

	require.Equal(t, buf, opts.Writer)
	require.Equal(t, "message", opts.Message)
	require.Equal(t, "help", opts.HelpMessage)
	require.Equal(t, "default", opts.DefaultValue)
	require.True(t, opts.Secret)

	t.Run("non-string default is ignored", func(t *testing.T) {
		opts := newPromptOptions(buf, ConsoleOptions{DefaultValue: 42})
		require.Empty(t, opts.DefaultValue)
	})
}

func TestNewSelectOptions(t *testing.T) {
	buf := &bytes.Buffer{}
	opts := newSelectOptions(buf, ConsoleOptions{
		Message:         "message",
		Options:         []string{"alpha", "beta", "gamma"},
		DefaultValue:    "gamma",
		EnableFiltering: new(false),
	}, func() (int, int) {
		t.Fatal("terminal size should not be read unless requested")
		return 0, 0
	})

	require.Equal(t, buf, opts.Writer)
	require.Equal(t, "message", opts.Message)
	require.Len(t, opts.Choices, 3)
	require.NotNil(t, opts.SelectedIndex)
	require.Equal(t, 2, *opts.SelectedIndex)
	require.NotNil(t, opts.EnableFiltering)
	require.False(t, *opts.EnableFiltering)
}

func TestNewSelectOptionsFitsTerminal(t *testing.T) {
	tests := []struct {
		name string
		rows int
		want int
	}{
		{name: "all choices fit", rows: 21, want: 13},
		{name: "room for both ellipses", rows: 16, want: 6},
		{name: "shrinks below the default", rows: 12, want: 2},
		{name: "tiny terminal keeps one choice visible", rows: 8, want: 1},
		{name: "unknown height keeps the component default", want: 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := terminalFitSelectOptions(80, tt.rows, 13)
			frame := renderSelectFrame(t, uxlib.NewSelect(opts))
			require.Equal(t, tt.want, strings.Count(frame, "Item ")-1, "exclude the prompt's selected value")
			if tt.rows >= 12 {
				assertSelectFrameFits(t, frame, 80, tt.rows, len(opts.Choices))
			}
		})
	}
}

func TestSelectMenuFitsWithFinalCursorRow(t *testing.T) {
	const columns, rows, choices = 80, 20, 13
	opts := terminalFitSelectOptions(columns, rows, choices)
	frame := renderSelectFrame(t, uxlib.NewSelect(opts))
	header := assertSelectFrameFits(t, frame, columns, rows, choices)

	snapshot.SnapshotT(t, header+"\n\n"+strings.TrimSuffix(frame, "\n"))
}

func TestSelectMenuFitsWrappedChoicesOnRedraw(t *testing.T) {
	const rows, choices = 20, 13
	columns := 120
	opts := terminalFitSelectOptions(columns, rows, choices)
	opts.FitToTerminal = func() (int, int) { return columns, rows }
	opts.Choices[choices/2].DisabledReason = strings.Repeat("not available in this project ", 3)
	picker := uxlib.NewSelect(opts)

	wide := renderSelectFrame(t, picker)
	assertSelectFrameFits(t, wide, columns, rows, choices)
	columns = 40
	require.Greater(t, uxlib.CountLineBreaks(wide, columns)+1, rows, "the original frame must wrap")

	narrow := renderSelectFrame(t, picker)
	assertSelectFrameFits(t, narrow, columns, rows, choices)
	require.Less(t, strings.Count(narrow, "Item "), strings.Count(wide, "Item "))
	require.Contains(t, narrow, "> Item 7 (Unavailable:")
	require.Equal(t, 1, strings.Count(narrow, "Choose an item"))
}

func terminalFitSelectOptions(columns, rows, choices int) *uxlib.SelectOptions {
	options := ConsoleOptions{Message: "Choose an item", Options: make([]string, choices), FitToTerminal: true}
	for i := range options.Options {
		options.Options[i] = fmt.Sprintf("Item %d", i+1)
	}
	// Select the middle item so a scrolled menu can show ellipses at both ends.
	options.DefaultValue = options.Options[choices/2]
	return newSelectOptions(io.Discard, options, func() (int, int) { return columns, rows })
}

func renderSelectFrame(t *testing.T, picker *uxlib.Select) string {
	t.Helper()
	var rendered bytes.Buffer
	writer := colorable.NewNonColorable(&rendered)
	require.NoError(t, picker.Render(uxlib.NewPrinter(writer)))
	return strings.ReplaceAll(rendered.String(), "\r", "")
}

func assertSelectFrameFits(t *testing.T, frame string, columns, height, choices int) string {
	t.Helper()
	// Keep the empty segment after the final newline: the cursor needs that row,
	// even if the renderer then moves it back up to the filter field.
	rows := uxlib.CountLineBreaks(frame, columns) + 1
	header := fmt.Sprintf("%d columns x %d rows; %d choices; %d rows used (including cursor)",
		columns, height, choices, rows)
	if rows > height {
		var numbered strings.Builder
		for i, row := range strings.Split(frame, "\n") {
			fmt.Fprintf(&numbered, "%2d | %s\n", i+1, row)
		}
		t.Fatalf("menu exceeds terminal height: %s\n%s", header, numbered.String())
	}
	return header
}

func TestNewConfirmOptions(t *testing.T) {
	buf := &bytes.Buffer{}

	t.Run("uses bool default", func(t *testing.T) {
		opts := newConfirmOptions(buf, ConsoleOptions{Message: "message", DefaultValue: true})
		require.Equal(t, buf, opts.Writer)
		require.Equal(t, "message", opts.Message)
		require.NotNil(t, opts.DefaultValue)
		require.True(t, *opts.DefaultValue)
	})

	t.Run("defaults to false", func(t *testing.T) {
		opts := newConfirmOptions(buf, ConsoleOptions{})
		require.NotNil(t, opts.DefaultValue)
		require.False(t, *opts.DefaultValue)
	})
}

func TestNewMultiSelectOptions(t *testing.T) {
	buf := &bytes.Buffer{}
	tests := []struct {
		name                string
		allowEmptySelection *bool
		expected            bool
	}{
		{name: "preserves historical default", expected: true},
		{name: "allows empty selection", allowEmptySelection: new(true), expected: true},
		{name: "requires selection", allowEmptySelection: new(false), expected: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opts := newMultiSelectOptions(buf, ConsoleOptions{
				Message:             "message",
				Options:             []string{"alpha", "beta"},
				DefaultValue:        []string{"beta"},
				AllowEmptySelection: test.allowEmptySelection,
			})

			require.Equal(t, buf, opts.Writer)
			require.Equal(t, "message", opts.Message)
			require.Len(t, opts.Choices, 2)
			require.False(t, opts.Choices[0].Selected)
			require.True(t, opts.Choices[1].Selected)
			require.NotNil(t, opts.AllowEmptySelection)
			require.Equal(t, test.expected, *opts.AllowEmptySelection)
		})
	}
}

func TestSelectResult(t *testing.T) {
	t.Run("error passes through", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := selectResult(nil, boom)
		require.ErrorIs(t, err, boom)
	})

	t.Run("nil result is an interrupt", func(t *testing.T) {
		got, err := selectResult(nil, nil)
		require.ErrorIs(t, err, surveyterm.InterruptErr)
		require.Equal(t, -1, got)
	})

	t.Run("returns dereferenced index", func(t *testing.T) {
		got, err := selectResult(new(2), nil)
		require.NoError(t, err)
		require.Equal(t, 2, got)
	})
}

func TestConfirmResult(t *testing.T) {
	t.Run("error passes through", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := confirmResult(nil, boom)
		require.ErrorIs(t, err, boom)
	})

	t.Run("nil result is an interrupt", func(t *testing.T) {
		got, err := confirmResult(nil, nil)
		require.ErrorIs(t, err, surveyterm.InterruptErr)
		require.False(t, got)
	})

	t.Run("returns dereferenced value", func(t *testing.T) {
		got, err := confirmResult(new(true), nil)
		require.NoError(t, err)
		require.True(t, got)
	})
}

func TestMultiSelectResult(t *testing.T) {
	t.Run("error passes through", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := multiSelectResult(nil, boom)
		require.ErrorIs(t, err, boom)
	})

	t.Run("maps selected values", func(t *testing.T) {
		got, err := multiSelectResult([]*uxlib.MultiSelectChoice{{Value: "alpha"}, {Value: "beta"}}, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"alpha", "beta"}, got)
	})
}

func TestRunComponent(t *testing.T) {
	c := newTestAskerConsole(t)

	t.Run("returns result on success", func(t *testing.T) {
		got, err := runComponent[string](t.Context(), c, fakeUxComponent[string]{result: "hello"})
		require.NoError(t, err)
		require.Equal(t, "hello", got)
	})

	t.Run("maps cancellation to interrupt", func(t *testing.T) {
		_, err := runComponent[string](t.Context(), c, fakeUxComponent[string]{err: uxlib.ErrCancelled})
		require.ErrorIs(t, err, surveyterm.InterruptErr)
	})

	t.Run("passes through other errors", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := runComponent[string](t.Context(), c, fakeUxComponent[string]{err: boom})
		require.ErrorIs(t, err, boom)
	})

	t.Run("supports pointer result types", func(t *testing.T) {
		got, err := runComponent[*int](t.Context(), c, fakeUxComponent[*int]{result: new(7)})
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, 7, *got)
	})
}
