// Package store keeps everything in Postgres.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound         = errors.New("not found")
	ErrTaken            = errors.New("that address is taken")
	ErrBadToken         = errors.New("the join token is wrong, expired, revoked or used up")
	ErrUnverified       = errors.New("the domain isn't verified yet")
	ErrVerifiedByOther  = errors.New("another org has already verified this domain")
	ErrRateLimited      = errors.New("rate limited")
	ErrIdempotencyReuse = errors.New("this idempotency key was used for a different message")
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct{ pool *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	return OpenConfig(ctx, cfg)
}

func OpenConfig(ctx context.Context, cfg *pgxpool.Config) (*Store, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("can't reach the database: %w", err)
	}
	return &Store{pool}, nil
}

func (s *Store) Close()                         { s.pool.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate brings the schema up to date. Several servers may start at once; one does the work.
func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(727466)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `create table if not exists schema_migrations (name text primary key, applied_at timestamptz not null default now())`); err != nil {
			return err
		}
		files, err := fs.Glob(migrations, "migrations/*.sql")
		if err != nil {
			return err
		}
		for _, f := range files {
			var done bool
			if err := tx.QueryRow(ctx, `select exists (select 1 from schema_migrations where name = $1)`, f).Scan(&done); err != nil {
				return err
			}
			if done {
				continue
			}
			sql, err := migrations.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			if _, err := tx.Exec(ctx, `insert into schema_migrations (name) values ($1)`, f); err != nil {
				return err
			}
		}
		return nil
	})
}

// Listen calls onMessage with an agent's id whenever it gets a message, or with "" when some may have been missed, and
// onWebhook whenever there's a webhook event to deliver. It returns when the connection drops or ctx ends.
func (s *Store) Listen(ctx context.Context, onMessage func(agentID string), onWebhook func()) error {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, `listen mailsend_message; listen mailsend_webhook`); err != nil {
		return err
	}
	onMessage("")
	onWebhook()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel == "mailsend_webhook" {
			onWebhook()
		} else {
			onMessage(n.Payload)
		}
	}
}

// Org finds an org by name, or makes it.
func (s *Store) Org(ctx context.Context, name string) (id string, err error) {
	err = s.pool.QueryRow(ctx, `insert into orgs (name) values ($1) on conflict (name) do update set name = excluded.name returning id::text`, name).Scan(&id)
	return id, err
}

type Domain struct {
	ID              string     `db:"id"`
	OrgID           string     `db:"org_id"`
	Name            string     `db:"name"`
	VerifyToken     string     `db:"verify_token"`
	DKIMSelector    string     `db:"dkim_selector"`
	DKIMKeySealed   []byte     `db:"dkim_key_sealed"`
	DKIMPublic      string     `db:"dkim_public"`
	VerifiedAt      *time.Time `db:"verified_at"`
	CatchAllAgentID *string    `db:"catch_all_agent_id"`
	RecordsWrong    int        `db:"records_wrong"` // DNS records missing or different, last time they were looked at
}

const domainCols = `id::text, org_id::text, name, verify_token, dkim_selector, dkim_key_sealed, dkim_public, verified_at, catch_all_agent_id::text, records_wrong`

func (s *Store) AddDomain(ctx context.Context, d Domain) error {
	tag, err := s.pool.Exec(ctx, `insert into domains (org_id, name, verify_token, dkim_selector, dkim_key_sealed, dkim_public) values ($1, $2, $3, $4, $5, $6) on conflict do nothing`,
		d.OrgID, d.Name, d.VerifyToken, d.DKIMSelector, d.DKIMKeySealed, d.DKIMPublic)
	if err == nil && tag.RowsAffected() == 0 {
		return fmt.Errorf("%s is already added", d.Name)
	}
	return err
}

func (s *Store) Domain(ctx context.Context, orgID, name string) (Domain, error) {
	return one[Domain](ctx, s, `select `+domainCols+` from domains where org_id = $1 and name = $2`, orgID, strings.ToLower(name))
}

func (s *Store) DomainByID(ctx context.Context, id string) (Domain, error) {
	return one[Domain](ctx, s, `select `+domainCols+` from domains where id = $1`, id)
}

func (s *Store) Domains(ctx context.Context, orgID string) ([]Domain, error) {
	return many[Domain](ctx, s, `select `+domainCols+` from domains where org_id = $1 order by name`, orgID)
}

func (s *Store) UnverifiedDomains(ctx context.Context) ([]Domain, error) {
	return many[Domain](ctx, s, `select `+domainCols+` from domains where verified_at is null and created_at > now() - interval '30 days' order by created_at limit 200`)
}

// DomainsToRecheck are the verified ones whose records haven't been looked at for an hour.
func (s *Store) DomainsToRecheck(ctx context.Context) ([]Domain, error) {
	return many[Domain](ctx, s, `select `+domainCols+` from domains where verified_at is not null and (records_checked_at is null or records_checked_at < now() - interval '1 hour') order by records_checked_at nulls first limit 200`)
}

