package auth

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/audit"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// User is an account.
type User struct {
	ID          string     `json:"id"`
	Username    string     `json:"username"`
	DisplayName string     `json:"display_name"`
	Role        Role       `json:"role" enum:"admin,member"`
	PasswordSet bool       `json:"password_set"`
	TOTPEnabled bool       `json:"totp_enabled"`
	Disabled    bool       `json:"disabled"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	PasswordAt  *time.Time `json:"password_changed_at,omitempty"`
	Revision    int64      `json:"revision"`
}

type userRow struct {
	User
	passwordHash sql.NullString
	totpSecret   sql.NullString
}

const userCols = `id, username, display_name, role, password_hash, password_changed_at, totp_secret, totp_enabled_at,
	disabled_at, created_at, updated_at, revision`

func scanUser(sc store.Scanner) (*userRow, error) {
	var u userRow
	var pwAt, totpAt, disabled sql.NullInt64
	var created, updated int64
	var role string
	if err := sc.Scan(&u.ID, &u.Username, &u.DisplayName, &role, &u.passwordHash, &pwAt, &u.totpSecret, &totpAt,
		&disabled, &created, &updated, &u.Revision); err != nil {
		return nil, err
	}
	u.Role = Role(role)
	u.PasswordSet = u.passwordHash.Valid
	u.PasswordAt = fromMS(pwAt)
	u.TOTPEnabled = totpAt.Valid
	u.Disabled = disabled.Valid
	u.CreatedAt = time.UnixMilli(created).UTC()
	u.UpdatedAt = time.UnixMilli(updated).UTC()
	return &u, nil
}

func (s *Service) userByID(ctx context.Context, q store.Execer, id string) (*userRow, error) {
	u, err := scanUser(q.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

func (s *Service) userByName(ctx context.Context, q store.Execer, name string) (*userRow, error) {
	u, err := scanUser(q.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE username = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// GetUser returns one user.
func (s *Service) GetUser(ctx context.Context, id string) (*User, error) {
	u, err := s.userByID(ctx, s.db.R, id)
	if err != nil {
		return nil, err
	}
	return &u.User, nil
}

// ListUsers returns every user ordered by username.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	return store.Query(ctx, s.db.R, func(r store.Scanner) (User, error) {
		u, err := scanUser(r)
		if err != nil {
			return User{}, err
		}
		return u.User, nil
	}, `SELECT `+userCols+` FROM users ORDER BY username`)
}

// HasUsers reports whether any user exists.
func (s *Service) HasUsers(ctx context.Context) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n > 0, err
}

var usernameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{1,63}$`)

// CreateUserInput creates a user. Password may be empty for OIDC-only users.
type CreateUserInput struct {
	Username    string
	DisplayName string
	Role        Role
	Password    string
}

