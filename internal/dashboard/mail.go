package dashboard

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/ops"
	"github.com/dandan002/mailsend/internal/store"
)

const perPage = 50

// --- emails

func (d *Dashboard) emails(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := store.EmailFilter{AgentID: q.Get("agent"), Direction: q.Get("direction"), Status: q.Get("status"), Search: line(q.Get("q"), 200), Limit: perPage + 1}
	f.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	if !slices.Contains([]string{"in", "out"}, f.Direction) {
		f.Direction = ""
	}
	if !slices.Contains([]string{"received", "queued", "sent", "failed"}, f.Status) {
		f.Status = ""
	}
	es, err := d.store.Emails(r.Context(), d.org, f)
	if err != nil {
		return err
	}
	agents, err := d.store.AgentRows(r.Context(), d.org)
	if err != nil {
		return err
	}
	older := ""
	if len(es) > perPage {
		es = es[:perPage]
		q.Set("before", strconv.FormatInt(es[perPage-1].Seq, 10))
		older = "?" + q.Encode()
	}
	q.Del("before")
	tab := func(direction string) string {
		c := url.Values{}
		for k, v := range q {
			c[k] = v
		}
		c.Del("status")
		c.Del("direction")
		if direction != "" {
			c.Set("direction", direction)
		}
		return "?" + c.Encode()
	}
	return d.render(w, r, http.StatusOK, "emails", view{Nav: "emails", Title: "Emails", D: map[string]any{
		"Emails": es, "Agents": agents, "F": f, "Older": older, "Newest": f.Before == 0, "First": "?" + q.Encode(),
		"Filtered": f.AgentID+f.Direction+f.Status+f.Search != "", "AllTab": tab(""), "InTab": tab("in"), "OutTab": tab("out"),
	}})
}

func (d *Dashboard) loadEmail(r *http.Request) (store.Agent, store.Message, error) {
	ag, err := d.store.EmailAgent(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return ag, store.Message{}, err
	}
	m, err := d.store.Message(r.Context(), ag.ID, r.PathValue("id"))
	return ag, m, err
}

func (d *Dashboard) email(w http.ResponseWriter, r *http.Request) error {
	ag, m, err := d.loadEmail(r)
	if err != nil {
		return err
	}
	head, err := d.store.RawHead(r.Context(), ag.ID, m.ID)
	if err != nil {
		return err
	}
	ms, err := d.store.Messages(r.Context(), ag.ID, store.Filter{ThreadID: m.ThreadID, Desc: true, Limit: 50})
	if err != nil {
		return err
	}
	slices.Reverse(ms)
	type header struct{ Name, Value string }
	var headers []header
	for k, vs := range message.Headers(head) {
		for _, v := range vs {
			headers = append(headers, header{k, v})
		}
	}
	slices.SortFunc(headers, func(a, b header) int { return strings.Compare(a.Name+a.Value, b.Name+b.Value) })
	title := m.Subject
	if title == "" {
		title = "(no subject)"
	}
	// Whoever runs the server can read what's on it. That they did is noted.
	d.log.Info("an email was opened in the dashboard", "message", m.ID)
	return d.render(w, r, http.StatusOK, "email", view{Nav: "emails", Title: title, D: map[string]any{"M": m, "Agent": ag, "Thread": ms, "Headers": headers, "Names": message.Names(head)}})
}

// emailHTML is an email's own HTML, for a frame. A stranger wrote it, so it may do nothing: no scripts, no loading
// pictures that tell the sender it's been opened, no forms, and none of this site's cookies.
func (d *Dashboard) emailHTML(w http.ResponseWriter, r *http.Request) error {
	_, m, err := d.loadEmail(r)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; form-action 'none'; base-uri 'none'; frame-ancestors 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Write([]byte(m.HTML))
	return nil
}

func (d *Dashboard) emailRaw(w http.ResponseWriter, r *http.Request) error {
	ag, m, err := d.loadEmail(r)
	if err != nil {
		return err
	}
	raw, err := d.store.Raw(r.Context(), ag.ID, m.ID)
	if err != nil {
		return err
	}
	download(w, "message.eml", raw)
	return nil
}

