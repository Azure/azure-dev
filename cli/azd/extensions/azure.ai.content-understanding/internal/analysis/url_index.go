// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"azure.ai.content-understanding/internal/localio"
)

const (
	urlResultDirectory = "cu-results"
	urlIndexName       = ".cu-url-index.json"
	urlIndexSchema     = "cu-cli/url-index/v1"
	resultJSONSuffix   = ".result.json"
)

type urlSource struct {
	identity string
	label    string
	basename string
	blobPath string
}

var blobAccount = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
var windowsDevice = regexp.MustCompile(`(?i)^(CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])$`)

func describeURL(value string) (urlSource, error) {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.Scheme != "https" || u.User != nil {
		return urlSource{}, invalid("invalid_input_url", "The remote input URL is invalid.")
	}
	identity, _, _ := strings.Cut(value, "#")
	source := urlSource{identity: "url:" + identity, label: u.Host + u.EscapedPath()}
	source.basename = strings.TrimRight(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, u.Host), "_") + strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, u.EscapedPath())
	source.basename = limitURLName(strings.TrimRight(source.basename, " ."))
	if path, selector, ok := blobResultPath(u); ok {
		source.identity = "blob:" + strings.ToLower(u.Hostname()) + u.EscapedPath() + "\x00" + selector
		source.blobPath = path
	}
	return source, nil
}

func limitURLName(name string) string {
	if name == "" || name == "." || name == ".." {
		return "remote-input"
	}
	stem, _, _ := strings.Cut(name, ".")
	if windowsDevice.MatchString(stem) {
		name = "_" + name
	}
	if len(name) <= 180 {
		return name
	}
	name = name[:180]
	for !utf8.ValidString(name) {
		name = name[:len(name)-1]
	}
	return strings.TrimRight(name, " .")
}

func blobResultPath(u *url.URL) (path, selector string, ok bool) {
	account, matched := strings.CutSuffix(strings.ToLower(u.Hostname()), ".blob.core.windows.net")
	if !matched || !blobAccount.MatchString(account) || (u.Port() != "" && u.Port() != "443") {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(parts) < 2 || parts[0] == "" {
		return "", "", false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", "", false
	}
	suffix := ""
	for name, values := range query {
		if len(values) != 1 {
			return "", "", false
		}
		switch name {
		case "snapshot", "versionid":
			if suffix != "" {
				return "", "", false
			}
			value, err := time.Parse(time.RFC3339Nano, values[0])
			if err != nil {
				return "", "", false
			}
			selector = name + "=" + values[0]
			suffix = "@" + name[:1] + "-" + value.UTC().Format("2006-01-02T15-04-05.0000000Z")
		case "sv", "ss", "srt", "sp", "se", "st", "spr", "sip", "sig", "sr", "si",
			"skoid", "sktid", "skt", "ske", "sks", "skv", "saoid", "suoid", "scid",
			"sdd", "ses", "skdutid":
		default:
			return "", "", false
		}
	}
	for i, part := range parts {
		parts[i] = encodeBlobSegment(part)
	}
	parts[len(parts)-1] += suffix
	return filepath.Join(append([]string{account}, parts...)...), selector, true
}

func encodeBlobSegment(part string) string {
	if part == "" {
		return "~"
	}
	stem, _, _ := strings.Cut(part, ".")
	device := windowsDevice.MatchString(stem)
	const digits = "0123456789ABCDEF"
	var name strings.Builder
	for i := range len(part) {
		b := part[i]
		safe := b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
			b == '-' || b == '_' || b == '.' && i != len(part)-1
		if safe && !(device && i == 0) {
			name.WriteByte(b)
		} else {
			name.WriteByte('%')
			name.WriteByte(digits[b>>4])
			name.WriteByte(digits[b&15])
		}
	}
	return name.String()
}

type urlIndex struct {
	path, keyPath string
	// writeFile allows tests to inject persistence failures at specific update stages.
	writeFile func(string, []byte, bool) error
}

type urlIndexState struct {
	Schema  string              `json:"schema"`
	KeyID   string              `json:"key_id"`
	Entries map[string]urlEntry `json:"entries"`
}

type urlEntry struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Digest   string `json:"digest,omitempty"`
	Expected string `json:"expected_digest,omitempty"`
}