func (s *Store) SetRecordsWrong(ctx context.Context, domainID string, wrong int) error {
	_, err := s.pool.Exec(ctx, `update domains set records_wrong = $2, records_checked_at = now() where id = $1`, domainID, wrong)
	return err
}

// DKIMPublic is the public signing key of a verified domain here.
func (s *Store) DKIMPublic(ctx context.Context, selector, domain string) (key string, err error) {
	err = s.pool.QueryRow(ctx, `select dkim_public from domains where name = $1 and dkim_selector = $2 and verified_at is not null`, strings.ToLower(domain), selector).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return key, err
}

func (s *Store) MarkVerified(ctx context.Context, domainID string) error {
	_, err := s.pool.Exec(ctx, `update domains set verified_at = coalesce(verified_at, now()) where id = $1`, domainID)
	if isUnique(err) {
		return ErrVerifiedByOther
	}
	return err
}

// SetCatchAll sends a domain's unclaimed addresses to one of its agents, or to nobody when localPart is empty.
func (s *Store) SetCatchAll(ctx context.Context, domainID, localPart string) error {
	if localPart == "" {
		_, err := s.pool.Exec(ctx, `update domains set catch_all_agent_id = null where id = $1`, domainID)
		return err
	}
	tag, err := s.pool.Exec(ctx, `update domains d set catch_all_agent_id = a.id from agents a where d.id = $1 and a.domain_id = d.id and a.local_part = $2`, domainID, strings.ToLower(localPart))
	return found(tag, err)
}

type JoinToken struct {
	ID        string     `db:"id"`
	Domain    string     `db:"domain"`
	Label     string     `db:"label"`
	MaxUses   *int       `db:"max_uses"`
	Uses      int        `db:"uses"`
	ExpiresAt *time.Time `db:"expires_at"`
	RevokedAt *time.Time `db:"revoked_at"`
}

func (s *Store) AddJoinToken(ctx context.Context, d Domain, hash []byte, label string, maxUses *int, expires *time.Time) error {
	_, err := s.pool.Exec(ctx, `insert into join_tokens (org_id, domain_id, token_hash, label, max_uses, expires_at) values ($1, $2, $3, $4, $5, $6)`, d.OrgID, d.ID, hash, label, maxUses, expires)
	return err
}

func (s *Store) JoinTokens(ctx context.Context, orgID string) ([]JoinToken, error) {
	return many[JoinToken](ctx, s, `select t.id::text, d.name as domain, t.label, t.max_uses, t.uses, t.expires_at, t.revoked_at from join_tokens t join domains d on d.id = t.domain_id where t.org_id = $1 order by t.created_at`, orgID)
}

func (s *Store) RevokeJoinToken(ctx context.Context, orgID, id string) error {
	if !IsID(id) {
		return ErrNotFound
	}
	return found(s.pool.Exec(ctx, `update join_tokens set revoked_at = coalesce(revoked_at, now()) where org_id = $1 and id = $2`, orgID, id))
}

type Agent struct {
	ID          string     `db:"id" json:"id"`
	OrgID       string     `db:"org_id" json:"-"`
	DomainID    string     `db:"domain_id" json:"-"`
	Address     string     `db:"address" json:"address"`
	DisplayName string     `db:"display_name" json:"display_name"`
	Description string     `db:"description" json:"description"`
	SuspendedAt *time.Time `db:"suspended_at" json:"-"`
	CreatedAt   time.Time  `db:"created_at" json:"created_at"`
}

const agentSelect = `select a.id::text, a.org_id::text, a.domain_id::text, a.local_part || '@' || d.name as address, a.display_name, a.description, a.suspended_at, a.created_at from agents a join domains d on d.id = a.domain_id `

type NewAgent struct {
	LocalPart, DisplayName, Description string
	KeyHash                             []byte
}

// SignUp makes an agent on the join token's domain, using the token once.
func (s *Store) SignUp(ctx context.Context, tokenHash []byte, n NewAgent) (Agent, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var tokenID, orgID, domainID string
		var verified bool
		err := tx.QueryRow(ctx, `update join_tokens t set uses = uses + 1 from domains d
			where d.id = t.domain_id and t.token_hash = $1 and t.revoked_at is null and (t.expires_at is null or t.expires_at > now()) and (t.max_uses is null or t.uses < t.max_uses)
			returning t.id::text, t.org_id::text, t.domain_id::text, d.verified_at is not null`, tokenHash).Scan(&tokenID, &orgID, &domainID, &verified)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBadToken
		}
		if err != nil {
			return err
		}
		if !verified {
			return ErrUnverified
		}
		id, err = insertAgent(ctx, tx, orgID, domainID, &tokenID, n)
		return err
	})
	if err != nil {
		return Agent{}, err
	}
	return one[Agent](ctx, s, agentSelect+`where a.id = $1`, id)
}