func (d *Dashboard) emailAttachment(w http.ResponseWriter, r *http.Request) error {
	ag, m, err := d.loadEmail(r)
	if err != nil {
		return err
	}
	idx, err := d.store.AttachmentIndex(r.Context(), ag.ID, m.ID, r.PathValue("attachment"))
	if err != nil {
		return err
	}
	raw, err := d.store.Raw(r.Context(), ag.ID, m.ID)
	if err != nil {
		return err
	}
	at, err := message.AttachmentAt(raw, idx)
	if err != nil {
		return store.ErrNotFound
	}
	download(w, at.Filename, at.Data)
	return nil
}

// download hands over a file as nothing in particular, so the browser saves it rather than opening it here.
func download(w http.ResponseWriter, name string, data []byte) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Write(data)
}

// line is what someone typed as one clean line, cut to a length.
func line(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if r := []rune(strings.Join(strings.Fields(s), " ")); len(r) > max {
		return string(r[:max])
	} else {
		return string(r)
	}
}

// --- agents and invites

func (d *Dashboard) agents(w http.ResponseWriter, r *http.Request) error {
	return d.agentList(w, r, http.StatusOK, "", "")
}

// invite is a join token as listed.
type invite struct {
	store.JoinToken
	State string // open, used, expired or revoked
}

// agentList shows the agents. open is the form to have open, with what's wrong with it.
func (d *Dashboard) agentList(w http.ResponseWriter, r *http.Request, status int, open, problem string) error {
	ctx := r.Context()
	agents, err := d.store.AgentRows(ctx, d.org)
	if err != nil {
		return err
	}
	tokens, err := d.store.JoinTokens(ctx, d.org)
	if err != nil {
		return err
	}
	var invites []invite
	for _, t := range slices.Backward(tokens) {
		i := invite{t, "open"}
		switch {
		case t.RevokedAt != nil:
			i.State = "revoked"
		case t.MaxUses != nil && t.Uses >= *t.MaxUses:
			i.State = "used"
		case t.ExpiresAt != nil && t.ExpiresAt.Before(time.Now()):
			i.State = "expired"
		}
		invites = append(invites, i)
	}
	// The ones that still work first.
	slices.SortStableFunc(invites, func(a, b invite) int {
		switch {
		case (a.State == "open") == (b.State == "open"):
			return 0
		case a.State == "open":
			return -1
		}
		return 1
	})
	domains, err := d.store.Domains(ctx, d.org)
	if err != nil {
		return err
	}
	if open == "" && r.URL.Query().Has("invite") {
		open = "invite"
	}
	return d.render(w, r, status, "agents", view{Nav: "agents", Title: "Agents", D: map[string]any{
		"Agents": agents, "Invites": invites, "Domains": domains, "Open": open, "Problem": problem, "Name": r.PostFormValue("name"), "DisplayName": r.PostFormValue("display_name"), "Label": r.PostFormValue("label"),
	}})
}

// secretPage shows something once. Reloading would send the form again, so its script puts Back in the address bar.
type secretPage struct {
	Text, Back string
	Prompt     string // what to tell the agent
	Items      []secretItem
}

type secretItem struct {
	Label, Value, Note string
	Block              bool
}

func (d *Dashboard) createInvite(w http.ResponseWriter, r *http.Request) error {
	dom, err := d.store.DomainInOrg(r.Context(), d.org, r.PostFormValue("domain"))
	if errors.Is(err, store.ErrNotFound) {
		return d.agentList(w, r, http.StatusBadRequest, "invite", "Add a domain first.")
	}
	if err != nil {
		return err
	}
	uses, err1 := strconv.Atoi(r.PostFormValue("uses"))
	days, err2 := strconv.Atoi(r.PostFormValue("days"))
	if err1 != nil || err2 != nil || uses < 0 || days < 0 || days > 3650 || uses > 1000000 {
		return d.agentList(w, r, http.StatusBadRequest, "invite", "Choose uses and an expiry.")
	}
	token, err := ops.NewJoinToken(r.Context(), d.store, dom, line(r.PostFormValue("label"), 200), uses, time.Duration(days)*24*time.Hour)
	if err != nil {
		return err
	}
	base := d.cfg.BaseURL
	text := pending(dom)
	return d.render(w, r, http.StatusOK, "secret", view{Nav: "agents", Title: "Invite created", D: secretPage{
		Text: text, Back: "/dashboard/agents",
		Prompt: fmt.Sprintf("Read %s/llms.txt and sign up for an email address with join token %s", base, token),
		Items: []secretItem{
			{Label: "MCP", Value: "claude mcp add --transport http mailsend " + base + "/mcp", Block: true},
			{Label: "Then tell it", Value: "Get yourself an email address with join token " + token, Block: true},
			{Label: "API", Value: fmt.Sprintf("curl -X POST %s/v1/agents -H 'Content-Type: application/json' \\\n  -d '{\"name\": \"billing-bot\", \"join_token\": \"%s\"}'", base, token), Block: true},
			{Label: "Token", Value: token},
		},
	}})
}

