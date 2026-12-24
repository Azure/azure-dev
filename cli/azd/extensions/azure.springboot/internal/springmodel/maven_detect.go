// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
)

const (
	maxJavaFilesPerModule = 5000
	maxJavaFileBytes      = 1024 * 1024
)

// DetectMavenProject statically analyzes a Maven repository rooted at rootDir and returns
// a deterministic description of all Spring Boot services, skipped modules, and diagnostics.
func DetectMavenProject(ctx context.Context, rootDir string) (*MavenDetectionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rootDir) == "" {
		return &MavenDetectionResult{Matched: false}, nil
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolving repository root: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return &MavenDetectionResult{Matched: false}, nil
		}
		return nil, fmt.Errorf("resolving repository root symlinks: %w", err)
	}
	info, err := os.Stat(resolvedRoot) //nolint:gosec // G703: resolvedRoot is the caller-supplied repository root
	if err != nil || !info.IsDir() {
		return &MavenDetectionResult{Matched: false}, nil
	}

	reactor := newMavenReactor(resolvedRoot)
	rootPOMPath := filepath.Join(resolvedRoot, "pom.xml")
	if _, ok := reactor.isContainedRegularFile(rootPOMPath); !ok {
		return &MavenDetectionResult{Matched: false}, nil
	}

	rootPOM, err := reactor.loadPOM(rootPOMPath)
	if err != nil {
		return nil, err
	}

	modulePOMs, err := reactor.walkModules(ctx, rootPOM)
	if err != nil {
		return nil, err
	}

	type analyzedModule struct {
		eff         *effectiveMavenModule
		entryPoints []EntryPoint
		hasMainJava bool
		hasTestJava bool
		hasSpring   bool
	}

	analyzed := make([]analyzedModule, 0, len(modulePOMs))
	anySpringSignal := false

	for _, pom := range modulePOMs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		eff := reactor.buildEffectiveModule(pom)
		entryPoints, hasMainJava, err := scanJavaEntryPoints(
			ctx, resolvedRoot, eff.moduleDir, eff.modulePath, &reactor.diagnostics,
		)
		if err != nil {
			return nil, err
		}
		hasTestJava := dirHasJavaFiles(resolvedRoot, filepath.Join(eff.moduleDir, "src", "test", "java"))
		hasSpring := moduleHasSpringBootSignal(eff, entryPoints)
		if hasSpring {
			anySpringSignal = true
		}
		analyzed = append(analyzed, analyzedModule{
			eff:         eff,
			entryPoints: entryPoints,
			hasMainJava: hasMainJava,
			hasTestJava: hasTestJava,
			hasSpring:   hasSpring,
		})
	}

	if !anySpringSignal {
		return &MavenDetectionResult{Matched: false}, nil
	}

	result := &MavenDetectionResult{
		Matched:    true,
		RootPath:   filepath.ToSlash(resolvedRoot),
		BuildTool:  "maven",
		HasWrapper: detectMavenWrapper(reactor, resolvedRoot),
	}

	type serviceWithRawProps struct {
		service  DetectedSpringService
		rawProps []rawSpringProperty
	}
	var servicesWithProps []serviceWithRawProps

	for _, mod := range analyzed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		skipReason, detail := classifySkippedModule(
			mod.eff, mod.entryPoints, mod.hasMainJava, mod.hasTestJava,
		)
		if skipReason != "" {
			result.SkippedModules = append(result.SkippedModules, SkippedMavenModule{
				ModulePath: mod.eff.modulePath,
				GroupID:    mod.eff.groupID,
				ArtifactID: mod.eff.artifactID,
				Packaging:  mod.eff.packaging,
				Reason:     skipReason,
				Detail:     detail,
			})
			continue
		}

		svc, rawProps := buildDetectedService(ctx, resolvedRoot, mod.eff, mod.entryPoints, &reactor.diagnostics)
		servicesWithProps = append(servicesWithProps, serviceWithRawProps{
			service:  svc,
			rawProps: rawProps,
		})
	}

	// Build service list before sibling reference matching.
	services := make([]DetectedSpringService, len(servicesWithProps))
	for i := range servicesWithProps {
		services[i] = servicesWithProps[i].service
	}

	// Resolve sibling ServiceReferences across all detected services.
	rawPropsByModule := make(map[string][]rawSpringProperty, len(servicesWithProps))
	for _, item := range servicesWithProps {
		rawPropsByModule[item.service.ModulePath] = item.rawProps
	}
	resolveSiblingServiceReferences(services, rawPropsByModule, &reactor.diagnostics)

	// Deterministic ordering of all output slices.
	slices.SortFunc(services, func(a, b DetectedSpringService) int {
		return cmp.Compare(a.ModulePath, b.ModulePath)
	})
	slices.SortFunc(result.SkippedModules, func(a, b SkippedMavenModule) int {
		return cmp.Compare(a.ModulePath, b.ModulePath)
	})
	sortDiagnostics(reactor.diagnostics)

	result.Services = services
	result.Diagnostics = reactor.diagnostics
	return result, nil
}

