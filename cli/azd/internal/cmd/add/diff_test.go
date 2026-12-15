// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package add

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
)

func TestDiffBlocksShowsCompleteYAMLLines(t *testing.T) {
	t.Parallel()
	oldM := map[string]*project.ResourceConfig{
		"keep":    {Name: "keep", Type: project.ResourceTypeDbRedis},
		"changed": {Type: project.ResourceTypeDbPostgres, Uses: []string{"web"}},
		"removed": {Name: "removed", Type: project.ResourceTypeKeyVault},
	}
	newM := map[string]*project.ResourceConfig{
		"keep":    {Name: "keep", Type: project.ResourceTypeDbRedis},
		"changed": {Type: project.ResourceTypeDbMongo, Uses: []string{"web"}},
		"added":   {Name: "added", Type: project.ResourceTypeKeyVault},
	}
	s, err := DiffBlocks(oldM, newM)
	require.NoError(t, err)
	assert.Contains(t, s, output.WithSuccessFormat("+  added:\n"))
	assert.Contains(t, s, "   changed:\n")
	assert.Contains(t, s, output.WithErrorFormat("-      type: db.postgres\n"))
	assert.Contains(t, s, output.WithSuccessFormat("+      type: db.mongo\n"))
	assert.Contains(t, s, "       uses:\n")
	assert.NotContains(t, s, "keep:")
	assert.NotContains(t, s, "removed:")
}
