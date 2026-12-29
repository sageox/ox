package attestpublication

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sageox/ox/internal/secretguard"
)

// PublishExport holds publication ownership before reading either the journal or
// export. Once journaled, the archived bytes remain authoritative on every retry.
func (publisher Publisher) PublishExport(ctx context.Context, repoID, exportDir, outputDir string) (PublishResult, error) {
	journalPath := filepath.Join(outputDir, "attest-upload.json")
	return withPublicationLock(ctx, journalPath, func(state *publicationState) (PublishResult, error) {
		journal, err := loadJournal(journalPath, state)
		var archive Package
		if errors.Is(err, os.ErrNotExist) {
			archive, err = buildPackage(ctx, exportDir, filepath.Join(outputDir, "attest-run.zip"), state.root)
			if err == nil {
				state.archive, err = state.root.Open("attest-run.zip")
			}
		} else if err == nil {
			// The CLI owns this fixed archive name. A forged journal cannot redirect
			// resume reads to another pathname, even inside the output directory.
			if filepath.Clean(journal.ArchivePath) != filepath.Clean(filepath.Join(outputDir, "attest-run.zip")) {
				return PublishResult{}, errors.New("journaled archive path does not match publication output")
			}
			state.archive, err = state.root.Open("attest-run.zip")
			if err == nil {
				archive, err = packageFromJournalFile(ctx, journal, state.archive)
			}
		}
		if state.archive != nil {
			defer state.archive.Close()
		}
		if err != nil {
			return PublishResult{}, fmt.Errorf("read frozen Attest package: %w", err)
		}
		return publisher.publish(ctx, repoID, journalPath, archive, state)
	})
}

func withPublicationLock(ctx context.Context, journalPath string, publish func(*publicationState) (PublishResult, error)) (PublishResult, error) {
	if err := ctx.Err(); err != nil {
		return PublishResult{}, err
	}
	root, err := openPublicationRoot(filepath.Dir(journalPath))
	if err != nil {
		return PublishResult{}, err
	}
	defer root.Close()
	lock, err := root.OpenFile(filepath.Base(journalPath)+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return PublishResult{}, fmt.Errorf("open publication lock: %w", err)
	}
	defer lock.Close()
	locked, err := lockPublicationFile(lock)
	if err != nil {
		return PublishResult{}, fmt.Errorf("lock attest publication: %w", err)
	}
	if !locked {
		return PublishResult{}, errors.New("another publication owns this output; retry after it finishes")
	}
	// Keep the inode in place; closing its handle releases kernel ownership.
	return publish(&publicationState{root: root})
}

func packageFromJournal(journal Journal) (Package, error) {
	file, err := os.Open(journal.ArchivePath)
	if err != nil {
		return Package{}, err
	}
	defer file.Close()
	return packageFromJournalFile(context.Background(), journal, file)
}

func validateArchiveSecrets(ctx context.Context, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	archive, err := zip.NewReader(file, info.Size())
	if err != nil {
		return err
	}
	for _, entry := range archive.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		reader, err := entry.Open()
		if err != nil {
			return fmt.Errorf("open archive entry for secret scan: %w", err)
		}
		raw, err := io.ReadAll(contextReader{ctx: ctx, r: reader})
		closeErr := reader.Close()
		if err != nil {
			return fmt.Errorf("read archive entry for secret scan: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("close archive entry after secret scan: %w", closeErr)
		}
		var texts [][]byte
		switch entry.Name {
		case runFilename:
			raw, err = runSecretScanContent(raw)
		case screensFilename:
			raw, err = screensSecretScanContent(raw)
		default:
			if pngEntry.MatchString(entry.Name) {
				raw, texts, err = pngSecretScanContent(raw)
			}
		}
		if err != nil {
			return err
		}
		// Do not include entry names or content in errors: either may hold a secret.
		for _, document := range append([][]byte{raw}, texts...) {
			if err := secretguard.ValidateContent(entry.Name, document); err != nil {
				return err
			}
		}
		if decoded, ok := unescapedText(entry.Name, raw); ok {
			if err := secretguard.ValidateContent(entry.Name, decoded); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// A report shows recorded output HTML-escaped, and a log shows a command's JSON
// argument with its quotes backslash-escaped: "access_token" then reaches the
// guard as \&quot;access_token\&quot;, which no rule reads as a name and its
// value. These text entries are scanned a second time as the reader sees them.
var textEntry = regexp.MustCompile(`(?i)\.(?:html?|log|txt|md)$`)

func unescapedText(name string, raw []byte) ([]byte, bool) {
	if !textEntry.MatchString(name) {
		return nil, false
	}
	decoded := []byte(strings.ReplaceAll(html.UnescapeString(string(raw)), `\"`, `"`))
	return decoded, !bytes.Equal(decoded, raw)
}

// Schema-defined identifiers: content keys a generic rule reads as an API key
// from the field name alone. run.json's are checked by its schema before the
// scan; screens.json has none, so each of its keys must be a SHA-256 to be
// renamed, and any other value fails the publish.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

var (
	runIdentifierPaths = map[string]*regexp.Regexp{
		"/.corpus/.key":                  nil,
		"/.corpus/.capabilities/[]/.key": nil,
		"/.corpus/.capabilities/[]/.features/[]/.scenarios/[]/.key":           nil,
		"/.corpus/.capabilities/[]/.features/[]/.rules/[]/.scenarios/[]/.key": nil,
		"/.outcomes/[]/.instance/.scenario_key":                               nil,
	}
	screensIdentifierPaths = map[string]*regexp.Regexp{
		"/.captures/[]/.scenario_key": sha256Hex,
		"/.steps/[]/.scenario_key":    sha256Hex,
	}
)

// runSecretScanContent gives schema-defined identifiers non-sensitive field
// names in the scan copy only. Their values still receive the full token scan;
// extensions and evidence retain the sensitive-field-name heuristic.
func runSecretScanContent(raw []byte) ([]byte, error) {
	invalid := errors.New("invalid Attest run document for secret scan")
	if err := validateJSON(runSchema, raw); err != nil {
		return nil, invalid
	}
	scanned, err := identifierScanCopy(raw, runIdentifierPaths)
	if err != nil {
		return nil, invalid
	}
	return scanned, nil
}

// screensSecretScanContent does the same for the screens document, whose every
// capture and step carries its scenario's key. Anything but one JSON document
// with SHA-256 keys fails closed.
func screensSecretScanContent(raw []byte) ([]byte, error) {
	scanned, err := identifierScanCopy(raw, screensIdentifierPaths)
	if err != nil {
		return nil, errors.New("invalid Attest screens document for secret scan")
	}
	return scanned, nil
}

// A path names object members ".name" (with "/" and "~" escaped as in JSON
// Pointer) and array items "[]", so no key can spell another location. The
// neutral name is one no producer writes, so a renamed field never collides
// with a sibling and reads as a duplicate.
var pathSegment = strings.NewReplacer("~", "~0", "/", "~1")

const scanIdentifierName = "ox_scan_identifier"

// unusedMemberName is scanIdentifierName, or its first numbered variant, that
// no object in the document already uses as a member name.
func unusedMemberName(raw []byte) (string, error) {
	// Numbers stay text, so a value no float holds (1e400) is not an error here.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		return "", err
	}
	used := map[string]bool{}
	var collect func(any)
	collect = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for name, member := range v {
				used[name] = true
				collect(member)
			}
		case []any:
			for _, item := range v {
				collect(item)
			}
		}
	}
	collect(document)
	name := scanIdentifierName
	for n := 2; used[name]; n++ {
		name = fmt.Sprintf("%s_%d", scanIdentifierName, n)
	}
	return name, nil
}