func detectMavenWrapper(reactor *mavenReactor, resolvedRoot string) bool {
	_, hasUnix := reactor.isContainedRegularFile(filepath.Join(resolvedRoot, "mvnw"))
	_, hasWin := reactor.isContainedRegularFile(filepath.Join(resolvedRoot, "mvnw.cmd"))
	return hasUnix || hasWin
}

func moduleHasSpringBootSignal(eff *effectiveMavenModule, entryPoints []EntryPoint) bool {
	if len(entryPoints) > 0 || eff.springBootParent != nil || eff.hasSpringBootPlugin || eff.springBootVersion != nil {
		return true
	}
	for _, dep := range eff.dependencies {
		if strings.EqualFold(dep.GroupID, "org.springframework.boot") {
			return true
		}
	}
	return false
}

func hasSpringBootDependency(eff *effectiveMavenModule) bool {
	for _, dep := range eff.dependencies {
		scope := strings.ToLower(strings.TrimSpace(dep.Scope))
		if scope == "test" || scope == "system" {
			continue
		}
		if strings.EqualFold(dep.GroupID, "org.springframework.boot") {
			return true
		}
	}
	return false
}

func classifySkippedModule(
	eff *effectiveMavenModule,
	entryPoints []EntryPoint,
	hasMainJava bool,
	hasTestJava bool,
) (string, string) {
	if eff.packaging == "pom" {
		if eff.hasModules {
			return SkipReasonParentPOM, "aggregator/parent POM"
		}
		return SkipReasonParentPOM, "pom packaging"
	}

	if eff.packaging != "jar" && eff.packaging != "war" {
		return SkipReasonBuildOnly, fmt.Sprintf("unsupported service packaging %q", eff.packaging)
	}

	// Explicitly skipped spring-boot-maven-plugin means a library or build-only module.
	if eff.hasSpringBootPlugin && eff.springBootPluginSkipped {
		if !hasMainJava && hasTestJava {
			return SkipReasonTestOnly, "test-only module with skipped repackage"
		}
		if !hasMainJava {
			return SkipReasonBuildOnly, "build-only module with skipped repackage"
		}
		return SkipReasonLibrary, "spring-boot-maven-plugin repackage is skipped"
	}

	// Runnable Spring Boot service if an entry point is present or an active non-skipped
	// spring-boot-maven-plugin is paired with Spring Boot dependencies or explicit mainClass.
	hasBootDep := hasSpringBootDependency(eff)
	if len(entryPoints) > 0 {
		return "", ""
	}
	if eff.hasSpringBootPlugin && !eff.springBootPluginSkipped && (hasBootDep || eff.mainClass != "") {
		return "", ""
	}

	// Otherwise, classify the skip reason.
	if !hasMainJava && hasTestJava {
		return SkipReasonTestOnly, "contains only test sources"
	}
	if !hasMainJava && !hasTestJava {
		return SkipReasonBuildOnly, "contains no Java sources"
	}
	if !hasBootDep && !eff.hasSpringBootPlugin {
		return SkipReasonNonSpring, "no Spring Boot dependencies or entry point"
	}
	return SkipReasonLibrary, "no Spring Boot entry point or active repackage plugin"
}

