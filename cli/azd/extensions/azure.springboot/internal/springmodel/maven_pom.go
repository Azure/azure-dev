// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
)

const (
	maxMavenParentDepth = 16
	maxMavenReactorMods = 512
	maxMavenPropDepth   = 32
)

type rawMavenPOM struct {
	ModelVersion         string               `xml:"modelVersion"`
	Parent               *rawMavenParent      `xml:"parent"`
	GroupID              string               `xml:"groupId"`
	ArtifactID           string               `xml:"artifactId"`
	Version              string               `xml:"version"`
	Packaging            string               `xml:"packaging"`
	Name                 string               `xml:"name"`
	Properties           rawMavenProperties   `xml:"properties"`
	Modules              []string             `xml:"modules>module"`
	DependencyManagement []rawMavenDependency `xml:"dependencyManagement>dependencies>dependency"`
	Dependencies         []rawMavenDependency `xml:"dependencies>dependency"`
	Build                *rawMavenBuild       `xml:"build"`
	Profiles             []rawMavenProfile    `xml:"profiles>profile"`
}

type rawMavenParent struct {
	GroupID      string  `xml:"groupId"`
	ArtifactID   string  `xml:"artifactId"`
	Version      string  `xml:"version"`
	RelativePath *string `xml:"relativePath"`
}

type rawMavenProperties map[string]string

func (p *rawMavenProperties) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	result := make(map[string]string)
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch elem := tok.(type) {
		case xml.StartElement:
			var val string
			if err := d.DecodeElement(&val, &elem); err != nil {
				return err
			}
			result[elem.Name.Local] = strings.TrimSpace(val)
		case xml.EndElement:
			if elem.Name == start.Name {
				*p = result
				return nil
			}
		}
	}
	*p = result
	return nil
}

type rawMavenDependency struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
	Type       string `xml:"type"`
	Scope      string `xml:"scope"`
	Optional   string `xml:"optional"`
}

type rawMavenBuild struct {
	Plugins          []rawMavenPlugin `xml:"plugins>plugin"`
	PluginManagement []rawMavenPlugin `xml:"pluginManagement>plugins>plugin"`
}

type rawMavenPlugin struct {
	GroupID       string               `xml:"groupId"`
	ArtifactID    string               `xml:"artifactId"`
	Version       string               `xml:"version"`
	Configuration rawPluginConfig      `xml:"configuration"`
	Executions    []rawPluginExecution `xml:"executions>execution"`
}

type rawPluginConfig struct {
	Release    string `xml:"release"`
	Target     string `xml:"target"`
	Source     string `xml:"source"`
	Skip       string `xml:"skip"`
	MainClass  string `xml:"mainClass"`
	Classifier string `xml:"classifier"`
}

type rawPluginExecution struct {
	ID            string          `xml:"id"`
	Phase         string          `xml:"phase"`
	Goals         []string        `xml:"goals>goal"`
	Configuration rawPluginConfig `xml:"configuration"`
}

type rawMavenProfile struct {
	ID                   string                `xml:"id"`
	Activation           *rawProfileActivation `xml:"activation"`
	Properties           rawMavenProperties    `xml:"properties"`
	Modules              []string              `xml:"modules>module"`
	DependencyManagement []rawMavenDependency  `xml:"dependencyManagement>dependencies>dependency"`
	Dependencies         []rawMavenDependency  `xml:"dependencies>dependency"`
	Build                *rawMavenBuild        `xml:"build"`
}

type rawProfileActivation struct {
	ActiveByDefault bool                      `xml:"activeByDefault"`
	File            *rawProfileFileActivation `xml:"file"`
}

type rawProfileFileActivation struct {
	Exists  string `xml:"exists"`
	Missing string `xml:"missing"`
}

type loadedPOM struct {
	absPath string
	relPath string
	dir     string
	raw     *rawMavenPOM
}

type sourcedProperty struct {
	value      string
	sourceFile string
}

type sourcedPlugin struct {
	plugin     rawMavenPlugin
	sourceFile string
}

type effectiveMavenModule struct {
	modulePath string // repo-relative, /-normalized ("" or "." -> ".")
	moduleDir  string // absolute resolved directory
	pomRelPath string // repo-relative, /-normalized
	groupID    string
	artifactID string
	version    string
	name       string
	packaging  string
	hasModules bool

	properties       map[string]sourcedProperty
	depManagement    map[string]MavenDependency
	dependencies     []MavenDependency
	activePlugins    map[string]sourcedPlugin
	managedPlugins   map[string]sourcedPlugin
	springBootParent *sourcedExternalParent

	javaVersion       *DetectedJavaVersion
	springBootVersion *DetectedSpringBootVersion

	hasSpringBootPlugin     bool
	springBootPluginSkipped bool
	mainClass               string
	mainClassProvenance     Provenance
}

type sourcedExternalParent struct {
	groupID    string
	artifactID string
	version    string
	sourceFile string
}

