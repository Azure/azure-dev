// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdcontext

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/azure/azure-dev/cli/azd/internal/names"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
)

const ProjectFileName = "azure.yaml"
const EnvironmentDirectoryName = ".azure"
const DotEnvFileName = ".env"
const ConfigFileName = "config.json"
const ConfigFileVersion = 1

// ProjectFileNames lists all valid project file names, in order of preference
var ProjectFileNames = []string{"azure.yaml", "azure.yml"}

type AzdContext struct {
	projectDirectory string
	projectFilePath  string
}

func (c *AzdContext) ProjectDirectory() string {
	return c.projectDirectory
}

func (c *AzdContext) SetProjectDirectory(dir string) {
	c.projectDirectory = dir
}

// ProjectPath returns the path to the project file. If the context was created by searching
// for a project file, returns the actual file that was found. Otherwise, returns the default
// project file name joined with the project directory (useful when creating new projects).
func (c *AzdContext) ProjectPath() string {
	if c.projectFilePath != "" {
		return c.projectFilePath
	}
	return filepath.Join(c.ProjectDirectory(), ProjectFileName)
}

func (c *AzdContext) EnvironmentDirectory() string {
	return filepath.Join(c.ProjectDirectory(), EnvironmentDirectoryName)
}

// ProjectName returns a suitable project name from the given project directory.
func ProjectName(projectDirectory string) string {
	return names.LabelName(filepath.Base(projectDirectory))
}

// EnvironmentRoot returns a canonical path contained within the project's environment directory.
// Missing directories are allowed, but environment directories cannot be filesystem links.
func (c *AzdContext) EnvironmentRoot(name string) (string, error) {
	if !IsValidEnvironmentName(name) {
		return "", InvalidEnvironmentNameError(name)
	}
	base, err := c.EnvironmentDirectoryPath()
	if err != nil {
		return "", err
	}
	return resolveEnvironmentChild(base, name, true)
}

// EnvironmentDirectoryPath returns the canonical environment directory, rejecting filesystem links at .azure.
func (c *AzdContext) EnvironmentDirectoryPath() (string, error) {
	projectRoot, err := resolveExistingPath(c.ProjectDirectory())
	if err != nil {
		return "", fmt.Errorf("resolving project directory: %w", err)
	}
	return resolveEnvironmentChild(projectRoot, EnvironmentDirectoryName, true)
}

// ProjectDotEnvPath returns the canonical path to the project-root
// .env file, rejecting filesystem links and non-regular files.
func (c *AzdContext) ProjectDotEnvPath() (string, error) {
	if c == nil || c.ProjectDirectory() == "" {
		return "", fmt.Errorf("resolving project directory: %w", ErrNoProject)
	}
	projectRoot, err := resolveExistingPath(c.ProjectDirectory())
	if err != nil {
		return "", fmt.Errorf("resolving project directory: %w", err)
	}
	return resolveEnvironmentChild(projectRoot, DotEnvFileName, false)
}

// EnvironmentFilePath returns a contained path to a file in an environment, rejecting filesystem links.
func (c *AzdContext) EnvironmentFilePath(name, fileName string) (string, error) {
	root, err := c.EnvironmentRoot(name)
	if err != nil {
		return "", err
	}
	return resolveEnvironmentChild(root, fileName, false)
}

// ProjectStateFilePath returns a contained path to a file directly in .azure, rejecting filesystem links.
func (c *AzdContext) ProjectStateFilePath(fileName string) (string, error) {
	base, err := c.EnvironmentDirectoryPath()
	if err != nil {
		return "", err
	}
	return resolveEnvironmentChild(base, fileName, false)
}

func (c *AzdContext) GetEnvironmentWorkDirectory(name string) (string, error) {
	root, err := c.EnvironmentRoot(name)
	if err != nil {
		return "", err
	}
	return resolveEnvironmentChild(root, "wd", true)
}

// GetDefaultEnvironmentName returns the name of the default environment. Returns
// an empty string if a default environment has not been set.
func (c *AzdContext) GetDefaultEnvironmentName() (string, error) {
	config, err := c.readConfig()
	if err != nil {
		return "", err
	}

	if config.DefaultEnvironment != "" && !IsValidEnvironmentName(config.DefaultEnvironment) {
		return "", fmt.Errorf("reading default environment: %w", InvalidEnvironmentNameError(config.DefaultEnvironment))
	}

	return config.DefaultEnvironment, nil
}

// ProjectState represents the state of the project.
type ProjectState struct {
	DefaultEnvironment string
}