// pending says so when what's just been made can't be used yet.
func pending(dom store.Domain) string {
	if dom.VerifiedAt != nil {
		return ""
	}
	return "Works once " + dom.Name + " is verified."
}

func (d *Dashboard) revokeInvite(w http.ResponseWriter, r *http.Request) error {
	if err := d.store.RevokeJoinToken(r.Context(), d.org, r.PathValue("id")); err != nil {
		return err
	}
	return done(w, r, "/dashboard/agents", "revoked")
}

func (d *Dashboard) keyPage(w http.ResponseWriter, r *http.Request, title string, id, address, key, pending string) error {
	return d.render(w, r, http.StatusOK, "secret", view{Nav: "agents", Title: title, D: secretPage{
		Text: strings.TrimSpace("Anyone with this key can read and send this agent's mail. " + pending), Back: "/dashboard/agents/" + id,
		Items: []secretItem{
			{Label: "Address", Value: address},
			{Label: "Key", Value: key},
			{Label: "MCP", Value: fmt.Sprintf("claude mcp add --transport http mailsend %s/mcp --header \"Authorization: Bearer %s\"", d.cfg.BaseURL, key), Block: true},
		},
	}})
}

func (d *Dashboard) createAgent(w http.ResponseWriter, r *http.Request) error {
	dom, err := d.store.DomainInOrg(r.Context(), d.org, r.PostFormValue("domain"))
	if err != nil {
		return err
	}
	display := line(r.PostFormValue("display_name"), 100)
	a, key, err := ops.CreateAgent(r.Context(), d.store, dom, r.PostFormValue("name"), display)
	if err != nil {
		msg, known := explained(err)
		if !known {
			return err
		}
		return d.agentList(w, r, http.StatusBadRequest, "create", msg)
	}
	return d.keyPage(w, r, "Agent created", a.ID, a.Address, key, pending(dom))
}