func newURLIndex(workDir, privateDir string) urlIndex {
	return urlIndex{
		path:    filepath.Join(workDir, urlResultDirectory, urlIndexName),
		keyPath: filepath.Join(privateDir, "url-index", resultDigest([]byte(workDir))+".key"),
	}
}

func (i urlIndex) load() (urlIndexState, []byte, error) {
	index, indexErr := readPrivateIndexFile(i.path)
	keyText, keyErr := readPrivateIndexFile(i.keyPath)
	if errors.Is(indexErr, fs.ErrNotExist) && errors.Is(keyErr, fs.ErrNotExist) {
		return urlIndexState{Schema: urlIndexSchema, Entries: map[string]urlEntry{}}, nil, nil
	}
	if indexErr != nil || keyErr != nil {
		return urlIndexState{}, nil, fmt.Errorf("URL index and key must both be accessible: %w",
			errors.Join(indexErr, keyErr))
	}
	key, err := hex.DecodeString(string(keyText))
	if err != nil || len(key) != sha256.Size {
		return urlIndexState{}, nil, errors.New("invalid URL index key")
	}
	var state urlIndexState
	if err := json.Unmarshal(index, &state); err != nil || state.Schema != urlIndexSchema ||
		state.Entries == nil || state.KeyID != resultDigest(key) {
		return urlIndexState{}, nil, errors.New("invalid URL index or mismatched key")
	}
	for id, entry := range state.Entries {
		if !validDigest(id) || !filepath.IsAbs(entry.Path) || !filepath.IsLocal(entry.Name) ||
			(entry.Digest != "" && !validDigest(entry.Digest)) ||
			(entry.Expected != "" && !validDigest(entry.Expected)) {
			return urlIndexState{}, nil, errors.New("invalid URL index entry")
		}
	}
	return state, key, nil
}

func (i urlIndex) loadConsistent(ctx context.Context) (state urlIndexState, key []byte, err error) {
	lock, err := localio.Lock(ctx, i.path+".lock")
	if err != nil {
		return urlIndexState{}, nil, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	return i.load()
}

func (i urlIndex) initialize(ctx context.Context) error {
	lock, err := localio.Lock(ctx, i.path+".lock")
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	state, key, err := i.load()
	if err != nil || key != nil {
		return err
	}
	key = make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	state.KeyID = resultDigest(key)
	body, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := localio.Write(i.keyPath, []byte(hex.EncodeToString(key)), false); err != nil {
		return err
	}
	return localio.Write(i.path, body, false)
}

func readPrivateIndexFile(path string) ([]byte, error) {
	body, info, err := localio.ReadBounded(path, 8*1024*1024)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("URL index and key require private permissions")
	}
	return body, nil
}

func (i urlIndex) update(
	ctx context.Context, initialize bool, change func(*urlIndexState, []byte) error,
) (err error) {
	lock, err := localio.Lock(ctx, i.path+".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	state, key, err := i.load()
	if err != nil {
		return err
	}
	created := key == nil
	if created {
		if !initialize {
			return errors.New("URL index is missing")
		}
		key = make([]byte, sha256.Size)
		if _, err := rand.Read(key); err != nil {
			return err
		}
		state.KeyID = resultDigest(key)
	}
	if err := change(&state, key); err != nil {
		return err
	}
	body, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if created {
		if err := localio.Write(i.keyPath, []byte(hex.EncodeToString(key)), false); err != nil {
			return err
		}
	}
	if i.writeFile != nil {
		return i.writeFile(i.path, body, !created)
	}
	return localio.Write(i.path, body, !created)
}

func urlEntryID(key []byte, source urlSource, scope string) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\x00%s", scope, source.identity)
	return hex.EncodeToString(mac.Sum(nil))
}

func (i urlIndex) lockEntry(ctx context.Context, source urlSource, scope string) (*os.File, error) {
	// This lock name does not depend on the source, which can include credentials,
	// until the private key is available. Initialization uses the index lock.
	_, key, err := i.loadConsistent(ctx)
	if err != nil || key == nil {
		return nil, errors.Join(err, errors.New("URL index is not initialized"))
	}
	id := urlEntryID(key, source, scope)
	return localio.Lock(ctx, filepath.Join(filepath.Dir(i.path), ".cu-url-locks", id))
}