type mavenReactor struct {
	resolvedRoot string
	cache        map[string]*loadedPOM
	diagnostics  []DetectionDiagnostic
}

func newMavenReactor(resolvedRoot string) *mavenReactor {
	return &mavenReactor{
		resolvedRoot: resolvedRoot,
		cache:        make(map[string]*loadedPOM),
	}
}

func (r *mavenReactor) relSlash(absPath string) string {
	rel, err := filepath.Rel(r.resolvedRoot, absPath)
	if err != nil {
		return filepath.ToSlash(absPath)
	}
	return filepath.ToSlash(rel)
}

func (r *mavenReactor) isContainedRegularFile(candidate string) (string, bool) {
	if !osutil.IsPathContained(r.resolvedRoot, candidate) {
		return "", false
	}
	// #nosec G703 -- candidate is verified contained within resolvedRoot before and after EvalSymlinks.
	info, err := os.Lstat(candidate)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	if !osutil.IsPathContained(r.resolvedRoot, resolved) {
		return "", false
	}
	return resolved, true
}

func (r *mavenReactor) isContainedDir(candidate string) (string, bool) {
	if !osutil.IsPathContained(r.resolvedRoot, candidate) {
		return "", false
	}
	// #nosec G703 -- candidate is verified contained within resolvedRoot before and after EvalSymlinks.
	info, err := os.Lstat(candidate)
	if err != nil {
		return "", false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, evalErr := filepath.EvalSymlinks(candidate)
		if evalErr != nil || !osutil.IsPathContained(r.resolvedRoot, resolved) {
			return "", false
		}
		dirInfo, statErr := os.Stat(resolved) //nolint:gosec // G703: resolved is verified contained within resolvedRoot
		if statErr != nil || !dirInfo.IsDir() {
			return "", false
		}
		return resolved, true
	}
	if !info.IsDir() {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !osutil.IsPathContained(r.resolvedRoot, resolved) {
		return "", false
	}
	return resolved, true
}

func (r *mavenReactor) loadPOM(absPOMPath string) (*loadedPOM, error) {
	resolved, ok := r.isContainedRegularFile(absPOMPath)
	if !ok {
		return nil, fmt.Errorf("pom.xml is not a contained regular file: %s", absPOMPath)
	}
	cacheKey := strings.ToLower(resolved)
	if cached, found := r.cache[cacheKey]; found {
		return cached, nil
	}
	// #nosec G304,G703 -- resolved path is verified as a regular file contained within resolvedRoot.
	file, err := os.Open(resolved)
	if err != nil {
		return nil, err
	}
	data, readErr := ReadConfigurationData(file)
	closeErr := file.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	var raw rawMavenPOM
	if err := xml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("invalid XML in %s: %w", r.relSlash(resolved), err)
	}
	loaded := &loadedPOM{
		absPath: resolved,
		relPath: r.relSlash(resolved),
		dir:     filepath.Dir(resolved),
		raw:     &raw,
	}
	r.cache[cacheKey] = loaded
	return loaded, nil
}

// walkModules recursively walks `<modules>` from rootPOM with symlink containment and cycle detection.
func (r *mavenReactor) walkModules(ctx context.Context, rootPOM *loadedPOM) ([]*loadedPOM, error) {
	var discovered []*loadedPOM
	visiting := make(map[string]bool)
	visited := make(map[string]bool)

	var visit func(pom *loadedPOM) error
	visit = func(pom *loadedPOM) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := strings.ToLower(pom.absPath)
		if visiting[key] {
			r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
				Severity:   DiagnosticSeverityWarning,
				Code:       "module_cycle",
				ModulePath: r.relSlash(pom.dir),
				SourceFile: pom.relPath,
				Message:    "Maven reactor module hierarchy contains a cycle",
			})
			return nil
		}
		if visited[key] {
			return nil
		}
		if len(discovered) >= maxMavenReactorMods {
			r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
				Severity:   DiagnosticSeverityWarning,
				Code:       "module_limit_exceeded",
				ModulePath: r.relSlash(pom.dir),
				SourceFile: pom.relPath,
				Message:    fmt.Sprintf("Maven reactor exceeds maximum module count (%d)", maxMavenReactorMods),
			})
			return nil
		}
		visiting[key] = true
		defer delete(visiting, key)
		visited[key] = true
		discovered = append(discovered, pom)

		modEntries := collectReactorModuleEntries(pom.raw, pom.dir, r.resolvedRoot)
		slices.Sort(modEntries)
		modEntries = slices.Compact(modEntries)

		for _, entry := range modEntries {
			modName := strings.TrimSpace(entry)
			if modName == "" {
				continue
			}
			if filepath.IsAbs(modName) || strings.Contains(modName, ":") {
				r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
					Severity:   DiagnosticSeverityWarning,
					Code:       "module_outside_root",
					ModulePath: r.relSlash(pom.dir),
					SourceFile: pom.relPath,
					Message:    fmt.Sprintf("skipped Maven module with non-relative path %q", modName),
				})
				continue
			}
			candidate := filepath.Join(pom.dir, filepath.FromSlash(modName))
			if strings.EqualFold(filepath.Base(candidate), "pom.xml") {
				candidate = filepath.Dir(candidate)
			}
			resolvedDir, ok := r.isContainedDir(candidate)
			if !ok {
				r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
					Severity:   DiagnosticSeverityWarning,
					Code:       "module_outside_root",
					ModulePath: r.relSlash(pom.dir),
					SourceFile: pom.relPath,
					Message:    fmt.Sprintf("skipped Maven module %q outside repository root or missing", modName),
				})
				continue
			}
			childPOMPath := filepath.Join(resolvedDir, "pom.xml")
			childPOM, err := r.loadPOM(childPOMPath)
			if err != nil {
				r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
					Severity:   DiagnosticSeverityWarning,
					Code:       "invalid_module_pom",
					ModulePath: r.relSlash(resolvedDir),
					SourceFile: r.relSlash(childPOMPath),
					Message:    fmt.Sprintf("skipped Maven module %q: %v", modName, err),
				})
				continue
			}
			if err := visit(childPOM); err != nil {
				return err
			}
		}
		return nil
	}

	if err := visit(rootPOM); err != nil {
		return nil, err
	}

	slices.SortFunc(discovered, func(a, b *loadedPOM) int {
		return cmp.Compare(r.relSlash(a.dir), r.relSlash(b.dir))
	})
	return discovered, nil
}

