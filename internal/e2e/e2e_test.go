// Package e2e runs the whole server against a real Postgres, with a stand-in for the relay and for DNS. It needs
// MAILSEND_TEST_DATABASE_URL, for a user that may create databases.
package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-smtp"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/dashboard"
	"github.com/dandan002/mailsend/internal/inbound"
	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/outbound"
	"github.com/dandan002/mailsend/internal/relay"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
	"github.com/dandan002/mailsend/internal/webhook"
)

// --- stand-ins

type fakeDNS struct {
	mu  sync.Mutex
	txt map[string]string
}

func (d *fakeDNS) set(name, value string) { d.mu.Lock(); d.txt[name] = value; d.mu.Unlock() }
func (d *fakeDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.txt[strings.TrimSuffix(name, ".")]; ok {
		return []string{v}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}
func (d *fakeDNS) LookupMXHosts(_ context.Context, name string) ([]string, error) {
	v, err := d.LookupTXT(context.Background(), "mx:"+name)
	return v, err
}
func (d *fakeDNS) LookupHost(context.Context, string) ([]string, error) {
	return []string{"203.0.113.9"}, nil
}
func (d *fakeDNS) Zone(context.Context, string) (string, []string) {
	return "example", []string{"ada.ns.cloudflare.com."}
}
func (d *fakeDNS) LookupMX(context.Context, string) ([]*net.MX, error)        { return nil, nil }
func (d *fakeDNS) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) { return nil, nil }
func (d *fakeDNS) LookupAddr(context.Context, string) ([]string, error)       { return nil, nil }

type sentMail struct {
	from string
	to   []string
	raw  []byte
	id   string
}

// relay answers like SES, and refuses or defers recipients told to.
type fakeRelay struct {
	mu     sync.Mutex
	sent   []sentMail
	answer map[string]int
}

func (r *fakeRelay) NewSession(*smtp.Conn) (smtp.Session, error) {
	return &relaySession{fakeRelay: r}, nil
}
func (r *fakeRelay) set(to string, code int) { r.mu.Lock(); r.answer[to] = code; r.mu.Unlock() }
func (r *fakeRelay) all() []sentMail {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sentMail{}, r.sent...)
}

type relaySession struct {
	*fakeRelay
	m sentMail
}

func (s *relaySession) Reset()                                      { s.m = sentMail{} }
func (s *relaySession) Logout() error                               { return nil }
func (s *relaySession) Mail(from string, _ *smtp.MailOptions) error { s.m.from = from; return nil }
func (s *relaySession) Rcpt(to string, _ *smtp.RcptOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.answer[to]; c != 0 {
		return &smtp.SMTPError{Code: c, Message: "no thanks"}
	}
	s.m.to = append(s.m.to, to)
	return nil
}
func (s *relaySession) Data(r io.Reader) error {
	s.m.raw, _ = io.ReadAll(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.id = fmt.Sprintf("0100-ses-%d", len(s.sent)+1)
	s.sent = append(s.sent, s.m)
	return &smtp.SMTPError{Code: 250, EnhancedCode: smtp.NoEnhancedCode, Message: "Ok " + s.m.id}
}

// --- the server under test

type env struct {
	t         *testing.T
	store     *store.Store
	pool      *pgxpool.Pool
	dns       *fakeDNS
	relay     *fakeRelay
	url       string
	relayPort int
	sending   *relay.Source
	smtp      string
	domain    store.Domain
	join      string
	// The outside world's domain, x.example, and its signing key.
	theirKey []byte
}

func listen(t *testing.T) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// database is an empty one of the test's own, dropped afterwards.
func database(t *testing.T) (*store.Store, *pgxpool.Pool) {
	url := os.Getenv("MAILSEND_TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("MAILSEND_TEST_DATABASE_URL isn't set")
		}
		t.Skip("MAILSEND_TEST_DATABASE_URL isn't set")
	}
	t.Parallel()
	ctx := context.Background()
	server, err := pgxpool.New(ctx, url)
	must(t, err)
	name := "mailsend_" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "_")
	_, err = server.Exec(ctx, `drop database if exists `+name)
	must(t, err)
	_, err = server.Exec(ctx, `create database `+name)
	must(t, err)
	conf, err := pgxpool.ParseConfig(url)
	must(t, err)
	conf.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, conf)
	must(t, err)
	st, err := store.OpenConfig(ctx, conf.Copy())
	must(t, err)
	t.Cleanup(func() {
		st.Close()
		pool.Close()
		server.Exec(ctx, `drop database if exists `+name)
		server.Close()
	})
	must(t, st.Migrate(ctx))
	must(t, st.Migrate(ctx))
	return st, pool
}

