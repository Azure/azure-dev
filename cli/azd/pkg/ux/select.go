// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package ux

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"

	"dario.cat/mergo"
	surveyterm "github.com/AlecAivazis/survey/v2/terminal"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/ux/internal"
	"github.com/fatih/color"
)

// SelectOptions represents the options for the Select component.
type SelectOptions struct {
	// The writer to use for output (default: os.Stdout)
	Writer io.Writer
	// The reader to use for input (default: os.Stdin)
	Reader io.Reader
	// The default value to use for the prompt (default: nil)
	SelectedIndex *int
	// The message to display before the prompt
	Message string
	// The available options to display
	Choices []*SelectChoice
	// The optional message to display when the user types ? (default: "")
	HelpMessage string
	// The optional hint text that display after the message (default: "[Type ? for hint]")
	Hint string
	// The maximum number of options to display at one time (default: 6)
	DisplayCount int
	// FitToTerminal optionally supplies terminal dimensions on each redraw to fit the choice window.
	// If nil or either dimension is unknown, the window uses the normal picker layout.
	FitToTerminal func() (columns, rows int)
	// Whether or not to display the number prefix before each option (default: false)
	DisplayNumbers *bool
	// Whether or not to disable filtering (default: true)
	EnableFiltering *bool
}

// SelectChoice is an option in a Select prompt.
type SelectChoice struct {
	Value string
	Label string
	// Detail is optional hint text shown below the label while the list is open.
	Detail         string
	DisabledReason string
}

type indexedSelectChoice struct {
	Index int
	*SelectChoice
}

var DefaultSelectOptions SelectOptions = SelectOptions{
	Writer:          os.Stdout,
	Reader:          os.Stdin,
	SelectedIndex:   new(0),
	DisplayCount:    6,
	EnableFiltering: new(true),
	DisplayNumbers:  new(false),
}

// Select is a component for prompting the user to select an option from a list.
type Select struct {
	input  *internal.Input
	cursor internal.Cursor
	canvas Canvas

	options            *SelectOptions
	currentIndex       *int
	showHelp           bool
	complete           bool
	filter             string
	choices            []*indexedSelectChoice
	filteredChoices    []*indexedSelectChoice
	hasDetails         bool
	selectedChoice     *indexedSelectChoice
	hasValidationError bool
	validationMessage  string
	cancelled          bool
	cursorPosition     *CursorPosition
}

// NewSelect creates a new Select instance.
func NewSelect(options *SelectOptions) *Select {
	mergedOptions := SelectOptions{}
	if err := mergo.Merge(&mergedOptions, options, mergo.WithoutDereference); err != nil {
		panic(err)
	}

	if err := mergo.Merge(&mergedOptions, DefaultSelectOptions, mergo.WithoutDereference); err != nil {
		panic(err)
	}

	selectOptions := make([]*indexedSelectChoice, len(mergedOptions.Choices))
	hasDetails := false
	for index, value := range mergedOptions.Choices {
		selectOptions[index] = &indexedSelectChoice{
			Index:        index,
			SelectChoice: value,
		}
		hasDetails = hasDetails || value.Detail != ""
	}

	// Define default hint message
	if mergedOptions.Hint == "" {
		hintParts := []string{"Use arrows to move"}
		if *mergedOptions.EnableFiltering {
			hintParts = append(hintParts, "type to filter")
		}

		mergedOptions.Hint = fmt.Sprintf("[%s]", strings.Join(hintParts, ", "))
	}

	return &Select{
		input:           internal.NewInput(mergedOptions.Writer),
		cursor:          internal.NewCursor(mergedOptions.Writer),
		options:         &mergedOptions,
		filteredChoices: selectOptions,
		choices:         selectOptions,
		hasDetails:      hasDetails,
	}
}

// WithCanvas sets the canvas for the select component.
func (p *Select) WithCanvas(canvas Canvas) Visual {
	p.canvas = canvas
	return p
}