func collectReactorModuleEntries(raw *rawMavenPOM, moduleDir, resolvedRoot string) []string {
	entries := slices.Clone(raw.Modules)
	for _, profile := range raw.Profiles {
		if isProfileActive(profile.Activation, moduleDir, resolvedRoot) {
			entries = append(entries, profile.Modules...)
		}
	}
	return entries
}

// isProfileActive evaluates static Maven profile activations: activeByDefault or file exists/missing
// relative to targetDir (the child module directory).
func isProfileActive(act *rawProfileActivation, targetDir, resolvedRoot string) bool {
	if act == nil {
		return false
	}
	if act.ActiveByDefault {
		return true
	}
	if act.File != nil {
		if exists := strings.TrimSpace(act.File.Exists); exists != "" {
			return profileFileExists(exists, targetDir, resolvedRoot)
		}
		if missing := strings.TrimSpace(act.File.Missing); missing != "" {
			return !profileFileExists(missing, targetDir, resolvedRoot)
		}
	}
	return false
}

func profileFileExists(rawPath, targetDir, resolvedRoot string) bool {
	cleaned := strings.TrimSpace(rawPath)
	cleaned = strings.TrimPrefix(cleaned, "${basedir}/")
	cleaned = strings.TrimPrefix(cleaned, "${project.basedir}/")
	cleaned = strings.TrimPrefix(cleaned, "${basedir}\\")
	cleaned = strings.TrimPrefix(cleaned, "${project.basedir}\\")
	if cleaned == "" || filepath.IsAbs(cleaned) || strings.Contains(cleaned, ":") {
		return false
	}
	candidate := filepath.Join(targetDir, filepath.FromSlash(cleaned))
	if !osutil.IsPathContained(resolvedRoot, candidate) {
		return false
	}
	_, err := os.Stat(candidate) //nolint:gosec // G703: candidate is verified contained within resolvedRoot
	return err == nil
}

// resolveParentChain returns the lineage from root-most contained ancestor down to leafPOM,
// plus the topmost unresolved external parent (if any).
func (r *mavenReactor) resolveParentChain(leafPOM *loadedPOM) ([]*loadedPOM, *sourcedExternalParent) {
	chain := []*loadedPOM{leafPOM}
	visited := map[string]bool{strings.ToLower(leafPOM.absPath): true}
	current := leafPOM
	var externalParent *sourcedExternalParent

	for range maxMavenParentDepth {
		if current.raw.Parent == nil || strings.TrimSpace(current.raw.Parent.ArtifactID) == "" {
			break
		}
		parentRef := current.raw.Parent
		localParent, ok := r.resolveLocalParent(current, parentRef)
		if !ok {
			externalParent = &sourcedExternalParent{
				groupID:    strings.TrimSpace(parentRef.GroupID),
				artifactID: strings.TrimSpace(parentRef.ArtifactID),
				version:    strings.TrimSpace(parentRef.Version),
				sourceFile: current.relPath,
			}
			break
		}
		key := strings.ToLower(localParent.absPath)
		if visited[key] {
			r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
				Severity:   DiagnosticSeverityWarning,
				Code:       "parent_pom_cycle",
				ModulePath: r.relSlash(leafPOM.dir),
				SourceFile: current.relPath,
				Message:    "Maven parent POM hierarchy contains a cycle",
			})
			break
		}
		visited[key] = true
		chain = append(chain, localParent)
		current = localParent
	}

	slices.Reverse(chain)
	return chain, externalParent
}

