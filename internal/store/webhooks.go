package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// What webhooks can be told about.
const (
	MessageReceived = "message.received"
	MessageSent     = "message.sent"
	MessageFailed   = "message.failed"
	// WebhookTest is only sent when asked for.
	WebhookTest = "webhook.test"
)

var Events = []string{MessageReceived, MessageSent, MessageFailed}

const maxWebhooks = 10

var ErrTooManyWebhooks = errors.New("an agent can have at most 10 webhooks")

type Webhook struct {
	ID        string    `db:"id" json:"id"`
	URL       string    `db:"url" json:"url"`
	Events    []string  `db:"events" json:"events"`
	CreatedAt time.Time `db:"created_at" json:"created_at"`
}

const webhookCols = `id::text, url, events, created_at`

func (s *Store) AddWebhook(ctx context.Context, a Agent, url string, events []string, secretSealed []byte) (w Webhook, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockAgent(ctx, tx, a.ID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `select count(*) from webhooks where agent_id = $1`, a.ID).Scan(&n); err != nil {
			return err
		}
		if n >= maxWebhooks {
			return ErrTooManyWebhooks
		}
		w, err = oneFrom[Webhook](ctx, tx, `insert into webhooks (org_id, agent_id, url, events, secret_sealed) values ($1, $2, $3, $4, $5) returning `+webhookCols, a.OrgID, a.ID, url, events, secretSealed)
		return err
	})
	return w, err
}

func (s *Store) Webhooks(ctx context.Context, agentID string) ([]Webhook, error) {
	return many[Webhook](ctx, s, `select `+webhookCols+` from webhooks where agent_id = $1 order by created_at`, agentID)
}

func (s *Store) DeleteWebhook(ctx context.Context, agentID, id string) error {
	if !IsID(id) {
		return ErrNotFound
	}
	return found(s.pool.Exec(ctx, `delete from webhooks where agent_id = $1 and id = $2`, agentID, id))
}

// emit queues an event for each of an agent's webhooks that wants it.
func emit(ctx context.Context, tx pgx.Tx, agentID, messageID, event string) error {
	tag, err := tx.Exec(ctx, `insert into webhook_deliveries (webhook_id, type, message_id) select id, $2, $3 from webhooks where agent_id = $1 and $2 = any(events)`, agentID, event, messageID)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return notifyWebhooks(ctx, tx)
}

func notifyWebhooks(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `select pg_notify('mailsend_webhook', '')`)
	return err
}

type Delivery struct {
	ID          string     `db:"id" json:"id"`
	Type        string     `db:"type" json:"type"`
	MessageID   *string    `db:"message_id" json:"message_id,omitempty"`
	Status      string     `db:"status" json:"status"`
	Attempts    int        `db:"attempts" json:"attempts"`
	NextAttempt *time.Time `db:"next_attempt_at" json:"next_attempt_at,omitempty"`
	LastStatus  *int       `db:"last_status" json:"last_status,omitempty"`
	LastError   *string    `db:"last_error" json:"last_error,omitempty"`
	DeliveredAt *time.Time `db:"delivered_at" json:"delivered_at,omitempty"`
	CreatedAt   time.Time  `db:"created_at" json:"created_at"`
}

const deliveryCols = `d.id::text, d.type, d.message_id::text, d.status, d.attempts, d.next_attempt_at, d.last_status, d.last_error, d.delivered_at, d.created_at`

// Deliveries are a webhook's latest hundred, newest first.
func (s *Store) Deliveries(ctx context.Context, agentID, webhookID string) ([]Delivery, error) {
	if !IsID(webhookID) {
		return nil, ErrNotFound
	}
	if _, err := one[Webhook](ctx, s, `select `+webhookCols+` from webhooks where agent_id = $1 and id = $2`, agentID, webhookID); err != nil {
		return nil, err
	}
	return many[Delivery](ctx, s, `select `+deliveryCols+` from webhook_deliveries d where d.webhook_id = $1 order by d.created_at desc limit 100`, webhookID)
}

// TestWebhook queues an event that's about nothing, to see whether a webhook works.
func (s *Store) TestWebhook(ctx context.Context, agentID, webhookID string) (Delivery, error) {
	return s.queueDelivery(ctx, `with d as (insert into webhook_deliveries (webhook_id, type) select id, '`+WebhookTest+`' from webhooks where agent_id = $1 and id = $2 returning *) select `+deliveryCols+` from d`, agentID, webhookID)
}

