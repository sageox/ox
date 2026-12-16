package plan

// companion.go — rich HTML companion artifacts carried WITH a plan.
//
// A markdown plan has a hard richness ceiling: interactivity (tabbed views,
// field inspectors, animated timelines) cannot be expressed in prose. When a
// coworker hand-crafts a self-contained interactive HTML page alongside a
// plan, that page must travel WITH the plan — copied into the saved plan's
// ledger dir, listed in meta.json, linked prominently from the rendered page,
// and served by the live review loop — instead of becoming an orphan the
// render competes with.
//
// Companions are stored under a companions/ subdir of the plan dir (and of
// any -o/temp output dir), so the rendered page can link them with one
// uniform relative href ("companions/<name>") that works from file://, from
// a saved ledger render, and from the `ox plan review` server alike.
//
// TRUST BOUNDARY: automatically discovered companions must be regular files
// confined to the plan source directory. All companions are checked for
// secrets before copying, but accepted HTML is otherwise carried byte-for-byte
// (never rewritten or sanitized), like plan markdown (see newMarkdown).
// Artifact mode omits companion links: an artifact is a single self-contained
// page and a relative link would dangle.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sageox/ox/internal/secretguard"
)

// CompanionsDir is the subdirectory (of a plan dir or a render output dir)
// where companion HTML files live.
const CompanionsDir = "companions"

// Companion is the render-time view of one companion artifact: the display
// name and the href the rendered page links to.
type Companion struct {
	Name string
	Href string
}

// CompanionFile pairs a companion's sanitized basename with the source path
// it is copied from — the command layer's carrying shape between detection,
// ledger save, and output emission.
type CompanionFile struct {
	Name    string // sanitized basename, e.g. "deep-dive.html"
	SrcPath string // absolute path of the file to copy
	SrcRoot string // confinement directory for automatic sources; empty for explicit flags
	RelPath string // optional sanitized markdown href path to preserve beside renders
}

// mdLinkRe matches inline markdown links [text](target). Targets are then
// filtered to bare relative .html paths — a URL (scheme or leading slash) or
// an anchor is never a companion candidate.
var mdLinkRe = regexp.MustCompile(`\[[^\]]*\]\(([^()\s]+\.html?)\)`)

// DetectCompanionLinks scans plan markdown for relative links to local .html
// files and resolves them against baseDir (the plan file's directory). Only
// links to regular files confined to baseDir are returned — a dangling or
// escaping link is not a companion. Returns absolute paths, deduped, in document
// order. baseDir == "" (stdin plans have no directory) yields nil.
func DetectCompanionLinks(raw, baseDir string) []string {
	var out []string
	for _, f := range DetectCompanionFiles(raw, baseDir) {
		out = append(out, f.SrcPath)
	}
	return out
}

// DetectCompanionFiles is DetectCompanionLinks with the original markdown href
// path retained, so emitted renders can preserve both the companion card link
// and the author's inline relative link.
func DetectCompanionFiles(raw, baseDir string) []CompanionFile {
	if baseDir == "" {
		return nil
	}
	baseDir, err := filepath.Abs(baseDir)
	if err != nil {
		return nil
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil
	}
	defer root.Close()
	seen := make(map[string]struct{})
	var out []CompanionFile
	for _, m := range mdLinkRe.FindAllStringSubmatch(raw, -1) {
		target := m[1]
		if strings.Contains(target, "://") || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "#") {
			continue
		}
		rel := filepath.Clean(filepath.FromSlash(target))
		if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
			continue
		}
		abs := filepath.Join(baseDir, rel)
		if info, err := root.Stat(rel); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, CompanionFile{Name: CompanionName(abs), SrcPath: abs, SrcRoot: baseDir, RelPath: filepath.ToSlash(rel)})
	}
	return out
}

// CompanionName sanitizes a companion source path to the basename it is
// stored and linked under. Path separators can never survive (basename), and
// a name that could collide with the plan's own artifacts inside the
// companions/ subdir cannot arise — the subdir is the namespace.
func CompanionName(srcPath string) string {
	return filepath.Base(filepath.Clean(srcPath))
}

