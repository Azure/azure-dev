// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package lifecycle

import (
	"context"
	"errors"

	"azurespringboot/internal/deploy"
	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type resolvedService struct {
	service  *azdext.ServiceConfig
	mode     springmodel.DatabaseType
	database springmodel.ResolvedDatabase
}

// EnvironmentStore returns the azd environment store configured on the Runtime.
func (r *Runtime) EnvironmentStore() springmodel.EnvironmentStore {
	return r.environments
}

func (r *Runtime) verifyAutomaticNetwork(ctx context.Context) error {
	binding, present := ctx.Value(deploy.DeploymentBindingKey{}).(*deploy.DeploymentBinding)
	if !present || binding.Values[springmodel.PostgresServerIDEnv] == "" {
		return nil
	}
	if r.prepareNetwork == nil {
		return errors.New("automatic database network verification is unavailable")
	}
	return r.prepareNetwork(ctx, binding)
}
