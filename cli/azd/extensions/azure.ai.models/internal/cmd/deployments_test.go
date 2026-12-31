// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"azure.ai.models/internal/client"
	"azure.ai.models/pkg/models"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v4"
)

const (
	testTemplate        = "azureml://registries/example-registry/deploymenttemplates/example-template/labels/latest"
	testAccountEndpoint = "https://example-account.services.ai.azure.com"
	testModelID         = "azureml://locations/example/workspaces/example/models/my-model/versions/2"
)

// stubDeployments is an in-memory deploymentAPI.
type stubDeployments struct {
	existing    map[string]*armcognitiveservices.ManagedComputeDeployment
	getErr      error
	createState armcognitiveservices.ProvisioningState
	createMsg   string
	created     []armcognitiveservices.ManagedComputeDeployment
	deleted     []string
	deleteErr   error
}

func (s *stubDeployments) CreateDeployment(
	_ context.Context, name string, d armcognitiveservices.ManagedComputeDeployment,
) (*armcognitiveservices.ManagedComputeDeployment, error) {
	s.created = append(s.created, d)
	result := d
	result.Name = new(name)
	props := *d.Properties
	state := s.createState
	if state == "" {
		state = armcognitiveservices.ProvisioningStateSucceeded
	}
	props.ProvisioningState = new(state)
	if s.createMsg != "" {
		props.ProvisioningDetails = &armcognitiveservices.ManagedComputeDeploymentProvisioningDetails{Message: new(s.createMsg)}
	}
	props.Routes = &armcognitiveservices.ManagedComputeDeploymentRoutes{
		ChatCompletionsScoringPath: new("/managed-deployments/" + name + "/chat/completions"),
	}
	result.Properties = &props
	return &result, nil
}

func (s *stubDeployments) GetDeployment(_ context.Context, name string) (*armcognitiveservices.ManagedComputeDeployment, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if d, ok := s.existing[name]; ok {
		return d, nil
	}
	return nil, fmt.Errorf("%w: '%s'", client.ErrDeploymentNotFound, name)
}

func (s *stubDeployments) ListDeployments(context.Context) ([]*armcognitiveservices.ManagedComputeDeployment, error) {
	var out []*armcognitiveservices.ManagedComputeDeployment
	for _, d := range s.existing {
		out = append(out, d)
	}
	return out, nil
}

func (s *stubDeployments) DeleteDeployment(_ context.Context, name string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deleted = append(s.deleted, name)
	return nil
}

// stubModels is an in-memory customModelLookup.
type stubModels struct {
	versions []models.CustomModel
}

func (s *stubModels) GetModel(_ context.Context, name, version string) (*models.CustomModel, error) {
	for i := range s.versions {
		if s.versions[i].Name == name && s.versions[i].Version == version {
			return &s.versions[i], nil
		}
	}
	return nil, fmt.Errorf("model '%s' version %s not found", name, version)
}

func (s *stubModels) ListModels(context.Context, ...client.ListModelsOption) (*models.ListModelsResponse, error) {
	return &models.ListModelsResponse{Value: s.versions}, nil
}

func newStubModels() *stubModels {
	return &stubModels{versions: []models.CustomModel{
		{Name: "my-model", Version: "1", ID: "azureml://locations/example/workspaces/example/models/my-model/versions/1"},
		{Name: "my-model", Version: "2", ID: testModelID},
		{Name: "other-model", Version: "9", ID: "other"},
	}}
}

func baseCreateFlags() *deploymentsCreateFlags {
	return &deploymentsCreateFlags{
		Model:          "my-model",
		DeploymentName: "my-deployment",
		Template:       testTemplate,
		Accelerator:    "A100_80GB",
		SKU:            defaultDeploymentSKU,
		SKUCapacity:    1,
		Output:         "table",
	}
}

