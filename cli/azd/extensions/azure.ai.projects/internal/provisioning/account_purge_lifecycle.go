// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
)

const accountPurgeConfigKey = "extensions.ai-projects.accountPurge"

type accountPurgeRecord struct {
	Version         int                   `json:"version"`
	EnvironmentName string                `json:"environmentName"`
	IsLayer         bool                  `json:"isLayer"`
	LayerName       string                `json:"layerName"`
	ResourceGroupID string                `json:"resourceGroupId"`
	Accounts        []accountPurgeTarget  `json:"accounts"`
	ACRBinding      *synthesis.ACRBinding `json:"acrBinding,omitempty"`
}

type accountPurgeTarget struct {
	ResourceID string `json:"resourceId"`
	Name       string `json:"name"`
	Location   string `json:"location"`
}

func (p *FoundryProvisioningProvider) confirmProvisionWithAccountPurge(ctx context.Context) error {
	if p.azdClient == nil {
		return nil
	}
	saved, err := p.azdClient.Environment().GetConfig(ctx, &azdext.GetConfigRequest{
		EnvName: p.envName, Path: accountPurgeConfigKey,
	})
	if err != nil {
		return fmt.Errorf("read account purge recovery state before provisioning: %w", err)
	}
	if !saved.GetFound() {
		return nil
	}
	const warning = "A cleanup recovery record remains from a previous azd down. " +
		"Continuing may cause future cleanup to use the previous Account list or fail if the record no longer matches " +
		"the current configuration.\n\n" +
		"We recommend completing the previous cleanup with azd down, or azd down --purge for permanent deletion.\n" +
		"If the record is no longer needed, cancel provisioning and remove it manually:\n" +
		"azd env config unset " + accountPurgeConfigKey + " --environment \"<environment>\"\n\n" +
		"Removing the record does not clean up cloud resources, and its recovery information will be lost."
	confirmationRequired := exterrors.Validation(
		exterrors.CodeInvalidServiceConfig,
		"provisioning with a cleanup recovery record requires interactive confirmation",
		warning+"\n\nRe-run interactively to confirm whether to continue provisioning.",
	)
	if azdext.DetectInteractive().NoPrompt {
		return confirmationRequired
	}
	response, err := p.azdClient.Prompt().Confirm(ctx, &azdext.ConfirmRequest{
		Options: &azdext.ConfirmOptions{
			Message:      warning + "\n\nContinue provisioning?",
			DefaultValue: new(false),
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return exterrors.Cancelled("provisioning cancelled")
		}
		if exterrors.IsPromptRequired(err) {
			return confirmationRequired
		}
		return fmt.Errorf("prompting to provision with account purge recovery state: %w", err)
	}
	if !response.GetValue() {
		return exterrors.Cancelled("provisioning cancelled")
	}
	return nil
}

func (p *FoundryProvisioningProvider) validateAccountPurgeRecord(record *accountPurgeRecord) error {
	if record.Version != 1 || p.envName == "" || record.EnvironmentName != p.envName ||
		record.IsLayer != p.isLayer || record.LayerName != p.infraName ||
		p.isLayer && p.infraName == "" || p.brownfieldEndpoint != "" ||
		!resourceGroupIDMatches(record.ResourceGroupID, p.subID, p.rgName) || len(record.Accounts) == 0 {
		return errors.New("account purge recovery state does not match the current environment, infrastructure layer, and resource group")
	}
	for _, account := range record.Accounts {
		if err := p.validateAccountPurgeTarget(account); err != nil {
			return err
		}
	}
	if record.ACRBinding != nil {
		if err := p.validateAccountPurgeACRBinding(record.ACRBinding); err != nil {
			return err
		}
	}
	return nil
}

func (p *FoundryProvisioningProvider) accountPurgeValidationError(
	record *accountPurgeRecord, reason string,
) error {
	savedEnvironment, savedLayer, savedGroup := "unavailable", "unavailable", "unavailable"
	if record != nil {
		savedEnvironment = record.EnvironmentName
		savedLayer = record.LayerName
		if !record.IsLayer {
			savedLayer = "none"
		}
		if id, err := arm.ParseResourceID(record.ResourceGroupID); err == nil &&
			strings.EqualFold(id.ResourceType.String(), "Microsoft.Resources/resourceGroups") {
			savedGroup = id.String()
		}
	}
	currentLayer := p.infraName
	if !p.isLayer {
		currentLayer = "none"
	}
	currentGroup := "/subscriptions/" + p.subID + "/resourceGroups/" + p.rgName
	message := fmt.Sprintf(
		"invalid recovery state at %s: %s\nSaved target: environment=%q, layer=%q, resource group=%q\n"+
			"Current target: environment=%q, layer=%q, resource group=%q",
		accountPurgeConfigKey, reason, savedEnvironment, savedLayer, savedGroup,
		p.envName, currentLayer, currentGroup,
	)
	suggestion := fmt.Sprintf(
		"Restore the saved environment, subscription, resource group, and layer configuration, then retry `azd down`. "+
			"If the recovery state is corrupted, restore it from a valid backup. If no valid backup is available, "+
			"verify and complete cleanup of the recorded resources manually before removing the key with "+
			"`azd env config unset %s`.",
		accountPurgeConfigKey,
	)
	return exterrors.Validation(exterrors.CodeInvalidServiceConfig, message, suggestion)
}

func (p *FoundryProvisioningProvider) validateAccountPurgeACRBinding(binding *synthesis.ACRBinding) error {
	if err := synthesis.ValidateACRBinding(binding, "create", p.synthesisEnv["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"]); err != nil {
		return fmt.Errorf("invalid account purge recovery state registry binding: %w", err)
	}
	registry, registryErr := arm.ParseResourceID(binding.RegistryResourceID)
	project, projectErr := arm.ParseResourceID(binding.ProjectResourceID)
	if registryErr != nil || projectErr != nil ||
		!strings.EqualFold(registry.SubscriptionID, p.subID) ||
		!strings.EqualFold(registry.ResourceGroupName, p.rgName) ||
		!strings.EqualFold(project.SubscriptionID, p.subID) ||
		!strings.EqualFold(project.ResourceGroupName, p.rgName) ||
		p.synthesisEnv["AZURE_AI_PROJECT_ID"] != "" &&
			!strings.EqualFold(project.String(), p.synthesisEnv["AZURE_AI_PROJECT_ID"]) {
		return errors.New("account purge recovery state registry binding does not match the current project and resource group")
	}
	return nil
}

func (p *FoundryProvisioningProvider) validateAccountPurgeTarget(account accountPurgeTarget) error {
	id, err := arm.ParseResourceID(account.ResourceID)
	if err != nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.CognitiveServices/accounts") ||
		!strings.EqualFold(id.SubscriptionID, p.subID) || !strings.EqualFold(id.ResourceGroupName, p.rgName) ||
		!strings.EqualFold(id.Name, account.Name) || strings.TrimSpace(account.Name) == "" ||
		strings.TrimSpace(account.Location) == "" || strings.ContainsAny(account.Name+account.Location, `/\?#%`) {
		return errors.New("account purge recovery state contains an invalid account identity or location")
	}
	return nil
}

func (p *FoundryProvisioningProvider) loadAccountPurge(ctx context.Context) error {
	p.accountPurge = nil
	if p.azdClient == nil {
		return nil
	}
	response, err := p.azdClient.Environment().GetConfig(ctx, &azdext.GetConfigRequest{
		EnvName: p.envName, Path: accountPurgeConfigKey,
	})
	if err != nil {
		return fmt.Errorf("read account purge recovery state: %w", err)
	}
	if !response.GetFound() {
		return nil
	}
	var record accountPurgeRecord
	decoder := json.NewDecoder(bytes.NewReader(response.GetValue()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return p.accountPurgeValidationError(&record, fmt.Sprintf("cannot decode the saved record: %v", err))
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return p.accountPurgeValidationError(&record, "expected exactly one JSON object")
	}
	if err := p.validateAccountPurgeRecord(&record); err != nil {
		return p.accountPurgeValidationError(&record, err.Error())
	}
	p.accountPurge = &record
	return nil
}

func (p *FoundryProvisioningProvider) persistAccountPurge(
	ctx context.Context, accounts []*armcognitiveservices.Account,
) error {
	record := accountPurgeRecord{
		Version: 1, EnvironmentName: p.envName, IsLayer: p.isLayer, LayerName: p.infraName,
		ResourceGroupID: "/subscriptions/" + p.subID + "/resourceGroups/" + p.rgName,
	}
	if p.accountPurge != nil {
		record = *p.accountPurge
	}
	record.Accounts = nil
	appendTarget := func(target accountPurgeTarget) {
		if !slices.ContainsFunc(record.Accounts, func(saved accountPurgeTarget) bool {
			return strings.EqualFold(saved.ResourceID, target.ResourceID) &&
				strings.EqualFold(saved.Location, target.Location)
		}) {
			record.Accounts = append(record.Accounts, target)
		}
	}
	if p.accountPurge != nil {
		for _, account := range p.accountPurge.Accounts {
			appendTarget(account)
		}
	}
	for _, account := range collectPurgeableAccounts(accounts) {
		target := accountPurgeTarget{
			ResourceID: account.resourceID, Name: account.name, Location: account.location,
		}
		if err := p.validateAccountPurgeTarget(target); err != nil {
			return err
		}
		appendTarget(target)
	}
	if p.acrBinding != nil && p.acrBinding.Mode == "create" {
		if record.ACRBinding != nil &&
			(!strings.EqualFold(record.ACRBinding.RegistryResourceID, p.acrBinding.RegistryResourceID) ||
				!strings.EqualFold(record.ACRBinding.ProjectResourceID, p.acrBinding.ProjectResourceID) ||
				!strings.EqualFold(record.ACRBinding.PrincipalID, p.acrBinding.PrincipalID)) {
			return errors.New("account purge recovery state registry binding does not match the current registry binding")
		}
		record.ACRBinding = p.acrBinding
	}
	if err := p.validateAccountPurgeRecord(&record); err != nil {
		return err
	}
	if !reflect.DeepEqual(&record, p.accountPurge) {
		if p.azdClient == nil {
			return errors.New("cannot persist account purge recovery state without an azd environment")
		}
		data, err := json.Marshal(&record)
		if err != nil {
			return fmt.Errorf("encode account purge recovery state: %w", err)
		}
		if _, err := p.azdClient.Environment().SetConfig(ctx, &azdext.SetConfigRequest{
			EnvName: p.envName, Path: accountPurgeConfigKey, Value: data,
		}); err != nil {
			return fmt.Errorf("persist account purge recovery state: %w", err)
		}
		p.accountPurge = &record
	}
	return p.persistRecoveredACRBinding(ctx)
}

func (p *FoundryProvisioningProvider) recordedPurgeAccounts() []purgeableAccount {
	accounts := make([]purgeableAccount, 0, len(p.accountPurge.Accounts))
	for _, account := range p.accountPurge.Accounts {
		accounts = append(accounts, purgeableAccount{
			resourceID: account.ResourceID, name: account.Name, location: account.Location,
		})
	}
	return accounts
}

func (p *FoundryProvisioningProvider) completeAccountCleanup(
	ctx context.Context,
	options *azdext.ProvisioningDestroyOptions,
	progress grpcbroker.ProgressFunc,
	accounts []purgeableAccount,
) (*azdext.ProvisioningDestroyResult, error) {
	if options.GetPurge() && len(accounts) > 0 {
		if err := p.purgeCognitiveAccounts(ctx, progress, accounts); err != nil {
			return nil, err
		}
	}
	result, err := p.completeDestroy(ctx)
	if err != nil {
		return nil, err
	}
	if p.accountPurge == nil {
		return result, nil
	}
	if _, err := p.azdClient.Environment().UnsetConfig(ctx, &azdext.UnsetConfigRequest{
		EnvName: p.envName, Path: accountPurgeConfigKey,
	}); err != nil {
		return nil, fmt.Errorf("clear completed account purge recovery state: %w", err)
	}
	p.accountPurge = nil
	return result, nil
}

func (p *FoundryProvisioningProvider) confirmPurgedAccountAbsent(
	ctx context.Context, client *armcognitiveservices.DeletedAccountsClient, account purgeableAccount, purgeErr error,
) (bool, error) {
	if p.accountPurge == nil || !isNotFound(purgeErr) {
		return false, nil
	}
	_, err := client.Get(ctx, account.location, p.rgName, account.name, nil)
	if response, ok := errors.AsType[*azcore.ResponseError](err); ok &&
		response.StatusCode == http.StatusNotFound && response.ErrorCode == "ResourceNotFound" {
		return true, nil
	}
	if err != nil {
		return false, exterrors.ServiceFromAzure(err, exterrors.OpCognitiveDeletedAccountGet)
	}
	return false, nil
}