func buildDetectedService(
	ctx context.Context,
	resolvedRoot string,
	eff *effectiveMavenModule,
	entryPoints []EntryPoint,
	diagnostics *[]DetectionDiagnostic,
) (DetectedSpringService, []rawSpringProperty) {
	svc := DetectedSpringService{
		ModulePath:        eff.modulePath,
		GroupID:           eff.groupID,
		ArtifactID:        eff.artifactID,
		Name:              eff.name,
		Packaging:         eff.packaging,
		JavaVersion:       eff.javaVersion,
		SpringBootVersion: eff.springBootVersion,
	}

	// Select entry point, disambiguating with start-class / mainClass if needed.
	svc.EntryPoint = selectEntryPoint(eff, entryPoints, diagnostics)

	// Classify dependencies.
	svc.Resources, svc.OtherDependencies = classifyMavenDependencies(eff.dependencies)

	// Discover available profiles from src/main/resources/application-<profile>.{properties,yml,yaml}.
	svc.AvailableProfiles = discoverAvailableProfiles(resolvedRoot, eff.moduleDir)

	// Load effective Spring configuration via LoadConfiguration plus raw decoded documents.
	cfg, cfgErr := LoadConfiguration(ctx, ConfigInput{
		Root:         eff.moduleDir,
		AllowPending: true,
	})
	if cfgErr != nil {
		*diagnostics = append(*diagnostics, DetectionDiagnostic{
			Severity:   DiagnosticSeverityWarning,
			Code:       "partial_spring_config",
			ModulePath: eff.modulePath,
			Message:    cfgErr.Error(),
		})
	} else if cfg != nil && cfg.configServerImport {
		*diagnostics = append(*diagnostics, DetectionDiagnostic{
			Severity:   DiagnosticSeverityInfo,
			Code:       "configserver_import",
			ModulePath: eff.modulePath,
			Message:    "module imports external Spring Cloud Config Server configuration",
		})
	}

	// Determine active profiles (only when explicitly configured via spring.profiles.active).
	activeProfiles := extractActiveProfiles(cfg)

	// Collect raw Spring properties from base + active profile files so dotted keys,
	// raw placeholders, and SourceFile provenance are preserved.
	rawProps := loadRawSpringProperties(resolvedRoot, eff.moduleDir, activeProfiles, eff.modulePath, diagnostics)
	if len(activeProfiles) == 0 {
		activeProfiles = extractActiveProfilesFromRaw(rawProps)
	}
	if len(activeProfiles) > 0 {
		svc.ActiveProfiles = activeProfiles
	}

	// Extract ports, context path, and actuator configuration.
	svc.ApplicationPort = extractPort(cfg, rawProps, "server.port", eff.modulePath, diagnostics)
	svc.ManagementPort = extractPort(cfg, rawProps, "management.server.port", eff.modulePath, diagnostics)
	svc.ContextPath = extractContextPath(cfg, rawProps)
	svc.Actuator = extractActuatorConfig(cfg, rawProps, eff)

	return svc, rawProps
}

func selectEntryPoint(
	eff *effectiveMavenModule,
	entryPoints []EntryPoint,
	diagnostics *[]DetectionDiagnostic,
) *EntryPoint {
	if len(entryPoints) == 0 {
		if eff.mainClass != "" {
			return &EntryPoint{
				ClassName:  eff.mainClass,
				Provenance: eff.mainClassProvenance,
			}
		}
		return nil
	}
	if len(entryPoints) == 1 {
		ep := entryPoints[0]
		return &ep
	}

	// Multiple @SpringBootApplication classes: check if start-class / mainClass disambiguates.
	if eff.mainClass != "" {
		for _, ep := range entryPoints {
			if ep.ClassName == eff.mainClass {
				selected := ep
				return &selected
			}
		}
	}

	names := make([]string, len(entryPoints))
	for i, ep := range entryPoints {
		names[i] = ep.ClassName
	}
	*diagnostics = append(*diagnostics, DetectionDiagnostic{
		Severity:   DiagnosticSeverityWarning,
		Code:       "multiple_entry_points",
		ModulePath: eff.modulePath,
		SourceFile: entryPoints[0].Provenance.SourceFile,
		Message: fmt.Sprintf(
			"multiple Spring Boot entry points found (%s); selected %s",
			strings.Join(names, ", "), names[0],
		),
	})
	ep := entryPoints[0]
	return &ep
}

type rawSpringProperty struct {
	key        string
	value      string
	sourceFile string
}

