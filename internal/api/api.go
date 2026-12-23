// Package api is what agents talk to.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

const maxWait = 60 * time.Second

type API struct {
	cfg   config.Config
	relay func() config.Relay
	store *store.Store
	box   *secret.Box
	log   *slog.Logger
	hub   hub
	// wake tells the sender there's something new.
	wake func()
	// stopping is closed when the server is, so waiting requests finish.
	stopping chan struct{}
}

func New(cfg config.Config, relay func() config.Relay, st *store.Store, box *secret.Box, wake func(), log *slog.Logger) *API {
	return &API{cfg: cfg, relay: relay, store: st, box: box, wake: wake, log: log, stopping: make(chan struct{})}
}

// Run listens for news from the database until ctx ends: new mail, to wake waiting agents, and webhook events, for
// which it calls onWebhook.
func (a *API) Run(ctx context.Context, onWebhook func()) {
	defer close(a.stopping)
	a.hub.run(ctx, a.store, onWebhook, a.log)
}

func (a *API) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", a.health)
	m.Handle("/mcp", a.mcp())
	m.HandleFunc("GET /{$}", a.instructions)
	m.HandleFunc("GET /llms.txt", a.instructions)
	m.Handle("POST /v1/agents", handler(a, a.signUp))
	m.Handle("GET /v1/me", a.agent(a.me))
	m.Handle("POST /v1/me/rotate-key", a.agent(a.rotateKey))
	m.Handle("GET /v1/messages", a.agent(a.listMessages))
	m.Handle("POST /v1/messages", a.agent(a.sendMessage))
	m.Handle("GET /v1/messages/{id}", a.agent(a.getMessage))
	m.Handle("POST /v1/messages/{id}/reply", a.agent(a.reply))
	m.Handle("POST /v1/messages/{id}/read", a.agent(a.setRead(true)))
	m.Handle("POST /v1/messages/{id}/unread", a.agent(a.setRead(false)))
	m.Handle("GET /v1/messages/{id}/raw", a.agent(a.raw))
	m.Handle("GET /v1/messages/{id}/attachments/{attachment}", a.agent(a.attachment))
	m.Handle("GET /v1/webhooks", a.agent(a.listWebhooks))
	m.Handle("POST /v1/webhooks", a.agent(a.addWebhook))
	m.Handle("DELETE /v1/webhooks/{id}", a.agent(a.deleteWebhook))
	m.Handle("POST /v1/webhooks/{id}/test", a.agent(a.testWebhook))
	m.Handle("GET /v1/webhooks/{id}/deliveries", a.agent(a.listDeliveries))
	m.Handle("POST /v1/webhooks/{id}/deliveries/{delivery}/retry", a.agent(a.retryDelivery))
	m.Handle("GET /v1/threads", a.agent(a.listThreads))
	m.Handle("GET /v1/threads/{id}", a.agent(a.getThread))
	return m
}

// problem is an error the caller should see.
type problem struct {
	status        int
	code, message string
}

func (p problem) Error() string { return p.message }

var badKey = problem{http.StatusUnauthorized, "bad_key", "That key isn't valid, or its agent has been suspended."}

func bad(format string, args ...any) error {
	return problem{http.StatusBadRequest, "invalid_request", fmt.Sprintf(format, args...)}
}

func asProblem(err error) (problem, bool) {
	var p problem
	switch {
	case errors.As(err, &p):
		return p, true
	case errors.Is(err, store.ErrNotFound):
		return problem{http.StatusNotFound, "not_found", "There's nothing here by that id."}, true
	case errors.Is(err, store.ErrBadToken):
		return problem{http.StatusUnauthorized, "bad_join_token", "The join token is wrong, expired, revoked or used up. Ask whoever runs this server for another."}, true
	case errors.Is(err, store.ErrUnverified):
		return problem{http.StatusConflict, "domain_unverified", "This domain's DNS records haven't been verified yet. Ask whoever runs this server to finish that, then try again."}, true
	case errors.Is(err, store.ErrTaken):
		return problem{http.StatusConflict, "name_taken", "Another agent has that name. Pick a different one."}, true
	case errors.Is(err, store.ErrRateLimited):
		return problem{http.StatusTooManyRequests, "rate_limited", err.Error()}, true
	case errors.Is(err, store.ErrTooManyWebhooks):
		return problem{http.StatusConflict, "too_many_webhooks", "You have 10 webhooks, which is the most. Delete one first."}, true
	case errors.Is(err, store.ErrIdempotencyReuse):
		return problem{http.StatusConflict, "idempotency_key_reused", "That Idempotency-Key was used for a different email. Use a new one."}, true
	}
	return problem{http.StatusInternalServerError, "internal", "Something went wrong here. Try again shortly."}, false
}

