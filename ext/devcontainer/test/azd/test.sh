#!/bin/bash

set -e

export AZURE_DEV_COLLECT_TELEMETRY=no

# Optional: Import test library
source dev-container-features-test-lib

# Definition specific tests
check "version" azd version

# Report result
reportResults
