package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// AgentCredential is a public key enrolled through a one-time join token.
type AgentCredential struct {
	AgentID          string
	PublicKey        []byte
	Host             string
	SessionID        string
	SessionExpiresAt time.Time
	EnrolledAt       time.Time
	RevokedAt        time.Time
}

// AgentEnrollment is the input to EnrollAgentCredential.
type AgentEnrollment struct {
	TokenHash        [32]byte
	AgentID          string
	PublicKey        []byte
	Host             string
	SessionID        string
	SessionExpiresAt time.Time
	Now              time.Time
}

var (
	// ErrJoinTokenRejected covers unknown, expired, misassigned, or already
	// consumed join tokens. Callers should not distinguish the cases.
	ErrJoinTokenRejected = errors.New("storage: join token rejected")
	// ErrAgentRevoked means the credential was revoked and cannot re-enroll.
	ErrAgentRevoked = errors.New("storage: agent credential revoked")
	// ErrAgentAlreadyEnrolled means an active credential exists; re-enrollment
	// would silently replace its key and session, so it is refused.
	ErrAgentAlreadyEnrolled = errors.New("storage: agent already enrolled")
)

// CreateAgentJoinToken stores the hash of a one-time enrollment token.
func (s *Store) CreateAgentJoinToken(ctx context.Context, tokenHash [32]byte, agentID string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_join_tokens (token_hash, agent_id, expires_at, used_at)
		VALUES (?, ?, ?, 0)`, tokenHash[:], agentID, expires.UTC().Unix())
	if err != nil {
		return fmt.Errorf("storage: create join token: %w", err)
	}
	return nil
}

// EnrollAgentCredential consumes a one-time join token and binds the agent's
// public key and first session in one transaction.
func (s *Store) EnrollAgentCredential(ctx context.Context, in AgentEnrollment) error {
	if in.AgentID == "" || len(in.PublicKey) == 0 || in.SessionID == "" {
		return errors.New("storage: incomplete enrollment")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: enroll: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE agent_join_tokens SET used_at = ?
		WHERE token_hash = ? AND agent_id = ? AND used_at = 0 AND expires_at > ?`,
		in.Now.UTC().Unix(), in.TokenHash[:], in.AgentID, in.Now.UTC().Unix())
	if err != nil {
		return fmt.Errorf("storage: enroll: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("storage: enroll: %w", err)
	} else if n != 1 {
		return ErrJoinTokenRejected
	}

	// A token is checked before the credential row so an unknown or consumed
	// token is always reported as a rejected token. Any error below rolls the
	// token consumption back.
	var revokedAt int64
	err = tx.QueryRowContext(ctx, `SELECT revoked_at FROM agent_credentials WHERE agent_id = ?`, in.AgentID).Scan(&revokedAt)
	switch {
	case err == nil:
		if revokedAt != 0 {
			return ErrAgentRevoked
		}
		return ErrAgentAlreadyEnrolled
	case errors.Is(err, sql.ErrNoRows):
	default:
		return fmt.Errorf("storage: enroll: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO agent_credentials
			(agent_id, public_key, host, session_id, session_expires_at, enrolled_at, revoked_at)
		VALUES (?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(agent_id) DO UPDATE SET
			public_key = excluded.public_key,
			host = excluded.host,
			session_id = excluded.session_id,
			session_expires_at = excluded.session_expires_at,
			enrolled_at = excluded.enrolled_at`,
		in.AgentID, in.PublicKey, in.Host, in.SessionID, in.SessionExpiresAt.UTC().Unix(), in.Now.UTC().Unix())
	if err != nil {
		return fmt.Errorf("storage: enroll: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: enroll: %w", err)
	}
	return nil
}

// AgentCredential returns the enrolled credential for agentID.
func (s *Store) AgentCredential(ctx context.Context, agentID string) (AgentCredential, bool, error) {
	var (
		c                 AgentCredential
		enrolledAt, revAt int64
		expiresAt         int64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT agent_id, public_key, host, session_id, session_expires_at, enrolled_at, revoked_at
		FROM agent_credentials WHERE agent_id = ?`, agentID).
		Scan(&c.AgentID, &c.PublicKey, &c.Host, &c.SessionID, &expiresAt, &enrolledAt, &revAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentCredential{}, false, nil
	}
	if err != nil {
		return AgentCredential{}, false, fmt.Errorf("storage: agent credential: %w", err)
	}
	if expiresAt > 0 {
		c.SessionExpiresAt = time.Unix(expiresAt, 0).UTC()
	}
	c.EnrolledAt = time.Unix(enrolledAt, 0).UTC()
	if revAt != 0 {
		c.RevokedAt = time.Unix(revAt, 0).UTC()
	}
	return c, true, nil
}

// UpdateAgentSession records a renewed session id and expiry. It returns
// false when the credential does not exist or has been revoked.
func (s *Store) UpdateAgentSession(ctx context.Context, agentID, sessionID string, expires time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE agent_credentials SET session_id = ?, session_expires_at = ?
		WHERE agent_id = ? AND revoked_at = 0`,
		sessionID, expires.UTC().Unix(), agentID)
	if err != nil {
		return false, fmt.Errorf("storage: update agent session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: update agent session: %w", err)
	}
	return n == 1, nil
}

// RevokeAgent marks one enrolled credential revoked.
func (s *Store) RevokeAgent(ctx context.Context, agentID string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE agent_credentials SET revoked_at = ? WHERE agent_id = ? AND revoked_at = 0`,
		at.UTC().Unix(), agentID)
	if err != nil {
		return false, fmt.Errorf("storage: revoke agent: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: revoke agent: %w", err)
	}
	return n == 1, nil
}

// RevokeAgentHost revokes every enrolled credential on a host.
func (s *Store) RevokeAgentHost(ctx context.Context, host string, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE agent_credentials SET revoked_at = ? WHERE host = ? AND revoked_at = 0`,
		at.UTC().Unix(), host)
	if err != nil {
		return 0, fmt.Errorf("storage: revoke agent host: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("storage: revoke agent host: %w", err)
	}
	return n, nil
}
