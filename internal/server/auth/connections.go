package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A flow contains only provider-verified identity data. Only the digest of the
// independent browser cookie is persisted. OAuth callbacks have their own nonce.
type ConnectionProof struct {
	Provider uuid.UUID
	Name     string
	Identity ExternalIdentity
}

type ConnectionFlow struct {
	Mode, Stage, ReturnTo    string
	SessionBinding           string
	SessionID, Owner, Remove uuid.UUID
	Source, Target           ConnectionProof
	TargetUser               User
	NextProvider             string
	Attempt                  uuid.UUID
	Revision                 int
	ViewID                   uuid.UUID
	Removal                  *LoginMethod
}

type LoginMethod struct {
	ID       uuid.UUID `json:"id"`
	Provider string    `json:"provider"`
	Subject  string    `json:"subject"`
	Account  string    `json:"account,omitempty"`
}

// AccountLabel is display metadata. Ownership is identified by provider, issuer and subject.
func (ext ExternalIdentity) AccountLabel(kind string) string {
	login, name := strings.TrimSpace(ext.Login), strings.TrimSpace(ext.DisplayName)
	if kind == "github-oauth" && login != "" {
		return "@" + login
	}
	if name != "" && name != ext.Subject {
		return name
	}
	return login
}

// A connection proof retains only normalized display fields, even when the provider
// returned additional claims. Store these using the same keys as a regular login.
func (ext ExternalIdentity) connectionClaims(kind string) (json.RawMessage, error) {
	claims := make(map[string]string)
	if name := strings.TrimSpace(ext.DisplayName); name != "" {
		claims["name"] = name
	}
	if login := strings.TrimSpace(ext.Login); login != "" {
		key := "preferred_username"
		if kind == "github-oauth" {
			key = "login"
		}
		claims[key] = login
	}
	return json.Marshal(claims)
}

func (s *IdentityService) LoginMethods(ctx context.Context, user uuid.UUID) ([]LoginMethod, error) {
	rows, err := s.pool.Query(ctx, `SELECT i.id, p.name, i.subject, p.kind,
		CASE WHEN p.kind='github-oauth' AND jsonb_typeof(i.claims->'login')='string' THEN i.claims->>'login'
		     WHEN p.kind='oidc' AND jsonb_typeof(i.claims->'preferred_username')='string' THEN i.claims->>'preferred_username'
		     ELSE '' END,
		CASE WHEN jsonb_typeof(i.claims->'name')='string' THEN i.claims->>'name' ELSE '' END
		FROM identities i JOIN auth_providers p ON p.id=i.provider_id
		WHERE i.user_id=$1 ORDER BY p.name,i.created_at`, user)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LoginMethod, error) {
		var method LoginMethod
		var kind string
		var ext ExternalIdentity
		err := row.Scan(&method.ID, &method.Provider, &ext.Subject, &kind, &ext.Login, &ext.DisplayName)
		method.Subject, method.Account = ext.Subject, ext.AccountLabel(kind)
		return method, err
	})
}

func flowDigest(token string) []byte {
	digest := sha256.Sum256([]byte(token))
	return digest[:]
}

func (s *IdentityService) StartConnection(ctx context.Context, f ConnectionFlow) (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(secret[:])
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM account_connection_flows WHERE expires_at<=now()`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO account_connection_flows(token_hash,state,expires_at) VALUES($1,$2,now()+interval '10 minutes')`, flowDigest(token), f)
		return err
	})
	return token, err
}

func (s *IdentityService) ReadConnection(ctx context.Context, token string) (ConnectionFlow, error) {
	var f ConnectionFlow
	err := s.pool.QueryRow(ctx, `SELECT state FROM account_connection_flows WHERE token_hash=$1 AND expires_at>clock_timestamp()`, flowDigest(token)).Scan(&f)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrExpiredCredential
	}
	return f, err
}

// UpdateConnection consumes a completed flow in the same transaction as its
// account and session changes. After locking an owner, eligibility and revocation
// must see writers that committed while the flow was waiting for that lock.
func (s *IdentityService) UpdateConnection(ctx context.Context, token string, change func(pgx.Tx, *ConnectionFlow) error) error {
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var f ConnectionFlow
		key := flowDigest(token)
		err := tx.QueryRow(ctx, `SELECT state FROM account_connection_flows WHERE token_hash=$1 AND expires_at>clock_timestamp() FOR UPDATE`, key).Scan(&f)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrExpiredCredential
		}
		if err != nil {
			return err
		}
		if err = change(tx, &f); err != nil {
			return err
		}
		if f.Stage == "done" {
			_, err = tx.Exec(ctx, `DELETE FROM account_connection_flows WHERE token_hash=$1`, key)
		} else {
			f.Revision++
			_, err = tx.Exec(ctx, `UPDATE account_connection_flows SET state=$2 WHERE token_hash=$1`, key, f)
		}
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01" || pgErr.Code == "23505") {
		return ErrConflict
	}
	return err
}

