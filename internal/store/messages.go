package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dandan002/mailsend/internal/message"
)

type Message struct {
	ID          string   `db:"id" json:"id"`
	Seq         int64    `db:"seq" json:"seq"`
	ThreadID    string   `db:"thread_id" json:"thread_id"`
	Direction   string   `db:"direction" json:"direction"`
	Status      string   `db:"status" json:"status"`
	MessageID   string   `db:"message_id" json:"message_id"`
	ProviderID  *string  `db:"provider_id" json:"-"`
	InReplyTo   []string `db:"in_reply_to" json:"in_reply_to"`
	Refs        []string `db:"refs" json:"references"`
	From        string   `db:"from_addr" json:"from"`
	FromName    string   `db:"from_name" json:"from_name"`
	ReplyTo     []string `db:"reply_to" json:"reply_to"`
	To          []string `db:"to_addrs" json:"to"`
	Cc          []string `db:"cc_addrs" json:"cc"`
	Bcc         []string `db:"bcc_addrs" json:"bcc,omitempty"`
	DeliveredTo []string `db:"delivered_to" json:"delivered_to,omitempty"`
	Subject     string   `db:"subject" json:"subject"`
	NewText     string   `db:"new_text" json:"new_text"`
	Text        string   `db:"body_text" json:"text"`
	HTML        string   `db:"body_html" json:"html,omitempty"`
	Automated   bool     `db:"automated" json:"automated"`
	// SenderVerified is whether the From domain really sent this.
	SenderVerified bool         `db:"sender_verified" json:"sender_verified"`
	SPF            string       `db:"spf" json:"spf,omitempty"`
	DKIM           string       `db:"dkim" json:"dkim,omitempty"`
	DMARC          string       `db:"dmarc" json:"dmarc,omitempty"`
	Read           bool         `db:"read" json:"read"`
	Refused        []string     `db:"refused" json:"refused_recipients,omitempty"`
	Error          *string      `db:"last_error" json:"error,omitempty"`
	SentAt         *time.Time   `db:"sent_at" json:"sent_at,omitempty"`
	CreatedAt      time.Time    `db:"created_at" json:"created_at"`
	Attachments    []Attachment `db:"-" json:"attachments"`
	// Names and Headers are only filled in when one message is asked for.
	Names   map[string]string   `db:"-" json:"names,omitempty"`
	Headers map[string][]string `db:"-" json:"headers,omitempty"`
}

type Attachment struct {
	ID          string `db:"id" json:"id"`
	MessageID   string `db:"message_id" json:"-"`
	Filename    string `db:"filename" json:"filename"`
	ContentType string `db:"content_type" json:"content_type"`
	Inline      bool   `db:"inline" json:"inline"`
	// ContentID is set on images shown within the email, such as a logo in a signature.
	ContentID string `db:"content_id" json:"content_id,omitempty"`
	Size      int    `db:"size" json:"size"`
}

const messageSelect = `select id::text, seq, thread_id::text, direction, status, message_id, provider_id, in_reply_to, refs, from_addr, from_name, reply_to, to_addrs, cc_addrs, bcc_addrs, delivered_to, subject, new_text, body_text, body_html, automated, sender_verified, spf, dkim, dmarc, read_at is not null as read, refused, last_error, sent_at, created_at from messages `

type Auth struct {
	SPF, DKIM, DMARC string
	SenderVerified   bool
}

type Inbound struct {
	Agent       Agent
	DeliveredTo []string
	Parsed      message.Parsed
	Auth        Auth
	Raw         []byte
}

// SaveInbound files received mail for each agent it's for, all or none, so the sending server can safely retry. Mail
// an agent already has is skipped.
func (s *Store) SaveInbound(ctx context.Context, in []Inbound) error {
	// Always locked in the same order, so two emails to the same agents can't wait on each other.
	slices.SortFunc(in, func(a, b Inbound) int { return strings.Compare(a.Agent.ID, b.Agent.ID) })
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, m := range in {
			if err := saveOne(ctx, tx, m); err != nil {
				return err
			}
		}
		return nil
	})
}

