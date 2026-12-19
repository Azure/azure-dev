// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Maps URL inputs to saved result files and tracks reservations and digests for reuse.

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
	maxURLIndexBytes   = 8 * 1024 * 1024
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
	source.basename = urlBasename(u.Host, u.EscapedPath())
	if path, selector, ok := blobResultPath(u); ok {
		source.identity = "blob:" + strings.ToLower(u.Hostname()) + u.EscapedPath() + "\x00" + selector
		source.blobPath = path
	} else {
		source.identity = "url:" + normalizedURLIdentity(value, u)
		source.basename = urlBasename(normalizedURLAuthority(u), u.EscapedPath())
	}
	return source, nil
}

func urlBasename(authority, escapedPath string) string {
	name := strings.TrimRight(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, authority), "_") + strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, escapedPath)
	return limitURLName(strings.TrimRight(name, " ."))
}

// normalizedURLIdentity rewrites only the authority, keeping raw paths and queries distinct.
func normalizedURLIdentity(value string, u *url.URL) string {
	identity, _, _ := strings.Cut(value, "#")
	schemeEnd := strings.Index(identity, "://")
	if schemeEnd < 0 {
		return identity
	}
	authorityStart := schemeEnd + len("://")
	authorityEnd := len(identity)
	if offset := strings.IndexAny(identity[authorityStart:], "/?"); offset >= 0 {
		authorityEnd = authorityStart + offset
	}
	return identity[:authorityStart] + normalizedURLAuthority(u) + identity[authorityEnd:]
}

// normalizedURLAuthority folds DNS hostnames and omits port 443; IPv6 spellings retain zone-ID case.
func normalizedURLAuthority(u *url.URL) string {
	hostname, port := u.Hostname(), u.Port()
	if strings.Contains(hostname, ":") {
		if port == "443" {
			return strings.TrimSuffix(u.Host, ":443")
		}
		return u.Host
	}
	hostname = strings.ToLower(hostname)
	if port == "443" {
		return hostname
	}
	if port != "" {
		return hostname + ":" + port
	}
	if strings.HasSuffix(u.Host, ":") {
		return hostname + ":"
	}
	return hostname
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
	// stat allows tests to simulate filesystem aliases and inspection failures.
	stat statFunc
}