var errURLDestinationOccupied = errors.New("already occupied")

func (i urlIndex) planEntry(
	ctx context.Context, entries map[string]urlEntry, id string, source urlSource,
	scope, directory, exact string, claimed map[string]bool, dryRun bool,
) (urlEntry, error) {
	entry, err := chooseURLEntry(entries, id, source, directory, exact, claimed)
	if dryRun || !errors.Is(err, errURLDestinationOccupied) {
		return entry, err
	}
	// A matching run may have reserved the fixed path after our snapshot but before the file check.
	state, key, loadErr := i.loadConsistent(ctx)
	if loadErr != nil {
		return entry, loadErr
	}
	if key != nil {
		freshID := urlEntryID(key, source, scope)
		if _, found := state.Entries[freshID]; found {
			return chooseURLEntry(state.Entries, freshID, source, directory, exact, claimed)
		}
	}
	return entry, err
}

func chooseURLEntry(
	entries map[string]urlEntry, id string, source urlSource, directory, exact string, claimed map[string]bool,
) (urlEntry, error) {
	if entry, found := entries[id]; found {
		if (exact != "" && urlPathKey(entry.Path, directory) != urlPathKey(exact, directory)) ||
			(exact == "" && urlPathKey(entry.Path, directory) !=
				urlPathKey(filepath.Join(directory, entry.Name)+resultJSONSuffix, directory)) {
			return urlEntry{}, errors.New("indexed result path is outside the selected destination")
		}
		return entry, nil
	}
	used := func(path string, includePlanned bool) (bool, error) {
		if includePlanned && claimed[urlPathKey(path, directory)] {
			return true, nil
		}
		for _, entry := range entries {
			if urlPathKey(entry.Path, directory) == urlPathKey(path, directory) {
				return true, nil
			}
		}
		exists, err := localio.Check(path)
		if err != nil {
			return false, &destinationCheckError{path: path, stage: "save-result-json", err: err}
		}
		return exists, nil
	}
	if exact != "" || source.blobPath != "" {
		name, path := source.basename, exact
		if path == "" {
			name = source.blobPath
			path = filepath.Join(directory, name) + resultJSONSuffix
		}
		entry := urlEntry{Path: path, Name: name}
		exists, err := used(path, false)
		if err != nil {
			return entry, err
		}
		if exists {
			return urlEntry{}, fmt.Errorf("result destination %q is %w; choose a different destination or move the file",
				path, errURLDestinationOccupied)
		}
		return entry, nil
	}
	stem := strings.TrimSuffix(source.basename, filepath.Ext(source.basename))
	for serial := 0; ; serial++ {
		name := source.basename
		if serial > 0 {
			name = stem + "_" + strconv.Itoa(serial) + filepath.Ext(source.basename)
		}
		path := filepath.Join(directory, name) + resultJSONSuffix
		exists, err := used(path, true)
		if err != nil {
			return urlEntry{Path: path, Name: name}, err
		}
		if !exists {
			return urlEntry{Path: path, Name: name}, nil
		}
	}
}

func resultDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validDigest(value string) bool {
	return len(value) == 2*sha256.Size && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) == -1
}

func (e urlEntry) verifyResult(data []byte) (recoverPending bool, err error) {
	digest := resultDigest(data)
	switch {
	case e.Expected != "" && digest == e.Expected:
		return true, nil
	case e.Digest != "" && digest == e.Digest:
		return false, nil
	default:
		return false, errors.New("saved URL result does not match the index; use -f/--force to analyze again")
	}
}

type urlReservation struct {
	index urlIndex
	id    string
	entry urlEntry
}