func saveOne(ctx context.Context, tx pgx.Tx, m Inbound) error {
	p, a := m.Parsed, m.Agent
	if err := lockAgent(ctx, tx, a.ID); err != nil {
		return err
	}
	// Someone copied twice may be reached by two deliveries of the same email.
	tag, err := tx.Exec(ctx, `update messages set delivered_to = (select array_agg(distinct x) from unnest(delivered_to || $3::text[]) x) where agent_id = $1 and dedupe = $2`, a.ID, p.Dedupe, m.DeliveredTo)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	refs := append(append([]string{}, p.References...), p.InReplyTo...)
	threadID, err := threadFor(ctx, tx, a, p.MessageID, p.InReplyTo, refs, p.Subject)
	if err != nil {
		return err
	}
	var id string
	err = tx.QueryRow(ctx, `insert into messages (org_id, agent_id, thread_id, direction, status, message_id, in_reply_to, refs, from_addr, from_name, reply_to, to_addrs, cc_addrs, delivered_to, subject, body_text, body_html, new_text, automated, sender_verified, spf, dkim, dmarc, raw, size, dedupe)
		values ($1, $2, $3, 'in', 'received', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24) returning id::text`,
		a.OrgID, a.ID, threadID, p.MessageID, list(p.InReplyTo), list(p.References), p.From.Address, p.From.Name, list(p.ReplyTo), list(p.To), list(p.Cc), list(m.DeliveredTo), p.Subject, p.Text, p.HTML, p.NewText, p.Automated,
		m.Auth.SenderVerified, m.Auth.SPF, m.Auth.DKIM, m.Auth.DMARC, m.Raw, len(m.Raw), p.Dedupe).Scan(&id)
	if err != nil {
		return err
	}
	if err := saveAttachments(ctx, tx, id, p.Attachments); err != nil {
		return err
	}
	if err := emit(ctx, tx, a.ID, id, MessageReceived); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `select pg_notify('mailsend_message', $1)`, a.ID)
	return err
}

func saveAttachments(ctx context.Context, tx pgx.Tx, messageID string, list []message.Attachment) error {
	for i, at := range list {
		if _, err := tx.Exec(ctx, `insert into attachments (message_id, idx, filename, content_type, content_id, inline, size) values ($1, $2, $3, $4, $5, $6, $7)`,
			messageID, i, at.Filename, at.ContentType, at.ContentID, at.Inline, len(at.Data)); err != nil {
			return err
		}
	}
	return nil
}

