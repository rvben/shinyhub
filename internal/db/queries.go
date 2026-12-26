package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/availability"
	"github.com/rvben/shinyhub/internal/entitlementpolicy"
	"github.com/rvben/shinyhub/internal/provenance"
)

var ErrNotFound = errors.New("not found")

// ErrAppDeleting reports a status change refused because the app carries the
// 'deleting' tombstone. The tombstone is terminal: only removing the row ends
// it, so startup reconciliation can always finish an interrupted deletion.
var ErrAppDeleting = errors.New("app is being deleted")

var (
	ErrReservedUsername        = errors.New("username is reserved")
	ErrServiceAccountCollision = errors.New("reserved deployment identity is already used by a human account")
	ErrManagedCredential       = errors.New("credential is managed by server configuration")
	ErrAPIKeyNameExists        = errors.New("credential name already in use")
	ErrReservedCredentialName  = errors.New("credential name is reserved for server configuration")
)

// ErrUsernameExists is returned by CreateUser when the requested username is
// already taken. A duplicate username is a permanent, deterministic conflict,
// so callers surface it as HTTP 409 rather than a retryable server error.
var ErrUsernameExists = errors.New("username already exists")

// ErrSlugTaken is returned by CreateApp when the requested slug is already
// used by another app. Callers should surface this as HTTP 409 Conflict.
var ErrSlugTaken = errors.New("slug already taken")

// ValidAppVisibilities is the canonical set of accepted app access values.
// All callers that validate or interpolate visibility strings must reference
// this slice so a future extension to the set automatically propagates.
var ValidAppVisibilities = []string{"private", "shared", "public"}

// IsValidAppVisibility reports whether s is a recognised app visibility value.
func IsValidAppVisibility(s string) bool {
	return slices.Contains(ValidAppVisibilities, s)
}

// ValidMemberRoles is the canonical set of per-app member roles.
var ValidMemberRoles = []string{"viewer", "manager"}

// IsValidMemberRole reports whether s is a recognised app member role.
func IsValidMemberRole(s string) bool {
	return slices.Contains(ValidMemberRoles, s)
}

// --- Users ---

type User struct {
	ManualRole    string
	RoleSource    string
	ID            int64
	Username      string
	PasswordHash  string
	Role          string
	DisplayName   string
	AvatarVersion string
	AvatarColor   string
	// Email is the address asserted by the identity provider on SSO login,
	// persisted so native session requests can forward X-Shinyhub-Email. Empty
	// for local username/password accounts and until the first SSO login sets it.
	Email     string
	CreatedAt time.Time
	// TokenEpoch is the session-revocation counter. JWTs embed the epoch they
	// were issued at; a bump (admin revoke-sessions, password change)
	// invalidates every outstanding session token at the next request.
	TokenEpoch        int64
	PrincipalType     string
	ServiceAccountKey string
	ManagedBy         string
}

// ContextUser maps a persisted user row to the auth.ContextUser carried through
// request context. It copies EVERY identity field the proxy forwards to apps
// (id, username, role, email, display name). All session-resolution paths route
// through this (see LookupContextUser) so no field is silently dropped on one
// path - a class of bug that blanks X-Shinyhub-Email / X-Shinyhub-Name for
// native sessions.
func (u *User) ContextUser() *auth.ContextUser {
	return &auth.ContextUser{
		ID:                u.ID,
		Username:          u.Username,
		Role:              u.Role,
		PrincipalType:     u.PrincipalType,
		ServiceAccountKey: u.ServiceAccountKey,
		ManagedBy:         u.ManagedBy,
		Email:             u.Email,
		DisplayName:       u.DisplayName,
		TokenEpoch:        u.TokenEpoch,
	}
}

// HasLocalPassword reports whether the hash is a usable bcrypt password (i.e.
// the account can log in with a username/password and may change it from the
// profile page). OAuth/OIDC accounts carry an empty hash and forward-auth /
// system accounts carry the "!disabled" sentinel; neither starts with the
// bcrypt "$2" prefix, so both correctly report false.
func HasLocalPassword(hash string) bool {
	return strings.HasPrefix(hash, "$2")
}

type CreateUserParams struct {
	Username     string
	PasswordHash string
	Role         string
}

func (s *Store) CreateUser(p CreateUserParams) error {
	if IsReservedUsername(p.Username) {
		return ErrReservedUsername
	}
	_, err := s.db.Exec(
		`INSERT INTO users (username, password_hash, role) VALUES (?, ?, ?)`,
		p.Username, p.PasswordHash, p.Role,
	)
	if err != nil {
		if s.d.isUniqueViolation(err) {
			return ErrUsernameExists
		}
		return fmt.Errorf("create user: %w", err)
	}
	return nil
}

func (s *Store) GetUserByUsername(username string) (*User, error) {
	row := s.db.QueryRow(
		`SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		        principal_type, service_account_key, managed_by, COALESCE(manual_role, ''), role_source, avatar_version, avatar_color FROM users WHERE username = ?`,
		username,
	)
	var u User
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
		&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.ManualRole, &u.RoleSource, &u.AvatarVersion, &u.AvatarColor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

func (s *Store) GetUserByID(id int64) (*User, error) {
	row := s.db.QueryRow(
		`SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		        principal_type, service_account_key, managed_by, COALESCE(manual_role, ''), role_source, avatar_version, avatar_color FROM users WHERE id = ?`,
		id,
	)
	var u User
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
		&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.ManualRole, &u.RoleSource, &u.AvatarVersion, &u.AvatarColor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

// LookupContextUser re-resolves a user by ID against the live DB and returns the
// full auth.ContextUser (every identity field, via User.ContextUser). It is THE
// session-resolution mapper: the /app/* proxy chain and the /api/* router both
// resolve the request user through this, so role demotions take effect
// immediately AND no identity field is dropped on one path. Satisfies
// auth.UserLookup.
func (s *Store) LookupContextUser(id int64) (*auth.ContextUser, error) {
	u, err := s.GetUserByID(id)
	if err != nil {
		return nil, err
	}
	if u.PrincipalType == "service_account" {
		return nil, ErrNotFound
	}
	return u.ContextUser(), nil
}

// ListUsers returns a page of users ordered by username. limit <= 0 means no
// cap (every user), matching the callers that scan the whole table (startup
// admin checks, tests); the paginated admin API passes a real limit/offset so
// the page is selected in SQL rather than fetched whole and sliced in Go.
func (s *Store) ListUsers(limit, offset int) ([]*User, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	rows, err := s.db.Query(
		`SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		        principal_type, service_account_key, managed_by, COALESCE(manual_role, ''), role_source, avatar_version, avatar_color FROM users
		 ORDER BY username
		 LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []*User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
			&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.ManualRole, &u.RoleSource, &u.AvatarVersion, &u.AvatarColor); err != nil {
			return nil, err
		}
		users = append(users, &u)
	}
	if users == nil {
		users = []*User{}
	}
	return users, rows.Err()
}

// CountUsers returns the total number of users, matching the row set
// ListUsers draws its page from (no WHERE clause). Used to report an accurate
// "total" in a paginated response without loading every row just to count them.
func (s *Store) CountUsers() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// ListUsersExcludingServiceAccounts mirrors ListUsers (same columns, same
// ORDER BY username) but excludes principal_type = 'service_account' rows in
// SQL rather than after the page is fetched. The admin users API has always
// hidden service accounts from the list; filtering post-pagination would trim
// a page below the requested limit (or shift it) whenever a service account
// falls inside the requested window, so the exclusion has to be a WHERE
// clause, not a Go-side skip.
func (s *Store) ListUsersExcludingServiceAccounts(limit, offset int) ([]*User, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	rows, err := s.db.Query(
		`SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		        principal_type, service_account_key, managed_by, COALESCE(manual_role, ''), role_source, avatar_version, avatar_color FROM users
		 WHERE principal_type <> 'service_account'
		 ORDER BY username
		 LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []*User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
			&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.ManualRole, &u.RoleSource, &u.AvatarVersion, &u.AvatarColor); err != nil {
			return nil, err
		}
		users = append(users, &u)
	}
	if users == nil {
		users = []*User{}
	}
	return users, rows.Err()
}

// CountUsersExcludingServiceAccounts returns the total number of users
// matching ListUsersExcludingServiceAccounts' row set.
func (s *Store) CountUsersExcludingServiceAccounts() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE principal_type <> 'service_account'`).Scan(&n)
	return n, err
}

// BumpTokenEpoch increments the user's session-revocation counter, killing
// every outstanding session JWT at its next request. Returns ErrNotFound for
// an unknown user.
func (s *Store) BumpTokenEpoch(userID int64) error {
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.rawDB(), 0)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE users SET token_epoch = token_epoch + 1 WHERE id = ?`, userID)
	if err != nil {
		return fmt.Errorf("bump token epoch: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("bump token epoch rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oidc_sessions WHERE user_id = ?`, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// GetForwardAuthUser returns the auth.ContextUser for a username, or
// auth.ErrUserNotFound if no such user exists. A name that belongs to the
// provider identity of an OAuth sign-up is refused with
// auth.ErrReservedIdentity. Adapter for auth.ForwardAuthUserStore.
func (s *Store) GetForwardAuthUser(username string) (*auth.ContextUser, error) {
	u, err := s.GetUserByUsername(username)
	if errors.Is(err, ErrNotFound) {
		return nil, auth.ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	if u.PrincipalType == "service_account" || IsReservedUsername(username) {
		return nil, auth.ErrUserNotFound
	}
	owned, err := s.ownsOAuthUsername(u)
	if err != nil {
		return nil, err
	}
	if owned {
		return nil, auth.ErrReservedIdentity
	}
	return u.ContextUser(), nil
}

// CreateForwardAuthUser inserts a user with no local password login path
// (forward-auth only) and returns the new ContextUser. Username uniqueness is
// enforced by the users table; collisions return an error.
func (s *Store) CreateForwardAuthUser(username, role string) (*auth.ContextUser, error) {
	if err := s.CreateUser(CreateUserParams{
		Username:     username,
		PasswordHash: systemUserPasswordHash, // "!disabled" sentinel: no local password login path
		Role:         role,
	}); err != nil {
		if errors.Is(err, ErrReservedUsername) {
			return nil, auth.ErrReservedIdentity
		}
		return nil, fmt.Errorf("create forward auth user: %w", err)
	}
	u, err := s.GetUserByUsername(username)
	if err != nil {
		return nil, err
	}
	return u.ContextUser(), nil
}

// UpdateUserPassword sets a new password hash for the user identified by ID.
// Returns ErrNotFound if no user with that ID exists.
func (s *Store) UpdateUserPassword(id int64, hash string) error {
	result, err := s.db.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
	if err != nil {
		return fmt.Errorf("update user password: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user password rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateUserDisplayName sets the friendly display name for the user identified
// by ID (self-service profile edit). The caller is responsible for trimming and
// length-validating name; an empty string is allowed and re-opens the field to
// SSO backfill on the next login. Returns ErrNotFound if no such user exists.
func (s *Store) UpdateUserDisplayName(id int64, name string) error {
	result, err := s.db.Exec(`UPDATE users SET display_name = ? WHERE id = ?`, name, id)
	if err != nil {
		return fmt.Errorf("update user display name: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user display name rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetDisplayNameFromIdP refreshes a user's display name from an external
// identity provider on login. It applies ONLY to IdP-governed accounts - those
// without a local bcrypt password - so a local account's self-set name is never
// overwritten, even if that local user has also linked an SSO provider. SSO
// accounts are refreshed on every login so a name changed upstream propagates.
// A blank name is a no-op, so a login that omits the name claim never blanks a
// good name. The "$2%" guard is the SQL mirror of HasLocalPassword (bcrypt
// hashes start with "$2"); keep the two in sync. Not finding a matching row is
// not an error.
func (s *Store) SetDisplayNameFromIdP(id int64, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if _, err := s.db.Exec(
		`UPDATE users SET display_name = ? WHERE id = ? AND password_hash NOT LIKE '$2%'`,
		name, id,
	); err != nil {
		return fmt.Errorf("set display name from idp: %w", err)
	}
	return nil
}

// SetEmailFromIdP refreshes a user's email from an external identity provider
// on login. Like SetDisplayNameFromIdP it applies ONLY to IdP-governed accounts
// (those without a local bcrypt password), so a locally-managed account is never
// given SSO-derived PII even if it has also linked a provider. SSO accounts are
// refreshed on every login so an address changed upstream propagates. A blank
// email is a no-op, so a login that omits the email claim never blanks a stored
// one. The "$2%" guard mirrors HasLocalPassword; keep the two in sync. Not
// finding a matching row is not an error.
func (s *Store) SetEmailFromIdP(id int64, email string) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	if _, err := s.db.Exec(
		`UPDATE users SET email = ? WHERE id = ? AND password_hash NOT LIKE '$2%'`,
		email, id,
	); err != nil {
		return fmt.Errorf("set email from idp: %w", err)
	}
	return nil
}

// ClearEmailFromIdP removes the stored address of an IdP-governed account whose
// identity provider now marks the address unverified, so an address stored by an
// earlier login is not forwarded to apps either. A locally-managed account is
// left alone, as in SetEmailFromIdP.
func (s *Store) ClearEmailFromIdP(id int64) error {
	if _, err := s.db.Exec(
		`UPDATE users SET email = '' WHERE id = ? AND password_hash NOT LIKE '$2%'`, id,
	); err != nil {
		return fmt.Errorf("clear email from idp: %w", err)
	}
	return nil
}

// DeleteUser permanently removes a user and all their associated data
// (FK cascades handle oauth_accounts and api_keys). It refuses (ErrLastAdmin)
// to delete the final admin, in one transaction under the role-mutation lock so
// concurrent deletes cannot race the system to zero admins.
// Returns ErrNotFound if no user with that ID exists.
func (s *Store) DeleteUser(id int64) error {
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.rawDB(), roleMutationLockKey)
	if err != nil {
		return fmt.Errorf("delete user: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var role string
	err = tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, id).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("delete user: read role: %w", err)
	}
	if role == "admin" {
		others, err := countAdminsExceptTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if others == 0 {
			return ErrLastAdmin
		}
	}
	// apps.owner_id has no ON DELETE action (RESTRICT), so deleting a user who
	// owns apps would fail with an opaque FK error. Detect it up front and return
	// a typed sentinel the API maps to a clear 409.
	var ownedApps int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM apps WHERE owner_id = ?`, id).Scan(&ownedApps); err != nil {
		return fmt.Errorf("delete user: count owned apps: %w", err)
	}
	if ownedApps > 0 {
		return ErrUserOwnsApps
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete user rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete user: commit: %w", err)
	}
	committed = true
	return nil
}

// SystemUsernameDeploy is the compatibility username of the built-in deployment
// service account. It is reserved from every interactive provisioning path.
const SystemUsernameDeploy = "__deploy__"

// systemUsernames is the canonical set of reserved compatibility usernames.
var systemUsernames = map[string]struct{}{
	SystemUsernameDeploy: {},
}

// IsReservedUsername reports whether username is reserved for a built-in
// principal. Persisted principal metadata, rather than this name, drives
// authorization after provisioning.
func IsReservedUsername(username string) bool {
	_, ok := systemUsernames[username]
	return ok
}

// IsSystemUser is retained for source compatibility. Authorization code must
// use persisted principal metadata instead of inferring identity from a name.
func IsSystemUser(username string) bool { return IsReservedUsername(username) }

// systemUserPasswordHash is a sentinel that bcrypt.CompareHashAndPassword will
// never match. Service accounts have no password login path.
const systemUserPasswordHash = "!disabled"

// UpsertSystemUser ensures the built-in deployment service account exists. The
// account-level role is only a compatibility default; each credential carries
// its own effective role. A conflicting human row fails closed.
func (s *Store) UpsertSystemUser(username, role string) (*User, error) {
	if !IsReservedUsername(username) {
		return nil, fmt.Errorf("upsert system user: %q is not a system username", username)
	}
	if _, err := s.db.Exec(
		`INSERT INTO users (username, password_hash, role, display_name, principal_type, service_account_key, managed_by)
		 VALUES (?, ?, ?, 'Deployment automation', 'service_account', 'deployment', 'platform')
		 ON CONFLICT (username) DO NOTHING`,
		username, systemUserPasswordHash, role,
	); err != nil {
		return nil, fmt.Errorf("insert system user: %w", err)
	}
	u, err := s.GetUserByUsername(username)
	if err != nil {
		return nil, err
	}
	if u.PrincipalType != "service_account" || u.ServiceAccountKey != "deployment" || u.PasswordHash != systemUserPasswordHash {
		return nil, ErrServiceAccountCollision
	}
	// The account-level role is deliberately inert. Normalize legacy rows that
	// carried the configured deploy-token role so they cannot count as a human
	// administrator or leak a stale role through identity responses.
	if u.Role != "developer" {
		if _, err := s.db.Exec(`UPDATE users SET role = 'developer' WHERE id = ?`, u.ID); err != nil {
			return nil, fmt.Errorf("normalize system user role: %w", err)
		}
		u.Role = "developer"
	}
	return u, nil
}

// --- API Keys ---

type CreateAPIKeyParams struct {
	UserID  int64
	KeyHash string
	Name    string
	// ExpiresAt, when non-nil, makes the key unusable past that instant.
	// nil = never expires.
	ExpiresAt       *time.Time
	CredentialType  string
	CredentialRole  string
	AppScope        []string
	Unrestricted    bool
	CreatedByUserID *int64
	ExternalID      string
}

// CreateAPIKey inserts a new API key and returns the inserted row's ID and
// creation timestamp.
func (s *Store) CreateAPIKey(p CreateAPIKeyParams) (int64, time.Time, error) {
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.db.real, p.UserID)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("begin api key creation: %w", err)
	}
	defer tx.Rollback()
	id, createdAt, err := insertAPIKey(ctx, tx, p)
	if err != nil {
		return 0, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return 0, time.Time{}, fmt.Errorf("commit api key creation: %w", err)
	}
	return id, createdAt, nil
}

func insertAPIKey(ctx context.Context, tx writeTx, p CreateAPIKeyParams) (int64, time.Time, error) {
	if p.CredentialType == "" {
		p.CredentialType = "personal"
	}
	if (p.CredentialType == "service" || p.CredentialType == "deploy_token") &&
		strings.EqualFold(strings.TrimSpace(p.Name), DeployTokenCredentialName) &&
		p.ExternalID != DeployTokenExternalID {
		return 0, time.Time{}, ErrReservedCredentialName
	}
	scope, err := json.Marshal(p.AppScope)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("encode api key scope: %w", err)
	}
	var existing int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM api_keys WHERE user_id = ? AND name = ?`, p.UserID, p.Name).Scan(&existing); err != nil {
		return 0, time.Time{}, fmt.Errorf("check api key name: %w", err)
	}
	if existing > 0 {
		return 0, time.Time{}, ErrAPIKeyNameExists
	}
	var id int64
	var createdAt time.Time
	err = tx.QueryRowContext(ctx,
		`INSERT INTO api_keys (user_id, key_hash, name, expires_at, credential_type, credential_role,
		 app_scope, unrestricted, created_by_user_id, external_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id, created_at`,
		p.UserID, p.KeyHash, p.Name, p.ExpiresAt, p.CredentialType, p.CredentialRole,
		string(scope), p.Unrestricted, p.CreatedByUserID, p.ExternalID,
	).Scan(&id, &createdAt)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("create api key: %w", err)
	}
	return id, createdAt, nil
}

// AuthenticateAPIKey resolves an API key hash to its owning user, skipping
// expired keys (an expired key misses exactly like an unknown one, so the
// caller's 401 does not leak which). The safe key metadata lets the auth path
// report the lifecycle of the credential used for this specific request; the
// secret hash never leaves this query.
func (s *Store) AuthenticateAPIKey(hash string) (*User, APIKeyInfo, error) {
	return scanAPIKeyOwner(s.db.QueryRow(selectAPIKeyOwner+`
		WHERE k.key_hash = ? AND (k.expires_at IS NULL OR k.expires_at > ?)`,
		hash, time.Now().UTC()))
}

// GetAPIKeyOwner resolves an API key by ID to its owning user, for a request
// that key has already authenticated. An expired key resolves too: the caller
// asks whether the key was withdrawn, not whether it could start a new request.
// Returns ErrNotFound when the key was deleted.
func (s *Store) GetAPIKeyOwner(id int64) (*User, APIKeyInfo, error) {
	return scanAPIKeyOwner(s.db.QueryRow(selectAPIKeyOwner+` WHERE k.id = ?`, id))
}

const selectAPIKeyOwner = `
		SELECT u.id, u.username, u.password_hash, u.role, u.display_name, u.email, u.created_at, u.token_epoch,
		       u.principal_type, u.service_account_key, u.managed_by,
		       k.id, k.name, k.created_at, k.expires_at, k.last_used_at,
		       k.credential_type, k.credential_role, k.app_scope, k.unrestricted,
		       k.created_by_user_id, k.external_id
		FROM users u JOIN api_keys k ON k.user_id = u.id`

func scanAPIKeyOwner(row *sql.Row) (*User, APIKeyInfo, error) {
	var u User
	var key APIKeyInfo
	var expires, lastUsed sql.NullTime
	var scope string
	var createdBy sql.NullInt64
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
		&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy,
		&key.ID, &key.Name, &key.CreatedAt, &expires, &lastUsed, &key.CredentialType,
		&key.CredentialRole, &scope, &key.Unrestricted, &createdBy, &key.ExternalID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, APIKeyInfo{}, ErrNotFound
		}
		return nil, APIKeyInfo{}, err
	}
	if expires.Valid {
		t := expires.Time
		key.ExpiresAt = &t
	}
	if lastUsed.Valid {
		t := lastUsed.Time
		key.LastUsedAt = &t
	}
	if err := json.Unmarshal([]byte(scope), &key.AppScope); err != nil {
		return nil, APIKeyInfo{}, fmt.Errorf("decode api key scope: %w", err)
	}
	if createdBy.Valid {
		v := createdBy.Int64
		key.CreatedByUserID = &v
	}
	if key.ExternalID != "" && !strings.HasPrefix(key.ExternalID, "trusted:") {
		key.ManagedBy = "configuration"
	}
	return &u, key, nil
}

// APIKeyHashExists reports whether a non-expired API key hash exists. It is
// used by browser-approved CLI pairing so a waiting CLI can distinguish
// pending from approved without repeatedly presenting an invalid credential
// to the authenticated middleware (and consuming the failed-auth budget).
// The caller must supply a full 256-bit hash; this method reveals no owner or
// token metadata.
func (s *Store) APIKeyHashExists(hash string) (bool, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM api_keys WHERE key_hash = ? AND (expires_at IS NULL OR expires_at > ?)`,
		hash, time.Now().UTC(),
	).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("check api key hash: %w", err)
	}
	return n > 0, nil
}

// TouchAPIKey stamps the key's last_used_at. Callers throttle (the auth path
// touches at most about once a minute per key) so this write stays off the
// hot path.
func (s *Store) TouchAPIKey(id int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, at, id)
	if err != nil {
		return fmt.Errorf("touch api key: %w", err)
	}
	return nil
}

// APIKeyInfo is a safe view of an api_keys row — no key_hash exposed.
type APIKeyInfo struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt is nil for a never-expiring key.
	ExpiresAt *time.Time `json:"expires_at"`
	// LastUsedAt is nil for a key that has never authenticated a request.
	LastUsedAt      *time.Time `json:"last_used_at"`
	CredentialType  string     `json:"type"`
	CredentialRole  string     `json:"role,omitempty"`
	AppScope        []string   `json:"apps"`
	Unrestricted    bool       `json:"unrestricted"`
	CreatedByUserID *int64     `json:"created_by_user_id,omitempty"`
	ExternalID      string     `json:"-"`
	ManagedBy       string     `json:"managed_by,omitempty"`
}

// APIKeyAdminInfo is APIKeyInfo plus the owning user, for the admin-only
// cross-user token inventory.
type APIKeyAdminInfo struct {
	APIKeyInfo
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
}

func scanAPIKeyInfo(rows *sql.Rows, k *APIKeyInfo, extra ...any) error {
	var expires, lastUsed sql.NullTime
	var createdBy sql.NullInt64
	var scope string
	dest := append([]any{&k.ID, &k.Name, &k.CreatedAt, &expires, &lastUsed,
		&k.CredentialType, &k.CredentialRole, &scope, &k.Unrestricted, &createdBy, &k.ExternalID}, extra...)
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	if expires.Valid {
		t := expires.Time
		k.ExpiresAt = &t
	}
	if lastUsed.Valid {
		t := lastUsed.Time
		k.LastUsedAt = &t
	}
	if err := json.Unmarshal([]byte(scope), &k.AppScope); err != nil {
		return fmt.Errorf("decode api key scope: %w", err)
	}
	if createdBy.Valid {
		v := createdBy.Int64
		k.CreatedByUserID = &v
	}
	if k.ExternalID != "" && !strings.HasPrefix(k.ExternalID, "trusted:") {
		k.ManagedBy = "configuration"
	}
	return nil
}