// SetProjectState persists the state of the project to the file system, like the default environment.
func (c *AzdContext) SetProjectState(state ProjectState) error {
	if state.DefaultEnvironment != "" && !IsValidEnvironmentName(state.DefaultEnvironment) {
		return InvalidEnvironmentNameError(state.DefaultEnvironment)
	}

	path, err := c.ProjectStateFilePath(ConfigFileName)
	if err != nil {
		return err
	}
	ignorePath, err := c.ProjectStateFilePath(".gitignore")
	if err != nil {
		return err
	}
	config, err := c.readConfig()
	if err != nil {
		return err
	}
	config.Version = ConfigFileVersion
	config.DefaultEnvironment = state.DefaultEnvironment

	if err := writeConfig(path, config); err != nil {
		return err
	}

	// make sure to ignore the environment directory
	return os.WriteFile(ignorePath, []byte("# .azure is not intended to be committed\n*"), osutil.PermissionFile)
}

// GetCopilotSession returns the in-progress Copilot session, if any.
func (c *AzdContext) GetCopilotSession() (*CopilotSession, error) {
	config, err := c.readConfig()
	if err != nil {
		return nil, err
	}
	return config.CopilotSession, nil
}

// SetCopilotSession saves a Copilot session ID for resume support.
func (c *AzdContext) SetCopilotSession(session *CopilotSession) error {
	path, err := c.ProjectStateFilePath(ConfigFileName)
	if err != nil {
		return err
	}
	config, err := c.readConfig()
	if err != nil {
		return err
	}
	config.Version = ConfigFileVersion
	config.CopilotSession = session

	return writeConfig(path, config)
}

// ClearCopilotSession removes the saved Copilot session.
func (c *AzdContext) ClearCopilotSession() error {
	return c.SetCopilotSession(nil)
}

// readConfig reads the current config file, returning an empty config if it doesn't exist.
func (c *AzdContext) readConfig() (configFile, error) {
	path, err := c.ProjectStateFilePath(ConfigFileName)
	if err != nil {
		return configFile{}, err
	}
	file, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return configFile{Version: ConfigFileVersion}, nil
	case err != nil:
		return configFile{}, fmt.Errorf("reading config file: %w", err)
	}

	var config configFile
	if err := json.Unmarshal(file, &config); err != nil {
		// Repairing the file by overwriting it would silently discard the recorded default
		// environment, so surface the failure with the path needed to recover manually.
		return configFile{}, fmt.Errorf(
			"deserializing config file: %w; delete %q to reset the project state", err, path)
	}

	return config, nil
}

// Creates context with project directory set to the desired directory.
func NewAzdContextWithDirectory(projectDirectory string) *AzdContext {
	return &AzdContext{
		projectDirectory: projectDirectory,
	}
}

var (
	ErrNoProject = errors.New("no project exists; to create a new project, run `azd init`")
)

// Creates context with project directory set to the nearest project file found by calling NewAzdContextFromWd
// on the current working directory.
func NewAzdContext() (*AzdContext, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed to get the current directory: %w", err)
	}

	return NewAzdContextFromWd(wd)
}

// Creates context with project directory set to the nearest project file found.
//
// The project file is first searched for in the working directory, if not found, the parent directory is searched
// recursively up to root. If no project file is found, errNoProject is returned.
func NewAzdContextFromWd(wd string) (*AzdContext, error) {
	// Walk up from the wd to the root, looking for a project file. If we find one, that's
	// the root project directory.
	searchDir, err := filepath.Abs(wd)
	if err != nil {
		return nil, fmt.Errorf("resolving path: %w", err)
	}

	var foundProjectFilePath string
	for {
		// Try all valid project file names in order of preference
		for _, fileName := range ProjectFileNames {
			projectFilePath := filepath.Join(searchDir, fileName)
			stat, err := os.Stat(projectFilePath)
			if os.IsNotExist(err) || (err == nil && stat.IsDir()) {
				// File doesn't exist or is a directory, try next file name
				continue
			} else if err == nil {
				// We found a valid project file
				foundProjectFilePath = projectFilePath
				break
			} else {
				// An unexpected error occurred
				return nil, fmt.Errorf("searching for project file: %w", err)
			}
		}

		if foundProjectFilePath != "" {
			// We found our project file, and searchDir is the directory that contains it.
			break
		}

		// No project file found in this directory, move up to parent
		parent := filepath.Dir(searchDir)
		if parent == searchDir {
			return nil, ErrNoProject
		}
		searchDir = parent
	}

	return &AzdContext{
		projectDirectory: searchDir,
		projectFilePath:  foundProjectFilePath,
	}, nil
}

type configFile struct {
	Version            int             `json:"version"`
	DefaultEnvironment string          `json:"defaultEnvironment,omitempty"`
	CopilotSession     *CopilotSession `json:"copilotSession,omitempty"`
}

// CopilotSession tracks an in-progress Copilot agent session for resume support.
type CopilotSession struct {
	SessionID string `json:"sessionId"`
	Command   string `json:"command"`
	StartedAt string `json:"startedAt"`
}

func writeConfig(path string, config configFile) error {
	bytes, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("serializing config file: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), osutil.PermissionDirectory); err != nil {
		return fmt.Errorf("creating environment root: %w", err)
	}

	if err := os.WriteFile(path, bytes, osutil.PermissionFile); err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}

	return nil
}
