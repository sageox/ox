package plan

import (
	"strings"
	"unicode"

	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/repotools"
)

// selfNames is the set of names the running coworker's own work is filed
// under: the name a murmur carries as its principal, the name git records on a
// commit, and the spellings between. Names are compared in normalized form, so
// "Sam Solo", "sam-solo" and "sam.solo" are one name.
//
// A collision or expert-routing badge exists to tell the plan's author about
// someone else's work. The author's own murmurs and commits tell them nothing,
// so enrichment leaves them out. On a team of one that is every one of them.
type selfNames map[string]struct{}

// selfResolver names the running coworker. A variable so tests can name one
// without touching the machine's git config.
var selfResolver = localSelfNames

// localSelfNames reads the coworker's names from local sources only. Enrichment
// makes no network call, so a token's account is not consulted: a murmur's
// principal id is the git identity's slug (or $USER) except for a team token's
// AI coworker, whose own murmurs are then not recognized and stay badged.
func localSelfNames() selfNames {
	names := selfNames{}
	if g, err := repotools.DetectGitIdentity(); err == nil && g != nil {
		names.add(g.Name)
		names.add(g.Email)
		names.add(emailLocalPart(g.Email))
		names.add(g.Slug())
	}
	names.add(identity.LocalAttributionUsername())
	return names
}

// add records name unless it is empty or the "anonymous" placeholder, which
// would otherwise make every unattributed author the coworker.
func (s selfNames) add(name string) {
	key := normalizeName(name)
	if key == "" || key == "anonymous" {
		return
	}
	s[key] = struct{}{}
}

// has reports whether name is one of the coworker's names. An empty name is
// nobody's.
func (s selfNames) has(name string) bool {
	key := normalizeName(name)
	if key == "" {
		return false
	}
	_, ok := s[key]
	return ok
}

// normalizeName lowercases name and keeps its letters and digits.
func normalizeName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// emailLocalPart returns the part of email before its "@", or "".
func emailLocalPart(email string) string {
	if i := strings.Index(email, "@"); i > 0 {
		return email[:i]
	}
	return ""
}

// withoutSelf drops the annotations whose Expert is the coworker. Expert is the
// teammate a badge points at: the murmur's principal, the open PR's author, the
// dominant committer. An annotation with no Expert names nobody and stays.
func withoutSelf(anns []Annotation, self selfNames) []Annotation {
	if len(self) == 0 {
		return anns
	}
	var out []Annotation
	for _, a := range anns {
		if self.has(a.Expert) {
			continue
		}
		out = append(out, a)
	}
	return out
}