func TestValidateDeploymentTemplate(t *testing.T) {
	tests := []struct {
		name     string
		template string
		wantErr  bool
	}{
		{name: "registry template with label", template: testTemplate},
		{name: "registry template with version", template: "azureml://registries/r/deploymenttemplates/t/versions/3"},
		{name: "project template", template: "projects/p/deploymentTemplates/t/versions/1"},
		{name: "empty", template: "", wantErr: true},
		{name: "blank", template: "   ", wantErr: true},
		{name: "bare name", template: "example-template", wantErr: true},
		{name: "model URI is not a template", template: "azureml://registries/r/models/m/versions/1", wantErr: true},
		{name: "missing label value", template: "azureml://registries/r/deploymenttemplates/t/labels/", wantErr: true},
		{name: "extra segment", template: "azureml://registries/r/deploymenttemplates/t/labels/latest/x", wantErr: true},
		{name: "project template with label", template: "projects/p/deploymentTemplates/t/labels/latest", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDeploymentTemplate(tt.template)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateDeploymentTemplate(%q) error = %v, wantErr %v", tt.template, err, tt.wantErr)
			}
		})
	}
}

func TestValidateDeploymentName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "simple", input: "my-deployment"},
		{name: "with dots and underscores", input: "my_model.v2"},
		{name: "empty", input: "", wantErr: true},
		{name: "path separator", input: "a/b", wantErr: true},
		{name: "space", input: "a b", wantErr: true},
		{name: "query", input: "a?b", wantErr: true},
		{name: "single dot", input: ".", wantErr: true},
		{name: "double dot", input: "..", wantErr: true},
		{name: "leading dot", input: ".hidden", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDeploymentName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateDeploymentName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

// TestDeploymentsCreateRejectsInvalidInputsLocally runs the real command with inputs that must fail
// before any azd, credential, or service call is made.
func TestDeploymentsCreateRejectsInvalidInputsLocally(t *testing.T) {
	base := []string{"create", "--model", "my-model", "--deployment-name", "d", "--template", testTemplate}
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "missing template", args: []string{"create", "--model", "m", "--deployment-name", "d"}, wantErr: "template"},
		{name: "bad template", args: []string{"create", "--model", "m", "--deployment-name", "d", "--template", "x"},
			wantErr: "--template"},
		{name: "zero capacity", args: append(base, "--sku-capacity", "0"), wantErr: "--sku-capacity"},
		{name: "empty sku", args: append(base, "--sku", " "), wantErr: "--sku"},
		{name: "empty accelerator", args: append(base, "--accelerator", ""), wantErr: "--accelerator cannot be empty"},
		{name: "empty model version", args: append(base, "--model-version", ""), wantErr: "--model-version cannot be empty"},
		{name: "empty project endpoint", args: append(base, "--project-endpoint", ""), wantErr: "--project-endpoint cannot be empty"},
		{name: "bad output", args: append(base, "--output", "yaml"), wantErr: "unsupported output format"},
		{name: "positional argument", args: append(base, "extra"), wantErr: "unknown command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newDeploymentsCommand()
			cmd.SetArgs(tt.args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Execute() error = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}

func TestBuildManagedComputeDeployment(t *testing.T) {
	flags := baseCreateFlags()
	flags.SKUCapacity = 2

	got := buildManagedComputeDeployment(testModelID, flags)
	if *got.Properties.Model != testModelID || *got.Properties.DeploymentTemplate != testTemplate {
		t.Errorf("model or template not mapped: %+v", got.Properties)
	}
	if *got.Properties.AcceleratorType != "A100_80GB" {
		t.Errorf("accelerator = %v", got.Properties.AcceleratorType)
	}
	if *got.SKU.Name != defaultDeploymentSKU || *got.SKU.Capacity != 2 {
		t.Errorf("sku = %s x %d", *got.SKU.Name, *got.SKU.Capacity)
	}

	flags.Accelerator = ""
	if got := buildManagedComputeDeployment(testModelID, flags); got.Properties.AcceleratorType != nil {
		t.Errorf("accelerator should be omitted when not supplied, got %q", *got.Properties.AcceleratorType)
	}
}

func TestRunDeploymentsCreateUsesLatestModelVersion(t *testing.T) {
	api := &stubDeployments{}
	var out bytes.Buffer

	err := runDeploymentsCreate(t.Context(), &out, io.Discard, api, newStubModels(), testAccountEndpoint, baseCreateFlags())
	if err != nil {
		t.Fatalf("runDeploymentsCreate() error = %v", err)
	}
	if len(api.created) != 1 {
		t.Fatalf("created %d deployments, want 1", len(api.created))
	}
	if got := *api.created[0].Properties.Model; got != testModelID {
		t.Errorf("deployed model %q, want the latest version %q", got, testModelID)
	}
	wantEndpoint := testAccountEndpoint + "/managed-deployments/my-deployment/chat/completions"
	if !strings.Contains(out.String(), wantEndpoint) {
		t.Errorf("output does not show the endpoint %q:\n%s", wantEndpoint, out.String())
	}
}

func TestRunDeploymentsCreateExplicitVersionJSON(t *testing.T) {
	api := &stubDeployments{}
	flags := baseCreateFlags()
	flags.ModelVersion = "1"
	flags.Output = "json"
	var out bytes.Buffer

	if err := runDeploymentsCreate(t.Context(), &out, io.Discard, api, newStubModels(), testAccountEndpoint, flags); err != nil {
		t.Fatalf("runDeploymentsCreate() error = %v", err)
	}

	var view models.Deployment
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("output is not a single JSON document: %v\n%s", err, out.String())
	}
	if view.Name != "my-deployment" || !strings.HasSuffix(view.Model, "/versions/1") || view.ProvisioningState != "Succeeded" {
		t.Errorf("unexpected JSON view: %+v", view)
	}
	if view.DeploymentTemplate != testTemplate || view.AcceleratorType != "A100_80GB" || view.Capacity != 1 {
		t.Errorf("JSON view does not echo the request: %+v", view)
	}
}

func TestRunDeploymentsCreateRefusesExistingDeployment(t *testing.T) {
	api := &stubDeployments{existing: map[string]*armcognitiveservices.ManagedComputeDeployment{
		"my-deployment": {Name: new("my-deployment")},
	}}

	err := runDeploymentsCreate(t.Context(), io.Discard, io.Discard, api, newStubModels(), testAccountEndpoint, baseCreateFlags())
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("runDeploymentsCreate() error = %v, want an already exists error", err)
	}
	if len(api.created) != 0 {
		t.Error("an existing deployment must not be overwritten")
	}
}

