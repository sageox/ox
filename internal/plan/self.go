package plan

import (
	"cmp"
	"strings"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/repotools"
)

// selfNames is the running coworker's identity, kept in the two spellings
// their work is filed under. A collision or expert-routing badge exists to tell
// the plan's author about someone else's work. The author's own murmurs and
// commits tell them nothing, so enrichment leaves them out. On a team of one
// that is every one of them.
//
// The two spellings are never mixed, because each one only means something
// against its own kind of name:
//   - a murmur's principal is an account name ("sam-solo") of one type, human or
//     AI coworker; two principals are the same only when both are the same, so
//     "john-doe" and "johndoe" stay two people, and so do a human "sam" and
//     the AI coworker "sam".
//   - a commit's author is a git name ("Sam Solo"); an email's local part or a
//     first name must not make some other author the coworker.
type selfNames struct {
	principals map[string]struct{}
	authors    map[string]struct{}
}

// selfResolver names the coworker running in gitRoot. A variable so tests can
// name one without touching the machine's git config or sign-in.
var selfResolver = localSelfNames

// localSelfNames reads the coworker's names from local sources only: the git
// identity, $USER, and the sign-in already on this machine. Enrichment makes no
// network call, so a team token's coworker is known only once this machine has
// fetched its metadata before.
func localSelfNames(gitRoot string) selfNames {
	var self selfNames
	if g, err := repotools.DetectGitIdentity(); err == nil && g != nil {
		self.addAuthor(g.Name)
		self.addPrincipal(g.Slug())
	}
	self.addPrincipal(identity.LocalAttributionUsername())
	self.addTyped(accountPrincipal(gitRoot))
	return self
}

// accountPrincipal returns the type and id of the principal the daemon stamps
// on the murmurs it writes for the coworker's own edits. Reads the stored
// sign-in and the cached team token answer; never asks the server.
func accountPrincipal(gitRoot string) (kind, id string) {
	ep := endpoint.GetForProject(gitRoot)
	coworker, _ := auth.CachedTeamCoworker(ep)
	token, _ := auth.GetTokenForEndpoint(ep)
	return signedInPrincipal(coworker, token)
}

// signedInPrincipal is the principal a sign-in writes murmurs as, the way the
// daemon names it: the AI coworker a team token acts as, else the signed-in
// account's email without its domain, else its name. "" when nobody is signed
// in.
func signedInPrincipal(coworker *auth.Coworker, token *auth.StoredToken) (kind, id string) {
	if coworker != nil {
		return principalAI, coworker.Username()
	}
	if token == nil {
		return principalHuman, ""
	}
	name := cmp.Or(token.UserInfo.Email, token.UserInfo.Name)
	if i := strings.IndexByte(name, '@'); i > 0 {
		name = name[:i]
	}
	return principalHuman, name
}

// Murmur principal types, as ledger.MurmurFile.PrincipalType spells them. An
// untyped murmur predates the field and is a person's.
const (
	principalHuman = "human"
	principalAI    = "ai"
)

// addPrincipal records the id a person's murmurs carry. Empty and the
// "anonymous" placeholder are skipped: they would make every unattributed
// murmur the coworker's.
func (s *selfNames) addPrincipal(id string) { s.addTyped(principalHuman, id) }

// addAIPrincipal records the id the murmurs of the AI coworker a team token
// acts as carry.
func (s *selfNames) addAIPrincipal(id string) { s.addTyped(principalAI, id) }

func (s *selfNames) addTyped(kind, id string) {
	key := principalKey(id)
	if key == "" || key == "anonymous" {
		return
	}
	if s.principals == nil {
		s.principals = map[string]struct{}{}
	}
	s.principals[kind+"\x00"+key] = struct{}{}
}

// addAuthor records the git author name the coworker's commits carry.
func (s *selfNames) addAuthor(name string) {
	key := authorKey(name)
	if key == "" || key == "anonymous" {
		return
	}
	if s.authors == nil {
		s.authors = map[string]struct{}{}
	}
	s.authors[key] = struct{}{}
}

// ownsMurmur reports whether m was written by the coworker: its principal has
// the coworker's id AND the coworker's type. A person named "sam" and an AI
// coworker named "sam" are two principals, and a murmur from outside the team
// is nobody's here.
func (s selfNames) ownsMurmur(m ledger.MurmurFile) bool {
	var kind string
	switch strings.ToLower(strings.TrimSpace(m.PrincipalType)) {
	case "", principalHuman:
		kind = principalHuman
	case principalAI:
		kind = principalAI
	default:
		return false
	}
	key := principalKey(m.PrincipalID)
	if key == "" {
		return false
	}
	_, ok := s.principals[kind+"\x00"+key]
	return ok
}

// withoutOwnMurmurs drops the murmurs the coworker wrote.
func withoutOwnMurmurs(murmurs []ledger.MurmurFile, self selfNames) []ledger.MurmurFile {
	var out []ledger.MurmurFile
	for _, m := range murmurs {
		if self.ownsMurmur(m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// isAuthor reports whether name is the coworker's git author name.
func (s selfNames) isAuthor(name string) bool {
	key := authorKey(name)
	if key == "" {
		return false
	}
	_, ok := s.authors[key]
	return ok
}

// principalKey compares principal ids by spelling, ignoring case. Separators
// count: "john-doe" and "johndoe" are different accounts.
func principalKey(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

// authorKey compares git author names ignoring case and the width of the
// spaces between words. Separators other than whitespace still count.
func authorKey(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

// withoutSelf drops the annotations whose Expert the coworker owns, as decided
// by isSelf. Expert is the teammate a badge points at: here the dominant
// committer. An annotation with no Expert names nobody and stays. A nil isSelf
// drops nothing.
func withoutSelf(anns []Annotation, isSelf func(string) bool) []Annotation {
	if isSelf == nil {
		return anns
	}
	var out []Annotation
	for _, a := range anns {
		if isSelf(a.Expert) {
			continue
		}
		out = append(out, a)
	}
	return out
}
