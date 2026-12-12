// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package add

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockinput"
	"github.com/stretchr/testify/require"
)

func TestDispatchActionReturnsToMenuAfterUnavailableItem(t *testing.T) {
	t.Parallel()

	console := mockinput.NewMockConsole()
	menuCalls := 0
	acknowledged := false
	console.WhenSelect(func(input.ConsoleOptions) bool { return true }).
		RespondFn(func(options input.ConsoleOptions) (any, error) {
			require.Equal(t, []string{"(Resources) Cache", "(Resources) Event Hubs", "(Resources) Service Bus"}, options.Options)
			require.Equal(t, []string{"this layer already manages a cache", "", ""}, options.DisabledReasons)
			menuCalls++
			if menuCalls == 1 {
				return 1, nil
			}
			require.True(t, acknowledged)
			return 2, nil
		})
	console.WhenPrompt(func(options input.ConsoleOptions) bool {
		return options.Message == "Press Enter to return to the add menu"
	}).RespondFn(func(input.ConsoleOptions) (any, error) {
		require.Contains(t, strings.Join(console.Output(), "\n"), "this layer already manages an Event Hubs namespace")
		acknowledged = true
		return "", nil
	})
	added := false
	action := NewDispatchAction(console, false, func(context.Context) ([]ProviderItem, func(), error) {
		return []ProviderItem{
			{Category: "Resources", DisplayName: "Cache", DisabledReason: "this layer already manages a cache"},
			//nolint:lll
			{Provider: "azure.resources", Category: "Resources", DisplayName: "Event Hubs", Run: func(context.Context) error {
				return azdext.UnwrapError(azdext.WrapError(&azdext.LocalError{
					Category: azdext.LocalErrorCategoryValidation, Code: azdext.BetaAddItemUnavailableCode,
					Message: "this layer already manages an Event Hubs namespace",
				}))
			}},
			//nolint:lll
			{Provider: "test.messaging", Category: "Resources", DisplayName: "Service Bus", Run: func(context.Context) error {
				added = true
				return nil
			}},
		}, nil, nil
	}, nil)

	_, err := action.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, menuCalls)
	require.True(t, added)
}

func TestDispatchActionRepromptsAfterDisabledSelection(t *testing.T) {
	t.Parallel()

	console := mockinput.NewMockConsole()
	console.SetTerminal(true)
	menuCalls := 0
	console.WhenSelect(func(input.ConsoleOptions) bool { return true }).
		RespondFn(func(input.ConsoleOptions) (any, error) {
			menuCalls++
			if menuCalls == 1 {
				return 0, nil
			}
			require.Contains(t, console.Output(), "Cache is unavailable: already managed")
			return 1, nil
		})
	added := false
	action := NewDispatchAction(console, false, func(context.Context) ([]ProviderItem, func(), error) {
		return []ProviderItem{
			{DisplayName: "Cache", DisabledReason: "already managed", Run: func(context.Context) error {
				t.Fatal("disabled item must not run")
				return nil
			}},
			{DisplayName: "Queue", Run: func(context.Context) error {
				added = true
				return nil
			}},
		}, nil, nil
	}, nil)

	_, err := action.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, menuCalls)
	require.True(t, added)
}

func TestDispatchActionReturnsDisabledReasonWithoutReadingAnotherLine(t *testing.T) {
	t.Parallel()

	const nextChoice = "(Resources) Queue\n"
	stdin := strings.NewReader("(Resources) Cache\n" + nextChoice)
	console := input.NewConsole(false, false,
		input.Writers{Output: io.Discard},
		input.ConsoleHandles{Stdin: stdin, Stdout: io.Discard, Stderr: io.Discard},
		nil, nil,
	)
	added := false
	action := NewDispatchAction(console, false, func(context.Context) ([]ProviderItem, func(), error) {
		return []ProviderItem{
			{Category: "Resources", DisplayName: "Cache", DisabledReason: "already managed"},
			{Category: "Resources", DisplayName: "Queue", Run: func(context.Context) error {
				added = true
				return nil
			}},
		}, nil, nil
	}, nil)

	_, err := action.Run(t.Context())
	require.EqualError(t, err, "Cache is unavailable: already managed")
	require.Equal(t, len(nextChoice), stdin.Len())
	require.False(t, added)
}

