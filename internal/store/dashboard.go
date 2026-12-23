package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What the dashboard needs: settings, sign-in, and views across all of an org's agents.

// Setting is a setting's sealed value, or ErrNotFound.
func (s *Store) Setting(ctx context.Context, key string) (sealed []byte, err error) {
	err = s.pool.QueryRow(ctx, `select value_sealed from settings where key = $1`, key).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return sealed, err
}

func (s *Store) SetSetting(ctx context.Context, key string, sealed []byte) error {
	_, err := s.pool.Exec(ctx, `insert into settings (key, value_sealed) values ($1, $2) on conflict (key) do update set value_sealed = excluded.value_sealed, updated_at = now()`, key, sealed)
	return err
}

func (s *Store) AddSession(ctx context.Context, hash []byte, expires time.Time) error {
	_, err := s.pool.Exec(ctx, `with old as (delete from dashboard_sessions where expires_at < now()) insert into dashboard_sessions (token_hash, expires_at) values ($1, $2)`, hash, expires)
	return err
}

func (s *Store) HasSession(ctx context.Context, hash []byte) (ok bool, err error) {
	err = s.pool.QueryRow(ctx, `select exists (select 1 from dashboard_sessions where token_hash = $1 and expires_at > now())`, hash).Scan(&ok)
	return ok, err
}

func (s *Store) DeleteSession(ctx context.Context, hash []byte) error {
	_, err := s.pool.Exec(ctx, `delete from dashboard_sessions where token_hash = $1`, hash)
	return err
}

// DeleteOtherSessions signs everyone else out.
func (s *Store) DeleteOtherSessions(ctx context.Context, keep []byte) error {
	_, err := s.pool.Exec(ctx, `delete from dashboard_sessions where token_hash <> $1`, keep)
	return err
}

func (s *Store) AddLoginLink(ctx context.Context, hash []byte, expires time.Time) error {
	_, err := s.pool.Exec(ctx, `with old as (delete from dashboard_links where expires_at < now()) insert into dashboard_links (code_hash, expires_at) values ($1, $2)`, hash, expires)
	return err
}

// UseLoginLink is whether a code is good, which it is once.
func (s *Store) UseLoginLink(ctx context.Context, hash []byte) (bool, error) {
	tag, err := s.pool.Exec(ctx, `delete from dashboard_links where code_hash = $1 and expires_at > now()`, hash)
	return tag.RowsAffected() == 1, err
}

func (s *Store) DomainInOrg(ctx context.Context, orgID, id string) (Domain, error) {
	if !IsID(id) {
		return Domain{}, ErrNotFound
	}
	return one[Domain](ctx, s, `select `+domainCols+` from domains where org_id = $1 and id = $2`, orgID, id)
}

var ErrDomainInUse = errors.New("the domain has agents")

// DeleteDomain removes a domain nobody has signed up on, such as one that was mistyped.
func (s *Store) DeleteDomain(ctx context.Context, orgID, id string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var agents int
		if err := tx.QueryRow(ctx, `select (select count(*) from agents where domain_id = d.id) from domains d where d.org_id = $1 and d.id = $2 for update`, orgID, id).Scan(&agents); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if agents > 0 {
			return ErrDomainInUse
		}
		if _, err := tx.Exec(ctx, `delete from join_tokens where domain_id = $1`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `delete from domains where id = $1`, id)
		return err
	})
}

func (s *Store) AgentInOrg(ctx context.Context, orgID, id string) (Agent, error) {
	if !IsID(id) {
		return Agent{}, ErrNotFound
	}
	return one[Agent](ctx, s, agentSelect+`where a.org_id = $1 and a.id = $2`, orgID, id)
}