// RetryDelivery sends an event again, from the start of its schedule.
func (s *Store) RetryDelivery(ctx context.Context, agentID, webhookID, id string) (Delivery, error) {
	return s.queueDelivery(ctx, `update webhook_deliveries d set status = 'pending', attempts = 0, next_attempt_at = now(), delivered_at = null from webhooks w
		where w.id = d.webhook_id and w.agent_id = $1 and w.id = $2 and d.id = $3 returning `+deliveryCols, agentID, webhookID, id)
}

func (s *Store) queueDelivery(ctx context.Context, sql string, ids ...any) (d Delivery, err error) {
	for _, id := range ids {
		if !IsID(id.(string)) {
			return d, ErrNotFound
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if d, err = oneFrom[Delivery](ctx, tx, sql, ids...); err != nil {
			return err
		}
		return notifyWebhooks(ctx, tx)
	})
	return d, err
}

// WebhookJob is an event to deliver, with what to say in it.
type WebhookJob struct {
	ID           string    `db:"id"`
	WebhookID    string    `db:"webhook_id"`
	AgentID      string    `db:"agent_id"`
	URL          string    `db:"url"`
	SecretSealed []byte    `db:"secret_sealed"`
	Type         string    `db:"type"`
	CreatedAt    time.Time `db:"created_at"`
	Attempts     int       `db:"attempts"`
	Address      string    `db:"address"`
	MessageID    *string   `db:"message_id"`
	ThreadID     *string   `db:"thread_id"`
	Seq          *int64    `db:"seq"`
}

// ClaimWebhook takes the next event due, or ErrNotFound, passing over the webhooks in busy. It's due again after a
// minute, in case this server stops midway.
func (s *Store) ClaimWebhook(ctx context.Context, busy []string) (WebhookJob, error) {
	return one[WebhookJob](ctx, s, `with next as (
			select d.id from webhook_deliveries d join webhooks w on w.id = d.webhook_id join agents a on a.id = w.agent_id
			where d.status = 'pending' and d.next_attempt_at <= now() and a.suspended_at is null and d.webhook_id <> all($1::uuid[])
			order by d.next_attempt_at limit 1 for update of d skip locked
		), taken as (
			update webhook_deliveries d set attempts = d.attempts + 1, next_attempt_at = now() + interval '1 minute' from next where d.id = next.id returning d.*
		)
		select t.id::text, t.webhook_id::text, w.agent_id::text, w.url, w.secret_sealed, t.type, t.created_at, t.attempts, a.local_part || '@' || dm.name as address, t.message_id::text, m.thread_id::text, m.seq
		from taken t join webhooks w on w.id = t.webhook_id join agents a on a.id = w.agent_id join domains dm on dm.id = a.domain_id left join messages m on m.id = t.message_id`, list(busy))
}

// RecordDelivery saves how a job went: delivered when problem is empty, else due again after retryIn, or failed when
// that's 0. If this worker was slow, another may have had the event since, so a success always counts and a failure only
// from the latest attempt. spec/Webhook.tla checks this.
func (s *Store) RecordDelivery(ctx context.Context, job WebhookJob, status int, problem string, retryIn time.Duration) error {
	if problem == "" {
		_, err := s.pool.Exec(ctx, `update webhook_deliveries set status = 'delivered', delivered_at = now(), next_attempt_at = null, last_status = $2, last_error = null where id = $1 and status <> 'delivered'`, job.ID, status)
		return err
	}
	_, err := s.pool.Exec(ctx, `update webhook_deliveries set
		status = case when $4::float8 > 0 then 'pending' else 'failed' end,
		next_attempt_at = case when $4 > 0 then now() + make_interval(secs => $4) end,
		last_status = nullif($3, 0), last_error = $5
		where id = $1 and status = 'pending' and attempts = $2`, job.ID, job.Attempts, status, retryIn.Seconds(), problem)
	return err
}

// ForgetDeliveries clears out events from before the time given.
func (s *Store) ForgetDeliveries(ctx context.Context, before time.Time) error {
	_, err := s.pool.Exec(ctx, `delete from webhook_deliveries where created_at < $1`, before)
	return err
}
