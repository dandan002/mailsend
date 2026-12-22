package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/webhook"
)

type call struct {
	id   string
	body obj
	raw  string
	ok   bool // the signature is right
}

// app is something listening for webhooks.
type app struct {
	*httptest.Server
	mu     sync.Mutex
	secret string
	status int
	hold   chan struct{}
	calls  []call
}

func newApp(t *testing.T) *app {
	a := &app{status: 200}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		secs, _ := strconv.ParseInt(r.Header.Get("webhook-timestamp"), 10, 64)
		sig, _ := webhook.Sign(a.secret, r.Header.Get("webhook-id"), time.Unix(secs, 0), raw)
		c := call{id: r.Header.Get("webhook-id"), raw: string(raw), ok: sig == r.Header.Get("webhook-signature") && time.Since(time.Unix(secs, 0)) < time.Minute}
		json.Unmarshal(raw, &c.body)
		a.calls = append(a.calls, c)
		status, hold := a.status, a.hold
		a.mu.Unlock()
		if hold != nil {
			<-hold
		}
		if status == 302 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
		io.WriteString(w, "something private")
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *app) set(fn func()) { a.mu.Lock(); fn(); a.mu.Unlock() }
func (a *app) got() []call   { a.mu.Lock(); defer a.mu.Unlock(); return append([]call{}, a.calls...) }

func private(c *config.Config) { c.AllowPrivateWebhooks = true }

func (e *env) hook(key string, a *app, events ...string) string {
	e.t.Helper()
	w := e.ok("POST", "/v1/webhooks", key, obj{"url": a.URL + "/mail", "events": events})
	a.set(func() { a.secret = w["secret"].(string) })
	return w["id"].(string)
}

func (e *env) deliveries(key, hook string) []any {
	e.t.Helper()
	return e.ok("GET", "/v1/webhooks/"+hook+"/deliveries", key, nil)["deliveries"].([]any)
}

// soon makes whatever is waiting to be tried again due now.
func (e *env) soon() {
	_, err := e.pool.Exec(context.Background(), `update webhook_deliveries set next_attempt_at = now() where status = 'pending'`)
	must(e.t, err)
	_, err = e.pool.Exec(context.Background(), `select pg_notify('mailsend_webhook', '')`)
	must(e.t, err)
}

