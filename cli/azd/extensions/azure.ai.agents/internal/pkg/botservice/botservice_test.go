// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package botservice

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/botservice/armbotservice"
)

type fakeBots struct {
	createCalls []armbotservice.Bot
	createErr   error
	deleteCalls int
	deleteErr   error
	getResponse armbotservice.Bot
	getErr      error
}

func (f *fakeBots) Get(
	_ context.Context, _, _ string, _ *armbotservice.BotsClientGetOptions,
) (armbotservice.BotsClientGetResponse, error) {
	return armbotservice.BotsClientGetResponse{Bot: f.getResponse}, f.getErr
}

func (f *fakeBots) Create(
	_ context.Context, _, _ string,
	parameters armbotservice.Bot, _ *armbotservice.BotsClientCreateOptions,
) (armbotservice.BotsClientCreateResponse, error) {
	f.createCalls = append(f.createCalls, parameters)
	return armbotservice.BotsClientCreateResponse{}, f.createErr
}

func (f *fakeBots) Delete(
	_ context.Context, _, _ string, _ *armbotservice.BotsClientDeleteOptions,
) (armbotservice.BotsClientDeleteResponse, error) {
	f.deleteCalls++
	return armbotservice.BotsClientDeleteResponse{}, f.deleteErr
}

type fakeChannels struct {
	createCalls []armbotservice.ChannelName
	createErr   error
}

func (f *fakeChannels) Create(
	_ context.Context, _, _ string, channelName armbotservice.ChannelName,
	_ armbotservice.BotChannel, _ *armbotservice.ChannelsClientCreateOptions,
) (armbotservice.ChannelsClientCreateResponse, error) {
	f.createCalls = append(f.createCalls, channelName)
	return armbotservice.ChannelsClientCreateResponse{}, f.createErr
}

func validConfig() BotConfig {
	return BotConfig{
		ResourceGroup:     "rg1",
		BotName:           "echo-bot-uai",
		MsaAppID:          "client-id-123",
		TenantID:          "tenant-abc",
		MessagingEndpoint: "https://proj/agents/echo/endpoint/protocols/activityProtocol?api-version=2025-05-15-preview",
	}
}

func TestEnsureBotCreatesSingleTenantBotAndTeamsChannel(t *testing.T) {
	bots := &fakeBots{}
	channels := &fakeChannels{}
	c := &Client{bots: bots, channels: channels}

	cfg := validConfig()
	if err := c.EnsureBot(t.Context(), cfg, nil); err != nil {
		t.Fatalf("EnsureBot returned error: %v", err)
	}

	if len(bots.createCalls) != 1 {
		t.Fatalf("expected 1 bot create call, got %d", len(bots.createCalls))
	}
	got := bots.createCalls[0]
	if got.Properties == nil {
		t.Fatal("bot properties are nil")
	}
	if got.Properties.DisplayName == nil || *got.Properties.DisplayName != cfg.BotName {
		t.Error("expected the bot name as the default display name")
	}
	if got.Properties.MsaAppType == nil || *got.Properties.MsaAppType != armbotservice.MsaAppTypeSingleTenant {
		t.Errorf("MsaAppType = %v, want SingleTenant", got.Properties.MsaAppType)
	}
	if got.Properties.MsaAppID == nil || *got.Properties.MsaAppID != "client-id-123" {
		t.Errorf("MsaAppID = %v, want client-id-123", got.Properties.MsaAppID)
	}
	if got.Properties.MsaAppTenantID == nil || *got.Properties.MsaAppTenantID != "tenant-abc" {
		t.Errorf("MsaAppTenantID = %v, want tenant-abc", got.Properties.MsaAppTenantID)
	}
	if got.SKU == nil || got.SKU.Name == nil || *got.SKU.Name != armbotservice.SKUNameF0 {
		t.Errorf("SKU = %v, want F0", got.SKU)
	}
	if got.Location == nil || *got.Location != "global" {
		t.Errorf("Location = %v, want global", got.Location)
	}

	if len(channels.createCalls) != 1 || channels.createCalls[0] != armbotservice.ChannelNameMsTeamsChannel {
		t.Errorf("expected MsTeamsChannel create, got %v", channels.createCalls)
	}
}