func start(t *testing.T, change func(*config.Config)) *env {
	st, pool := database(t)
	ctx, cancel := context.WithCancel(context.Background())
	box, err := secret.LoadBox("", t.TempDir())
	must(t, err)

	e := &env{t: t, store: st, pool: pool, dns: &fakeDNS{txt: map[string]string{}}, relay: &fakeRelay{answer: map[string]int{}}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	relayL := listen(t)
	relayS := smtp.NewServer(e.relay)
	go relayS.Serve(relayL)

	cfg := config.Config{Hostname: "mail.a.example", BaseURL: "https://mail.a.example", MaxMessageBytes: 5 << 20}
	// The API believes it's SES; the sender is pointed at the stand-in.
	cfg.Relay = config.Relay{Host: "email-smtp.us-west-2.amazonaws.com", TLS: "none"}
	if change != nil {
		change(&cfg)
	}
	e.relayPort = relayL.Addr().(*net.TCPAddr).Port
	sending, err := relay.New(ctx, cfg.Relay, st, box)
	must(t, err)
	e.sending = sending
	sender := outbound.New(cfg.Hostname, func() config.Relay {
		r := sending.Get()
		if r.IsSES() {
			r.Host, r.Port = "127.0.0.1", e.relayPort
		}
		return r
	}, st, log)
	a := api.New(cfg, sending.Get, st, box, sender.Wake, log)
	in, err := inbound.New(cfg, st, e.dns, log)
	must(t, err)
	inL := listen(t)
	go in.Serve(inL)
	org, err := st.Org(ctx, "default")
	must(t, err)
	web := httptest.NewServer(dashboard.New(cfg, org, sending, st, box, a, e.dns, sender.Wake, log).Handler(a.Handler()))
	e.url, e.smtp = web.URL, inL.Addr().String()
	var wg sync.WaitGroup
	hooks := webhook.New(cfg, st, box, log)
	wg.Go(func() { a.Run(ctx, hooks.Wake) })
	wg.Go(func() { hooks.Run(ctx) })
	wg.Go(func() { sender.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		web.Close()
		in.Close()
		relayS.Close()
	})

	private, public, err := message.NewDKIMKey()
	must(t, err)
	must(t, st.AddDomain(ctx, store.Domain{OrgID: org, Name: "a.example", VerifyToken: "v", DKIMSelector: "mailsend", DKIMKeySealed: box.Seal(private, "dkim:a.example"), DKIMPublic: public}))
	e.dns.set("mailsend._domainkey.a.example", "v=DKIM1; k=rsa; p="+public)
	e.domain, err = st.Domain(ctx, org, "a.example")
	must(t, err)
	e.join = secret.NewToken(secret.JoinTokenPrefix)
	must(t, st.AddJoinToken(ctx, e.domain, secret.Hash(e.join), "", nil, nil))
	must(t, st.MarkVerified(ctx, e.domain.ID))

	theirs, theirPublic, err := message.NewDKIMKey()
	must(t, err)
	e.theirKey = theirs
	e.dns.set("s._domainkey.x.example", "v=DKIM1; k=rsa; p="+theirPublic)
	e.dns.set("_dmarc.x.example", "v=DMARC1; p=reject")
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type obj = map[string]any

func (e *env) call(method, path, key string, body any, headers ...string) (int, obj) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.url+path, r)
	must(e.t, err)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	must(e.t, err)
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := obj{}
	if json.Unmarshal(raw, &out) != nil {
		out["raw"] = string(raw)
	}
	return res.StatusCode, out
}

// ok calls and fails the test unless it works.
func (e *env) ok(method, path, key string, body any, headers ...string) obj {
	e.t.Helper()
	code, out := e.call(method, path, key, body, headers...)
	if code >= 300 {
		e.t.Fatalf("%s %s: %d %v", method, path, code, out)
	}
	return out
}