func (i urlIndex) statFunc() statFunc {
	if i.stat != nil {
		return i.stat
	}
	return os.Stat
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
	if errors.Is(indexErr, fs.ErrNotExist) && keyErr == nil {
		return urlIndexState{}, nil, errors.New(
			"URL index is missing while its private key still exists; restore the matching index and key " +
				"from backups for the original working directory, or use a new working directory to start a fresh URL result scope",
		)
	}
	if indexErr == nil && errors.Is(keyErr, fs.ErrNotExist) {
		return urlIndexState{}, nil, errors.New(
			"URL index key is missing while the index still exists; restore the matching index and key " +
				"from backups for the original working directory, or use a new working directory to start a fresh URL result scope",
		)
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

func (i urlIndex) loadForReuseOnly(ctx context.Context) (urlIndexState, []byte, error) {
	// With no index or key, a strict lookup can report a miss without creating the index lock.
	// If either file exists or cannot be inspected, use the normal synchronized read.
	if exists, err := localio.Check(i.path); !exists && err == nil {
		if exists, err := localio.Check(i.keyPath); !exists && err == nil {
			return urlIndexState{}, nil, ctx.Err()
		}
	}
	return i.loadConsistent(ctx)
}

func noIndexedURLResult(path *string) error {
	if path != nil {
		return fmt.Errorf("no indexed URL result at %s; use -u if you want to analyze this URL", localio.QuotePath(*path))
	}
	return errors.New("no indexed URL result in the selected destination; use -u if you want to analyze this URL")
}

// entryKey returns the validated key and only initializes missing state if requested.
func (i urlIndex) entryKey(ctx context.Context, create bool) (_ []byte, err error) {
	lock, err := localio.Lock(ctx, i.path+".lock")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	state, key, err := i.load()
	if err != nil || key != nil || !create {
		return key, err
	}
	key = make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	state.KeyID = resultDigest(key)
	body, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if err := localio.Write(i.keyPath, []byte(hex.EncodeToString(key)), false); err != nil {
		return nil, err
	}
	if err := localio.Write(i.path, body, false); err != nil {
		return nil, err
	}
	return key, nil
}

func readPrivateIndexFile(path string) ([]byte, error) {
	body, info, err := localio.ReadBounded(path, maxURLIndexBytes)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("URL index and key require private permissions")
	}
	return body, nil
}

func (i urlIndex) update(
	ctx context.Context, claiming bool, change func(*urlIndexState, []byte) error,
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
		if !claiming {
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
	size := len(body)
	if claiming {
		// Budget the largest digest transition for every reservation, not just
		// this one: other requests may still be in flight. Publishing Expected
		// replaces Digest; completion switches back to the shorter field.
		for _, entry := range state.Entries {
			switch {
			case entry.Expected != "":
				// Already at (or above, for an older entry with both fields) its peak.
			case entry.Digest != "":
				size += len("expected_digest") - len("digest")
			default:
				size += len(`,"expected_digest":""`) + 2*sha256.Size
			}
		}
	}
	if size > maxURLIndexBytes {
		return errors.New("URL index exceeds its size limit; use a different working directory for new analysis")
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

func (i urlIndex) lockEntry(ctx context.Context, key []byte, source urlSource, scope string) (*os.File, error) {
	// Derive the lock name from the private key; never put the raw URL in a filename.
	id := urlEntryID(key, source, scope)
	return localio.Lock(ctx, filepath.Join(filepath.Dir(i.path), ".cu-url-locks", id))
}

var errURLDestinationOccupied = errors.New("already occupied")

func occupiedURLDestination(path string) error {
	return fmt.Errorf("result destination %s is %w; choose a different destination or move the file",
		localio.QuotePath(path), errURLDestinationOccupied)
}

func (i urlIndex) planEntry(
	ctx context.Context, entries map[string]urlEntry, id string, source urlSource,
	scope, directory, exact string, claimed []string, dryRun bool,
) (urlEntry, error) {
	entry, err := chooseURLEntryWithStat(
		ctx, entries, id, source, directory, exact, claimed, cachedStat(i.statFunc()),
	)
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
			return chooseURLEntryWithStat(
				ctx, state.Entries, freshID, source, directory, exact, claimed, cachedStat(i.statFunc()),
			)
		}
	}
	return entry, err
}

func chooseURLEntry(
	ctx context.Context, entries map[string]urlEntry, id string, source urlSource,
	directory, exact string, claimed []string,
) (urlEntry, error) {
	return chooseURLEntryWithStat(ctx, entries, id, source, directory, exact, claimed, os.Stat)
}

func chooseURLEntryWithStat(
	ctx context.Context, entries map[string]urlEntry, id string, source urlSource,
	directory, exact string, claimed []string, stat statFunc,
) (urlEntry, error) {
	if err := ctx.Err(); err != nil {
		return urlEntry{}, err
	}
	if entry, found := entries[id]; found {
		selected, err := entryForDestination(source, directory, exact, entry)
		if err == nil {
			conflict, conflictErr := urlReservationConflictsWithStat(ctx, entries, id, selected.Path, stat)
			if conflictErr != nil {
				err = conflictErr
			} else if conflict {
				err = urlReservationConflict(selected.Path)
			}
		}
		return selected, err
	}
	used := func(path string, includePlanned bool) (bool, error) {
		conflict, err := urlReservationConflictsWithStat(ctx, entries, id, path, stat)
		if err != nil {
			return false, err
		}
		if conflict {
			return true, nil
		}
		if includePlanned {
			for _, other := range claimed {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				conflict, err := pathsConflictWithSemantics(
					path, true, other, true, localio.DirectoryNameSemantics, stat,
				)
				if err != nil {
					return false, pathDestinationCheckError(err, 0, path, other, plannedByAnotherInput)
				}
				if conflict {
					return true, nil
				}
			}
		}
		exists, err := localio.Check(path)
		if err != nil {
			return false, &destinationCheckError{path: path, stage: "save-result-json", err: err}
		}
		return exists, nil
	}
	if entry := fixedURLEntry(source, directory, exact); entry.Path != "" {
		exists, err := used(entry.Path, false)
		if err != nil {
			return entry, err
		}
		if exists {
			return entry, occupiedURLDestination(entry.Path)
		}
		return entry, nil
	}
	// Reject a reserved ancestor, including an alias of an existing reserved
	// directory, before the serial loop: it would occupy every candidate.
	// Failures keep the serial-0 candidate as the planned destination.
	first := urlEntry{Path: filepath.Join(directory, source.basename) + resultJSONSuffix, Name: source.basename}
	if err := checkURLResultDirectory(ctx, entries, directory, first.Path, stat); err != nil {
		return first, err
	}
	for _, path := range claimed {
		if err := ctx.Err(); err != nil {
			return first, err
		}
		blocked, err := urlResultDirectoryBlocked(path, directory, stat)
		if err != nil {
			return first, pathDestinationCheckError(err, 1, first.Path, path, plannedByAnotherInput)
		}
		if blocked {
			return first, blockedURLResultDirectory(path)
		}
	}
	return firstAvailableURLEntry(ctx, directory, source, func(candidate urlEntry) (bool, error) {
		// Only a confirmed occupant advances the serial; an inspection failure stops.
		return used(candidate.Path, true)
	})
}

func firstAvailableURLEntry(
	ctx context.Context,
	directory string,
	source urlSource,
	occupied func(urlEntry) (bool, error),
) (urlEntry, error) {
	stem := strings.TrimSuffix(source.basename, filepath.Ext(source.basename))
	for serial := 0; ; serial++ {
		if err := ctx.Err(); err != nil {
			return urlEntry{}, err
		}
		name := source.basename
		if serial > 0 {
			name = stem + "_" + strconv.Itoa(serial) + filepath.Ext(source.basename)
		}
		candidate := urlEntry{Path: filepath.Join(directory, name) + resultJSONSuffix, Name: name}
		isOccupied, err := occupied(candidate)
		if err != nil {
			return candidate, err
		}
		if !isOccupied {
			return candidate, nil
		}
	}
}

// entryForDestination uses exact spelling for authority; folded keys are only
// for collision detection. An exact filename does not get its output name from the index.
func entryForDestination(source urlSource, directory, exact string, stored urlEntry) (urlEntry, error) {
	selected := fixedURLEntry(source, directory, exact)
	if selected.Path == "" && filepath.Base(stored.Name) == stored.Name {
		selected = urlEntry{Path: filepath.Join(directory, stored.Name) + resultJSONSuffix, Name: stored.Name}
	}
	if exact == "" && selected.Name != stored.Name {
		return urlEntry{}, errors.New("indexed result path or name does not match the selected destination; " +
			"choose a different result destination")
	}
	if selected.Path != stored.Path {
		// Accept another spelling of the indexed directory entry that maps to
		// the same index ID (a Windows case variant), never a distinct hard link.
		sameEntry, err := localio.SameDirectoryEntry(selected.Path, stored.Path)
		if err != nil {
			return urlEntry{}, &destinationCheckError{path: selected.Path, stage: "save-result-json", err: err}
		}
		if !sameEntry {
			return urlEntry{}, errors.New("indexed result path or name does not match the selected destination; " +
				"choose a different result destination")
		}
		selected.Path = stored.Path
	}
	selected.Digest, selected.Expected = stored.Digest, stored.Expected
	return selected, nil
}

// fixedURLEntry computes paths that do not require index lookup or serial allocation.
func fixedURLEntry(source urlSource, directory, exact string) urlEntry {
	switch {
	case exact != "":
		return urlEntry{Path: exact, Name: source.basename}
	case source.blobPath != "":
		return urlEntry{Path: filepath.Join(directory, source.blobPath) + resultJSONSuffix, Name: source.blobPath}
	default:
		return urlEntry{}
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

func (e urlEntry) completed() bool {
	return e.Expected == "" && e.Digest != ""
}

func (e urlEntry) verifyResult(data []byte) (recoverPending bool, err error) {
	digest := resultDigest(data)
	switch {
	case e.Expected != "" && digest == e.Expected:
		return true, nil
	case e.completed() && digest == e.Digest:
		return false, nil
	default:
		return false, errors.New("saved URL result does not match the index; use -f/--force to analyze again")
	}
}

func urlReservationConflictsWithStat(
	ctx context.Context, entries map[string]urlEntry, id, path string, stat statFunc,
) (bool, error) {
	for key, other := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if key == id {
			continue
		}
		conflict, err := pathsConflictWithSemantics(
			filepath.Clean(path), true, filepath.Clean(other.Path), true,
			localio.DirectoryNameSemantics, stat,
		)
		if err != nil {
			return false, pathDestinationCheckError(err, 0, path, other.Path, reservedByAnotherURL)
		}
		if conflict {
			return true, nil
		}
	}
	return false, nil
}

const (
	reservedByAnotherURL  = "the path reserved by another URL"
	plannedByAnotherInput = "the result destination planned for another input"
)

// pathDestinationCheckError reports the path that failed inspection when this
// input's planned result destination (candidate, or its directory, on side
// candidateSide) was compared with other. URL allocation cannot prove
// separation, so it fails closed. The detail says whether the checked path
// belongs to this input's destination or to the other owner's path.
func pathDestinationCheckError(err error, candidateSide int, candidate, other, otherOwner string) error {
	inspection, ok := errors.AsType[*pathInspectionError](err)
	if !ok {
		return err
	}
	for _, side := range [2]int{candidateSide, 1 - candidateSide} {
		path, cause := inspection.failure(side)
		if cause == nil {
			continue
		}
		detail := fmt.Sprintf("the checked path is part of this input's planned result destination %s, "+
			"compared with %s %s", localio.QuotePath(candidate), otherOwner, localio.QuotePath(other))
		if side != candidateSide {
			detail = fmt.Sprintf("the checked path is part of %s %s, not of this input's planned "+
				"result destination %s", otherOwner, localio.QuotePath(other), localio.QuotePath(candidate))
		}
		return &destinationCheckError{path: path, stage: "save-result-json", err: cause, detail: detail}
	}
	return err
}

func urlReservationConflict(path string) error {
	return fmt.Errorf("destination %s was reserved by another URL; retry with a different destination",
		localio.QuotePath(path))
}

// urlResultDirectoryBlocked reports whether a reserved path is the result
// directory or one of its ancestors, by name or by existing-file identity.
func urlResultDirectoryBlocked(path, directory string, stat statFunc) (bool, error) {
	return pathCovers(path, directory, localio.DirectoryNameSemantics, stat)
}

func blockedURLResultDirectory(path string) error {
	return fmt.Errorf("indexed destination %s blocks URL result allocation; choose a different result directory",
		localio.QuotePath(path))
}

// checkURLResultDirectory rejects a reserved path that names directory or one
// of its ancestors; candidate is the planned destination used in diagnostics.
func checkURLResultDirectory(
	ctx context.Context, entries map[string]urlEntry, directory, candidate string, stat statFunc,
) error {
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		blocked, err := urlResultDirectoryBlocked(entry.Path, directory, stat)
		if err != nil {
			return pathDestinationCheckError(err, 1, candidate, entry.Path, reservedByAnotherURL)
		}
		if blocked {
			return blockedURLResultDirectory(entry.Path)
		}
	}
	return nil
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
	stat := cachedStat(i.statFunc())
	err := i.update(ctx, true, func(state *urlIndexState, key []byte) error {
		id := urlEntryID(key, source, scope)
		entry, found := state.Entries[id]
		if found && !serialNames && entry.Path != desired.Path {
			return errors.New("indexed result path changed; choose a different result destination")
		}
		if !found && serialNames {
			dir := filepath.Dir(desired.Path)
			first := urlEntry{Path: filepath.Join(dir, source.basename) + resultJSONSuffix, Name: source.basename}
			if err := checkURLResultDirectory(ctx, state.Entries, dir, first.Path, stat); err != nil {
				reservation.entry = first // The planned serial-0 destination, as in planning.
				return err
			}
			candidate, err := firstAvailableURLEntry(ctx, dir, source, func(candidate urlEntry) (bool, error) {
				conflict, err := urlReservationConflictsWithStat(ctx, state.Entries, id, candidate.Path, stat)
				if err != nil {
					return false, err
				}
				if conflict {
					return true, nil
				}
				exists, err := localio.Check(candidate.Path)
				if err != nil {
					return false, &destinationCheckError{
						path: candidate.Path, stage: "save-result-json", err: err,
					}
				}
				return exists, nil
			})
			if err != nil {
				reservation.entry = candidate
				return err
			}
			desired = candidate
		}
		if !found {
			if !serialNames {
				conflict, err := urlReservationConflictsWithStat(ctx, state.Entries, id, desired.Path, stat)
				if err != nil {
					reservation.entry = desired
					return err
				}
				if conflict {
					return urlReservationConflict(desired.Path)
				}
				exists, err := localio.Check(desired.Path)
				if err != nil {
					reservation.entry = desired
					return &destinationCheckError{
						path: desired.Path, stage: "save-result-json", err: err,
					}
				}
				if exists {
					return fmt.Errorf("destination %s is already occupied; move the file or choose another destination",
						localio.QuotePath(desired.Path))
				}
			}
			entry = desired
			state.Entries[id] = entry
		} else {
			conflict, err := urlReservationConflictsWithStat(ctx, state.Entries, id, entry.Path, stat)
			if err != nil {
				return err
			}
			if conflict {
				return urlReservationConflict(entry.Path)
			}
		}
		reservation.id, reservation.entry = id, entry
		return nil
	})
	return reservation, err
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
				warning = fmt.Sprintf("Replaced unverified URL result %s.", localio.QuotePath(path))
			}
		}
	}
	next := r.entry
	next.Expected, next.Digest = resultDigest(data), ""
	if err := r.setEntry(ctx, next); err != nil {
		return "", fmt.Errorf("record the expected digest for %s: %w", localio.QuotePath(path), err)
	}
	if err := localio.Write(path, data, replace); err != nil {
		return "", fmt.Errorf("publish result %s: %w", localio.QuotePath(path), err)
	}
	if err := r.complete(ctx); err != nil {
		return warning, fmt.Errorf("result saved to %s but the URL index could not be completed; use -u: %w",
			localio.QuotePath(path), err)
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