// Ask prompts the user to select an option from a list.
func (p *Select) Ask(ctx context.Context) (*int, error) {
	if p.canvas == nil {
		p.canvas = NewCanvas(p).WithWriter(p.options.Writer)
	}

	release := cm.Focus(p.canvas)
	defer func() {
		release()
		p.canvas.Close()
	}()

	if !*p.options.EnableFiltering {
		p.cursor.HideCursor()
	}

	defer func() {
		p.cursor.ShowCursor()
	}()

	if err := p.canvas.Run(); err != nil {
		return nil, err
	}

	done := func() {
		if err := p.canvas.Update(); err != nil {
			log.Printf("Error updating canvas: %v\n", err)
		}
	}

	err := p.input.ReadInput(ctx, nil, func(args *internal.KeyPressEventArgs) (bool, error) {
		defer done()

		if args.Cancelled {
			p.cancelled = true
			return false, nil
		}

		p.showHelp = args.Hint

		if *p.options.EnableFiltering {
			p.filter = args.Value
		}

		optionCount := len(p.filteredChoices)
		if optionCount > 0 {
			if args.Key == surveyterm.KeyArrowUp {
				p.currentIndex = new(((*p.currentIndex - 1 + optionCount) % optionCount))
			} else if args.Key == surveyterm.KeyArrowDown {
				p.currentIndex = new(((*p.currentIndex + 1) % optionCount))
			}

			p.selectedChoice = p.filteredChoices[*p.currentIndex]
		}

		if args.Key == surveyterm.KeyEnter && p.currentIndex != nil && p.selectedChoice.DisabledReason == "" {
			p.complete = true
		}

		if p.complete {
			return false, nil
		}

		return true, nil
	})
	if err != nil {
		return nil, err
	}

	return &p.selectedChoice.Index, nil
}

func (p *Select) applyFilter() {
	// Filter options
	if p.filter == "" {
		p.filteredChoices = p.choices
	}

	if p.cancelled || p.complete || p.filter == "" {
		return
	}

	p.filteredChoices = []*indexedSelectChoice{}
	for _, option := range p.choices {
		// Attempt to parse the filter as an index
		if p.options.DisplayNumbers != nil && *p.options.DisplayNumbers {
			index, err := strconv.Atoi(p.filter)
			if err == nil {
				if index == option.Index+1 {
					p.filteredChoices = append(p.filteredChoices, option)
					continue
				}
			}
		}

		filterLower := strings.ToLower(p.filter)
		containsValue := strings.Contains(strings.ToLower(option.Value), filterLower)
		containsLabel := strings.Contains(strings.ToLower(option.Label), filterLower)
		containsDetail := strings.Contains(strings.ToLower(option.Detail), filterLower)

		if containsValue || containsLabel || containsDetail {
			p.filteredChoices = append(p.filteredChoices, option)
		}
	}

	if *p.currentIndex > len(p.filteredChoices)-1 {
		p.currentIndex = new(0)
	}
}

func (p *Select) optionsText(printer Printer, height int, trailer string) string {
	count := min(len(p.filteredChoices), p.options.DisplayCount)
	if count == 0 {
		return ""
	}

	width := printer.Width()
	if height <= 0 || width <= 0 {
		return p.choiceWindowText(count, true)
	}

	rows := height - printer.Size().Rows - CountLineBreaks(trailer, width)
	rows -= p.extraSelectedLabelRows(width)
	count, separated := p.fitChoiceWindow(count, width, rows)
	return p.choiceWindowText(count, separated)
}

func (p *Select) extraSelectedLabelRows(width int) int {
	// Reserve room for the tallest question, regardless of which label is appended to it.
	question := "? " + formatPromptMessage(p.options.Message)
	current := question
	if p.selectedChoice != nil {
		current += p.selectedChoice.Label
	}
	currentRows := CountLineBreaks(current, width)
	mostRows := currentRows
	for _, option := range p.choices {
		mostRows = max(mostRows, CountLineBreaks(question+option.Label, width))
	}
	return mostRows - currentRows
}