func (e *env) refused(want int, method, path, key string, body any, headers ...string) {
	e.t.Helper()
	if code, out := e.call(method, path, key, body, headers...); code != want {
		e.t.Errorf("%s %s: got %d %v, want %d", method, path, code, out, want)
	}
}

func (e *env) signUp(name string) string {
	e.t.Helper()
	return e.ok("POST", "/v1/agents", "", obj{"name": name, "display_name": "Bot " + name, "join_token": e.join})["key"].(string)
}

func (e *env) messages(key, query string) []any {
	e.t.Helper()
	return e.ok("GET", "/v1/messages?"+query, key, nil)["messages"].([]any)
}

// mail is an email from ana@x.example, signed by x.example.
func (e *env) mail(headers, body string) []byte {
	raw := []byte(strings.ReplaceAll("From: Ana <ana@x.example>\n"+headers+"\n\n"+body+"\n", "\n", "\r\n"))
	raw, err := message.Sign(raw, e.theirKey, "x.example", "s")
	must(e.t, err)
	return raw
}

func (e *env) deliver(raw []byte, to ...string) error {
	// Like most mail servers: encrypted, without minding who signed the certificate.
	c, err := smtp.DialStartTLS(e.smtp, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return err
	}
	defer c.Close()
	return c.SendMail("ana@x.example", to, bytes.NewReader(raw))
}

func (e *env) eventually(what string, fn func() bool) {
	e.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if fn() {
			return
		}
	}
	e.t.Fatalf("never happened: %s", what)
}

func smtpCode(err error) int {
	var s *smtp.SMTPError
	if errors.As(err, &s) {
		return s.Code
	}
	return 0
}

// --- tests

func TestConversation(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("billing")

	// The agent is already waiting when the mail comes.
	got := make(chan []any)
	began := time.Now()
	go func() { got <- e.messages(key, "unread=true&wait=30") }()
	time.Sleep(200 * time.Millisecond)
	must(t, e.deliver(e.mail("To: billing@a.example, bo@x.example\nSubject: Invoice\nMessage-ID: <1@x.example>", "Can you send invoice 42?"), "billing@a.example"))
	ms := <-got
	if len(ms) != 1 || time.Since(began) > 5*time.Second {
		t.Fatalf("got %d messages after %s", len(ms), time.Since(began))
	}
	m := ms[0].(obj)
	if m["new_text"] != "Can you send invoice 42?" || m["from"] != "ana@x.example" || m["sender_verified"] != true || m["dmarc"] != "pass" || m["automated"] != false {
		t.Errorf("got %v", m)
	}
	id := m["id"].(string)
	e.ok("POST", "/v1/messages/"+id+"/read", key, nil)
	if ms := e.messages(key, "unread=true"); len(ms) != 0 {
		t.Errorf("still unread: %v", ms)
	}

	// It replies to everyone, and the relay gets a signed email in the same thread.
	r := e.ok("POST", "/v1/messages/"+id+"/reply", key, obj{"text": "Attached.", "reply_all": true, "attachments": []obj{{"filename": "42.pdf", "content_type": "application/pdf", "content": []byte("%PDF")}}})
	if r["status"] != "queued" || r["thread_id"] != m["thread_id"] {
		t.Errorf("got %v", r)
	}
	e.eventually("the reply is sent", func() bool { return e.ok("GET", "/v1/messages/"+r["id"].(string), key, nil)["status"] == "sent" })
	out := e.relay.all()[0]
	p := message.Parse(out.raw, out.from)
	if out.from != "billing@a.example" || strings.Join(out.to, " ") != "ana@x.example bo@x.example" || p.Subject != "Re: Invoice" || p.InReplyTo[0] != "<1@x.example>" || p.Cc[0] != "bo@x.example" || p.From.Name != "Bot billing" {
		t.Errorf("relay got %v %+v", out.to, p)
	}
	if len(p.Attachments) != 1 || string(p.Attachments[0].Data) != "%PDF" {
		t.Errorf("attachments: %+v", p.Attachments)
	}
	v, err := dkim.VerifyWithOptions(bytes.NewReader(out.raw), &dkim.VerifyOptions{LookupTXT: func(n string) ([]string, error) { return e.dns.LookupTXT(context.Background(), n) }})
	if err != nil || len(v) != 1 || v[0].Err != nil || v[0].Domain != "a.example" {
		t.Errorf("signature: %v %v", v, err)
	}

	// She answers the id SES gave it, which is the only one she ever saw.
	must(t, e.deliver(e.mail("To: billing@a.example\nSubject: Something else\nMessage-ID: <2@x.example>\nIn-Reply-To: <"+out.id+"@us-west-2.amazonses.com>", "Thanks!\n\nOn Tue, 3 Mar 2026, Billing wrote:\n> Attached."), "billing@a.example"))
	th := e.ok("GET", "/v1/threads/"+m["thread_id"].(string), key, nil)["messages"].([]any)
	if len(th) != 3 || th[2].(obj)["new_text"] != "Thanks!" {
		t.Errorf("thread: %v", th)
	}

	// Following up its own email names that id too.
	e.ok("POST", "/v1/messages/"+r["id"].(string)+"/reply", key, obj{"text": "PS"})
	e.eventually("the follow-up is sent", func() bool { return len(e.relay.all()) == 2 })
	if p := message.Parse(e.relay.all()[1].raw, "x"); p.InReplyTo[0] != "<"+out.id+"@us-west-2.amazonses.com>" || p.To[0] != "ana@x.example" {
		t.Errorf("follow-up: %+v", p)
	}
}