func (r *mavenReactor) resolveLocalParent(child *loadedPOM, parentRef *rawMavenParent) (*loadedPOM, bool) {
	relPath := "../pom.xml"
	if parentRef.RelativePath != nil {
		relPath = strings.TrimSpace(*parentRef.RelativePath)
		if relPath == "" {
			// Explicit empty <relativePath/> disables local parent lookup.
			return nil, false
		}
	}
	if filepath.IsAbs(relPath) || strings.Contains(relPath, ":") {
		return nil, false
	}
	candidate := filepath.Join(child.dir, filepath.FromSlash(relPath))
	if !osutil.IsPathContained(r.resolvedRoot, candidate) {
		return nil, false
	}
	// #nosec G703 -- candidate is verified contained within resolvedRoot.
	if info, err := os.Lstat(candidate); err == nil && info.IsDir() {
		candidate = filepath.Join(candidate, "pom.xml")
	}
	loaded, err := r.loadPOM(candidate)
	if err != nil {
		return nil, false
	}
	expectedGroup := strings.TrimSpace(parentRef.GroupID)
	expectedArtifact := strings.TrimSpace(parentRef.ArtifactID)
	actualArtifact := strings.TrimSpace(loaded.raw.ArtifactID)
	actualGroup := strings.TrimSpace(loaded.raw.GroupID)
	if actualGroup == "" && loaded.raw.Parent != nil {
		actualGroup = strings.TrimSpace(loaded.raw.Parent.GroupID)
	}
	if actualArtifact != expectedArtifact {
		return nil, false
	}
	if expectedGroup != "" && actualGroup != expectedGroup {
		return nil, false
	}
	return loaded, true
}