func TestRunDeploymentsCreateStopsOnLookupError(t *testing.T) {
	api := &stubDeployments{getErr: errors.New("forbidden")}

	err := runDeploymentsCreate(t.Context(), io.Discard, io.Discard, api, newStubModels(), testAccountEndpoint, baseCreateFlags())
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("runDeploymentsCreate() error = %v, want the lookup error", err)
	}
	if len(api.created) != 0 {
		t.Error("must not create when the existence check fails")
	}
}

func TestRunDeploymentsCreateUnknownModel(t *testing.T) {
	api := &stubDeployments{}
	flags := baseCreateFlags()
	flags.Model = "missing-model"

	err := runDeploymentsCreate(t.Context(), io.Discard, io.Discard, api, newStubModels(), testAccountEndpoint, flags)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("runDeploymentsCreate() error = %v, want model not found", err)
	}
	if len(api.created) != 0 {
		t.Error("must not create a deployment for an unknown model")
	}
}

func TestRunDeploymentsCreateModelWithoutID(t *testing.T) {
	lookup := &stubModels{versions: []models.CustomModel{{Name: "my-model", Version: "1"}}}

	err := runDeploymentsCreate(t.Context(), io.Discard, io.Discard, &stubDeployments{}, lookup, testAccountEndpoint, baseCreateFlags())
	if err == nil || !strings.Contains(err.Error(), "no asset ID") {
		t.Fatalf("runDeploymentsCreate() error = %v, want a missing ID error", err)
	}
}

