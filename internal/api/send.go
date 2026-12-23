package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"mime"
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

const maxRecipients = 50

// addresses reads one address or a list of them.
type addresses []string

func (a *addresses) UnmarshalJSON(b []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte(`"`)) {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*a = addresses{s}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

type content struct {
	Text        string `json:"text"`
	HTML        string `json:"html"`
	Attachments []file `json:"attachments"`
}

type file struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	// Content is base64.
	Content []byte `json:"content"`
}

func (a *API) sendMessage(w http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	var in struct {
		To      addresses `json:"to"`
		Cc      addresses `json:"cc"`
		Bcc     addresses `json:"bcc"`
		Subject string    `json:"subject"`
		// InReplyTo and References place it in a conversation, by Message-ID.
		InReplyTo  string   `json:"in_reply_to"`
		References []string `json:"references"`
		content
	}
	if err := readJSON(w, r, a.bodyLimit(), &in); err != nil {
		return nil, err
	}
	for _, id := range append([]string{in.InReplyTo}, in.References...) {
		if id != "" && !message.IsID(id) {
			return nil, bad("%q isn't a Message-ID, such as <abc@example.com>.", id)
		}
	}
	if len(in.References) > 100 {
		return nil, bad("references can have at most 100 ids.")
	}
	return result(a.queue(r.Context(), ag, draft{to: in.To, cc: in.Cc, bcc: in.Bcc, subject: in.Subject, inReplyTo: in.InReplyTo, refs: in.References, content: in.content, idempotencyKey: r.Header.Get("Idempotency-Key")}))
}

func (a *API) reply(w http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	var in struct {
		ReplyAll bool `json:"reply_all"`
		content
	}
	if err := readJSON(w, r, a.bodyLimit(), &in); err != nil {
		return nil, err
	}
	return result(a.answer(r.Context(), ag, r.PathValue("id"), in.ReplyAll, draft{content: in.content, idempotencyKey: r.Header.Get("Idempotency-Key")}))
}

// answer replies to a message, and marks it read: it's been dealt with.
func (a *API) answer(ctx context.Context, ag store.Agent, id string, all bool, d draft) (store.Message, error) {
	m, err := a.store.Message(ctx, ag.ID, id)
	if err != nil {
		return m, err
	}
	d.subject, d.threadID, d.inReplyTo, d.refs = message.ReplySubject(m.Subject), m.ThreadID, m.MessageID, m.Refs
	d.to, d.cc = replyTo(m, ag.Address, all)
	if len(d.to) == 0 {
		return store.Message{}, bad("That email has no address to reply to.")
	}
	if m.MessageID != "" {
		d.refs = append(d.refs[:len(d.refs):len(d.refs)], m.MessageID)
	}
	// Following up its own email: what the recipients have is the id SES gave it.
	if id := a.sentAs(m); id != "" {
		d.inReplyTo = id
		d.refs = append(d.refs, id)
	}
	// The first says what conversation this is; the last few place it.
	if n := len(d.refs); n > 20 {
		d.refs = append([]string{d.refs[0]}, d.refs[n-19:]...)
	}
	sent, err := a.queue(ctx, ag, d)
	if err != nil {
		return sent, err
	}
	// It's on its way: an error now would only have it sent again.
	if err := a.store.SetRead(ctx, ag.ID, m.ID, true); err != nil {
		a.log.Error("marking an answered message read", "err", err)
	}
	return sent, nil
}

// sentAs is the Message-ID SES gave an email it sent, in place of its own.
func (a *API) sentAs(m store.Message) string {
	if m.Direction != "out" || m.ProviderID == nil || !a.relay().IsSES() {
		return ""
	}
	return "<" + *m.ProviderID + "@" + a.relay().SESDomain() + ">"
}

// replyTo is who a reply goes to: the sender, or with all, everyone else on it too, never the agent itself.
func replyTo(m store.Message, self string, all bool) (to, cc []string) {
	skip := map[string]bool{strings.ToLower(self): true}
	add := func(list *[]string, addrs []string) {
		for _, a := range addrs {
			if k := strings.ToLower(a); a != "" && !skip[k] {
				skip[k] = true
				*list = append(*list, a)
			}
		}
	}
	if m.Direction == "out" {
		add(&to, m.To)
		if all {
			add(&cc, m.Cc)
		}
		return to, cc
	}
	// Addresses it was reached at are its own as well: a +tag, or one it catches for the domain.
	for _, d := range m.DeliveredTo {
		skip[strings.ToLower(d)] = true
	}
	if add(&to, m.ReplyTo); len(to) == 0 {
		add(&to, []string{m.From})
	}
	if all {
		add(&cc, append(append([]string{}, m.To...), m.Cc...))
	}
	return to, cc
}

// Send sends a plain email from an agent on behalf of whoever runs the server.
func (a *API) Send(ctx context.Context, ag store.Agent, to, subject, text string) (store.Message, error) {
	return a.queue(ctx, ag, draft{to: []string{to}, subject: subject, content: content{Text: text}})
}

type draft struct {
	to, cc, bcc []string
	subject     string
	content
	threadID, inReplyTo string
	idempotencyKey      string
	refs                []string
}