func (i urlIndex) claim(
	ctx context.Context, source urlSource, scope string, desired urlEntry, serialNames bool,
) (urlReservation, error) {
	reservation := urlReservation{index: i}
	err := i.update(ctx, true, func(state *urlIndexState, key []byte) error {
		id := urlEntryID(key, source, scope)
		entry, found := state.Entries[id]
		if !found && serialNames {
			dir := filepath.Dir(desired.Path)
			dirKey := urlPathKey(dir, dir)
			for _, other := range state.Entries {
				if pathIsAncestor(urlPathKey(other.Path, dir), dirKey) {
					return fmt.Errorf(
						"indexed destination %q blocks URL result allocation; choose a different result directory",
						other.Path,
					)
				}
			}
			stem := strings.TrimSuffix(source.basename, filepath.Ext(source.basename))
			for serial := 0; ; serial++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				name := source.basename
				if serial > 0 {
					name = stem + "_" + strconv.Itoa(serial) + filepath.Ext(source.basename)
				}
				candidate := urlEntry{
					Path: filepath.Join(dir, name) + resultJSONSuffix,
					Name: name,
				}
				occupied := false
				for _, other := range state.Entries {
					if pathsOverlap(urlPathKey(other.Path, dir), urlPathKey(candidate.Path, dir)) ||
						sameExistingFile(other.Path, candidate.Path) {
						occupied = true
						break
					}
				}
				if occupied {
					continue
				}
				exists, err := localio.Check(candidate.Path)
				if err != nil {
					reservation.entry = candidate
					return &destinationCheckError{
						path: candidate.Path, stage: "save-result-json", err: err,
					}
				}
				if exists {
					continue
				}
				desired = candidate
				break
			}
		}
		if !found {
			dir := filepath.Dir(desired.Path)
			for _, other := range state.Entries {
				if pathsOverlap(urlPathKey(other.Path, dir), urlPathKey(desired.Path, dir)) ||
					sameExistingFile(other.Path, desired.Path) {
					return fmt.Errorf("destination %q was reserved by another URL; retry with a different destination",
						desired.Path)
				}
			}
			if !serialNames {
				exists, err := localio.Check(desired.Path)
				if err != nil {
					reservation.entry = desired
					return &destinationCheckError{
						path: desired.Path, stage: "save-result-json", err: err,
					}
				}
				if exists {
					return fmt.Errorf("destination %q is already occupied; move the file or choose another destination",
						desired.Path)
				}
			}
			entry = desired
			state.Entries[id] = entry
		}
		reservation.id, reservation.entry = id, entry
		return nil
	})
	return reservation, err
}

func pathIsAncestor(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && (relative == "." ||
		(relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) &&
			!filepath.IsAbs(relative)))
}

func (r *urlReservation) setEntry(ctx context.Context, entry urlEntry) error {
	err := r.index.update(ctx, false, func(state *urlIndexState, _ []byte) error {
		if state.Entries[r.id] != r.entry {
			return errors.New("URL reservation changed")
		}
		state.Entries[r.id] = entry
		return nil
	})
	if err == nil {
		r.entry = entry
	}
	return err
}

func (r *urlReservation) publishResult(ctx context.Context, data []byte, replace bool) (warning string, err error) {
	path := r.entry.Path
	if replace {
		exists, err := localio.Check(path)
		if err != nil {
			return "", err
		}
		replace = exists
		if exists {
			old, _, readErr := localio.ReadBounded(path, maxSavedResultBytes)
			if _, digestErr := r.entry.verifyResult(old); readErr != nil || digestErr != nil {
				warning = fmt.Sprintf("Replaced unverified URL result %q.", path)
			}
		}
	}
	next := r.entry
	next.Expected = resultDigest(data)
	if err := r.setEntry(ctx, next); err != nil {
		return "", fmt.Errorf("record the expected digest for %q: %w", path, err)
	}
	if err := localio.Write(path, data, replace); err != nil {
		return "", fmt.Errorf("publish result %q: %w", path, err)
	}
	if err := r.complete(ctx); err != nil {
		return warning, fmt.Errorf("result saved to %q but the URL index could not be completed; use -u: %w", path, err)
	}
	return warning, nil
}

func (r *urlReservation) complete(ctx context.Context) error {
	if r.entry.Expected == "" {
		return errors.New("URL reservation has no expected digest")
	}
	next := r.entry
	next.Digest, next.Expected = next.Expected, ""
	return r.setEntry(ctx, next)
}