func TestEnsureBotPreservesExistingSKUAndDisplayName(t *testing.T) {
	t.Parallel()

	bots := &fakeBots{}
	c := &Client{bots: bots, channels: &fakeChannels{}}
	cfg := validConfig()
	cfg.DisplayName = "echo"
	existing := &armbotservice.Bot{
		SKU: &armbotservice.SKU{Name: new(armbotservice.SKUNameS1)},
		Properties: &armbotservice.BotProperties{
			DisplayName: new("Support bot"),
			Endpoint:    new("https://old.example.com"),
			MsaAppID:    new("previous-id"),
		},
	}

	if err := c.EnsureBot(t.Context(), cfg, existing); err != nil {
		t.Fatal(err)
	}
	if len(bots.createCalls) != 1 {
		t.Fatalf("expected 1 bot update, got %d", len(bots.createCalls))
	}
	got := bots.createCalls[0]
	if got.SKU == nil || got.SKU.Name == nil || *got.SKU.Name != armbotservice.SKUNameS1 {
		t.Error("redeploy did not preserve the S1 SKU")
	}
	props := got.Properties
	if props == nil {
		t.Fatal("bot properties are nil")
	}
	if props.DisplayName == nil || *props.DisplayName != "Support bot" {
		t.Error("redeploy did not preserve the custom display name")
	}
	if props.Endpoint == nil || *props.Endpoint != cfg.MessagingEndpoint {
		t.Error("redeploy did not refresh the messaging endpoint")
	}
	if props.MsaAppID == nil || *props.MsaAppID != cfg.MsaAppID {
		t.Error("redeploy did not refresh the app binding")
	}
}

func TestEnsureBotIssuesUpsertOnEveryRun(t *testing.T) {
	bots := &fakeBots{}
	channels := &fakeChannels{}
	c := &Client{bots: bots, channels: channels}

	for i := range 3 {
		if err := c.EnsureBot(t.Context(), validConfig(), nil); err != nil {
			t.Fatalf("run %d: EnsureBot error: %v", i, err)
		}
	}
	// EnsureBot uses a PUT (create-or-update) each run, so re-running is safe and
	// re-applies the same desired state every time. This asserts the upsert is
	// issued on every run, not server-side resource idempotency.
	if len(bots.createCalls) != 3 || len(channels.createCalls) != 3 {
		t.Errorf("expected 3 bot + 3 channel calls, got %d + %d",
			len(bots.createCalls), len(channels.createCalls))
	}
}

func TestEnsureBotValidatesConfig(t *testing.T) {
	c := &Client{bots: &fakeBots{}, channels: &fakeChannels{}}
	cfg := validConfig()
	cfg.MsaAppID = ""
	err := c.EnsureBot(t.Context(), cfg, nil)
	if err == nil {
		t.Fatal("expected validation error for missing MsaAppID")
	}
}

func TestDeleteBotTreatsNotFoundAsSuccess(t *testing.T) {
	bots := &fakeBots{deleteErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}}
	c := &Client{bots: bots, channels: &fakeChannels{}}

	if err := c.DeleteBot(context.Background(), "rg1", "echo-bot-uai"); err != nil {
		t.Fatalf("expected nil error on 404, got %v", err)
	}
	if bots.deleteCalls != 1 {
		t.Errorf("expected 1 delete call, got %d", bots.deleteCalls)
	}
}

func TestDeleteBotPropagatesOtherErrors(t *testing.T) {
	bots := &fakeBots{deleteErr: errors.New("boom")}
	c := &Client{bots: bots, channels: &fakeChannels{}}

	if err := c.DeleteBot(context.Background(), "rg1", "echo-bot-uai"); err == nil {
		t.Fatal("expected error to propagate")
	}
}

func TestGetBotTreatsNotFoundAsMissing(t *testing.T) {
	t.Parallel()

	c := &Client{bots: &fakeBots{getErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}}}
	bot, err := c.GetBot(t.Context(), "rg1", "missing-bot")
	if err != nil || bot != nil {
		t.Fatalf("GetBot() = (%v, %v), want (nil, nil)", bot, err)
	}
}