func discoverAvailableProfiles(resolvedRoot, moduleDir string) []string {
	var profiles []string
	seen := make(map[string]bool)

	for _, relDir := range []string{
		filepath.Join("src", "main", "resources"),
		filepath.Join("src", "main", "resources", "config"),
	} {
		dir := filepath.Join(moduleDir, relDir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			fullPath := filepath.Join(dir, entry.Name())
			if !RegularContainedFile(resolvedRoot, fullPath) {
				continue
			}
			name := entry.Name()
			if !strings.HasPrefix(name, "application-") {
				continue
			}
			var rest string
			switch {
			case strings.HasSuffix(name, ".properties"):
				rest = strings.TrimSuffix(name, ".properties")
			case strings.HasSuffix(name, ".yml"):
				rest = strings.TrimSuffix(name, ".yml")
			case strings.HasSuffix(name, ".yaml"):
				rest = strings.TrimSuffix(name, ".yaml")
			default:
				continue
			}
			profile := strings.TrimPrefix(rest, "application-")
			if profile != "" && !seen[profile] {
				seen[profile] = true
				profiles = append(profiles, profile)
			}
		}
	}
	slices.Sort(profiles)
	return profiles
}

func loadRawSpringProperties(
	resolvedRoot, moduleDir string,
	activeProfiles []string,
	modulePath string,
	diagnostics *[]DetectionDiagnostic,
) []rawSpringProperty {
	candidates := make([]string, 0, 12)
	dirs := []string{
		filepath.Join(moduleDir, "src", "main", "resources"),
		filepath.Join(moduleDir, "src", "main", "resources", "config"),
	}
	exts := []string{".yaml", ".yml", ".properties"}
	for _, dir := range dirs {
		for _, ext := range exts {
			candidates = append(candidates, filepath.Join(dir, "application"+ext))
		}
		for _, profile := range activeProfiles {
			for _, ext := range exts {
				candidates = append(candidates, filepath.Join(dir, "application-"+profile+ext))
			}
		}
	}

	var result []rawSpringProperty
	for _, candidate := range candidates {
		if !RegularContainedFile(resolvedRoot, candidate) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil || !osutil.IsPathContained(resolvedRoot, resolved) {
			continue
		}
		// #nosec G304 -- path is verified as a regular file contained within resolvedRoot.
		file, err := os.Open(resolved)
		if err != nil {
			continue
		}
		data, readErr := ReadConfigurationData(file)
		_ = file.Close()
		if readErr != nil {
			continue
		}
		docs, err := decodeSpringDocuments(resolved, data)
		if err != nil {
			rel, _ := filepath.Rel(resolvedRoot, resolved)
			*diagnostics = append(*diagnostics, DetectionDiagnostic{
				Severity:   DiagnosticSeverityWarning,
				Code:       "partial_spring_config",
				ModulePath: modulePath,
				SourceFile: filepath.ToSlash(rel),
				Message:    err.Error(),
			})
			continue
		}
		rel, _ := filepath.Rel(resolvedRoot, resolved)
		relSlash := filepath.ToSlash(rel)
		for _, doc := range docs {
			// Skip documents gated on a non-active profile expression if we can evaluate it simply.
			if expr, hasProfile := doc["spring.config.activate.on-profile"]; hasProfile {
				selected, exprErr := matchesSimpleProfileList([]string{expr}, activeProfiles)
				if exprErr != nil {
					*diagnostics = append(*diagnostics, DetectionDiagnostic{
						Severity:   DiagnosticSeverityWarning,
						Code:       "partial_spring_config",
						ModulePath: modulePath,
						SourceFile: relSlash,
						Message:    fmt.Sprintf("skipped document with unsupported profile expression %q", expr),
					})
					continue
				}
				if !selected {
					continue
				}
			}
			for _, k := range slices.Sorted(maps.Keys(doc)) {
				result = append(result, rawSpringProperty{
					key:        k,
					value:      doc[k],
					sourceFile: relSlash,
				})
			}
		}
	}
	return result
}