// ListAPIKeys returns all tokens owned by userID, newest first.
func (s *Store) ListAPIKeys(userID int64) ([]APIKeyInfo, error) {
	rows, err := s.db.Query(
		`SELECT id, name, created_at, expires_at, last_used_at, credential_type, credential_role,
		        app_scope, unrestricted, created_by_user_id, external_id
		 FROM api_keys WHERE user_id = ? AND credential_type = 'personal' ORDER BY created_at DESC, id DESC`,
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []APIKeyInfo{}
	for rows.Next() {
		var k APIKeyInfo
		if err := scanAPIKeyInfo(rows, &k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// ListAllAPIKeys returns every token on the server with its owning user,
// newest first. Admin-only surface: the credential inventory that makes
// revocation possible without trawling the audit log for IDs.
func (s *Store) ListAllAPIKeys() ([]APIKeyAdminInfo, error) {
	rows, err := s.db.Query(`
		SELECT k.id, k.name, k.created_at, k.expires_at, k.last_used_at, k.credential_type,
		       k.credential_role, k.app_scope, k.unrestricted, k.created_by_user_id, k.external_id,
		       k.user_id, u.username
		FROM api_keys k JOIN users u ON u.id = k.user_id
		WHERE k.credential_type = 'personal'
		ORDER BY k.created_at DESC, k.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []APIKeyAdminInfo{}
	for rows.Next() {
		var k APIKeyAdminInfo
		if err := scanAPIKeyInfo(rows, &k.APIKeyInfo, &k.UserID, &k.Username); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// DeleteAPIKey deletes a token by ID.
// For non-admin callers pass ownerID = the caller's user ID; the DELETE is
// scoped to that user so they cannot delete other users' tokens.
// For admin callers pass ownerID = 0 to bypass the ownership check.
// Returns ErrNotFound if no matching row is deleted.
//
// The name and owner of the deleted row come back with it. They are gone from
// the table by the time the caller could look them up, and RETURNING them here
// is both the only way to learn them and free of the window a read-then-delete
// would open.
func (s *Store) DeleteAPIKey(id int64, ownerID int64) (DeletedAPIKey, error) {
	var deleted DeletedAPIKey
	var err error
	if ownerID == 0 {
		err = s.db.QueryRow(`DELETE FROM api_keys
			WHERE id = ? AND credential_type = 'personal' AND external_id = ''
			RETURNING id, name, user_id`, id).Scan(&deleted.ID, &deleted.Name, &deleted.UserID)
	} else {
		err = s.db.QueryRow(`DELETE FROM api_keys
			WHERE id = ? AND user_id = ? AND credential_type = 'personal' AND external_id = ''
			RETURNING id, name, user_id`, id, ownerID).Scan(&deleted.ID, &deleted.Name, &deleted.UserID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return DeletedAPIKey{}, ErrNotFound
	}
	if err != nil {
		return DeletedAPIKey{}, fmt.Errorf("delete api key: %w", err)
	}
	return deleted, nil
}

// DeletedAPIKey identifies a token that has just been revoked, for the audit
// trail. A token is addressed by numeric ID, which resolves to nothing once the
// row is gone, so the name and the owner are the only parts of the record that
// stay meaningful afterwards.
type DeletedAPIKey struct {
	ID     int64
	Name   string
	UserID int64
}

// DeleteServiceCredential deletes an unmanaged service credential owned by the
// specified service-account principal. Keeping this separate from DeleteAPIKey
// prevents the generic personal-token endpoint from crossing credential-type
// boundaries merely because both credentials share a user ID.
func (s *Store) DeleteServiceCredential(id, ownerID int64) error {
	var deletedID int64
	err := s.db.QueryRow(`DELETE FROM api_keys
		WHERE id = ? AND user_id = ? AND credential_type IN ('service', 'deploy_token') AND (external_id = '' OR external_id LIKE 'trusted:%')
		RETURNING id`, id, ownerID).Scan(&deletedID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("delete service credential: %w", err)
	}
	var credentialType, externalID string
	if scanErr := s.db.QueryRow(`SELECT credential_type, external_id FROM api_keys WHERE id = ? AND user_id = ?`, id, ownerID).
		Scan(&credentialType, &externalID); scanErr == nil &&
		(credentialType == "service" || credentialType == "deploy_token") && externalID != "" {
		return ErrManagedCredential
	}
	return ErrNotFound
}

const DeploymentServiceAccountKey = "deployment"
const DeployTokenExternalID = "env:SHINYHUB_DEPLOY_TOKEN"
const DeployTokenCredentialName = "SHINYHUB_DEPLOY_TOKEN"

func (s *Store) GetServiceAccount(key string) (*User, error) {
	row := s.db.QueryRow(`SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		principal_type, service_account_key, managed_by, avatar_version, avatar_color
		FROM users WHERE principal_type = 'service_account' AND service_account_key = ?`, key)
	var u User
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email,
		&u.CreatedAt, &u.TokenEpoch, &u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.AvatarVersion, &u.AvatarColor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

func (s *Store) ListServiceAccounts() ([]*User, error) {
	rows, err := s.db.Query(`SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		principal_type, service_account_key, managed_by, avatar_version, avatar_color
		FROM users WHERE principal_type = 'service_account' ORDER BY service_account_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := []*User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email,
			&u.CreatedAt, &u.TokenEpoch, &u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.AvatarVersion, &u.AvatarColor); err != nil {
			return nil, err
		}
		accounts = append(accounts, &u)
	}
	return accounts, rows.Err()
}

func (s *Store) ListServiceCredentials(userID int64) ([]APIKeyInfo, error) {
	rows, err := s.db.Query(`SELECT id, name, created_at, expires_at, last_used_at, credential_type,
		credential_role, app_scope, unrestricted, created_by_user_id, external_id
		FROM api_keys WHERE user_id = ? AND credential_type IN ('service', 'deploy_token')
		ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []APIKeyInfo{}
	for rows.Next() {
		var k APIKeyInfo
		if err := scanAPIKeyInfo(rows, &k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// SyncDeployCredential atomically creates or rotates the configuration-owned
// compatibility token while keeping one stable database identity.
func (s *Store) SyncDeployCredential(userID int64, keyHash, role string, appScope []string) (APIKeyInfo, error) {
	scope, err := json.Marshal(appScope)
	if err != nil {
		return APIKeyInfo{}, err
	}
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.db.real, userID)
	if err != nil {
		return APIKeyInfo{}, fmt.Errorf("begin deploy credential sync: %w", err)
	}
	defer tx.Rollback()

	// One bearer secret must resolve to one principal. If an administrator moves
	// an existing API credential's raw value into SHINYHUB_DEPLOY_TOKEN, adopt
	// that row as configuration-managed instead of leaving owner readiness in a
	// unique-key retry loop. The configuration path is authoritative because it
	// is the only place where the raw secret can have been supplied again.
	lookupID := func(query string, arg any) (int64, bool, error) {
		var id int64
		err := tx.QueryRowContext(ctx, query, arg).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return id, err == nil, err
	}
	targetID, hasTarget, err := lookupID(`SELECT id FROM api_keys WHERE key_hash = ?`, keyHash)
	if err != nil {
		return APIKeyInfo{}, fmt.Errorf("find deploy credential secret: %w", err)
	}
	managedID, hasManaged, err := lookupID(`SELECT id FROM api_keys WHERE external_id = ?`, DeployTokenExternalID)
	if err != nil {
		return APIKeyInfo{}, fmt.Errorf("find managed deploy credential: %w", err)
	}
	if hasTarget && hasManaged && targetID != managedID {
		if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, managedID); err != nil {
			return APIKeyInfo{}, fmt.Errorf("replace managed deploy credential: %w", err)
		}
	}
	credentialID := targetID
	if !hasTarget && hasManaged {
		credentialID = managedID
	}

	var id int64
	var createdAt time.Time
	if credentialID != 0 {
		err = tx.QueryRowContext(ctx, `UPDATE api_keys SET
			user_id = ?, key_hash = ?, name = ?, expires_at = NULL,
			credential_type = 'deploy_token', credential_role = ?, app_scope = ?,
			unrestricted = ?, created_by_user_id = NULL, external_id = ?
			WHERE id = ? RETURNING id, created_at`, userID, keyHash, DeployTokenCredentialName,
			role, string(scope), len(appScope) == 0, DeployTokenExternalID, credentialID).Scan(&id, &createdAt)
	} else {
		err = tx.QueryRowContext(ctx, `INSERT INTO api_keys
			(user_id, key_hash, name, credential_type, credential_role, app_scope, unrestricted, external_id)
			VALUES (?, ?, ?, 'deploy_token', ?, ?, ?, ?)
			RETURNING id, created_at`, userID, keyHash, DeployTokenCredentialName,
			role, string(scope), len(appScope) == 0, DeployTokenExternalID).Scan(&id, &createdAt)
	}
	if err != nil {
		return APIKeyInfo{}, fmt.Errorf("sync deploy credential: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return APIKeyInfo{}, fmt.Errorf("commit deploy credential sync: %w", err)
	}
	return APIKeyInfo{ID: id, Name: DeployTokenCredentialName, CreatedAt: createdAt,
		CredentialType: "deploy_token", CredentialRole: role, AppScope: appScope,
		Unrestricted: len(appScope) == 0, ExternalID: DeployTokenExternalID, ManagedBy: "configuration"}, nil
}

func (s *Store) DeleteDeployCredential() error {
	_, err := s.db.Exec(`DELETE FROM api_keys WHERE external_id = ?`, DeployTokenExternalID)
	if err != nil {
		return fmt.Errorf("delete deploy credential: %w", err)
	}
	return nil
}

// APIKeyNameExists returns true if the user already has a token with the given name.
func (s *Store) APIKeyNameExists(userID int64, name string) (bool, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM api_keys WHERE user_id = ? AND name = ?`, userID, name).Scan(&count)
	return count > 0, err
}

// --- Apps ---

type App struct {
	ID          int64  `json:"id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// IconMime is the MIME type of the app's uploaded icon, or "" when none is
	// set (the UI then renders the generated monogram). The bytes themselves are
	// never loaded into App; they are read on demand via GetAppIcon.
	IconMime string `json:"icon_mime,omitempty"`
	// IconEmoji is the emoji chosen as the app's icon, or "" when none is set.
	// Separate from IconMime because IconMime is written verbatim as a
	// Content-Type header. Display order is emoji > uploaded image > monogram.
	IconEmoji   string `json:"icon_emoji,omitempty"`
	ProjectSlug string `json:"project_slug,omitempty"`
	OwnerID     int64  `json:"owner_id"`
	Access      string `json:"access"`
	Status      string `json:"status"`
	// DesiredStatus is the persisted lifecycle intent before the API overlays
	// live replica/worker reality onto Status. It is computed by the API layer;
	// database reads leave it empty.
	DesiredStatus            string `json:"desired_status,omitempty"`
	CompatibilityQuarantined bool   `json:"compatibility_quarantined"`
	// ProducerRecoveryStatus is lifecycle intent saved when a producer
	// quarantines an app. It is internal state, independent of current status.
	ProducerRecoveryStatus  string   `json:"-"`
	ProducerRepairRequired  bool     `json:"producer_repair_required"`
	ProducerRepairSchedules []string `json:"producer_repair_schedules"`
	// ProducerRepairAvoidableSchedules names the repair schedules whose
	// quarantine on_failure=keep_serving would have avoided.
	ProducerRepairAvoidableSchedules []string `json:"producer_repair_avoidable_schedules"`
	RunningDataProducers             []string `json:"running_data_producers"`
	Replicas                         int      `json:"replicas"`
	// ReplicasRunning and WorkersRunning are live process counts computed by the
	// API layer. Replicas remains the configured/desired replica count.
	ReplicasRunning       int `json:"replicas_running"`
	WorkersRunning        int `json:"workers_running"`
	MaxSessionsPerReplica int `json:"max_sessions_per_replica"`
	// EffectiveMaxSessionsPerReplica resolves MaxSessionsPerReplica against the
	// runtime default. SessionsCeiling is configured admission capacity, computed
	// consistently for multiplex and elastic isolation.
	EffectiveMaxSessionsPerReplica int `json:"effective_max_sessions_per_replica"`
	SessionsCeiling                int `json:"sessions_ceiling"`
	DeployCount                    int `json:"deploy_count"`
	// omitempty: no confirmed consumer (internal/ui/static, internal/cli) reads
	// this as a map key and distinguishes an absent key from an explicit null
	// (app.js's hibernateModeFromValue treats null and undefined the same).
	// Omitting a per-app nil saves the key on every app that has not
	// overridden the default, which is most of a large fleet.
	HibernateTimeoutMinutes *int `json:"hibernate_timeout_minutes,omitempty"`
	// EffectiveHibernateTimeoutMinutes is the exact timeout in minutes after
	// resolving a nil per-app value against lifecycle.hibernate_timeout. A
	// float preserves duration settings such as 90s as 1.5 minutes.
	EffectiveHibernateTimeoutMinutes float64 `json:"effective_hibernate_timeout_minutes"`
	// MemoryLimitMB and CPUQuotaPercent stay plain null rather than omitempty:
	// both are declared OutputFields for "apps list"/"apps show" in
	// internal/cli/schema_annotations.go, and
	// TestSchema_OutputFieldsAgainstLiveServer asserts every declared field is
	// present in a real response, null or not. Dropping the key there would be
	// a schema break for an agent-facing CLI consumer, not just a byte saving.
	MemoryLimitMB   *int `json:"memory_limit_mb"`
	CPUQuotaPercent *int `json:"cpu_quota_percent"`
	// Effective resource fields are presentation-only: the API resolves nullable
	// app overrides against the placement-aware runtime defaults. Zero means the
	// platform applies no ShinyHub per-replica limit.
	EffectiveMemoryLimitMB   int       `json:"effective_memory_limit_mb"`
	EffectiveCPUQuotaPercent int       `json:"effective_cpu_quota_percent"`
	CreatedAt                time.Time `json:"created_at"`
	UpdatedAt                time.Time `json:"updated_at"`
	// LastDeployedAt is the created_at of the most-recent deployment row,
	// or nil if the app has never been deployed. Joined in via the
	// deploymentSummarySQL fragment below.
	LastDeployedAt *time.Time `json:"last_deployed_at,omitempty"`
	// ReleaseNumber counts successful bundle deployments, including rollbacks.
	// A serving-only restart of the same bundle does not create a release.
	ReleaseNumber int `json:"release_number,omitempty"`
	// ReleasedAt dates the newest successful bundle deployment.
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	// CurrentVersion is the version string of the most-recent deployment,
	// or empty if the app has never been deployed.
	CurrentVersion string `json:"current_version,omitempty"`
	// ManagedBy is the fleet ownership marker ("fleet:<id>") or nil when the
	// app is not fleet-managed. Plain apps.managed_by column.
	ManagedBy *string `json:"managed_by"`
	// ContentDigest is the content digest of the app's newest *succeeded*
	// deployment, or "" if it has never had one. Joined via
	// deploymentSummarySQL; pending/failed deployments are never reflected.
	ContentDigest string `json:"content_digest,omitempty"`
	// LastDeploymentStatus is the status of the app's most-recent deployment row
	// ("succeeded"/"failed"/"pending"/"blocked"), or "" if it has never been deployed. It
	// lets a consumer tell a failed-only deploy from a never-deployed app, which
	// deploy_count (incremented on success only) cannot.
	LastDeploymentStatus string `json:"last_deployment_status,omitempty"`
	// DeploymentRepairRequired is authoritative deployment compatibility state
	// populated by the API list/detail handlers. nil means it was not observed.
	// Unlike compatibility_quarantined, it excludes schedule-writer uncertainty.
	DeploymentRepairRequired *bool `json:"deployment_repair_required,omitempty"`
	// Deploying is true while a deployment or rollback for this app is
	// actively executing on this instance (pending deployment row + the
	// per-slug deploy lock held). Computed by the API layer per request,
	// never persisted; the dashboard renders it as the card's "Deploying"
	// badge. Not omitempty: an explicit false keeps the field present in
	// every payload (the schema documents it, and consumers never read an
	// absent key as a value). Handlers that do not compute it simply report
	// false. See api.Server.appDeploying for why it is stricter than the
	// proxy's MissStatus.
	Deploying bool `json:"deploying"`
	// ProjectName and ProjectIconEmoji are the display metadata of the app's
	// project, computed by the API layer per request and never persisted (there
	// is no such column; see the projects table). Both are "" when the app has
	// no project or the project row carries no metadata. Not omitempty, for the
	// same reason as Deploying: the key is present in every payload, so a
	// consumer never has to tell "absent" from "empty".
	ProjectName      string `json:"project_name"`
	ProjectIconEmoji string `json:"project_icon_emoji"`
	// CanManage is a request-scoped presentation capability computed by the API.
	// It includes ownership plus direct and group manager grants; database reads
	// leave it false. Keeping it on list items lets role-adaptive Apps cards expose
	// only actions the current caller can actually perform.
	CanManage                bool `json:"can_manage"`
	ManagedEntitlementPolicy bool `json:"managed_entitlement_policy,omitempty"`
	// ReplicaPlacement is the per-app replica placement as a JSON object
	// {"tier": count}, or "" when no placement is set (all Replicas on the
	// default tier). The Replicas column remains the authoritative total.
	ReplicaPlacement string `json:"replica_placement,omitempty"`
	// AutoscaleEnabled is true when the autoscale controller may adjust this
	// app's replica count. Off by default; scaling is always opt-in per app.
	AutoscaleEnabled bool `json:"autoscale_enabled"`
	// AutoscaleMinReplicas / AutoscaleMaxReplicas bound the controller's
	// replica count. Both are 0 when autoscaling is disabled.
	AutoscaleMinReplicas int `json:"autoscale_min_replicas"`
	AutoscaleMaxReplicas int `json:"autoscale_max_replicas"`
	// AutoscaleTarget is the target average active sessions per replica as a
	// fraction (0,1] of the per-replica session cap, or 0 to use the
	// runtime-wide default target.
	AutoscaleTarget float64 `json:"autoscale_target"`
	// LastAutoscaleAt is the Unix-epoch seconds of the most recent autoscale
	// action on this app, or 0 if it has never been scaled. The controller reads
	// it as the persisted cooldown so the cooldown survives restart and failover.
	LastAutoscaleAt int64 `json:"last_autoscale_at"`
	// IdentityHeaders is the per-app identity-forwarding override reconciled
	// from the bundle manifest. nil = inherit the global config flag.
	// Effective = global && (IdentityHeaders == nil || *IdentityHeaders).
	// omitempty: no confirmed consumer reads this key from the app list/detail
	// response at all (it is only ever written via PATCH), so there is nothing
	// for the key's mere presence to signal.
	IdentityHeaders *bool `json:"identity_headers,omitempty"`
	// UsageIdentityMode is a stricter per-app usage policy. nil inherits the hub
	// ceiling; "disabled" stops collection for this app. omitempty: the one
	// reader (app.js) does `app.usage_identity_mode || 'inherit'`, which
	// already treats undefined the same as null.
	UsageIdentityMode *string `json:"usage_identity_mode,omitempty"`
	// MinWarmReplicas is the pre-warming floor: replicas kept running
	// through idle hibernation. 0 = hibernate fully (the default).
	MinWarmReplicas int `json:"min_warm_replicas"`
	// LastError is a short diagnostic for why the app is "crashed" (a boot
	// error plus the tail of the app log, e.g. a Python traceback). Empty when
	// the app is not crashed; cleared on a successful (re)start.
	LastError string `json:"last_error,omitempty"`
	// LastReplicaError is the newest replica-level failure visible in the live
	// status view, including failures that have not exhausted the app's restart
	// budget and therefore have not promoted LastError yet.
	LastReplicaError string `json:"last_replica_error"`
	// LastReplicaExit is historical and timestamped. Unlike LastReplicaError it
	// remains after recovery without making a healthy app look actively failed.
	// Not omitempty: it is a declared OutputField for "apps list"/"apps show"
	// (see the MemoryLimitMB comment above for why that rules omitempty out).
	LastReplicaExit *ReplicaExit `json:"last_replica_exit"`
	// CrashedAt is the Unix-epoch seconds of the transition into "crashed", or
	// 0 when the app is not crashed. Cleared alongside LastError on (re)start.
	CrashedAt int64 `json:"crashed_at,omitempty"`
	// WorkerIsolation is the session-isolation mode: "multiplex" (default),
	// "grouped", or "per_session". Non-multiplex modes are demand-driven and
	// single-node only in Phase 1.
	WorkerIsolation              string `json:"worker_isolation"`
	WorkerGroupedSize            int    `json:"worker_grouped_size"`
	WorkerMaxWorkers             int    `json:"worker_max_workers"`
	WorkerWarmSpares             int    `json:"worker_warm_spares"`
	WorkerMaxSessionLifetimeSecs int    `json:"worker_max_session_lifetime_secs"`
	// EffectiveWorkerIsolation is WorkerIsolation resolved against the fleet
	// default (runtime.default_worker_isolation), so it is never empty. Computed
	// by the API layer per request, never persisted; WorkerIsolation stays raw
	// because the config form renders an empty value as "inherit". A consumer
	// deciding what an app can DO (the dashboard hiding Sleep for elastic pools)
	// must read this one: an app that inherits per_session has an empty
	// WorkerIsolation but an elastic pool.
	EffectiveWorkerIsolation string `json:"effective_worker_isolation,omitempty"`

	// EphemeralDataAck records that the operator explicitly accepted ephemeral,
	// task-local app-data for this app. When true, the durable-data guard allows
	// deploying (and pushing data to) this app on a Fargate tier whose storage is
	// ephemeral instead of blocking. Default false.
	EphemeralDataAck bool `json:"ephemeral_data_ack"`
	// RenderSeconds is the per-app render cost in seconds used to size the
	// admission pacer. 0 disables pacing. Mirrors autoscale_target's float64
	// round-tripping (REAL on SQLite, DOUBLE PRECISION on Postgres).
	RenderSeconds        float64                `json:"render_seconds"`
	Availability         string                 `json:"availability"`
	AvailabilityExposure *availability.Exposure `json:"availability_exposure,omitempty"`
	// RedeploySeqLaunched counts the settings redeploys owed to this app: a
	// PATCH that changes the pool shape of a running app advances it in the
	// same transaction as the settings. A redeploy is owed while
	// LastRedeploy.Seq is below it.
	RedeploySeqLaunched int64 `json:"redeploy_seq_launched"`
	RedeployFullSeq     int64 `json:"-"`
	RedeployClaimSeq    int64 `json:"-"`
	// ResizeRetrySeq is set by the API when the saved pool still needs reconciliation.
	ResizeRetrySeq int64 `json:"resize_retry_seq"`
	// LastRedeploy is the outcome reported for the latest served settings
	// redeploy, nil when none has been reported.
	LastRedeploy *RedeployOutcome `json:"last_redeploy"`
}

// Settings-redeploy outcomes recorded in apps.last_redeploy_outcome.
const (
	RedeployCompleted = "completed"
	RedeployPartial   = "partial"
	RedeploySkipped   = "skipped"
	RedeployFailed    = "failed"
)

// RedeployOutcome is how the settings redeploy for Seq ended. Reason is a
// stable token for a skip (activation_deferred, quarantined, no_deployment,
// not_running), the verb ("restart", "deploy", "rollback") when a fresh boot
// served the seq, or the failure text.
type RedeployOutcome struct {
	Seq     int64     `json:"seq"`
	Outcome string    `json:"outcome"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}

// PlacementMap parses ReplicaPlacement into a {tier: count} map. It returns nil
// when placement is unset (all replicas on the default tier) or when the stored
// JSON is malformed, so callers treat an unreadable placement the same as none.
func (a App) PlacementMap() map[string]int {
	if a.ReplicaPlacement == "" {
		return nil
	}
	var m map[string]int
	if err := json.Unmarshal([]byte(a.ReplicaPlacement), &m); err != nil {
		return nil
	}
	return m
}

// MarkElasticOrphanRisk and ClearElasticOrphanRisk maintain the server's own
// record of whether an elastic worker may outlive its knowledge of it. They
// leave updated_at alone: the marker is not part of the app a deploy plan
// describes, and a worker spawn must not invalidate the revision such a plan
// is pinned to.
func (s *Store) MarkElasticOrphanRisk(appID int64) error {
	res, err := s.db.Exec(`UPDATE apps SET elastic_orphan_risk = 1 WHERE id = ?`, appID)
	if err != nil {
		return fmt.Errorf("mark elastic orphan risk: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ClearElasticOrphanRisk(appID int64) error {
	_, err := s.db.Exec(`UPDATE apps SET elastic_orphan_risk = 0 WHERE id = ?`, appID)
	if err != nil {
		return fmt.Errorf("clear elastic orphan risk: %w", err)
	}
	return nil
}

func (s *Store) AppElasticOrphanRisk(appID int64) (bool, error) {
	var risk int
	if err := s.db.QueryRow(`SELECT elastic_orphan_risk FROM apps WHERE id = ?`, appID).Scan(&risk); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	return risk != 0, nil
}

// MissStatus returns the lifecycle status the proxy should use when a request
// arrives for this app and no live backend exists, plus the crash reason when
// applicable. A pending deployment row means a deploy or rollback is in
// flight right now: BeginDeployment records it before the running pool is
// torn down, and every handler path resolves it (promote or fail; startup
// reconciliation covers a crash mid-deploy). It therefore takes precedence
// over the stored status, which is stale during the deploy window ("stopped"
// for a first deploy, "running" for a redeploy, "crashed" while a fix
// deploys).
//
// The one row that can outlive its deploy is a PromoteDeployment failure
// (deliberately left pending with the new pool live). To keep that stale row
// from masking a later stop or crash behind an unbounded deploying page, the
// terminal statuses trust the row only while deployInFlight reports that this
// instance actually holds the app's deploy lock. The non-terminal statuses
// stay row-only: "running" means the pool serves (the miss path is barely
// reachable), and a "hibernated" app still wakes because the proxy keeps
// firing the wake trigger for the deploying status. Row-only for non-terminal
// statuses also keeps the deploying page on clustered standbys, which never
// hold the lock; their stopped/crashed windows degrade to the previous pages.
func (a *App) MissStatus(deployInFlight bool) (status, reason string) {
	return missStatus(a.Status, a.LastError, a.LastDeploymentStatus, deployInFlight)
}

func missStatus(appStatus, lastError, lastDeploymentStatus string, deployInFlight bool) (status, reason string) {
	// Starting a corrective deployment does not repair incompatible data.
	// Preserve this fence until successful producer/deployment completion.
	if appStatus == "failed" {
		return appStatus, lastError
	}
	if lastDeploymentStatus == DeploymentPending {
		switch appStatus {
		case "stopped", "crashed":
			if deployInFlight {
				return "deploying", ""
			}
			// Stale pending row next to a terminal status: show the truth
			// page. The wake CAS cannot recover a stopped/crashed app, so the
			// deploying page would spin forever here.
		case "running", "hibernated", "waking", "degraded":
			return "deploying", ""
		}
		// Any other status (e.g. a "deleting" tombstone retained after a
		// failed cleanup) keeps its own semantics: an explicit allowlist so a
		// stale pending row can never dress an unforeseen state up as an
		// in-flight deploy.
	}
	return appStatus, lastError
}

// deploymentSummarySQL is the SELECT fragment that adds the deployment-derived
// columns (last_deployed_at, release_number, released_at, current_version,
// content_digest, last_deployment_status) to an apps query. Kept as a constant
// so every App query stays in sync; append it wherever appColumns is selected.
const deploymentSummarySQL = `
		(SELECT MAX(created_at) FROM deployments WHERE app_id = apps.id AND serving_activation_id IS NULL) AS last_deployed_at,
		(SELECT COUNT(*) FROM deployments
		   WHERE app_id = apps.id AND serving_activation_id IS NULL AND status = 'succeeded') AS release_number,
		(SELECT created_at FROM deployments
		   WHERE app_id = apps.id AND serving_activation_id IS NULL AND status = 'succeeded'
		   ORDER BY id DESC LIMIT 1) AS released_at,
		(SELECT version FROM deployments WHERE app_id = apps.id AND serving_activation_id IS NULL ORDER BY created_at DESC, id DESC LIMIT 1) AS current_version,
		(SELECT content_digest FROM deployments
		   WHERE app_id = apps.id AND serving_activation_id IS NULL AND status = 'succeeded'
		   ORDER BY created_at DESC, id DESC LIMIT 1) AS content_digest,
		` + lastDeploymentStatusSQL + ` AS last_deployment_status`

// lastDeploymentStatusSQL selects the status of an app's newest deployment.
// Its ORDER BY matches idx_deployments_app_created, so it reads the newest
// rows from the index whatever the length of the history.
const lastDeploymentStatusSQL = `(SELECT status FROM deployments WHERE app_id = apps.id AND serving_activation_id IS NULL
		   ORDER BY created_at DESC, id DESC LIMIT 1)`

// deploymentStatusOnlySQL fills the same six columns as deploymentSummarySQL
// but computes only last_deployment_status; the other five are constants that
// scanApp reads as their zero values. The watcher's per-tick lists use it
// because the reconciler consults no other deployment-derived field, and the
// release counters cost a scan of each app's deployment history.
// release_number is 0 rather than NULL because scanApp reads it into an int.
const deploymentStatusOnlySQL = `
		NULL AS last_deployed_at, 0 AS release_number, NULL AS released_at,
		NULL AS current_version, NULL AS content_digest,
		` + lastDeploymentStatusSQL + ` AS last_deployment_status`

// appColumns is the plain apps.* column list shared by every App SELECT, in the
// exact order scanApp expects. It is kept as a single constant so the column
// list and scanApp never drift across the queries below; each query appends
// deploymentSummarySQL for the joined release/deployment summary fields.
const appColumns = `id, slug, name, project_slug, owner_id, access, status,
		       replicas, max_sessions_per_replica, deploy_count,
		       hibernate_timeout_minutes,
		       memory_limit_mb, cpu_quota_percent,
		       created_at, updated_at,
		       managed_by, replica_placement,
		       autoscale_enabled, autoscale_min_replicas, autoscale_max_replicas, autoscale_target,
		       last_autoscale_at, identity_headers, usage_identity_mode, min_warm_replicas,
		       last_error, crashed_at, description, icon_mime, icon_emoji, producer_recovery_status,
		       worker_isolation, worker_grouped_size, worker_max_workers, worker_warm_spares,
		       worker_max_session_lifetime_secs, ephemeral_data_ack, render_seconds, availability,
		       redeploy_seq_launched, redeploy_full_seq, redeploy_claim_seq, last_redeploy_seq, last_redeploy_outcome,
		       last_redeploy_reason, last_redeploy_at,`

// appColumnsLean is appColumns without its trailing comma, for queries that
// select only the plain apps.* columns and never append deploymentSummarySQL.
// Derived rather than duplicated so the two column lists can never drift.
var appColumnsLean = strings.TrimSuffix(appColumns, ",")

type CreateAppParams struct {
	Availability string // empty defaults to inherit; development creation defaults to off
	Slug         string
	Name         string
	ProjectSlug  string
	OwnerID      int64
	// Access must be one of ValidAppVisibilities; validated by callers before
	// calling CreateApp. The SQL column DEFAULT 'private' acts as a last-resort
	// safety net only when the column is omitted from the INSERT entirely.
	Access string
}

// CreateApp inserts an app and lazily creates its project row. projectCreated
// reports whether the project row was new, so the caller can audit it under
// the acting user. project_slug is always written explicitly: the legacy
// column DEFAULT 'default' (still present in the SQLite schema, see migration
// 050) must never apply again.
func (s *Store) CreateApp(p CreateAppParams) (bool, error) {
	_, projectCreated, err := s.CreateAppWithID(p)
	return projectCreated, err
}

// CreateAppWithID returns the inserted identity even if the slug is later reused.
func (s *Store) CreateAppWithID(p CreateAppParams) (int64, bool, error) {
	var id int64
	err := s.db.QueryRow(
		`INSERT INTO apps (slug, name, project_slug, owner_id, access, availability)
		VALUES (?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'inherit')) RETURNING id`,
		p.Slug, p.Name, p.ProjectSlug, p.OwnerID, p.Access, p.Availability,
	).Scan(&id)
	if err != nil {
		if s.d.isUniqueViolation(err) {
			return 0, false, fmt.Errorf("create app: %w", ErrSlugTaken)
		}
		return 0, false, fmt.Errorf("create app: %w", err)
	}
	projectCreated, err := s.EnsureProject(p.ProjectSlug)
	return id, projectCreated, err
}

func (s *Store) GetAppBySlug(slug string) (*App, error) {
	defer s.timed("GetAppBySlug")()
	stmt, err := s.appLookup.get(s, `SELECT `+appColumns+deploymentSummarySQL+` FROM apps WHERE slug = ?`)
	if err != nil {
		return nil, err
	}
	return scanApp(stmt.QueryRow(slug))
}

// GetAppForAccess returns the app's own columns for an access decision: who
// owns it, who may reach it, and what to call it. It skips the deployment
// summary GetAppBySlug computes, so LastDeployedAt, ReleaseNumber, ReleasedAt,
// CurrentVersion, ContentDigest and LastDeploymentStatus are left zero.
func (s *Store) GetAppForAccess(slug string) (*App, error) {
	defer s.timed("GetAppForAccess")()
	stmt, err := s.appAccessLookup.get(s, `SELECT `+appColumnsLean+` FROM apps WHERE slug = ?`)
	if err != nil {
		return nil, err
	}
	return scanAppLean(stmt.QueryRow(slug))
}

// AppRouting is the part of an app the proxy consults on every request: what
// to call it, who may reach it, and which page to show while it cannot serve.
type AppRouting struct {
	Name                 string
	Access               string
	Status               string
	LastError            string
	LastDeploymentStatus string
}

// MissStatus reports the status page for a request that found no routable
// replica, exactly as App.MissStatus does for the full app row.
func (a *AppRouting) MissStatus(deployInFlight bool) (status, reason string) {
	return missStatus(a.Status, a.LastError, a.LastDeploymentStatus, deployInFlight)
}

// appRoutingSQL reads only the routing fields. Unlike the full app lookup it
// carries no release counters, so its cost does not grow with the app's
// deployment history.
const appRoutingSQL = `SELECT name, access, status, COALESCE(last_error, ''),
		COALESCE(` + lastDeploymentStatusSQL + `, '')
	FROM apps WHERE slug = ?`

// GetAppRoutingBySlug returns the routing fields of the app with slug, or
// ErrNotFound. It is the per-request proxy lookup; use GetAppBySlug for
// anything that needs the rest of the app.
func (s *Store) GetAppRoutingBySlug(slug string) (*AppRouting, error) {
	defer s.timed("GetAppRoutingBySlug")()
	stmt, err := s.appRoutingLookup.get(s, appRoutingSQL)
	if err != nil {
		return nil, err
	}
	var a AppRouting
	err = stmt.QueryRow(slug).Scan(&a.Name, &a.Access, &a.Status, &a.LastError, &a.LastDeploymentStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetApp is an alias for GetAppBySlug.
func (s *Store) GetApp(slug string) (*App, error) {
	return s.GetAppBySlug(slug)
}

// inPlaceholders returns an "?,?,..." fragment and the args slice for an IN
// clause of n items. The bound DB rewrites `?` to the active dialect. Returns
// ("", nil) for n==0 so callers can short-circuit rather than emit "IN ()".
func inPlaceholders[T any](items []T) (string, []any) {
	if len(items) == 0 {
		return "", nil
	}
	args := make([]any, len(items))
	ph := make([]byte, 0, len(items)*2)
	for i, it := range items {
		if i > 0 {
			ph = append(ph, ',')
		}
		ph = append(ph, '?')
		args[i] = it
	}
	return string(ph), args
}

func (s *Store) GetAppByID(id int64) (*App, error) {
	row := s.db.QueryRow(`
		SELECT `+appColumns+deploymentSummarySQL+`
		FROM apps WHERE id = ?`, id)
	return scanApp(row)
}

func (s *Store) ListApps(limit, offset int) ([]*App, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	return s.queryApps(`
		SELECT `+appColumns+deploymentSummarySQL+`
		FROM apps ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, limit, offset)
}

// ListAppsLean is ListApps without deploymentSummarySQL: it returns the same
// rows in the same order with every plain apps.* field populated, but leaves
// the six deployment-derived fields (LastDeployedAt, ReleaseNumber,
// ReleasedAt, CurrentVersion, ContentDigest, LastDeploymentStatus) at their
// zero value. deploymentSummarySQL runs six correlated subqueries against
// deployments per row; use this for a caller that never reads any of those
// six fields, to skip that cost on a whole-fleet listing.
func (s *Store) ListAppsLean(limit, offset int) ([]*App, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	rows, err := s.db.Query(`
		SELECT `+appColumnsLean+`
		FROM apps ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []*App
	for rows.Next() {
		app, err := scanAppLean(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

// CountApps returns the total number of apps, matching the row set ListApps
// draws its page from (no WHERE clause). Used to report an accurate "total" in
// a paginated response without loading every row into memory just to count them.
func (s *Store) CountApps() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM apps`).Scan(&n)
	return n, err
}

// ListAppsInSlugs returns the page of apps whose slug is in the allowlist,
// for a scoped identity (a deploy token or service account restricted to a
// fixed set of apps, see auth.ContextUser.AppScope) whose role would
// otherwise see the whole fleet. The allowlist is bound as a single
// parameter regardless of size (see dialect.slugAllowlistClause), so it never
// approaches the backend's per-statement bind-variable limit the way an
// "IN (?,?,...)" placeholder per slug would. An empty allowlist means "no
// apps" (AppScopeRestricted with no slugs) and returns immediately without
// touching the database.
func (s *Store) ListAppsInSlugs(slugs []string, limit, offset int) ([]*App, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	arg, err := s.d.slugAllowlistArg(slugs)
	if err != nil {
		return nil, err
	}
	return s.queryApps(`
		SELECT `+appColumns+deploymentSummarySQL+`
		FROM apps
		WHERE `+s.d.slugAllowlistClause()+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, arg, limit, offset)
}

// CountAppsInSlugs returns the number of apps in the allowlist, matching the
// row set ListAppsInSlugs draws its page from. An empty allowlist returns 0
// without touching the database, matching ListAppsInSlugs.
func (s *Store) CountAppsInSlugs(slugs []string) (int, error) {
	if len(slugs) == 0 {
		return 0, nil
	}
	arg, err := s.d.slugAllowlistArg(slugs)
	if err != nil {
		return 0, err
	}
	var n int
	err = s.db.QueryRow(`
		SELECT COUNT(*) FROM apps
		WHERE `+s.d.slugAllowlistClause(), arg).Scan(&n)
	return n, err
}

// ListWakingApps returns all apps whose status is 'waking'. Used by the
// active owner's runOnce reconciler to drive apps whose wake was triggered by
// a standby instance (which issues the BeginWake CAS but cannot deploy).
//
// Of the deployment-derived fields only LastDeploymentStatus is populated;
// LastDeployedAt, ReleaseNumber, ReleasedAt, CurrentVersion and ContentDigest
// are left at their zero values (see deploymentStatusOnlySQL).
func (s *Store) ListWakingApps() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentStatusOnlySQL + `
		FROM apps WHERE status = 'waking'`)
}

// ListRunningApps returns apps whose pools may still contain live processes.
// Degraded apps are included because a schedule activation can legitimately
// start from that state and leave a recoverable surge across server restart.
func (s *Store) ListRunningApps() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentSummarySQL + `
		FROM apps WHERE status IN ('running', 'degraded')`)
}

// ListHibernatedApps returns all apps whose status is 'hibernated'. Used on
// startup by the warm-restore pass to re-boot and re-freeze apps that were warm
// before a server restart, so their next access is a warm resume rather than a
// cold boot (a frozen process does not survive a service restart).
func (s *Store) ListHibernatedApps() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentSummarySQL + `
		FROM apps WHERE status = 'hibernated'`)
}

// CountRunningApps returns the number of apps currently in the running state.
// Used by the fleet metrics gauge.
func (s *Store) CountRunningApps() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM apps WHERE status = 'running'`).Scan(&n)
	return n, err
}

// CountCrashedApps returns the number of apps currently in the crashed state -
// apps that exhausted their restart budget and are serving nothing. Used by the
// fleet metrics gauge so operators can alert on the most actionable condition.
func (s *Store) CountCrashedApps() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM apps WHERE status = 'crashed'`).Scan(&n)
	return n, err
}

// CountRunningReplicas returns the number of replica rows currently in the
// running state across all apps. Used by the fleet metrics gauge.
func (s *Store) CountRunningReplicas() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM replicas WHERE status = ?`, ReplicaStatusRunning).Scan(&n)
	return n, err
}

// ListReconcilableApps returns all apps whose status is 'running' or 'degraded'
// - the states the watchdog reconciler may act on. Degraded apps are included so
// a re-placed lost replica (or a recovered crashed slot) can heal the app back
// to running; the narrower ListRunningApps stays reserved for startup recovery,
// which must not re-adopt degraded apps.
//
// Of the deployment-derived fields only LastDeploymentStatus is populated;
// LastDeployedAt, ReleaseNumber, ReleasedAt, CurrentVersion and ContentDigest
// are left at their zero values (see deploymentStatusOnlySQL).
func (s *Store) ListReconcilableApps() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentStatusOnlySQL + `
		FROM apps WHERE status IN ('running', 'degraded')`)
}

// ListCrashedAppsWithLostReplicas returns crashed apps that still have at
// least one lost replica. A crashed app has left the reconcilable set, but a
// lost replica means its worker died: the restart budget that terminalized the
// app was spent dialing a dead worker, not against the app itself. The watcher
// revives exactly this set back to degraded so the lost-replica healing path
// can re-place the slots once a healthy worker exists.
func (s *Store) ListCrashedAppsWithLostReplicas() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentSummarySQL + `
		FROM apps
		WHERE status = 'crashed'
		AND EXISTS (
			SELECT 1 FROM replicas r
			WHERE r.app_id = apps.id AND r.status = '` + ReplicaStatusLost + `'
		)`)
}

// ReviveCrashedApp atomically transitions a crashed app back to "degraded" and
// reports whether the transition happened. The CAS keeps any concurrent
// transition (delete, manual restart, redeploy) authoritative: only an app
// still crashed at write time is revived. The crash diagnostic is cleared like
// every other transition out of "crashed".
func (s *Store) ReviveCrashedApp(slug string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE apps SET status = 'degraded', operator_stopped = 0, last_error = '', crashed_at = 0, updated_at = CURRENT_TIMESTAMP
		   WHERE slug = ? AND status = 'crashed'`,
		slug,
	)
	if err != nil {
		return false, fmt.Errorf("revive crashed app: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListAutoscaleApps returns apps that have opted into autoscaling and are in a
// state the controller may act on (running or degraded). Stopped, hibernated,
// and deploying apps are excluded so the controller never resurrects or fights
// another lifecycle path; the scale primitives apply the same status guard.
func (s *Store) ListAutoscaleApps() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentSummarySQL + `
		FROM apps WHERE autoscale_enabled = 1 AND status IN ('running', 'degraded')`)
}

// MarkAppAutoscaled starts the cooldown at write time on the database
// clock. A deleted app has no cooldown to update, even if a new app has
// already taken its slug.
func (s *Store) MarkAppAutoscaled(appID int64) error {
	if _, err := s.db.Exec(`UPDATE apps SET last_autoscale_at = `+s.d.nowEpoch()+` WHERE id = ?`, appID); err != nil {
		return fmt.Errorf("set last_autoscale_at: %w", err)
	}
	return nil
}

// NowEpoch returns the database server's current time as Unix epoch seconds.
// Control-plane instances use it to check cooldowns across failover.
func (s *Store) NowEpoch() (int64, error) {
	var e int64
	if err := s.db.QueryRow(`SELECT ` + s.d.nowEpoch()).Scan(&e); err != nil {
		return 0, fmt.Errorf("db now epoch: %w", err)
	}
	return e, nil
}

// ListDeletingApps returns all apps left in the 'deleting' tombstone state.
// handleDeleteApp marks an app 'deleting' before doing disk cleanup; a crash
// (or a cleanup failure) between the tombstone and the row delete leaves such
// rows behind for startup reconciliation to finish.
func (s *Store) ListDeletingApps() ([]*App, error) {
	return s.queryApps(`
		SELECT ` + appColumns + deploymentSummarySQL + `
		FROM apps WHERE status = 'deleting'`)
}

// AllSlugs returns every app slug regardless of status. Used by the startup
// orphan-directory sweep to decide which on-disk slug dirs have no owning row.
func (s *Store) AllSlugs() ([]string, error) {
	rows, err := s.db.Query(`SELECT slug FROM apps`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var slugs []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		slugs = append(slugs, slug)
	}
	return slugs, rows.Err()
}

func (s *Store) ListAppsVisibleToUser(userID int64, limit, offset int) ([]*App, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	return s.queryApps(`
		SELECT `+appColumns+deploymentSummarySQL+`
		FROM apps
		WHERE `+appVisibleToUserWhere+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, userID, userID, userID, limit, offset)
}

// ListAppsVisibleToUserLean is ListAppsVisibleToUser without
// deploymentSummarySQL; see ListAppsLean for what that skips and why.
func (s *Store) ListAppsVisibleToUserLean(userID int64, limit, offset int) ([]*App, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	rows, err := s.db.Query(`
		SELECT `+appColumnsLean+`
		FROM apps
		WHERE `+appVisibleToUserWhere+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, userID, userID, userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []*App
	for rows.Next() {
		app, err := scanAppLean(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

// CountAppsVisibleToUser returns the number of apps visible to userID, matching
// the row set ListAppsVisibleToUser draws its page from (same WHERE clause).
// Used to report an accurate "total" in a paginated response without loading
// every visible row into memory just to count them.
func (s *Store) CountAppsVisibleToUser(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT COUNT(*) FROM apps
		WHERE `+appVisibleToUserWhere, userID, userID, userID).Scan(&n)
	return n, err
}

// ListAppsVisibleToUserInSlugs returns the page of apps visible to userID
// that are also in the allowlist, for a scoped identity whose role still
// limits visibility by ownership, membership, or sharing on top of the
// allowlist (see auth.ContextUser.AppScope). The allowlist is bound as a
// single parameter regardless of size, exactly as ListAppsInSlugs. An empty
// allowlist means "no apps" and returns immediately without touching the
// database.
func (s *Store) ListAppsVisibleToUserInSlugs(userID int64, slugs []string, limit, offset int) ([]*App, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	arg, err := s.d.slugAllowlistArg(slugs)
	if err != nil {
		return nil, err
	}
	return s.queryApps(`
		SELECT `+appColumns+deploymentSummarySQL+`
		FROM apps
		WHERE (`+appVisibleToUserWhere+`)
		  AND `+s.d.slugAllowlistClause()+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, userID, userID, userID, arg, limit, offset)
}

// CountAppsVisibleToUserInSlugs returns the number of apps visible to userID
// that are also in the allowlist, matching the row set
// ListAppsVisibleToUserInSlugs draws its page from. An empty allowlist
// returns 0 without touching the database, matching
// ListAppsVisibleToUserInSlugs.
func (s *Store) CountAppsVisibleToUserInSlugs(userID int64, slugs []string) (int, error) {
	if len(slugs) == 0 {
		return 0, nil
	}
	arg, err := s.d.slugAllowlistArg(slugs)
	if err != nil {
		return 0, err
	}
	var n int
	err = s.db.QueryRow(`
		SELECT COUNT(*) FROM apps
		WHERE (`+appVisibleToUserWhere+`)
		  AND `+s.d.slugAllowlistClause(), userID, userID, userID, arg).Scan(&n)
	return n, err
}

// ListPublicApps returns only apps with access = 'public'. It is the ONLY
// query used for anonymous /.shinyhub/apps.json requests: ListAppsVisibleToUser
// also returns 'shared' apps, which are visible to authenticated users only,
// so reusing it for anonymous callers would leak shared apps.
func (s *Store) ListPublicApps(limit, offset int) ([]*App, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	return s.queryApps(`
		SELECT `+appColumns+deploymentSummarySQL+`
		FROM apps
		WHERE access = 'public'
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, limit, offset)
}

type UpdateAppStatusParams struct {
	// OperatorStopped is set only by a confirmed explicit stop operation.
	OperatorStopped bool

	// PreserveRecoveryIntent is for failed automatic operations, not explicit lifecycle choices.
	PreserveRecoveryIntent bool

	// Reason requests an atomic app_status_changed audit for a real transition.
	Reason string
	// BestEffortAudit keeps recovery status truthful when audit storage is
	// unavailable. A failed insert is retried/logged after the status commits.
	// Authoritative promotion leaves this false to require an atomic audit.
	BestEffortAudit bool
	// Audit identifies the initiating principal for an audited transition.
	Audit AuditEventParams

	Slug   string
	Status string
	// LastError is recorded for a non-"crashed" status write (e.g. "failed");
	// zero value clears it, matching every existing caller that leaves it
	// unset because a plain status change (start, stop, hibernate, ...) has no
	// diagnostic to record. Ignored when Status is "crashed" - see below.
	LastError string
}

func updateAppStatusRow(q Execer, p UpdateAppStatusParams) error {
	recovery := "producer_recovery_status = ''"
	if p.OperatorStopped && p.Status != "stopped" {
		return fmt.Errorf("operator stop intent requires stopped status")
	}
	intent := "operator_stopped = 0"
	if p.Status == "stopped" {
		intent = "operator_stopped = CASE WHEN status = 'stopped' THEN operator_stopped ELSE 0 END"
		if p.OperatorStopped {
			intent = "operator_stopped = 1"
		}
	}
	recovery += ", " + intent
	if p.PreserveRecoveryIntent {
		recovery = "producer_recovery_status = producer_recovery_status, " + intent
	}
	query := `UPDATE apps SET status = ?, ` + recovery + `, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`
	args := []any{p.Status, p.Slug}
	if p.Status != "crashed" {
		query = `UPDATE apps SET status = ?, ` + recovery + `, last_error = ?, crashed_at = 0, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`
		args = []any{p.Status, p.LastError, p.Slug}
	}
	if p.Status != "deleting" {
		query += ` AND status <> 'deleting'`
	}
	result, err := q.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("update app status: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("app status rows affected: %w", err)
	}
	if n == 0 {
		if p.Status == "deleting" {
			return ErrNotFound
		}
		// The guarded write matched nothing: the app is either gone or
		// tombstoned. Tell them apart, and never report a failed read as
		// either, since a caller acts differently on each.
		var current string
		switch err := q.QueryRow(`SELECT status FROM apps WHERE slug = ?`, p.Slug).Scan(&current); {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("read app status after refused update: %w", err)
		case current == "deleting":
			return fmt.Errorf("set app %q %s: %w", p.Slug, p.Status, ErrAppDeleting)
		}
		return ErrNotFound
	}
	return nil
}

type appStatusTransition struct {
	slug, from, to, reason string
	retryAudit             *AuditEventParams
}

func (s *Store) logAppStatusTransition(c *appStatusTransition) {
	if c != nil {
		slog.Info("app_status_changed", "slug", c.slug, "from", c.from, "to", c.to, "reason", c.reason)
		if c.retryAudit != nil {
			s.LogAuditEvent(*c.retryAudit)
		}
	}
}

func recordAppStatusTransition(tx writeTx, slug, previous, target, reason string, audit AuditEventParams, bestEffort bool) (*appStatusTransition, error) {
	if previous == target {
		return nil, nil
	}
	detail, err := json.Marshal(map[string]any{"from": previous, "to": target, "reason": reason})
	if err != nil {
		return nil, err
	}
	audit.Action, audit.ResourceType, audit.ResourceID, audit.Detail = "app_status_changed", "app", slug, string(detail)
	change := &appStatusTransition{slug: slug, from: previous, to: target, reason: reason}
	if bestEffort {
		// PostgreSQL aborts a transaction after a rejected insert; isolate the
		// optional audit so the recovery status can still commit on both DBs.
		if _, err := tx.Exec(`SAVEPOINT app_status_audit`); err != nil {
			return nil, err
		}
	}
	if err := insertAuditEvent(tx.Exec, audit); err != nil {
		if !bestEffort {
			return nil, fmt.Errorf("audit app status: %w", err)
		}
		if _, rollbackErr := tx.Exec(`ROLLBACK TO SAVEPOINT app_status_audit`); rollbackErr != nil {
			return nil, rollbackErr
		}
		change.retryAudit = &audit
	}
	if bestEffort {
		if _, err := tx.Exec(`RELEASE SAVEPOINT app_status_audit`); err != nil {
			return nil, err
		}
	}
	return change, nil
}

// updateAppStatusTx composes status and its audit into an existing writer.
func updateAppStatusTx(tx writeTx, p UpdateAppStatusParams) (*appStatusTransition, error) {
	if _, err := tx.Exec(`UPDATE apps SET status = status WHERE slug = ?`, p.Slug); err != nil {
		return nil, fmt.Errorf("lock app status: %w", err)
	}
	var previous string
	if err := tx.QueryRow(`SELECT status FROM apps WHERE slug = ?`, p.Slug).Scan(&previous); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read app status: %w", err)
	}
	if err := updateAppStatusRow(tx, p); err != nil {
		return nil, err
	}
	if p.Reason == "" {
		return nil, nil
	}
	return recordAppStatusTransition(tx, p.Slug, previous, p.Status, p.Reason, p.Audit, p.BestEffortAudit)
}

func (s *Store) UpdateAppStatus(p UpdateAppStatusParams) error {
	if p.Reason == "" {
		return updateAppStatusRow(s.db, p)
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("begin app status: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	change, err := updateAppStatusTx(tx, p)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit app status: %w", err)
	}
	s.logAppStatusTransition(change)
	return nil
}

// parkedReplicaAssignments clears the runtime identity that makes a replica row
// routable, so nothing can dispatch to a process that is gone. Exit fields are
// deliberately absent: they feed Replica.LastExit, so an operator can still see
// when and why the old process disappeared without the historical event
// masquerading as the replica's current state. Placement and deployment
// provenance are retained for the same reason.
const parkedReplicaAssignments = `
		SET pid = NULL, port = NULL, status = 'stopped',
		    endpoint_url = '', worker_id = '', desired_state = 'stopped',
		    updated_at = `

// liveActivationOwnsReplica excludes a replica slot a schedule activation is
// still driving. That activation repairs its own slots, so parking one
// underneath it would strand the rollout. One definition, used by every path
// that parks a recovered replica.
const liveActivationOwnsReplica = `
		  AND NOT EXISTS (
		      SELECT 1 FROM schedule_activations sa
		      WHERE sa.id = replicas.activation_id
		        AND sa.status IN ('pending', 'deferred_interval', 'deferred_capacity', 'repairing', 'running')
		  )`

// MarkRecoveryHibernated atomically parks an app whose serving processes were
// all proved absent during control-plane startup recovery. The app remains
// wakeable, while its formerly serving replica rows describe current reality
// instead of the intermediate crash observations used to reach that
// conclusion. Rows already parked by warm shrinking remain warm.
//
// An app already parked is accepted rather than rejected. The status guard is
// there to protect a decided state (an intentional stop, a genuinely crashed
// app), not to require that the app row change value: a pass that finds the
// app parked and its replica rows still claiming to be running is exactly the
// half-finished park this repairs. Rejecting it left those rows contradicting
// the app forever, and the API's replica overlay then reported the wakeable app
// as crashed.
func (s *Store) MarkRecoveryHibernated(slug string) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("begin recovery hibernate: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.Exec(`
		UPDATE apps
		SET status = 'hibernated', operator_stopped = 0, last_error = '', crashed_at = 0,
		    updated_at = CURRENT_TIMESTAMP
		WHERE slug = ? AND status IN ('running', 'degraded', 'hibernated')`, slug)
	if err != nil {
		return fmt.Errorf("mark recovery hibernated: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark recovery hibernated rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}

	if _, err := tx.Exec(`
		UPDATE replicas`+parkedReplicaAssignments+s.d.nowEpoch()+`
		WHERE app_id = (SELECT id FROM apps WHERE slug = ?)
		  AND desired_state = 'running'`+liveActivationOwnsReplica, slug); err != nil {
		return fmt.Errorf("park recovery replicas: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit recovery hibernate: %w", err)
	}
	return nil
}

// ParkedReplica names a replica slot the stranded sweep repaired. A repaired
// row was written by an earlier control plane, so this process has logged
// nothing else about it: naming the slot rather than only the app is the whole
// record that its runtime identity was cleared here.
//
// The identity itself is deliberately not carried. RETURNING yields a row as it
// is after the update, where pid and port are already NULL, and reading them
// beforehand would turn the repair back into a read-then-write transaction -
// the shape this file documents as deadlock-prone under SQLite WAL. The native
// path that can record an unconfirmed stop already logs pid and port at the
// moment it happens.
type ParkedReplica struct {
	Slug  string
	Index int
}

// ParkStrandedReplicas repairs replica rows that contradict an app which is not
// serving: a row still demanding to run, for a process already proved dead,
// under an app that is parked or stopped. The API projects replica state onto
// the app, so one such row reports a wakeable app as crashed, which every
// readiness gate reads as terminal. It returns the slots it repaired.
//
// This is the self-healing counterpart to MarkRecoveryHibernated, which can
// only fix an app that startup recovery examines. Recovery scans running and
// degraded apps, so a contradiction recorded under an already-parked app - by
// an older binary, or by a restored backup - is otherwise unreachable and
// permanent.
//
// It is deliberately narrower than the park above, because it runs over apps
// nothing has just examined. Only 'crashed' rows qualify: a crash is a proved
// absence, whereas a 'lost' row is indeterminate and may still have a live
// process behind it, so clearing its identity could let a replacement launch
// alongside the survivor. Warm rows are an intentional park and are left alone.
func (s *Store) ParkStrandedReplicas() ([]ParkedReplica, error) {
	// Every column is table-qualified. The predicate reads a replicas.status
	// beside a subquery over apps.status, and both tables carry that column
	// name: unqualified, the two conditions read as the same test.
	const strandedPredicate = `
		  replicas.status = 'crashed'
		  AND replicas.desired_state = 'running'
		  AND replicas.app_id IN (SELECT apps.id FROM apps WHERE apps.status IN ('hibernated', 'suspended', 'stopped'))` +
		liveActivationOwnsReplica

	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return nil, fmt.Errorf("begin park stranded replicas: %w", err)
	}
	defer tx.Rollback()

	// RETURNING rather than SELECT-then-UPDATE: the returned set is then the set
	// actually written. A separate SELECT would name apps a concurrent wake moved
	// out of the predicate before the UPDATE ran, so the caller would log a
	// repair that never happened.
	rows, err := tx.Query(`
		UPDATE replicas` + parkedReplicaAssignments + s.d.nowEpoch() + `
		WHERE` + strandedPredicate + `
		RETURNING app_id, idx`)
	if err != nil {
		return nil, fmt.Errorf("park stranded replicas: %w", err)
	}
	type parkedRow struct {
		appID int64
		index int
	}
	var parked []parkedRow
	for rows.Next() {
		var row parkedRow
		if err := rows.Scan(&row.appID, &row.index); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan parked replica: %w", err)
		}
		parked = append(parked, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate parked replicas: %w", err)
	}
	if len(parked) == 0 {
		return nil, nil
	}

	// The slug is a label for the caller's log, so an id that will not resolve is
	// skipped rather than failing: a name lookup must never roll back a repair
	// that has already been proved correct by the predicate. Resolved once per
	// app, since one app can strand several slots.
	slugs := make(map[int64]string, len(parked))
	for _, row := range parked {
		if _, done := slugs[row.appID]; done {
			continue
		}
		var slug string
		switch err := tx.QueryRow(`SELECT slug FROM apps WHERE id = ?`, row.appID).Scan(&slug); {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return nil, fmt.Errorf("resolve parked app %d: %w", row.appID, err)
		}
		slugs[row.appID] = slug
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit park stranded replicas: %w", err)
	}

	repaired := make([]ParkedReplica, 0, len(parked))
	for _, row := range parked {
		if slug, ok := slugs[row.appID]; ok {
			repaired = append(repaired, ParkedReplica{Slug: slug, Index: row.index})
		}
	}
	slices.SortFunc(repaired, func(a, b ParkedReplica) int {
		if a.Slug != b.Slug {
			return strings.Compare(a.Slug, b.Slug)
		}
		return a.Index - b.Index
	})
	return repaired, nil
}

// MarkAppCrashed transitions an app into the "crashed" status and records why:
// reason is a short diagnostic (a boot error plus the tail of the app log, e.g.
// a Python traceback). It is the single entry point into the crashed state,
// shared by recovery, warm-restore, and the runtime watchdog when an app's
// replicas cannot be brought up. A "deleting" app is left untouched so an
// in-flight delete always wins. crashed_at is stamped on the database clock.
func (s *Store) MarkAppCrashed(slug, reason string) error {
	epoch, err := s.NowEpoch()
	if err != nil {
		return fmt.Errorf("mark app crashed: %w", err)
	}
	res, err := s.db.Exec(
		`UPDATE apps SET status = 'crashed', operator_stopped = 0, producer_recovery_status = '', last_error = ?, crashed_at = ?, updated_at = CURRENT_TIMESTAMP
		   WHERE slug = ? AND status != 'deleting'`,
		reason, epoch, slug,
	)
	if err != nil {
		return fmt.Errorf("mark app crashed: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// BeginWake atomically transitions a hibernated app to "waking" and reports
// whether THIS caller won the transition. It replaces the watcher's in-memory
// waking guard: exactly one caller (even across a brief two-process control-
// plane overlap during a zero-downtime handoff) gets won=true and performs the
// spawn; everyone else gets false and returns.
func (s *Store) BeginWake(slug string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE apps SET status = 'waking', operator_stopped = 0, updated_at = CURRENT_TIMESTAMP
		   WHERE slug = ? AND status = 'hibernated'`,
		slug,
	)
	if err != nil {
		return false, fmt.Errorf("begin wake: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AbortWake reverts a "waking" app to "hibernated" after a failed wake so a
// later request retries. It is a no-op if the app already moved on (e.g. a
// concurrent stop/delete moved it off "waking"), so it never clobbers a newer
// intent.
func (s *Store) AbortWake(slug string) error {
	if _, err := s.db.Exec(
		`UPDATE apps SET status = 'hibernated', operator_stopped = 0, updated_at = CURRENT_TIMESTAMP
		   WHERE slug = ? AND status = 'waking'`,
		slug,
	); err != nil {
		return fmt.Errorf("abort wake: %w", err)
	}
	return nil
}

// FinishWake transitions a "waking" app to "running" and reports whether the
// transition happened. It is conditional on the app still being "waking", so a
// concurrent stop/delete that moved the app off "waking" during the wake is not
// clobbered back to running (won=false, the caller leaves the newer status).
func (s *Store) FinishWake(slug string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE apps SET status = 'running', operator_stopped = 0, updated_at = CURRENT_TIMESTAMP
		   WHERE slug = ? AND status = 'waking'`,
		slug,
	)
	if err != nil {
		return false, fmt.Errorf("finish wake: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// HibernateApp atomically transitions a running app to "hibernated" and reports
// whether THIS caller won the transition. The CAS guards against a concurrent
// wake or handoff that already moved the app off "running": if the app is not
// in "running" state the transition is a no-op and won=false is returned.
//
// Callers must issue this CAS BEFORE stopping replicas so that any request
// arriving after the CAS commit hits BeginWake (hibernated->waking) instead of
// an app that is still "running" but has already had its pool removed.
func (s *Store) HibernateApp(slug string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE apps SET status = 'hibernated', operator_stopped = 0, updated_at = CURRENT_TIMESTAMP
		   WHERE slug = ? AND status = 'running'`,
		slug,
	)
	if err != nil {
		return false, fmt.Errorf("hibernate app: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AbortHibernate undoes a failed clustered sleep, including a wake requested
// during the stop. Leave a newer operator decision or a reused slug alone.
func (s *Store) AbortHibernate(appID int64) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE apps SET status = 'running', operator_stopped = 0, updated_at = CURRENT_TIMESTAMP
		   WHERE id = ? AND status IN ('hibernated', 'waking')`, appID,
	)
	if err != nil {
		return false, fmt.Errorf("abort hibernate: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordInterruptedSleep takes a worker out of routing after a partial stop.
// As with a stopped consumer awaiting cleanup, retain its identity until exit
// is confirmed. A drain inside the current pool still needs a replacement.
func (s *Store) RecordInterruptedSleep(slot *Replica, target int, exited bool) error {
	set := `status = 'stopped',
		desired_state = CASE WHEN desired_state = 'draining' THEN 'running' ELSE desired_state END,
		updated_at = ` + s.d.nowEpoch()
	if exited {
		set += `, pid = NULL, port = NULL, endpoint_url = '', worker_id = ''`
	}
	return s.changeReplicaDrain(slot, target, set)
}

func (s *Store) IncrementDeployCount(slug string) error {
	_, err := s.db.Exec(`UPDATE apps SET deploy_count = deploy_count + 1 WHERE slug = ?`, slug)
	if err != nil {
		return fmt.Errorf("increment deploy count: %w", err)
	}
	return nil
}

// DeleteApp permanently removes the app and all its associated data.
// FK cascades in the schema remove app_members and deployments automatically.
// What workers keep of the app is recorded for removal at the same time.
// Returns ErrNotFound if no app with the given slug exists.
func (s *Store) DeleteApp(slug string) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("delete app: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(insertWorkerAppRemovals, slug); err != nil {
		return fmt.Errorf("delete app: record it for the workers: %w", err)
	}
	result, err := tx.Exec(`DELETE FROM apps WHERE slug = ?`, slug)
	if err != nil {
		return fmt.Errorf("delete app: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete app rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// --- Deployments ---

type Deployment struct {
	ID            int64
	AppID         int64
	Version       string
	BundleDir     string
	Status        string
	ContentDigest string // "" until SetDeploymentDigest records it
	// ActivationToken is the opaque browser-facing identity of this deployment
	// generation. It is deliberately unrelated to the sequential database ID
	// and is never treated as an authorization capability.
	ActivationToken string
	CreatedAt       time.Time
	Origin          DeploymentOrigin
	// Prepared reports that this deployment finished its host-side preparation
	// (dependency build + post-deploy hooks). False on every row written before
	// the column existed, and on elastic deployments made before preparation ran
	// for them at all, so callers must treat false as "unknown" rather than
	// "definitely unprepared".
	Prepared bool
	// ProducerBarrierEntered is a durable fail-closed recovery fence. Once true,
	// a candidate producer may have replaced shared data even if this deployment
	// never reaches promotion; startup must not restore prior consumers.
	ProducerBarrierEntered bool
}

// Deployment status lifecycle. A deploy records DeploymentPending before any
// pool swap, then either DeploymentSucceeded once the new pool is serving or
// DeploymentFailed if the attempt aborts, or DeploymentBlocked for a preserved
// capacity refusal. Only succeeded rows belong to the release history.
const (
	DeploymentPending   = "pending"
	DeploymentSucceeded = "succeeded"
	DeploymentFailed    = "failed"
	// Blocked attempts never became serving releases and are not queued.
	DeploymentBlocked = "blocked"

	DeploymentOriginFleet    = "fleet"
	DeploymentOriginDirect   = "direct"
	DeploymentOriginRollback = "rollback"
	DeploymentOriginLegacy   = "legacy"

	DeploymentChannelFleet     = "fleet"
	DeploymentChannelDashboard = "dashboard"
	DeploymentChannelCLI       = "cli"
	DeploymentChannelAPI       = "api"
)

// DeploymentOrigin is durable attribution captured when a deployment row is
// created. Actor is an immutable username snapshot: UserID keeps relational
// identity while the snapshot survives a later rename or user deletion.
type DeploymentOrigin struct {
	PublisherName        string `json:"publisher_name,omitempty"`
	PublisherFingerprint string `json:"publisher_fingerprint,omitempty"`
	Kind                 string `json:"kind"`
	Channel              string `json:"channel,omitempty"`
	// DevelopmentSessionID groups the individually durable deployment attempts
	// produced by one remote development watch process.
	DevelopmentSessionID string `json:"development_session_id,omitempty"`
	UserID               *int64 `json:"user_id,omitempty"`
	Actor                string `json:"actor,omitempty"`
	CredentialID         *int64 `json:"credential_id,omitempty"`
	CredentialType       string `json:"credential_type,omitempty"`
	CredentialName       string `json:"credential_name,omitempty"`
}

func normalizeDeploymentOrigin(runID string, origin DeploymentOrigin) (DeploymentOrigin, error) {
	if runID != "" {
		origin.Kind = DeploymentOriginFleet
		origin.Channel = DeploymentChannelFleet
	}
	if origin.Kind == "" {
		origin.Kind = DeploymentOriginLegacy
	}
	switch origin.Kind {
	case DeploymentOriginFleet:
		if runID == "" {
			return DeploymentOrigin{}, fmt.Errorf("fleet deployment origin requires run id")
		}
		origin.Channel = DeploymentChannelFleet
	case DeploymentOriginDirect, DeploymentOriginRollback:
		switch origin.Channel {
		case DeploymentChannelDashboard, DeploymentChannelCLI, DeploymentChannelAPI:
		case "":
			origin.Channel = DeploymentChannelAPI
		default:
			return DeploymentOrigin{}, fmt.Errorf("invalid deployment origin channel %q", origin.Channel)
		}
	case DeploymentOriginLegacy:
		origin.Channel = ""
		origin.DevelopmentSessionID = ""
		origin.UserID = nil
		origin.Actor = ""
		origin.CredentialID = nil
		origin.CredentialType = ""
		origin.CredentialName = ""
	default:
		return DeploymentOrigin{}, fmt.Errorf("invalid deployment origin kind %q", origin.Kind)
	}
	if origin.Kind == DeploymentOriginFleet || origin.Kind == DeploymentOriginRollback {
		origin.DevelopmentSessionID = ""
	}
	return origin, nil
}

type CreateDeploymentParams struct {
	AppID          int64
	Version        string
	BundleDir      string
	RunID          string
	RestoredFromID *int64
	Origin         DeploymentOrigin
	// Status records the outcome of the deploy attempt. Empty defaults to
	// "succeeded" (a row created via this helper represents an already-live
	// bundle). The pending->succeeded/failed flow uses BeginDeployment.
	Status string
}

// ActiveDeploymentGeneration is the durable generation currently published
// for an app. The activation token may be exposed to an authorized app page;
// the deployment ID remains an internal routing identity.
type ActiveDeploymentGeneration struct {
	DeploymentID    int64
	ActivationToken string
}

func newActivationToken() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate deployment activation token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *Store) CreateDeployment(p CreateDeploymentParams) (*Deployment, error) {
	status := p.Status
	if status == "" {
		status = DeploymentSucceeded
	}
	origin, err := normalizeDeploymentOrigin(p.RunID, p.Origin)
	if err != nil {
		return nil, err
	}
	activationToken, err := newActivationToken()
	if err != nil {
		return nil, err
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return nil, fmt.Errorf("create deployment: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	var id int64
	err = tx.QueryRow(
		`INSERT INTO deployments (app_id, version, bundle_dir, status, run_id, restored_from_id, origin_kind, origin_channel, development_session_id, origin_user_id, origin_actor,
			 origin_credential_id, origin_credential_type, origin_credential_name, publisher_name,publisher_fingerprint, prior_schedule_snapshot_recorded, activation_token)
		 VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, 1, ?) RETURNING id`,
		p.AppID, p.Version, p.BundleDir, status, p.RunID, p.RestoredFromID,
		origin.Kind, origin.Channel, origin.DevelopmentSessionID, origin.UserID, origin.Actor,
		origin.CredentialID, origin.CredentialType, origin.CredentialName, origin.PublisherName, origin.PublisherFingerprint, activationToken,
	).Scan(&id)
	if err != nil {
		return nil, err
	}
	if status == DeploymentSucceeded {
		if _, err := tx.Exec(`UPDATE apps SET active_deployment_id = ? WHERE id = ?`, id, p.AppID); err != nil {
			return nil, fmt.Errorf("create deployment: publish active generation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create deployment: commit: %w", err)
	}
	return &Deployment{ID: id, AppID: p.AppID, Version: p.Version, BundleDir: p.BundleDir, Status: status, ActivationToken: activationToken, Origin: origin}, nil
}

func (s *Store) UpdateDeploymentStatus(id int64, status string) error {
	_, err := s.db.Exec(`UPDATE deployments SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("update deployment status: %w", err)
	}
	return nil
}

// BeginDeployment durably records the intent to deploy bundleDir BEFORE the
// running pool is touched. The row is 'pending' and is deliberately invisible
// to the authoritative "live bundle" reads (ListDeployments) until
// PromoteDeployment confirms the new pool is serving. If the server dies
// mid-deploy the row stays 'pending'; startup reconciliation fails it so it is
// never mistaken for a good deployment.
func (s *Store) BeginDeployment(appID int64, version, bundleDir string) (*Deployment, error) {
	return s.BeginDeploymentWithProvenance(appID, version, bundleDir, "", nil)
}

// BeginDeploymentWithProvenance records the fleet run that caused a deploy and,
// for rollbacks, the historical deployment whose bundle is being restored.
func (s *Store) BeginDeploymentWithProvenance(appID int64, version, bundleDir, runID string, restoredFromID *int64) (*Deployment, error) {
	origin := DeploymentOrigin{Kind: DeploymentOriginLegacy}
	if runID != "" {
		origin.Kind = DeploymentOriginFleet
	}
	return s.BeginDeploymentWithOrigin(appID, version, bundleDir, runID, restoredFromID, origin)
}

// BeginDeploymentWithOrigin records both linked fleet metadata and direct
// deployment attribution before the running pool is touched.
func (s *Store) BeginDeploymentWithOrigin(appID int64, version, bundleDir, runID string, restoredFromID *int64, origin DeploymentOrigin) (*Deployment, error) {
	origin, err := normalizeDeploymentOrigin(runID, origin)
	if err != nil {
		return nil, fmt.Errorf("begin deployment: %w", err)
	}
	activationToken, err := newActivationToken()
	if err != nil {
		return nil, fmt.Errorf("begin deployment: %w", err)
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return nil, fmt.Errorf("begin deployment: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	var id int64
	err = tx.QueryRow(
		`INSERT INTO deployments (app_id, version, bundle_dir, status, run_id, restored_from_id, origin_kind, origin_channel, development_session_id, origin_user_id, origin_actor,
			 origin_credential_id, origin_credential_type, origin_credential_name, publisher_name,publisher_fingerprint, prior_schedule_snapshot_recorded, activation_token)
		 VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, 1, ?) RETURNING id`,
		appID, version, bundleDir, DeploymentPending, runID, restoredFromID,
		origin.Kind, origin.Channel, origin.DevelopmentSessionID, origin.UserID, origin.Actor,
		origin.CredentialID, origin.CredentialType, origin.CredentialName, origin.PublisherName, origin.PublisherFingerprint, activationToken,
	).Scan(&id)
	if err != nil {
		return nil, fmt.Errorf("begin deployment: %w", err)
	}
	if _, err := tx.Exec(`
		INSERT INTO deployment_prior_schedule_snapshots
			(deployment_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
			 overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
			 min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure)
		SELECT ?, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
		       min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure
		FROM app_schedules WHERE app_id = ?`, id, appID); err != nil {
		return nil, fmt.Errorf("begin deployment: snapshot prior schedule declarations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("begin deployment: commit: %w", err)
	}
	return &Deployment{ID: id, AppID: appID, Version: version, BundleDir: bundleDir, Status: DeploymentPending, ActivationToken: activationToken, Origin: origin}, nil
}

// PromoteDeployment atomically marks a pending deployment live and terminalizes
// every older pending attempt for the same app. It is idempotent for an already
// succeeded target so a caller can safely recover an ambiguous commit result.
func (s *Store) PromoteDeployment(id int64) error { return s.promoteDeployment(id, nil, nil) }

// PromoteHandoff verifies that access still matches the live release before
// publishing a parallel generation. Existing sessions keep their own workers.
func (s *Store) PromoteHandoff(id int64, access *ManifestGroupAccess) error {
	return s.promoteDeployment(id, nil, access)
}

// PromoteDeploymentWithAppStatus commits the serving bundle, recovered lifecycle
// intent, manifest grants and the required transition audit together. A failed transaction leaves
// the previous serving digest intact so fleet retries cannot skip recovery.
func (s *Store) PromoteDeploymentWithAppStatus(id int64, status UpdateAppStatusParams, access *ManifestGroupAccess) error {
	return s.promoteDeployment(id, &status, access)
}

func (s *Store) promoteDeployment(id int64, appStatus *UpdateAppStatusParams, access *ManifestGroupAccess) error {
	// Reserve SQLite's writer before reading the target. Otherwise another
	// connection can advance the WAL and make the later write upgrade fail
	// immediately with SQLITE_BUSY(_SNAPSHOT), despite busy_timeout.
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return fmt.Errorf("promote deployment %d: begin: %w", id, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var appID int64
	var status string
	if err := tx.QueryRow(`SELECT app_id, status FROM deployments WHERE id = ?`, id).Scan(&appID, &status); err != nil {
		return fmt.Errorf("promote deployment %d: load target: %w", id, err)
	}
	if status != DeploymentPending && status != DeploymentSucceeded {
		return fmt.Errorf("promote deployment %d: not pending", id)
	}
	if status == DeploymentPending {
		// A grouped authority has no fixed projection. Clear only the outgoing
		// authority's rows, never a concurrently recorded candidate's rows.
		if _, err := tx.Exec(`DELETE FROM replicas WHERE app_id=? AND deployment_id=(SELECT active_deployment_id FROM apps WHERE id=?) AND EXISTS (SELECT 1 FROM deployments WHERE id=? AND worker_isolation IN ('grouped','per_session'))`, appID, appID, id); err != nil {
			return fmt.Errorf("promote deployment projection: %w", err)
		}
		if err := publishHandoffSettingsTx(tx, id, false); err != nil {
			return fmt.Errorf("promote deployment settings: %w", err)
		}
	}
	if status == DeploymentPending {
		res, err := tx.Exec(
			`UPDATE deployments SET status = ?, settings_repair_required = 0 WHERE id = ? AND status = ?`,
			DeploymentSucceeded, id, DeploymentPending)
		if err != nil {
			return fmt.Errorf("promote deployment %d: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("promote deployment %d: rows affected: %w", id, err)
		}
		if n == 0 {
			return fmt.Errorf("promote deployment %d: lost pending transition", id)
		}
	}
	if _, err := tx.Exec(`
		UPDATE deployments
		SET status = ?, failure_reason = CASE WHEN failure_reason = '' THEN ? ELSE failure_reason END
		WHERE app_id = ? AND id < ? AND status = ?`,
		DeploymentFailed, fmt.Sprintf("superseded by successful deployment %d", id), appID, id, DeploymentPending); err != nil {
		return fmt.Errorf("promote deployment %d: terminalize older attempts: %w", id, err)
	}
	res, err := tx.Exec(`
		UPDATE apps
		SET active_deployment_id = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
		  AND EXISTS (
		      SELECT 1 FROM deployments
		      WHERE deployments.id = ? AND deployments.app_id = apps.id
		  )`, id, appID, id)
	if err != nil {
		return fmt.Errorf("promote deployment %d: publish active generation: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("promote deployment %d: active generation rows affected: %w", id, err)
	} else if n != 1 {
		return fmt.Errorf("promote deployment %d: active generation app not found", id)
	}
	if appStatus != nil || access != nil {
		var slug string
		if err := tx.QueryRow(`SELECT slug FROM apps WHERE id = ?`, appID).Scan(&slug); err != nil {
			return err
		}
		if appStatus != nil && slug != appStatus.Slug {
			return fmt.Errorf("promote deployment %d: app status identity mismatch", id)
		}
		if status == DeploymentPending && access != nil {
			if appStatus == nil {
				live, err := listAppGroupAccess(tx, slug)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrManifestAccess, err)
				}
				var matches bool
				access.Skipped, matches = access.Matches(live)
				if !matches {
					return fmt.Errorf("%w: group rules changed during handoff", ErrManifestAccess)
				}
			} else {
				access.Skipped, err = reconcileManifestGroupsTx(context.Background(), tx, slug, access.Rules)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrManifestAccess, err)
				}
			}
		}
	}
	var change *appStatusTransition
	if appStatus != nil {
		change, err = updateAppStatusTx(tx, *appStatus)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("promote deployment %d: commit: %w", id, err)
	}
	committed = true
	s.logAppStatusTransition(change)
	return nil
}

// RevertDeploymentActivation compensates a runtime publication failure after
// PromoteDeployment committed. It restores the previous durable pointer and
// records that the candidate did not remain active, in one transaction so a
// restart can never select the failed generation between those writes.
func (s *Store) RevertDeploymentActivation(failedID, previousID int64, reason string) error {
	// Compensation also reads before writing; it needs the same eager writer
	// reservation as promotion so contention cannot strand the active pointer.
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return fmt.Errorf("revert deployment activation %d: begin: %w", failedID, err)
	}
	defer tx.Rollback() //nolint:errcheck
	var failedAppID, previousAppID int64
	if err := tx.QueryRow(`SELECT app_id FROM deployments WHERE id = ?`, failedID).Scan(&failedAppID); err != nil {
		return fmt.Errorf("revert deployment activation %d: load failed generation: %w", failedID, err)
	}
	if err := tx.QueryRow(`SELECT app_id FROM deployments WHERE id = ? AND status = ?`, previousID, DeploymentSucceeded).Scan(&previousAppID); err != nil {
		return fmt.Errorf("revert deployment activation %d: load previous generation: %w", failedID, err)
	}
	if failedAppID != previousAppID {
		return fmt.Errorf("revert deployment activation %d: previous deployment belongs to another app", failedID)
	}
	res, err := tx.Exec(`UPDATE apps SET active_deployment_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND active_deployment_id = ?`,
		previousID, failedAppID, failedID)
	if err != nil {
		return fmt.Errorf("revert deployment activation %d: restore active pointer: %w", failedID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("revert deployment activation %d: active pointer rows affected: %w", failedID, err)
		}
		return fmt.Errorf("revert deployment activation %d: active pointer changed", failedID)
	}
	if err := publishHandoffSettingsTx(tx, failedID, true); err != nil {
		return fmt.Errorf("revert deployment settings: %w", err)
	}
	// Restore only missing slots from durable outgoing identities. A fixed
	// projection changed after publication must never be overwritten.
	if _, err := tx.Exec(`INSERT INTO replicas (app_id,idx,pid,port,status,provider,tier,endpoint_url,worker_id,app_version,desired_state,deployment_id,updated_at,data_generation,startup_peak_rss_bytes)
        SELECT r.app_id,r.idx,r.pid,r.port,r.status,r.provider,r.tier,r.endpoint_url,r.worker_id,d.version,'running',r.deployment_id,`+s.d.nowEpoch()+`,r.data_generation,r.startup_peak_rss_bytes
        FROM deployment_replicas r JOIN deployments d ON d.id=r.deployment_id
        WHERE r.app_id=? AND r.deployment_id=? AND d.worker_isolation='multiplex'
        ON CONFLICT(app_id,idx) DO NOTHING`, failedAppID, previousID); err != nil {
		return fmt.Errorf("revert deployment projection: %w", err)
	}
	failedResult, err := tx.Exec(`UPDATE deployments SET status = ?, failure_reason = ? WHERE id = ? AND status = ?`,
		DeploymentFailed, reason, failedID, DeploymentSucceeded)
	if err != nil {
		return fmt.Errorf("revert deployment activation %d: mark candidate failed: %w", failedID, err)
	}
	if n, err := failedResult.RowsAffected(); err != nil {
		return fmt.Errorf("revert deployment activation %d: candidate rows affected: %w", failedID, err)
	} else if n != 1 {
		return fmt.Errorf("revert deployment activation %d: candidate status changed", failedID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("revert deployment activation %d: commit: %w", failedID, err)
	}
	return nil
}

// GetActiveDeploymentGeneration returns the generation atomically published by
// PromoteDeployment. Pending candidates never appear here.
func (s *Store) GetActiveDeploymentGeneration(appID int64) (*ActiveDeploymentGeneration, error) {
	var generation ActiveDeploymentGeneration
	err := s.db.QueryRow(`
		SELECT d.id, d.activation_token
		FROM apps a
		JOIN deployments d ON d.id = a.active_deployment_id AND d.app_id = a.id
		WHERE a.id = ? AND d.status = ?`, appID, DeploymentSucceeded).
		Scan(&generation.DeploymentID, &generation.ActivationToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get active deployment generation: %w", err)
	}
	return &generation, nil
}

// MarkDeploymentPrepared records that this deployment completed its host-side
// preparation: the dependency build and the manifest's post-deploy hooks. The
// restore path reads it to decide whether bringing this bundle back is an
// activation (skip preparation entirely) or a best-effort rebuild of a bundle
// whose preparation state predates the column.
//
// Called after the deploy succeeds, so a deploy that fails partway leaves the
// row unprepared and a later restore re-attempts the build rather than assuming
// a half-built environment is usable.
func (s *Store) MarkDeploymentPrepared(id int64) error {
	if _, err := s.db.Exec(`UPDATE deployments SET prepared = 1 WHERE id = ?`, id); err != nil {
		return fmt.Errorf("mark deployment %d prepared: %w", id, err)
	}
	return nil
}

// MarkDeploymentProducerBarrierEntered durably records the point after which a
// failed or interrupted deployment cannot safely restore its previous consumer.
// It must commit before the first candidate producer process is admitted.
func (s *Store) MarkDeploymentProducerBarrierEntered(id int64) error {
	res, err := s.db.Exec(`
		UPDATE deployments SET producer_barrier_entered = 1
		WHERE id = ? AND status = ?`, id, DeploymentPending)
	if err != nil {
		return fmt.Errorf("mark deployment %d producer barrier entered: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark deployment %d producer barrier entered rows affected: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("mark deployment %d producer barrier entered: not pending", id)
	}
	return nil
}

// AppCompatibilityQuarantined reports whether code/data compatibility is no
// longer provable. Besides deployment barriers, it treats a data-publishing
// run that is still running or has an unrepaired failed physical write as
// uncertain. Repair is tracked per schedule, so a success from producer B
// cannot accidentally clear producer A's partial-write risk.
func (s *Store) AppCompatibilityQuarantined(appID int64) (bool, error) {
	return s.appCompatibilityQuarantined(appID, 0, 0)
}

// CandidateBootQuarantined allows only the deploying candidate to use its
// own pending settings. Failed deployments and producer barriers still block.
func (s *Store) CandidateBootQuarantined(appID, deploymentID int64) (bool, error) {
	return s.appCompatibilityQuarantined(appID, 0, deploymentID)
}

// AppDeploymentCompatibilityQuarantined isolates a failed/pending producer
// barrier that no later successful deployment has repaired. A corrective
// deployment must explicitly republish from its target bundle before it may
// become the success that clears this predicate.
func (s *Store) AppDeploymentCompatibilityQuarantined(appID int64) (bool, error) {
	producer, _, err := s.DeploymentRepairRequirements(appID)
	return producer, err
}

// DeploymentRepairRequirements distinguishes the work a new deployment must
// perform from the gate that keeps previous consumers offline.
func (s *Store) DeploymentRepairRequirements(appID int64) (producer, settings bool, err error) {
	var data, runtime int
	err = s.db.QueryRow(`SELECT
 COALESCE(MAX(CASE WHEN `+producerBarrierSQL+` THEN 1 ELSE 0 END),0),
 COALESCE(MAX(failed.settings_repair_required),0)
 FROM deployments failed WHERE failed.app_id=? AND `+deploymentActivationBlockSQL, appID).Scan(&data, &runtime)
	if err != nil {
		return false, false, fmt.Errorf("check app %d deployment compatibility quarantine: %w", appID, err)
	}
	return data != 0, runtime != 0, nil
}

// AppCompatibilityQuarantinedExceptRun is the physical-writer admission check.
// The current run is already represented by a running publishes_data row, so
// it must be excluded from its own validation while every other uncertain
// writer remains a blocker.
func (s *Store) AppCompatibilityQuarantinedExceptRun(appID, runID int64) (bool, error) {
	return s.appCompatibilityQuarantined(appID, runID, 0)
}

// AppDataCompatibilityQuarantined isolates schedule-writer uncertainty from a
// pending deployment's own producer barrier. Deployment convergence uses this
// under the consumer publication fence: current candidate barriers are
// expected, but no running or unrepaired schedule writer may remain.
func (s *Store) AppDataCompatibilityQuarantined(appID int64) (bool, error) {
	var quarantined int
	err := s.db.QueryRow(`
		SELECT CASE WHEN EXISTS (
			SELECT 1 FROM schedule_runs r
			JOIN app_schedules sc ON sc.id = r.schedule_id
			WHERE sc.app_id = ? AND r.publishes_data = 1
			  AND r.status = 'running'
		) OR EXISTS (
			SELECT 1 FROM schedule_data_uncertainty uncertainty
			JOIN app_schedules sc ON sc.id = uncertainty.schedule_id
			WHERE sc.app_id = ?
		) THEN 1 ELSE 0 END`, appID, appID).Scan(&quarantined)
	if err != nil {
		return false, fmt.Errorf("check app %d data compatibility quarantine: %w", appID, err)
	}
	return quarantined != 0, nil
}

func (s *Store) appCompatibilityQuarantined(appID, runID, candidateID int64) (bool, error) {
	var quarantined int
	err := s.db.QueryRow(`
		SELECT CASE WHEN EXISTS (
			SELECT 1 FROM deployments failed
			WHERE failed.app_id = ? AND `+deploymentActivationBlockSQL+`
			  AND (failed.id <> ? OR failed.status = 'failed' OR `+producerBarrierSQL+`)
		) OR EXISTS (
			SELECT 1 FROM schedule_runs r
			JOIN app_schedules sc ON sc.id = r.schedule_id
			WHERE sc.app_id = ? AND r.publishes_data = 1 AND r.id <> ?
			  AND r.status = 'running'
		) OR EXISTS (
			SELECT 1 FROM schedule_data_uncertainty uncertainty
			JOIN app_schedules sc ON sc.id = uncertainty.schedule_id
			WHERE sc.app_id = ?
		) THEN 1 ELSE 0 END`, appID, candidateID, appID, runID, appID).Scan(&quarantined)
	if err != nil {
		return false, fmt.Errorf("check app %d compatibility quarantine: %w", appID, err)
	}
	return quarantined != 0, nil
}

// AppDataPublication is the authoritative last successful serving-data writer
// for an app. Generation is allocated atomically with this row and is therefore
// the exact compatibility token consumers and deferred activations must match.
type AppDataPublication struct {
	AppID                 int64
	Generation            int64
	ScheduleRunID         int64
	ProducerDeploymentID  *int64
	ProducerAppVersion    string
	ProducerContentDigest string
	ProducerFingerprint   string
	DataWriteSequence     int64
	PublishedAt           time.Time
}

func (s *Store) GetAppDataPublication(appID int64) (*AppDataPublication, error) {
	var p AppDataPublication
	var deploymentID sql.NullInt64
	err := s.db.QueryRow(`
		SELECT app_id, generation, schedule_run_id, producer_deployment_id,
		       producer_app_version, producer_content_digest, producer_fingerprint,
		       data_write_sequence, published_at
		FROM app_data_publication WHERE app_id = ?`, appID).Scan(
		&p.AppID, &p.Generation, &p.ScheduleRunID, &deploymentID,
		&p.ProducerAppVersion, &p.ProducerContentDigest, &p.ProducerFingerprint,
		&p.DataWriteSequence, &p.PublishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get app %d data publication: %w", appID, err)
	}
	if deploymentID.Valid {
		v := deploymentID.Int64
		p.ProducerDeploymentID = &v
	}
	return &p, nil
}

// Startup uses this fallback when there is no more specific diagnostic.
const compatibilityQuarantineReason = "The server restarted before the app's runtime settings or shared data could be confirmed. Check deployment and schedule history before restarting."

// EnforceCompatibilityQuarantines repairs app soft status from every durable
// compatibility fence. Startup runs it before process or scheduler recovery.
func (s *Store) EnforceCompatibilityQuarantines() error {
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.rawDB(), scheduleActivationLockKey)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.QueryContext(ctx, `SELECT id FROM apps WHERE status NOT IN ('stopped', 'deleting') AND ((`+appCompatibilityBlockersSQL+`) OR (status = 'failed' AND producer_recovery_status <> ''))`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var changes []*producerStatusChange
	for _, id := range ids {
		change, err := reconcileProducerStatusTx(ctx, tx, id, 0, compatibilityQuarantineReason)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, change := range changes {
		change.log()
	}
	return nil
}

// FailDeployment marks an aborted pending deployment as failed so it is never
// adopted as the live bundle. It is a no-op on a row that is not pending. The
// failure reason is left empty; prefer FailDeploymentWithReason so the cause is
// recoverable later.
func (s *Store) FailDeployment(id int64) error {
	return s.FailDeploymentWithReason(id, "")
}

// FailDeploymentWithReason marks an aborted pending deployment as failed and
// records why, so a developer can diagnose the failure after the fact via the
// deployments history. It is a no-op on a row that is not pending.
func (s *Store) FailDeploymentWithReason(id int64, reason string) error {
	return s.FailDeploymentWithReasonContext(context.Background(), id, reason)
}

// FailDeploymentWithReasonContext is FailDeploymentWithReason abandoning the
// write when ctx ends, including while it waits for the database.
func (s *Store) FailDeploymentWithReasonContext(ctx context.Context, id int64, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET status = ?, failure_reason = ? WHERE id = ? AND status = ?`,
		DeploymentFailed, reason, id, DeploymentPending)
	if err != nil {
		return fmt.Errorf("fail deployment %d: %w", id, err)
	}
	return nil
}

// BlockDeploymentWithReason records an admission refusal that preserved the
// working version. A blocked attempt is terminal, but is not an app failure.
func (s *Store) BlockDeploymentWithReason(id int64, reason string) error {
	res, err := s.db.Exec(
		`UPDATE deployments SET status = ?, failure_reason = ? WHERE id = ? AND status = ? AND producer_barrier_entered = 0`,
		DeploymentBlocked, reason, id, DeploymentPending)
	if err != nil {
		return fmt.Errorf("block deployment %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("block deployment %d: rows affected: %w", id, err)
	}
	if n != 1 {
		return fmt.Errorf("block deployment %d: pending deployment without a producer barrier not found", id)
	}
	return nil
}

// QuarantineAndFailDeployment atomically makes an interrupted compatibility
// boundary non-runnable and terminalizes its pending deployment. The ordering
// cannot be split: a crash after failing the row but before failing the app
// would otherwise let startup recover the previous consumer.
//
// reason is recorded on both rows; callers that also hold a boot diagnostic use
// QuarantineAndFailDeploymentWithAppStatus to put it on the app instead.
func (s *Store) QuarantineAndFailDeployment(id int64, reason string, audit ...AuditEventParams) error {
	return s.QuarantineAndFailDeploymentWithAppStatus(id, reason, reason, "failed", audit...)
}

// QuarantineAndFailDeploymentWithAppStatus preserves an operator-stopped app
// while atomically terminalizing the failed compatibility boundary. The failed
// deployment/barrier remains the durable quarantine; lifecycle status controls
// whether the UI says failed or deliberately stopped. reason becomes
// deployments.failure_reason (the durable quarantine record) and lastError
// becomes apps.last_error, so an operator looking at the app - not the
// deployment history - can still see why it is down. Failed corrective deploys
// retain existing producer recovery intent; an explicit stopped outcome clears
// it so later repairs cannot override an operator stop. The diagnostics differ when the
// caller has a boot diagnostic (raw error plus log tail) that is more useful
// on the app than the classified reason.
func (s *Store) QuarantineAndFailDeploymentWithAppStatus(id int64, reason, lastError, appStatus string, audit ...AuditEventParams) error {
	if appStatus != "failed" && appStatus != "stopped" {
		return fmt.Errorf("quarantine deployment %d: invalid app status %q", id, appStatus)
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("quarantine deployment %d: begin: %w", id, err)
	}
	defer tx.Rollback() //nolint:errcheck
	var slug, previous string
	if len(audit) > 0 {
		if _, err := tx.Exec(`UPDATE apps SET status = status WHERE id = (SELECT app_id FROM deployments WHERE id = ?)`, id); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT slug, status FROM apps WHERE id = (SELECT app_id FROM deployments WHERE id = ?)`, id).Scan(&slug, &previous); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`
		UPDATE apps SET status = CASE WHEN status = 'deleting' THEN status ELSE ? END,
        operator_stopped = CASE WHEN status = 'stopped' AND ? = 'stopped' THEN operator_stopped ELSE 0 END,
        producer_recovery_status = CASE WHEN ? = 'failed' THEN producer_recovery_status ELSE '' END,
        last_error = CASE WHEN status = 'deleting' THEN last_error ELSE ? END, crashed_at = 0, updated_at = CURRENT_TIMESTAMP
		WHERE id = (SELECT app_id FROM deployments
		            WHERE id = ? AND status = ? AND
		                  (producer_barrier_entered = 1 OR prior_schedule_snapshot_recorded = 0 OR settings_repair_required = 1))`, appStatus, appStatus, appStatus, lastError, id, DeploymentPending)
	if err != nil {
		return fmt.Errorf("quarantine deployment %d app: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("quarantine deployment %d app rows affected: %w", id, err)
		}
		return fmt.Errorf("quarantine deployment %d: marked pending compatibility boundary not found", id)
	}
	if _, err := tx.Exec(`UPDATE deployments SET status = ?, failure_reason = ?
		WHERE id = ? AND status = ?`, DeploymentFailed, reason, id, DeploymentPending); err != nil {
		return fmt.Errorf("quarantine deployment %d row: %w", id, err)
	}
	var change *appStatusTransition
	if len(audit) > 0 && previous != "deleting" {
		change, err = recordAppStatusTransition(tx, slug, previous, appStatus, "deploy_quarantined", audit[0], true)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("quarantine deployment %d: commit: %w", id, err)
	}
	s.logAppStatusTransition(change)
	return nil
}

// SetDeploymentDigest records the content digest on a deployment row. Called
// after BeginDeployment and before PromoteDeployment so the digest travels
// with the pending row and only becomes authoritative on promotion.
func (s *Store) SetDeploymentDigest(id int64, digest string) error {
	res, err := s.db.Exec(
		`UPDATE deployments SET content_digest = ? WHERE id = ?`, digest, id)
	if err != nil {
		return fmt.Errorf("set deployment digest %d: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("set deployment digest %d: row not found", id)
	}
	return nil
}

// ListInflightDeployments returns every deployment still in 'pending'. A
// pending row on startup means a deploy was interrupted before the new pool
// was confirmed; the server fails these so recovery falls back to the last
// good deployment.
func (s *Store) ListInflightDeployments() ([]*Deployment, error) {
	rows, err := s.db.Query(
		`SELECT id, app_id, version, bundle_dir, status, content_digest, created_at, prepared,
		        producer_barrier_entered
		FROM deployments WHERE status = ? ORDER BY id`, DeploymentPending)
	if err != nil {
		return nil, fmt.Errorf("list inflight deployments: %w", err)
	}
	defer rows.Close()
	var ds []*Deployment
	for rows.Next() {
		var d Deployment
		var digest sql.NullString
		// prepared is INTEGER in both backends (see migration 047) so the scan
		// works on sqlite and postgres alike; database/sql will not scan an
		// integer column straight into a bool.
		var preparedInt int
		var producerBarrierEntered int
		if err := rows.Scan(&d.ID, &d.AppID, &d.Version, &d.BundleDir, &d.Status, &digest, &d.CreatedAt, &preparedInt, &producerBarrierEntered); err != nil {
			return nil, err
		}
		d.Prepared = preparedInt != 0
		d.ProducerBarrierEntered = producerBarrierEntered != 0
		d.ContentDigest = digest.String
		ds = append(ds, &d)
	}
	return ds, rows.Err()
}

// ListDeploymentsBySlug returns every deployment for the app identified by
// slug, newest first. It returns an empty slice (not nil) when no deployments
// exist.
func (s *Store) ListDeploymentsBySlug(slug string) ([]DeploymentSummary, error) {
	result, _, err := s.ListDeploymentsBySlugPage(slug, 0, 0)
	return result, err
}

// ListDeploymentsBySlugPage returns one page of the app's deployment history,
// newest first, with the size of the whole history. limit <= 0 returns every
// row from offset on. Release numbers are ranked over the whole history before
// the page is cut, so a row carries the same number on any page.
func (s *Store) ListDeploymentsBySlugPage(slug string, limit, offset int) ([]DeploymentSummary, int, error) {
	if offset < 0 {
		offset = 0
	}
	// release_number is the row's rank among the app's SUCCEEDED deployments by id
	// (a human-friendly v1, v2, … shown instead of the epoch version); NULL for
	// failed/pending rows so a failed attempt never consumes a release number.
	// Rank and group identical uploaded bundles before pagination. Use a
	// deployment ID scoped to this app so the digest stays private. A restore's
	// source can be a row outside that history, so its number is counted
	// directly; only restore rows pay for that.
	// Ordered by id DESC to match ListDeployments' authoritative live-history order
	// (the UI marks the first succeeded row Current).
	query := `
		WITH history AS (
			SELECT d.id,
			       COUNT(CASE WHEN d.status = 'succeeded' THEN 1 END) OVER (ORDER BY d.id) AS succeeded_rank,
			       CASE WHEN d.status = 'succeeded' AND d.content_digest <> ''
			            THEN MIN(CASE WHEN d.status = 'succeeded' THEN d.id END)
			                 OVER (PARTITION BY d.content_digest)
			       END AS bundle_first_deployment_id
			FROM deployments d
			JOIN apps a ON a.id = d.app_id
			WHERE a.slug = ? AND d.serving_activation_id IS NULL
		)
		SELECT d.id, d.version, d.status, d.failure_reason, d.created_at,
		       CASE WHEN d.status = 'succeeded' THEN h.succeeded_rank END AS release_number, h.bundle_first_deployment_id,
		       d.restored_from_id,
		       CASE WHEN d.restored_from_id IS NOT NULL THEN (
		           SELECT COUNT(*) FROM deployments d3
		           WHERE d3.app_id = d.app_id AND d3.status = 'succeeded' AND d3.serving_activation_id IS NULL AND d3.id <= d.restored_from_id
		       ) END AS restored_from_release_number,
		       d.origin_kind, d.origin_channel, d.development_session_id, d.origin_user_id, d.origin_actor,
		       d.origin_credential_id, d.origin_credential_type, d.origin_credential_name, d.publisher_name, d.publisher_fingerprint,
		       ds.target_kind, ds.status, ds.created_at, ds.updated_at, ds.ended_at, ds.expires_at,
		       fr.id, fr.fleet_id, fr.kind, fr.provenance, fr.created_at
		FROM history h
		JOIN deployments d ON d.id = h.id
		LEFT JOIN fleet_runs fr ON fr.id = d.run_id
		LEFT JOIN development_sessions ds ON ds.id = d.development_session_id
		ORDER BY d.id DESC`
	args := []any{slug}
	paged := limit > 0 || offset > 0
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, offset)
	} else if offset > 0 {
		// Both dialects accept a LIMIT this large; SQLite has no OFFSET without one.
		query += ` LIMIT ? OFFSET ?`
		args = append(args, int64(math.MaxInt64), offset)
	}
	total := 0
	if paged {
		if err := s.db.QueryRow(`
			SELECT COUNT(*) FROM deployments d JOIN apps a ON a.id = d.app_id
			WHERE a.slug = ? AND d.serving_activation_id IS NULL`, slug).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	result := make([]DeploymentSummary, 0)
	for rows.Next() {
		var d DeploymentSummary
		var release, restoredID, restoredRelease sql.NullInt64
		var originKind, originChannel, originActor string
		var developmentSessionID, developmentTarget, developmentStatus sql.NullString
		var developmentCreated, developmentUpdated, developmentEnded, developmentExpires sql.NullTime
		var originUserID sql.NullInt64
		var originCredentialID sql.NullInt64
		var originCredentialType, originCredentialName, publisherName, publisherFingerprint string
		var runID, fleetID, kind, raw sql.NullString
		var runCreated sql.NullTime
		if err := rows.Scan(&d.ID, &d.Version, &d.Status, &d.FailureReason, &d.CreatedAt, &release, &d.BundleFirstDeploymentID,
			&restoredID, &restoredRelease, &originKind, &originChannel, &developmentSessionID, &originUserID, &originActor,
			&originCredentialID, &originCredentialType, &originCredentialName, &publisherName, &publisherFingerprint,
			&developmentTarget, &developmentStatus, &developmentCreated, &developmentUpdated, &developmentEnded, &developmentExpires,
			&runID, &fleetID, &kind, &raw, &runCreated); err != nil {
			return nil, 0, err
		}
		if release.Valid {
			n := release.Int64
			d.ReleaseNumber = &n
		}
		if restoredID.Valid {
			n := restoredID.Int64
			d.RestoredFromDeploymentID = &n
		}
		if restoredRelease.Valid {
			n := restoredRelease.Int64
			d.RestoredFromReleaseNumber = &n
		}
		origin := DeploymentOrigin{Kind: originKind, Channel: originChannel, Actor: originActor, PublisherName: publisherName, PublisherFingerprint: publisherFingerprint, DevelopmentSessionID: developmentSessionID.String}
		if originUserID.Valid {
			id := originUserID.Int64
			origin.UserID = &id
		}
		if originCredentialID.Valid {
			id := originCredentialID.Int64
			origin.CredentialID = &id
		}
		origin.CredentialType = originCredentialType
		origin.CredentialName = originCredentialName
		p := &DeploymentProvenance{Origin: origin}
		if developmentSessionID.Valid {
			p.DevelopmentSession = &DevelopmentSession{
				ID: developmentSessionID.String, AppID: 0, TargetKind: developmentTarget.String,
				Status: developmentStatus.String, CreatedAt: developmentCreated.Time, UpdatedAt: developmentUpdated.Time,
			}
			if developmentEnded.Valid {
				at := developmentEnded.Time
				p.DevelopmentSession.EndedAt = &at
			}
			if developmentExpires.Valid {
				at := developmentExpires.Time
				p.DevelopmentSession.ExpiresAt = &at
			}
		}
		if runID.Valid {
			p.RunID, p.FleetID, p.Kind = runID.String, fleetID.String, kind.String
			if runCreated.Valid {
				started := runCreated.Time
				p.StartedAt = &started
			}
			if raw.Valid && raw.String != "" {
				_ = json.Unmarshal([]byte(raw.String), &p.Metadata)
			}
		}
		d.Provenance = p
		result = append(result, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if !paged {
		total = len(result)
	}
	return result, total, nil
}

// DeploymentSummary is a public view of a deployment row, safe for API responses.
type DeploymentSummary struct {
	ID      int64  `json:"id"`
	Version string `json:"version"`
	Status  string `json:"status"`
	// FailureReason explains why a failed deployment failed; empty for pending
	// and succeeded rows. Always present so the field is a stable, addressable
	// part of the deployments contract (machine consumers and CLI --fields).
	FailureReason string `json:"failure_reason"`
	// ReleaseNumber is the human-friendly v1/v2/… rank among the app's succeeded
	// deployments; nil for failed/pending rows (a failed attempt has no release).
	ReleaseNumber             *int64                `json:"release_number"`
	BundleFirstDeploymentID   *int64                `json:"bundle_first_deployment_id"`
	RestoredFromDeploymentID  *int64                `json:"restored_from_deployment_id,omitempty"`
	RestoredFromReleaseNumber *int64                `json:"restored_from_release_number,omitempty"`
	Provenance                *DeploymentProvenance `json:"provenance,omitempty"`
	CreatedAt                 time.Time             `json:"created_at"`
}

type DeploymentProvenance struct {
	Origin             DeploymentOrigin    `json:"origin"`
	DevelopmentSession *DevelopmentSession `json:"development_session,omitempty"`
	RunID              string              `json:"run_id,omitempty"`
	FleetID            string              `json:"fleet_id,omitempty"`
	Kind               string              `json:"kind,omitempty"`
	StartedAt          *time.Time          `json:"started_at,omitempty"`
	Metadata           provenance.Metadata `json:"metadata,omitempty"`
}

// CurrentDeploymentProvenance attributes the current release to its publisher.
// A restart has its own serving identity but does not publish the bundle.
// Legacy releases without attribution return nil.
func (s *Store) CurrentDeploymentProvenance(appID int64) (*DeploymentProvenance, error) {
	var p DeploymentProvenance
	var originKind, originChannel, originActor string
	var developmentSessionID, developmentTarget, developmentStatus sql.NullString
	var developmentCreated, developmentUpdated, developmentEnded, developmentExpires sql.NullTime
	var originUserID sql.NullInt64
	var originCredentialID sql.NullInt64
	var originCredentialType, originCredentialName, publisherName, publisherFingerprint string
	var runID, fleetID, kind, raw sql.NullString
	var started sql.NullTime
	err := s.db.QueryRow(`SELECT d.origin_kind, d.origin_channel, d.development_session_id, d.origin_user_id, d.origin_actor,
		       d.origin_credential_id, d.origin_credential_type, d.origin_credential_name, d.publisher_name, d.publisher_fingerprint,
		       ds.target_kind, ds.status, ds.created_at, ds.updated_at, ds.ended_at, ds.expires_at,
		       fr.id, fr.fleet_id, fr.kind, fr.provenance, fr.created_at
		FROM deployments d
		LEFT JOIN fleet_runs fr ON fr.id = d.run_id
		LEFT JOIN development_sessions ds ON ds.id = d.development_session_id
		WHERE d.app_id = ? AND d.status = 'succeeded' AND d.serving_activation_id IS NULL
		ORDER BY d.id DESC LIMIT 1`, appID).
		Scan(&originKind, &originChannel, &developmentSessionID, &originUserID, &originActor,
			&originCredentialID, &originCredentialType, &originCredentialName, &publisherName, &publisherFingerprint,
			&developmentTarget, &developmentStatus, &developmentCreated, &developmentUpdated, &developmentEnded, &developmentExpires,
			&runID, &fleetID, &kind, &raw, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("current deployment provenance: %w", err)
	}
	if originKind == DeploymentOriginLegacy {
		return nil, nil
	}
	p.Origin = DeploymentOrigin{Kind: originKind, Channel: originChannel, Actor: originActor, PublisherName: publisherName, PublisherFingerprint: publisherFingerprint, DevelopmentSessionID: developmentSessionID.String}
	if developmentSessionID.Valid {
		p.DevelopmentSession = &DevelopmentSession{
			ID: developmentSessionID.String, TargetKind: developmentTarget.String, Status: developmentStatus.String,
			CreatedAt: developmentCreated.Time, UpdatedAt: developmentUpdated.Time,
		}
		if developmentEnded.Valid {
			at := developmentEnded.Time
			p.DevelopmentSession.EndedAt = &at
		}
		if developmentExpires.Valid {
			at := developmentExpires.Time
			p.DevelopmentSession.ExpiresAt = &at
		}
	}
	if originUserID.Valid {
		id := originUserID.Int64
		p.Origin.UserID = &id
	}
	if originCredentialID.Valid {
		id := originCredentialID.Int64
		p.Origin.CredentialID = &id
	}
	p.Origin.CredentialType = originCredentialType
	p.Origin.CredentialName = originCredentialName
	if runID.Valid {
		p.RunID, p.FleetID, p.Kind = runID.String, fleetID.String, kind.String
		if started.Valid {
			at := started.Time
			p.StartedAt = &at
		}
		if raw.Valid && raw.String != "" {
			if err := json.Unmarshal([]byte(raw.String), &p.Metadata); err != nil {
				return nil, fmt.Errorf("decode deployment provenance: %w", err)
			}
		}
	}
	return &p, nil
}

// CurrentRelease reads the release number, timestamp and bundle version in
// one snapshot. A rollback publishes a new release even when it reuses an
// old bundle. A serving-only activation leaves all three fields unchanged.
func (s *Store) CurrentRelease(appID int64) (number int, releasedAt time.Time, version string, ok bool) {
	var n int
	var at time.Time
	var v string
	err := s.db.QueryRow(`
		SELECT (SELECT COUNT(*) FROM deployments
		        WHERE app_id = ? AND status = 'succeeded' AND serving_activation_id IS NULL),
		       created_at, version
		FROM deployments
		WHERE app_id = ? AND status = 'succeeded' AND serving_activation_id IS NULL
		ORDER BY id DESC LIMIT 1`, appID, appID).Scan(&n, &at, &v)
	if err != nil {
		// No succeeded deploy (sql.ErrNoRows) or a read error → omit the fields.
		return 0, time.Time{}, "", false
	}
	return n, at, v, true
}

// ListDeployments returns an app's deployments newest-first, excluding
// in-flight, blocked and failed rows. Callers treat the result
// as the authoritative live-bundle history: index 0 is the current bundle,
// index 1 the rollback target. An interrupted deploy therefore never shifts
// this pointer until PromoteDeployment confirms the new pool.
func (s *Store) ListDeployments(appID int64) ([]*Deployment, error) {
	rows, err := s.db.Query(`
		SELECT id, app_id, version, bundle_dir, status, content_digest, created_at, prepared
		FROM deployments
		WHERE app_id = ? AND status = 'succeeded' AND serving_activation_id IS NULL
		ORDER BY id DESC`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ds []*Deployment
	for rows.Next() {
		var d Deployment
		var digest sql.NullString
		// prepared is INTEGER in both backends (see migration 047) so the scan
		// works on sqlite and postgres alike; database/sql will not scan an
		// integer column straight into a bool.
		var preparedInt int
		if err := rows.Scan(&d.ID, &d.AppID, &d.Version, &d.BundleDir, &d.Status, &digest, &d.CreatedAt, &preparedInt); err != nil {
			return nil, err
		}
		d.Prepared = preparedInt != 0
		d.ContentDigest = digest.String
		ds = append(ds, &d)
	}
	return ds, rows.Err()
}

// ListRecentDeployments returns an app's newest release history, excluding
// serving-only activations. Use GetServingDeployment for the live execution.
func (s *Store) ListRecentDeployments(appID int64, n int) ([]*Deployment, error) {
	rows, err := s.db.Query(`
		SELECT id, app_id, version, bundle_dir, status, content_digest, created_at, prepared,publisher_name,publisher_fingerprint
		FROM deployments
		WHERE app_id = ? AND status = 'succeeded' AND serving_activation_id IS NULL
		ORDER BY id DESC LIMIT ?`, appID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ds []*Deployment
	for rows.Next() {
		var d Deployment
		var digest sql.NullString
		var preparedInt int
		if err := rows.Scan(&d.ID, &d.AppID, &d.Version, &d.BundleDir, &d.Status, &digest, &d.CreatedAt, &preparedInt, &d.Origin.PublisherName, &d.Origin.PublisherFingerprint); err != nil {
			return nil, err
		}
		d.Prepared = preparedInt != 0
		d.ContentDigest = digest.String
		ds = append(ds, &d)
	}
	return ds, rows.Err()
}

// HasAnyDeployment reports whether at least one deployment row exists for
// the given app. Used by the never-deployed gate as the authoritative
// "first deploy has happened" signal — keying off the durable deployments
// row instead of the deploy_count counter means a transient counter-write
// failure cannot lock users out of an app whose pool is already live.
func (s *Store) HasAnyDeployment(appID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM deployments WHERE app_id = ?)`, appID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}

// HasPendingDeployment reports whether an app mutation has staged a candidate
// bundle that is not yet safe to expose to ordinary schedule admissions.
func (s *Store) HasPendingDeployment(appID int64) (bool, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM deployments WHERE app_id = ? AND status = 'pending' AND serving_activation_id IS NULL`, appID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// GetDeploymentBySlugAndID fetches a single deployment by its ID, verified
// to belong to the app identified by slug. Returns ErrNotFound if the
// deployment does not exist or belongs to a different app.
func (s *Store) GetDeploymentBySlugAndID(slug string, id int64) (*Deployment, error) {
	row := s.db.QueryRow(`
		SELECT d.id, d.app_id, d.version, d.bundle_dir, d.status, d.content_digest, d.created_at, d.prepared,d.publisher_name,d.publisher_fingerprint
		FROM deployments d
		JOIN apps a ON a.id = d.app_id
		WHERE d.id = ? AND a.slug = ?`, id, slug)
	var dep Deployment
	var digest sql.NullString
	var preparedInt int
	if err := row.Scan(&dep.ID, &dep.AppID, &dep.Version, &dep.BundleDir, &dep.Status, &digest, &dep.CreatedAt, &preparedInt, &dep.Origin.PublisherName, &dep.Origin.PublisherFingerprint); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	dep.Prepared = preparedInt != 0
	dep.ContentDigest = digest.String
	return &dep, nil
}

// GetDeploymentByID resolves an internal deployment identity for recovery.
func (s *Store) GetDeploymentByID(id int64) (*Deployment, error) {
	row := s.db.QueryRow(`
		SELECT id, app_id, version, bundle_dir, status, content_digest, created_at, prepared, activation_token
		FROM deployments WHERE id = ?`, id)
	var dep Deployment
	var digest sql.NullString
	var preparedInt int
	if err := row.Scan(&dep.ID, &dep.AppID, &dep.Version, &dep.BundleDir, &dep.Status, &digest, &dep.CreatedAt, &preparedInt, &dep.ActivationToken); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	dep.Prepared = preparedInt != 0
	dep.ContentDigest = digest.String
	return &dep, nil
}

// GetDeploymentByDigest returns the newest pending or succeeded deployment whose recorded
// content digest matches. The control-plane bundle-fetch endpoint uses it to
// resolve a worker's pull-by-digest request to a stored bundle artifact. A
// pending row is eligible (a remote replica may pull before promotion); a
// failed or blocked row is not.
func (s *Store) GetDeploymentByDigest(digest string) (*Deployment, error) {
	row := s.db.QueryRow(`
		SELECT id, app_id, version, bundle_dir, status, content_digest, created_at, prepared
		FROM deployments
		WHERE content_digest = ? AND status IN ('pending', 'succeeded')
		ORDER BY id DESC LIMIT 1`, digest)
	var d Deployment
	var dg sql.NullString
	var preparedInt int
	if err := row.Scan(&d.ID, &d.AppID, &d.Version, &d.BundleDir, &d.Status, &dg, &d.CreatedAt, &preparedInt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	d.Prepared = preparedInt != 0
	d.ContentDigest = dg.String
	return &d, nil
}

// --- App Members ---

// AppMember represents a user explicitly granted access to an app.
type AppMember struct {
	UserID   int64
	Username string
	Role     string
}

// GrantAppAccess adds userID as a member of slug with the default viewer role.
// It is idempotent (ON CONFLICT DO NOTHING): re-granting an existing member is a
// no-op and never changes their current role. Use GrantAppAccessWithRole or
// SetMemberRole to set a specific role.
func (s *Store) GrantAppAccess(slug string, userID int64) error {
	_, err := s.db.Exec(
		`INSERT INTO app_members (app_slug, user_id) VALUES (?, ?) ON CONFLICT (app_slug, user_id) DO NOTHING`, slug, userID)
	if err != nil {
		return fmt.Errorf("grant app access: %w", err)
	}
	return nil
}

// GrantAppAccessWithRole grants userID access to slug with the given role,
// upserting the role when the user is already a member. role must be one of
// ValidMemberRoles (validated by callers).
func (s *Store) GrantAppAccessWithRole(slug string, userID int64, role string) error {
	_, err := s.db.Exec(
		`INSERT INTO app_members (app_slug, user_id, role) VALUES (?, ?, ?)
		 ON CONFLICT (app_slug, user_id) DO UPDATE SET role = excluded.role`,
		slug, userID, role)
	if err != nil {
		return fmt.Errorf("grant app access with role: %w", err)
	}
	return nil
}

func (s *Store) RevokeAppAccess(slug string, userID int64) error {
	result, err := s.db.Exec(
		`DELETE FROM app_members WHERE app_slug = ? AND user_id = ?`, slug, userID)
	if err != nil {
		return fmt.Errorf("revoke app access: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke app access rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetAppMembers returns all users explicitly granted access to slug,
// including their username and role.
func (s *Store) GetAppMembers(slug string) ([]AppMember, error) {
	rows, err := s.db.Query(`
		SELECT am.user_id, u.username, am.role
		FROM app_members am
		JOIN users u ON u.id = am.user_id
		WHERE am.app_slug = ?
		ORDER BY u.username`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []AppMember{}
	for rows.Next() {
		var m AppMember
		if err := rows.Scan(&m.UserID, &m.Username, &m.Role); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// ListAppMembers returns explicitly-granted members of slug with optional
// pagination. Pass limit=0 to return all members.
func (s *Store) ListAppMembers(slug string, limit, offset int) ([]AppMember, error) {
	if limit <= 0 {
		limit = s.d.noLimit()
	}
	rows, err := s.db.Query(`
		SELECT am.user_id, u.username, am.role
		FROM app_members am
		JOIN users u ON u.id = am.user_id
		WHERE am.app_slug = ?
		ORDER BY u.username
		LIMIT ? OFFSET ?`, slug, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []AppMember{}
	for rows.Next() {
		var m AppMember
		if err := rows.Scan(&m.UserID, &m.Username, &m.Role); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// UserCanAccessApp returns true if userID is the app's owner, has been
// explicitly granted access via app_members, or has access via a group rule
// (app_group_access joined through user_groups). Used by both the API view
// check and the /app/* proxy.
func (s *Store) UserCanAccessApp(slug string, userID int64) (bool, error) {
	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(*) FROM (
			SELECT 1 FROM apps WHERE slug = ? AND owner_id = ?
			UNION ALL
			SELECT 1 FROM app_members WHERE app_slug = ? AND user_id = ?
			UNION ALL
			SELECT 1 FROM app_group_access aga
			    JOIN user_groups ug ON ug.group_name = aga.group_name
			    WHERE aga.app_slug = ? AND ug.user_id = ?
		) AS grants`, slug, userID, slug, userID, slug, userID).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// GetMemberRole returns the role of userID in app_members for the given slug.
// Returns ErrNotFound if the user is not an explicit member of the app.
func (s *Store) GetMemberRole(slug string, userID int64) (string, error) {
	row := s.db.QueryRow(
		`SELECT role FROM app_members WHERE app_slug = ? AND user_id = ?`, slug, userID)
	var role string
	if err := row.Scan(&role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return role, nil
}

// SetMemberRole updates the role of an existing explicit app member. Returns
// ErrNotFound when the user has no app_members row for slug.
func (s *Store) SetMemberRole(slug string, userID int64, role string) error {
	result, err := s.db.Exec(
		`UPDATE app_members SET role = ? WHERE app_slug = ? AND user_id = ?`,
		role, slug, userID)
	if err != nil {
		return fmt.Errorf("set member role: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set member role rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppAccess updates the access level for an app.
// Valid values: "public", "private", "shared".
// Returns ErrNotFound if no app with the given slug exists.
func (s *Store) SetAppAccess(slug, access string) error {
	result, err := s.db.Exec(
		`UPDATE apps SET access = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`, access, slug)
	if err != nil {
		return fmt.Errorf("set app access: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set app access rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ErrAppOwnerChanged reports that TransferAppOwner found the app no longer
// as the caller authorized it: deleted, tombstoned for deletion, or owned by
// someone other than the owner the caller observed.
var ErrAppOwnerChanged = errors.New("app changed since it was read")

// TransferAppOwner reassigns app appID from fromOwnerID to toOwnerID, but only
// while the row still has that owner and is not tombstoned for deletion. The
// caller authorized the transfer against that exact row, and a slug can be
// reused, a deletion can tombstone the app and another transfer can move it
// in the meantime. Returns ErrAppOwnerChanged when the row no longer matches.
// Target validation (existence, non-system) is the API layer's job; the FK on
// owner_id is the last line of defense.
func (s *Store) TransferAppOwner(appID, fromOwnerID, toOwnerID int64) error {
	result, err := s.db.Exec(
		`UPDATE apps SET owner_id = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND owner_id = ? AND status <> 'deleting'`,
		toOwnerID, appID, fromOwnerID)
	if err != nil {
		return fmt.Errorf("transfer app owner: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("transfer app owner rows: %w", err)
	}
	if n == 0 {
		return ErrAppOwnerChanged
	}
	return nil
}

// SetAppDescription updates the app's optional one-line description (shown on
// the Launchpad). An empty string clears it.
func (s *Store) SetAppDescription(slug, description string) error {
	return setAppDescription(s.db, slug, description)
}

func setAppDescription(q sqlExecer, slug, description string) error {
	result, err := q.Exec(
		`UPDATE apps SET description = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`, description, slug)
	if err != nil {
		return fmt.Errorf("set app description: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set app description rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppIcon stores the app's icon bytes and MIME type and bumps updated_at,
// which the UI reads as a cache-buster on the icon URL so a replaced icon shows
// immediately. Returns ErrNotFound if no app has the slug.
func (s *Store) SetAppIcon(slug, mime string, data []byte) error {
	result, err := s.db.Exec(
		`UPDATE apps SET icon_mime = ?, icon_data = ?, icon_emoji = '', updated_at = CURRENT_TIMESTAMP WHERE slug = ?`,
		mime, data, slug)
	if err != nil {
		return fmt.Errorf("set app icon: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set app icon rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// AppIconState includes a retained image even when an emoji is displayed ahead
// of it. Read and restore the three fields together so Undo cannot discard it.
type AppIconState struct {
	AppID int64
	Mime  string
	Data  []byte
	Emoji string
}

var ErrAppIconConflict = errors.New("app icon changed; reload before changing it")

func (s *Store) GetAppIconState(slug string) (*AppIconState, error) {
	var state AppIconState
	err := s.db.QueryRow(`SELECT id, COALESCE(icon_mime, ''), icon_data, COALESCE(icon_emoji, '') FROM apps WHERE slug = ?`, slug).
		Scan(&state.AppID, &state.Mime, &state.Data, &state.Emoji)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get app icon state: %w", err)
	}
	return &state, nil
}

// CompareAndSwapAppIconState protects against changes after the caller's read,
// including a deleted and recreated slug. A single conditional UPDATE restores
// an image and emoji atomically; the ordinary setters intentionally clear one.
func (s *Store) CompareAndSwapAppIconState(slug string, expected, desired AppIconState) error {
	if expected.AppID <= 0 || desired.AppID != expected.AppID {
		return ErrAppIconConflict
	}
	previousData := expected.Data
	if previousData == nil {
		previousData = []byte{}
	}
	result, err := s.db.Exec(`UPDATE apps SET icon_mime = ?, icon_data = ?, icon_emoji = ?, updated_at = CURRENT_TIMESTAMP
		WHERE slug = ? AND id = ? AND COALESCE(icon_mime, '') = ? AND COALESCE(icon_emoji, '') = ? AND COALESCE(icon_data, ?) = ?`,
		desired.Mime, desired.Data, desired.Emoji, slug, expected.AppID, expected.Mime, expected.Emoji, []byte{}, previousData)
	if err != nil {
		return fmt.Errorf("compare and swap app icon state: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("compare and swap app icon state rows: %w", err)
	}
	if n == 0 {
		return ErrAppIconConflict
	}
	return nil
}

// ClearAppIcon removes the app's icon in every form (image and emoji),
// reverting the UI to the monogram, and bumps updated_at. Returns ErrNotFound
// if no app has the slug. Clearing an already-iconless app is a no-op success.
func (s *Store) ClearAppIcon(slug string) error {
	result, err := s.db.Exec(
		`UPDATE apps SET icon_mime = '', icon_data = NULL, icon_emoji = '', updated_at = CURRENT_TIMESTAMP WHERE slug = ?`,
		slug)
	if err != nil {
		return fmt.Errorf("clear app icon: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("clear app icon rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppIconEmoji writes icon_emoji and nothing else, so a retained uploaded
// image survives and resurfaces in the resolution order. This is the
// "clear the emoji" path; it accepts "" deliberately. Use ClearAppIcon to
// remove the icon in every form. Returns ErrNotFound if no app has the slug.
func (s *Store) SetAppIconEmoji(slug, emoji string) error {
	return setAppIconEmoji(s.db, slug, emoji)
}

func setAppIconEmoji(q sqlExecer, slug, emoji string) error {
	result, err := q.Exec(
		`UPDATE apps SET icon_emoji = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`,
		emoji, slug)
	if err != nil {
		return fmt.Errorf("set app icon emoji: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set app icon emoji rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppIconEmojiExclusive sets the emoji AND discards any uploaded image,
// which is explicit user intent when choosing an emoji in the UI or CLI. It
// rejects an empty emoji rather than trusting callers to route a clear to
// SetAppIconEmoji: routing a clear here would silently destroy image bytes.
func (s *Store) SetAppIconEmojiExclusive(slug, emoji string) error {
	return setAppIconEmojiExclusive(s.db, slug, emoji)
}

func setAppIconEmojiExclusive(q sqlExecer, slug, emoji string) error {
	if emoji == "" {
		return fmt.Errorf("set app icon emoji exclusive: empty emoji would discard the stored image; use SetAppIconEmoji to clear")
	}
	result, err := q.Exec(
		`UPDATE apps SET icon_emoji = ?, icon_mime = '', icon_data = NULL, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`,
		emoji, slug)
	if err != nil {
		return fmt.Errorf("set app icon emoji exclusive: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set app icon emoji exclusive rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetAppIcon returns the stored icon bytes and MIME type. It returns ErrNotFound
// when the app does not exist OR has no icon set, so callers treat "no app" and
// "no icon" identically (both yield a 404 from the serve handler, and the UI
// then shows the monogram).
func (s *Store) GetAppIcon(slug string) (mime string, data []byte, err error) {
	row := s.db.QueryRow(`SELECT icon_mime, icon_data FROM apps WHERE slug = ?`, slug)
	var m sql.NullString
	var d []byte
	if err := row.Scan(&m, &d); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, ErrNotFound
		}
		return "", nil, fmt.Errorf("get app icon: %w", err)
	}
	if !m.Valid || m.String == "" || len(d) == 0 {
		return "", nil, ErrNotFound
	}
	return m.String, d, nil
}

// SetAppManagedBy sets or clears (nil) the fleet ownership marker.
func (s *Store) SetAppManagedBy(slug string, managedBy *string) error {
	return setAppManagedBy(s.db, slug, managedBy)
}

func setAppManagedBy(q sqlExecer, slug string, managedBy *string) error {
	result, err := q.Exec(
		`UPDATE apps SET managed_by = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`, managedBy, slug)
	if err != nil {
		return fmt.Errorf("set app managed_by: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set app managed_by rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- OAuth Accounts ---

type OAuthAccount struct {
	ID         int64
	UserID     int64
	Provider   string
	ProviderID string
	CreatedAt  time.Time
}

type CreateOAuthAccountParams struct {
	UserID     int64
	Provider   string
	ProviderID string
}

func (s *Store) CreateOAuthAccount(p CreateOAuthAccountParams) error {
	_, err := s.db.Exec(
		`INSERT INTO oauth_accounts (user_id, provider, provider_id) VALUES (?, ?, ?) ON CONFLICT (provider, provider_id) DO NOTHING`,
		p.UserID, p.Provider, p.ProviderID,
	)
	if err != nil {
		return fmt.Errorf("create oauth account: %w", err)
	}
	return nil
}

func (s *Store) GetUserByOAuthAccount(provider, providerID string) (*User, error) {
	row := s.db.QueryRow(`
		SELECT u.id, u.username, u.password_hash, u.role, u.display_name, u.email, u.created_at, u.token_epoch,
		       u.principal_type, u.service_account_key, u.managed_by, u.avatar_version, u.avatar_color
		FROM users u
		JOIN oauth_accounts o ON o.user_id = u.id
		WHERE o.provider = ? AND o.provider_id = ?`, provider, providerID)
	var u User
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
		&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.AvatarVersion, &u.AvatarColor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if IsReservedUsername(u.Username) || u.PrincipalType == "service_account" {
		return nil, ErrReservedUsername
	}
	return &u, nil
}

type ProvisionOAuthUserParams struct {
	CaseInsensitiveUsername bool
	Provider                string
	ProviderID              string
	UsernameCandidates      []string
	Role                    string
}

// ProvisionOAuthUser atomically resolves the platform user for an external
// identity. If (provider, provider_id) is already linked it returns that
// user. Otherwise it creates a user under the first available candidate
// username and links it, in a single transaction.
//
// Concurrent first logins for the same identity converge on one user: the
// loser of the race rolls back the user it just created and returns the
// winner's, so a session is never issued for an unlinked account and no
// orphan user rows accumulate. The bool return reports whether a new user
// was created (callers use it to emit a create_user audit event).
func (s *Store) ProvisionOAuthUser(p ProvisionOAuthUserParams) (*User, bool, error) {
	ctx := context.Background()

	// beginWrite takes the write lock up front (BEGIN IMMEDIATE on SQLite,
	// standard transaction on Postgres), so concurrent first logins for the
	// same identity serialize here rather than racing to the decisive
	// linked-account read. lockKey=0: the unique constraint handles the
	// single-row upsert race without a Postgres advisory lock.
	tx, err := s.d.beginWrite(ctx, s.rawDB(), 0)
	if err != nil {
		return nil, false, fmt.Errorf("first-login provisioning: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	scanUser := func(row *sql.Row) (*User, error) {
		var u User
		if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.DisplayName, &u.Email, &u.CreatedAt, &u.TokenEpoch,
			&u.PrincipalType, &u.ServiceAccountKey, &u.ManagedBy, &u.AvatarVersion, &u.AvatarColor); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, err
		}
		return &u, nil
	}
	const linkedQuery = `
		SELECT u.id, u.username, u.password_hash, u.role, u.display_name, u.email, u.created_at, u.token_epoch,
		       u.principal_type, u.service_account_key, u.managed_by, u.avatar_version, u.avatar_color
		FROM users u
		JOIN oauth_accounts o ON o.user_id = u.id
		WHERE o.provider = ? AND o.provider_id = ?`
	const userByIDQuery = `
		SELECT id, username, password_hash, role, display_name, email, created_at, token_epoch,
		       principal_type, service_account_key, managed_by, avatar_version, avatar_color
		FROM users WHERE id = ?`

	if u, gerr := scanUser(tx.QueryRowContext(ctx, linkedQuery, p.Provider, p.ProviderID)); gerr == nil {
		if IsReservedUsername(u.Username) || u.PrincipalType == "service_account" {
			return nil, false, ErrReservedUsername
		}
		if cerr := tx.Commit(); cerr != nil {
			return nil, false, fmt.Errorf("commit: %w", cerr)
		}
		committed = true
		return u, false, nil
	} else if !errors.Is(gerr, ErrNotFound) {
		return nil, false, gerr
	}

	var userID int64
	for _, name := range p.UsernameCandidates {
		if IsReservedUsername(name) {
			continue
		}
		if p.CaseInsensitiveUsername {
			var occupied bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(username)=lower(?))`, name).Scan(&occupied); err != nil {
				return nil, false, err
			}
			if occupied {
				continue
			}
		}
		// Wrap each attempt in a savepoint so a unique-constraint violation
		// does not abort the outer transaction on Postgres (which marks any
		// transaction with a failed statement as aborted until rolled back).
		if _, serr := tx.ExecContext(ctx, "SAVEPOINT sp_user_insert"); serr != nil {
			return nil, false, fmt.Errorf("create user: savepoint: %w", serr)
		}
		ierr := tx.QueryRowContext(ctx,
			`INSERT INTO users (username, password_hash, role) VALUES (?, '', ?) RETURNING id`,
			name, p.Role,
		).Scan(&userID)
		if ierr != nil {
			_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp_user_insert")
			_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT sp_user_insert")
			if s.d.isUniqueViolation(ierr) {
				userID = 0
				continue // username taken, try the next candidate
			}
			return nil, false, fmt.Errorf("create user: %w", ierr)
		}
		if _, rerr := tx.ExecContext(ctx, "RELEASE SAVEPOINT sp_user_insert"); rerr != nil {
			return nil, false, fmt.Errorf("create user: release savepoint: %w", rerr)
		}
		break
	}
	if userID == 0 {
		return nil, false, fmt.Errorf("create user: all candidate usernames in use: %w", ErrUsernameExists)
	}

	if _, lerr := tx.ExecContext(ctx,
		`INSERT INTO oauth_accounts (user_id, provider, provider_id) VALUES (?, ?, ?)`,
		userID, p.Provider, p.ProviderID,
	); lerr != nil {
		if s.d.isUniqueViolation(lerr) {
			// Lost a concurrent first-login race (rare: beginWrite serializes
			// contenders, so the loser normally sees the link in linkedQuery
			// above). Roll back and use a separate query to resolve.
			_ = tx.Rollback()
			committed = true // suppress the deferred Rollback
			existing, eerr := s.GetUserByOAuthAccount(p.Provider, p.ProviderID)
			if eerr != nil {
				return nil, false, fmt.Errorf("resolve raced oauth user: %w", eerr)
			}
			return existing, false, nil
		}
		return nil, false, fmt.Errorf("link oauth account: %w", lerr)
	}

	// Read the created row within the transaction to confirm the inserted ID.
	created, gerr := scanUser(tx.QueryRowContext(ctx, userByIDQuery, userID))
	if gerr != nil {
		return nil, false, fmt.Errorf("read created user: %w", gerr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return nil, false, fmt.Errorf("commit: %w", cerr)
	}
	committed = true
	return created, true, nil
}

// --- OAuth State (CSRF nonce) ---

func (s *Store) CreateOAuthState(state, provider string) error {
	return s.CreateOAuthStateWithReturnPath(state, provider, "")
}

// CreateOAuthStateWithReturnPath binds the login destination to the server-side
// nonce instead of trusting a callback query parameter or a separate cookie.
func (s *Store) CreateOAuthStateWithReturnPath(state, provider, returnPath string) error {
	_, err := s.db.Exec(`INSERT INTO oauth_states (state, provider, return_path) VALUES (?, ?, ?)`, state, provider, returnPath)
	if err != nil {
		return fmt.Errorf("create oauth state: %w", err)
	}
	return nil
}

// ConsumeOAuthState validates the state nonce and deletes it (one-time use).
// Returns an error if the state does not exist for this provider or has
// expired (>10 minutes old). Binding the delete to provider prevents a state
// minted for one provider's login flow from being accepted by a different
// provider's callback. Also sweeps all expired states to prevent unbounded
// table growth.
func (s *Store) ConsumeOAuthState(state, provider string) error {
	_, err := s.ConsumeOAuthStateWithReturnPath(state, provider)
	return err
}

// ConsumeOAuthStateWithReturnPath atomically consumes the nonce and destination.
func (s *Store) ConsumeOAuthStateWithReturnPath(state, provider string) (string, error) {
	// Sweep stale nonces — ignore errors; this is best-effort cleanup.
	s.db.Exec(`DELETE FROM oauth_states WHERE created_at < ` + s.d.nowMinusSeconds(600)) //nolint:errcheck
	var returnPath string
	err := s.db.QueryRow(`DELETE FROM oauth_states WHERE state = ? AND provider = ? AND created_at >= `+s.d.nowMinusSeconds(600)+` RETURNING return_path`, state, provider).Scan(&returnPath)
	if err != nil {
		return "", fmt.Errorf("consume oauth state: %w", err)
	}
	return returnPath, nil
}

// --- App-origin launch codes ---

// CreateAppLaunchCode persists only the SHA-256 hash of a short-lived launch
// capability. The raw code exists only in the redirect URL and is never stored.
func (s *Store) CreateAppLaunchCode(codeHash string, userID int64, appSlug string) error {
	return s.CreateAppLaunchCodeWithSession(codeHash, userID, appSlug, nil, 0, "")
}

// CreateAppLaunchCodeWithSession also binds the original login and revocation
// family, and the browser that may exchange the code (see auth.LaunchBinding).
// No browser credential is put in the URL or stored in this table.
func (s *Store) CreateAppLaunchCodeWithSession(codeHash string, userID int64, appSlug string, session *auth.TokenInfo, epoch int64, bindingHash string) error {
	// Keep the table bounded even when users abandon redirects. Cleanup is
	// deliberately best-effort; creation itself still fails closed.
	s.db.Exec(`DELETE FROM app_launch_codes WHERE created_at < ` + s.d.nowMinusSeconds(120)) //nolint:errcheck
	var authTime int64
	var jti string
	var family, suppressed int
	if session != nil {
		if session.ForwardAuthFamily {
			family = 1
		}
		if session.ForwardAuthSuppressed {
			suppressed = 1
		}
		jti = session.JTI
		if !session.AuthTime.IsZero() {
			authTime = session.AuthTime.Unix()
		}
	}
	_, err := s.db.Exec(
		`INSERT INTO app_launch_codes (code_hash, user_id, app_slug, auth_time, session_jti, session_epoch, forward_auth_family, forward_auth_suppressed, binding_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		codeHash, userID, appSlug, authTime, jti, epoch, family, suppressed, bindingHash,
	)
	if err != nil {
		return fmt.Errorf("create app launch code: %w", err)
	}
	return nil
}

// ConsumeAppLaunchCode atomically validates and deletes a launch capability.
// Codes are bound to one app slug, expire after 60 seconds, and cannot be
// replayed even when multiple control-plane instances share the database.
func (s *Store) ConsumeAppLaunchCode(codeHash, appSlug string) (*auth.ContextUser, error) {
	u, _, _, err := s.ConsumeAppLaunchCodeWithSession(codeHash, appSlug)
	return u, err
}

// ConsumeAppLaunchCodeWithSession refuses a pending launch after logout or a
// session-epoch change, and returns the login metadata for ordinary browsers and
// the binding hash the code was created with. The caller must check that the
// binding is held by the browser presenting the code. The launch of a support
// session has none.
func (s *Store) ConsumeAppLaunchCodeWithSession(codeHash, appSlug string) (*auth.ContextUser, *auth.TokenInfo, string, error) {
	row := s.db.QueryRow(
		`DELETE FROM app_launch_codes
		 WHERE code_hash = ? AND app_slug = ? AND created_at >= `+s.d.nowMinusSeconds(60)+`
		 RETURNING user_id, auth_time, session_jti, session_epoch, forward_auth_family, forward_auth_suppressed, binding_hash`,
		codeHash, appSlug,
	)
	var userID int64
	var authTime, epoch int64
	var family, suppressed int
	var jti, binding string
	if err := row.Scan(&userID, &authTime, &jti, &epoch, &family, &suppressed, &binding); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			u, err := s.consumeSupportLaunch(codeHash, appSlug)
			return u, nil, "", err
		}
		return nil, nil, "", fmt.Errorf("consume app launch code: %w", err)
	}
	u, err := s.LookupContextUser(userID)
	if err != nil {
		return nil, nil, "", err
	}
	if jti == "" {
		return u, nil, binding, nil
	}
	revoked, err := s.IsTokenRevoked(jti)
	if err != nil {
		return nil, nil, "", err
	}
	if revoked || u.TokenEpoch != epoch {
		return nil, nil, "", ErrNotFound
	}
	ti := &auth.TokenInfo{JTI: jti, ForwardAuthFamily: family != 0, ForwardAuthSuppressed: suppressed != 0}
	if authTime != 0 {
		ti.AuthTime = time.Unix(authTime, 0)
	}
	return u, ti, binding, nil
}

// --- Audit Events ---

// Audit action constants. Most actions in the codebase are still raw string
// literals; new audit producers should prefer constants so handlers and tests
// can reference the same identifier.
const (
	AuditDataPush = "data.push"
	// AuditDataPull records a read of an app's persistent data. It is the only
	// data action that changes nothing, and it is audited anyway: the trail is
	// there to answer who saw an app's data, not only who altered it.
	AuditDataPull       = "data.pull"
	AuditDataDelete     = "data.delete"
	AuditCacheClear     = "cache.clear"
	AuditAppIconSet     = "app.icon.set"
	AuditAppIconCleared = "app.icon.clear"
	AuditAppIconEmoji   = "app.icon.emoji"
	// Project actions. An app CHANGING project is not one of these: it is
	// recorded in the existing update_app event's detail blob, because the
	// resource being mutated is the app, not the project.
	AuditProjectCreate = "project.create"
	AuditProjectUpdate = "project.update"
	AuditProjectDelete = "project.delete"
)

// AuditEventParams holds the fields for a new audit event.
// UserID is a pointer because some actions (login_failed) have no authenticated user.
type AuditEventParams struct {
	UserID         *int64
	Action         string
	ResourceType   string
	ResourceID     string
	Detail         string
	IPAddress      string
	RunID          string
	CredentialID   *int64
	CredentialType string
	CredentialName string
}

// AuditEvent is a row from the audit_events table.
type AuditEvent struct {
	ID                int64     `json:"id"`
	UserID            *int64    `json:"user_id,omitempty"`
	Username          *string   `json:"username,omitempty"`
	Action            string    `json:"action"`
	ResourceType      string    `json:"resource_type"`
	ResourceID        string    `json:"resource_id"`
	Detail            string    `json:"detail"`
	IPAddress         string    `json:"ip_address"`
	CreatedAt         time.Time `json:"created_at"`
	RunID             string    `json:"run_id,omitempty"`
	PrincipalType     string    `json:"principal_type,omitempty"`
	ServiceAccountKey string    `json:"service_account_key,omitempty"`
	CredentialID      *int64    `json:"credential_id,omitempty"`
	CredentialType    string    `json:"credential_type,omitempty"`
	CredentialName    string    `json:"credential_name,omitempty"`
}

// LogAuditEvent inserts an audit event. A write failure is logged and surfaced
// via the audit-error hook but does not fail the caller — audit recording must
// never break normal operation.
func (s *Store) LogAuditEvent(p AuditEventParams) { _ = s.recordAuditEvent(context.Background(), p) }

func insertAuditEvent(exec func(string, ...any) (sql.Result, error), p AuditEventParams) error {
	_, err := exec(`
		INSERT INTO audit_events (user_id, action, resource_type, resource_id, detail, ip_address, run_id,
		 credential_id, credential_type, credential_name)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?)`,
		p.UserID, p.Action, p.ResourceType, p.ResourceID, p.Detail, p.IPAddress, p.RunID,
		p.CredentialID, p.CredentialType, p.CredentialName)
	return err
}

func (s *Store) recordAuditEvent(ctx context.Context, p AuditEventParams) error {
	err := insertAuditEvent(func(query string, args ...any) (sql.Result, error) { return s.db.ExecContext(ctx, query, args...) }, p)
	s.emitAuditLog(p, err)
	return err
}

// emitAuditLog mirrors one attempted audit event to structured stdout. Writers
// that insert the row inside a larger transaction call it after the commit, so
// the log line never claims a row that was rolled back.
func (s *Store) emitAuditLog(p AuditEventParams, err error) {
	var userID any
	if p.UserID != nil {
		userID = *p.UserID
	}
	// Emit the same event to structured stdout so production log shipping can
	// retain an off-host, append-only copy. "persisted" lets alerting distinguish
	// the normal dual-write path from a database/disk failure without losing the
	// attempted security event itself.
	slog.Info("audit_event",
		"user_id", userID,
		"action", p.Action,
		"resource_type", p.ResourceType,
		"resource_id", p.ResourceID,
		"detail", p.Detail,
		"ip_address", p.IPAddress,
		"run_id", p.RunID,
		"credential_id", p.CredentialID,
		"credential_type", p.CredentialType,
		"credential_name", p.CredentialName,
		"persisted", err == nil,
	)
	if err != nil {
		s.reportAuditWriteFailure(p.Action, err)
	}
}

// reportAuditWriteFailure is the one place an audit insert failure becomes
// visible: an error log line and the audit-error hook (wired to
// shinyhub_audit_write_errors_total).
func (s *Store) reportAuditWriteFailure(action string, err error) {
	slog.Error("audit_log_write_failed", "action", action, "err", err)
	if s.auditErrHook != nil {
		s.auditErrHook()
	}
}

// AuditEventFilter narrows the audit stream for contextual UI destinations.
// Fields combine when more than one is set.
type AuditEventFilter struct {
	Action  string
	EventID int64
	RunID   string
	Search  string
	// Since and Until bound created_at, both inclusive, in UTC. A zero value
	// means that end is unbounded, so the two are independent: an operator can
	// ask for everything after an incident without also naming an end.
	Since time.Time
	Until time.Time
}

func (s *Store) auditEventWhere(filter AuditEventFilter) (string, []any) {
	clauses := make([]string, 0, 5)
	args := make([]any, 0, 5)
	if filter.Action != "" {
		clauses = append(clauses, "ae.action = ?")
		args = append(args, filter.Action)
	}
	if filter.EventID > 0 {
		clauses = append(clauses, "ae.id = ?")
		args = append(args, filter.EventID)
	}
	if filter.RunID != "" {
		clauses = append(clauses, "ae.run_id = ?")
		args = append(args, filter.RunID)
	}
	if filter.Search != "" {
		// Treat wildcard characters literally; search spans the complete result
		// set, including actors and credentials, rather than the loaded page.
		needle := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(filter.Search)) + "%"
		clauses = append(clauses, `(LOWER(ae.resource_id) LIKE ? ESCAPE '!' OR LOWER(ae.resource_type) LIKE ? ESCAPE '!' OR LOWER(ae.action) LIKE ? ESCAPE '!' OR LOWER(REPLACE(REPLACE(ae.action, '_', ' '), '.', ' ')) LIKE ? ESCAPE '!' OR LOWER(ae.credential_name) LIKE ? ESCAPE '!' OR EXISTS (SELECT 1 FROM users actor WHERE actor.id = ae.user_id AND LOWER(actor.username) LIKE ? ESCAPE '!'))`)
		args = append(args, needle, needle, needle, needle, needle, needle)
	}
	if !filter.Since.IsZero() {
		clauses = append(clauses, "ae.created_at >= ?")
		args = append(args, s.d.utcTimestampArg(filter.Since))
	}
	if !filter.Until.IsZero() {
		clauses = append(clauses, "ae.created_at <= ?")
		args = append(args, s.d.utcTimestampArg(filter.Until))
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// CountAuditEvents returns the total number of rows in audit_events. Used by
// the API handler to compute has_more for pagination — without a total the UI
// can only guess and ends up disabling Next/Prev when more rows exist.
// A non-empty action filters the count to that action so has_more matches the
// filtered listing.
func (s *Store) CountAuditEvents(action string) (int64, error) {
	return s.CountAuditEventsFiltered(AuditEventFilter{Action: action})
}

// CountAuditEventsFiltered counts rows matching an exact contextual filter.
func (s *Store) CountAuditEventsFiltered(filter AuditEventFilter) (int64, error) {
	var n int64
	where, args := s.auditEventWhere(filter)
	query := `SELECT COUNT(*) FROM audit_events ae` + where
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count audit events: %w", err)
	}
	return n, nil
}

// ListAuditEvents returns audit events ordered newest-first with pagination.
// Each event includes the username of the acting user via a LEFT JOIN on users,
// so anonymous events (no user_id) are still returned with a nil Username.
// A non-empty action restricts the listing to that action.
func (s *Store) ListAuditEvents(action string, limit, offset int) ([]AuditEvent, error) {
	return s.ListAuditEventsFiltered(AuditEventFilter{Action: action}, limit, offset)
}

const auditEventSelect = `
		SELECT ae.id, ae.user_id, u.username,
		       ae.action, ae.resource_type, ae.resource_id,
		       ae.detail, ae.ip_address, ae.created_at, ae.run_id,
		       COALESCE(u.principal_type, ''), COALESCE(u.service_account_key, ''),
		       ae.credential_id, ae.credential_type, ae.credential_name
		FROM audit_events ae
		LEFT JOIN users u ON u.id = ae.user_id`

// ListAuditEventsFiltered returns audit events matching an exact contextual
// filter, ordered newest-first with pagination.
func (s *Store) ListAuditEventsFiltered(filter AuditEventFilter, limit, offset int) ([]AuditEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	query := auditEventSelect
	where, args := s.auditEventWhere(filter)
	query += where
	query += ` ORDER BY ae.created_at DESC, ae.id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return scanAuditEvents(rows)
}

func scanAuditEvents(rows *sql.Rows) ([]AuditEvent, error) {
	defer rows.Close()
	result := make([]AuditEvent, 0)
	for rows.Next() {
		var e AuditEvent
		var runID sql.NullString
		if err := rows.Scan(
			&e.ID, &e.UserID, &e.Username,
			&e.Action, &e.ResourceType, &e.ResourceID,
			&e.Detail, &e.IPAddress, &e.CreatedAt, &runID,
			&e.PrincipalType, &e.ServiceAccountKey, &e.CredentialID, &e.CredentialType, &e.CredentialName,
		); err != nil {
			return nil, err
		}
		e.RunID = runID.String
		result = append(result, e)
	}
	return result, rows.Err()
}

// PruneAuditEvents deletes audit events older than the retention window and
// returns the number removed. A non-positive retention is a no-op (returns 0,
// nil) so the operator can keep the full compliance trail by default. The
// cutoff is computed on the DB clock, matching how created_at is stamped.
func (s *Store) PruneAuditEvents(retention time.Duration) (int64, error) {
	if retention <= 0 {
		return 0, nil
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	if s.IsPostgres() {
		if _, err := tx.Exec("LOCK TABLE audit_events IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return 0, err
		}
	}
	// Remove an expired prefix. PostgreSQL transactions may timestamp their rows
	// in a different order from ID allocation, so stop at the first retained ID.
	var through sql.NullInt64
	err = tx.QueryRow(`SELECT MAX(id) FROM audit_events WHERE id < COALESCE(
		(SELECT MIN(id) FROM audit_events WHERE created_at >= ` + s.d.nowMinusSeconds(int(retention.Seconds())) + `), 9223372036854775807)`).Scan(&through)
	if err != nil || !through.Valid {
		return 0, err
	}
	res, err := tx.Exec("DELETE FROM audit_events WHERE id <= ?", through.Int64)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(`INSERT INTO audit_retention (singleton, through_id) VALUES (1, ?)
		ON CONFLICT(singleton) DO UPDATE SET through_id = excluded.through_id WHERE audit_retention.through_id < excluded.through_id`, through.Int64)
	if err != nil {
		return 0, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

// LatestAutoscaleEvent returns the most-recent autoscale_scale_up or
// autoscale_scale_down audit event for the named app slug, or a zero-value
// AuditEvent and false if no such event exists.
func (s *Store) LatestAutoscaleEvent(slug string) (AuditEvent, bool, error) {
	events, err := s.LatestAutoscaleEventForSlugs([]string{slug})
	if err != nil {
		return AuditEvent{}, false, fmt.Errorf("latest autoscale event: %w", err)
	}
	ev, ok := events[slug]
	return ev, ok, nil
}

// LatestAutoscaleEventForSlugs returns the single most recent autoscale event
// per slug in one query. Slugs with no autoscale events are absent from the
// map.
//
// Open dashboards poll this, and an autoscaled app collects events for as long
// as it lives. Each slug and action is therefore looked up on its own, which
// reads one row off the (resource_type, resource_id, action, created_at DESC)
// index. Ranking the events of several actions reads all of them, and asking
// for the first row by (created_at, id) lets SQLite prefer the index that has
// that order for the action of every app.
func (s *Store) LatestAutoscaleEventForSlugs(slugs []string) (map[string]AuditEvent, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	args := make([]any, len(slugs))
	for i, slug := range slugs {
		args[i] = slug
	}
	newest := func(action string) string {
		match := "resource_type = 'app' AND resource_id = w.slug AND action = '" + action + "'"
		return `SELECT (SELECT MAX(id) FROM audit_events WHERE ` + match + `
			AND created_at = (SELECT MAX(created_at) FROM audit_events WHERE ` + match + `)) FROM wanted w`
	}
	// Oldest first, so the newer of a slug's two candidates is the one that
	// stays in the map.
	rows, err := s.db.Query(`
		WITH wanted(slug) AS (VALUES `+strings.TrimSuffix(strings.Repeat("(?),", len(slugs)), ",")+`),
		newest(id) AS (`+newest("autoscale_scale_up")+` UNION ALL `+newest("autoscale_scale_down")+`)
		SELECT ae.id, ae.user_id, u.username, ae.action, ae.resource_type,
		       ae.resource_id, ae.detail, ae.ip_address, ae.created_at
		FROM newest
		JOIN audit_events ae ON ae.id = newest.id
		LEFT JOIN users u ON u.id = ae.user_id
		ORDER BY ae.created_at, ae.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]AuditEvent, len(slugs))
	for rows.Next() {
		var ev AuditEvent
		if err := rows.Scan(
			&ev.ID, &ev.UserID, &ev.Username,
			&ev.Action, &ev.ResourceType, &ev.ResourceID,
			&ev.Detail, &ev.IPAddress, &ev.CreatedAt,
		); err != nil {
			return nil, err
		}
		out[ev.ResourceID] = ev
	}
	return out, rows.Err()
}

// --- App Environment Variables ---

// AppEnvVar represents a per-app environment variable row.
// Secret values are stored encrypted; callers are responsible for
// encrypting before Upsert and decrypting after Get/List.
type AppEnvVar struct {
	ID        int64
	AppID     int64
	Key       string
	Value     []byte
	IsSecret  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// UpsertAppEnvVar inserts or updates an env var for the given app.
// On key conflict, value, is_secret, and updated_at are replaced.
func (s *Store) UpsertAppEnvVar(appID int64, key string, value []byte, isSecret bool) error {
	_, err := s.db.Exec(`
		INSERT INTO app_env_vars (app_id, key, value, is_secret, updated_at)
		VALUES (?, ?, ?, ?, `+s.d.nowEpoch()+`)
		ON CONFLICT(app_id, key) DO UPDATE SET
			value      = excluded.value,
			is_secret  = excluded.is_secret,
			updated_at = `+s.d.nowEpoch(),
		appID, key, value, boolToInt(isSecret))
	return err
}

// GetAppEnvVar fetches a single env var by app ID and key.
// Returns sql.ErrNoRows if no matching row exists.
func (s *Store) GetAppEnvVar(appID int64, key string) (*AppEnvVar, error) {
	var v AppEnvVar
	var isSecretInt int
	var createdAt, updatedAt int64
	err := s.db.QueryRow(`
		SELECT id, app_id, key, value, is_secret, created_at, updated_at
		FROM app_env_vars
		WHERE app_id = ? AND key = ?`, appID, key).Scan(
		&v.ID, &v.AppID, &v.Key, &v.Value, &isSecretInt, &createdAt, &updatedAt)
	if err != nil {
		return nil, err
	}
	v.IsSecret = isSecretInt != 0
	v.CreatedAt = time.Unix(createdAt, 0)
	v.UpdatedAt = time.Unix(updatedAt, 0)
	return &v, nil
}

// ListAppEnvVars returns all env vars for the given app, ordered by key.
func (s *Store) ListAppEnvVars(appID int64) ([]AppEnvVar, error) {
	rows, err := s.db.Query(`
		SELECT id, app_id, key, value, is_secret, created_at, updated_at
		FROM app_env_vars
		WHERE app_id = ?
		ORDER BY key`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AppEnvVar, 0)
	for rows.Next() {
		var v AppEnvVar
		var isSecretInt int
		var createdAt, updatedAt int64
		if err := rows.Scan(&v.ID, &v.AppID, &v.Key, &v.Value, &isSecretInt, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		v.IsSecret = isSecretInt != 0
		v.CreatedAt = time.Unix(createdAt, 0)
		v.UpdatedAt = time.Unix(updatedAt, 0)
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteAppEnvVar removes an env var by app ID and key.
// Returns sql.ErrNoRows if no matching row exists.
func (s *Store) DeleteAppEnvVar(appID int64, key string) error {
	res, err := s.db.Exec(`DELETE FROM app_env_vars WHERE app_id = ? AND key = ?`, appID, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// CountAppEnvVars returns the number of env vars set for the given app.
func (s *Store) CountAppEnvVars(appID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM app_env_vars WHERE app_id = ?`, appID).Scan(&n)
	return n, err
}

// --- Replicas ---

// Replica status values stored in replicas.status.
const (
	// ReplicaStatusRunning marks a replica the control plane considers healthy.
	ReplicaStatusRunning = "running"
	// ReplicaStatusCrashed marks a replica whose process exited unexpectedly.
	// The watcher restarts it in place, subject to the restart budget.
	ReplicaStatusCrashed = "crashed"
	// ReplicaStatusLost marks a replica whose worker stopped heartbeating. It is
	// excluded from routing and is re-placed only once a healthy worker exists
	// for its tier.
	ReplicaStatusLost = "lost"
	// ReplicaStatusSuspended marks a replica that is hibernated but resumable: its
	// warmed memory was snapshotted/frozen and host RAM freed, so wake can Resume
	// it instead of cold-booting. Distinct from "stopped", which must cold-boot.
	ReplicaStatusSuspended = "suspended"
)

// ReplicaDesiredWarm marks a replica deliberately stopped by warm-shrink:
// idle hibernation kept the app's warm floor running and parked this one.
// Reconcile and recovery treat warm rows as healthy stopped capacity, and
// warm expansion (not the crash watchdog) boots them back.
const ReplicaDesiredWarm = "warm"

// ReplicaDesiredGrowing identifies a resize worker awaiting publication.
// Recovery needs its identity to stop it if readiness never commits.
const ReplicaDesiredGrowing = "growing"

// FleetReplicaCount is one (tier, provider, status) bucket of the replicas
// table, used by the fleet-health overview to break replica counts down per
// backend without an N+1 per-app scan.
type FleetReplicaCount struct {
	Tier     string
	Provider string
	Status   string
	Count    int
}

// FleetReplicaCounts returns replica counts grouped by tier, provider, and
// status across every app, in a single query.
func (s *Store) FleetReplicaCounts() ([]FleetReplicaCount, error) {
	rows, err := s.db.Query(`SELECT tier, provider, status, COUNT(*) FROM replicas GROUP BY tier, provider, status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FleetReplicaCount
	for rows.Next() {
		var c FleetReplicaCount
		if err := rows.Scan(&c.Tier, &c.Provider, &c.Status, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AppLostReplicas is one app's lost-replica count on a tier, slug-resolved.
type AppLostReplicas struct {
	Slug string
	Tier string
	Lost int
}

// AppsWithLostReplicas returns, per app and tier, the count of replicas in the
// lost state, ordered by slug. Drives the fleet-health "degraded apps" list.
func (s *Store) AppsWithLostReplicas() ([]AppLostReplicas, error) {
	rows, err := s.db.Query(`
		SELECT a.slug, r.tier, COUNT(*)
		FROM replicas r JOIN apps a ON a.id = r.app_id
		WHERE r.status = ?
		GROUP BY a.slug, r.tier
		ORDER BY a.slug, r.tier`, ReplicaStatusLost)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppLostReplicas
	for rows.Next() {
		var a AppLostReplicas
		if err := rows.Scan(&a.Slug, &a.Tier, &a.Lost); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Replica represents a single backend process instance for an app.
// Multiple replicas allow an app to run N parallel processes behind the proxy.
type Replica struct {
	AppID        int64     `json:"app_id"`
	Index        int       `json:"index"`
	PID          *int      `json:"pid,omitempty"`
	Port         *int      `json:"port,omitempty"`
	Status       string    `json:"status"`
	Provider     string    `json:"provider"`
	Tier         string    `json:"tier"`
	EndpointURL  string    `json:"endpoint_url"`
	WorkerID     string    `json:"worker_id"`
	AppVersion   string    `json:"app_version"`
	DesiredState string    `json:"desired_state"`
	DeploymentID *int64    `json:"deployment_id,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
	// Reason is the active-state diagnostic for a crashed/lost replica. The API
	// clears it after a successful start; LastExit retains the historical fact.
	Reason string `json:"reason,omitempty"`
	// ExitCode, Signal, and RestartCount describe the most recent unexpected
	// exit of this replica slot. They are populated by the process manager/read
	// layer even before the watchdog exhausts its restart budget.
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
	// ExitSignal and ExitReason are canonical aliases. Signal/Reason remain for
	// compatibility with older clients; new clients need not guess that those
	// generic names hold process-exit diagnostics on a crashed replica.
	ExitSignal string `json:"exit_signal,omitempty"`
	ExitReason string `json:"exit_reason,omitempty"`
	// RestartCount is the legacy wire name for the number of recorded crashes,
	// not proof that the supervisor successfully attempted that many restarts.
	// CrashCount is the canonical, honestly named alias.
	RestartCount   int        `json:"restart_count"`
	CrashCount     int        `json:"crash_count"`
	ExitObservedAt *time.Time `json:"exit_observed_at,omitempty"`
	ExitOOMKilled  bool       `json:"oom_killed,omitempty"`
	ExitRunID      string     `json:"exit_run_id,omitempty"`
	// LastExit is the timestamped, immutable view of the last unexpected exit
	// for this reusable slot. It remains available when current-state fields are
	// cleared after a successful start.
	LastExit       *ReplicaExit `json:"last_exit,omitempty"`
	DataGeneration int64        `json:"data_generation"`
	ActivationID   *int64       `json:"activation_id,omitempty"`
	// DataProducer* is presentation provenance resolved from ActivationID. It
	// sits beside DataGeneration so clients can identify which immutable
	// producer created the data a replica loaded without cross-command joins.
	DataProducerDeploymentID  *int64 `json:"data_producer_deployment_id,omitempty"`
	DataProducerAppVersion    string `json:"data_producer_app_version,omitempty"`
	DataProducerContentDigest string `json:"data_producer_content_digest,omitempty"`
	DataProducerFingerprint   string `json:"data_producer_fingerprint,omitempty"`
	// StartupPeakRSSBytes is the high-water RSS observed from runtime start
	// through readiness for this slot's latest successfully persisted cold boot.
	// It is retained across status-only updates and used for surge admission.
	StartupPeakRSSBytes int64 `json:"startup_peak_rss_bytes"`
}

// PendingRemoval identifies a confirmed stop whose final deletion failed.
// Draining alone can still describe a live worker serving existing sessions.
func (r *Replica) PendingRemoval() bool {
	return r.Status == "stopped" && r.DesiredState == "draining" &&
		r.PID == nil && r.Port == nil && r.EndpointURL == "" && r.WorkerID == ""
}

// ReplicaExit describes the last unexpected execution exit recorded for a
// reusable replica slot. ObservedAt is when ShinyHub learned of the exit; for a
// recovered orphan this can be later than the actual exit, so the name avoids
// claiming false timestamp precision.
type ReplicaExit struct {
	Replica    int        `json:"replica"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	RunID      string     `json:"run_id,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Signal     string     `json:"exit_signal,omitempty"`
	Reason     string     `json:"exit_reason,omitempty"`
	OOMKilled  bool       `json:"oom_killed"`
	CrashCount int        `json:"crash_count"`
}

// UpsertReplicaParams holds the fields for inserting or updating a replica row.
type UpsertReplicaParams struct {
	AppID               int64
	Index               int
	PID                 *int
	Port                *int
	Status              string
	Provider            string
	Tier                string
	EndpointURL         string
	WorkerID            string
	AppVersion          string
	DesiredState        string
	DeploymentID        *int64
	ExitCode            *int
	Signal              string
	Reason              string
	ExitObservedAt      time.Time
	ExitOOMKilled       bool
	ExitRunID           string
	StartupPeakRSSBytes int64
	// ConsumerBooted is true only when this write follows a fresh process boot.
	// Recovery adoption and warm resume must leave it false because those
	// processes retain the data generation they loaded before this write.
	ConsumerBooted bool
	// A positive DataGeneration atomically replaces serving-data provenance for
	// a replica started behind a prestart producer barrier. Zero preserves the
	// previous attribution on ordinary status/process upserts.
	DataGeneration            int64
	DataProducerDeploymentID  *int64
	DataProducerAppVersion    string
	DataProducerContentDigest string
	DataProducerFingerprint   string
	// ReplaceDataProvenance replaces the complete attribution even when the
	// generation is unknown (zero). Recovery uses this when projecting another
	// consumer incarnation; ordinary status updates preserve existing data.
	ReplaceDataProvenance bool
	// ReplaceStartupPeakRSS clears a previous incarnation's measurement when
	// projecting a recovered consumer whose startup peak is unknown (zero).
	ReplaceStartupPeakRSS bool
}

// UpsertReplica inserts a new replica or updates an existing one identified by
// (app_id, idx). All fields are replaced on conflict. DesiredState defaults to
// "running" when the caller leaves it empty.
func (s *Store) UpsertReplica(p UpsertReplicaParams) error {
	replaceDataSQL := "excluded.data_generation > 0"
	if p.ReplaceDataProvenance {
		replaceDataSQL = "1 = 1"
	}
	replaceStartupPeakSQL := "excluded.startup_peak_rss_bytes > 0"
	if p.ReplaceStartupPeakRSS {
		replaceStartupPeakSQL = "1 = 1"
	}
	// Every real consumer boot loads whatever publication is currently on disk.
	// Resolve its durable generation/source here so deploy retries, stopped-app
	// starts, watchdog healing, and autoscale all stamp the same authoritative
	// provenance without relying on handler-local state.
	if p.ConsumerBooted && p.DataGeneration == 0 {
		var producerDeploymentID sql.NullInt64
		err := s.db.QueryRow(`
			SELECT generation, producer_deployment_id, producer_app_version,
			       producer_content_digest, producer_fingerprint
			FROM app_data_publication WHERE app_id = ?`, p.AppID).Scan(
			&p.DataGeneration, &producerDeploymentID, &p.DataProducerAppVersion,
			&p.DataProducerContentDigest, &p.DataProducerFingerprint)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load app %d data publication: %w", p.AppID, err)
		}
		if producerDeploymentID.Valid {
			v := producerDeploymentID.Int64
			p.DataProducerDeploymentID = &v
		}
	}
	desired := p.DesiredState
	if desired == "" {
		desired = "running"
	}
	restartCount := 0
	if p.Status == "crashed" {
		restartCount = 1
		if p.Reason == "" {
			p.Reason = "replica process exited unexpectedly"
		}
	}
	var exitObservedAt any
	if p.Status == "crashed" {
		if p.ExitObservedAt.IsZero() {
			p.ExitObservedAt = time.Now().UTC()
		}
		exitObservedAt = p.ExitObservedAt.Unix()
	}
	_, err := s.db.Exec(`
		INSERT INTO replicas (app_id, idx, pid, port, status, provider, tier,
		                      endpoint_url, worker_id, app_version, desired_state,
		                      deployment_id, updated_at, exit_code, exit_signal,
		                      exit_reason, restart_count, exit_observed_at,
		                      exit_oom_killed, exit_run_id, startup_peak_rss_bytes,
		                      data_generation, activation_id, data_producer_deployment_id,
		                      data_producer_app_version, data_producer_content_digest,
		                      data_producer_fingerprint)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, `+s.d.nowEpoch()+`, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?)
		ON CONFLICT(app_id, idx) DO UPDATE SET
			pid           = excluded.pid,
			port          = excluded.port,
			status        = excluded.status,
			provider      = excluded.provider,
			tier          = excluded.tier,
			endpoint_url  = excluded.endpoint_url,
			worker_id     = excluded.worker_id,
			app_version   = excluded.app_version,
			desired_state = excluded.desired_state,
			deployment_id = excluded.deployment_id,
			exit_code     = CASE WHEN excluded.status = 'crashed' THEN excluded.exit_code ELSE replicas.exit_code END,
			exit_signal   = CASE WHEN excluded.status = 'crashed' THEN excluded.exit_signal ELSE replicas.exit_signal END,
			exit_reason   = CASE WHEN excluded.status = 'crashed' THEN excluded.exit_reason ELSE replicas.exit_reason END,
			restart_count = CASE WHEN excluded.status = 'crashed' THEN replicas.restart_count + 1 ELSE replicas.restart_count END,
			exit_observed_at = CASE WHEN excluded.status = 'crashed' THEN excluded.exit_observed_at ELSE replicas.exit_observed_at END,
			exit_oom_killed = CASE WHEN excluded.status = 'crashed' THEN excluded.exit_oom_killed ELSE replicas.exit_oom_killed END,
			exit_run_id = CASE WHEN excluded.status = 'crashed' THEN excluded.exit_run_id ELSE replicas.exit_run_id END,
			startup_peak_rss_bytes = CASE WHEN `+replaceStartupPeakSQL+`
				THEN excluded.startup_peak_rss_bytes ELSE replicas.startup_peak_rss_bytes END,
			data_generation = CASE WHEN `+replaceDataSQL+`
				THEN excluded.data_generation ELSE replicas.data_generation END,
			activation_id = CASE WHEN `+replaceDataSQL+`
				THEN NULL ELSE replicas.activation_id END,
			data_producer_deployment_id = CASE WHEN `+replaceDataSQL+`
				THEN excluded.data_producer_deployment_id ELSE replicas.data_producer_deployment_id END,
			data_producer_app_version = CASE WHEN `+replaceDataSQL+`
				THEN excluded.data_producer_app_version ELSE replicas.data_producer_app_version END,
			data_producer_content_digest = CASE WHEN `+replaceDataSQL+`
				THEN excluded.data_producer_content_digest ELSE replicas.data_producer_content_digest END,
			data_producer_fingerprint = CASE WHEN `+replaceDataSQL+`
				THEN excluded.data_producer_fingerprint ELSE replicas.data_producer_fingerprint END,
			updated_at    = excluded.updated_at`,
		p.AppID, p.Index, p.PID, p.Port, p.Status, p.Provider, p.Tier,
		p.EndpointURL, p.WorkerID, p.AppVersion, desired, p.DeploymentID,
		p.ExitCode, p.Signal, p.Reason, restartCount, exitObservedAt,
		boolToInt(p.ExitOOMKilled), p.ExitRunID, p.StartupPeakRSSBytes,
		p.DataGeneration, p.DataProducerDeploymentID, p.DataProducerAppVersion,
		p.DataProducerContentDigest, p.DataProducerFingerprint,
	)
	if err != nil {
		return fmt.Errorf("upsert replica: %w", err)
	}
	return nil
}

// RecordReplicaCrash updates only crash diagnostics and status, preserving the
// replica's placement and identity metadata. It inserts a minimal row when a
// crash is observed before the normal replica upsert reached the database.
//
// A row already ruled lost is left untouched: the worker-down sweep writes the
// loss verdict without the app lease, so a crash report from a restart attempt
// that was already in flight can arrive after it. The loss is the later,
// authoritative fact - the worker is gone - and pulling the row back to
// crashed would misattribute a placement casualty to the app.
func (s *Store) RecordReplicaCrash(p UpsertReplicaParams) error {
	return s.recordReplicaCrash(p, false)
}

// RecordReplicaCrashFromLost records the failure of a restart that was
// launched FROM a lost row, overwriting the lost state by design: the
// re-placement onto a healthy tier failed, which is an app fault with real
// diagnostics. Safe against the sweep because the caller holds the app lease
// and MarkReplicaLostIfOwnedBy no-ops on rows already lost. When the row still
// carries the original lost placement, its identity (worker_id, endpoint, pid,
// port) is cleared in the same write so the crashed row cannot pin the
// reaped-worker record; a row the restart already re-pointed at its
// replacement keeps that identity, because it may name a live runtime whose
// persisted PID fences off duplicate starts.
func (s *Store) RecordReplicaCrashFromLost(p UpsertReplicaParams) error {
	return s.recordReplicaCrash(p, true)
}

func (s *Store) recordReplicaCrash(p UpsertReplicaParams, overwriteLost bool) error {
	if p.Reason == "" {
		p.Reason = "replica process exited unexpectedly"
	}
	if p.ExitObservedAt.IsZero() {
		p.ExitObservedAt = time.Now().UTC()
	}
	statusGuard := ` AND status <> '` + ReplicaStatusLost + `'`
	detach := ``
	if overwriteLost {
		statusGuard = ""
		// A row still in the lost state names the dead worker's placement, and
		// this crash happened attempting a NEW placement, so the stale identity is
		// cleared: a crashed row that keeps the dead worker's id pins that
		// worker's record forever (the stale-worker reap refuses to delete a
		// worker with running or crashed replicas, and the worker-down sweep
		// fires only once per death, so nothing would ever re-rule the row lost).
		// The detach is conditional on the pre-update status because a restart
		// that persisted its replacement as starting (ReplicaStarted) and then
		// failed on health or registration may have left that runtime alive under
		// unconfirmed cleanup; its persisted identity is the fence that stops a
		// later start from launching a duplicate beside it, so it must survive
		// the crash write. SET expressions evaluate against the original row, so
		// every CASE sees the status this UPDATE is about to overwrite.
		lost := `'` + ReplicaStatusLost + `'`
		detach = `,
		       worker_id = CASE WHEN status = ` + lost + ` THEN '' ELSE worker_id END,
		       endpoint_url = CASE WHEN status = ` + lost + ` THEN '' ELSE endpoint_url END,
		       pid = CASE WHEN status = ` + lost + ` THEN NULL ELSE pid END,
		       port = CASE WHEN status = ` + lost + ` THEN NULL ELSE port END`
	}
	res, err := s.db.Exec(`
		UPDATE replicas
		   SET status = 'crashed', exit_code = ?, exit_signal = ?, exit_reason = ?,
		       exit_observed_at = ?, exit_oom_killed = ?, exit_run_id = ?,
		       restart_count = restart_count + 1, updated_at = `+s.d.nowEpoch()+detach+`
		 WHERE app_id = ? AND idx = ?`+statusGuard, p.ExitCode, p.Signal, p.Reason,
		p.ExitObservedAt.Unix(), boolToInt(p.ExitOOMKilled), p.ExitRunID, p.AppID, p.Index)
	if err != nil {
		return fmt.Errorf("record replica crash: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	// Zero rows means either the row does not exist yet or the guard skipped a
	// lost row. Only the first case falls through to the insert: upserting over
	// a lost row would clobber the very state the guard preserved.
	var existing int
	err = s.db.QueryRow(`SELECT 1 FROM replicas WHERE app_id = ? AND idx = ?`,
		p.AppID, p.Index).Scan(&existing)
	switch {
	case err == sql.ErrNoRows:
		p.Status = "crashed"
		return s.UpsertReplica(p)
	case err != nil:
		return fmt.Errorf("record replica crash: check row: %w", err)
	default:
		return nil
	}
}

// ReplicaRuntimeIdentity is the runtime identity a replica row carried when
// a caller captured it: every column a replacement placement rewrites. A
// zero Port or DeploymentID stands for a NULL column.
type ReplicaRuntimeIdentity struct {
	PID          int
	Port         int
	EndpointURL  string
	WorkerID     string
	DeploymentID int64
}

// MarkReplicaCrashedClearingIdentityIfCurrent atomically marks a replica
// crashed and clears its runtime identity (pid, port, endpoint, worker), but
// only when the row still carries exactly the identity in expect. This is
// how a confirmed-stop retry (the watcher's pending-stop queue) durably
// records an exit it finally proved: recovery adopted the row without being
// able to confirm the old process had stopped, so a fast restart may already
// have written a replacement into the same row by the time the retry
// succeeds. The guard makes the write a no-op in that case instead of
// crash-marking a placement the retry never meant to touch. PID alone cannot
// tell them apart: container and remote runtimes persist pid 0 for every
// placement, so the endpoint, worker and deployment are compared too. Zero
// rows affected (ok=false) means the row already moved on; the caller treats
// it as an obsolete queue entry, not an error.
func (s *Store) MarkReplicaCrashedClearingIdentityIfCurrent(p UpsertReplicaParams, expect ReplicaRuntimeIdentity) (bool, error) {
	if p.Reason == "" {
		p.Reason = "replica process exited unexpectedly"
	}
	if p.ExitObservedAt.IsZero() {
		p.ExitObservedAt = time.Now().UTC()
	}
	res, err := s.db.Exec(`
		UPDATE replicas
		   SET status = 'crashed', exit_code = ?, exit_signal = ?, exit_reason = ?,
		       exit_observed_at = ?, exit_oom_killed = ?, exit_run_id = ?,
		       restart_count = restart_count + 1, updated_at = `+s.d.nowEpoch()+`,
		       pid = NULL, port = NULL, endpoint_url = '', worker_id = ''
		 WHERE app_id = ? AND idx = ? AND pid = ?
		   AND COALESCE(port, 0) = ? AND endpoint_url = ? AND worker_id = ?
		   AND COALESCE(deployment_id, 0) = ?`,
		p.ExitCode, p.Signal, p.Reason, p.ExitObservedAt.Unix(), boolToInt(p.ExitOOMKilled),
		p.ExitRunID, p.AppID, p.Index, expect.PID,
		expect.Port, expect.EndpointURL, expect.WorkerID, expect.DeploymentID)
	if err != nil {
		return false, fmt.Errorf("mark replica crashed clearing identity: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark replica crashed clearing identity: %w", err)
	}
	return n > 0, nil
}

// ListReplicas returns all replicas for the given app, ordered by index.
// Returns an empty (non-nil) slice when no replicas exist.
func (s *Store) ListReplicas(appID int64) ([]*Replica, error) {
	rows, err := s.db.Query(`
		SELECT app_id, idx, pid, port, status, provider, tier,
		       endpoint_url, worker_id, app_version, desired_state,
		       deployment_id, updated_at, exit_code, exit_signal, exit_reason,
		       restart_count, exit_observed_at, exit_oom_killed, exit_run_id,
		       data_generation, activation_id, startup_peak_rss_bytes,
		       data_producer_deployment_id, data_producer_app_version,
		       data_producer_content_digest, data_producer_fingerprint
		FROM replicas WHERE app_id = ? ORDER BY idx`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Replica{}
	for rows.Next() {
		var r Replica
		var updatedAt int64
		var exitObservedAt *int64
		var exitOOMKilled int
		if err := rows.Scan(&r.AppID, &r.Index, &r.PID, &r.Port, &r.Status,
			&r.Provider, &r.Tier, &r.EndpointURL, &r.WorkerID, &r.AppVersion,
			&r.DesiredState, &r.DeploymentID, &updatedAt, &r.ExitCode, &r.Signal,
			&r.Reason, &r.RestartCount, &exitObservedAt, &exitOOMKilled, &r.ExitRunID,
			&r.DataGeneration, &r.ActivationID, &r.StartupPeakRSSBytes,
			&r.DataProducerDeploymentID, &r.DataProducerAppVersion,
			&r.DataProducerContentDigest, &r.DataProducerFingerprint); err != nil {
			return nil, err
		}
		r.UpdatedAt = time.Unix(updatedAt, 0)
		populateReplicaLastExit(&r, exitObservedAt, exitOOMKilled)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ListReplicasForApps returns the replicas for many apps in one query, grouped
// by app ID and ordered by index within each app - the batch form of
// ListReplicas for the metrics endpoint. Apps with no replicas are simply
// absent from the map.
func (s *Store) ListReplicasForApps(appIDs []int64) (map[int64][]*Replica, error) {
	ph, args := inPlaceholders(appIDs)
	if ph == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT app_id, idx, pid, port, status, provider, tier,
		       endpoint_url, worker_id, app_version, desired_state,
		       deployment_id, updated_at, exit_code, exit_signal, exit_reason,
		       restart_count, exit_observed_at, exit_oom_killed, exit_run_id,
		       data_generation, activation_id, startup_peak_rss_bytes,
		       data_producer_deployment_id, data_producer_app_version,
		       data_producer_content_digest, data_producer_fingerprint
		FROM replicas WHERE app_id IN (`+ph+`) ORDER BY app_id, idx`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]*Replica, len(appIDs))
	for rows.Next() {
		var r Replica
		var updatedAt int64
		var exitObservedAt *int64
		var exitOOMKilled int
		if err := rows.Scan(&r.AppID, &r.Index, &r.PID, &r.Port, &r.Status,
			&r.Provider, &r.Tier, &r.EndpointURL, &r.WorkerID, &r.AppVersion,
			&r.DesiredState, &r.DeploymentID, &updatedAt, &r.ExitCode, &r.Signal,
			&r.Reason, &r.RestartCount, &exitObservedAt, &exitOOMKilled, &r.ExitRunID,
			&r.DataGeneration, &r.ActivationID, &r.StartupPeakRSSBytes,
			&r.DataProducerDeploymentID, &r.DataProducerAppVersion,
			&r.DataProducerContentDigest, &r.DataProducerFingerprint); err != nil {
			return nil, err
		}
		r.UpdatedAt = time.Unix(updatedAt, 0)
		populateReplicaLastExit(&r, exitObservedAt, exitOOMKilled)
		out[r.AppID] = append(out[r.AppID], &r)
	}
	return out, rows.Err()
}

func populateReplicaLastExit(r *Replica, observedAt *int64, oomKilled int) {
	if observedAt != nil {
		t := time.Unix(*observedAt, 0).UTC()
		r.ExitObservedAt = &t
	}
	r.ExitOOMKilled = oomKilled != 0
	r.ExitSignal = r.Signal
	r.ExitReason = r.Reason
	r.CrashCount = r.RestartCount
	if r.ExitObservedAt == nil && r.ExitCode == nil && r.Signal == "" && r.Reason == "" && r.RestartCount == 0 {
		return
	}
	r.LastExit = &ReplicaExit{
		Replica: r.Index, ObservedAt: r.ExitObservedAt, RunID: r.ExitRunID, ExitCode: r.ExitCode,
		Signal: r.Signal, Reason: r.Reason, OOMKilled: r.ExitOOMKilled,
		CrashCount: r.RestartCount,
	}
}

// SuspendedReplica identifies one suspended replica with the app slug needed to
// stop it. Used by the warm-wake GC to evict the oldest suspended replicas when
// the configured cap is exceeded.
type SuspendedReplica struct {
	Slug      string
	AppID     int64
	Index     int
	UpdatedAt time.Time
}

// ListSuspendedReplicas returns every replica whose status is 'suspended',
// joined to the parent app for its slug, ordered oldest-first by updated_at so
// the GC evicts the longest-suspended replicas first.
func (s *Store) ListSuspendedReplicas() ([]SuspendedReplica, error) {
	rows, err := s.db.Query(`
		SELECT a.slug, r.app_id, r.idx, r.updated_at
		FROM replicas r
		JOIN apps a ON a.id = r.app_id
		WHERE r.status = 'suspended'
		ORDER BY r.updated_at ASC, a.slug, r.idx`)
	if err != nil {
		return nil, fmt.Errorf("list suspended replicas: %w", err)
	}
	defer rows.Close()
	var out []SuspendedReplica
	for rows.Next() {
		var sr SuspendedReplica
		var updatedAt int64
		if err := rows.Scan(&sr.Slug, &sr.AppID, &sr.Index, &updatedAt); err != nil {
			return nil, err
		}
		sr.UpdatedAt = time.Unix(updatedAt, 0)
		out = append(out, sr)
	}
	return out, rows.Err()
}

// RoutableReplica pairs a Replica row with the app slug it belongs to, plus
// the app-level values the pool syncer needs to configure the pool without a
// separate per-app lookup.
type RoutableReplica struct {
	Slug                  string
	AppMaxSessionsPerRepl int     // apps.max_sessions_per_replica
	AppRenderSeconds      float64 // apps.render_seconds (0 = pacing off)
	AppIdentityHeaders    *bool   // apps.identity_headers (nil = inherit global)
	Replica               *Replica
}

// ListRoutableReplicas returns every replica whose status is 'running' or
// 'draining' and whose deployment, if recorded, has committed. A stop-first
// worker can be healthy before its deployment is published to the cluster.
// The result spans compatible apps regardless of the parent's own status, so a
// degraded app (the watcher marks apps degraded when a replica crashes) with
// surviving running replicas stays routable. Ordered by app slug then replica
// index.
func (s *Store) ListRoutableReplicas() ([]RoutableReplica, error) {
	rows, err := s.db.Query(`
		SELECT a.slug, a.max_sessions_per_replica, a.render_seconds, a.identity_headers,
		       r.app_id, r.idx, r.pid, r.port, r.status, r.provider, r.tier,
		       r.endpoint_url, r.worker_id, r.app_version, r.desired_state,
		       r.deployment_id, r.updated_at
		FROM replicas r
		JOIN apps a ON a.id = r.app_id
		WHERE r.status IN ('running', 'draining')
		  AND (r.deployment_id IS NULL OR EXISTS (
		      SELECT 1 FROM deployments d
		      WHERE d.id = r.deployment_id AND d.app_id = r.app_id AND d.status = 'succeeded'
		  ))
		  AND NOT EXISTS (SELECT 1 FROM apps WHERE id = r.app_id AND (` + appCompatibilityFailuresSQL + `))
		ORDER BY a.slug, r.idx`)
	if err != nil {
		return nil, fmt.Errorf("list routable replicas: %w", err)
	}
	defer rows.Close()
	var out []RoutableReplica
	for rows.Next() {
		var slug string
		var maxSess int
		var renderSeconds float64
		var identityHeaders *bool
		var r Replica
		var updatedAt int64
		if err := rows.Scan(&slug, &maxSess, &renderSeconds, &identityHeaders,
			&r.AppID, &r.Index, &r.PID, &r.Port, &r.Status,
			&r.Provider, &r.Tier, &r.EndpointURL, &r.WorkerID, &r.AppVersion,
			&r.DesiredState, &r.DeploymentID, &updatedAt); err != nil {
			return nil, fmt.Errorf("list routable replicas scan: %w", err)
		}
		r.UpdatedAt = time.Unix(updatedAt, 0)
		out = append(out, RoutableReplica{Slug: slug, AppMaxSessionsPerRepl: maxSess, AppRenderSeconds: renderSeconds, AppIdentityHeaders: identityHeaders, Replica: &r})
	}
	if out == nil {
		out = []RoutableReplica{}
	}
	return out, rows.Err()
}

// AppHasRunningReplica reports whether the app identified by slug has at
// least one replica row with status='running'. Used by the clustered
// app-readiness probe so all instances answer consistently from the DB instead
// of relying on a locally-observed WebSocket handshake.
func (s *Store) AppHasRunningReplica(slug string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM replicas r
			JOIN apps a ON a.id = r.app_id
			WHERE a.slug = ? AND r.status = 'running'
		)`, slug).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("app has running replica: %w", err)
	}
	return exists, nil
}

// DeleteReplica removes the replica at the given index for an app.
func (s *Store) DeleteReplica(appID int64, index int) error {
	_, err := s.db.Exec(`DELETE FROM replicas WHERE app_id = ? AND idx = ?`, appID, index)
	if err != nil {
		return fmt.Errorf("delete replica: %w", err)
	}
	return nil
}

// ErrScaleUpUncertain means a worker may have joined the pool. Preserve its
// identity and process until the committed state can be checked.
var ErrScaleUpUncertain = errors.New("scale-up commit outcome unknown")

// CommitScaleUp publishes the staged worker. Autoscale supplies placement to
// commit the larger pool in the same transaction. A manual resize passes nil
// because its target is already durable and can span several worker starts.
func (s *Store) CommitScaleUp(slot *Replica, placement *string) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE replicas SET status = 'running', desired_state = 'running',
		startup_peak_rss_bytes = ?, updated_at = `+s.d.nowEpoch()+`
		WHERE `+scaleSlot+` AND activation_id IS NULL AND status = 'starting' AND desired_state = ?`,
		slot.StartupPeakRSSBytes, slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL, slot.WorkerID, ReplicaDesiredGrowing)
	if err != nil {
		return fmt.Errorf("publish replica: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("check replica publication: %w", err)
	} else if n != 1 {
		return errors.New("scale-up replica changed")
	}
	if placement != nil {
		res, err = tx.Exec(`UPDATE apps SET replicas = ?, replica_placement = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND replicas = ?`, slot.Index+1, *placement, slot.AppID, slot.Index)
		if err != nil {
			return fmt.Errorf("persist scale-up: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("check pool resize: %w", err)
		} else if n != 1 {
			return errors.New("scale-up pool size changed")
		}
	}
	if err := tx.Commit(); err != nil {
		// A lost acknowledgement can follow a successful commit. Only roll
		// back a worker whose original start record is still pending.
		var desired string
		query := `SELECT desired_state FROM replicas WHERE ` + scaleSlot
		if s.IsPostgres() {
			// Wait for an in-flight commit rather than reading the older row.
			query += " FOR UPDATE"
		}
		readErr := s.db.QueryRow(query,
			slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL, slot.WorkerID).Scan(&desired)
		switch desired {
		case "running":
			return nil
		case ReplicaDesiredGrowing:
			return err
		default:
			return errors.Join(ErrScaleUpUncertain, err, readErr)
		}
	}
	return nil
}

// DiscardScaleUp forgets a confirmed stop only if the uncommitted worker
// still owns the slot. A published or replaced worker must survive cleanup.
func (s *Store) DiscardScaleUp(slot *Replica) error {
	return checkResizeCleanup(s.db.Exec(`DELETE FROM replicas WHERE `+scaleSlot+` AND activation_id IS NULL AND desired_state = ?`,
		slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL, slot.WorkerID, ReplicaDesiredGrowing))
}

// DiscardDrain checks the saved target as well as the worker identity. A
// reversal can require a replacement at this index once the old worker exits.
func (s *Store) DiscardDrain(slot *Replica, target int) error {
	return checkResizeCleanup(s.db.Exec(`DELETE FROM replicas WHERE `+scaleSlot+`
		AND desired_state = 'draining' AND activation_id IS NOT DISTINCT FROM ?
		AND EXISTS (SELECT 1 FROM apps WHERE id = replicas.app_id AND replicas = ?)`,
		slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL, slot.WorkerID, slot.ActivationID, target))
}

func checkResizeCleanup(res sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("discard resize replica: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("check resize cleanup: %w", err)
	} else if n != 1 {
		return errors.New("resize replica or target changed during cleanup")
	}
	return nil
}

// CommitScaleDown removes a stopped trailing slot and shrinks its configured
// pool together. The caller holds the app operation lock through the stop.
func (s *Store) CommitScaleDown(slot *Replica, placement string) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM replicas WHERE `+scaleSlot,
		slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL, slot.WorkerID)
	if err != nil {
		return fmt.Errorf("delete replica: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("check replica deletion: %w", err)
	} else if n != 1 {
		return errors.New("scale-down replica changed")
	}
	res, err = tx.Exec(`UPDATE apps SET replicas = ?, replica_placement = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND replicas = ?`, slot.Index, placement, slot.AppID, slot.Index+1)
	if err != nil {
		return fmt.Errorf("persist scale-down: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("check pool resize: %w", err)
	} else if n != 1 {
		return errors.New("scale-down pool size changed")
	}
	return tx.Commit()
}

// A slot index can be reused. Neither cleanup nor recovery may touch a
// replacement that acquired a different deployment or runtime identity.
const scaleSlot = `app_id = ? AND idx = ? AND deployment_id IS NOT DISTINCT FROM ?
	AND pid IS NOT DISTINCT FROM ? AND port IS NOT DISTINCT FROM ?
	AND endpoint_url = ? AND worker_id = ?`

// RecordFailedScaleDown keeps the slot available for lifecycle recovery
// without advertising the stopped worker or waking a parked replica.
// A late retry is a no-op if the slot has been removed or replaced.
func (s *Store) RecordFailedScaleDown(ctx context.Context, slot *Replica, desired string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE replicas SET status = 'stopped', desired_state = ?,
		pid = NULL, port = NULL, endpoint_url = '', worker_id = '', updated_at = `+s.d.nowEpoch()+`
		WHERE `+scaleSlot+` AND status = ? AND desired_state IN ('draining', ?)`,
		desired, slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port,
		slot.EndpointURL, slot.WorkerID, slot.Status, slot.DesiredState)
	return err
}

// EvictSuspendedReplica releases the stopped runtime's identity. A parked
// worker remains eligible for a cold start. Keep its original parking time
// because the watcher compares that timestamp with incoming traffic.
func (s *Store) EvictSuspendedReplica(slot *Replica) error {
	_, err := s.db.Exec(`UPDATE replicas SET status = 'stopped',
		desired_state = CASE WHEN desired_state = 'warm' THEN 'warm' ELSE 'stopped' END,
		pid = NULL, port = NULL, endpoint_url = '', worker_id = ''
		WHERE `+scaleSlot+` AND status = 'suspended' AND desired_state = ?
		AND activation_id IS NOT DISTINCT FROM ?`,
		slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL,
		slot.WorkerID, slot.DesiredState, slot.ActivationID)
	return err
}

// BeginReplicaDrain publishes intent to every router before the worker stops.
// A stale snapshot must not drain a replacement or reverse a newer pool size.
func (s *Store) BeginReplicaDrain(slot *Replica, target int) error {
	return s.changeReplicaDrain(slot, target, "desired_state = 'draining'")
}

// ParkReplica commits the drain only if the original worker still owns the
// slot. Keep its identity and deployment metadata for thaw and recovery.
func (s *Store) ParkReplica(slot *Replica, target int, frozen bool) error {
	if slot.Index >= target || slot.Status != ReplicaStatusRunning || slot.DesiredState != "draining" {
		return errors.New("not an in-pool drain")
	}
	status := "stopped"
	if frozen {
		status = ReplicaStatusSuspended
	}
	return s.changeReplicaDrain(slot, target, "desired_state = 'warm', status = ?, updated_at = "+s.d.nowEpoch(), status)
}

// RecoverReplicaDrain restores an interrupted drain inside the saved pool.
// Only a confirmed exit releases the runtime identity for replacement.
func (s *Store) RecoverReplicaDrain(slot *Replica, target int, stopped bool, endpoint string) error {
	if slot.Index >= target || slot.Status != ReplicaStatusRunning || slot.DesiredState != "draining" {
		return errors.New("not an interrupted in-pool drain")
	}
	if stopped {
		return s.changeReplicaDrain(slot, target, "desired_state = 'running', status = 'stopped', pid = NULL, port = NULL, endpoint_url = '', worker_id = '', updated_at = "+s.d.nowEpoch())
	}
	return s.changeReplicaDrain(slot, target, "desired_state = 'running', endpoint_url = ?", endpoint)
}

func (s *Store) changeReplicaDrain(slot *Replica, target int, set string, args ...any) error {
	args = append(args, slot.AppID, slot.Index, slot.DeploymentID, slot.PID, slot.Port, slot.EndpointURL, slot.WorkerID,
		slot.ActivationID, slot.Status, slot.DesiredState, target)
	res, err := s.db.Exec(`UPDATE replicas SET `+set+` WHERE `+scaleSlot+`
		AND activation_id IS NOT DISTINCT FROM ? AND status = ? AND desired_state = ?
		AND EXISTS (SELECT 1 FROM apps WHERE id = replicas.app_id AND replicas = ?)`, args...)
	if err != nil {
		return fmt.Errorf("update replica drain: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("check replica drain: %w", err)
	} else if n != 1 {
		return errors.New("replica or target changed during drain")
	}
	return nil
}

// SetReplicaDesiredState updates the desired state of a single slot.
func (s *Store) SetReplicaDesiredState(appID int64, idx int, state string) error {
	_, err := s.db.Exec(
		`UPDATE replicas SET desired_state = ? WHERE app_id = ? AND idx = ?`,
		state, appID, idx,
	)
	if err != nil {
		return fmt.Errorf("set replica desired state: %w", err)
	}
	return nil
}

// UpdateAppReplicas sets the target replica count for an app.
func (s *Store) UpdateAppReplicas(appID int64, n int) error {
	res, err := s.db.Exec(
		`UPDATE apps SET replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		n, appID,
	)
	if err != nil {
		return fmt.Errorf("update replicas: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateAppMinWarmReplicas sets the pre-warming floor for the app. The watcher
// never hibernates more replicas than (apps.replicas - min_warm_replicas).
func (s *Store) UpdateAppMinWarmReplicas(appID int64, n int) error {
	res, err := s.db.Exec(
		`UPDATE apps SET min_warm_replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		n, appID,
	)
	if err != nil {
		return fmt.Errorf("update min_warm_replicas: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateAppEphemeralDataAck records (or clears) the operator's explicit
// acknowledgement that this app's data may be ephemeral, task-local storage.
// It is the escape hatch consulted by the durable-data guard.
func (s *Store) UpdateAppEphemeralDataAck(appID int64, ack bool) error {
	return updateAppEphemeralDataAck(s.db, appID, ack)
}

func updateAppEphemeralDataAck(q sqlExecer, appID int64, ack bool) error {
	res, err := q.Exec(
		`UPDATE apps SET ephemeral_data_ack = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		boolToInt(ack), appID,
	)
	if err != nil {
		return fmt.Errorf("update ephemeral_data_ack: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppPlacement persists the per-app replica placement JSON and the resolved
// total replica count in one update. placementJSON is "" to clear placement
// (all replicas on the default tier). total is the authoritative replica count.
func (s *Store) SetAppPlacement(appID int64, placementJSON string, total int) error {
	res, err := s.db.Exec(
		`UPDATE apps SET replica_placement = ?, replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		placementJSON, total, appID,
	)
	if err != nil {
		return fmt.Errorf("set placement: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppAutoscaleParams carries the per-app autoscale settings written in one
// update. When Enabled is false the bounds and target are still persisted so a
// re-enable can restore the operator's last choice without re-entering them.
type SetAppAutoscaleParams struct {
	AppID       int64
	Enabled     bool
	MinReplicas int
	MaxReplicas int
	Target      float64
}

// SetAppAutoscale persists an app's autoscale configuration. Validation of the
// bounds and target (min >= 1, max <= runtime ceiling, min <= max, target in
// (0,1]) is the API layer's responsibility; this only writes the values.
func (s *Store) SetAppAutoscale(p SetAppAutoscaleParams) error {
	return setAppAutoscale(s.db, p)
}

func setAppAutoscale(q sqlExecer, p SetAppAutoscaleParams) error {
	res, err := q.Exec(
		`UPDATE apps SET autoscale_enabled = ?, autoscale_min_replicas = ?,
		        autoscale_max_replicas = ?, autoscale_target = ?,
		        updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		boolToInt(p.Enabled), p.MinReplicas, p.MaxReplicas, p.Target, p.AppID,
	)
	if err != nil {
		return fmt.Errorf("set autoscale: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAppRenderSeconds sets the per-app render cost used to size the admission
// pacer. A value of 0 disables pacing for the app.
func (s *Store) SetAppRenderSeconds(id int64, seconds float64) error {
	res, err := s.db.Exec(
		`UPDATE apps SET render_seconds = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		seconds, id,
	)
	if err != nil {
		return fmt.Errorf("set render seconds: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// ApplyAppManifestSettingsParams carries the subset of [app] manifest fields
// to apply. Callers set the Set* booleans to true for each field they want
// written; absent fields are left untouched.
type ApplyAppManifestSettingsParams struct {
	// PendingDeploymentID binds a stop-first settings write to its pending
	// deployment. Recovery must not activate prior consumers after a crash.
	PendingDeploymentID int64

	AppID int64
	Slug  string

	SetHibernate     bool
	HibernateMinutes *int // nil = NULL (reset to default); non-nil = explicit value

	SetReplicas      bool
	Replicas         int
	PreviousReplicas int // for shrink: delete replicas where idx >= Replicas

	SetMaxSessionsPerReplica bool
	MaxSessionsPerReplica    int

	SetAvailability bool
	Availability    string

	SetRenderSeconds bool
	RenderSeconds    float64

	// SetIdentityHeaders is true on every manifest apply (the field
	// reconciles unconditionally: key removed => NULL => inherit global).
	SetIdentityHeaders bool
	IdentityHeaders    *bool

	// Usage identity reconciles unconditionally for a bundle manifest: removing
	// the key restores NULL (inherit hub policy).
	SetUsageIdentityMode bool
	UsageIdentityMode    *string

	SetMinWarmReplicas bool
	MinWarmReplicas    int

	// Resource limits reconcile like replicas (declared-only). The value is a
	// *int so a non-nil pointer (including 0 = explicit unlimited) writes the
	// column and a nil pointer with Set*=true clears it to NULL — the latter is
	// how the failed-deploy revert restores a pre-manifest inherit state.
	SetMemoryLimitMB bool
	MemoryLimitMB    *int

	SetCPUQuotaPercent bool
	CPUQuotaPercent    *int

	// Autoscale reconciles atomically: SetAutoscale=true writes all four
	// autoscale_* columns in one UPDATE (the manifest block is the complete
	// policy, mirroring SetAppAutoscale). SetAutoscale=false leaves the stored
	// policy - including anything set via `apps set --autoscale` - untouched.
	SetAutoscale         bool
	AutoscaleEnabled     bool
	AutoscaleMinReplicas int
	AutoscaleMaxReplicas int
	AutoscaleTarget      float64

	SetWorkerIsolation           bool
	WorkerIsolation              string
	SetWorkerGroupedSize         bool
	WorkerGroupedSize            int
	SetWorkerMaxWorkers          bool
	WorkerMaxWorkers             int
	SetWorkerWarmSpares          bool
	WorkerWarmSpares             int
	SetWorkerMaxSessionLifetime  bool
	WorkerMaxSessionLifetimeSecs int

	// SetIconEmoji / IconEmoji reconcile apps.icon_emoji inside this
	// transaction. The deploy-failure revert must leave SetIconEmoji false: the
	// icon governs nothing about how the restored pool runs, and writing it
	// back would stomp an icon changed during the deploy window (the icon
	// handlers do not take the deploy lock).
	SetIconEmoji bool
	IconEmoji    string

	// SetName / SetDescription reconcile the display metadata. They follow the
	// icon's revert rule for the same reason: a name governs nothing about how
	// the restored pool runs, and the rename handlers do not take the deploy
	// lock, so writing it back on failure would stomp a rename made during the
	// deploy window. Name is validated non-empty upstream (appmetaspec);
	// Description accepts "" as the clear.
	SetName        bool
	Name           string
	SetDescription bool
	Description    string

	SetProjectSlug bool
	ProjectSlug    string
}

// ApplyAppManifestSettings commits the selected settings, replica pruning
// and project creation together. It reports whether it created a project.
// Callers must stop consumers before pruning their replica identities.
func (s *Store) ApplyAppManifestSettings(p ApplyAppManifestSettingsParams) (bool, error) {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if p.SetHibernate {
		if _, err := tx.Exec(
			`UPDATE apps SET hibernate_timeout_minutes = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`,
			p.HibernateMinutes, p.Slug,
		); err != nil {
			return false, fmt.Errorf("update hibernate: %w", err)
		}
	}

	// Written before the replicas block so a CHECK violation there rolls this
	// back. Moving it below that block makes TestManifestIconPhaseAAtomic pass
	// without proving anything: the emoji would never be written at all.
	if p.SetIconEmoji {
		if _, err := tx.Exec(
			`UPDATE apps SET icon_emoji = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.IconEmoji, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update icon_emoji: %w", err)
		}
	}

	// Display metadata sits with the icon, above the replicas block, so a CHECK
	// violation there rolls these back too.
	if p.SetName {
		if _, err := tx.Exec(
			`UPDATE apps SET name = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.Name, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update name: %w", err)
		}
	}

	if p.SetDescription {
		if _, err := tx.Exec(
			`UPDATE apps SET description = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.Description, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update description: %w", err)
		}
	}

	if p.SetProjectSlug {
		if _, err := tx.Exec(`UPDATE apps SET project_slug = ?, updated_at = `+s.d.now()+` WHERE slug = ?`, p.ProjectSlug, p.Slug); err != nil {
			return false, fmt.Errorf("apply app manifest settings: %w", err)
		}
	}

	if p.SetReplicas {
		if p.Replicas < p.PreviousReplicas {
			if _, err := tx.Exec(
				`DELETE FROM replicas WHERE app_id = ? AND idx >= ?`,
				p.AppID, p.Replicas,
			); err != nil {
				return false, fmt.Errorf("prune replicas: %w", err)
			}
		}
		if _, err := tx.Exec(
			`UPDATE apps SET replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.Replicas, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update replicas: %w", err)
		}
	}

	if p.SetMaxSessionsPerReplica {
		if _, err := tx.Exec(
			`UPDATE apps SET max_sessions_per_replica = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.MaxSessionsPerReplica, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update max_sessions_per_replica: %w", err)
		}
	}

	if p.SetAvailability {
		if p.Availability != "inherit" && p.Availability != "off" && p.Availability != "public" {
			return false, fmt.Errorf("availability must be inherit, off or public")
		}
		if _, err := tx.Exec(`UPDATE apps SET availability = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, p.Availability, p.AppID); err != nil {
			return false, fmt.Errorf("update availability: %w", err)
		}
	}
	if p.SetRenderSeconds {
		if _, err := tx.Exec(
			`UPDATE apps SET render_seconds = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.RenderSeconds, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update render_seconds: %w", err)
		}
	}
	if p.SetIdentityHeaders {
		if _, err := tx.Exec(
			`UPDATE apps SET identity_headers = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.IdentityHeaders, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update identity_headers: %w", err)
		}
	}
	if p.SetUsageIdentityMode {
		if _, err := tx.Exec(
			`UPDATE apps SET usage_identity_mode = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.UsageIdentityMode, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update usage_identity_mode: %w", err)
		}
		if _, err := tx.Exec(`UPDATE usage_policy SET generation = generation + 1,
			updated_at = CURRENT_TIMESTAMP WHERE singleton_id = 1`); err != nil {
			return false, fmt.Errorf("advance usage policy generation: %w", err)
		}
	}
	if p.SetMinWarmReplicas {
		if _, err := tx.Exec(
			`UPDATE apps SET min_warm_replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.MinWarmReplicas, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update min_warm_replicas: %w", err)
		}
	}

	if p.SetMemoryLimitMB {
		if _, err := tx.Exec(
			`UPDATE apps SET memory_limit_mb = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.MemoryLimitMB, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update memory_limit_mb: %w", err)
		}
	}

	if p.SetCPUQuotaPercent {
		if _, err := tx.Exec(
			`UPDATE apps SET cpu_quota_percent = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.CPUQuotaPercent, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update cpu_quota_percent: %w", err)
		}
	}

	if p.SetAutoscale {
		if _, err := tx.Exec(
			`UPDATE apps SET autoscale_enabled = ?, autoscale_min_replicas = ?,
			        autoscale_max_replicas = ?, autoscale_target = ?,
			        updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			boolToInt(p.AutoscaleEnabled), p.AutoscaleMinReplicas, p.AutoscaleMaxReplicas, p.AutoscaleTarget, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update autoscale: %w", err)
		}
	}

	if p.SetWorkerIsolation {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_isolation = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerIsolation, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update worker_isolation: %w", err)
		}
	}
	if p.SetWorkerGroupedSize {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_grouped_size = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerGroupedSize, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update worker_grouped_size: %w", err)
		}
	}
	if p.SetWorkerMaxWorkers {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_max_workers = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerMaxWorkers, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update worker_max_workers: %w", err)
		}
	}
	if p.SetWorkerWarmSpares {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_warm_spares = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerWarmSpares, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update worker_warm_spares: %w", err)
		}
	}
	if p.SetWorkerMaxSessionLifetime {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_max_session_lifetime_secs = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerMaxSessionLifetimeSecs, p.AppID,
		); err != nil {
			return false, fmt.Errorf("update worker_max_session_lifetime_secs: %w", err)
		}
	}

	var created bool
	if p.SetProjectSlug && p.ProjectSlug != "" {
		created, err = upsertProject(tx, Project{Slug: p.ProjectSlug})
		if err != nil {
			return false, err
		}
	}
	if p.PendingDeploymentID != 0 {
		res, err := tx.Exec(`UPDATE deployments SET settings_repair_required=1 WHERE id=? AND app_id=? AND status='pending'`, p.PendingDeploymentID, p.AppID)
		if err != nil {
			return false, fmt.Errorf("record pending manifest settings: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return false, fmt.Errorf("deployment %d is not pending for app %d", p.PendingDeploymentID, p.AppID)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return created, nil
}

// ConfirmManifestSettingsRestored releases the repair requirement only after
// both the previous settings and the live usage policy have been restored.
func (s *Store) ConfirmManifestSettingsRestored(id int64) error {
	res, err := s.db.Exec(`UPDATE deployments SET settings_repair_required=0 WHERE id=? AND status='pending'`, id)
	if err != nil {
		return fmt.Errorf("confirm restored manifest settings: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("deployment %d is not pending", id)
	}
	return nil
}

// PatchAppSettingsParams carries the user-PATCHable app fields. Callers set
// each Set* flag for the fields they want written; absent fields are left
// untouched. Resource-limit and replica/max-session merges are resolved
// inside the transaction so the read and write cannot interleave with a
// concurrent writer.
type PatchAppSettingsParams struct {
	Slug string

	SetManagedBy         bool
	ManagedBy            *string
	SetDescription       bool
	Description          string
	SetIconEmoji         bool
	IconEmoji            string
	SetEphemeralDataAck  bool
	EphemeralDataAck     bool
	SetAutoscale         bool
	AutoscaleEnabled     bool
	AutoscaleMinReplicas int
	AutoscaleMaxReplicas int
	AutoscaleTarget      float64

	SetHibernate     bool
	HibernateMinutes *int // nil = NULL (reset to default)

	SetName bool
	Name    string

	SetProjectSlug bool
	ProjectSlug    string

	SetMemoryLimitMB bool
	MemoryLimitMB    *int // nil = NULL (inherit global)

	SetCPUQuotaPercent bool
	CPUQuotaPercent    *int // nil = NULL (inherit global)

	SetReplicas bool
	Replicas    int
	// PreserveReplicaRows leaves live trailing slots available for draining;
	// the runtime removes their rows only after confirming the processes stop.
	PreserveReplicaRows bool

	SetMaxSessions bool
	MaxSessions    int

	SetAvailability bool
	Availability    string

	SetRenderSeconds bool
	RenderSeconds    float64

	SetIdentityHeaders bool
	IdentityHeaders    *bool

	SetUsageIdentityMode bool
	UsageIdentityMode    *string

	SetMinWarmReplicas bool
	MinWarmReplicas    int

	SetWorkerIsolation           bool
	WorkerIsolation              string
	SetWorkerGroupedSize         bool
	WorkerGroupedSize            int
	SetWorkerMaxWorkers          bool
	WorkerMaxWorkers             int
	SetWorkerWarmSpares          bool
	WorkerWarmSpares             int
	SetWorkerMaxSessionLifetime  bool
	WorkerMaxSessionLifetimeSecs int

	// SetPlacement writes replica_placement and the replica count derived from
	// it. Placement "" clears placement and keeps the stored replica count (all
	// replicas on the default tier); otherwise PlacementTotal is the count.
	SetPlacement   bool
	Placement      string
	PlacementTotal int

	// ArmRedeploy asks for a settings redeploy to be owed when this write
	// changes the pool shape (replicas, placement, resource limits, or a
	// structural worker dial) of an app whose prior status is running or
	// degraded, or sets the replica count of a degraded app (a repair). The
	// seq advances in this transaction, so the settings and the owed redeploy
	// commit or roll back together. A change other than the replica count also
	// advances redeploy_full_seq, so the redeploy cycles the whole pool; a
	// replica-only seq resizes the live pool. Writers that restore settings for
	// a pool they manage themselves (the failed-deploy revert) leave it false.
	ArmRedeploy bool
	// RetryResourceUpdate arms a retry after a saved live update failed.
	RetryResourceUpdate bool
	// RetryResize reconciles the saved pool without rewriting any settings.
	RetryResize bool
}

// PatchAppSettingsResult carries the pre-write state read inside the
// PatchAppSettings transaction and what the write armed.
type PatchAppSettingsResult struct {
	PriorStatus    string
	PriorReplicas  int
	PriorMem       *int
	PriorCPU       *int
	ProjectCreated bool
	// PoolShapeChanged reports that the write changed replicas, placement,
	// a resource limit, or a structural worker dial.
	PoolShapeChanged bool
	// RetryResize requests reconciliation even if the configured size is unchanged.
	RetryResize bool
	// RedeploySeq is the settings-redeploy seq this write armed, 0 when it
	// armed none. The caller must launch that redeploy once it returns.
	RedeploySeq          int64
	PriorRedeployFullSeq int64
	PriorLastRedeploySeq int64
}

// PatchAppSettings applies any subset of the user-editable app settings in a
// single transaction, so a failure partway through (the project row a new
// project_slug names included) commits nothing. The prior values are read
// inside the same transaction, so change detection cannot race a concurrent
// writer. Returns ErrNotFound if no app has the slug.
func (s *Store) PatchAppSettings(p PatchAppSettingsParams) (PatchAppSettingsResult, error) {
	res, err := s.patchAppSettings(p)
	if err != nil {
		return PatchAppSettingsResult{}, err
	}
	return res, nil
}

func (s *Store) patchAppSettings(p PatchAppSettingsParams) (res PatchAppSettingsResult, err error) {
	// This transaction reads the current row before writing it. A deferred
	// SQLite transaction can deadlock during that read-to-write upgrade when
	// fleet apply PATCHes several apps concurrently: one writer advances the
	// WAL while the others still hold read snapshots, and those upgrades fail
	// immediately with SQLITE_BUSY_SNAPSHOT despite busy_timeout. beginWrite
	// takes BEGIN IMMEDIATE on SQLite, serializing writers before the read.
	// PostgreSQL ownership changes take the entitlement lock before any
	// app row lock, in the same order as entitlement policy writers.
	var lockKey int64
	if p.SetManagedBy {
		lockKey = entitlementMutationLockKey
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), lockKey)
	if err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var appID int64
	var curMem, curCPU sql.NullInt64
	var prior App
	query := `SELECT id, status, replicas, memory_limit_mb, cpu_quota_percent, replica_placement,
		        worker_isolation, worker_grouped_size, worker_max_workers, worker_max_session_lifetime_secs,
		        redeploy_full_seq, last_redeploy_seq
		   FROM apps WHERE slug = ?`
	// Wait for earlier writers before reading the values that a partial
	// update preserves. SQLite already holds the write lock.
	if s.IsPostgres() {
		query += " FOR UPDATE"
	}
	if err := tx.QueryRow(query, p.Slug).Scan(&appID, &res.PriorStatus, &res.PriorReplicas, &curMem, &curCPU, &prior.ReplicaPlacement,
		&prior.WorkerIsolation, &prior.WorkerGroupedSize, &prior.WorkerMaxWorkers, &prior.WorkerMaxSessionLifetimeSecs,
		&res.PriorRedeployFullSeq, &res.PriorLastRedeploySeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return res, ErrNotFound
		}
		return res, fmt.Errorf("load app: %w", err)
	}

	if p.SetHibernate {
		if _, err := tx.Exec(
			`UPDATE apps SET hibernate_timeout_minutes = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.HibernateMinutes, appID,
		); err != nil {
			return res, fmt.Errorf("update hibernate: %w", err)
		}
	}
	if p.SetName {
		if _, err := tx.Exec(
			`UPDATE apps SET name = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.Name, appID,
		); err != nil {
			return res, fmt.Errorf("update name: %w", err)
		}
	}
	if p.SetProjectSlug {
		if _, err := tx.Exec(
			`UPDATE apps SET project_slug = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.ProjectSlug, appID,
		); err != nil {
			return res, fmt.Errorf("update project_slug: %w", err)
		}
	}
	if p.SetMemoryLimitMB || p.SetCPUQuotaPercent {
		newMem := curMem // preserve the column not being updated
		if p.SetMemoryLimitMB {
			newMem = nullIntFromPtr(p.MemoryLimitMB)
		}
		newCPU := curCPU
		if p.SetCPUQuotaPercent {
			newCPU = nullIntFromPtr(p.CPUQuotaPercent)
		}
		if _, err := tx.Exec(
			`UPDATE apps SET memory_limit_mb = ?, cpu_quota_percent = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			newMem, newCPU, appID,
		); err != nil {
			return res, fmt.Errorf("update resource limits: %w", err)
		}
	}
	if p.SetReplicas {
		if p.Replicas < res.PriorReplicas && !p.PreserveReplicaRows {
			if _, err := tx.Exec(
				`DELETE FROM replicas WHERE app_id = ? AND idx >= ?`,
				appID, p.Replicas,
			); err != nil {
				return res, fmt.Errorf("prune replicas: %w", err)
			}
		}
		if _, err := tx.Exec(
			`UPDATE apps SET replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.Replicas, appID,
		); err != nil {
			return res, fmt.Errorf("update replicas: %w", err)
		}
	}
	if p.SetMaxSessions {
		if _, err := tx.Exec(
			`UPDATE apps SET max_sessions_per_replica = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.MaxSessions, appID,
		); err != nil {
			return res, fmt.Errorf("update max_sessions_per_replica: %w", err)
		}
	}

	if p.SetAvailability {
		if p.Availability != "inherit" && p.Availability != "off" && p.Availability != "public" {
			return res, fmt.Errorf("availability must be inherit, off or public")
		}
		if _, err := tx.Exec(`UPDATE apps SET availability = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, p.Availability, appID); err != nil {
			return res, fmt.Errorf("update availability: %w", err)
		}
	}
	if p.SetRenderSeconds {
		if _, err := tx.Exec(
			`UPDATE apps SET render_seconds = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.RenderSeconds, appID,
		); err != nil {
			return res, fmt.Errorf("update render_seconds: %w", err)
		}
	}
	if p.SetIdentityHeaders {
		if _, err := tx.Exec(
			`UPDATE apps SET identity_headers = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.IdentityHeaders, appID,
		); err != nil {
			return res, fmt.Errorf("update identity_headers: %w", err)
		}
	}
	if p.SetUsageIdentityMode {
		if _, err := tx.Exec(
			`UPDATE apps SET usage_identity_mode = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.UsageIdentityMode, appID,
		); err != nil {
			return res, fmt.Errorf("update usage_identity_mode: %w", err)
		}
		if _, err := tx.Exec(`UPDATE usage_policy SET generation = generation + 1,
			updated_at = CURRENT_TIMESTAMP WHERE singleton_id = 1`); err != nil {
			return res, fmt.Errorf("advance usage policy generation: %w", err)
		}
	}

	if p.SetMinWarmReplicas {
		if _, err := tx.Exec(
			`UPDATE apps SET min_warm_replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.MinWarmReplicas, appID,
		); err != nil {
			return res, fmt.Errorf("update min_warm_replicas: %w", err)
		}
	}
	if p.SetWorkerIsolation {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_isolation = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerIsolation, appID,
		); err != nil {
			return res, fmt.Errorf("update worker_isolation: %w", err)
		}
	}
	if p.SetWorkerGroupedSize {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_grouped_size = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerGroupedSize, appID,
		); err != nil {
			return res, fmt.Errorf("update worker_grouped_size: %w", err)
		}
	}
	if p.SetWorkerMaxWorkers {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_max_workers = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerMaxWorkers, appID,
		); err != nil {
			return res, fmt.Errorf("update worker_max_workers: %w", err)
		}
	}
	if p.SetWorkerWarmSpares {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_warm_spares = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerWarmSpares, appID,
		); err != nil {
			return res, fmt.Errorf("update worker_warm_spares: %w", err)
		}
	}
	if p.SetWorkerMaxSessionLifetime {
		if _, err := tx.Exec(
			`UPDATE apps SET worker_max_session_lifetime_secs = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.WorkerMaxSessionLifetimeSecs, appID,
		); err != nil {
			return res, fmt.Errorf("update worker_max_session_lifetime_secs: %w", err)
		}
	}

	if p.SetPlacement {
		total := p.PlacementTotal
		if p.Placement == "" {
			total = res.PriorReplicas
		}
		if _, err := tx.Exec(
			`UPDATE apps SET replica_placement = ?, replicas = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			p.Placement, total, appID,
		); err != nil {
			return res, fmt.Errorf("update placement: %w", err)
		}
	}
	if p.SetProjectSlug && p.ProjectSlug != "" {
		if res.ProjectCreated, err = upsertProject(tx, Project{Slug: p.ProjectSlug}); err != nil {
			return res, err
		}
	}

	if p.SetManagedBy {
		if p.ManagedBy != nil && entitlementpolicy.ValidOwner(*p.ManagedBy) {
			err = s.setAppFleetOwnerTx(tx, appID, *p.ManagedBy)
		} else {
			err = setAppManagedBy(tx, p.Slug, p.ManagedBy)
		}
		if err != nil {
			return res, err
		}
	}
	if p.SetDescription {
		if err := setAppDescription(tx, p.Slug, p.Description); err != nil {
			return res, err
		}
	}
	if p.SetIconEmoji {
		// Choosing an emoji replaces the uploaded image. Clearing only the
		// emoji lets a retained image resurface.
		if p.IconEmoji == "" {
			err = setAppIconEmoji(tx, p.Slug, "")
		} else {
			err = setAppIconEmojiExclusive(tx, p.Slug, p.IconEmoji)
		}
		if err != nil {
			return res, err
		}
	}
	if p.SetEphemeralDataAck {
		if err := updateAppEphemeralDataAck(tx, appID, p.EphemeralDataAck); err != nil {
			return res, err
		}
	}
	if p.SetAutoscale {
		if err := setAppAutoscale(tx, SetAppAutoscaleParams{
			AppID: appID, Enabled: p.AutoscaleEnabled, MinReplicas: p.AutoscaleMinReplicas,
			MaxReplicas: p.AutoscaleMaxReplicas, Target: p.AutoscaleTarget,
		}); err != nil {
			return res, err
		}
	}

	replicasChanged := p.SetReplicas && p.Replicas != res.PriorReplicas
	placementChanged := p.SetPlacement && !maps.Equal(prior.PlacementMap(), App{ReplicaPlacement: p.Placement}.PlacementMap())
	needsFullCycle := placementChanged ||
		(p.SetMemoryLimitMB && !int64PtrMatches(curMem, p.MemoryLimitMB)) ||
		(p.SetCPUQuotaPercent && !int64PtrMatches(curCPU, p.CPUQuotaPercent)) ||
		(p.SetWorkerIsolation && p.WorkerIsolation != prior.WorkerIsolation) ||
		(p.SetWorkerGroupedSize && p.WorkerGroupedSize != prior.WorkerGroupedSize) ||
		(p.SetWorkerMaxWorkers && p.WorkerMaxWorkers != prior.WorkerMaxWorkers) ||
		(p.SetWorkerMaxSessionLifetime && p.WorkerMaxSessionLifetimeSecs != prior.WorkerMaxSessionLifetimeSecs)
	res.PoolShapeChanged = replicasChanged || needsFullCycle
	live := res.PriorStatus == "running" || res.PriorStatus == "degraded"
	res.RetryResize = p.RetryResize
	if p.ArmRedeploy && live && (p.SetReplicas || p.SetPlacement) {
		res.RetryResize = res.PriorStatus == "degraded"
		// The watcher can report healthy once the requested workers are
		// serving, even while a failed shrink still has rows to remove.
		if !res.RetryResize && !replicasChanged && !placementChanged {
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM replicas WHERE app_id = ? AND idx >= ?)`,
				appID, res.PriorReplicas).Scan(&res.RetryResize); err != nil {
				return res, fmt.Errorf("check unfinished resize: %w", err)
			}
		}
	}
	repair := res.RetryResize || (p.RetryResourceUpdate && res.PriorStatus == "degraded")
	if p.ArmRedeploy && live && (res.PoolShapeChanged || repair) {
		// Both assignments read the pre-update redeploy_seq_launched, so
		// redeploy_full_seq names the seq this statement launches.
		arm := `UPDATE apps SET redeploy_seq_launched = redeploy_seq_launched + 1 WHERE id = ? RETURNING redeploy_seq_launched`
		if needsFullCycle {
			arm = `UPDATE apps SET redeploy_seq_launched = redeploy_seq_launched + 1, redeploy_full_seq = redeploy_seq_launched + 1 WHERE id = ? RETURNING redeploy_seq_launched`
		}
		if err := tx.QueryRow(arm, appID).Scan(&res.RedeploySeq); err != nil {
			return res, fmt.Errorf("arm redeploy: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit: %w", err)
	}
	// PriorMem/PriorCPU are the resource columns read inside this transaction,
	// so callers detect a real change (and audit the true old value) without a
	// time-of-check/time-of-use race against a concurrent PATCH.
	res.PriorMem, res.PriorCPU = intPtrFromNull(curMem), intPtrFromNull(curCPU)
	return res, nil
}

// int64PtrMatches reports whether a nullable column holds the value p names
// (nil meaning NULL).
func int64PtrMatches(col sql.NullInt64, p *int) bool {
	if p == nil {
		return !col.Valid
	}
	return col.Valid && col.Int64 == int64(*p)
}

// intPtrFromNull maps a sql.NullInt64 to a *int (invalid ⇒ nil).
func intPtrFromNull(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// nullIntFromPtr maps a *int to a sql.NullInt64 (nil ⇒ NULL).
func nullIntFromPtr(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

// boolToInt converts a bool to the integer representation used in SQLite.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// scanner interface satisfied by both *sql.Row and *sql.Rows
type scanner interface {
	Scan(dest ...any) error
}

// queryApps runs a query whose projection is appColumns followed by one of the
// deployment summary fragments and returns every row as an App. A query with
// no rows returns a nil slice.
func (s *Store) queryApps(query string, args ...any) ([]*App, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []*App
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

func scanApp(s scanner) (*App, error) {
	var a App
	var projectSlug, currentVersion, contentDigest, lastDeploymentStatus sql.NullString
	// last_deployed_at is the result of MAX(deployments.created_at). SQLite
	// aggregates lose the original column type, so the driver returns the
	// value as a string. We parse it manually below.
	var lastDeployedAtRaw, releasedAtRaw sql.NullString
	var autoscaleEnabledInt int
	var ephemeralDataAckInt int
	var lastRedeploy RedeployOutcome
	var lastRedeployAt int64
	err := s.Scan(
		&a.ID, &a.Slug, &a.Name, &projectSlug, &a.OwnerID, &a.Access,
		&a.Status, &a.Replicas, &a.MaxSessionsPerReplica, &a.DeployCount,
		&a.HibernateTimeoutMinutes, &a.MemoryLimitMB, &a.CPUQuotaPercent,
		&a.CreatedAt, &a.UpdatedAt,
		&a.ManagedBy, &a.ReplicaPlacement,
		&autoscaleEnabledInt, &a.AutoscaleMinReplicas, &a.AutoscaleMaxReplicas, &a.AutoscaleTarget,
		&a.LastAutoscaleAt, &a.IdentityHeaders, &a.UsageIdentityMode, &a.MinWarmReplicas,
		&a.LastError, &a.CrashedAt, &a.Description, &a.IconMime, &a.IconEmoji, &a.ProducerRecoveryStatus,
		&a.WorkerIsolation, &a.WorkerGroupedSize, &a.WorkerMaxWorkers,
		&a.WorkerWarmSpares, &a.WorkerMaxSessionLifetimeSecs, &ephemeralDataAckInt, &a.RenderSeconds, &a.Availability,
		&a.RedeploySeqLaunched, &a.RedeployFullSeq, &a.RedeployClaimSeq, &lastRedeploy.Seq, &lastRedeploy.Outcome,
		&lastRedeploy.Reason, &lastRedeployAt,
		&lastDeployedAtRaw, &a.ReleaseNumber, &releasedAtRaw,
		&currentVersion, &contentDigest, &lastDeploymentStatus,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	a.AutoscaleEnabled = autoscaleEnabledInt != 0
	a.EphemeralDataAck = ephemeralDataAckInt != 0
	if lastRedeploy.Seq > 0 {
		lastRedeploy.At = time.Unix(lastRedeployAt, 0).UTC()
		a.LastRedeploy = &lastRedeploy
	}
	if projectSlug.Valid {
		a.ProjectSlug = projectSlug.String
	}
	if lastDeployedAtRaw.Valid {
		if t, ok := parseSQLiteTime(lastDeployedAtRaw.String); ok {
			a.LastDeployedAt = &t
		}
	}
	if releasedAtRaw.Valid {
		if t, ok := parseSQLiteTime(releasedAtRaw.String); ok {
			a.ReleasedAt = &t
		}
	}
	if currentVersion.Valid {
		a.CurrentVersion = currentVersion.String
	}
	if contentDigest.Valid {
		a.ContentDigest = contentDigest.String
	}
	if lastDeploymentStatus.Valid {
		a.LastDeploymentStatus = lastDeploymentStatus.String
	}
	return &a, nil
}

// scanAppLean scans a row selected with appColumnsLean: the same plain
// apps.* fields scanApp reads, in the same order, but none of the six
// deployment-derived fields scanApp reads afterward (those stay at their zero
// value on the returned App). Keep the field list and order here identical to
// scanApp's leading block; a query using appColumnsLean and a scan using
// scanApp (or vice versa) would misalign silently.
func scanAppLean(s scanner) (*App, error) {
	var a App
	var projectSlug sql.NullString
	var autoscaleEnabledInt int
	var ephemeralDataAckInt int
	var lastRedeploy RedeployOutcome
	var lastRedeployAt int64
	err := s.Scan(
		&a.ID, &a.Slug, &a.Name, &projectSlug, &a.OwnerID, &a.Access,
		&a.Status, &a.Replicas, &a.MaxSessionsPerReplica, &a.DeployCount,
		&a.HibernateTimeoutMinutes, &a.MemoryLimitMB, &a.CPUQuotaPercent,
		&a.CreatedAt, &a.UpdatedAt,
		&a.ManagedBy, &a.ReplicaPlacement,
		&autoscaleEnabledInt, &a.AutoscaleMinReplicas, &a.AutoscaleMaxReplicas, &a.AutoscaleTarget,
		&a.LastAutoscaleAt, &a.IdentityHeaders, &a.UsageIdentityMode, &a.MinWarmReplicas,
		&a.LastError, &a.CrashedAt, &a.Description, &a.IconMime, &a.IconEmoji, &a.ProducerRecoveryStatus,
		&a.WorkerIsolation, &a.WorkerGroupedSize, &a.WorkerMaxWorkers,
		&a.WorkerWarmSpares, &a.WorkerMaxSessionLifetimeSecs, &ephemeralDataAckInt, &a.RenderSeconds, &a.Availability,
		&a.RedeploySeqLaunched, &a.RedeployFullSeq, &a.RedeployClaimSeq, &lastRedeploy.Seq, &lastRedeploy.Outcome,
		&lastRedeploy.Reason, &lastRedeployAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	a.AutoscaleEnabled = autoscaleEnabledInt != 0
	a.EphemeralDataAck = ephemeralDataAckInt != 0
	if lastRedeploy.Seq > 0 {
		lastRedeploy.At = time.Unix(lastRedeployAt, 0).UTC()
		a.LastRedeploy = &lastRedeploy
	}
	if projectSlug.Valid {
		a.ProjectSlug = projectSlug.String
	}
	return &a, nil
}

// --- Workers ---

// Worker is one joined worker host (node). NodeID is the stable identity bound
// into the worker's client certificate; it is distinct from a replica's
// container id.
type Worker struct {
	NodeID        string
	Name          string
	AdvertiseAddr string
	Tier          string
	Status        string // "up" | "down"
	Fingerprint   string // SHA-256 of the trusted client cert (hex)
	Version       string
	LastHeartbeat string
	RevokedAt     string // UTC datetime the worker was revoked; empty when never revoked
	CreatedAt     time.Time
	Incarnation   int64 // monotonic; bumped on reap. 0 = legacy (never fenced)
}

// Revoked reports whether the worker has been administratively revoked. A
// revoked worker's certificate is rejected by the worker API and excluded from
// control->worker dials regardless of its up/down status or cert TTL.
func (w Worker) Revoked() bool { return w.RevokedAt != "" }

// UpsertWorker inserts or replaces a worker row by node id. Registration uses
// it to record a newly joined node; re-registration (agent restart) refreshes
// the advertise address and certificate fingerprint.
func (s *Store) UpsertWorker(w Worker) error { return s.upsertWorker(s.db.Exec, w) }

func (s *Store) upsertWorker(exec func(string, ...any) (sql.Result, error), w Worker) error {
	_, err := exec(`
		INSERT INTO workers (node_id, name, advertise_addr, tier, status, cert_fingerprint, version, last_heartbeat, incarnation)
		VALUES (?, ?, ?, ?, ?, ?, ?, `+s.d.nowText()+`, 1)
		ON CONFLICT(node_id) DO UPDATE SET
			name = excluded.name,
			advertise_addr = excluded.advertise_addr,
			tier = excluded.tier,
			status = excluded.status,
			cert_fingerprint = excluded.cert_fingerprint,
			version = excluded.version,
			last_heartbeat = excluded.last_heartbeat`,
		w.NodeID, w.Name, w.AdvertiseAddr, w.Tier, w.Status, w.Fingerprint, w.Version)
	if err != nil {
		return fmt.Errorf("upsert worker %q: %w", w.NodeID, err)
	}
	return nil
}

// selectWorker reads the columns scanWorker expects.
const selectWorker = `
	SELECT node_id, name, advertise_addr, tier, status, cert_fingerprint, version, last_heartbeat, revoked_at, created_at, incarnation
	FROM workers`

// scanWorker reads one selectWorker row, or returns ErrNotFound if there is none.
func scanWorker(row interface{ Scan(...any) error }) (*Worker, error) {
	var w Worker
	var createdAtRaw string
	if err := row.Scan(&w.NodeID, &w.Name, &w.AdvertiseAddr, &w.Tier, &w.Status,
		&w.Fingerprint, &w.Version, &w.LastHeartbeat, &w.RevokedAt, &createdAtRaw, &w.Incarnation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if t, ok := parseSQLiteTime(createdAtRaw); ok {
		w.CreatedAt = t
	}
	return &w, nil
}

// GetWorker returns the worker row for nodeID, or ErrNotFound if it does not exist.
func (s *Store) GetWorker(nodeID string) (*Worker, error) {
	return scanWorker(s.db.QueryRow(selectWorker+` WHERE node_id = ?`, nodeID))
}

// ListWorkers returns all registered workers ordered by node_id.
// Returns a non-nil empty slice when no workers are registered.
func (s *Store) ListWorkers() ([]*Worker, error) {
	rows, err := s.db.Query(selectWorker + ` ORDER BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ws := []*Worker{}
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		ws = append(ws, w)
	}
	return ws, rows.Err()
}

// TouchWorkerHeartbeat records a heartbeat: updates last_heartbeat, refreshes the
// trusted cert fingerprint (renewal), and sets status. The caller decides the
// status so a heartbeat from a superseded worker does not resurrect it to up
// alongside the tier's current owner.
func (s *Store) TouchWorkerHeartbeat(nodeID, fingerprint, status string) error {
	res, err := s.db.Exec(`
		UPDATE workers SET last_heartbeat = `+s.d.nowText()+`, cert_fingerprint = ?, status = ?
		WHERE node_id = ?`, fingerprint, status, nodeID)
	if err != nil {
		return fmt.Errorf("touch worker %q: %w", nodeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetWorkerStatus(nodeID, status string) error {
	res, err := s.db.Exec(`UPDATE workers SET status = ? WHERE node_id = ?`, status, nodeID)
	if err != nil {
		return fmt.Errorf("set worker status %q: %w", nodeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReapWorker marks a worker down and bumps its incarnation in one statement.
// The control plane calls it when it declares a worker dead and reassigns its
// replicas; the bumped incarnation is what fences the worker if it later
// reconnects still running the reassigned copies. Returns ErrNotFound for an
// unknown node.
func (s *Store) ReapWorker(nodeID string) error {
	res, err := s.db.Exec(
		`UPDATE workers SET status = 'down', incarnation = incarnation + 1 WHERE node_id = ?`, nodeID)
	if err != nil {
		return fmt.Errorf("reap worker %q: %w", nodeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// supersedeTierAddrWorkers marks down every up worker sharing a (tier, advertise
// address) except the given node id, in a single statement. RegisterWorker uses
// it so a stale duplicate at that same endpoint - an agent that rejoined under a
// fresh node id after losing its persisted identity - stops being a routing
// candidate. Distinct-address workers on the tier are real multi-worker capacity
// and are left up. Zero affected rows is valid (no prior worker at the
// endpoint), so unlike SetWorkerStatus this does not return ErrNotFound.
func supersedeTierAddrWorkers(exec func(string, ...any) (sql.Result, error), tier, advertiseAddr, exceptNodeID string) error {
	_, err := exec(
		`UPDATE workers SET status = 'down' WHERE tier = ? AND advertise_addr = ? AND node_id <> ? AND status = 'up'`,
		tier, advertiseAddr, exceptNodeID)
	if err != nil {
		return fmt.Errorf("supersede tier %q addr %q workers: %w", tier, advertiseAddr, err)
	}
	return nil
}

// RevokeWorker administratively revokes a worker: it marks the node down,
// bumps its incarnation (revocation is a reap), and stamps revoked_at with
// the current UTC time, preserving the timestamp of the first revocation if
// the worker is revoked again (audit stability). A revoked worker's
// certificate is rejected by the worker API and excluded from
// control->worker dials, however long it is still valid. Returns ErrNotFound
// for an unknown node.
func (s *Store) RevokeWorker(nodeID string) error {
	res, err := s.db.Exec(`
		UPDATE workers
		SET status = 'down',
		    incarnation = incarnation + 1,
		    revoked_at = CASE WHEN revoked_at = '' THEN `+s.d.nowText()+` ELSE revoked_at END
		WHERE node_id = ?`, nodeID)
	if err != nil {
		return fmt.Errorf("revoke worker %q: %w", nodeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// The hub never calls a revoked worker again.
	if _, err := s.db.Exec(`DELETE FROM worker_app_removals WHERE node_id = ?`, nodeID); err != nil {
		slog.Warn("remove app removals of a revoked worker", "node", nodeID, "err", err)
	}
	return nil
}

// DeleteStaleWorkers tombstones long-dead worker rows so the table does not grow
// without bound. A row is removed only when all of the following hold:
//   - it is marked down (an up worker is never reaped),
//   - it was never administratively revoked (revoked rows are kept for audit),
//   - its last_heartbeat is at or before cutoff (well past the down timeout),
//   - it hosts no non-terminal replica (running or crashed); lost and stopped
//     replicas are terminal from this worker's perspective and do not block
//     reaping, since re-placement assigns a fresh worker_id.
//
// cutoff is formatted to match the stored UTC datetime string so the comparison
// is chronological. Returns the node ids of the reaped rows so the caller can
// drop them from any in-memory index.
func (s *Store) DeleteStaleWorkers(cutoff time.Time) ([]string, error) {
	rows, err := s.db.Query(`
		DELETE FROM workers
		WHERE status = 'down'
		  AND revoked_at = ''
		  AND last_heartbeat <= ?
		  AND NOT EXISTS (
		      SELECT 1 FROM replicas r
		      WHERE r.worker_id = workers.node_id
		        AND r.status IN ('running', 'crashed')
		  )
		RETURNING node_id`,
		cutoff.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, fmt.Errorf("delete stale workers: %w", err)
	}
	defer rows.Close()
	var reaped []string
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			return nil, fmt.Errorf("scan reaped worker: %w", err)
		}
		reaped = append(reaped, nodeID)
	}
	return reaped, rows.Err()
}

func (s *Store) DeleteWorker(nodeID string) error {
	res, err := s.db.Exec(`DELETE FROM workers WHERE node_id = ?`, nodeID)
	if err != nil {
		return fmt.Errorf("delete worker %q: %w", nodeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListWorkersStale returns workers whose last_heartbeat is at or before cutoff
// and that are not already marked down. last_heartbeat is stored as a UTC
// datetime string ('YYYY-MM-DD HH:MM:SS'); cutoff is formatted the same way so
// the string comparison is chronological. A worker registered with no heartbeat
// (empty string) sorts before any real timestamp and is reported stale.
func (s *Store) ListWorkersStale(cutoff time.Time) ([]*Worker, error) {
	rows, err := s.db.Query(`
		SELECT node_id, name, advertise_addr, tier, status, cert_fingerprint, version, last_heartbeat, revoked_at, created_at, incarnation
		FROM workers WHERE last_heartbeat <= ? AND status != 'down'`,
		cutoff.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ws := []*Worker{}
	for rows.Next() {
		var w Worker
		var createdAtRaw string
		if err := rows.Scan(&w.NodeID, &w.Name, &w.AdvertiseAddr, &w.Tier, &w.Status,
			&w.Fingerprint, &w.Version, &w.LastHeartbeat, &w.RevokedAt, &createdAtRaw, &w.Incarnation); err != nil {
			return nil, err
		}
		if t, ok := parseSQLiteTime(createdAtRaw); ok {
			w.CreatedAt = t
		}
		ws = append(ws, &w)
	}
	return ws, rows.Err()
}

// ListDownWorkersWithLiveReplicas returns the node ids of workers already
// marked down that still own a running or crashed replica: the inverse of
// DeleteStaleWorkers' NOT EXISTS clause. A worker in this state was marked
// down by a monitor pass whose subsequent replica-loss transition then
// failed (e.g. a transient ListReplicasByWorker error), and status = 'down'
// permanently excludes it from ListWorkersStale, so nothing else ever
// revisits it. The down-monitor retries the loss transition for every id
// this returns.
func (s *Store) ListDownWorkersWithLiveReplicas() ([]string, error) {
	rows, err := s.db.Query(`
		SELECT node_id FROM workers
		WHERE status = 'down'
		  AND EXISTS (
		      SELECT 1 FROM replicas r
		      WHERE r.worker_id = workers.node_id
		        AND r.status IN ('running', 'crashed')
		  )`)
	if err != nil {
		return nil, fmt.Errorf("list down workers with live replicas: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			return nil, fmt.Errorf("scan down worker with live replicas: %w", err)
		}
		ids = append(ids, nodeID)
	}
	return ids, rows.Err()
}

// ListReplicasByWorker returns the replicas whose worker_id matches nodeID.
func (s *Store) ListReplicasByWorker(nodeID string) ([]*Replica, error) {
	rows, err := s.db.Query(`
		SELECT app_id, idx, pid, port, status, provider, tier,
		       endpoint_url, worker_id, app_version, desired_state,
		       deployment_id, updated_at, data_generation, activation_id, startup_peak_rss_bytes,
		       data_producer_deployment_id, data_producer_app_version,
		       data_producer_content_digest, data_producer_fingerprint
		FROM replicas WHERE worker_id = ? ORDER BY app_id, idx`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Replica{}
	for rows.Next() {
		var r Replica
		var updatedAt int64
		if err := rows.Scan(&r.AppID, &r.Index, &r.PID, &r.Port, &r.Status,
			&r.Provider, &r.Tier, &r.EndpointURL, &r.WorkerID, &r.AppVersion,
			&r.DesiredState, &r.DeploymentID, &updatedAt, &r.DataGeneration, &r.ActivationID,
			&r.StartupPeakRSSBytes, &r.DataProducerDeploymentID, &r.DataProducerAppVersion,
			&r.DataProducerContentDigest, &r.DataProducerFingerprint); err != nil {
			return nil, err
		}
		r.UpdatedAt = time.Unix(updatedAt, 0)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// WorkerReplicaLoad is a worker's running-replica load for least-loaded
// placement: Total counts running replicas across all apps; SameApp counts how
// many of those belong to the candidate app, so placement can break load ties
// by avoiding co-locating an app's own replicas on one worker.
type WorkerReplicaLoad struct {
	Total   int
	SameApp int
}

// RunningReplicaLoadByWorker returns, keyed by worker_id, each worker's running
// replica load and how much of it belongs to slug. Only running replicas count
// (a lost or crashed replica's former worker is not charged), and workers
// hosting no running replica are absent (placement treats a missing entry as
// zero load).
func (s *Store) RunningReplicaLoadByWorker(slug string) (map[string]WorkerReplicaLoad, error) {
	rows, err := s.db.Query(`
		SELECT r.worker_id,
		       COUNT(*) AS total,
		       COALESCE(SUM(CASE WHEN a.slug = ? THEN 1 ELSE 0 END), 0) AS same_app
		FROM replicas r JOIN apps a ON a.id = r.app_id
		WHERE r.status = ? AND r.worker_id <> ''
		GROUP BY r.worker_id`, slug, ReplicaStatusRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WorkerReplicaLoad{}
	for rows.Next() {
		var nodeID string
		var load WorkerReplicaLoad
		if err := rows.Scan(&nodeID, &load.Total, &load.SameApp); err != nil {
			return nil, err
		}
		out[nodeID] = load
	}
	return out, rows.Err()
}

// RunningReplicaWorkersForSlug returns the distinct workers currently hosting a
// running replica of slug. A shared-mount consumer pins to one of these so it
// lands on a worker that also hosts its source's provisioned data. Only running
// replicas count (a lost or crashed replica's former worker is not a valid mount
// host) and replicas with no worker id (native/local tier) are excluded.
func (s *Store) RunningReplicaWorkersForSlug(slug string) ([]string, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT r.worker_id
		FROM replicas r JOIN apps a ON a.id = r.app_id
		WHERE a.slug = ? AND r.status = ? AND r.worker_id <> ''
		ORDER BY r.worker_id`, slug, ReplicaStatusRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			return nil, err
		}
		out = append(out, nodeID)
	}
	return out, rows.Err()
}

// UpdateReplicaStatus sets the status of a single replica identified by
// (app_id, idx) and refreshes its updated_at timestamp.
func (s *Store) UpdateReplicaStatus(appID int64, index int, status string) error {
	_, err := s.db.Exec(
		`UPDATE replicas SET status = ?, updated_at = `+s.d.nowEpoch()+`
		   WHERE app_id = ? AND idx = ?`, status, appID, index)
	return err
}

// UpdateReplicaEndpoint sets the routing endpoint URL of a single replica
// identified by (app_id, idx) and refreshes its updated_at timestamp. Recovery
// uses it after re-adopting a remote replica so the stored endpoint_url tracks
// the URL the proxy route was actually registered with: the worker-loss path
// deregisters a slot only while the live route still equals the row's
// endpoint_url, so a stale stored value would leave a dead worker routable.
func (s *Store) UpdateReplicaEndpoint(appID int64, index int, endpointURL string) error {
	_, err := s.db.Exec(
		`UPDATE replicas SET endpoint_url = ?, updated_at = `+s.d.nowEpoch()+`
		   WHERE app_id = ? AND idx = ?`, endpointURL, appID, index)
	if err != nil {
		return fmt.Errorf("update replica endpoint: %w", err)
	}
	return nil
}

// MarkReplicaLostIfOwnedBy transitions (app_id, idx) to lost only while it is
// still running or crashed in place and still attributed to workerID, returning
// whether the row actually changed. Crashed rows qualify because crash detection
// on a dying worker outruns the heartbeat sweep, so by the time a loss pass runs
// the worker's replicas typically read crashed; skipping them would strand each
// one on the dead worker with a live route. The ownership guard prevents a
// worker-loss pass (admin revoke or the down-sweep) that read a stale snapshot
// from clobbering a replica that a concurrent redeploy already re-placed onto a
// healthy worker: such a row no longer matches workerID, so the update is a
// no-op and the caller skips deregistering the (now healthy) routing slot.
func (s *Store) MarkReplicaLostIfOwnedBy(appID int64, index int, workerID string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE replicas SET status = ?, updated_at = `+s.d.nowEpoch()+`
		   WHERE app_id = ? AND idx = ? AND worker_id = ? AND status IN (?, ?)`,
		ReplicaStatusLost, appID, index, workerID, ReplicaStatusRunning, ReplicaStatusCrashed)
	if err != nil {
		return false, fmt.Errorf("mark replica lost: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// parseSQLiteTime parses the timestamp formats SQLite emits for DATETIME
// columns and aggregates over them. CURRENT_TIMESTAMP uses
// "2006-01-02 15:04:05"; values written via Go's time.Time round-trip as
// RFC3339Nano. Returns (zero, false) on unrecognised input.
func parseSQLiteTime(s string) (time.Time, bool) {
	// SQLite also accepts time.Time.String output, including its optional
	// monotonic suffix. Only the wall-clock portion belongs in durable data.
	if i := strings.Index(s, " m="); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	// Select the common layout by shape, avoiding allocated parse errors for
	// every attempted layout. time.Parse still validates the complete value.
	layout := time.RFC3339Nano
	if len(s) > 10 && s[10] == ' ' {
		switch {
		case strings.Contains(s[11:], " "):
			layout = "2006-01-02 15:04:05.999999999 -0700 MST"
		case strings.ContainsAny(s[11:], "+-Z"):
			layout = "2006-01-02 15:04:05.999999999Z07:00"
		default:
			layout = "2006-01-02 15:04:05"
		}
	}
	if t, err := time.Parse(layout, s); err == nil {
		return t.UTC(), true
	}
	// Retain SQLite's short date/time formats as well as zone-less ISO values,
	// which the DATETIME driver accepted before the report used TEXT casts.
	for _, fallback := range []string{
		"2006-01-02T15:04:05.999999999", "2006-01-02 15:04",
		"2006-01-02T15:04", "2006-01-02",
	} {
		if t, err := time.Parse(fallback, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// GetServingDeployment resolves the atomically published serving authority.
// The fallback supports deployments predating generation authority.
func (s *Store) GetServingDeployment(appID int64) (*Deployment, error) {
	active, err := s.GetActiveDeploymentGeneration(appID)
	if err == nil {
		return s.GetDeploymentByID(active.DeploymentID)
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	deps, err := s.ListRecentDeployments(appID, 1)
	if err != nil {
		return nil, err
	}
	if len(deps) == 0 {
		return nil, ErrNotFound
	}
	return deps[0], nil
}
