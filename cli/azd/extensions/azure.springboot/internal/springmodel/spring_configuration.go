// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"azurespringboot/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"gopkg.in/yaml.v3"
)

// ConfigInput describes the source, archive, and runtime inputs for Spring configuration loading.
type ConfigInput struct {
	Root         string
	JarPath      string
	Environment  map[string]string
	AllowPending bool
}

type springProperties map[string]string

// Configuration holds the normalized effective Spring Boot configuration for a service.
type Configuration struct {
	properties         springProperties
	overrides          springProperties
	environment        map[string]string
	profiles           []string
	packaged           *Dependencies
	allowPending       bool
	selectionPending   bool
	configServerImport bool
}

// PackagedDependencies returns the dependencies classified from a packaged Spring Boot JAR, when present.
func (c *Configuration) PackagedDependencies() *Dependencies {
	if c == nil || c.packaged == nil {
		return nil
	}
	deps := *c.packaged
	return &deps
}

type springConfigLoader struct {
	ctx                context.Context
	root               string
	packaged           *springArchive
	environment        map[string]string
	allowPending       bool
	profiles           []string
	values             springProperties
	loading            map[string]bool
	loaded             map[string]bool
	count              int
	overrides          springProperties
	configServerImport bool
}

const hikariPropertiesPrefix = "spring.datasource.hikari.data-source-properties"

var errPendingSpringSelection = errors.New("Spring configuration selection awaits deployment values")

func springPropertyKey(key string) string {
	if bracket := strings.IndexByte(key, '['); bracket >= 0 &&
		compactSpringKey(key[:bracket]) == compactSpringKey(hikariPropertiesPrefix) {
		return compactSpringKey(hikariPropertiesPrefix) + ":" +
			strings.TrimSuffix(key[bracket+1:], "]")
	}
	parts := strings.SplitN(key, ".", 5)
	if len(parts) == 5 && compactSpringKey(strings.Join(parts[:4], ".")) == compactSpringKey(hikariPropertiesPrefix) {
		return compactSpringKey(hikariPropertiesPrefix) + ":" + parts[4]
	}
	return compactSpringKey(key)
}

func normalizeSpringProperties(raw springProperties) (springProperties, error) {
	result := springProperties{}
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		canonical := springPropertyKey(key)
		if existing, present := result[canonical]; present && existing != raw[key] {
			return nil, configurationError("Spring property aliases in one source contain conflicting values")
		}
		result[canonical] = raw[key]
	}
	if err := validateNoMixedListRepresentation(result); err != nil {
		return nil, err
	}
	return result, nil
}

func indexedPropertyBase(canonicalKey string) (string, bool) {
	if strings.Contains(canonicalKey, ":") || !strings.HasSuffix(canonicalKey, "]") {
		return "", false
	}
	open := strings.LastIndexByte(canonicalKey, '[')
	if open <= 0 {
		return "", false
	}
	index := canonicalKey[open+1 : len(canonicalKey)-1]
	if index == "" {
		return "", false
	}
	if _, err := strconv.ParseUint(index, 10, 32); err != nil {
		return "", false
	}
	return canonicalKey[:open], true
}

func validateNoMixedListRepresentation(props springProperties) error {
	for key := range props {
		if base, isIndexed := indexedPropertyBase(key); isIndexed {
			if _, hasScalar := props[base]; hasScalar {
				return configurationError(
					"Spring list property in one source contains conflicting scalar and indexed values",
				)
			}
		}
	}
	return nil
}

// mergeSpringProperties merges higher-priority src into dst, replacing any lower-priority
// scalar or indexed list entries for properties redefined in src.
func mergeSpringProperties(dst, src springProperties) {
	replacedBases := make(map[string]bool, len(src))
	for key := range src {
		replacedBases[key] = true
		if base, isIndexed := indexedPropertyBase(key); isIndexed {
			replacedBases[base] = true
		}
	}
	for key := range dst {
		if replacedBases[key] {
			delete(dst, key)
			continue
		}
		if base, isIndexed := indexedPropertyBase(key); isIndexed && replacedBases[base] {
			delete(dst, key)
		}
	}
	maps.Copy(dst, src)
}