func extractActiveProfiles(cfg *Configuration) []string {
	if cfg == nil {
		return nil
	}
	profiles, pending, err := cfg.resolveSelectorList("spring.profiles.active")
	if err != nil || pending || len(profiles) == 0 {
		return nil
	}
	var out []string
	for _, p := range profiles {
		if p != "" && p != "none" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func extractActiveProfilesFromRaw(rawProps []rawSpringProperty) []string {
	var out []string
	for _, prop := range rawProps {
		if compactSpringKey(prop.key) != compactSpringKey("spring.profiles.active") {
			continue
		}
		resolved := resolveSpringPlaceholderDefault(prop.value)
		if strings.Contains(resolved, "${") {
			continue
		}
		for _, p := range splitSpringList(resolved) {
			if p != "" && p != "none" && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

func lookupSpringValue(cfg *Configuration, rawProps []rawSpringProperty, key string) (string, string, bool) {
	var sourceFile, lastVal string
	var found bool
	targetCompact := compactSpringKey(key)
	for _, prop := range rawProps {
		if compactSpringKey(prop.key) == targetCompact {
			lastVal = prop.value
			sourceFile = prop.sourceFile
			found = true
		}
	}
	if cfg != nil {
		if val, ok, err := cfg.resolve(key, true); err == nil && ok {
			return val, sourceFile, true
		}
	}
	// Fallback to last matching raw property when LoadConfiguration failed partially.
	if found {
		return resolveSpringPlaceholderDefault(lastVal), sourceFile, true
	}
	return "", "", false
}

// resolveSpringPlaceholderDefault resolves `${ENV:default}` patterns to `default` statically,
// leaving placeholders without defaults untouched while continuing to resolve later ones.
func resolveSpringPlaceholderDefault(value string) string {
	result := value
	searchFrom := 0
	for range 16 {
		relStart := strings.Index(result[searchFrom:], "${")
		if relStart < 0 {
			return result
		}
		start := searchFrom + relStart
		end := strings.IndexByte(result[start+2:], '}')
		if end < 0 {
			return result
		}
		token := result[start+2 : start+2+end]
		_, fallback, hasDefault := strings.Cut(token, ":")
		if !hasDefault {
			searchFrom = start + 2 + end + 1
			continue
		}
		result = result[:start] + fallback + result[start+2+end+1:]
	}
	return result
}

func extractPort(
	cfg *Configuration,
	rawProps []rawSpringProperty,
	key string,
	modulePath string,
	diagnostics *[]DetectionDiagnostic,
) int {
	val, sourceFile, ok := lookupSpringValue(cfg, rawProps, key)
	if !ok {
		return 0
	}
	trimmed := strings.TrimSpace(resolveSpringPlaceholderDefault(val))
	if trimmed == "" || trimmed == "0" {
		return 0
	}
	if strings.Contains(trimmed, "${") {
		*diagnostics = append(*diagnostics, DetectionDiagnostic{
			Severity:   DiagnosticSeverityInfo,
			Code:       "unresolved_port",
			ModulePath: modulePath,
			SourceFile: sourceFile,
			Message:    fmt.Sprintf("%s has unresolved placeholder %q", key, trimmed),
		})
		return 0
	}
	port, err := strconv.Atoi(trimmed)
	if err != nil || port < 1 || port > 65535 {
		*diagnostics = append(*diagnostics, DetectionDiagnostic{
			Severity:   DiagnosticSeverityWarning,
			Code:       "invalid_port",
			ModulePath: modulePath,
			SourceFile: sourceFile,
			Message:    fmt.Sprintf("%s has invalid port value %q", key, trimmed),
		})
		return 0
	}
	return port
}

func extractContextPath(cfg *Configuration, rawProps []rawSpringProperty) string {
	for _, key := range []string{"server.servlet.context-path", "server.context-path"} {
		val, _, ok := lookupSpringValue(cfg, rawProps, key)
		if !ok {
			continue
		}
		resolved := strings.TrimSpace(resolveSpringPlaceholderDefault(val))
		if resolved == "" || strings.Contains(resolved, "${") {
			continue
		}
		return normalizeContextPath(resolved)
	}
	return ""
}

func normalizeContextPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	trimmed = strings.TrimRight(trimmed, "/")
	return trimmed
}

func extractActuatorConfig(
	cfg *Configuration,
	rawProps []rawSpringProperty,
	eff *effectiveMavenModule,
) *ActuatorConfig {
	hasActuatorDep := false
	for _, dep := range eff.dependencies {
		scope := strings.ToLower(strings.TrimSpace(dep.Scope))
		if scope == "test" || scope == "system" {
			continue
		}
		if strings.EqualFold(dep.ArtifactID, "spring-boot-starter-actuator") {
			hasActuatorDep = true
			break
		}
	}
	if !hasActuatorDep {
		return nil
	}

	basePath := "/actuator"
	prov := Provenance{
		Kind:   ProvenanceDefault,
		Detail: "spring-boot-starter-actuator",
	}

	if val, sourceFile, ok := lookupSpringValue(cfg, rawProps, "management.endpoints.web.base-path"); ok {
		resolved := strings.TrimSpace(resolveSpringPlaceholderDefault(val))
		if resolved != "" && !strings.Contains(resolved, "${") {
			if resolved == "/" {
				basePath = "/"
			} else {
				basePath = normalizeContextPath(resolved)
			}
			prov = Provenance{
				SourceFile: sourceFile,
				Kind:       ProvenanceSpringConfig,
				Detail:     "management.endpoints.web.base-path",
			}
		}
	}

	probesEnabled := false
	if val, _, ok := lookupSpringValue(cfg, rawProps, "management.endpoint.health.probes.enabled"); ok {
		resolved := strings.TrimSpace(resolveSpringPlaceholderDefault(val))
		if b, err := springBoolean(resolved); err == nil {
			probesEnabled = b
		}
	}

	healthPrefix := basePath
	if healthPrefix == "/" {
		healthPrefix = ""
	}
	healthPath := healthPrefix + "/health"

	return &ActuatorConfig{
		Enabled:       true,
		BasePath:      basePath,
		ProbesEnabled: probesEnabled,
		HealthPath:    healthPath,
		LivenessPath:  healthPath + "/liveness",
		ReadinessPath: healthPath + "/readiness",
		Provenance:    prov,
	}
}

// Sibling service reference matching.

var (
	placeholderURLPattern = regexp.MustCompile(
		`\$\{([A-Za-z_][A-Za-z0-9_.-]*):(https?://(?:localhost|127\.0\.0\.1):(\d+)(/[^\s}",]*)?)\}`,
	)
	literalURLPattern = regexp.MustCompile(
		`https?://(?:localhost|127\.0\.0\.1):(\d+)(/[^\s}",]*)?`,
	)
)

type serviceEndpointKey struct {
	port        int
	contextPath string
}

func resolveSiblingServiceReferences(
	services []DetectedSpringService,
	rawPropsByModule map[string][]rawSpringProperty,
	diagnostics *[]DetectionDiagnostic,
) {
	// Index services by (effectivePort, normalizedContextPath).
	byEndpoint := make(map[serviceEndpointKey][]string)
	byPort := make(map[int][]serviceEndpointKey)

	for _, svc := range services {
		effectivePort := svc.ApplicationPort
		if effectivePort == 0 {
			effectivePort = 8080
		}
		key := serviceEndpointKey{port: effectivePort, contextPath: svc.ContextPath}
		byEndpoint[key] = append(byEndpoint[key], svc.ModulePath)
		if !slices.Contains(byPort[effectivePort], key) {
			byPort[effectivePort] = append(byPort[effectivePort], key)
		}
	}

	// Sort candidate keys per port so more specific (longer) contextPath comes first.
	for port := range byPort {
		slices.SortFunc(byPort[port], func(a, b serviceEndpointKey) int {
			if c := cmp.Compare(len(b.contextPath), len(a.contextPath)); c != 0 {
				return c
			}
			return cmp.Compare(a.contextPath, b.contextPath)
		})
	}

	for i := range services {
		svc := &services[i]
		rawProps := rawPropsByModule[svc.ModulePath]
		if len(rawProps) == 0 {
			continue
		}

		type refDedupKey struct {
			target  string
			propKey string
			envVar  string
			srcFile string
		}
		seen := make(map[refDedupKey]bool)
		var refs []ServiceReference

		matchURL := func(rawURL, propKey, envVar, sourceFile string) {
			parsed, err := url.Parse(rawURL)
			if err != nil || parsed.Port() == "" {
				return
			}
			port, err := strconv.Atoi(parsed.Port())
			if err != nil {
				return
			}
			urlPath := normalizeContextPath(parsed.Path)
			candidates := byPort[port]
			if len(candidates) == 0 {
				return
			}

			for _, epKey := range candidates {
				if !contextPathMatches(urlPath, epKey.contextPath) {
					continue
				}
				targets := byEndpoint[epKey]
				// Filter out self-reference.
				var siblings []string
				for _, t := range targets {
					if t != svc.ModulePath {
						siblings = append(siblings, t)
					}
				}
				if len(siblings) == 0 {
					continue
				}
				if len(siblings) > 1 {
					slices.Sort(siblings)
					*diagnostics = append(*diagnostics, DetectionDiagnostic{
						Severity:   DiagnosticSeverityWarning,
						Code:       "ambiguous_service_reference",
						ModulePath: svc.ModulePath,
						SourceFile: sourceFile,
						Message: fmt.Sprintf(
							"property %q references port %d (context %q) matching multiple modules: %s",
							propKey, port, epKey.contextPath, strings.Join(siblings, ", "),
						),
					})
					return
				}
				dk := refDedupKey{
					target:  siblings[0],
					propKey: propKey,
					envVar:  envVar,
					srcFile: sourceFile,
				}
				if !seen[dk] {
					seen[dk] = true
					refs = append(refs, ServiceReference{
						TargetModule: siblings[0],
						PropertyKey:  propKey,
						EnvVar:       envVar,
						Provenance: Provenance{
							SourceFile: sourceFile,
							Kind:       ProvenanceSpringConfig,
							Detail:     propKey,
						},
					})
				}
				return
			}
		}

		for _, prop := range rawProps {
			if !strings.Contains(prop.value, "localhost") && !strings.Contains(prop.value, "127.0.0.1") {
				continue
			}
			// 1. Match ${ENV_VAR:http(s)://localhost|127.0.0.1:<port>[/<path>]}
			placeholderRanges := placeholderURLPattern.FindAllStringSubmatchIndex(prop.value, -1)
			for _, idx := range placeholderRanges {
				envVar := prop.value[idx[2]:idx[3]]
				rawURL := prop.value[idx[4]:idx[5]]
				matchURL(rawURL, prop.key, envVar, prop.sourceFile)
			}

			// 2. Match literal http(s)://localhost|127.0.0.1:<port>[/<path>] outside placeholder spans.
			literalRanges := literalURLPattern.FindAllStringIndex(prop.value, -1)
			for _, span := range literalRanges {
				insidePlaceholder := false
				for _, pIdx := range placeholderRanges {
					if span[0] >= pIdx[0] && span[1] <= pIdx[1] {
						insidePlaceholder = true
						break
					}
				}
				if insidePlaceholder {
					continue
				}
				rawURL := prop.value[span[0]:span[1]]
				matchURL(rawURL, prop.key, "", prop.sourceFile)
			}
		}

		slices.SortFunc(refs, func(a, b ServiceReference) int {
			if c := cmp.Compare(a.TargetModule, b.TargetModule); c != 0 {
				return c
			}
			if c := cmp.Compare(a.PropertyKey, b.PropertyKey); c != 0 {
				return c
			}
			return cmp.Compare(a.EnvVar, b.EnvVar)
		})
		svc.ServiceReferences = refs
	}
}

func contextPathMatches(urlPath, targetContextPath string) bool {
	if targetContextPath == "" {
		return true
	}
	return urlPath == targetContextPath || strings.HasPrefix(urlPath, targetContextPath+"/")
}

// Java source entry-point scanner.

var (
	javaPackagePattern   = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_][A-Za-z0-9_.]*)\s*;`)
	javaClassPattern     = regexp.MustCompile(`\bclass\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	bootAppAnnotation    = regexp.MustCompile(`@(?:org\.springframework\.boot\.autoconfigure\.)?SpringBootApplication\b`)
	bootConfigAnnotation = regexp.MustCompile(`@(?:org\.springframework\.boot\.)?SpringBootConfiguration\b`)
	springAppRunCall     = regexp.MustCompile(`\bSpringApplication\s*\.\s*run\s*\(`)
)

func scanJavaEntryPoints(
	ctx context.Context,
	resolvedRoot string,
	moduleDir string,
	modulePath string,
	diagnostics *[]DetectionDiagnostic,
) ([]EntryPoint, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	srcDir := filepath.Join(moduleDir, "src", "main", "java")
	info, err := os.Stat(srcDir)
	if err != nil || !info.IsDir() {
		return nil, false, nil
	}

	var entryPoints []EntryPoint
	hasJava := false
	scanned := 0

	walkErr := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if d.Type()&os.ModeSymlink != 0 {
				resolved, err := filepath.EvalSymlinks(path)
				if err != nil || !osutil.IsPathContained(resolvedRoot, resolved) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".java") {
			return nil
		}
		if !RegularContainedFile(resolvedRoot, path) {
			return nil
		}
		hasJava = true
		scanned++
		if scanned > maxJavaFilesPerModule {
			*diagnostics = append(*diagnostics, DetectionDiagnostic{
				Severity:   DiagnosticSeverityWarning,
				Code:       "java_scan_limit_exceeded",
				ModulePath: modulePath,
				Message:    fmt.Sprintf("Java source scan exceeded %d files", maxJavaFilesPerModule),
			})
			return fs.SkipAll
		}

		// #nosec G304 -- path is verified as a regular file contained within resolvedRoot.
		data, err := readBoundedFile(path, maxJavaFileBytes)
		if err != nil {
			return nil
		}
		stripped := stripJavaCommentsAndStrings(string(data))
		detail := ""
		switch {
		case bootAppAnnotation.MatchString(stripped):
			detail = "@SpringBootApplication"
		case bootConfigAnnotation.MatchString(stripped) && springAppRunCall.MatchString(stripped):
			detail = "@SpringBootConfiguration"
		default:
			return nil
		}

		classMatch := javaClassPattern.FindStringSubmatch(stripped)
		if len(classMatch) < 2 {
			return nil
		}
		className := classMatch[1]
		if pkgMatch := javaPackagePattern.FindStringSubmatch(stripped); len(pkgMatch) >= 2 {
			className = pkgMatch[1] + "." + className
		}
		rel, _ := filepath.Rel(resolvedRoot, path)
		entryPoints = append(entryPoints, EntryPoint{
			ClassName: className,
			Provenance: Provenance{
				SourceFile: filepath.ToSlash(rel),
				Kind:       ProvenanceJavaSource,
				Detail:     detail,
			},
		})
		return nil
	})
	if walkErr != nil {
		return nil, false, walkErr
	}

	slices.SortFunc(entryPoints, func(a, b EntryPoint) int {
		if c := cmp.Compare(a.ClassName, b.ClassName); c != 0 {
			return c
		}
		return cmp.Compare(a.Provenance.SourceFile, b.Provenance.SourceFile)
	})
	return entryPoints, hasJava, nil
}