func proofProvider(ctx context.Context, tx pgx.Tx, p ConnectionProof) (Provider, error) {
	var provider Provider
	err := tx.QueryRow(ctx, `SELECT id,name,kind,issuer,enabled FROM auth_providers WHERE id=$1 AND name=$2 AND issuer=$3 AND enabled FOR SHARE`, p.Provider, p.Name, p.Identity.Issuer).Scan(&provider.ID, &provider.Name, &provider.Kind, &provider.Issuer, &provider.Enabled)
	if errors.Is(err, pgx.ErrNoRows) || p.Identity.Subject == "" {
		return provider, ErrInvalidCredential
	}
	return provider, err
}

func ConnectionOwner(ctx context.Context, tx pgx.Tx, p ConnectionProof) (User, error) {
	var u User
	err := tx.QueryRow(ctx, `SELECT u.id,u.login,u.status FROM identities i JOIN users u ON u.id=i.user_id WHERE i.provider_id=$1 AND i.issuer=$2 AND i.subject=$3 FOR UPDATE OF i,u`, p.Provider, p.Identity.Issuer, p.Identity.Subject).Scan(&u.ID, &u.Login, &u.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	if err == nil && u.Status != "active" {
		return u, ErrDisabledAccount
	}
	return u, err
}

func (s *IdentityService) FinishConnection(ctx context.Context, tx pgx.Tx, f *ConnectionFlow, requestID string) (User, error) {
	source, err := proofProvider(ctx, tx, f.Source)
	if err != nil {
		return User{}, err
	}
	ext := f.Source.Identity
	ext.Claims, err = ext.connectionClaims(source.Kind)
	if err != nil {
		return User{}, err
	}
	if f.SessionID != uuid.Nil {
		var valid bool
		err = tx.QueryRow(ctx, `SELECT true FROM sessions WHERE id=$1 AND user_id=$2 AND revoked_at IS NULL AND least(idle_expires_at,absolute_expires_at)>clock_timestamp() FOR UPDATE`, f.SessionID, f.Owner).Scan(&valid)
		if errors.Is(err, pgx.ErrNoRows) {
			return User{}, ErrInvalidCredential
		}
		if err != nil {
			return User{}, err
		}
	}
	if f.Mode == "create" && f.Stage == "choose" {
		var u User
		err = s.resolveInTx(ctx, tx, source, ext, createOnly, &u)
		return u, err
	}
	if f.Stage != "confirm" {
		return User{}, ErrInvalidState
	}
	targetProvider, err := proofProvider(ctx, tx, f.Target)
	if err != nil {
		return User{}, err
	}
	target, err := ConnectionOwner(ctx, tx, f.Target)
	if err != nil {
		return User{}, err
	}
	if target.ID != f.TargetUser.ID {
		return User{}, ErrConflict
	}
	if (f.Mode == "add" || f.Mode == "unlink") && target.ID != f.Owner {
		return User{}, ErrConflict
	}
	switch f.Mode {
	case "link", "add":
		owner, err := ConnectionOwner(ctx, tx, f.Source)
		if err == nil {
			if owner.ID == target.ID {
				return target, nil
			}
			return User{}, ErrConflict
		}
		if !errors.Is(err, ErrNotFound) {
			return User{}, err
		}
		return target, linkInTx(ctx, tx, target.ID, target.ID, source, ext, requestID, ext.Claims)
	case "migrate":
		owner, err := ConnectionOwner(ctx, tx, f.Source)
		if err != nil {
			return User{}, err
		}
		if owner.ID != f.Owner || owner.ID == target.ID {
			return User{}, ErrConflict
		}
		if err := emptyAccount(ctx, tx, owner.ID); err != nil {
			return User{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE users SET status='disabled',profile_identity_id=NULL,representation_version=representation_version+1,updated_at=now() WHERE id=$1`, owner.ID); err != nil {
			return User{}, err
		}
		var moved uuid.UUID
		err = tx.QueryRow(ctx, `UPDATE identities SET user_id=$2,claims=claims || $3::jsonb,
			representation_version=representation_version+1,updated_at=now() WHERE user_id=$1 RETURNING id`, owner.ID, target.ID, ext.Claims).Scan(&moved)
		if err != nil {
			return User{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE sessions SET revoked_at=GREATEST(clock_timestamp(),created_at) WHERE user_id=$1 AND revoked_at IS NULL`, owner.ID); err != nil {
			return User{}, err
		}
		meta, err := json.Marshal(map[string]uuid.UUID{"source_user_id": owner.ID, "target_user_id": target.ID})
		if err != nil {
			return User{}, err
		}
		return target, insertAudit(ctx, tx, target.ID, "user:"+target.ID.String(), "identity.migrate", "identity", moved, requestID, meta)
	case "unlink":
		// The retained identity was proved and its owner locked in this transaction.
		var retained uuid.UUID
		proof := f.Target.Identity
		claims, err := proof.connectionClaims(targetProvider.Kind)
		if err != nil {
			return User{}, err
		}
		err = tx.QueryRow(ctx, `UPDATE identities SET avatar_url=NULLIF($5,''), claims=claims || $6::jsonb,
			representation_version=representation_version+1, updated_at=now()
			WHERE provider_id=$1 AND issuer=$2 AND subject=$3 AND user_id=$4 RETURNING id`,
			f.Target.Provider, proof.Issuer, proof.Subject, target.ID, NormalizeExternalAvatarURL(proof.AvatarURL), claims).Scan(&retained)
		if err != nil {
			return User{}, err
		}
		if retained == f.Remove {
			return User{}, ErrConflict
		}
		if _, err = tx.Exec(ctx, `UPDATE users SET profile_identity_id=$2,
			display_name=coalesce(nullif($4,''),nullif($5,''),login), email=$6,
			representation_version=representation_version+1, updated_at=now()
			WHERE id=$1 AND profile_identity_id=$3`,
			target.ID, retained, f.Remove, strings.TrimSpace(proof.DisplayName), strings.TrimSpace(proof.Login), proof.Email); err != nil {
			return User{}, err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM identities WHERE user_id=$1 AND id=$2`, target.ID, f.Remove)
		if err != nil {
			return User{}, err
		}
		if tag.RowsAffected() != 1 {
			return User{}, ErrConflict
		}
		if _, err = tx.Exec(ctx, `UPDATE sessions SET revoked_at=GREATEST(clock_timestamp(),created_at) WHERE user_id=$1 AND revoked_at IS NULL`, target.ID); err != nil {
			return User{}, err
		}
		return target, insertAudit(ctx, tx, target.ID, "user:"+target.ID.String(), "identity.unlink", "identity", f.Remove, requestID, nil)
	default:
		return User{}, ErrInvalidState
	}
}

// Follow every foreign key to users, including credentials, grants, authorship
// and future business tables. Only login-side bookkeeping can remain behind.
func emptyAccount(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var empty bool
	err := tx.QueryRow(ctx, `SELECT nickname IS NULL AND notification_email IS NULL AND
		(SELECT count(*) FROM identities WHERE user_id=$1)=1 AND NOT EXISTS(
		SELECT 1 FROM audit_events WHERE (actor_user_id=$1 OR (resource_type='user' AND resource_id=$1)) AND action NOT IN ('session.create','session.rotate','session.revoke'))
		FROM users WHERE id=$1`, id).Scan(&empty)
	if err != nil {
		return err
	}
	if !empty {
		return ErrConflict
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT n.nspname,c.relname,a.attname FROM pg_constraint k JOIN pg_class c ON c.oid=k.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=ANY(k.conkey)
		WHERE k.contype='f' AND k.confrelid='users'::regclass AND k.conrelid NOT IN ('identities'::regclass,'sessions'::regclass,'audit_events'::regclass)`)
	if err != nil {
		return err
	}
	type ref struct{ Schema, Table, Column string }
	refs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	for _, ref := range refs {
		query := fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM %s WHERE %s=$1)", pgx.Identifier{ref.Schema, ref.Table}.Sanitize(), pgx.Identifier{ref.Column}.Sanitize())
		var used bool
		if err := tx.QueryRow(ctx, query, id).Scan(&used); err != nil {
			return err
		}
		if used {
			return ErrConflict
		}
	}
	return nil
}