func (r *mavenReactor) buildEffectiveModule(leaf *loadedPOM) *effectiveMavenModule {
	chain, externalParent := r.resolveParentChain(leaf)
	modPath := r.relSlash(leaf.dir)

	eff := &effectiveMavenModule{
		modulePath:     modPath,
		moduleDir:      leaf.dir,
		pomRelPath:     leaf.relPath,
		hasModules:     len(collectReactorModuleEntries(leaf.raw, leaf.dir, r.resolvedRoot)) > 0,
		properties:     make(map[string]sourcedProperty),
		depManagement:  make(map[string]MavenDependency),
		activePlugins:  make(map[string]sourcedPlugin),
		managedPlugins: make(map[string]sourcedPlugin),
	}

	if externalParent != nil &&
		strings.EqualFold(externalParent.groupID, "org.springframework.boot") &&
		strings.EqualFold(externalParent.artifactID, "spring-boot-starter-parent") {
		eff.springBootParent = externalParent
	}

	// 1. Collect properties, dependencyManagement, dependencies, and plugins from ancestor -> leaf.
	// Inherited and local profiles are evaluated relative to leaf.dir.
	type rawSourcedDep struct {
		dep        rawMavenDependency
		sourceFile string
	}
	var rawDepMgmt []rawSourcedDep
	var rawDeps []rawSourcedDep

	for _, pom := range chain {
		for k, v := range pom.raw.Properties {
			eff.properties[k] = sourcedProperty{value: v, sourceFile: pom.relPath}
		}
		for _, dep := range pom.raw.DependencyManagement {
			rawDepMgmt = append(rawDepMgmt, rawSourcedDep{dep: dep, sourceFile: pom.relPath})
		}
		for _, dep := range pom.raw.Dependencies {
			rawDeps = append(rawDeps, rawSourcedDep{dep: dep, sourceFile: pom.relPath})
		}
		if pom.raw.Build != nil {
			mergePlugins(eff.managedPlugins, pom.raw.Build.PluginManagement, pom.relPath)
			mergePlugins(eff.activePlugins, pom.raw.Build.Plugins, pom.relPath)
		}
		for _, profile := range pom.raw.Profiles {
			if !isProfileActive(profile.Activation, leaf.dir, r.resolvedRoot) {
				continue
			}
			for k, v := range profile.Properties {
				eff.properties[k] = sourcedProperty{value: v, sourceFile: pom.relPath}
			}
			for _, dep := range profile.DependencyManagement {
				rawDepMgmt = append(rawDepMgmt, rawSourcedDep{dep: dep, sourceFile: pom.relPath})
			}
			for _, dep := range profile.Dependencies {
				rawDeps = append(rawDeps, rawSourcedDep{dep: dep, sourceFile: pom.relPath})
			}
			if profile.Build != nil {
				mergePlugins(eff.managedPlugins, profile.Build.PluginManagement, pom.relPath)
				mergePlugins(eff.activePlugins, profile.Build.Plugins, pom.relPath)
			}
		}
	}

	// 2. Resolve coordinates (groupId, artifactId, version, packaging, name).
	eff.artifactID = strings.TrimSpace(leaf.raw.ArtifactID)
	eff.groupID = strings.TrimSpace(leaf.raw.GroupID)
	eff.version = strings.TrimSpace(leaf.raw.Version)
	eff.name = strings.TrimSpace(leaf.raw.Name)
	eff.packaging = strings.ToLower(strings.TrimSpace(leaf.raw.Packaging))
	if eff.packaging == "" {
		eff.packaging = "jar"
	}

	var parentGroup, parentArtifact, parentVersion string
	if leaf.raw.Parent != nil {
		parentGroup = strings.TrimSpace(leaf.raw.Parent.GroupID)
		parentArtifact = strings.TrimSpace(leaf.raw.Parent.ArtifactID)
		parentVersion = strings.TrimSpace(leaf.raw.Parent.Version)
	}
	if eff.groupID == "" {
		for _, c := range slices.Backward(chain) {
			if g := strings.TrimSpace(c.raw.GroupID); g != "" {
				eff.groupID = g
				break
			}
			if c.raw.Parent != nil {
				if g := strings.TrimSpace(c.raw.Parent.GroupID); g != "" {
					eff.groupID = g
					break
				}
			}
		}
	}
	if eff.version == "" {
		for _, c := range slices.Backward(chain) {
			if v := strings.TrimSpace(c.raw.Version); v != "" {
				eff.version = v
				break
			}
			if c.raw.Parent != nil {
				if v := strings.TrimSpace(c.raw.Parent.Version); v != "" {
					eff.version = v
					break
				}
			}
		}
	}

	// Build flat property lookup table including built-in project.* / pom.* properties.
	propValues := make(map[string]string, len(eff.properties)+10)
	for k, sp := range eff.properties {
		propValues[k] = sp.value
	}
	if eff.groupID != "" {
		propValues["project.groupId"] = eff.groupID
		propValues["pom.groupId"] = eff.groupID
	}
	if eff.artifactID != "" {
		propValues["project.artifactId"] = eff.artifactID
		propValues["pom.artifactId"] = eff.artifactID
	}
	if eff.version != "" {
		propValues["project.version"] = eff.version
		propValues["pom.version"] = eff.version
	}
	if eff.name != "" {
		propValues["project.name"] = eff.name
	}
	if parentGroup != "" {
		propValues["project.parent.groupId"] = parentGroup
	}
	if parentArtifact != "" {
		propValues["project.parent.artifactId"] = parentArtifact
	}
	if parentVersion != "" {
		propValues["project.parent.version"] = parentVersion
	}

	unresolvedSeen := make(map[string]bool)
	recordUnresolved := func(names []string, sourceFile string) {
		for _, name := range names {
			if unresolvedSeen[name] {
				continue
			}
			unresolvedSeen[name] = true
			r.diagnostics = append(r.diagnostics, DetectionDiagnostic{
				Severity:   DiagnosticSeverityWarning,
				Code:       "unresolved_pom_property",
				ModulePath: modPath,
				SourceFile: sourceFile,
				Message:    fmt.Sprintf("unresolved Maven property ${%s}", name),
			})
		}
	}

	interpolate := func(raw, sourceFile string) string {
		resolved, unresolved := interpolateMavenValue(raw, propValues)
		recordUnresolved(unresolved, sourceFile)
		return strings.TrimSpace(resolved)
	}

	eff.groupID = interpolate(eff.groupID, leaf.relPath)
	eff.artifactID = interpolate(eff.artifactID, leaf.relPath)
	eff.version = interpolate(eff.version, leaf.relPath)
	eff.name = interpolate(eff.name, leaf.relPath)
	propValues["project.groupId"] = eff.groupID
	propValues["pom.groupId"] = eff.groupID
	propValues["project.artifactId"] = eff.artifactID
	propValues["pom.artifactId"] = eff.artifactID
	propValues["project.version"] = eff.version
	propValues["pom.version"] = eff.version

	// 3. Resolve dependencyManagement.
	for _, entry := range rawDepMgmt {
		g := interpolate(entry.dep.GroupID, entry.sourceFile)
		a := interpolate(entry.dep.ArtifactID, entry.sourceFile)
		if g == "" || a == "" {
			continue
		}
		v := interpolate(entry.dep.Version, entry.sourceFile)
		t := strings.ToLower(interpolate(entry.dep.Type, entry.sourceFile))
		if t == "" {
			t = "jar"
		}
		s := strings.ToLower(interpolate(entry.dep.Scope, entry.sourceFile))
		key := dependencyKey(g, a, t)
		eff.depManagement[key] = MavenDependency{
			GroupID:    g,
			ArtifactID: a,
			Version:    v,
			Type:       t,
			Scope:      s,
			Provenance: Provenance{SourceFile: entry.sourceFile, Kind: ProvenancePOMBOM, Detail: g + ":" + a},
		}
	}

	// 4. Resolve effective dependencies (child overrides parent by groupId:artifactId:type).
	depMap := make(map[string]MavenDependency)
	for _, entry := range rawDeps {
		g := interpolate(entry.dep.GroupID, entry.sourceFile)
		a := interpolate(entry.dep.ArtifactID, entry.sourceFile)
		if g == "" || a == "" {
			continue
		}
		v := interpolate(entry.dep.Version, entry.sourceFile)
		t := strings.ToLower(interpolate(entry.dep.Type, entry.sourceFile))
		if t == "" {
			t = "jar"
		}
		s := strings.ToLower(interpolate(entry.dep.Scope, entry.sourceFile))
		opt := strings.EqualFold(interpolate(entry.dep.Optional, entry.sourceFile), "true")
		key := dependencyKey(g, a, t)
		if v == "" {
			if managed, ok := eff.depManagement[key]; ok {
				v = managed.Version
			}
		}
		if s == "" {
			if managed, ok := eff.depManagement[key]; ok && managed.Scope != "" {
				s = managed.Scope
			} else {
				s = "compile"
			}
		}
		depMap[key] = MavenDependency{
			GroupID:    g,
			ArtifactID: a,
			Version:    v,
			Scope:      s,
			Type:       t,
			Optional:   opt,
			Provenance: Provenance{SourceFile: entry.sourceFile, Kind: ProvenancePOMDependency, Detail: g + ":" + a},
		}
	}
	eff.dependencies = slices.Collect(maps.Values(depMap))
	sortMavenDependencies(eff.dependencies)

	// 5. Inspect spring-boot-maven-plugin state and mainClass / start-class.
	eff.inspectSpringBootPlugin(interpolate)

	// 6. Resolve JavaVersion and SpringBootVersion with strict precedence.
	eff.javaVersion = eff.resolveJavaVersion(interpolate)
	eff.springBootVersion = eff.resolveSpringBootVersion(interpolate)

	return eff
}