// AgentRow is an agent with how busy it's been.
type AgentRow struct {
	ID          string     `db:"id"`
	DomainID    string     `db:"domain_id"`
	Address     string     `db:"address"`
	DisplayName string     `db:"display_name"`
	Description string     `db:"description"`
	SuspendedAt *time.Time `db:"suspended_at"`
	CreatedAt   time.Time  `db:"created_at"`
	CatchAll    bool       `db:"catch_all"`
	Received    int        `db:"received"`
	Sent        int        `db:"sent"`
	Unread      int        `db:"unread"`
	LastAt      *time.Time `db:"last_at"`
}

const agentRows = `select a.id::text, a.domain_id::text, a.local_part || '@' || d.name as address, a.display_name, a.description, a.suspended_at, a.created_at,
	coalesce(d.catch_all_agent_id = a.id, false) as catch_all, coalesce(m.received, 0)::int as received, coalesce(m.sent, 0)::int as sent, coalesce(m.unread, 0)::int as unread, m.last_at
	from agents a join domains d on d.id = a.domain_id left join (
		select agent_id, count(*) filter (where direction = 'in') as received, count(*) filter (where direction = 'out') as sent, count(*) filter (where direction = 'in' and read_at is null) as unread, max(created_at) as last_at
		from messages where org_id = $1 group by agent_id) m on m.agent_id = a.id where a.org_id = $1 `

func (s *Store) AgentRows(ctx context.Context, orgID string) ([]AgentRow, error) {
	return many[AgentRow](ctx, s, agentRows+`order by coalesce(m.last_at, a.created_at) desc`, orgID)
}

func (s *Store) AgentRow(ctx context.Context, orgID, id string) (AgentRow, error) {
	if !IsID(id) {
		return AgentRow{}, ErrNotFound
	}
	return one[AgentRow](ctx, s, agentRows+`and a.id = $2`, orgID, id)
}

// Email is a message as listed across agents.
type Email struct {
	ID             string    `db:"id"`
	Seq            int64     `db:"seq"`
	AgentID        string    `db:"agent_id"`
	Agent          string    `db:"agent"`
	Direction      string    `db:"direction"`
	Status         string    `db:"status"`
	From           string    `db:"from_addr"`
	FromName       string    `db:"from_name"`
	To             []string  `db:"to_addrs"`
	Subject        string    `db:"subject"`
	Automated      bool      `db:"automated"`
	SenderVerified bool      `db:"sender_verified"`
	Refused        int       `db:"refused"`
	Reason         string    `db:"reason"` // the first one's, if it failed
	Attachments    int       `db:"attachments"`
	CreatedAt      time.Time `db:"created_at"`
}

type EmailFilter struct {
	AgentID   string
	Direction string // in, out or empty for both
	Status    string
	Search    string // in the subject or anyone's address
	Before    int64
	Limit     int
}

// Emails lists an org's messages, newest first.
func (s *Store) Emails(ctx context.Context, orgID string, f EmailFilter) ([]Email, error) {
	search := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(f.Search) + "%"
	return many[Email](ctx, s, `select m.id::text, m.seq, m.agent_id::text, a.local_part || '@' || d.name as agent, m.direction, m.status, m.from_addr, m.from_name, m.to_addrs, m.subject, m.automated, m.sender_verified,
		cardinality(m.refused) as refused, case when m.status = 'failed' then coalesce(m.refused[1], m.last_error, '') else '' end as reason, (select count(*)::int from attachments t where t.message_id = m.id) as attachments, m.created_at
		from messages m join agents a on a.id = m.agent_id join domains d on d.id = a.domain_id
		where m.org_id = $1 and ($2 = '' or m.agent_id::text = $2) and ($3 = '' or m.direction = $3) and ($4 = '' or m.status = $4) and ($5 = 0 or m.seq < $5)
			and ($6 = '%%' or m.subject ilike $6 or m.from_addr ilike $6 or m.from_name ilike $6 or array_to_string(m.to_addrs || m.cc_addrs || m.delivered_to, ' ') ilike $6)
		order by m.seq desc limit $7`, orgID, f.AgentID, f.Direction, f.Status, f.Before, search, f.Limit)
}

