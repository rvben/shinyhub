package db

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// OIDCSubjectDigest returns the hex digest usernames are made distinct with. A
// subject itself is unsuitable: providers prefix it ("auth0|...", "00u1..."),
// so its first characters are shared by many people, and it may hold characters
// a username must not.
func OIDCSubjectDigest(sub string) string {
	sum := sha256.Sum256([]byte(sub))
	return hex.EncodeToString(sum[:])
}

// oauthUsernameSuffixes returns the endings that mark a username as belonging
// to one provider identity, the preferred one first.
func oauthUsernameSuffixes(provider, providerID string) []string {
	switch provider {
	case "github":
		return []string{"-gh" + providerID}
	case "google":
		return []string{"-g" + providerID}
	case "oidc":
		digest := OIDCSubjectDigest(providerID)
		return []string{"-" + digest[:8], "-" + digest[:32]}
	}
	return nil
}

// OAuthUsernames returns the names derived from name that only the given
// provider identity takes, in order of preference.
func OAuthUsernames(provider, providerID, name string) []string {
	suffixes := oauthUsernameSuffixes(provider, providerID)
	names := make([]string, len(suffixes))
	for i, suffix := range suffixes {
		names[i] = name + suffix
	}
	return names
}

func hasOAuthUsernameSuffix(username, provider, providerID string) bool {
	for _, suffix := range oauthUsernameSuffixes(provider, providerID) {
		if strings.HasSuffix(username, suffix) {
			return true
		}
	}
	return false
}

// ownsOAuthUsername reports whether u was created by an OAuth sign-up under a
// name that carries the suffix of its own provider identity. Such a name
// identifies that identity and nobody the reverse proxy knows.
func (s *Store) ownsOAuthUsername(u *User) (bool, error) {
	// Forward-auth created this account, and an administrator linked it.
	if u.PasswordHash == systemUserPasswordHash {
		return false, nil
	}
	rows, err := s.db.Query(`SELECT provider, provider_id FROM oauth_accounts WHERE user_id = ?`, u.ID)
	if err != nil {
		return false, fmt.Errorf("list oauth accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var provider, providerID string
		if err := rows.Scan(&provider, &providerID); err != nil {
			return false, fmt.Errorf("scan oauth account: %w", err)
		}
		if hasOAuthUsernameSuffix(u.Username, provider, providerID) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// PlainOAuthUsernames lists the accounts with a provider identity whose name
// does not carry its suffix, ordered by name. A forward-auth request that
// asserts such a name signs in to that account. Accounts that forward-auth
// created are left out. An account with a local password is not, because a
// password can be set on one that an OAuth sign-up created.
// oidcNamesTrusted leaves out accounts of the OIDC provider, for a server that
// takes their names from a claim its operator chose.
func (s *Store) PlainOAuthUsernames(oidcNamesTrusted bool) ([]string, error) {
	rows, err := s.db.Query(`
		SELECT u.username, o.provider, o.provider_id
		FROM users u JOIN oauth_accounts o ON o.user_id = u.id
		WHERE u.password_hash <> ? AND u.principal_type <> 'service_account'
		ORDER BY u.username`, systemUserPasswordHash)
	if err != nil {
		return nil, fmt.Errorf("list oauth usernames: %w", err)
	}
	defer rows.Close()
	names := []string{}
	marked := map[string]bool{}
	for rows.Next() {
		var username, provider, providerID string
		if err := rows.Scan(&username, &provider, &providerID); err != nil {
			return nil, fmt.Errorf("scan oauth username: %w", err)
		}
		if len(names) == 0 || names[len(names)-1] != username {
			names = append(names, username)
		}
		if hasOAuthUsernameSuffix(username, provider, providerID) || (oidcNamesTrusted && provider == "oidc") {
			marked[username] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list oauth usernames: %w", err)
	}
	plain := names[:0]
	for _, name := range names {
		if !marked[name] {
			plain = append(plain, name)
		}
	}
	return plain, nil
}