func (e *effectiveMavenModule) inspectSpringBootPlugin(interpolate func(string, string) string) {
	if sp, ok := e.properties["start-class"]; ok {
		if val := interpolate(sp.value, sp.sourceFile); val != "" && !strings.Contains(val, "${") {
			e.mainClass = val
			e.mainClassProvenance = Provenance{
				SourceFile: sp.sourceFile,
				Kind:       ProvenancePOMProperty,
				Detail:     "start-class",
			}
		}
	}

	bootKey := pluginKey("org.springframework.boot", "spring-boot-maven-plugin")
	active, hasActive := e.activePlugins[bootKey]
	if !hasActive {
		// Also check plugin declared without explicit groupId (rare, but possible).
		active, hasActive = e.activePlugins[pluginKey("", "spring-boot-maven-plugin")]
	}
	managed, hasManaged := e.managedPlugins[bootKey]

	if hasActive {
		e.hasSpringBootPlugin = true
		e.springBootPluginSkipped = isSpringBootPluginSkipped(active.plugin, interpolate, active.sourceFile)
		if !e.springBootPluginSkipped && hasManaged {
			if isSpringBootPluginSkipped(managed.plugin, interpolate, managed.sourceFile) &&
				!isSpringBootPluginExplicitlyEnabled(active.plugin, interpolate, active.sourceFile) {
				e.springBootPluginSkipped = true
			}
		}
		if mc := interpolate(active.plugin.Configuration.MainClass, active.sourceFile); mc != "" &&
			!strings.Contains(mc, "${") {
			e.mainClass = mc
			e.mainClassProvenance = Provenance{
				SourceFile: active.sourceFile,
				Kind:       ProvenancePOMPlugin,
				Detail:     "spring-boot-maven-plugin:mainClass",
			}
		}
	}
	if e.mainClass == "" && hasManaged {
		if mc := interpolate(managed.plugin.Configuration.MainClass, managed.sourceFile); mc != "" &&
			!strings.Contains(mc, "${") {
			e.mainClass = mc
			e.mainClassProvenance = Provenance{
				SourceFile: managed.sourceFile,
				Kind:       ProvenancePOMPlugin,
				Detail:     "spring-boot-maven-plugin:mainClass",
			}
		}
	}
}

func isSpringBootPluginSkipped(
	plugin rawMavenPlugin,
	interpolate func(string, string) string,
	sourceFile string,
) bool {
	if strings.EqualFold(interpolate(plugin.Configuration.Skip, sourceFile), "true") {
		return true
	}
	for _, exec := range plugin.Executions {
		isRepackage := strings.EqualFold(strings.TrimSpace(exec.ID), "repackage")
		for _, goal := range exec.Goals {
			if strings.EqualFold(strings.TrimSpace(goal), "repackage") {
				isRepackage = true
				break
			}
		}
		if isRepackage {
			if strings.EqualFold(interpolate(exec.Phase, sourceFile), "none") {
				return true
			}
			if strings.EqualFold(interpolate(exec.Configuration.Skip, sourceFile), "true") {
				return true
			}
		}
	}
	return false
}