// CreateUser validates and inserts a user, auditing the change.
func (s *Service) CreateUser(ctx context.Context, in CreateUserInput) (*User, error) {
	in.Username = strings.TrimSpace(in.Username)
	if !usernameRE.MatchString(in.Username) {
		return nil, ValidationError{"username", "use 2-64 letters, digits, dots, dashes, underscores or @"}
	}
	if !ValidRole(in.Role) {
		return nil, ValidationError{"role", "must be admin or member"}
	}
	if len(in.DisplayName) > 120 {
		return nil, ValidationError{"display_name", "must be at most 120 characters"}
	}
	var hash any
	if in.Password != "" {
		h, err := HashPassword(in.Password, s.o.PasswordMinBytes)
		if err != nil {
			return nil, ValidationError{"password", err.Error()}
		}
		hash = h
	}
	now := s.now()
	id := ids.NewAt(ids.User, now)
	err := s.tx(ctx, func(tx *store.Tx) error {
		var pwAt any
		if hash != nil {
			pwAt = ms(now)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO users(id, username, display_name, role, password_hash, password_changed_at,
			created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, in.Username, in.DisplayName, string(in.Role), hash, pwAt, ms(now), ms(now))
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return ValidationError{"username", "this username is already taken"}
			}
			return err
		}
		if err := audit.Record(ctx, tx, now, audit.Entry{Action: "user.create", TargetKind: "user", TargetID: id,
			Details: map[string]any{"username": in.Username, "role": in.Role}}); err != nil {
			return err
		}
		u := User{ID: id, Username: in.Username, DisplayName: in.DisplayName, Role: in.Role, CreatedAt: now, UpdatedAt: now, Revision: 1}
		for _, fn := range s.userCreated {
			if err := fn(ctx, tx, now, u); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

// UpdateUserInput changes a user; nil fields are unchanged.
type UpdateUserInput struct {
	DisplayName *string
	Role        *Role
	Disabled    *bool
	// Password resets the password (and ends the user's sessions) in the
	// same transaction; it is validated before anything is written.
	Password *string
	Revision int64 // 0 skips the revision check
}

// UpdateUser applies changes, keeping at least one active administrator.
func (s *Service) UpdateUser(ctx context.Context, id string, in UpdateUserInput) (*User, error) {
	var hash string
	if in.Password != nil {
		h, err := HashPassword(*in.Password, s.o.PasswordMinBytes)
		if err != nil {
			return nil, ValidationError{"password", err.Error()}
		}
		hash = h
	}
	now := s.now()
	err := s.tx(ctx, func(tx *store.Tx) error {
		u, err := s.userByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if in.Revision != 0 && in.Revision != u.Revision {
			return ErrRevisionMismatch
		}
		if in.DisplayName != nil {
			if len(*in.DisplayName) > 120 {
				return ValidationError{"display_name", "must be at most 120 characters"}
			}
			u.DisplayName = *in.DisplayName
		}
		oldRole := u.Role
		if in.Role != nil {
			if !ValidRole(*in.Role) {
				return ValidationError{"role", "must be admin or member"}
			}
			u.Role = *in.Role
		}
		wasDisabled := u.Disabled
		if in.Disabled != nil {
			u.Disabled = *in.Disabled
		}
		if (oldRole == RoleAdmin && u.Role != RoleAdmin) || (!wasDisabled && u.Disabled && u.Role == RoleAdmin) {
			if err := s.ensureOtherAdmin(ctx, tx, id); err != nil {
				return err
			}
		}
		var disabledAt any
		if u.Disabled {
			disabledAt = ms(now)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET display_name = ?, role = ?, disabled_at = CASE WHEN ? IS NULL THEN NULL ELSE coalesce(disabled_at, ?) END,
			updated_at = ?, revision = revision + 1 WHERE id = ?`, u.DisplayName, string(u.Role), disabledAt, disabledAt, ms(now), id); err != nil {
			return err
		}
		if hash != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, password_changed_at = ? WHERE id = ?`, hash, ms(now), id); err != nil {
				return err
			}
			if err := audit.Record(ctx, tx, now, audit.Entry{Action: "auth.password.set", TargetKind: "user", TargetID: id}); err != nil {
				return err
			}
		}
		if (u.Disabled && !wasDisabled) || hash != "" {
			if err := s.revokeUserSessions(ctx, tx, id, "", now); err != nil {
				return err
			}
			// An administrator's reset or disable also disconnects the
			// user's OAuth apps (D13).
			if err := s.revokeUserOAuthGrants(ctx, tx, id, now); err != nil {
				return err
			}
		}
		if oldRole != u.Role {
			if err := audit.Record(ctx, tx, now, audit.Entry{Action: "user.role_change", TargetKind: "user", TargetID: id,
				Details: map[string]any{"from": oldRole, "to": u.Role}}); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "user.update", TargetKind: "user", TargetID: id,
			Details: map[string]any{"disabled": u.Disabled}})
	})
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

// DeleteUser removes a user and, by cascade, their sessions, tokens and links.
func (s *Service) DeleteUser(ctx context.Context, id string) error {
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		u, err := s.userByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if u.Role == RoleAdmin && !u.Disabled {
			if err := s.ensureOtherAdmin(ctx, tx, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "user.delete", TargetKind: "user", TargetID: id,
			Details: map[string]any{"username": u.Username}})
	})
}

func (s *Service) ensureOtherAdmin(ctx context.Context, tx *store.Tx, exceptID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE role = 'admin' AND disabled_at IS NULL AND id != ?`, exceptID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrLastAdmin
	}
	return nil
}

// SetPassword sets a user's password (CLI recovery and admin reset). It ends
// every session of that user and disconnects their OAuth apps.
func (s *Service) SetPassword(ctx context.Context, id, password string) error {
	h, err := HashPassword(password, s.o.PasswordMinBytes)
	if err != nil {
		return ValidationError{"password", err.Error()}
	}
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		if _, err := s.userByID(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, password_changed_at = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			h, ms(now), ms(now), id); err != nil {
			return err
		}
		if err := s.revokeUserSessions(ctx, tx, id, "", now); err != nil {
			return err
		}
		if err := s.revokeUserOAuthGrants(ctx, tx, id, now); err != nil {
			return err
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.password.set", TargetKind: "user", TargetID: id})
	})
}

// ChangePassword verifies the current password, sets the new one and ends the
// user's other sessions.
func (s *Service) ChangePassword(ctx context.Context, userID, currentSessionID, current, next string) error {
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return err
	}
	if u.passwordHash.Valid {
		// The current password is a credential check like sign-in: limited
		// the same way, so a hijacked session cannot guess it.
		refund, err := s.reserve(ctx, u.Username)
		if err != nil {
			return err
		}
		if ok, _ := VerifyPassword(u.passwordHash.String, current); !ok {
			s.auditDirect(ctx, audit.Entry{Action: "auth.password.change", Outcome: audit.Failed, TargetKind: "user", TargetID: userID,
				Details: map[string]any{"reason": "wrong_current_password"}})
			return ValidationError{"current_password", "the current password is incorrect"}
		}
		refund()
	} else if !FromContext(ctx).RecentlyAuthenticated(s.now(), s.o.ReauthWindow) {
		return ErrReauthRequired
	}
	h, err := HashPassword(next, s.o.PasswordMinBytes)
	if err != nil {
		return ValidationError{"new_password", err.Error()}
	}
	now := s.now()
	return s.tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, password_changed_at = ?, updated_at = ?, revision = revision + 1 WHERE id = ?`,
			h, ms(now), ms(now), userID); err != nil {
			return err
		}
		if err := s.revokeUserSessions(ctx, tx, userID, currentSessionID, now); err != nil {
			return err
		}
		if currentSessionID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET auth_at = ? WHERE id = ?`, ms(now), currentSessionID); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, now, audit.Entry{Action: "auth.password.change", TargetKind: "user", TargetID: userID})
	})
}