func TestRunDeploymentsCreateReportsFailedProvisioning(t *testing.T) {
	api := &stubDeployments{createState: armcognitiveservices.ProvisioningStateFailed, createMsg: "no capacity for A100_80GB"}

	err := runDeploymentsCreate(t.Context(), io.Discard, io.Discard, api, newStubModels(), testAccountEndpoint, baseCreateFlags())
	if err == nil || !strings.Contains(err.Error(), "Failed") || !strings.Contains(err.Error(), "no capacity") {
		t.Fatalf("runDeploymentsCreate() error = %v, want the failed state and message", err)
	}
}

func TestToDeploymentView(t *testing.T) {
	d := &armcognitiveservices.ManagedComputeDeployment{
		Name: new("d1"),
		ID:   new("/subscriptions/x/resourceGroups/y/providers/Microsoft.CognitiveServices/accounts/z/managedComputeDeployments/d1"),
		SKU:  &armcognitiveservices.SKU{Name: new(defaultDeploymentSKU), Capacity: to.Ptr[int32](3)},
		Properties: &armcognitiveservices.ManagedComputeDeploymentProperties{
			Model:               new(testModelID),
			DeploymentTemplate:  new(testTemplate),
			AcceleratorType:     new("H100_80GB"),
			ProvisioningState:   to.Ptr(armcognitiveservices.ProvisioningStateCreating),
			ProvisioningDetails: &armcognitiveservices.ManagedComputeDeploymentProvisioningDetails{Message: new("allocating")},
			Routes: &armcognitiveservices.ManagedComputeDeploymentRoutes{
				ChatCompletionsScoringPath: new("managed-deployments/d1/chat/completions"),
				MessagesAPIScoringPath:     new("/managed-deployments/d1/messages"),
			},
		},
	}

	got := toDeploymentView(d, testAccountEndpoint)
	want := models.Deployment{
		Name:                "d1",
		Model:               testModelID,
		DeploymentTemplate:  testTemplate,
		AcceleratorType:     "H100_80GB",
		SKU:                 defaultDeploymentSKU,
		Capacity:            3,
		ProvisioningState:   "Creating",
		StatusMessage:       "allocating",
		Endpoint:            testAccountEndpoint + "/managed-deployments/d1/chat/completions",
		ChatCompletionsPath: "managed-deployments/d1/chat/completions",
		MessagesPath:        "/managed-deployments/d1/messages",
		ID:                  *d.ID,
	}
	if got != want {
		t.Errorf("toDeploymentView() =\n%+v\nwant\n%+v", got, want)
	}

	// A deployment with no properties must not panic.
	if v := toDeploymentView(&armcognitiveservices.ManagedComputeDeployment{Name: new("bare")}, testAccountEndpoint); v.Name != "bare" {
		t.Errorf("bare deployment view = %+v", v)
	}
}