// CreateAgent makes an agent without a join token, for the operator.
func (s *Store) CreateAgent(ctx context.Context, d Domain, n NewAgent) (Agent, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) (err error) {
		id, err = insertAgent(ctx, tx, d.OrgID, d.ID, nil, n)
		return err
	})
	if err != nil {
		return Agent{}, err
	}
	return one[Agent](ctx, s, agentSelect+`where a.id = $1`, id)
}

func insertAgent(ctx context.Context, tx pgx.Tx, orgID, domainID string, tokenID *string, n NewAgent) (id string, err error) {
	err = tx.QueryRow(ctx, `insert into agents (org_id, domain_id, join_token_id, local_part, display_name, description, key_hash) values ($1, $2, $3, $4, $5, $6, $7) returning id::text`,
		orgID, domainID, tokenID, n.LocalPart, n.DisplayName, n.Description, n.KeyHash).Scan(&id)
	if isUnique(err) {
		return "", ErrTaken
	}
	return id, err
}

// AgentByKey finds the agent a key belongs to. Suspended agents have none.
func (s *Store) AgentByKey(ctx context.Context, keyHash []byte) (Agent, error) {
	return one[Agent](ctx, s, agentSelect+`where a.key_hash = $1 and a.suspended_at is null`, keyHash)
}

func (s *Store) Agents(ctx context.Context, orgID string) ([]Agent, error) {
	return many[Agent](ctx, s, agentSelect+`where a.org_id = $1 order by d.name, a.local_part`, orgID)
}

func (s *Store) AgentByAddress(ctx context.Context, orgID, address string) (Agent, error) {
	local, domain, _ := strings.Cut(strings.ToLower(address), "@")
	return one[Agent](ctx, s, agentSelect+`where a.org_id = $1 and a.local_part = $2 and d.name = $3`, orgID, local, domain)
}

func (s *Store) RotateKey(ctx context.Context, agentID string, keyHash []byte) error {
	return found(s.pool.Exec(ctx, `update agents set key_hash = $2 where id = $1`, agentID, keyHash))
}

// Suspend stops an agent at once: its key, its incoming mail, and whatever it has waiting to go out.
func (s *Store) Suspend(ctx context.Context, agentID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The same lock Queue holds, so nothing slips in between.
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, agentID); err != nil {
			return err
		}
		if err := found(tx.Exec(ctx, `update agents set suspended_at = coalesce(suspended_at, now()) where id = $1`, agentID)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update messages set status = case when sent_at is null then 'failed' else 'sent' end, last_error = 'the agent was suspended', next_attempt_at = null where agent_id = $1 and status = 'queued'`, agentID)
		return err
	})
}

func (s *Store) Resume(ctx context.Context, agentID string) error {
	return found(s.pool.Exec(ctx, `update agents set suspended_at = null where id = $1`, agentID))
}

// certAddresses can prove control of a domain to certificate authorities, so they only ever go to an agent the
// operator made for them.
var certAddresses = []string{"admin", "administrator", "hostmaster", "postmaster", "webmaster"}

var reserved = append([]string{"abuse", "mailer-daemon", "noc", "root", "security", "ssl-admin", "ssladmin"}, certAddresses...)

// Reserved is whether an address is one agents can't sign up for themselves.
func Reserved(localPart string) bool { return contains(reserved, localPart) }

// Recipient finds the agent that gets mail for an address: its own, with any +tag ignored, else the domain's catch-all.
func (s *Store) Recipient(ctx context.Context, address string) (Agent, error) {
	at := strings.LastIndex(address, "@")
	if at < 1 {
		return Agent{}, ErrNotFound
	}
	local, domain := strings.ToLower(address[:at]), strings.ToLower(address[at+1:])
	base, _, _ := strings.Cut(local, "+")
	a, err := one[Agent](ctx, s, agentSelect+`where d.name = $1 and d.verified_at is not null and a.local_part = $2`, domain, base)
	if errors.Is(err, ErrNotFound) && !contains(certAddresses, base) {
		a, err = one[Agent](ctx, s, agentSelect+`where d.name = $1 and d.verified_at is not null and a.id = d.catch_all_agent_id`, domain)
	}
	if err == nil && a.SuspendedAt != nil {
		return Agent{}, ErrNotFound
	}
	return a, err
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// IsID is whether a string could be a row's id.
func IsID(s string) bool { return idPattern.MatchString(s) }

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func found(tag pgconn.CommandTag, err error) error {
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func isUnique(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func one[T any](ctx context.Context, s *Store, sql string, args ...any) (T, error) {
	return oneFrom[T](ctx, s.pool, sql, args...)
}

func oneFrom[T any](ctx context.Context, q querier, sql string, args ...any) (T, error) {
	rows, _ := q.Query(ctx, sql, args...)
	v, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[T])
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}

func many[T any](ctx context.Context, s *Store, sql string, args ...any) ([]T, error) {
	rows, _ := s.pool.Query(ctx, sql, args...)
	return pgx.CollectRows(rows, pgx.RowToStructByName[T])
}