func compactSpringKey(key string) string {
	return strings.ToLower(strings.NewReplacer(".", "", "-", "", "_", "").Replace(key))
}

func (p springProperties) get(key string) (string, bool) {
	value, present := p[springPropertyKey(key)]
	return value, present
}

func (p springProperties) list(key string) []string {
	var result []string
	for _, item := range p.rawList(key) {
		result = append(result, splitSpringList(item)...)
	}
	return result
}

func (p springProperties) rawList(key string) []string {
	var result []string
	if value, present := p.get(key); present && strings.TrimSpace(value) != "" {
		result = append(result, value)
	}
	for i := 0; ; i++ {
		item, found := p.get(fmt.Sprintf("%s[%d]", key, i))
		if !found {
			break
		}
		if strings.TrimSpace(item) != "" {
			result = append(result, item)
		}
	}
	return result
}

func splitSpringList(value string) []string {
	var result []string
	for part := range strings.SplitSeq(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}

// LoadConfiguration loads and normalizes effective Spring Boot configuration from source or JAR inputs.
func LoadConfiguration(ctx context.Context, input ConfigInput) (*Configuration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input.Root == "" {
		return nil, configurationError("a Spring service project directory is required")
	}
	root, err := filepath.Abs(input.Root)
	if err != nil {
		return nil, configurationError("the Spring service project directory cannot be resolved")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, configurationError("the Spring service project directory is unavailable")
	}
	var packaged *springArchive
	if input.JarPath != "" {
		packaged, err = openSpringArchive(input.JarPath)
		if err != nil {
			return nil, err
		}
		defer packaged.reader.Close()
	}
	overrides, err := springConfigOverrides(input.Environment)
	if err != nil {
		return nil, err
	}
	var profiles []string
	initial := true
	seen := map[string]bool{}
	for range 24 {
		loader := &springConfigLoader{
			ctx: ctx, root: root, packaged: packaged, environment: input.Environment,
			allowPending: input.AllowPending, profiles: profiles, values: springProperties{},
			loading: map[string]bool{}, loaded: map[string]bool{},
			overrides: overrides,
		}
		if err := loader.loadLocations(overrides); err != nil {
			if errors.Is(err, errPendingSpringSelection) {
				configuration := &Configuration{
					properties: overrides, overrides: overrides, environment: input.Environment,
					selectionPending: true, allowPending: true,
					configServerImport: loader.configServerImport,
				}
				if packaged != nil {
					configuration.packaged = &packaged.dependencies
				}
				return configuration, nil
			}
			return nil, err
		}
		mergeSpringProperties(loader.values, overrides)
		configuration := &Configuration{
			properties: loader.values, overrides: overrides,
			environment: input.Environment, allowPending: input.AllowPending,
			configServerImport: loader.configServerImport,
		}
		if packaged != nil {
			configuration.packaged = &packaged.dependencies
		}
		next, err := configuration.activeProfiles()
		if err != nil {
			return nil, err
		}
		if configuration.selectionPending {
			return configuration, nil
		}
		if !initial && slices.Equal(profiles, next) {
			configuration.profiles = next
			return configuration, nil
		}
		fingerprint := strings.Join(next, "\x00")
		if seen[fingerprint] {
			return nil, configurationError("Spring profile selection contains a cycle")
		}
		seen[fingerprint] = true
		profiles = next
		initial = false
	}
	return nil, configurationError("Spring profile selection exceeds the supported depth")
}

func springConfigOverrides(environment map[string]string) (springProperties, error) {
	result := springProperties{}
	for _, key := range slices.Sorted(maps.Keys(environment)) {
		if compactSpringKey(key) == compactSpringKey("SPRING_APPLICATION_JSON") &&
			strings.TrimSpace(environment[key]) != "" {
			return nil, configurationError(
				"SPRING_APPLICATION_JSON overrides are unsupported; " +
					"configure Spring properties using standard environment variables",
			)
		}
		if strings.HasPrefix(compactSpringKey(key), compactSpringKey(hikariPropertiesPrefix)) {
			return nil, configurationError("Hikari driver map environment names cannot preserve case-sensitive driver keys")
		}
		canonical := springPropertyKey(springEnvironmentPropertyKey(key))
		if existing, present := result[canonical]; present && existing != environment[key] {
			return nil, configurationError("Spring environment aliases contain conflicting values")
		}
		result[canonical] = environment[key]
	}
	if err := validateNoMixedListRepresentation(result); err != nil {
		return nil, err
	}
	return result, nil
}

func springEnvironmentPropertyKey(key string) string {
	if !strings.Contains(key, "_") {
		return key
	}
	var result strings.Builder
	for i, part := range strings.Split(strings.ToLower(key), "_") {
		if _, err := strconv.ParseUint(part, 10, 32); err == nil {
			result.WriteString("[" + part + "]")
		} else {
			if i != 0 {
				result.WriteByte('.')
			}
			result.WriteString(part)
		}
	}
	return result.String()
}

func (l *springConfigLoader) loadLocations(overrides springProperties) error {
	overrides = maps.Clone(overrides)
	for key, value := range overrides {
		for _, selector := range []string{
			"spring.config.name", "spring.config.location", "spring.config.additional-location", "spring.config.import",
		} {
			prefix := springPropertyKey(selector)
			if key == prefix || strings.HasPrefix(key, prefix+"[") {
				resolved, err := l.resolveSelector(value)
				if err != nil {
					return err
				}
				overrides[key] = resolved
				break
			}
		}
	}
	names := overrides.list("spring.config.name")
	if len(names) == 0 {
		names = []string{"application"}
	}
	for _, name := range names {
		if name == "." || name == ".." || strings.ContainsAny(name, `/\:`) {
			return configurationError("spring.config.name must contain simple file names")
		}
	}
	locations := []string{"optional:classpath:/;optional:classpath:/config/"}
	if value, set := overrides.get("spring.config.location"); set {
		locations = splitSpringList(value)
	}
	locations = append(locations, overrides.list("spring.config.additional-location")...)
	for _, group := range locations {
		for _, profile := range append([]string{""}, l.profiles...) {
			for location := range strings.SplitSeq(group, ";") {
				if err := l.loadLocation(location, "", names, profile); err != nil {
					return err
				}
			}
		}
	}
	for _, imported := range overrides.list("spring.config.import") {
		if err := l.loadLocation(imported, "", names, ""); err != nil {
			return err
		}
		for _, profile := range l.profiles {
			if err := l.loadLocation(imported, "", names, profile); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *springConfigLoader) loadLocation(location, relative string, names []string, profile string) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	var err error
	location, err = l.resolveSelector(location)
	if err != nil {
		return err
	}
	optional := strings.HasPrefix(location, "optional:")
	location = strings.TrimPrefix(location, "optional:")
	if strings.HasPrefix(location, "configserver:") {
		disabled, disableErr := l.configServerDisabled()
		if disableErr != nil {
			return disableErr
		}
		if disabled {
			return nil
		}
		if err := validateConfigServerLocation(strings.TrimPrefix(location, "configserver:")); err != nil {
			return err
		}
		l.configServerImport = true
		return nil
	}
	if strings.HasSuffix(location, "/") {
		path, err := l.resolveFile(location, relative)
		if err != nil {
			return err
		}
		if l.packaged != nil && strings.HasPrefix(path, "classpath:/") {
			if !l.packaged.directory(strings.TrimPrefix(path, "classpath:/")) {
				if optional {
					return nil
				}
				return configurationError("a required packaged Spring configuration directory is missing")
			}
		} else {
			info, err := os.Stat(path)
			if optional && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil || !info.IsDir() {
				return configurationError("a required Spring configuration directory is missing")
			}
		}
		for _, name := range names {
			for _, extension := range []string{".yaml", ".yml", ".properties"} {
				filename := location + profileFileName(name+extension, profile)
				if err := l.loadFile(filename, relative, true, profile != ""); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return l.loadFile(profileFileName(location, profile), relative, optional || profile != "", profile != "")
}

func validateConfigServerLocation(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return nil
	}
	for entry := range strings.SplitSeq(trimmed, ",") {
		candidate := strings.TrimSpace(entry)
		if candidate == "" {
			return configurationError("a Spring Cloud Config Server import URL is invalid")
		}
		parsed, err := url.Parse(candidate)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
			parsed.Hostname() == "" || parsed.Opaque != "" {
			return configurationError("a Spring Cloud Config Server import URL is invalid")
		}
	}
	return nil
}

func (l *springConfigLoader) configServerDisabled() (bool, error) {
	raw, present := l.overrides.get("spring.cloud.config.enabled")
	if !present {
		raw, present = l.values.get("spring.cloud.config.enabled")
	}
	if !present {
		return false, nil
	}
	resolved, err := l.resolveSelector(raw)
	if err != nil {
		return false, err
	}
	enabled, err := springBoolean(resolved)
	if err != nil {
		return false, err
	}
	return !enabled, nil
}

func (c *Configuration) hasOverride(keys ...string) bool {
	if c == nil || c.overrides == nil {
		return false
	}
	for _, key := range keys {
		if value, present := c.overrides.get(key); present && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func (l *springConfigLoader) resolveSelector(value string) (string, error) {
	properties := maps.Clone(l.values)
	mergeSpringProperties(properties, l.overrides)
	config := &Configuration{properties: properties, environment: l.environment}
	resolved, err := config.expand(value, l.allowPending, map[string]bool{})
	if err != nil {
		return "", err
	}
	if strings.Contains(resolved, "${") {
		return "", errPendingSpringSelection
	}
	return resolved, nil
}

func profileFileName(name, profile string) string {
	if profile == "" {
		return name
	}
	extension := filepath.Ext(name)
	return strings.TrimSuffix(name, extension) + "-" + profile + extension
}

func matchesSimpleProfileList(expressions, profiles []string) (bool, error) {
	for _, expression := range expressions {
		for part := range strings.SplitSeq(expression, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				return false, errors.New("empty Spring profile activation expression")
			}
			if strings.ContainsAny(token, "()&|") {
				return false, errors.New("complex Spring profile expressions are not supported")
			}
			name, negated := strings.CutPrefix(token, "!")
			name = strings.TrimSpace(name)
			if name == "" || strings.ContainsAny(name, " \t!") {
				return false, errors.New("invalid Spring profile name")
			}
			active := slices.Contains(profiles, name)
			if (negated && !active) || (!negated && active) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (l *springConfigLoader) loadFile(location, relative string, optional, profileSpecific bool) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	path, err := l.resolveFile(location, relative)
	if err != nil {
		return err
	}
	if l.loading[path] {
		return configurationError("Spring configuration imports contain a cycle")
	}
	if l.loaded[path] {
		return nil
	}
	data, err := l.readFile(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	l.count++
	if l.count > 128 {
		return configurationError("Spring configuration imports exceed the supported file count")
	}
	documents, err := decodeSpringDocuments(path, data)
	if err != nil {
		return err
	}
	l.loading[path] = true
	defer delete(l.loading, path)
	for _, document := range documents {
		if profileSpecific {
			for key := range document {
				if key == "spring.profiles.active" || key == "spring.profiles.include" {
					return configurationError("profile-specific files cannot change active profiles")
				}
			}
		}
		normalized, err := normalizeSpringProperties(springProperties(document))
		if err != nil {
			return err
		}
		if expressions := normalized.rawList("spring.config.activate.on-profile"); len(expressions) > 0 {
			if l.profiles == nil {
				continue
			}
			selected, err := matchesSimpleProfileList(expressions, l.profiles)
			if err != nil {
				return configurationError("a Spring profile activation expression is invalid")
			}
			if !selected {
				continue
			}
			for key := range document {
				if key == "spring.profiles.active" || key == "spring.profiles.include" {
					return configurationError("profile-activated documents cannot change active profiles")
				}
			}
		}
		if _, present := normalized.get("spring.config.activate.on-cloud-platform"); present {
			return configurationError("cloud-platform activated Spring documents require runtime configuration evidence")
		}
		mergeSpringProperties(l.values, normalized)
		for _, imported := range normalized.list("spring.config.import") {
			if err := l.loadLocation(imported, path, []string{"application"}, ""); err != nil {
				return err
			}
			for _, profile := range l.profiles {
				if err := l.loadLocation(imported, path, []string{"application"}, profile); err != nil {
					return err
				}
			}
		}
	}
	l.loaded[path] = true
	return nil
}

func (l *springConfigLoader) resolveFile(location, relative string) (string, error) {
	if l.packaged != nil && (strings.HasPrefix(location, "classpath:") ||
		(!strings.Contains(location, ":") && strings.HasPrefix(relative, "classpath:/"))) {
		return springArchiveResource(location, relative)
	}
	var path string
	switch {
	case strings.HasPrefix(location, "classpath:"):
		path = filepath.Join(l.root, "src", "main", "resources",
			filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(location, "classpath:"), "/")))
	case strings.HasPrefix(location, "file:"):
		return "", configurationError("external container files are not mapped to verified packaged configuration")
	case strings.Contains(location, ":"):
		return "", configurationError("remote or custom Spring configuration imports are not supported")
	case relative != "":
		path = filepath.Join(filepath.Dir(relative), filepath.FromSlash(location))
	default:
		return "", configurationError("Spring configuration locations require classpath: or file:")
	}
	path = filepath.Clean(path)
	if !osutil.IsPathContained(l.root, path) || strings.Contains(location, "*") {
		return "", configurationError("a Spring configuration path is unsupported or outside the service project")
	}
	return path, nil
}

func (l *springConfigLoader) readFile(path string) ([]byte, error) {
	if l.packaged != nil && strings.HasPrefix(path, "classpath:/") {
		return l.packaged.read(strings.TrimPrefix(path, "classpath:/"))
	}
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil || !osutil.IsPathContained(l.root, resolved) {
		return nil, configurationError("a Spring configuration file is unavailable or outside the service project")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, configurationError("a required Spring configuration file cannot be read")
	}
	data, readErr := ReadConfigurationData(file)
	return data, errors.Join(readErr, file.Close())
}

func decodeSpringDocuments(path string, data []byte) ([]map[string]string, error) {
	if strings.HasSuffix(path, ".properties") {
		documents, err := parseSpringProperties(string(data))
		if err != nil {
			return nil, configurationError("invalid Spring properties configuration")
		}
		return documents, nil
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var documents []map[string]string
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, configurationError("invalid Spring YAML configuration")
		}
		properties := springProperties{}
		if err := flattenSpringValues("", document, properties); err != nil {
			return nil, err
		}
		documents = append(documents, map[string]string(properties))
	}
	return documents, nil
}

func flattenSpringValues(prefix string, value any, properties springProperties) error {
	switch typed := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			path := key
			if prefix != "" {
				path = prefix + "." + key
				if compactSpringKey(prefix) == compactSpringKey(hikariPropertiesPrefix) {
					path = prefix + "[" + key + "]"
				} else if strings.HasPrefix(prefix, hikariPropertiesPrefix+"[") && strings.HasSuffix(prefix, "]") {
					path = strings.TrimSuffix(prefix, "]") + "." + key + "]"
				}
			}
			if err := flattenSpringValues(path, typed[key], properties); err != nil {
				return err
			}
		}
	case []any:
		if len(typed) == 0 {
			properties[prefix] = ""
			return nil
		}
		for i, item := range typed {
			if err := flattenSpringValues(fmt.Sprintf("%s[%d]", prefix, i), item, properties); err != nil {
				return err
			}
		}
	case nil:
		properties[prefix] = ""
	case string, bool, int, int64, uint64, float64:
		properties[prefix] = fmt.Sprint(typed)
	default:
		return configurationError("Spring configuration contains unsupported YAML values")
	}
	return nil
}

func (c *Configuration) resolveSelectorList(key string) ([]string, bool, error) {
	var resolved []string
	for _, raw := range c.properties.rawList(key) {
		expanded, err := c.expand(raw, c.allowPending, map[string]bool{key: true})
		if err != nil {
			return nil, false, err
		}
		if strings.Contains(expanded, "${") {
			return nil, true, nil
		}
		resolved = append(resolved, splitSpringList(expanded)...)
	}
	return resolved, false, nil
}

func (c *Configuration) activeProfiles() ([]string, error) {
	groupPrefix := compactSpringKey("spring.profiles.group.")
	for key := range c.properties {
		if strings.HasPrefix(key, groupPrefix) {
			return nil, configurationError(
				"spring.profiles.group declarations are unsupported; " +
					"list active profiles explicitly in spring.profiles.active",
			)
		}
	}
	profiles, pending, err := c.resolveSelectorList("spring.profiles.active")
	if err != nil {
		return nil, err
	}
	if pending {
		c.selectionPending = true
		return nil, nil
	}
	if len(profiles) == 0 {
		profiles, pending, err = c.resolveSelectorList("spring.profiles.default")
		if err != nil {
			return nil, err
		}
		if pending {
			c.selectionPending = true
			return nil, nil
		}
		if len(profiles) == 0 {
			profiles = []string{"default"}
		}
	}
	included, pending, err := c.resolveSelectorList("spring.profiles.include")
	if err != nil {
		return nil, err
	}
	if pending {
		c.selectionPending = true
		return nil, nil
	}
	profiles = append(included, profiles...)
	result := []string{}
	for _, name := range profiles {
		if name == "none" {
			continue
		}
		if name == "" || strings.ContainsAny(name, ` /\!&|(),`) {
			return nil, configurationError("an active Spring profile name is invalid")
		}
		if !slices.Contains(result, name) {
			result = append(result, name)
		}
	}
	return result, nil
}

func (c *Configuration) resolve(key string, pending bool) (string, bool, error) {
	value, present := c.properties.get(key)
	if !present {
		return "", false, nil
	}
	resolved, err := c.expand(value, pending, map[string]bool{key: true})
	return resolved, true, err
}

func (c *Configuration) expand(value string, pending bool, stack map[string]bool) (string, error) {
	if len(stack) > 32 {
		return "", configurationError("Spring property placeholders exceed the supported depth")
	}
	for {
		start := strings.Index(value, "${")
		if start < 0 {
			return value, nil
		}
		depth, end := 1, start+2
		for ; end < len(value) && depth != 0; end++ {
			if strings.HasPrefix(value[end:], "${") {
				depth++
				end++
			} else if value[end] == '}' {
				depth--
			}
		}
		if depth != 0 {
			return "", configurationError("a Spring property placeholder is not closed")
		}
		token := value[start+2 : end-1]
		name, fallback, hasDefault := strings.Cut(token, ":")
		if strings.Contains(name, "${") || name == "" {
			return "", configurationError("a Spring property placeholder name cannot be resolved")
		}
		if stack[name] {
			return "", configurationError("Spring property placeholders contain a cycle")
		}
		replacement, present := c.properties.get(name)
		if !present {
			replacement, present = c.environment[name]
		}
		if !present {
			if !hasDefault {
				if pending {
					return value, nil
				}
				return "", configurationError("a required Spring property placeholder is unresolved")
			}
			replacement = fallback
		}
		stack[name] = true
		replacement, err := c.expand(replacement, pending, stack)
		delete(stack, name)
		if err != nil {
			return "", err
		}
		if strings.Contains(replacement, "${") && pending {
			return value[:start] + replacement + value[end:], nil
		}
		value = value[:start] + replacement + value[end:]
	}
}

func configurationError(message string) error {
	return exterrors.Validation("spring_configuration_unresolved", message,
		"provide unambiguous supported Spring configuration; configuration values are not included in diagnostics")
}

func springBoolean(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "on", "yes", "1":
		return true, nil
	case "false", "off", "no", "0":
		return false, nil
	default:
		return false, configurationError("a Spring authentication boolean is invalid")
	}
}

func springPort(value string) (int, error) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, configurationError("the PostgreSQL datasource port is invalid")
	}
	return port, nil
}
