// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers/v3"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

const (
	containerAppType  = "Microsoft.App/containerApps"
	AzdEnvironmentTag = "azd-env-name"
	AzdServiceNameTag = "azd-service-name"
)

func tagEqualsPointers(tags map[string]*string, expectedKey, expectedValue string) bool {
	for key, value := range tags {
		if strings.EqualFold(key, expectedKey) && value != nil {
			return strings.EqualFold(*value, expectedValue)
		}
	}
	return false
}

type containerAppResourceService interface {
	Resolve(
		context.Context,
		string,
		string,
		map[string]string,
		*azdext.ServiceConfig,
		func() (*azdext.TargetResource, error),
	) (*azdext.TargetResource, error)
	Endpoints(context.Context, *azdext.TargetResource) ([]string, error)
	WaitReady(context.Context, *azdext.TargetResource, string) (string, error)
}

type containerAppSnapshot struct {
	ID                      string
	Name                    string
	Type                    string
	Location                string
	Tags                    map[string]*string
	Fqdn                    string
	LatestRevisionName      string
	LatestReadyRevisionName string
	ProvisioningState       string
	TemplateImages          []string
}

type containerAppRevisionSnapshot struct {
	Name              string
	ProvisioningState string
	ContainerImages   []string
}

type containerAppReader interface {
	Get(context.Context, string, string) (*containerAppSnapshot, error)
	GetRevision(context.Context, string, string, string) (*containerAppRevisionSnapshot, error)
}

type azureContainerAppResourceService struct {
	client       *azdext.AzdClient
	reader       func(context.Context, string) (containerAppReader, error)
	readerMu     sync.Mutex
	readers      map[string]containerAppReader
	pollInterval time.Duration
	readyTimeout time.Duration
}

func newContainerAppResourceService(client *azdext.AzdClient) containerAppResourceService {
	service := &azureContainerAppResourceService{
		client:       client,
		readers:      map[string]containerAppReader{},
		pollInterval: 5 * time.Second,
		readyTimeout: 10 * time.Minute,
	}
	service.reader = service.cachedReader
	return service
}