// handler runs fn and writes what it returns as JSON. A nil result means fn wrote the response itself.
func handler(a *API, fn func(http.ResponseWriter, *http.Request) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		v, err := fn(w, r)
		if err != nil {
			p, known := asProblem(err)
			if !known && r.Context().Err() == nil {
				a.log.Error("request failed", "method", r.Method, "route", r.Pattern, "err", err)
			}
			writeJSON(w, p.status, map[string]any{"error": map[string]string{"code": p.code, "message": p.message}})
			return
		}
		if v != nil {
			status := http.StatusOK
			if r.Pattern == "POST /v1/agents" || r.Pattern == "POST /v1/webhooks" {
				status = http.StatusCreated
			}
			writeJSON(w, status, v)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	e := json.NewEncoder(w)
	e.SetEscapeHTML(false)
	e.Encode(v)
}

// agent runs fn as the agent whose key the request carries.
func (a *API) agent(fn func(http.ResponseWriter, *http.Request, store.Agent) (any, error)) http.Handler {
	return handler(a, func(w http.ResponseWriter, r *http.Request) (any, error) {
		scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "bearer") || key == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			return nil, problem{http.StatusUnauthorized, "no_key", "Send your key as Authorization: Bearer ms_... To get one, see " + a.cfg.BaseURL + "/llms.txt"}
		}
		ag, err := a.store.AgentByKey(r.Context(), secret.Hash(strings.TrimSpace(key)))
		if errors.Is(err, store.ErrNotFound) {
			return nil, badKey
		}
		if err != nil {
			return nil, err
		}
		return fn(w, r, ag)
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, to any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	// A misspelt field should be an error, not an email missing its cc.
	d.DisallowUnknownFields()
	if err := d.Decode(to); err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return problem{http.StatusRequestEntityTooLarge, "too_large", "That's too large."}
		}
		return bad("The body isn't the JSON expected: %v", err)
	}
	return nil
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := a.store.Ping(ctx); err != nil {
		http.Error(w, "the database can't be reached", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$`)

// CheckName is whether a name can be the part of an address before the @.
func CheckName(name string) error {
	if !namePattern.MatchString(name) || strings.Contains(name, "..") {
		return bad("name must be 1 to 63 lowercase letters, digits, dots, dashes or underscores, starting and ending with a letter or digit.")
	}
	return nil
}

type signUp struct {
	Name        string `json:"name"`
	JoinToken   string `json:"join_token"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
}

func (a *API) signUp(w http.ResponseWriter, r *http.Request) (any, error) {
	var in signUp
	if err := readJSON(w, r, 64<<10, &in); err != nil {
		return nil, err
	}
	ag, key, err := a.register(r.Context(), in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": ag.ID, "address": ag.Address, "key": key, "note": "Save the key now: it isn't shown again."}, nil
}

// register makes an agent, and returns its key.
func (a *API) register(ctx context.Context, in signUp) (store.Agent, string, error) {
	var none store.Agent
	in.Name = strings.ToLower(strings.TrimSpace(in.Name))
	if err := CheckName(in.Name); err != nil {
		return none, "", err
	}
	if store.Reserved(in.Name) {
		return none, "", problem{http.StatusConflict, "name_reserved", "That name is reserved. Pick a different one."}
	}
	if len(in.DisplayName) > 100 || len(in.Description) > 1000 {
		return none, "", bad("display_name can be up to 100 characters and description up to 1000.")
	}
	if !plain(in.DisplayName) || strings.Contains(in.Description, "\x00") {
		return none, "", bad("display_name and description can't have control characters.")
	}
	key := secret.NewToken(secret.AgentKeyPrefix)
	ag, err := a.store.SignUp(ctx, secret.Hash(in.JoinToken), store.NewAgent{LocalPart: in.Name, DisplayName: in.DisplayName, Description: in.Description, KeyHash: secret.Hash(key)})
	if err != nil {
		return none, "", err
	}
	a.log.Info("an agent signed up", "agent", ag.ID)
	return ag, key, nil
}

func (a *API) me(_ http.ResponseWriter, _ *http.Request, ag store.Agent) (any, error) {
	return ag, nil
}

func (a *API) rotateKey(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	key := secret.NewToken(secret.AgentKeyPrefix)
	if err := a.store.RotateKey(r.Context(), ag.ID, secret.Hash(key)); err != nil {
		return nil, err
	}
	return map[string]any{"key": key, "note": "Save the key now: it isn't shown again, and the old one has stopped working."}, nil
}

func (a *API) listMessages(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	q := query{r: r}
	f := store.Filter{
		Direction: q.oneOf("direction", "in", "in", "out", "all"),
		ThreadID:  r.URL.Query().Get("thread_id"),
		Unread:    q.oneOf("unread", "false", "true", "false") == "true",
		After:     q.int("after", 0, 0, 1<<62),
		Before:    q.int("before", 0, 0, 1<<62),
		Desc:      q.oneOf("order", "asc", "asc", "desc") == "desc",
		Limit:     int(q.int("limit", 20, 1, 100)),
	}
	wait := time.Duration(q.int("wait", 0, 0, int64(maxWait/time.Second))) * time.Second
	if q.err != nil {
		return nil, q.err
	}
	if f.Direction == "all" {
		f.Direction = ""
	}

	ms, err := a.await(r.Context(), ag, f, wait)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"messages": ms, "next_after": f.After}
	if len(ms) > 0 && !f.Desc {
		out["next_after"] = ms[len(ms)-1].Seq
	}
	return out, nil
}

// await lists messages, waiting up to wait for there to be any.
func (a *API) await(ctx context.Context, ag store.Agent, f store.Filter, wait time.Duration) ([]store.Message, error) {
	// Listening starts before looking, so mail that lands in between isn't missed.
	ch, stop := a.hub.subscribe(ag.ID)
	defer stop()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		ms, err := a.store.Messages(ctx, ag.ID, f)
		if err != nil || len(ms) > 0 || wait == 0 {
			return ms, err
		}
		select {
		case <-ch:
		case <-time.After(10 * time.Second): // in case a notification went astray
		case <-deadline.C:
			wait = 0
		case <-a.stopping:
			wait = 0
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (a *API) getMessage(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	m, err := a.store.Message(r.Context(), ag.ID, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	head, err := a.store.RawHead(r.Context(), ag.ID, m.ID)
	if err != nil {
		return nil, err
	}
	m.Names, m.Headers = message.Names(head), message.Headers(head)
	// What the people it was sent to have, which is what they'll name in a reply.
	if id := a.sentAs(m); id != "" {
		m.MessageID = id
	}
	return m, nil
}

func (a *API) setRead(read bool) func(http.ResponseWriter, *http.Request, store.Agent) (any, error) {
	return func(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
		if err := a.store.SetRead(r.Context(), ag.ID, r.PathValue("id"), read); err != nil {
			return nil, err
		}
		return map[string]bool{"read": read}, nil
	}
}

func (a *API) raw(w http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	raw, err := a.store.Raw(r.Context(), ag.ID, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	download(w, "message.eml", "message/rfc822", raw)
	return nil, nil
}

func (a *API) attachment(w http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	at, err := a.readAttachment(r.Context(), ag, r.PathValue("id"), r.PathValue("attachment"))
	if err != nil {
		return nil, err
	}
	download(w, at.Filename, at.ContentType, at.Data)
	return nil, nil
}

func (a *API) readAttachment(ctx context.Context, ag store.Agent, messageID, id string) (message.Attachment, error) {
	idx, err := a.store.AttachmentIndex(ctx, ag.ID, messageID, id)
	if err != nil {
		return message.Attachment{}, err
	}
	raw, err := a.store.Raw(ctx, ag.ID, messageID)
	if err != nil {
		return message.Attachment{}, err
	}
	return message.AttachmentAt(raw, idx)
}

func download(w http.ResponseWriter, name, contentType string, data []byte) {
	if _, _, err := mime.ParseMediaType(contentType); err != nil {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	// Whatever a stranger sent must never run as a page from this site.
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func (a *API) listThreads(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	q := query{r: r}
	limit := int(q.int("limit", 20, 1, 100))
	before := time.Now().Add(time.Hour)
	if v := r.URL.Query().Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return nil, bad("before must be a time such as 2026-01-31T09:00:00Z.")
		}
		before = t
	}
	if q.err != nil {
		return nil, q.err
	}
	ts, err := a.store.Threads(r.Context(), ag.ID, before, limit)
	return map[string]any{"threads": ts}, err
}

func (a *API) getThread(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	t, ms, err := a.conversation(r.Context(), ag, r.PathValue("id"))
	return map[string]any{"thread": t, "messages": ms}, err
}

// conversation is a thread and its latest hundred messages, in the order they came.
func (a *API) conversation(ctx context.Context, ag store.Agent, id string) (store.Thread, []store.Message, error) {
	t, err := a.store.Thread(ctx, ag.ID, id)
	if err != nil {
		return t, nil, err
	}
	ms, err := a.store.Messages(ctx, ag.ID, store.Filter{ThreadID: t.ID, Desc: true, Limit: 100})
	slices.Reverse(ms)
	return t, ms, err
}

func result[T any](v T, err error) (any, error) { return v, err }

// query reads URL parameters, keeping the first mistake.
type query struct {
	r   *http.Request
	err error
}

func (q *query) int(name string, def, min, max int64) int64 {
	v := q.r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if (err != nil || n < min || n > max) && q.err == nil {
		q.err = bad("%s must be a whole number from %d to %d.", name, min, max)
	}
	return n
}

func (q *query) oneOf(name, def string, options ...string) string {
	v := q.r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	for _, o := range options {
		if v == o {
			return v
		}
	}
	if q.err == nil {
		q.err = bad("%s must be one of: %s.", name, strings.Join(options, ", "))
	}
	return def
}

// Explain is what to tell a person about an error, and whether it's one they can do something about.
func Explain(err error) (message string, known bool) {
	p, known := asProblem(err)
	return p.message, known
}