// identifierScanCopy renames the field-name tokens at the given paths and
// copies every other byte, so no value bytes, duplicate fields, or escapes are
// lost.
func identifierScanCopy(raw []byte, identifiers map[string]*regexp.Regexp) ([]byte, error) {
	neutral, err := unusedMemberName(raw)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var scanned bytes.Buffer
	var copied int64
	var walk func(string) error
	walk = func(path string) error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			for decoder.More() {
				childPath := path + "/[]"
				if token == json.Delim('{') {
					start := decoder.InputOffset()
					key, err := decoder.Token()
					if err != nil {
						return err
					}
					childPath = path + "/." + pathSegment.Replace(key.(string))
					if shape, ok := identifiers[childPath]; ok {
						end := decoder.InputOffset()
						start += int64(bytes.IndexByte(raw[start:end], '"'))
						scanned.Write(raw[copied:start])
						scanned.WriteString(`"` + neutral + `"`)
						copied = end
						if shape != nil {
							// The renamed value is read here, so walk does not see it again.
							value, err := decoder.Token()
							if err != nil {
								return err
							}
							if text, ok := value.(string); !ok || !shape.MatchString(text) {
								return errors.New("identifier is not the shape its schema defines")
							}
							continue
						}
					}
				}
				if err := walk(childPath); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
		}
		return err
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	// One document only: data after it is bytes a reader of the first would skip.
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("data after the JSON document")
	}
	scanned.Write(raw[copied:])
	return scanned.Bytes(), nil
}

func packageFromJournalFile(ctx context.Context, journal Journal, file *os.File) (Package, error) {
	archiveSHA, size, err := hashArchiveFile(ctx, file)
	if err != nil {
		return Package{}, err
	}
	if archiveSHA != journal.Binding.ArchiveSHA256 || size != journal.Binding.ArchiveSizeBytes {
		return Package{}, errors.New("journaled archive changed; refusing to rebuild or resume different bytes")
	}
	archive, err := zip.NewReader(file, size)
	if err != nil {
		return Package{}, err
	}
	read := func(name string) ([]byte, error) {
		entry, err := archive.Open(name)
		if err != nil {
			return nil, err
		}
		defer entry.Close()
		return io.ReadAll(entry)
	}
	manifest, err := read(manifestName)
	if err != nil {
		return Package{}, err
	}
	if digest(manifest) != journal.Binding.ManifestSHA256 {
		return Package{}, errors.New("journaled archive manifest changed")
	}
	if err := validateJSON(manifestSchema, manifest); err != nil {
		return Package{}, fmt.Errorf("validate journaled manifest: %w", err)
	}
	if err := validateManifestSemantics(manifest); err != nil {
		return Package{}, fmt.Errorf("validate journaled manifest semantics: %w", err)
	}
	runRaw, err := read(runFilename)
	if err != nil {
		return Package{}, err
	}
	if err := validateJSON(runSchema, runRaw); err != nil {
		return Package{}, err
	}
	if err := validateRunSemantics(runRaw); err != nil {
		return Package{}, err
	}
	var run RunIdentity
	if err := json.Unmarshal(runRaw, &run); err != nil {
		return Package{}, err
	}
	pkg := Package{Run: run, Manifest: manifest, ManifestSHA256: digest(manifest), ArchivePath: journal.ArchivePath, ArchiveSHA256: archiveSHA, ArchiveSizeBytes: size}
	if err := journal.Matches(pkg); err != nil {
		return Package{}, err
	}
	return pkg, nil
}