func (s *azureContainerAppResourceService) cachedReader(
	ctx context.Context,
	subscriptionID string,
) (containerAppReader, error) {
	key := strings.ToLower(strings.TrimSpace(subscriptionID))
	s.readerMu.Lock()
	if existing, ok := s.readers[key]; ok {
		s.readerMu.Unlock()
		return existing, nil
	}
	s.readerMu.Unlock()

	reader, err := s.newReader(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	s.readerMu.Lock()
	if s.readers == nil {
		s.readers = map[string]containerAppReader{}
	}
	s.readers[key] = reader
	s.readerMu.Unlock()
	return reader, nil
}

func (s *azureContainerAppResourceService) Resolve(
	ctx context.Context,
	subscriptionID string,
	envName string,
	values map[string]string,
	service *azdext.ServiceConfig,
	defaultResolver func() (*azdext.TargetResource, error),
) (*azdext.TargetResource, error) {
	if strings.TrimSpace(subscriptionID) == "" {
		subscriptionID = strings.TrimSpace(values[springmodel.AzureSubscriptionIDEnv])
	}
	if subscriptionID == "" {
		return nil, exterrors.Validation(
			"missing_subscription_id",
			"the selected Azure subscription is unavailable",
			"restore AZURE_SUBSCRIPTION_ID in the azd environment",
		)
	}

	candidate, err := targetFromPersistedIdentity(subscriptionID, values)
	if err != nil {
		return nil, err
	}
	fromPersistedIdentity := candidate != nil
	var defaultErr error
	if candidate == nil && defaultResolver != nil {
		var defaultTarget *azdext.TargetResource
		defaultTarget, defaultErr = defaultResolver()
		if defaultErr == nil {
			candidate = defaultTarget
		}
	}
	if candidate == nil {
		if defaultErr != nil {
			return nil, fmt.Errorf(
				"resolving the default Container App target: %w", exterrors.NonDisclosureError(defaultErr),
			)
		}
		return nil, exterrors.Validation(
			"missing_container_app_identity",
			fmt.Sprintf("service %q has no persisted Container App identity", service.GetName()),
			"run azd provision to restore the authored infrastructure outputs",
		)
	}
	if err := validateCandidateTarget(subscriptionID, service, candidate); err != nil {
		return nil, err
	}

	reader, err := s.reader(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	app, err := reader.Get(ctx, candidate.GetResourceGroupName(), candidate.GetResourceName())
	if err != nil {
		return nil, fmt.Errorf("reading the target Container App: %w", exterrors.NonDisclosureError(err))
	}
	if fromPersistedIdentity && defaultResolver != nil && app.ID != "" &&
		strings.EqualFold(app.Type, containerAppType) &&
		hasDifferentServiceTag(app.Tags, service.GetName()) &&
		!hasConflictingEnvironmentTag(app.Tags, envName) {
		defaultTarget, fallbackErr := defaultResolver()
		if fallbackErr != nil {
			return nil, fmt.Errorf(
				"resolving the default Container App target: %w", exterrors.NonDisclosureError(fallbackErr),
			)
		}
		if defaultTarget != nil {
			if err := validateCandidateTarget(subscriptionID, service, defaultTarget); err != nil {
				return nil, err
			}
			candidate = defaultTarget
			app, err = reader.Get(ctx, candidate.GetResourceGroupName(), candidate.GetResourceName())
			if err != nil {
				return nil, fmt.Errorf("reading the target Container App: %w", exterrors.NonDisclosureError(err))
			}
		}
	}
	if app.ID == "" || !strings.EqualFold(app.Type, containerAppType) ||
		!tagEqualsPointers(app.Tags, AzdServiceNameTag, service.GetName()) {
		return nil, exterrors.Validation(
			"container_app_ownership_unverified",
			"the resolved Container App is not owned by the selected azd environment and service",
			"restore the authored deployment outputs or select the correct environment",
		)
	}
	if err := CheckResourceOwnership(ctx, s.client, envName, values, app.ID, app.Tags); err != nil {
		return nil, err
	}
	actual, err := arm.ParseResourceID(app.ID)
	if err != nil || !strings.EqualFold(actual.SubscriptionID, subscriptionID) ||
		!strings.EqualFold(actual.ResourceGroupName, candidate.GetResourceGroupName()) ||
		!strings.EqualFold(actual.Name, candidate.GetResourceName()) ||
		!strings.EqualFold(actual.Name, app.Name) {
		return nil, errors.New("the actual Container App identity does not match the selected resource")
	}
	return &azdext.TargetResource{
		SubscriptionId:    subscriptionID,
		ResourceGroupName: candidate.GetResourceGroupName(),
		ResourceName:      app.Name,
		ResourceType:      containerAppType,
		Metadata: map[string]string{
			"location":   app.Location,
			"resourceId": app.ID,
		},
	}, nil
}

func validateCandidateTarget(
	subscriptionID string, service *azdext.ServiceConfig, candidate *azdext.TargetResource,
) error {
	if !strings.EqualFold(candidate.GetSubscriptionId(), subscriptionID) {
		return exterrors.Validation(
			"mismatched_container_app_subscription",
			"the persisted Container App identity does not match the selected subscription",
			"select the environment's original subscription",
		)
	}
	if candidate.GetResourceType() != "" && !strings.EqualFold(candidate.GetResourceType(), containerAppType) {
		return exterrors.Validation(
			"unsupported_target_resource",
			fmt.Sprintf(
				"service %q resolved unsupported resource type %q",
				service.GetName(),
				candidate.GetResourceType(),
			),
			"configure the service to use a Microsoft.App/containerApps resource",
		)
	}
	if candidate.GetResourceGroupName() == "" || candidate.GetResourceName() == "" {
		return exterrors.Validation(
			"incomplete_container_app_identity",
			"the persisted Container App identity is incomplete",
			"restore the authored infrastructure outputs and retry",
		)
	}
	return nil
}

func hasDifferentServiceTag(tags map[string]*string, serviceName string) bool {
	for key, value := range tags {
		if strings.EqualFold(key, AzdServiceNameTag) {
			return value != nil && strings.TrimSpace(*value) != "" && *value != serviceName
		}
	}
	return false
}

func hasConflictingEnvironmentTag(tags map[string]*string, envName string) bool {
	for key, value := range tags {
		if strings.EqualFold(key, AzdEnvironmentTag) {
			return value == nil || !strings.EqualFold(*value, envName)
		}
	}
	return false
}

func targetFromPersistedIdentity(
	subscriptionID string,
	values map[string]string,
) (*azdext.TargetResource, error) {
	resourceID := strings.TrimSpace(values[springmodel.ContainerAppIDEnv])
	if resourceID == "" {
		return nil, nil
	}
	identity, err := arm.ParseResourceID(resourceID)
	if err != nil {
		return nil, exterrors.Validation(
			"invalid_container_app_identity",
			"AZURE_CONTAINER_APP_ID is not a valid Azure resource ID",
			"restore the authored infrastructure output and retry",
		)
	}
	if !strings.EqualFold(identity.SubscriptionID, subscriptionID) ||
		!strings.EqualFold(identity.ResourceType.Namespace, "Microsoft.App") ||
		!strings.EqualFold(identity.ResourceType.Type, "containerApps") {
		return nil, exterrors.Validation(
			"invalid_container_app_identity",
			"AZURE_CONTAINER_APP_ID does not identify a Container App in the selected subscription",
			"restore the authored infrastructure output and retry",
		)
	}
	return &azdext.TargetResource{
		SubscriptionId:    identity.SubscriptionID,
		ResourceGroupName: identity.ResourceGroupName,
		ResourceName:      identity.Name,
		ResourceType:      containerAppType,
		Metadata:          map[string]string{"resourceId": resourceID},
	}, nil
}

func (s *azureContainerAppResourceService) Endpoints(
	ctx context.Context,
	target *azdext.TargetResource,
) ([]string, error) {
	reader, err := s.reader(ctx, target.GetSubscriptionId())
	if err != nil {
		return nil, err
	}
	app, err := reader.Get(ctx, target.GetResourceGroupName(), target.GetResourceName())
	if err != nil {
		return nil, fmt.Errorf("reading Container App endpoint: %w", exterrors.NonDisclosureError(err))
	}
	if strings.TrimSpace(app.Fqdn) == "" {
		return nil, exterrors.Validation(
			"container_app_endpoint_missing",
			"the Container App has no ingress endpoint",
			"verify the authored service module enables external ingress",
		)
	}
	return []string{"https://" + strings.TrimSuffix(app.Fqdn, "/") + "/"}, nil
}

func (s *azureContainerAppResourceService) WaitReady(
	ctx context.Context,
	target *azdext.TargetResource,
	expectedImage string,
) (string, error) {
	reader, err := s.reader(ctx, target.GetSubscriptionId())
	if err != nil {
		return "", err
	}
	readyContext, cancel := context.WithTimeout(ctx, s.readyTimeout)
	defer cancel()
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	expectedImage = strings.TrimSpace(expectedImage)
	for {
		app, err := reader.Get(readyContext, target.GetResourceGroupName(), target.GetResourceName())
		if err != nil {
			return "", fmt.Errorf("reading Container App readiness: %w", exterrors.NonDisclosureError(err))
		}
		if strings.EqualFold(app.ProvisioningState, "Failed") {
			return "", errors.New("Container App provisioning failed")
		}
		if expectedImage != "" &&
			isSettledProvisioningState(app.ProvisioningState) &&
			!matchesContainerImage(app.TemplateImages, expectedImage) {
			return "", exterrors.Validation(
				"deployed_image_mismatch",
				"the deployed Container App template does not reference the published container image",
				"bind the service module image parameter to SERVICE_<SERVICE>_IMAGE_NAME and retry azd deploy",
			)
		}
		if app.LatestRevisionName != "" && app.LatestReadyRevisionName == app.LatestRevisionName {
			if expectedImage == "" {
				return app.Fqdn, nil
			}
			revision, err := reader.GetRevision(
				readyContext,
				target.GetResourceGroupName(),
				target.GetResourceName(),
				app.LatestReadyRevisionName,
			)
			if err != nil {
				return "", fmt.Errorf("reading Container App revision: %w", exterrors.NonDisclosureError(err))
			}
			if strings.EqualFold(revision.ProvisioningState, "Failed") {
				return "", errors.New("Container App revision provisioning failed")
			}
			if matchesContainerImage(revision.ContainerImages, expectedImage) {
				return app.Fqdn, nil
			}
		}
		select {
		case <-readyContext.Done():
			return "", fmt.Errorf("waiting for Container App readiness: %w", readyContext.Err())
		case <-ticker.C:
		}
	}
}

func isSettledProvisioningState(state string) bool {
	return !strings.EqualFold(state, "InProgress") && !strings.EqualFold(state, "Updating")
}

func matchesContainerImage(images []string, expected string) bool {
	normalizedExpected := normalizeContainerImageRef(expected)
	if normalizedExpected == "" {
		return false
	}
	for _, image := range images {
		if normalizeContainerImageRef(image) == normalizedExpected {
			return true
		}
	}
	return false
}

func normalizeContainerImageRef(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return ""
	}
	host, rest, hasSlash := strings.Cut(trimmed, "/")
	if hasSlash && (strings.ContainsAny(host, ".:") || strings.EqualFold(host, "localhost")) {
		return strings.ToLower(host) + "/" + rest
	}
	return trimmed
}

func extractContainerImages(template *armappcontainers.Template) []string {
	if template == nil {
		return nil
	}
	images := make([]string, 0, len(template.Containers))
	for _, container := range template.Containers {
		if container == nil || container.Image == nil {
			continue
		}
		if image := strings.TrimSpace(*container.Image); image != "" {
			images = append(images, image)
		}
	}
	return images
}

func (s *azureContainerAppResourceService) newReader(
	ctx context.Context,
	subscriptionID string,
) (containerAppReader, error) {
	credential, err := CredentialForSubscription(ctx, s.client, subscriptionID)
	if err != nil {
		return nil, err
	}
	client, err := armappcontainers.NewContainerAppsClient(subscriptionID, credential, nil)
	if err != nil {
		return nil, fmt.Errorf("creating Container Apps client: %w", err)
	}
	revisions, err := armappcontainers.NewContainerAppsRevisionsClient(subscriptionID, credential, nil)
	if err != nil {
		return nil, fmt.Errorf("creating Container Apps revisions client: %w", err)
	}
	return &azureContainerAppReader{client: client, revisions: revisions}, nil
}

type azureContainerAppReader struct {
	client    *armappcontainers.ContainerAppsClient
	revisions *armappcontainers.ContainerAppsRevisionsClient
}

func (r *azureContainerAppReader) Get(
	ctx context.Context,
	resourceGroup string,
	resourceName string,
) (*containerAppSnapshot, error) {
	response, err := r.client.Get(ctx, resourceGroup, resourceName, nil)
	if err != nil {
		if responseErr, ok := errors.AsType[*azcore.ResponseError](err); ok &&
			responseErr.StatusCode == http.StatusNotFound {
			return nil, exterrors.Validation(
				"container_app_not_found",
				"the persisted target Container App no longer exists",
				"run azd provision to restore the authored infrastructure",
			)
		}
		return nil, err
	}
	app := response.ContainerApp
	snapshot := &containerAppSnapshot{
		ID:       valueOrEmpty(app.ID),
		Name:     valueOrEmpty(app.Name),
		Type:     valueOrEmpty(app.Type),
		Location: valueOrEmpty(app.Location),
		Tags:     app.Tags,
	}
	if app.Properties != nil {
		snapshot.LatestRevisionName = valueOrEmpty(app.Properties.LatestRevisionName)
		snapshot.LatestReadyRevisionName = valueOrEmpty(app.Properties.LatestReadyRevisionName)
		if app.Properties.ProvisioningState != nil {
			snapshot.ProvisioningState = string(*app.Properties.ProvisioningState)
		}
		if app.Properties.Configuration != nil && app.Properties.Configuration.Ingress != nil {
			snapshot.Fqdn = valueOrEmpty(app.Properties.Configuration.Ingress.Fqdn)
		}
		snapshot.TemplateImages = extractContainerImages(app.Properties.Template)
	}
	return snapshot, nil
}

func (r *azureContainerAppReader) GetRevision(
	ctx context.Context,
	resourceGroup string,
	resourceName string,
	revisionName string,
) (*containerAppRevisionSnapshot, error) {
	response, err := r.revisions.GetRevision(ctx, resourceGroup, resourceName, revisionName, nil)
	if err != nil {
		return nil, err
	}
	revision := response.Revision
	snapshot := &containerAppRevisionSnapshot{
		Name: valueOrEmpty(revision.Name),
	}
	if revision.Properties != nil {
		if revision.Properties.ProvisioningState != nil {
			snapshot.ProvisioningState = string(*revision.Properties.ProvisioningState)
		}
		snapshot.ContainerImages = extractContainerImages(revision.Properties.Template)
	}
	return snapshot, nil
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
