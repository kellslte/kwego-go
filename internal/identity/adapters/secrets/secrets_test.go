package secrets_test

import (
	"regexp"
	"testing"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/secrets"
)

func TestTokensAndCodes(t *testing.T) {
	var s secrets.Rand
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		tok := s.Token()
		if len(tok) != 43 || seen[tok] {
			t.Fatalf("%q", tok)
		}
		seen[tok] = true
		if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(s.Code()) {
			t.Fatal("code must be six digits, zero padded")
		}
	}
}