func TestSignUp(t *testing.T) {
	e := start(t, nil)
	e.signUp("one")
	in := func(name, token string) obj { return obj{"name": name, "join_token": token} }
	e.refused(409, "POST", "/v1/agents", "", in("one", e.join))
	e.refused(409, "POST", "/v1/agents", "", in("postmaster", e.join))
	e.refused(400, "POST", "/v1/agents", "", in("a@b", e.join))
	e.refused(401, "POST", "/v1/agents", "", in("two", "msj_wrong"))
	e.refused(401, "POST", "/v1/agents", "", in("two", ""))
	e.refused(400, "POST", "/v1/agents", "", obj{"nme": "two"})
	e.refused(401, "GET", "/v1/me", "", nil)
	e.refused(401, "GET", "/v1/me", "ms_wrong", nil)

	// A single-use token works once, even for many at a time, and a name that's taken doesn't use it up.
	token, uses := secret.NewToken(secret.JoinTokenPrefix), 1
	must(t, e.store.AddJoinToken(context.Background(), e.domain, secret.Hash(token), "", &uses, nil))
	e.refused(409, "POST", "/v1/agents", "", in("one", token))
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for i := range 8 {
		wg.Go(func() {
			if code, _ := e.call("POST", "/v1/agents", "", in(fmt.Sprintf("racer%d", i), token)); code == 201 {
				mu.Lock()
				made++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if made != 1 {
		t.Errorf("a single-use token made %d agents", made)
	}

	past := time.Now().Add(-time.Minute)
	must(t, e.store.AddJoinToken(context.Background(), e.domain, secret.Hash("msj_old"), "", nil, &past))
	e.refused(401, "POST", "/v1/agents", "", in("late", "msj_old"))
}

func TestAgentsSeeOnlyTheirOwn(t *testing.T) {
	e := start(t, nil)
	one, two := e.signUp("one"), e.signUp("two")
	must(t, e.deliver(e.mail("To: one@a.example\nSubject: Private\nMessage-ID: <1@x.example>\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=b", "--b\n\nhi\n--b\nContent-Type: text/html\nContent-Disposition: attachment; filename=a.html\n\n<script>\n--b--"), "one@a.example"))
	m := e.messages(one, "")[0].(obj)
	id, thread := m["id"].(string), m["thread_id"].(string)
	at := m["attachments"].([]any)[0].(obj)["id"].(string)
	if got := e.ok("GET", "/v1/messages/"+id+"/attachments/"+at, one, nil)["raw"]; got != "<script>" {
		t.Errorf("attachment: %q", got)
	}
	if ms := e.messages(two, "direction=all"); len(ms) != 0 {
		t.Errorf("two sees %v", ms)
	}
	for _, path := range []string{"/v1/messages/" + id, "/v1/messages/" + id + "/raw", "/v1/messages/" + id + "/attachments/" + at, "/v1/threads/" + thread, "/v1/messages/nonsense"} {
		e.refused(404, "GET", path, two, nil)
	}
	e.refused(404, "POST", "/v1/messages/"+id+"/read", two, nil)
	e.refused(404, "POST", "/v1/messages/"+id+"/reply", two, obj{"text": "x"})
	if ms := e.messages(two, "direction=all&thread_id="+thread); len(ms) != 0 {
		t.Errorf("two sees a thread: %v", ms)
	}
}

func TestReceiving(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("bot")
	raw := e.mail("To: bot@a.example\nSubject: Hi\nMessage-ID: <1@x.example>", "hi")

	if c := smtpCode(e.deliver(raw, "nobody@a.example")); c != 550 {
		t.Errorf("unknown address: %d", c)
	}
	if c := smtpCode(e.deliver(raw, "ana@elsewhere.example")); c != 550 {
		t.Errorf("relaying: %d", c)
	}
	if c := smtpCode(e.deliver([]byte("From: a@y.example, ana@x.example\r\n\r\nhi\r\n"), "bot@a.example")); c != 550 {
		t.Errorf("two senders: %d", c)
	}
	// Forged, over loopback, where the real sender can't be known: accepted, and marked.
	must(t, e.deliver([]byte("From: ceo@x.example\r\nSubject: Wire money\r\n\r\nnow\r\n"), "bot@a.example"))
	if m := e.messages(key, "")[0].(obj); m["sender_verified"] != false || m["dmarc"] != "fail" {
		t.Errorf("unproven: %v", m)
	}

	// The same email again, by a +tag, is one message.
	must(t, e.deliver(raw, "bot@a.example"))
	must(t, e.deliver(append([]byte("Received: from elsewhere\r\n"), raw...), "Bot+tag@a.example"))
	ms := e.messages(key, "")
	if len(ms) != 2 || len(ms[1].(obj)["delivered_to"].([]any)) != 2 {
		t.Errorf("got %v", ms)
	}

	// Broken mail is still kept.
	must(t, e.deliver([]byte("From: z@y.example\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=nope\r\n\r\nodd \x00\xff\r\n"), "bot@a.example"))
	if ms := e.messages(key, ""); len(ms) != 3 {
		t.Errorf("got %d messages", len(ms))
	}

	// Unclaimed addresses go to the catch-all, but not those that can get certificates issued.
	must(t, e.store.SetCatchAll(context.Background(), e.domain.ID, "bot"))
	must(t, e.deliver(e.mail("To: acme@a.example\nMessage-ID: <9@x.example>", "caught"), "acme@a.example"))
	if c := smtpCode(e.deliver(raw, "admin@a.example")); c != 550 {
		t.Errorf("admin@: %d", c)
	}
	// A reply-all from there doesn't write to itself.
	ms = e.messages(key, "order=desc&limit=1")
	r := e.ok("POST", "/v1/messages/"+ms[0].(obj)["id"].(string)+"/reply", key, obj{"text": "ok", "reply_all": true})
	if len(r["cc"].([]any)) != 0 {
		t.Errorf("cc: %v", r["cc"])
	}
}

func TestSending(t *testing.T) {
	e := start(t, func(c *config.Config) { c.SendsPerHour = 5 })
	key := e.signUp("bot")
	body := obj{"to": "Ana <ana@X.example>", "bcc": []string{"secret@x.example"}, "subject": "Hi", "html": "<p>Hello</p>"}
	first := e.ok("POST", "/v1/messages", key, body, "Idempotency-Key", "k1")
	if again := e.ok("POST", "/v1/messages", key, body, "Idempotency-Key", "k1"); again["id"] != first["id"] {
		t.Error("a retried request made another email")
	}
	e.refused(409, "POST", "/v1/messages", key, obj{"to": "bo@x.example", "text": "x"}, "Idempotency-Key", "k1")
	e.eventually("it's sent", func() bool { return len(e.relay.all()) == 1 })
	out := e.relay.all()[0]
	if strings.Join(out.to, " ") != "ana@x.example secret@x.example" || bytes.Contains(out.raw, []byte("secret@")) || message.Parse(out.raw, "x").Text != "Hello" {
		t.Errorf("relay got %v\n%s", out.to, out.raw)
	}

	for _, b := range []obj{{"text": "x"}, {"to": "ana@x.example"}, {"to": "nope", "text": "x"}, {"to": "a@x.example", "text": "x", "subject": "a\r\nBcc: b@x.example"}, {"to": "a@x.example\r\nRCPT TO:<b@x.example>", "text": "x"}, {"to": "a@x.example", "text": "x", "attachments": []obj{{"filename": "a\r\nb", "content": ""}}}} {
		e.refused(400, "POST", "/v1/messages", key, b)
	}

	// One recipient takes it, one never will, one can't just now.
	e.relay.set("never@x.example", 550)
	e.relay.set("later@x.example", 451)
	id := e.ok("POST", "/v1/messages", key, obj{"to": []string{"ana@x.example", "never@x.example", "later@x.example"}, "text": "x"})["id"].(string)
	e.eventually("the first two are settled", func() bool {
		m := e.ok("GET", "/v1/messages/"+id, key, nil)
		return m["status"] == "queued" && m["sent_at"] != nil
	})
	e.relay.set("later@x.example", 0)
	_, err := e.pool.Exec(context.Background(), `update messages set next_attempt_at = now() where id = $1`, id)
	must(t, err)
	e.eventually("the third is", func() bool { return e.ok("GET", "/v1/messages/"+id, key, nil)["status"] == "sent" })
	if all := e.relay.all(); len(all) != 3 || strings.Join(all[2].to, " ") != "later@x.example" {
		t.Errorf("relay got %+v", all)
	}
	if m := e.ok("GET", "/v1/messages/"+id, key, nil); len(m["refused_recipients"].([]any)) != 1 {
		t.Errorf("got %v", m)
	}
	id = e.ok("POST", "/v1/messages", key, obj{"to": "never@x.example", "text": "x"})["id"].(string)
	e.eventually("a refused email fails", func() bool { return e.ok("GET", "/v1/messages/"+id, key, nil)["status"] == "failed" })

	e.ok("POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "4"})
	e.ok("POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "5"})
	e.refused(429, "POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "6"})
}

func TestSuspendAndRotate(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("bot")
	fresh := e.ok("POST", "/v1/me/rotate-key", key, nil)["key"].(string)
	e.refused(401, "GET", "/v1/me", key, nil)
	e.relay.set("ana@x.example", 451)
	id := e.ok("POST", "/v1/messages", fresh, obj{"to": "ana@x.example", "text": "x"})["id"].(string)
	e.eventually("it's put off", func() bool { return e.ok("GET", "/v1/messages/"+id, fresh, nil)["error"] != nil })
	ag, err := e.store.AgentByAddress(context.Background(), e.domain.OrgID, "bot@a.example")
	must(t, err)
	must(t, e.store.Suspend(context.Background(), ag.ID))
	e.refused(401, "GET", "/v1/me", fresh, nil)
	if c := smtpCode(e.deliver(e.mail("To: bot@a.example", "x"), "bot@a.example")); c != 550 {
		t.Errorf("mail to a suspended agent: %d", c)
	}
	must(t, e.store.Resume(context.Background(), ag.ID))
	if m := e.ok("GET", "/v1/messages/"+id, fresh, nil); m["status"] != "failed" {
		t.Errorf("mail queued before the suspension is %v", m["status"])
	}
}

func TestAgentsWriteToEachOther(t *testing.T) {
	e := start(t, nil)
	one, two := e.signUp("one"), e.signUp("two")
	e.ok("POST", "/v1/messages", one, obj{"to": "two@a.example", "subject": "Hi", "text": "Ready?"})
	e.eventually("it's sent", func() bool { return len(e.relay.all()) == 1 })
	raw := e.relay.all()[0].raw
	// The server knows its own domains' keys without DNS.
	e.dns.set("mailsend._domainkey.a.example", "")
	must(t, e.deliver(raw, "two@a.example"))
	must(t, e.deliver(bytes.Replace(raw, []byte("Ready?"), []byte("Pay me"), 1), "two@a.example"))
	ms := e.messages(two, "")
	if m := ms[0].(obj); m["sender_verified"] != true || m["dkim"] != "pass" || m["automated"] != false {
		t.Errorf("got %v", m)
	}
	if m := ms[1].(obj); m["sender_verified"] != false || m["dkim"] != "fail" {
		t.Errorf("changed on the way: %v", m)
	}
}

// An app that moves here from another mail service carries on the conversations it had there.
func TestCarryingOnAConversation(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("bot")
	// Sent and answered before the move: this server has never seen <old@x.example>.
	out := e.ok("POST", "/v1/messages", key, obj{"to": "ana@x.example", "cc": []string{"bo@x.example"}, "subject": "Re: Q3", "text": "Here", "in_reply_to": "<old@x.example>", "references": []string{"<first@x.example>", "<old@x.example>"}})
	e.eventually("it's sent", func() bool { return len(e.relay.all()) == 1 })
	sent := e.relay.all()[0]
	if p := message.Parse(sent.raw, "x"); p.InReplyTo[0] != "<old@x.example>" || len(p.References) != 2 || p.Subject != "Re: Q3" {
		t.Errorf("sent %+v", p)
	}
	// Once sent, it goes by the id its recipients have.
	e.eventually("it has SES's id", func() bool {
		return e.ok("GET", "/v1/messages/"+out["id"].(string), key, nil)["message_id"] == "<"+sent.id+"@us-west-2.amazonses.com>"
	})
	// Someone else on it answers the old email, not ours: still the same conversation.
	must(t, e.deliver(e.mail("To: Bot <bot@a.example>, =?utf-8?q?Bo_Mart=C3=ADn?= <Bo@x.example>\nSubject: Re: Q3\nMessage-ID: <2@x.example>\nIn-Reply-To: <old@x.example>\nX-Thing: a\nX-Thing: b", "Thanks"), "bot@a.example"))
	in := e.messages(key, "")[0].(obj)
	if in["thread_id"] != out["thread_id"] || in["in_reply_to"].([]any)[0] != "<old@x.example>" {
		t.Errorf("got %v", in)
	}
	full := e.ok("GET", "/v1/messages/"+in["id"].(string), key, nil)
	names, headers := full["names"].(obj), full["headers"].(obj)
	if names["bo@x.example"] != "Bo Martín" || names["ana@x.example"] != "Ana" || len(headers["x-thing"].([]any)) != 2 || headers["in-reply-to"].([]any)[0] != "<old@x.example>" {
		t.Errorf("names %v, headers %v", names, headers)
	}
	for _, bad := range []obj{{"in_reply_to": "old"}, {"in_reply_to": "<a@b>\r\nBcc: x@x.example"}, {"references": []string{"<a@b> <c@d>"}}} {
		bad["to"], bad["text"] = "ana@x.example", "x"
		e.refused(400, "POST", "/v1/messages", key, bad)
	}
}

func TestEmbeddedImages(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("bot")
	must(t, e.deliver(e.mail("To: bot@a.example\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=b", "--b\nContent-Type: text/html\n\n<img src=cid:logo>\n--b\nContent-Type: image/png\nContent-Disposition: inline; filename=logo.png\nContent-ID: <logo>\n\nx\n--b\nContent-Type: image/png\nContent-Disposition: attachment; filename=chart.png\n\ny\n--b--"), "bot@a.example"))
	as := e.messages(key, "")[0].(obj)["attachments"].([]any)
	logo, chart := as[0].(obj), as[1].(obj)
	if logo["inline"] != true || logo["content_id"] != "logo" || logo["filename"] != "logo.png" || chart["inline"] != false || chart["content_id"] != nil {
		t.Errorf("got %v", as)
	}
}

// Following along with after must never miss mail, however much arrives at once.
func TestFollowingMissesNothing(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("bot")
	const n = 60
	var wg sync.WaitGroup
	slots := make(chan struct{}, 10)
	for i := range n {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if err := e.deliver(e.mail(fmt.Sprintf("To: bot@a.example\nMessage-ID: <n%d@x.example>", i), "x"), "bot@a.example"); err != nil {
				t.Error(err)
			}
		})
	}
	seen, after := map[any]bool{}, 0.0
	for end := time.Now().Add(20 * time.Second); len(seen) < n && time.Now().Before(end); {
		out := e.ok("GET", fmt.Sprintf("/v1/messages?wait=2&after=%.0f", after), key, nil)
		for _, m := range out["messages"].([]any) {
			seen[m.(obj)["id"]] = true
		}
		after = out["next_after"].(float64)
	}
	wg.Wait()
	if len(seen) != n {
		t.Errorf("saw %d of %d", len(seen), n)
	}
}

func TestInstructions(t *testing.T) {
	e := start(t, nil)
	if got := e.ok("GET", "/llms.txt", "", nil)["raw"].(string); !strings.Contains(got, "https://mail.a.example/v1/agents") || strings.Contains(got, "{{") {
		t.Errorf("got %s", got)
	}
}