func (p *Select) fitChoiceWindow(count, width, rows int) (int, bool) {
	total := len(p.filteredChoices)
	type windowSize struct{ rows, hints int }
	sizes := make([]windowSize, total+1)
	for i, option := range p.filteredChoices {
		sizes[i+1] = sizes[i]
		sizes[i+1].rows += CountLineBreaks(p.choiceText(option, option.Label, false), width)
		if option.Detail != "" {
			sizes[i+1].hints++
		}
	}

	// Every possible scroll position must fit so arrow keys don't change the layout.
	fits := func(count int, separated bool) bool {
		for start := 0; start+count <= total; start++ {
			end := start + count
			before, after := selectWindowEllipses(start, end, total)
			used := sizes[end].rows - sizes[start].rows + CountLineBreaks(before+after, width)
			if separated {
				used += sizes[end-1].hints - sizes[start].hints
			}
			if used > rows {
				return false
			}
		}
		return true
	}
	if fits(count, true) {
		return count, true
	}
	for ; count > 1; count-- {
		if fits(count, false) {
			return count, false
		}
	}
	return 1, false
}

func (p *Select) choiceWindowText(count int, separated bool) string {
	var text strings.Builder
	filteredOptionsCount := len(p.filteredChoices)
	selected := *p.currentIndex
	start := max(0, min(selected-count/2, filteredOptionsCount-count))
	end := start + count
	before, after := selectWindowEllipses(start, end, filteredOptionsCount)
	text.WriteString(before)
	for index, option := range p.filteredChoices[start:end] {
		text.WriteString(p.choiceText(option, p.highlightedChoiceLabel(option.Label), start+index == selected))
		if separated && option.Detail != "" && start+index < end-1 {
			text.WriteByte('\n')
		}
	}
	text.WriteString(after)
	return text.String()
}

func selectWindowEllipses(start, end, total int) (before, after string) {
	if start > 0 {
		before = "    ...\n"
	}
	if end < total {
		after = "    ...\n"
		if end >= 10 {
			after = "   ...\n"
		}
	}
	return before, after
}

func (p *Select) highlightedChoiceLabel(label string) string {
	if p.filter != "" {
		matchIndex := strings.Index(strings.ToLower(label), strings.ToLower(p.filter))
		if matchIndex > -1 {
			matchEnd := matchIndex + len(p.filter)
			return label[:matchIndex] + color.New(color.Underline).Sprint(label[matchIndex:matchEnd]) + label[matchEnd:]
		}
	}
	return label
}

func (p *Select) choiceText(option *indexedSelectChoice, label string, selected bool) string {
	digitPrefix := ""
	if *p.options.DisplayNumbers {
		digitWidth := len(strconv.Itoa(len(p.choices)))
		digitPrefix = fmt.Sprintf("%*d. ", digitWidth, option.Index+1)
	}
	digitPadding := len(digitPrefix)
	marker := " "
	if selected {
		marker = output.WithHighLightFormat(">")
	}
	if option.DisabledReason != "" {
		label = output.WithGrayFormat("%s%s (Unavailable: %s)", digitPrefix, label, option.DisabledReason)
		digitPrefix = ""
	} else if selected {
		digitPrefix = output.WithHighLightFormat(digitPrefix)
		label = output.WithHighLightFormat(label)
	}

	line := fmt.Sprintf("  %s %s%s\n", marker, digitPrefix, label)
	if option.Detail != "" {
		line += fmt.Sprintf("      %*s%s\n", digitPadding, "", output.WithGrayFormat("%s", option.Detail))
	}
	return line
}

func (p *Select) validationText() string {
	p.hasValidationError = false
	p.validationMessage = ""

	if len(p.filteredChoices) == 0 {
		p.currentIndex = nil
		p.hasValidationError = true
		p.validationMessage = "No options found matching the filter"
	}

	if !p.showHelp && p.hasValidationError {
		return output.WithWarningFormat("  %s", p.validationMessage) + "\n"
	}

	if p.showHelp && p.options.HelpMessage != "" {
		return fmt.Sprintf(
			"\n%s %s\n",
			output.WithHintFormat(BoldString("  Hint:")),
			output.WithHintFormat(p.options.HelpMessage),
		)
	}
	return ""
}