func TestInferenceEndpoint(t *testing.T) {
	tests := []struct {
		name, account, path, want string
	}{
		{name: "relative route", account: testAccountEndpoint, path: "/managed-deployments/d/chat/completions",
			want: testAccountEndpoint + "/managed-deployments/d/chat/completions"},
		{name: "no route falls back to OpenAI-compatible endpoint", account: testAccountEndpoint,
			want: testAccountEndpoint + "/openai/v1/chat/completions"},
		{name: "no account endpoint", path: "/x", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := inferenceEndpoint(tt.account, tt.path); got != tt.want {
				t.Errorf("inferenceEndpoint() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAccountEndpointFromProjectEndpoint(t *testing.T) {
	tests := []struct {
		name, input, want string
		wantErr           bool
	}{
		{name: "project endpoint", input: "https://example-account.services.ai.azure.com/api/projects/p", want: testAccountEndpoint},
		{name: "http rejected", input: "http://example-account.services.ai.azure.com/api/projects/p", wantErr: true},
		{name: "no host", input: "https:///api/projects/p", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := accountEndpointFromProjectEndpoint(tt.input)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("accountEndpointFromProjectEndpoint(%q) = %q, %v", tt.input, got, err)
			}
		})
	}
}

func TestAccountMatchesHost(t *testing.T) {
	const host = "example-subdomain.services.ai.azure.com"
	tests := []struct {
		name    string
		account *armcognitiveservices.Account
		want    bool
	}{
		{name: "custom subdomain differs from account name", want: true, account: &armcognitiveservices.Account{
			Name:       new("example-account"),
			Properties: &armcognitiveservices.AccountProperties{CustomSubDomainName: new("Example-Subdomain")},
		}},
		{name: "endpoints map contains the host", want: true, account: &armcognitiveservices.Account{
			Name: new("example-account"),
			Properties: &armcognitiveservices.AccountProperties{Endpoints: map[string]*string{
				"AI Foundry API": new("https://example-subdomain.services.ai.azure.com/"),
			}},
		}},
		{name: "account named like the host label but with another subdomain", account: &armcognitiveservices.Account{
			Name:       new("example-subdomain"),
			Properties: &armcognitiveservices.AccountProperties{CustomSubDomainName: new("something-else")},
		}},
		{name: "account name fallback without endpoint metadata", want: true,
			account: &armcognitiveservices.Account{Name: new("example-subdomain")}},
		{name: "unrelated account", account: &armcognitiveservices.Account{
			Name: new("other"),
			Properties: &armcognitiveservices.AccountProperties{
				Endpoint:            new("https://other.cognitiveservices.azure.com/"),
				CustomSubDomainName: new("other"),
			},
		}},
		{name: "nil account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := accountMatchesHost(tt.account, host); got != tt.want {
				t.Errorf("accountMatchesHost() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunDeploymentsList(t *testing.T) {
	api := &stubDeployments{existing: map[string]*armcognitiveservices.ManagedComputeDeployment{
		"d1": {
			Name: new("d1"),
			SKU:  &armcognitiveservices.SKU{Name: new(defaultDeploymentSKU), Capacity: to.Ptr[int32](1)},
			Properties: &armcognitiveservices.ManagedComputeDeploymentProperties{
				Model:             new(testModelID),
				AcceleratorType:   new("A100_80GB"),
				ProvisioningState: to.Ptr(armcognitiveservices.ProvisioningStateSucceeded),
			},
		},
	}}

	var table bytes.Buffer
	if err := runDeploymentsList(t.Context(), &table, api, testAccountEndpoint, &deploymentsListFlags{Output: "table"}); err != nil {
		t.Fatalf("runDeploymentsList(table) error = %v", err)
	}
	for _, want := range []string{"Name", "d1", "A100_80GB", "Succeeded", "1 deployment(s) found"} {
		if !strings.Contains(table.String(), want) {
			t.Errorf("table output missing %q:\n%s", want, table.String())
		}
	}

	var js bytes.Buffer
	if err := runDeploymentsList(t.Context(), &js, api, testAccountEndpoint, &deploymentsListFlags{Output: "json"}); err != nil {
		t.Fatalf("runDeploymentsList(json) error = %v", err)
	}
	var views []models.Deployment
	if err := json.Unmarshal(js.Bytes(), &views); err != nil {
		t.Fatalf("json output does not parse: %v\n%s", err, js.String())
	}
	if len(views) != 1 || views[0].Endpoint != testAccountEndpoint+"/openai/v1/chat/completions" {
		t.Errorf("unexpected JSON list: %+v", views)
	}
}

func TestRunDeploymentsShowNotFound(t *testing.T) {
	err := runDeploymentsShow(t.Context(), io.Discard, &stubDeployments{}, testAccountEndpoint,
		&deploymentsShowFlags{DeploymentName: "missing", Output: "table"})
	if !errors.Is(err, client.ErrDeploymentNotFound) {
		t.Errorf("runDeploymentsShow() error = %v, want ErrDeploymentNotFound", err)
	}
}

func TestDeploymentsDeleteRequiresForceWithoutPrompts(t *testing.T) {
	previous := rootFlags.NoPrompt
	rootFlags.NoPrompt = true
	t.Cleanup(func() { rootFlags.NoPrompt = previous })

	cmd := newDeploymentsCommand()
	cmd.SetArgs([]string{"delete", "--deployment-name", "my-deployment"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("Execute() error = %v, want a --force requirement", err)
	}
}

func TestDeploymentsDeleteHonorsHostNoPrompt(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "true")

	cmd := newDeploymentsCommand()
	cmd.SetArgs([]string{"delete", "--deployment-name", "my-deployment"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("Execute() error = %v, want a --force requirement", err)
	}
}

func testScope() *deploymentScope {
	return &deploymentScope{
		SubscriptionID: "00000000-0000-0000-0000-000000000000",
		ResourceGroup:  "rg-example",
		AccountName:    "example-account",
	}
}

func TestRunDeploymentsDeleteCancelledByConfirmation(t *testing.T) {
	api := &stubDeployments{}
	var out bytes.Buffer

	err := runDeploymentsDelete(t.Context(), strings.NewReader("something-else\n"), &out, io.Discard, api, testScope(),
		&deploymentsDeleteFlags{DeploymentName: "my-deployment"})
	if err != nil {
		t.Fatalf("runDeploymentsDelete() error = %v", err)
	}
	if len(api.deleted) != 0 || !strings.Contains(out.String(), "Deletion cancelled") {
		t.Errorf("expected cancellation without deleting; deleted=%v output:\n%s", api.deleted, out.String())
	}
	for _, want := range []string{"example-account", "rg-example", "00000000-0000-0000-0000-000000000000"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("confirmation prompt does not show %q:\n%s", want, out.String())
		}
	}
}

func TestConfirmDeploymentDelete(t *testing.T) {
	ok, err := confirmDeploymentDelete(strings.NewReader("my-deployment\n"), io.Discard, "my-deployment", testScope())
	if err != nil || !ok {
		t.Errorf("matching name: ok=%v err=%v", ok, err)
	}
	ok, err = confirmDeploymentDelete(strings.NewReader(""), io.Discard, "my-deployment", nil)
	if err != nil || ok {
		t.Errorf("empty input: ok=%v err=%v", ok, err)
	}
}

func TestRunDeploymentsDelete(t *testing.T) {
	api := &stubDeployments{}
	var out bytes.Buffer

	err := runDeploymentsDelete(t.Context(), strings.NewReader("d1\n"), &out, io.Discard, api, testScope(),
		&deploymentsDeleteFlags{DeploymentName: "d1"})
	if err != nil {
		t.Fatalf("runDeploymentsDelete() error = %v", err)
	}
	if len(api.deleted) != 1 || api.deleted[0] != "d1" || !strings.Contains(out.String(), "deleted") {
		t.Errorf("deleted=%v output=%q", api.deleted, out.String())
	}

	// --force skips the prompt; input is not read.
	api = &stubDeployments{deleteErr: fmt.Errorf("%w: 'd2'", client.ErrDeploymentNotFound)}
	err = runDeploymentsDelete(t.Context(), strings.NewReader(""), io.Discard, io.Discard, api, testScope(),
		&deploymentsDeleteFlags{DeploymentName: "d2", Force: true})
	if !errors.Is(err, client.ErrDeploymentNotFound) {
		t.Errorf("runDeploymentsDelete() error = %v, want ErrDeploymentNotFound", err)
	}
}

func TestReportErrorWritesDeploymentsErrorsToStderr(t *testing.T) {
	root := NewRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)

	for _, path := range [][]string{{"deployments", "create"}, {"deployments", "list"}, {"deployments", "show"}} {
		command, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("Find(%v) error = %v", path, err)
		}
		stdout.Reset()
		stderr.Reset()

		ReportError(command, errors.New("boom"))
		if stdout.Len() != 0 {
			t.Errorf("%v: error written to stdout: %q", path, stdout.String())
		}
		if !strings.Contains(stderr.String(), "Error: boom") {
			t.Errorf("%v: error not written to stderr: %q", path, stderr.String())
		}
	}
}

func TestAccountMatchesHostRejectsNonFoundryDomains(t *testing.T) {
	bySubdomain := &armcognitiveservices.Account{
		Name: new("contoso"),
		Properties: &armcognitiveservices.AccountProperties{
			Endpoint:            new("https://contoso.cognitiveservices.azure.com/"),
			CustomSubDomainName: new("contoso"),
		},
	}
	byName := &armcognitiveservices.Account{Name: new("contoso")}
	for _, host := range []string{"contoso.attacker.example", "contoso.services.ai.azure.com.attacker.example"} {
		if accountMatchesHost(bySubdomain, host) || accountMatchesHost(byName, host) {
			t.Errorf("accountMatchesHost() accepted %q", host)
		}
	}
	for _, host := range []string{"contoso.services.ai.azure.com", "contoso.openai.azure.com"} {
		if !accountMatchesHost(bySubdomain, host) || !accountMatchesHost(byName, host) {
			t.Errorf("accountMatchesHost() rejected %q", host)
		}
	}
}

func TestProjectEndpointOnNonFoundryHostIsRejected(t *testing.T) {
	if _, err := accountEndpointFromProjectEndpoint("https://attacker.example/api/projects/p"); err == nil {
		t.Error("accountEndpointFromProjectEndpoint() accepted a non-Foundry host")
	}
	got, err := accountEndpointFromProjectEndpoint("https://example.services.ai.azure.com/api/projects/p")
	if err != nil || got != "https://example.services.ai.azure.com" {
		t.Errorf("accountEndpointFromProjectEndpoint() = %q, %v", got, err)
	}
}

func TestSelectedEnvironmentNamePrefersAzdEnvironment(t *testing.T) {
	t.Setenv("AZD_ENVIRONMENT", "staging")
	// With AZD_ENVIRONMENT set, the default environment is never consulted, so no client is needed.
	if got := selectedEnvironmentName(t.Context(), nil); got != "staging" {
		t.Errorf("selectedEnvironmentName() = %q, want %q", got, "staging")
	}
}

func TestPickAccountRequiresOneVerifiedMatch(t *testing.T) {
	named := &armcognitiveservices.Account{ID: new("/subscriptions/s/resourceGroups/rg-a/providers/Microsoft.CognitiveServices/accounts/contoso"),
		Name: new("contoso")}
	real := &armcognitiveservices.Account{ID: new("/subscriptions/s/resourceGroups/rg-b/providers/Microsoft.CognitiveServices/accounts/prod"),
		Name: new("prod"), Properties: &armcognitiveservices.AccountProperties{CustomSubDomainName: new("contoso")}}
	const host = "contoso.services.ai.azure.com"
	if got := accountHostMatch(named, host); got != hostMatchNameOnly {
		t.Fatalf("accountHostMatch(named) = %v, want name-only", got)
	}
	if got := accountHostMatch(real, host); got != hostMatchVerified {
		t.Fatalf("accountHostMatch(real) = %v, want verified", got)
	}

	got, err := pickAccount([]*armcognitiveservices.Account{real}, host, "s")
	if err != nil || got != real {
		t.Errorf("pickAccount() = %v, %v, want the verified account", got, err)
	}
	if _, err := pickAccount([]*armcognitiveservices.Account{real, real}, host, "s"); err == nil {
		t.Error("pickAccount() accepted two verified candidates")
	}
	if _, err := pickAccount(nil, host, "s"); err == nil {
		t.Error("pickAccount() accepted a lone name-only candidate without verification")
	}
}

func TestSavedEndpointConflicts(t *testing.T) {
	tests := []struct {
		explicit, saved string
		want            bool
	}{
		{"", "sub-a", false},
		{"sub-a", "", false},
		{"sub-a", "SUB-A", false},
		{"sub-b", "sub-a", true},
	}
	for _, tt := range tests {
		if got := savedEndpointConflicts(tt.explicit, tt.saved); got != tt.want {
			t.Errorf("savedEndpointConflicts(%q, %q) = %v, want %v", tt.explicit, tt.saved, got, tt.want)
		}
	}
}

type fakeModelLookup struct{ list []models.CustomModel }

func (f fakeModelLookup) ListModels(context.Context, ...client.ListModelsOption) (*models.ListModelsResponse, error) {
	return &models.ListModelsResponse{Value: f.list}, nil
}

func (f fakeModelLookup) GetModel(_ context.Context, name, version string) (*models.CustomModel, error) {
	return &models.CustomModel{Name: name, Version: version}, nil
}

func TestResolveCustomModelLatestVersion(t *testing.T) {
	m := func(v string) models.CustomModel { return models.CustomModel{Name: "m", Version: v} }
	tests := []struct {
		name    string
		list    []models.CustomModel
		want    string
		wantErr bool
	}{
		{name: "integers pick the highest", list: []models.CustomModel{m("2"), m("10"), m("1")}, want: "10"},
		{name: "single string version", list: []models.CustomModel{m("1.0")}, want: "1.0"},
		{name: "string versions need an explicit choice", list: []models.CustomModel{m("2.0"), m("1.0")}, wantErr: true},
		{name: "mixed versions need an explicit choice", list: []models.CustomModel{m("1"), m("beta")}, wantErr: true},
		{name: "missing model", list: []models.CustomModel{{Name: "other", Version: "1"}}, wantErr: true},
		{name: "numeric tie in list order 1, 01", list: []models.CustomModel{m("1"), m("01")}, wantErr: true},
		{name: "numeric tie in list order 01, 1", list: []models.CustomModel{m("01"), m("1")}, wantErr: true},
		{name: "tie below the highest is fine", list: []models.CustomModel{m("1"), m("01"), m("2")}, want: "2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveCustomModel(t.Context(), fakeModelLookup{list: tt.list}, "m", "", "--version")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveCustomModel() = %v, want an error", got.Version)
				}
				if strings.Contains(err.Error(), "version") && !strings.Contains(err.Error(), "pass --version") {
					t.Errorf("error %q does not name the caller's --version flag", err)
				}
				return
			}
			if err != nil || got.Version != tt.want {
				t.Fatalf("resolveCustomModel() = %v, %v, want version %q", got, err, tt.want)
			}
		})
	}
}

func TestProjectEndpointParseErrorDoesNotEchoURL(t *testing.T) {
	const secret = "sig=super-secret"
	_, err := accountEndpointFromProjectEndpoint("https://example.services.ai.azure.com/%zz?" + secret)
	if err == nil {
		t.Fatal("accountEndpointFromProjectEndpoint() error = nil, want an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error discloses the query: %v", err)
	}
}

func TestResolveDeploymentScopeDoesNotEchoMalformedEndpoint(t *testing.T) {
	const secret = "sig=super-secret"
	flags := &customFlags{projectEndpoint: "https://example.services.ai.azure.com/api/projects/p/%zz?" + secret}
	_, _, err := resolveDeploymentScope(t.Context(), flags)
	if err == nil {
		t.Fatal("resolveDeploymentScope() error = nil, want an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error discloses the query: %v", err)
	}
}

func TestInvalidTemplateErrorDoesNotEchoValue(t *testing.T) {
	const secret = "sig=super-secret"
	err := validateDeploymentTemplate("https://storage.example/template?" + secret)
	if err == nil {
		t.Fatal("validateDeploymentTemplate() error = nil, want an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error discloses the template value: %v", err)
	}
}