func dirHasJavaFiles(resolvedRoot, dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".java") && RegularContainedFile(resolvedRoot, path) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	// #nosec G304 -- caller verifies path containment.
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds max size", path)
	}
	return data, nil
}

// stripJavaCommentsAndStrings removes // line comments, /* */ block comments, and string/char
// literals while preserving newlines so package/annotation regexes remain accurate.
func stripJavaCommentsAndStrings(src string) string {
	var out strings.Builder
	out.Grow(len(src))
	n := len(src)
	for i := 0; i < n; i++ {
		if i+1 < n && src[i] == '/' && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			if i < n {
				out.WriteByte('\n')
			}
			continue
		}
		if i+1 < n && src[i] == '/' && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					out.WriteByte('\n')
				}
				i++
			}
			i++
			out.WriteByte(' ')
			continue
		}
		if src[i] == '"' {
			// Handle Java text blocks (""") and normal strings.
			if i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
				i += 3
				for i+2 < n && !(src[i] == '"' && src[i+1] == '"' && src[i+2] == '"') {
					if src[i] == '\\' && i+1 < n {
						i++
					} else if src[i] == '\n' {
						out.WriteByte('\n')
					}
					i++
				}
				i += 2
				out.WriteString(`""`)
				continue
			}
			i++
			for i < n && src[i] != '"' {
				if src[i] == '\\' && i+1 < n {
					i++
				}
				i++
			}
			out.WriteString(`""`)
			continue
		}
		if src[i] == '\'' {
			i++
			for i < n && src[i] != '\'' {
				if src[i] == '\\' && i+1 < n {
					i++
				}
				i++
			}
			out.WriteString(`''`)
			continue
		}
		out.WriteByte(src[i])
	}
	return out.String()
}

func sortDiagnostics(diagnostics []DetectionDiagnostic) {
	slices.SortFunc(diagnostics, func(a, b DetectionDiagnostic) int {
		if c := cmp.Compare(a.ModulePath, b.ModulePath); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Code, b.Code); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SourceFile, b.SourceFile); c != 0 {
			return c
		}
		return cmp.Compare(a.Message, b.Message)
	})
}