func (a *API) queue(ctx context.Context, ag store.Agent, d draft) (store.Message, error) {
	var none store.Message
	if !a.relay().Enabled() {
		return none, problem{http.StatusServiceUnavailable, "sending_off", "This server has no relay set up, so it can only receive. Ask whoever runs it to set one up."}
	}
	total := 0
	for _, l := range []*[]string{&d.to, &d.cc, &d.bcc} {
		out := []string{}
		for _, s := range *l {
			addr, err := cleanAddress(s)
			if err != nil {
				return none, err
			}
			out = append(out, addr)
		}
		*l = out
		total += len(out)
	}
	switch {
	case total == 0:
		return none, bad("Say who it's to.")
	case total > maxRecipients:
		return none, bad("An email can go to at most %d people.", maxRecipients)
	case !plain(d.subject) || len(d.subject) > message.MaxSubject:
		return none, bad("subject must be one line of up to %d characters.", message.MaxSubject)
	case strings.TrimSpace(d.Text) == "" && strings.TrimSpace(d.HTML) == "":
		return none, bad("Give the email a text or html body.")
	case strings.Contains(d.Text+d.HTML, "\x00"):
		return none, bad("The body can't have NUL characters.")
	}
	if len(d.idempotencyKey) > 255 || !plain(d.idempotencyKey) {
		return none, bad("An idempotency key can be up to 255 characters.")
	}

	hash := sha256.New()
	json.NewEncoder(hash).Encode([]any{d.to, d.cc, d.bcc, d.subject, d.content, d.threadID, d.inReplyTo})
	text := d.Text
	if strings.TrimSpace(text) == "" {
		text = message.HTMLToText(d.HTML)
	}
	_, domain, _ := strings.Cut(ag.Address, "@")
	o := message.Outgoing{
		MessageID: "<" + strings.TrimPrefix(secret.NewToken(""), "-") + "@" + domain + ">",
		From:      message.Address{Name: ag.DisplayName, Address: ag.Address},
		To:        d.to, Cc: d.cc, Subject: d.subject, Text: text, HTML: d.HTML,
		InReplyTo: d.inReplyTo, References: d.refs, Date: time.Now(),
	}
	for _, at := range d.Attachments {
		ct, params, err := mime.ParseMediaType(at.ContentType)
		if at.ContentType == "" {
			ct = "application/octet-stream"
		} else if err != nil || len(params) > 0 && params["charset"] == "" || strings.HasPrefix(ct, "multipart/") || strings.HasPrefix(ct, "message/") {
			return none, bad("%q isn't a content_type an attachment can have.", at.ContentType)
		}
		if !plain(at.Filename) || at.Filename == "" {
			return none, bad("Each attachment needs a filename.")
		}
		o.Attachments = append(o.Attachments, message.Attachment{Filename: at.Filename, ContentType: ct, Data: at.Content})
	}
	raw, err := a.compose(ctx, ag, o)
	if err != nil {
		return none, err
	}
	m, err := a.store.Queue(ctx, store.Queued{
		Agent: ag, Out: o, Bcc: d.bcc, ThreadID: d.threadID, Raw: raw, IdempotencyKey: d.idempotencyKey, RequestHash: hash.Sum(nil),
		PerHour: a.cfg.SendsPerHour, PerThreadHour: a.cfg.SendsPerThreadHour,
	})
	if err != nil {
		return none, err
	}
	a.wake()
	return m, nil
}

// compose writes an email and signs it for the agent's domain.
func (a *API) compose(ctx context.Context, ag store.Agent, o message.Outgoing) ([]byte, error) {
	raw, err := message.Compose(o)
	if err != nil {
		return nil, err
	}
	d, err := a.store.DomainByID(ctx, ag.DomainID)
	if err != nil {
		return nil, err
	}
	key, err := a.box.Open(d.DKIMKeySealed, "dkim:"+d.Name)
	if err != nil {
		return nil, err
	}
	if raw, err = message.Sign(raw, key, d.Name, d.DKIMSelector); err != nil {
		return nil, err
	}
	if int64(len(raw)) > a.cfg.MaxMessageBytes {
		return nil, problem{http.StatusRequestEntityTooLarge, "too_large", "The email and its attachments are too large."}
	}
	return raw, nil
}

// bodyLimit leaves room for base64, which is a third larger than what it carries.
func (a *API) bodyLimit() int64 { return a.cfg.MaxMessageBytes*3/2 + 1<<20 }

func cleanAddress(s string) (string, error) {
	p, err := mail.ParseAddress(s)
	if err != nil {
		return "", bad("%q isn't an email address.", s)
	}
	at := strings.LastIndex(p.Address, "@")
	local, domain := p.Address[:at], p.Address[at+1:]
	domain, err = idna.Lookup.ToASCII(domain)
	if err != nil || !ascii(local) || strings.ContainsAny(local, " \"<>(),;:\\[]") || len(p.Address) > 254 {
		return "", bad("%q isn't an address mail can be sent to.", s)
	}
	return local + "@" + strings.ToLower(domain), nil
}

func ascii(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r > 126 || r < 33 }) < 0
}

// plain is whether text has no line breaks or other control characters, which could add headers.
func plain(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