// readCompanion rechecks confinement at open time, not just during discovery.
// OpenInRoot prevents symlink swaps (including parent components) from escaping
// the source directory. Stat and read use the same descriptor.
func readCompanion(f CompanionFile, maxBytes int64) ([]byte, error) {
	var src *os.File
	var err error
	if f.SrcRoot != "" {
		rel, relErr := filepath.Rel(f.SrcRoot, f.SrcPath)
		if relErr != nil {
			return nil, relErr
		}
		src, err = os.OpenInRoot(f.SrcRoot, rel)
	} else {
		// Explicit --companion paths are user-selected, not repository links.
		src, err = os.Open(f.SrcPath)
	}
	if err != nil {
		return nil, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("companion is not a regular file")
	}
	if maxBytes > 0 {
		if info.Size() > maxBytes {
			return nil, fmt.Errorf("companion exceeds publication scan limit (%d bytes)", maxBytes)
		}
		// Bound the read too: a regular file can grow after Stat.
		data, err := io.ReadAll(io.LimitReader(src, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("companion exceeds publication scan limit (%d bytes)", maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(src)
}

func validateCompanion(f CompanionFile, maxBytes int64) ([]byte, error) {
	data, err := readCompanion(f, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("read companion %q: %w", f.SrcPath, err)
	}
	for _, path := range []string{CompanionsDir + "/" + f.Name, f.RelPath} {
		if path != "" {
			if err := secretguard.ValidateContent(path, data); err != nil {
				return nil, fmt.Errorf("companion %q refused: %w", path, err)
			}
		}
	}
	return data, nil
}

// FilterCompanions returns the subset of files accepted under maxBytes
// (0 disables the size cap, as in CopyCompanionsLocal).
func FilterCompanions(files []CompanionFile, maxBytes int64) []CompanionFile {
	var accepted []CompanionFile
	for _, f := range files {
		if _, err := validateCompanion(f, maxBytes); err == nil {
			accepted = append(accepted, f)
		}
	}
	return accepted
}

// CopyCompanions copies companion files into destDir/companions/, creating
// the subdir on first use. Returns the stored basenames in input order.
// Copies are byte-for-byte — a companion's HTML is never rewritten.
// destDir must exist; all destination operations are confined to it, even
// when an existing directory or file is a symlink. Secrets and oversized files
// are refused before either copy is written. Unreadable/refused files are
// skipped, with their errors returned alongside the successful names.
func CopyCompanions(files []CompanionFile, destDir string) ([]string, error) {
	return copyCompanions(files, destDir, secretguard.PublicationScanLimit)
}

// CopyCompanionsLocal copies companion files next to a local render output.
// It keeps rooted reads and secret validation without applying the Ledger
// publication size limit.
func CopyCompanionsLocal(files []CompanionFile, destDir string) ([]string, error) {
	return copyCompanions(files, destDir, 0)
}

func copyCompanions(files []CompanionFile, destDir string, maxBytes int64) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return nil, fmt.Errorf("open companion destination: %w", err)
	}
	defer root.Close()
	if err := root.MkdirAll(CompanionsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create companions dir: %w", err)
	}
	var names []string
	var copyErr error
	for _, f := range files {
		if !filepath.IsLocal(f.Name) || f.Name == "." || strings.ContainsAny(f.Name, "/\\\x00") {
			return names, errors.Join(copyErr, fmt.Errorf("invalid companion name %q: must be a simple basename", f.Name))
		}
		rel := filepath.FromSlash(f.RelPath)
		if rel != "" && (!filepath.IsLocal(rel) || rel == "." || filepath.Clean(rel) != rel || strings.ContainsAny(f.RelPath, "\\\x00")) {
			return names, errors.Join(copyErr, fmt.Errorf("invalid companion link %q: must be a clean relative path", f.RelPath))
		}
		data, err := validateCompanion(f, maxBytes)
		if err != nil {
			copyErr = errors.Join(copyErr, err)
			continue
		}
		dst := filepath.Join(CompanionsDir, f.Name)
		if err := root.WriteFile(dst, data, 0o644); err != nil {
			return names, errors.Join(copyErr, fmt.Errorf("write companion %q: %w", f.Name, err))
		}
		if rel != "" && rel != dst {
			if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
				return names, errors.Join(copyErr, fmt.Errorf("create companion link dir %q: %w", f.RelPath, err))
			}
			if _, err := root.Stat(rel); err == nil {
				names = append(names, f.Name)
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return names, errors.Join(copyErr, fmt.Errorf("stat companion link %q: %w", f.RelPath, err))
			}
			if err := root.WriteFile(rel, data, 0o644); err != nil {
				return names, errors.Join(copyErr, fmt.Errorf("write companion link %q: %w", f.RelPath, err))
			}
		}
		names = append(names, f.Name)
	}
	return names, copyErr
}

// RecordCompanions merges companion basenames into a saved plan's meta.json
// (deduped, order-preserving) under the meta flock. No-op when the plan has
// no meta.json yet or names is empty.
func RecordCompanions(planDir string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	return MutatePlanMeta(context.Background(), planDir, func(m *Meta) (*Meta, error) {
		if m == nil {
			return nil, nil
		}
		seen := make(map[string]struct{}, len(m.Companions))
		for _, n := range m.Companions {
			seen[n] = struct{}{}
		}
		for _, n := range names {
			if _, ok := seen[n]; ok {
				continue
			}
			seen[n] = struct{}{}
			m.Companions = append(m.Companions, n)
		}
		return m, nil
	})
}

// CompanionRefs projects stored companion basenames into the render-time
// Companion list. The href is the uniform relative "companions/<name>" that
// resolves next to plan.html in the ledger dir, next to an -o/temp output,
// and against the review server's /companions/ route.
func CompanionRefs(names []string) []Companion {
	var out []Companion
	for _, n := range names {
		if n == "" || n != filepath.Base(n) {
			continue // defensive: a stored name must be a bare basename
		}
		out = append(out, Companion{Name: n, Href: CompanionsDir + "/" + n})
	}
	return out
}