func TestWebhookEvents(t *testing.T) {
	e := start(t, private)
	key, a := e.signUp("bot"), newApp(t)
	e.hook(key, a, "message.received", "message.sent", "message.failed")
	quiet := newApp(t)
	e.hook(e.signUp("other"), quiet)

	raw := e.mail("To: bot@a.example\nSubject: Very private\nMessage-ID: <1@x.example>", "my diagnosis")
	must(t, e.deliver(raw, "bot@a.example"))
	e.eventually("the app hears of it", func() bool { return len(a.got()) == 1 })
	c := a.got()[0]
	m := e.messages(key, "")[0].(obj)
	data := c.body["data"].(obj)
	if !c.ok || c.body["type"] != "message.received" || data["message_id"] != m["id"] || data["thread_id"] != m["thread_id"] || data["seq"] != m["seq"] || data["address"] != "bot@a.example" {
		t.Errorf("got %+v for %v", c, m)
	}
	for _, s := range []string{"private", "diagnosis", "ana@"} {
		if strings.Contains(c.raw, s) {
			t.Errorf("the event gives away what's in the mail: %s", c.raw)
		}
	}
	// The same email again is not another event.
	must(t, e.deliver(raw, "bot@a.example"))

	e.relay.set("never@x.example", 550)
	e.ok("POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "x"})
	e.ok("POST", "/v1/messages", key, obj{"to": "never@x.example", "text": "x"})
	e.eventually("it hears how sending went", func() bool { return len(a.got()) == 3 })
	types := map[any]int{}
	for _, c := range a.got() {
		types[c.body["type"]]++
	}
	if types["message.received"] != 1 || types["message.sent"] != 1 || types["message.failed"] != 1 {
		t.Errorf("got %v", types)
	}
	if n := len(quiet.got()); n != 0 {
		t.Errorf("another agent's webhook got %d", n)
	}
}

func TestWebhookRetries(t *testing.T) {
	e := start(t, private)
	key, a := e.signUp("bot"), newApp(t)
	id := e.hook(key, a)
	a.set(func() { a.status = 500 })
	must(t, e.deliver(e.mail("To: bot@a.example", "x"), "bot@a.example"))
	first := func() obj { return e.deliveries(key, id)[0].(obj) }
	e.eventually("it fails", func() bool { return first()["last_status"] == 500.0 })
	if d := first(); d["status"] != "pending" || strings.Contains(d["last_error"].(string), "private") {
		t.Errorf("got %v", d)
	}
	a.set(func() { a.status = 302 })
	e.soon()
	e.eventually("a redirect isn't followed", func() bool { return first()["last_status"] == 302.0 })
	a.set(func() { a.status = 204 })
	e.soon()
	e.eventually("it gets through", func() bool { return first()["status"] == "delivered" })
	calls := a.got()
	if len(calls) != 3 || calls[0].id != calls[2].id || calls[0].raw != calls[2].raw || !calls[2].ok {
		t.Errorf("got %+v", calls)
	}

	// Giving up, and trying again when asked.
	a.set(func() { a.status = 500 })
	d := e.ok("POST", "/v1/webhooks/"+id+"/test", key, nil)
	e.eventually("the test fails", func() bool { return first()["last_status"] == 500.0 })
	_, err := e.pool.Exec(context.Background(), `update webhook_deliveries set attempts = 8 where id = $1`, d["id"])
	must(t, err)
	e.soon()
	e.eventually("it gives up", func() bool { return first()["status"] == "failed" })
	a.set(func() { a.status = 200 })
	e.ok("POST", "/v1/webhooks/"+id+"/deliveries/"+d["id"].(string)+"/retry", key, nil)
	e.eventually("the retry works", func() bool { return first()["status"] == "delivered" })
	if c := a.got()[len(a.got())-1]; c.body["type"] != "webhook.test" || !c.ok {
		t.Errorf("got %+v", c)
	}
}

// An app that never answers mustn't hold up anyone else's events.
func TestSlowWebhookDelaysOnlyItself(t *testing.T) {
	e := start(t, private)
	stuck, fine := newApp(t), newApp(t)
	hold := make(chan struct{})
	stuck.hold = hold
	defer close(hold)
	one, two := e.signUp("one"), e.signUp("two")
	slow := e.hook(one, stuck)
	e.hook(two, fine)
	for range 40 {
		e.ok("POST", "/v1/webhooks/"+slow+"/test", one, nil)
	}
	e.eventually("the slow one is busy", func() bool { return len(stuck.got()) >= 4 })
	must(t, e.deliver(e.mail("To: two@a.example", "x"), "two@a.example"))
	began := time.Now()
	e.eventually("the other is told", func() bool { return len(fine.got()) == 1 })
	if d := time.Since(began); d > 2*time.Second || len(stuck.got()) > 4 {
		t.Errorf("took %s, with %d at once for the slow one", d, len(stuck.got()))
	}
}

func TestWebhookRules(t *testing.T) {
	e := start(t, nil)
	one, two := e.signUp("one"), e.signUp("two")
	add := func(url string, events ...string) obj { return obj{"url": url, "events": events} }
	e.refused(400, "POST", "/v1/webhooks", one, add("http://app.example.com"))
	e.refused(400, "POST", "/v1/webhooks", one, add("https://169.254.169.254/"))
	e.refused(400, "POST", "/v1/webhooks", one, add("https://app.example.com", "message.read"))
	w := e.ok("POST", "/v1/webhooks", one, add("https://app.example.com/a"))
	id := w["id"].(string)
	if !strings.HasPrefix(w["secret"].(string), "whsec_") {
		t.Errorf("got %v", w)
	}
	l := e.ok("GET", "/v1/webhooks", one, nil)["webhooks"].([]any)
	if len(l) != 1 || l[0].(obj)["secret"] != nil {
		t.Errorf("got %v", l)
	}
	for _, r := range [][2]string{{"DELETE", ""}, {"POST", "/test"}, {"GET", "/deliveries"}, {"POST", "/deliveries/" + id + "/retry"}} {
		e.refused(404, r[0], "/v1/webhooks/"+id+r[1], two, nil)
	}
	// A name that leads to this machine is refused when it's used.
	local := e.ok("POST", "/v1/webhooks", one, add("https://localhost/"))["id"].(string)
	e.ok("POST", "/v1/webhooks/"+local+"/test", one, nil)
	e.eventually("it's refused", func() bool {
		s, _ := e.deliveries(one, local)[0].(obj)["last_error"].(string)
		return strings.Contains(s, "private network")
	})
	for range 8 {
		e.ok("POST", "/v1/webhooks", one, add("https://app.example.com/b"))
	}
	e.refused(409, "POST", "/v1/webhooks", one, add("https://app.example.com/c"))
	e.ok("DELETE", "/v1/webhooks/"+id, one, nil)
	e.refused(404, "DELETE", "/v1/webhooks/"+id, one, nil)
}