func (p *Select) renderMessage(printer Printer) {
	renderPromptMessage(printer, p.options.Message)

	// Cancelled
	if p.cancelled {
		printer.Fprintf("%s", output.WithErrorFormat("(Cancelled)"))
	}

	// Selected Value
	if !p.cancelled && p.selectedChoice != nil {
		rawValue := p.selectedChoice.Label
		printer.Fprintf("%s", output.WithHighLightFormat(rawValue))
	}

	printer.Fprintln()

	if !p.cancelled && !p.complete {
		printer.Fprintln()
	}

	// Filter
	if !p.cancelled && !p.complete && *p.options.EnableFiltering {
		printer.Fprintf("  Filter: ")

		if p.filter == "" {
			p.cursorPosition = new(printer.CursorPosition())
			printer.Fprintf("%s", output.WithGrayFormat("Type to filter list"))
		} else {
			printer.Fprintf("%s", p.filter)
			p.cursorPosition = new(printer.CursorPosition())
		}

		printer.Fprintln()
		printer.Fprintln()
	}
}

// Render renders the Select component.
func (p *Select) Render(printer Printer) error {
	if p.currentIndex == nil && p.options.SelectedIndex != nil {
		p.currentIndex = p.options.SelectedIndex
		p.selectedChoice = p.choices[*p.currentIndex]
	}

	if columns, rows, ok := p.menuFitDimensions(); ok {
		p.applyFilter()
		p.renderFitted(printer, columns, rows)
		return nil
	}

	height := 0
	if p.hasDetails && !p.complete && !p.cancelled {
		if sized, ok := printer.(interface{ refreshTerminalSize() int }); ok {
			height = sized.refreshTerminalSize()
		}
	}
	p.renderMessage(printer)

	if p.complete || p.cancelled {
		return nil
	}

	p.applyFilter()
	trailer := p.validationText() + p.footerText()
	printer.Fprintf("%s%s", p.optionsText(printer, height, trailer), trailer)

	if p.cursorPosition != nil {
		printer.SetCursorPosition(*p.cursorPosition)
	}

	return nil
}

// menuFitDimensions returns the terminal dimensions if the open menu can be measured.
func (p *Select) menuFitDimensions() (columns, rows int, ok bool) {
	// Pickers that don't opt in keep their normal layout.
	if p.options.FitToTerminal == nil {
		return 0, 0, false
	}

	// A resolved prompt only redraws its message, not the choice window.
	if p.complete || p.cancelled {
		return 0, 0, false
	}

	// Width determines wrapping and height determines whether the wrapped frame fits.
	columns, rows = p.options.FitToTerminal()
	if columns <= 0 || rows <= 0 {
		return 0, 0, false
	}

	return columns, rows, true
}

func (p *Select) renderFitted(printer Printer, columns int, rows int) {
	var frame bytes.Buffer
	measurement := newPrinterAtWidth(&frame, columns)
	p.renderMessage(measurement)
	trailer := p.validationText() + p.footerText()
	prefixRows := measurement.Size().Rows
	count := min(rows, len(p.filteredChoices))
	for count > 0 {
		options := p.choiceWindowText(count, false)
		overflow := prefixRows + CountLineBreaks(options+trailer, columns) - rows
		if overflow <= 0 || count == 1 {
			frame.WriteString(options)
			break
		}
		count = max(1, count-overflow)
	}
	frame.WriteString(trailer)

	startRow := printer.CursorPosition().Row
	printer.Fprintf("%s", frame.String())
	if p.cursorPosition != nil {
		position := *p.cursorPosition
		position.Row += startRow - 1
		if position.Col > 0 {
			position.Col = min((position.Col-1)%columns+1, columns-1)
		}
		printer.SetCursorPosition(position)
	}
}

func (p *Select) footerText() string {
	hint := "Use arrows to move"
	if p.options.HelpMessage != "" {
		hint += ", type ? for hint"
	}
	return "\n" + output.WithGrayFormat("───────────────────────────────────") + "\n" + output.WithGrayFormat(hint) + "\n"
}
