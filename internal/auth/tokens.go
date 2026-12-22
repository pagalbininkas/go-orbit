package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// TokenPrefix is the fixed, scanner-detectable token prefix.
const TokenPrefix = "orb_"

// tokenRE matches orb_<8 lowercase base32>_<43 base64url>.
var tokenRE = regexp.MustCompile(`^orb_([a-z2-7]{8})_([A-Za-z0-9_-]{43})$`)

// Token is an API token's metadata. The secret value is never stored.
type Token struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	OwnerID    string       `json:"owner_id"`
	Prefix     string       `json:"prefix" doc:"Identifying prefix, e.g. orb_ab12cd34."`
	Last4      string       `json:"last4" doc:"Last four characters of the token."`
	Grants     []Permission `json:"grants"`
	Root       bool         `json:"root" doc:"Root tokens carry every administrative permission."`
	ExpiresAt  *time.Time   `json:"expires_at,omitempty"`
	CreatedAt  time.Time    `json:"created_at"`
	LastUsedAt *time.Time   `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time   `json:"revoked_at,omitempty"`
}

//nolint:gosec // G101: column list, not a credential
const tokenCols = `id, name, owner_id, prefix, last4, grants, root, expires_at, created_at, last_used_at, revoked_at`

func scanToken(sc store.Scanner) (*Token, error) {
	var t Token
	var grants string
	var root int
	var exp, used, rev sql.NullInt64
	var created int64
	if err := sc.Scan(&t.ID, &t.Name, &t.OwnerID, &t.Prefix, &t.Last4, &grants, &root, &exp, &created, &used, &rev); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(grants), &t.Grants)
	t.Root = root == 1
	t.ExpiresAt, t.LastUsedAt, t.RevokedAt = fromMS(exp), fromMS(used), fromMS(rev)
	t.CreatedAt = time.UnixMilli(created).UTC()
	return &t, nil
}

// CreateTokenInput describes a new token.
type CreateTokenInput struct {
	Name      string
	Grants    []Permission
	Root      bool
	ExpiresAt *time.Time
	// OwnerID defaults to the caller; only the CLI bootstrap sets it.
	OwnerID string
}

// CreateToken issues a token for the calling principal (or OwnerID for
// system callers). Grants can never exceed the creator's own permissions; a
// root token requires the creator to hold every permission. The raw token is
// returned once and never stored.
func (s *Service) CreateToken(ctx context.Context, in CreateTokenInput) (string, *Token, error) {
	p := FromContext(ctx)
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		return "", nil, ValidationError{"name", "must be 1-100 characters"}
	}
	owner := p.UserID
	if p.Kind == KindSystem {
		owner = in.OwnerID
	}
	ownerUser, err := s.userByID(ctx, s.db.R, owner)
	if err != nil {
		return "", nil, ValidationError{"owner", "unknown user"}
	}
	limit := p.Perms
	if p.Kind == KindSystem {
		limit = permSet(RolePermissions(ownerUser.Role))
	}
	if in.Root {
		for _, perm := range adminPerms {
			if !limit[perm] {
				return "", nil, ForbiddenError{"a root token needs every permission; your account or token does not hold " + string(perm)}
			}
		}
		if p.Kind == KindToken && !p.Root {
			return "", nil, ForbiddenError{"only a root token or an administrator session can create a root token"}
		}
		in.Grants = slices.Clone(adminPerms)
	}
	if len(in.Grants) == 0 {
		return "", nil, ValidationError{"grants", "choose at least one permission, or create a root token explicitly"}
	}
	seen := map[Permission]bool{}
	var grants []Permission
	for _, g := range in.Grants {
		if !ValidPermission(g) {
			return "", nil, ValidationError{"grants", "unknown permission " + string(g)}
		}
		if !limit[g] {
			return "", nil, ForbiddenError{"a token cannot have more permissions than its creator: " + string(g) + " is not yours to grant"}
		}
		if !seen[g] {
			seen[g] = true
			grants = append(grants, g)
		}
	}
	slices.Sort(grants)
	now := s.now()
	if in.ExpiresAt != nil && !in.ExpiresAt.After(now) {
		return "", nil, ValidationError{"expires_at", "must be in the future"}
	}
	prefix := randomBase32(5)[:8]
	secret := randomToken(32)
	raw := TokenPrefix + prefix + "_" + secret
	t := &Token{ID: ids.NewAt(ids.APIToken, now), Name: in.Name, OwnerID: owner, Prefix: TokenPrefix + prefix, Last4: secret[len(secret)-4:],
		Grants: grants, Root: in.Root, ExpiresAt: in.ExpiresAt, CreatedAt: now}
	gj, _ := json.Marshal(grants)
	var exp any
	if in.ExpiresAt != nil {
		exp = ms(*in.ExpiresAt)
	}
	root := 0
	if in.Root {
		root = 1
	}
	err = s.tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(id, name, owner_id, prefix, last4, token_hash, grants, root, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, t.ID, t.Name, owner, prefix, t.Last4, sha256Hex(raw), string(gj), root, exp, ms(now)); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "token.create", TargetKind: "token", TargetID: t.ID,
			Details: map[string]any{"name": t.Name, "prefix": t.Prefix, "owner_id": owner, "grants": grants, "root": in.Root}})
	})
	if err != nil {
		return "", nil, err
	}
	t.Prefix = TokenPrefix + prefix
	return raw, t, nil
}

func (s *Service) fixPrefix(t *Token) *Token {
	if !strings.HasPrefix(t.Prefix, TokenPrefix) {
		t.Prefix = TokenPrefix + t.Prefix
	}
	return t
}

// ListTokens returns tokens owned by ownerID ("" lists every token).
func (s *Service) ListTokens(ctx context.Context, ownerID string) ([]Token, error) {
	q := `SELECT ` + tokenCols + ` FROM api_tokens WHERE revoked_at IS NULL`
	args := []any{}
	if ownerID != "" {
		q += ` AND owner_id = ?`
		args = append(args, ownerID)
	}
	q += ` ORDER BY created_at DESC`
	return store.Query(ctx, s.db.R, func(r store.Scanner) (Token, error) {
		t, err := scanToken(r)
		if err != nil {
			return Token{}, err
		}
		return *s.fixPrefix(t), nil
	}, q, args...)
}

// GetToken returns one token.
func (s *Service) GetToken(ctx context.Context, id string) (*Token, error) {
	t, err := scanToken(s.db.R.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM api_tokens WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.fixPrefix(t), nil
}

// RevokeToken revokes a token immediately. ownerID restricts the revocation
// to the caller's own tokens ("" allows any).
func (s *Service) RevokeToken(ctx context.Context, id, ownerID string) error {
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		q := `UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`
		args := []any{ms(now), id}
		if ownerID != "" {
			q += ` AND owner_id = ?`
			args = append(args, ownerID)
		}
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "token.revoke", TargetKind: "token", TargetID: id})
	})
}

// ErrTokenInvalid is returned for unknown, revoked or expired tokens.
var ErrTokenInvalid = errors.New("invalid or revoked API token")

// AuthenticateToken resolves a bearer token. The effective permissions are the
// token's grants intersected with its owner's current role, so a token never
// does more than its creator can now.
func (s *Service) AuthenticateToken(ctx context.Context, raw string) (*Principal, error) {
	if !tokenRE.MatchString(raw) {
		return nil, ErrTokenInvalid
	}
	var id, owner, grants string
	var root int
	var exp, rev, used sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT id, owner_id, grants, root, expires_at, revoked_at, last_used_at FROM api_tokens WHERE token_hash = ?`,
		sha256Hex(raw)).Scan(&id, &owner, &grants, &root, &exp, &rev, &used)
	if err != nil {
		return nil, ErrTokenInvalid
	}
	now := s.now()
	if rev.Valid || (exp.Valid && now.UnixMilli() >= exp.Int64) {
		return nil, ErrTokenInvalid
	}
	u, err := s.userByID(ctx, s.db.R, owner)
	if err != nil || u.Disabled {
		return nil, ErrTokenInvalid
	}
	var gs []Permission
	_ = json.Unmarshal([]byte(grants), &gs)
	rolePerms := permSet(RolePermissions(u.Role))
	perms := map[Permission]bool{}
	for _, g := range gs {
		if rolePerms[g] {
			perms[g] = true
		}
	}
	if !used.Valid || now.Sub(time.UnixMilli(used.Int64)) > time.Minute {
		_, _ = s.db.W.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, ms(now), id)
	}
	return &Principal{Kind: KindToken, UserID: u.ID, Username: u.Username, Role: u.Role, Perms: perms,
		AuthMethod: "api_token", TokenID: id, Root: root == 1}, nil
}