// threadFor finds the conversation an email belongs to: the one with the email it answers, else with any it refers
// to, else with one that refers to the same earlier mail (this agent may have been added midway), or to this very email
// (an answer to it got here first). Never by subject.
func threadFor(ctx context.Context, tx pgx.Tx, a Agent, own string, parents, refs []string, subject string) (id string, err error) {
	related := refs
	if own != "" {
		related = append(refs[:len(refs):len(refs)], own)
	}
	if len(related) > 0 {
		err = tx.QueryRow(ctx, `select thread_id::text from messages
			where agent_id = $1 and (message_id = any($3) or provider_id = any($5) or refs && $6)
			order by (message_id = any($2) or coalesce(provider_id = any($4), false)) desc, (message_id = any($3) or coalesce(provider_id = any($5), false)) desc, seq desc limit 1`,
			a.ID, list(parents), list(refs), providerIDs(parents), providerIDs(refs), related).Scan(&id)
		if err == nil {
			_, err = tx.Exec(ctx, `update threads set last_message_at = now() where id = $1`, id)
			return id, err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	err = tx.QueryRow(ctx, `insert into threads (org_id, agent_id, subject) values ($1, $2, $3) returning id::text`, a.OrgID, a.ID, subject).Scan(&id)
	return id, err
}

// providerIDs are the SES ids in a list of Message-IDs: <0100...-000000@us-west-2.amazonses.com>.
func providerIDs(ids []string) []string {
	out := []string{}
	for _, id := range ids {
		local, domain, _ := strings.Cut(strings.Trim(id, "<>"), "@")
		if domain = strings.ToLower(domain); domain == "amazonses.com" || strings.HasSuffix(domain, ".amazonses.com") {
			out = append(out, local)
		}
	}
	return out
}

type Queued struct {
	Agent          Agent
	Out            message.Outgoing
	Bcc            []string
	ThreadID       string // empty to find it from InReplyTo and References, or start a new one
	Raw            []byte
	IdempotencyKey string
	RequestHash    []byte
	// Limits on sends in the past hour; 0 is none.
	PerHour, PerThreadHour int
}

// Queue puts an email in the outbox. With an idempotency key already used for the same request, it returns that one.
func (s *Store) Queue(ctx context.Context, q Queued) (Message, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockAgent(ctx, tx, q.Agent.ID); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRow(ctx, `select suspended_at is null from agents where id = $1`, q.Agent.ID).Scan(&active); err != nil {
			return err
		}
		if !active {
			return ErrNotFound
		}
		if q.IdempotencyKey != "" {
			var hash []byte
			err := tx.QueryRow(ctx, `select id::text, request_hash from messages where agent_id = $1 and idempotency_key = $2`, q.Agent.ID, q.IdempotencyKey).Scan(&id, &hash)
			if err == nil {
				if !bytes.Equal(hash, q.RequestHash) {
					return ErrIdempotencyReuse
				}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		o, threadID := q.Out, q.ThreadID
		if threadID == "" {
			var parents []string
			if o.InReplyTo != "" {
				parents = []string{o.InReplyTo}
			}
			var err error
			if threadID, err = threadFor(ctx, tx, q.Agent, "", parents, unique(parents, o.References), o.Subject); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `update threads set last_message_at = now() where id = $1`, threadID); err != nil {
			return err
		}
		var hour, threadHour int
		if err := tx.QueryRow(ctx, `select count(*), count(*) filter (where thread_id::text = $2) from messages where agent_id = $1 and direction = 'out' and created_at > now() - interval '1 hour'`, q.Agent.ID, threadID).Scan(&hour, &threadHour); err != nil {
			return err
		}
		if q.PerHour > 0 && hour >= q.PerHour {
			return fmt.Errorf("%w: %d emails an hour is the most this agent can send", ErrRateLimited, q.PerHour)
		}
		if q.PerThreadHour > 0 && threadHour >= q.PerThreadHour {
			return fmt.Errorf("%w: %d emails an hour is the most for one conversation; check you're not answering another automatic sender", ErrRateLimited, q.PerThreadHour)
		}
		rcpts := unique(o.To, o.Cc, q.Bcc)
		inReplyTo := []string{}
		if o.InReplyTo != "" {
			inReplyTo = append(inReplyTo, o.InReplyTo)
		}
		var key *string
		if q.IdempotencyKey != "" {
			key = &q.IdempotencyKey
		}
		err := tx.QueryRow(ctx, `insert into messages (org_id, agent_id, thread_id, direction, status, message_id, in_reply_to, refs, from_addr, from_name, to_addrs, cc_addrs, bcc_addrs, subject, body_text, body_html, new_text, raw, size, idempotency_key, request_hash, pending_rcpts, next_attempt_at, read_at)
			values ($1, $2, $3, 'out', 'queued', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $13, $15, $16, $17, $18, $19, now(), now()) returning id::text`,
			q.Agent.OrgID, q.Agent.ID, threadID, o.MessageID, inReplyTo, list(o.References), o.From.Address, o.From.Name, list(o.To), list(o.Cc), list(q.Bcc), o.Subject, o.Text, o.HTML, q.Raw, len(q.Raw), key, q.RequestHash, rcpts).Scan(&id)
		if err != nil {
			return err
		}
		return saveAttachments(ctx, tx, id, o.Attachments)
	})
	if err != nil {
		return Message{}, err
	}
	return s.Message(ctx, q.Agent.ID, id)
}

type Filter struct {
	Direction string // in, out or empty for both
	ThreadID  string
	Unread    bool
	After     int64
	Before    int64
	Desc      bool
	Limit     int
}

// Messages lists an agent's messages, without their HTML.
func (s *Store) Messages(ctx context.Context, agentID string, f Filter) ([]Message, error) {
	order := "asc"
	if f.Desc {
		order = "desc"
	}
	out, err := many[Message](ctx, s, strings.Replace(messageSelect, "body_html,", "'' as body_html,", 1)+`where agent_id = $1 and ($2 = '' or direction = $2) and ($3 = '' or thread_id::text = $3) and (not $4 or read_at is null) and seq > $5 and ($6 = 0 or seq < $6) order by seq `+order+` limit $7`,
		agentID, f.Direction, f.ThreadID, f.Unread, f.After, f.Before, f.Limit)
	if err != nil {
		return nil, err
	}
	return out, s.attach(ctx, out)
}

func (s *Store) Message(ctx context.Context, agentID, id string) (Message, error) {
	if !IsID(id) {
		return Message{}, ErrNotFound
	}
	m, err := one[Message](ctx, s, messageSelect+`where agent_id = $1 and id = $2`, agentID, id)
	if err != nil {
		return m, err
	}
	l := []Message{m}
	err = s.attach(ctx, l)
	return l[0], err
}

func (s *Store) attach(ctx context.Context, ms []Message) error {
	ids := make([]string, len(ms))
	at := map[string]int{}
	for i := range ms {
		ids[i], at[ms[i].ID] = ms[i].ID, i
		ms[i].Attachments = []Attachment{}
	}
	if len(ids) == 0 {
		return nil
	}
	as, err := many[Attachment](ctx, s, `select id::text, message_id::text, filename, content_type, inline, content_id, size from attachments where message_id = any($1::uuid[]) order by message_id, idx`, ids)
	for _, a := range as {
		m := &ms[at[a.MessageID]]
		m.Attachments = append(m.Attachments, a)
	}
	return err
}

func (s *Store) SetRead(ctx context.Context, agentID, id string, read bool) error {
	if !IsID(id) {
		return ErrNotFound
	}
	return found(s.pool.Exec(ctx, `update messages set read_at = case when $3 then coalesce(read_at, now()) end where agent_id = $1 and id = $2`, agentID, id, read))
}

// Raw is a message's source.
func (s *Store) Raw(ctx context.Context, agentID, id string) (raw []byte, err error) {
	if !IsID(id) {
		return nil, ErrNotFound
	}
	err = s.pool.QueryRow(ctx, `select raw from messages where agent_id = $1 and id = $2`, agentID, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return raw, err
}

// RawHead is the start of a message's source, enough for its headers.
func (s *Store) RawHead(ctx context.Context, agentID, id string) (raw []byte, err error) {
	err = s.pool.QueryRow(ctx, `select substring(raw from 1 for 262144) from messages where agent_id = $1 and id = $2`, agentID, id).Scan(&raw)
	return raw, err
}

func (s *Store) AttachmentIndex(ctx context.Context, agentID, messageID, id string) (idx int, err error) {
	if !IsID(id) || !IsID(messageID) {
		return 0, ErrNotFound
	}
	err = s.pool.QueryRow(ctx, `select a.idx from attachments a join messages m on m.id = a.message_id where m.agent_id = $1 and m.id = $2 and a.id = $3`, agentID, messageID, id).Scan(&idx)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return idx, err
}

type Thread struct {
	ID            string    `db:"id" json:"id"`
	Subject       string    `db:"subject" json:"subject"`
	Messages      int       `db:"messages" json:"messages"`
	Unread        int       `db:"unread" json:"unread"`
	LastMessageAt time.Time `db:"last_message_at" json:"last_message_at"`
}

const threadSelect = `select t.id::text, t.subject, t.last_message_at, count(m.id)::int as messages, (count(m.id) filter (where m.read_at is null))::int as unread from threads t left join messages m on m.thread_id = t.id `

func (s *Store) Threads(ctx context.Context, agentID string, before time.Time, limit int) ([]Thread, error) {
	return many[Thread](ctx, s, threadSelect+`where t.agent_id = $1 and t.last_message_at < $2 group by t.id order by t.last_message_at desc limit $3`, agentID, before, limit)
}

func (s *Store) Thread(ctx context.Context, agentID, id string) (Thread, error) {
	if !IsID(id) {
		return Thread{}, ErrNotFound
	}
	return one[Thread](ctx, s, threadSelect+`where t.agent_id = $1 and t.id = $2 group by t.id`, agentID, id)
}

// Job is an email to hand to the relay.
type Job struct {
	ID       string   `db:"id"`
	From     string   `db:"from_addr"`
	Rcpts    []string `db:"pending_rcpts"`
	Raw      []byte   `db:"raw"`
	Attempts int      `db:"attempts"`
}

// Claim takes the next email due, or ErrNotFound. It's due again after ten minutes, in case this server stops midway.
func (s *Store) Claim(ctx context.Context) (Job, error) {
	return one[Job](ctx, s, `update messages m set attempts = m.attempts + 1, next_attempt_at = now() + interval '10 minutes' from agents a
		where a.id = m.agent_id and m.id = (
			select q.id from messages q join agents qa on qa.id = q.agent_id
			where q.status = 'queued' and q.next_attempt_at <= now() and qa.suspended_at is null
			order by q.next_attempt_at for update of q skip locked limit 1)
		returning m.id::text, m.from_addr, m.pending_rcpts, m.raw, m.attempts`)
}

// Outcome is what happened when an email was handed to the relay. Recipients it doesn't mention are still to reach.
type Outcome struct {
	Accepted   []string
	Refused    []Refusal
	ProviderID *string // the relay's own id for it
	RetryIn    time.Duration
	Error      string // why it needs another try
}

type Refusal struct{ Rcpt, Why string }

// Record saves how a job went. Another worker may have taken the same email meanwhile, if this one was slow, so each
// takes away only the recipients it settled, and only the latest says when to try again. An email has failed only when
// nobody at all got it. spec/Outbox.tla checks this.
func (s *Store) Record(ctx context.Context, job Job, o Outcome) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var agentID, status string
		var pending []string
		var sent bool
		var attempts int
		var lastError *string
		err := tx.QueryRow(ctx, `select agent_id::text, status, pending_rcpts, sent_at is not null, attempts, last_error from messages where id = $1 for update`, job.ID).
			Scan(&agentID, &status, &pending, &sent, &attempts, &lastError)
		if err != nil {
			return err
		}
		if status != "queued" && !(status == "failed" && len(o.Accepted) > 0) {
			return nil
		}
		settled := append([]string{}, o.Accepted...)
		refused := []string{}
		for _, r := range o.Refused {
			settled = append(settled, r.Rcpt)
			if contains(pending, r.Rcpt) {
				refused = append(refused, r.Rcpt+": "+r.Why)
			}
		}
		left := slices.DeleteFunc(pending, func(r string) bool { return contains(settled, r) })
		sent = sent || len(o.Accepted) > 0
		latest := attempts == job.Attempts
		now := "failed"
		switch {
		case status == "queued" && len(left) > 0:
			now = "queued"
			if latest {
				lastError = &o.Error
			}
		case sent:
			now = "sent"
		}
		if len(left) == 0 {
			lastError = nil
		}
		_, err = tx.Exec(ctx, `update messages set status = $2, pending_rcpts = $3, refused = refused || $4::text[], last_error = $5,
			sent_at = coalesce(sent_at, case when $6 then now() end), provider_id = coalesce(provider_id, $7),
			next_attempt_at = case when $2 <> 'queued' then null when $8 then now() + make_interval(secs => $9) else next_attempt_at end
			where id = $1`, job.ID, now, list(left), refused, lastError, sent, o.ProviderID, latest, o.RetryIn.Seconds())
		if err != nil || now == status || now == "queued" {
			return err
		}
		if now == "sent" {
			return emit(ctx, tx, agentID, job.ID, MessageSent)
		}
		return emit(ctx, tx, agentID, job.ID, MessageFailed)
	})
}

// lockAgent keeps an agent's messages in order: without it a later seq could commit first, and an agent asking for
// what's after it would never see the earlier one.
func lockAgent(ctx context.Context, tx pgx.Tx, agentID string) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, agentID)
	return err
}

func list(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func unique(lists ...[]string) []string {
	out := []string{}
	for _, l := range lists {
		for _, s := range l {
			if !contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out
}
