package store

import (
	"database/sql/driver"
	"regexp"

	lru "github.com/hashicorp/golang-lru/v2"
	"modernc.org/sqlite"
)

// compiledRegexps caches REGEXP patterns: SQLite calls regexp() once per row,
// and a search applies one pattern to every row it scans.
var compiledRegexps, _ = lru.New[string, *regexp.Regexp](64)

// SQLite parses `X REGEXP Y` as regexp(Y, X) but ships no regexp() function,
// so without this every regex search that codedb runs in SQL (calls:,
// calledby:, type:symbol, type:commit) fails with "no such function: REGEXP".
// The registration covers every SQLite connection the process opens after init.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("regexp", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		pattern, okPattern := args[0].(string)
		text, okText := args[1].(string)
		if !okPattern || !okText {
			return nil, nil // NULL, so a NULL or non-text operand never matches
		}
		re, ok := compiledRegexps.Get(pattern)
		if !ok {
			var err error
			if re, err = regexp.Compile(pattern); err != nil {
				return nil, err
			}
			compiledRegexps.Add(pattern, re)
		}
		return re.MatchString(text), nil
	})
}