func TestIsOwnedRequiresAzdCreatedTag(t *testing.T) {
	t.Parallel()

	c := &Client{bots: &fakeBots{getResponse: armbotservice.Bot{
		Tags: map[string]*string{OwnershipTag: new(OwnershipTagValue)},
	}}}

	owned, err := c.IsOwned(t.Context(), "rg1", "owned-bot")
	if err != nil || !owned {
		t.Fatalf("IsOwned() = (%v, %v), want (true, nil)", owned, err)
	}
	c.bots = &fakeBots{getResponse: armbotservice.Bot{Tags: map[string]*string{OwnershipTag: new("false")}}}
	owned, err = c.IsOwned(t.Context(), "rg1", "external-bot")
	if err != nil || owned {
		t.Fatalf("IsOwned() = (%v, %v), want (false, nil)", owned, err)
	}
}

func TestBotName(t *testing.T) {
	salt := BotScopeSalt("sub-1", "rg-1")
	got := BotName("echo", salt)

	// Deterministic for a given scope, so redeploys update the same bot.
	if got2 := BotName("echo", salt); got != got2 {
		t.Errorf("BotName not deterministic: %q vs %q", got, got2)
	}
	// A different scope must yield a different name to avoid global collisions.
	if other := BotName("echo", BotScopeSalt("sub-2", "rg-1")); other == got {
		t.Errorf("BotName should differ across scopes; both were %q", got)
	}
	if !strings.HasPrefix(got, "echo-bot-") {
		t.Errorf("BotName = %q, want prefix echo-bot-", got)
	}
	// A long agent name is truncated so the resource name stays within the limit.
	if n := BotName(strings.Repeat("a", 100), salt); len(n) > botNameMaxLen {
		t.Errorf("BotName %q exceeds max length %d", n, botNameMaxLen)
	}
}

func TestMessagingEndpoint(t *testing.T) {
	want := "https://proj.example.com/agents/echo/endpoint/protocols/activityProtocol?api-version=2025-05-15-preview"
	if got := MessagingEndpoint("https://proj.example.com/", "echo"); got != want {
		t.Errorf("MessagingEndpoint = %q, want %q", got, want)
	}
}

func TestBotArmID(t *testing.T) {
	want := "/subscriptions/sub-1/resourceGroups/rg-1/providers/Microsoft.BotService/botServices/echo-bot-uai"
	if got := BotArmID("sub-1", "rg-1", "echo-bot-uai"); got != want {
		t.Errorf("BotArmID = %q, want %q", got, want)
	}
}

func TestFindByMsaAppID(t *testing.T) {
	c := &Client{
		listBots: func(context.Context) ([]*armbotservice.Bot, error) {
			return []*armbotservice.Bot{{
				ID:   new("/subscriptions/sub/resourceGroups/m365-rg/providers/Microsoft.BotService/botServices/published-bot"),
				Name: new("published-bot"),
				Properties: &armbotservice.BotProperties{
					MsaAppID: new("client-id-123"),
				},
			}}, nil
		},
	}

	got, err := c.FindByMsaAppID(t.Context(), "CLIENT-ID-123")
	if err != nil {
		t.Fatalf("FindByMsaAppID returned error: %v", err)
	}
	if got == nil || got.Name != "published-bot" || got.ResourceGroup != "m365-rg" {
		t.Fatalf("FindByMsaAppID = %+v, want published-bot in m365-rg", got)
	}
}

func TestFindByMsaAppIDReturnsTypedErrorForMultipleMatches(t *testing.T) {
	t.Parallel()

	matchingBot := func(name string) *armbotservice.Bot {
		return &armbotservice.Bot{
			ID:   new("/subscriptions/sub/resourceGroups/m365-rg/providers/Microsoft.BotService/botServices/" + name),
			Name: new(name),
			Properties: &armbotservice.BotProperties{
				MsaAppID: new("client-id-123"),
			},
		}
	}
	c := &Client{
		listBots: func(context.Context) ([]*armbotservice.Bot, error) {
			return []*armbotservice.Bot{matchingBot("bot-one"), matchingBot("bot-two")}, nil
		},
	}

	_, err := c.FindByMsaAppID(t.Context(), "client-id-123")
	_, ok := errors.AsType[*MultipleBotsForMsaAppIDError](err)
	if !ok {
		t.Fatalf("FindByMsaAppID error = %T, want *MultipleBotsForMsaAppIDError", err)
	}
}