func isSpringBootPluginExplicitlyEnabled(
	plugin rawMavenPlugin,
	interpolate func(string, string) string,
	sourceFile string,
) bool {
	if strings.EqualFold(interpolate(plugin.Configuration.Skip, sourceFile), "false") {
		return true
	}
	for _, exec := range plugin.Executions {
		if strings.EqualFold(interpolate(exec.Configuration.Skip, sourceFile), "false") {
			return true
		}
	}
	return false
}

func (e *effectiveMavenModule) resolveJavaVersion(interpolate func(string, string) string) *DetectedJavaVersion {
	// Property precedence: maven.compiler.release -> java.version -> maven.compiler.target -> maven.compiler.source
	for _, key := range []string{
		"maven.compiler.release",
		"java.version",
		"maven.compiler.target",
		"maven.compiler.source",
	} {
		sp, ok := e.properties[key]
		if !ok {
			continue
		}
		val := normalizeJavaVersion(interpolate(sp.value, sp.sourceFile))
		if val != "" {
			return &DetectedJavaVersion{
				Value: val,
				Provenance: Provenance{
					SourceFile: sp.sourceFile,
					Kind:       ProvenancePOMProperty,
					Detail:     key,
				},
			}
		}
	}

	// Fallback: maven-compiler-plugin configuration (<release> -> <target> -> <source>)
	compilerKeys := []string{
		pluginKey("org.apache.maven.plugins", "maven-compiler-plugin"),
		pluginKey("", "maven-compiler-plugin"),
	}
	for _, pluginMap := range []map[string]sourcedPlugin{e.activePlugins, e.managedPlugins} {
		for _, pk := range compilerKeys {
			sp, ok := pluginMap[pk]
			if !ok {
				continue
			}
			for _, field := range []struct {
				name string
				raw  string
			}{
				{"release", sp.plugin.Configuration.Release},
				{"target", sp.plugin.Configuration.Target},
				{"source", sp.plugin.Configuration.Source},
			} {
				val := normalizeJavaVersion(interpolate(field.raw, sp.sourceFile))
				if val != "" {
					return &DetectedJavaVersion{
						Value: val,
						Provenance: Provenance{
							SourceFile: sp.sourceFile,
							Kind:       ProvenancePOMPlugin,
							Detail:     "maven-compiler-plugin:" + field.name,
						},
					}
				}
			}
		}
	}
	return nil
}

func normalizeJavaVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.Contains(v, "${") {
		return ""
	}
	if after, ok := strings.CutPrefix(v, "1."); ok && after != "" {
		return after
	}
	return v
}

func (e *effectiveMavenModule) resolveSpringBootVersion(
	interpolate func(string, string) string,
) *DetectedSpringBootVersion {
	// 1. spring-boot-starter-parent
	if e.springBootParent != nil {
		raw := interpolate(e.springBootParent.version, e.springBootParent.sourceFile)
		if parsed, ok := parseSpringBootVersion(raw, Provenance{
			SourceFile: e.springBootParent.sourceFile,
			Kind:       ProvenancePOMParent,
			Detail:     "org.springframework.boot:spring-boot-starter-parent",
		}); ok {
			return parsed
		}
	}

	// 2. spring-boot-dependencies BOM in dependencyManagement
	bomKey := dependencyKey("org.springframework.boot", "spring-boot-dependencies", "pom")
	if bom, ok := e.depManagement[bomKey]; ok && bom.Version != "" {
		if parsed, ok := parseSpringBootVersion(bom.Version, Provenance{
			SourceFile: bom.Provenance.SourceFile,
			Kind:       ProvenancePOMBOM,
			Detail:     "org.springframework.boot:spring-boot-dependencies",
		}); ok {
			return parsed
		}
	}

	// 3. spring-boot-maven-plugin version (with or without explicit groupId)
	bootPluginKeys := []string{
		pluginKey("org.springframework.boot", "spring-boot-maven-plugin"),
		pluginKey("", "spring-boot-maven-plugin"),
	}
	for _, pluginMap := range []map[string]sourcedPlugin{e.activePlugins, e.managedPlugins} {
		for _, pk := range bootPluginKeys {
			if sp, ok := pluginMap[pk]; ok {
				raw := interpolate(sp.plugin.Version, sp.sourceFile)
				if parsed, ok := parseSpringBootVersion(raw, Provenance{
					SourceFile: sp.sourceFile,
					Kind:       ProvenancePOMPlugin,
					Detail:     "org.springframework.boot:spring-boot-maven-plugin",
				}); ok {
					return parsed
				}
			}
		}
	}

	// 4. spring-boot-starter* dependency version
	for _, dep := range e.dependencies {
		if strings.EqualFold(dep.GroupID, "org.springframework.boot") &&
			strings.HasPrefix(strings.ToLower(dep.ArtifactID), "spring-boot-starter") &&
			dep.Version != "" {
			if parsed, ok := parseSpringBootVersion(dep.Version, dep.Provenance); ok {
				return parsed
			}
		}
	}
	return nil
}