func (d *Dashboard) agent(w http.ResponseWriter, r *http.Request) error {
	a, err := d.store.AgentRow(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	es, err := d.store.Emails(r.Context(), d.org, store.EmailFilter{AgentID: a.ID, Limit: 20})
	if err != nil {
		return err
	}
	hooks, err := d.store.Webhooks(r.Context(), a.ID)
	if err != nil {
		return err
	}
	_, domain, _ := strings.Cut(a.Address, "@")
	return d.render(w, r, http.StatusOK, "agent", view{Nav: "agents", Title: a.Address, D: map[string]any{"A": a, "Emails": es, "Hooks": hooks, "Domain": domain}})
}

func (d *Dashboard) changeAgent(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	a, err := d.store.AgentInOrg(ctx, d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	name, _, _ := strings.Cut(a.Address, "@")
	note := ""
	switch r.PathValue("do") {
	case "suspend":
		note, err = "suspended", d.store.Suspend(ctx, a.ID)
	case "resume":
		note, err = "resumed", d.store.Resume(ctx, a.ID)
	case "catch-all":
		note, err = "catch-all", d.store.SetCatchAll(ctx, a.DomainID, name)
	case "catch-all-off":
		note, err = "catch-all-off", d.store.SetCatchAll(ctx, a.DomainID, "")
	case "rotate-key":
		key, err := ops.NewKey(ctx, d.store, a.ID)
		if err != nil {
			return err
		}
		return d.keyPage(w, r, "New key created", a.ID, a.Address, key, "")
	default:
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return done(w, r, "/dashboard/agents/"+a.ID, note)
}

// --- webhooks

func (d *Dashboard) webhooks(w http.ResponseWriter, r *http.Request) error {
	return d.webhookList(w, r, http.StatusOK, "")
}

func (d *Dashboard) webhookList(w http.ResponseWriter, r *http.Request, status int, problem string) error {
	hooks, err := d.store.WebhookRows(r.Context(), d.org)
	if err != nil {
		return err
	}
	agents, err := d.store.AgentRows(r.Context(), d.org)
	if err != nil {
		return err
	}
	agent := r.FormValue("agent")
	return d.render(w, r, status, "webhooks", view{Nav: "webhooks", Title: "Webhooks", D: map[string]any{
		"Hooks": hooks, "Agents": agents, "Problem": problem, "Open": problem != "" || r.URL.Query().Has("add"), "URL": r.PostFormValue("url"), "Agent": agent, "Events": store.Events,
	}})
}

func (d *Dashboard) addWebhook(w http.ResponseWriter, r *http.Request) error {
	a, err := d.store.AgentInOrg(r.Context(), d.org, r.PostFormValue("agent"))
	if err != nil {
		return err
	}
	hook, key, err := api.AddWebhook(r.Context(), d.cfg, d.store, d.box, a, strings.TrimSpace(r.PostFormValue("url")), r.PostForm["events"])
	if err != nil {
		msg, known := explained(err)
		if !known {
			return err
		}
		return d.webhookList(w, r, http.StatusBadRequest, msg)
	}
	return d.render(w, r, http.StatusOK, "secret", view{Nav: "webhooks", Title: "Webhook created", D: secretPage{
		Text: "Verify requests with this secret and any Standard Webhooks library.", Back: "/dashboard/webhooks/" + hook.ID,
		Items: []secretItem{{Label: "Signing secret", Value: key}, {Label: "URL", Value: hook.URL}},
	}})
}

func (d *Dashboard) webhook(w http.ResponseWriter, r *http.Request) error {
	hook, err := d.store.WebhookRow(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	ds, err := d.store.Deliveries(r.Context(), hook.AgentID, hook.ID)
	if err != nil {
		return err
	}
	return d.render(w, r, http.StatusOK, "webhook", view{Nav: "webhooks", Title: "Webhook", D: map[string]any{"Hook": hook, "Deliveries": ds, "Settled": slices.ContainsFunc(ds, func(v store.Delivery) bool { return v.Status != "pending" })}})
}

func (d *Dashboard) changeWebhook(w http.ResponseWriter, r *http.Request) error {
	hook, err := d.store.WebhookRow(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	switch r.PathValue("do") {
	case "test":
		if _, err := d.store.TestWebhook(r.Context(), hook.AgentID, hook.ID); err != nil {
			return err
		}
		return done(w, r, "/dashboard/webhooks/"+hook.ID, "")
	case "delete":
		if err := d.store.DeleteWebhook(r.Context(), hook.AgentID, hook.ID); err != nil {
			return err
		}
		return done(w, r, "/dashboard/webhooks", "webhook-deleted")
	}
	return store.ErrNotFound
}

func (d *Dashboard) retryDelivery(w http.ResponseWriter, r *http.Request) error {
	hook, err := d.store.WebhookRow(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	if _, err := d.store.RetryDelivery(r.Context(), hook.AgentID, hook.ID, r.PathValue("delivery")); err != nil {
		return err
	}
	return done(w, r, "/dashboard/webhooks/"+hook.ID, "")
}

func (d *Dashboard) settings(w http.ResponseWriter, r *http.Request) error {
	hash, err := d.passwordHash(r)
	if err != nil {
		return err
	}
	return d.render(w, r, http.StatusOK, "settings", view{Nav: "settings", Title: "Settings", D: map[string]any{
		"HasPassword": hash != nil, "MaxMB": d.cfg.MaxMessageBytes >> 20, "PerHour": d.cfg.SendsPerHour, "PerThread": d.cfg.SendsPerThreadHour, "Private": d.cfg.AllowPrivateWebhooks,
	}})
}