// EmailAgent is the agent a message in this org belongs to.
func (s *Store) EmailAgent(ctx context.Context, orgID, messageID string) (Agent, error) {
	if !IsID(messageID) {
		return Agent{}, ErrNotFound
	}
	return one[Agent](ctx, s, agentSelect+`join messages m on m.agent_id = a.id where a.org_id = $1 and m.id = $2`, orgID, messageID)
}

type Day struct {
	Date     time.Time `db:"date"`
	Received int       `db:"received"`
	Sent     int       `db:"sent"`
}

// Days counts mail for each of the last n days, today included, in the time zone given.
func (s *Store) Days(ctx context.Context, orgID, zone string, n int) ([]Day, error) {
	return many[Day](ctx, s, `with days as (select generate_series((now() at time zone $2)::date - ($3::int - 1), (now() at time zone $2)::date, interval '1 day')::date as date)
		select days.date::timestamp as date, count(m.id) filter (where m.direction = 'in')::int as received, count(m.id) filter (where m.direction = 'out')::int as sent
		from days left join messages m on m.org_id = $1 and m.created_at > now() - make_interval(days => $3::int + 1) and (m.created_at at time zone $2)::date = days.date
		group by days.date order by days.date`, orgID, zone, n)
}

// Totals are how things stand in an org.
type Totals struct {
	Domains  int `db:"domains"`
	Verified int `db:"verified"`
	Agents   int `db:"agents"`
	Tokens   int `db:"tokens"` // that can still be used
	Messages int `db:"messages"`
	Queued   int `db:"queued"`
	Failed   int `db:"failed"`
}

func (s *Store) Totals(ctx context.Context, orgID string) (Totals, error) {
	return one[Totals](ctx, s, `select (select count(*) from domains where org_id = $1)::int as domains, (select count(*) from domains where org_id = $1 and verified_at is not null)::int as verified,
		(select count(*) from agents where org_id = $1)::int as agents, (select count(*) from join_tokens where org_id = $1 and revoked_at is null and (expires_at is null or expires_at > now()) and (max_uses is null or uses < max_uses))::int as tokens,
		(select count(*) from messages where org_id = $1)::int as messages, (select count(*) from messages where org_id = $1 and status = 'queued')::int as queued,
		(select count(*) from messages where org_id = $1 and status = 'failed' and created_at > now() - interval '14 days')::int as failed`, orgID)
}

// WebhookRow is a webhook with whose it is and how its last delivery went.
type WebhookRow struct {
	ID         string     `db:"id"`
	AgentID    string     `db:"agent_id"`
	Agent      string     `db:"agent"`
	URL        string     `db:"url"`
	Events     []string   `db:"events"`
	CreatedAt  time.Time  `db:"created_at"`
	LastStatus string     `db:"last_status"` // empty before the first
	LastAt     *time.Time `db:"last_at"`
}

const webhookRows = `select w.id::text, w.agent_id::text, a.local_part || '@' || d.name as agent, w.url, w.events, w.created_at, coalesce(l.status, '') as last_status, l.created_at as last_at
	from webhooks w join agents a on a.id = w.agent_id join domains d on d.id = a.domain_id
	left join lateral (select status, created_at from webhook_deliveries where webhook_id = w.id order by created_at desc limit 1) l on true where w.org_id = $1 `

func (s *Store) WebhookRows(ctx context.Context, orgID string) ([]WebhookRow, error) {
	return many[WebhookRow](ctx, s, webhookRows+`order by w.created_at desc`, orgID)
}

func (s *Store) WebhookRow(ctx context.Context, orgID, id string) (WebhookRow, error) {
	if !IsID(id) {
		return WebhookRow{}, ErrNotFound
	}
	return one[WebhookRow](ctx, s, webhookRows+`and w.id = $2`, orgID, id)
}