func TestDispatchActionReportsReasonsWhenAllItemsAreDisabled(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		noPrompt bool
	}{{"interactive", false}, {"no prompt", true}} {
		t.Run(tt.name, func(t *testing.T) {
			console := mockinput.NewMockConsole()
			cleaned := false
			action := NewDispatchAction(console, tt.noPrompt, func(context.Context) ([]ProviderItem, func(), error) {
				return []ProviderItem{
					{Category: "Resources", DisplayName: "Cache", DisabledReason: "already managed"},
					{Category: "Services", DisplayName: "API", DisabledReason: "requires a project"},
				}, func() { cleaned = true }, nil
			}, func(context.Context) error {
				t.Fatal("disabled choices are not an empty registration")
				return nil
			})

			_, err := action.Run(t.Context())
			require.ErrorContains(t, err, "no items can be added")
			require.ErrorContains(t, err, "(Resources) Cache: already managed")
			require.ErrorContains(t, err, "(Services) API: requires a project")
			require.Empty(t, console.Output())
			require.True(t, cleaned)
		})
	}
}

func TestProviderLabelsDistinguishExtensionsWithSameCategoryAndItemName(t *testing.T) {
	t.Parallel()

	items := []ProviderItem{
		{ID: "redis", Provider: "azure.resources", Category: "Resources", DisplayName: "Redis"},
		{ID: "redis", Provider: "test.resources", Category: "Resources", DisplayName: "Redis"},
	}
	require.Equal(t, []string{
		"(Resources) Redis (azure.resources: redis)",
		"(Resources) Redis (test.resources: redis)",
	}, providerLabels(items))
}

func TestDispatchActionReturnsOtherProviderErrors(t *testing.T) {
	t.Parallel()

	console := mockinput.NewMockConsole()
	console.WhenSelect(func(input.ConsoleOptions) bool { return true }).Respond(0)
	runErr := errors.New("saving project failed")
	action := NewDispatchAction(console, false, func(context.Context) ([]ProviderItem, func(), error) {
		return []ProviderItem{{DisplayName: "Example", Run: func(context.Context) error { return runErr }}}, nil, nil
	}, nil)

	_, err := action.Run(t.Context())
	require.ErrorIs(t, err, runErr)
	require.Equal(t, []string{"What would you like to add?"}, console.Output())
}

func TestDispatchActionFallsBackAfterCleaningUpEmptyProviders(t *testing.T) {
	t.Parallel()

	cleaned := false
	fallbackErr := errors.New("no providers contributed items")
	action := NewDispatchAction(nil, false, func(context.Context) ([]ProviderItem, func(), error) {
		return nil, func() { cleaned = true }, nil
	}, func(context.Context) error {
		require.True(t, cleaned)
		return fallbackErr
	})
	_, err := action.Run(t.Context())
	require.ErrorIs(t, err, fallbackErr)
}

func TestDispatchActionCleansUpAfterCanceledSelection(t *testing.T) {
	t.Parallel()

	promptErr := errors.New("selection canceled")
	cleaned := false
	console := mockinput.NewMockConsole()
	console.WhenSelect(func(input.ConsoleOptions) bool { return true }).
		RespondFn(func(options input.ConsoleOptions) (any, error) {
			require.False(t, cleaned)
			require.True(t, options.FitToTerminal)
			return -1, promptErr
		})
	action := NewDispatchAction(console, false, func(context.Context) ([]ProviderItem, func(), error) {
		return []ProviderItem{{DisplayName: "Example"}}, func() { cleaned = true }, nil
	}, nil)
	_, err := action.Run(t.Context())
	require.ErrorIs(t, err, promptErr)
	require.True(t, cleaned)
}