// parseSpringBootVersion parses semantic versions including pre-release suffixes (e.g. 2.7.18, 3.4.1,
// 4.0.0-M2, 5.0.0-SNAPSHOT) without restricting major versions.
func parseSpringBootVersion(raw string, prov Provenance) (*DetectedSpringBootVersion, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "${") {
		return nil, false
	}
	core := trimmed
	if idx := strings.IndexAny(core, "-+"); idx >= 0 {
		core = core[:idx]
	}
	parts := strings.Split(core, ".")
	if len(parts) == 0 {
		return nil, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 0 {
		return nil, false
	}
	var minor, patch int
	if len(parts) >= 2 {
		if m, err := strconv.Atoi(parts[1]); err == nil && m >= 0 {
			minor = m
		}
	}
	if len(parts) >= 3 {
		if p, err := strconv.Atoi(parts[2]); err == nil && p >= 0 {
			patch = p
		}
	}
	return &DetectedSpringBootVersion{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Raw:        trimmed,
		Provenance: prov,
	}, true
}

func mergePlugins(dst map[string]sourcedPlugin, plugins []rawMavenPlugin, sourceFile string) {
	for _, p := range plugins {
		g := strings.TrimSpace(p.GroupID)
		a := strings.TrimSpace(p.ArtifactID)
		if a == "" {
			continue
		}
		if g == "" && strings.HasPrefix(a, "maven-") {
			g = "org.apache.maven.plugins"
		}
		key := pluginKey(g, a)
		if existing, exists := dst[key]; exists {
			merged := existing.plugin
			if p.Version != "" {
				merged.Version = p.Version
			}
			if p.Configuration.Release != "" {
				merged.Configuration.Release = p.Configuration.Release
			}
			if p.Configuration.Target != "" {
				merged.Configuration.Target = p.Configuration.Target
			}
			if p.Configuration.Source != "" {
				merged.Configuration.Source = p.Configuration.Source
			}
			if p.Configuration.Skip != "" {
				merged.Configuration.Skip = p.Configuration.Skip
			}
			if p.Configuration.MainClass != "" {
				merged.Configuration.MainClass = p.Configuration.MainClass
			}
			if p.Configuration.Classifier != "" {
				merged.Configuration.Classifier = p.Configuration.Classifier
			}
			if len(p.Executions) > 0 {
				merged.Executions = append(slices.Clone(merged.Executions), p.Executions...)
			}
			dst[key] = sourcedPlugin{plugin: merged, sourceFile: sourceFile}
		} else {
			dst[key] = sourcedPlugin{plugin: p, sourceFile: sourceFile}
		}
	}
}

func pluginKey(groupID, artifactID string) string {
	return strings.ToLower(strings.TrimSpace(groupID)) + ":" + strings.ToLower(strings.TrimSpace(artifactID))
}

func dependencyKey(groupID, artifactID, depType string) string {
	return strings.ToLower(strings.TrimSpace(groupID)) + ":" +
		strings.ToLower(strings.TrimSpace(artifactID)) + ":" +
		strings.ToLower(strings.TrimSpace(depType))
}

func interpolateMavenValue(raw string, props map[string]string) (string, []string) {
	var unresolved []string
	resolved := interpolateMavenRecursive(raw, props, map[string]bool{}, &unresolved, 0)
	return resolved, unresolved
}

func interpolateMavenRecursive(
	value string,
	props map[string]string,
	stack map[string]bool,
	unresolved *[]string,
	depth int,
) string {
	if depth > maxMavenPropDepth || !strings.Contains(value, "${") {
		return value
	}
	var out strings.Builder
	i := 0
	for i < len(value) {
		start := strings.Index(value[i:], "${")
		if start < 0 {
			out.WriteString(value[i:])
			break
		}
		out.WriteString(value[i : i+start])
		tokenStart := i + start + 2
		end := strings.IndexByte(value[tokenStart:], '}')
		if end < 0 {
			out.WriteString(value[i+start:])
			break
		}
		rawToken := value[tokenStart : tokenStart+end]
		key := strings.TrimSpace(rawToken)
		i = tokenStart + end + 1

		if key == "" {
			out.WriteString("${" + rawToken + "}")
			continue
		}
		if stack[key] {
			*unresolved = append(*unresolved, key)
			out.WriteString("${" + key + "}")
			continue
		}
		replacement, ok := props[key]
		if !ok {
			*unresolved = append(*unresolved, key)
			out.WriteString("${" + key + "}")
			continue
		}
		stack[key] = true
		expanded := interpolateMavenRecursive(replacement, props, stack, unresolved, depth+1)
		delete(stack, key)
		out.WriteString(expanded)
	}
	return out.String()
}
