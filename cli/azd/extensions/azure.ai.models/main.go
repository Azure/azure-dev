// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.
package main

import (
	"context"
	"fmt"
	"os"

	"azure.ai.models/internal/cmd"
	"github.com/fatih/color"
)

func init() {
	forceColorVal, has := os.LookupEnv("FORCE_COLOR")
	if has && forceColorVal == "1" {
		color.NoColor = false
	}
}

func main() {
	ctx := context.Background()
	rootCmd := cmd.NewRootCommand()

	if command, err := rootCmd.ExecuteContextC(ctx); err != nil {
		if code, ok := cmd.ValidationExitCode(err); ok {
			os.Exit(code)
		}
		if command != nil && command.Name() == "validate" {
			fmt.Fprintf(command.ErrOrStderr(), "Error: %v\n", err)
		} else {
			color.Red("Error: %v", err)
		}
		os.Exit(1)
	}
}
