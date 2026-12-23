package e2e

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/ops"
	"github.com/dandan002/mailsend/internal/store"
)

type browser struct {
	*http.Client
	e *env
}

func (e *env) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{&http.Client{Jar: jar}, e}
}

func (b *browser) open(method, path string, form url.Values, headers ...string) (*http.Response, string) {
	b.e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r, err := http.NewRequest(method, b.e.url+path, body)
	must(b.e.t, err)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	res, err := b.Do(r)
	must(b.e.t, err)
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

func (b *browser) get(path string) string {
	b.e.t.Helper()
	res, body := b.open("GET", path, nil)
	if res.StatusCode != 200 {
		b.e.t.Fatalf("GET %s: %d", path, res.StatusCode)
	}
	return body
}

func (b *browser) post(path string, form url.Values) (*http.Response, string) {
	b.e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	return b.open("POST", path, form)
}

// signedIn is a browser that used a link from the command line.
func (e *env) signedIn() *browser {
	e.t.Helper()
	b := e.browser()
	link, err := ops.LoginLink(context.Background(), e.store, "")
	must(e.t, err)
	b.get(link)
	if res, _ := b.post(link, nil); !strings.HasPrefix(res.Request.URL.Path, "/dashboard") || res.Request.URL.Path == link {
		e.t.Fatalf("signing in led to %s", res.Request.URL)
	}
	return b
}

func has(t *testing.T, page string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(page, w) {
			t.Errorf("the page doesn't have %q", w)
		}
	}
}

func TestDashboardSignIn(t *testing.T) {
	e := start(t, func(c *config.Config) { c.BaseURL = "http://localhost" })
	b := e.browser()
	// With no password chosen, nobody can get in from outside, or choose one.
	_, page := b.open("GET", "/dashboard", nil)
	has(t, page, "mailsend dashboard")
	b.post("/dashboard/password", url.Values{"password": {"attacker's choice"}, "again": {"attacker's choice"}})
	b.post("/dashboard/login", url.Values{"password": {""}})
	if res, _ := b.open("GET", "/dashboard/emails", nil); res.Request.URL.Path != "/dashboard/login" {
		t.Errorf("got to %s", res.Request.URL)
	}

	// A link works once.
	link, err := ops.LoginLink(context.Background(), e.store, "")
	must(t, err)
	b.get(link)
	res, page := b.post(link, nil)
	if res.Request.URL.Path != "/dashboard/password" {
		t.Errorf("led to %s", res.Request.URL)
	}
	has(t, page, "Set a password")
	if res, page := e.browser().post(link, nil); res.StatusCode != 401 || !strings.Contains(page, "has been used") {
		t.Errorf("used again: %d", res.StatusCode)
	}
	if res, _ := e.browser().post("/dashboard/login/guess", nil); res.StatusCode != 401 {
		t.Errorf("a made-up link: %d", res.StatusCode)
	}
	for _, bad := range []url.Values{{"password": {"short"}, "again": {"short"}}, {"password": {"long enough here"}, "again": {"but different"}}} {
		if res, _ := b.post("/dashboard/password", bad); res.StatusCode != 400 {
			t.Errorf("%v: %d", bad, res.StatusCode)
		}
	}
	b.post("/dashboard/password", url.Values{"password": {"correct horse"}, "again": {"correct horse"}})

	// Then the password does, from another browser, and back to where they were going.
	c := e.browser()
	_, page = c.open("GET", "/dashboard/emails?q=x", nil)
	has(t, page, `value="/dashboard/emails?q=x"`)
	if res, _ := c.post("/dashboard/login", url.Values{"password": {"wrong horse"}}); res.StatusCode != 401 {
		t.Errorf("wrong password: %d", res.StatusCode)
	}
	if res, _ := c.post("/dashboard/login", url.Values{"password": {"correct horse"}, "next": {"/dashboard/emails?q=x"}}); res.Request.URL.RequestURI() != "/dashboard/emails?q=x" {
		t.Errorf("led to %s", res.Request.URL)
	}
	for _, next := range []string{"https://evil.example", "//evil.example", "/dashboard.evil.example", "/v1/me"} {
		d := e.browser()
		if res, _ := d.post("/dashboard/login", url.Values{"password": {"correct horse"}, "next": {next}}); res.Request.URL.RequestURI() != "/dashboard" {
			t.Errorf("%s led to %s", next, res.Request.URL)
		}
	}
	// Changing it signs the others out.
	b.post("/dashboard/password", url.Values{"password": {"battery staple"}, "again": {"battery staple"}})
	if res, _ := c.open("GET", "/dashboard", nil); res.Request.URL.Path != "/dashboard/login" {
		t.Error("still signed in after the password changed")
	}
	b.get("/dashboard/settings")
	b.post("/dashboard/logout", nil)
	if res, _ := b.open("GET", "/dashboard", nil); res.Request.URL.Path != "/dashboard/login" {
		t.Error("still signed in after signing out")
	}
	// Guessing is cut short, even with the right one at last. A link still works.
	for range 12 {
		b.post("/dashboard/login", url.Values{"password": {"guess"}})
	}
	if res, _ := b.post("/dashboard/login", url.Values{"password": {"battery staple"}}); res.StatusCode != 429 {
		t.Errorf("after many guesses: %d", res.StatusCode)
	}
	e.signedIn()
}

// Every page and button needs signing in, and none can be pressed from another site.
func TestDashboardIsClosed(t *testing.T) {
	e := start(t, func(c *config.Config) { c.BaseURL = "http://localhost" })
	key := e.signUp("bot")
	must(t, e.deliver(e.mail("To: bot@a.example\nSubject: Secret plans", "x"), "bot@a.example"))
	m := e.messages(key, "")[0].(obj)
	ag, err := e.store.AgentByAddress(context.Background(), e.domain.OrgID, "bot@a.example")
	must(t, err)
	msg, agent, dom := "/dashboard/emails/"+m["id"].(string), "/dashboard/agents/"+ag.ID, "/dashboard/domains/"+e.domain.ID
	get := []string{"/dashboard", "/dashboard/emails", msg, msg + "/html", msg + "/raw", "/dashboard/agents", agent, "/dashboard/domains", dom, dom + "/records", dom + "/zone", "/dashboard/webhooks", "/dashboard/sending", "/dashboard/settings", "/dashboard/password", "/dashboard/nonsense"}
	post := []string{"/dashboard/agents", agent + "/suspend", agent + "/rotate-key", agent + "/catch-all", "/dashboard/invites", "/dashboard/domains", dom + "/delete", dom + "/skip-dns", "/dashboard/webhooks", "/dashboard/sending", "/dashboard/sending/test", "/dashboard/password", "/dashboard/logout"}
	out := e.browser()
	for _, p := range get {
		if res, page := out.open("GET", p, nil); res.Request.URL.Path != "/dashboard/login" || strings.Contains(page, "Secret plans") {
			t.Errorf("GET %s got to %s", p, res.Request.URL)
		}
	}
	for _, p := range post {
		if res, _ := out.post(p, nil); res.Request.URL.Path != "/dashboard/login" {
			t.Errorf("POST %s got to %s", p, res.Request.URL)
		}
	}
	in := e.signedIn()
	for _, p := range post {
		if res, _ := in.open("POST", p, url.Values{"off": {"1"}}, "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example"); res.StatusCode != 403 {
			t.Errorf("POST %s from another site: %d", p, res.StatusCode)
		}
	}
	e.ok("GET", "/v1/me", key, nil) // nothing was suspended or replaced

	// An agent's key is no way in, and the API is no different for being beside the dashboard.
	if res, _ := out.open("GET", "/dashboard", nil, "Authorization", "Bearer "+key); res.Request.URL.Path != "/dashboard/login" {
		t.Error("an agent's key opened the dashboard")
	}
	res, body := out.open("GET", "/", nil, "Accept", "*/*")
	if res.Request.URL.Path != "/" || !strings.Contains(body, "## Sign up") {
		t.Error("an agent asking for / doesn't get the instructions")
	}
}

func TestDashboardSetup(t *testing.T) {
	// A new server on a real name, with nothing set in its environment.
	e := start(t, func(c *config.Config) { c.Relay = config.Relay{} })
	b := e.signedIn()
	_, page := b.post("/dashboard/domains", url.Values{"domain": {"https://Agents.B.example/"}})
	has(t, page, "agents.b.example", "Connect a sending service first", "Waiting for DNS")
	if res, page := b.post("/dashboard/domains", url.Values{"domain": {"not a domain"}}); res.StatusCode != 400 || !strings.Contains(page, "isn&#39;t a domain name") {
		t.Errorf("%d", res.StatusCode)
	}
	d, err := e.store.Domain(context.Background(), e.domain.OrgID, "agents.b.example")
	must(t, err)
	at := "/dashboard/domains/" + d.ID

	// Agents can't send until a service is connected, which is checked first.
	key := e.signUp("bot")
	e.refused(503, "POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "x"})
	form := url.Values{"provider": {"other"}, "host": {"127.0.0.1"}, "port": {"1"}, "tls": {"none"}}
	if res, page := b.post("/dashboard/sending", form); res.StatusCode != 400 || !strings.Contains(page, "Couldn&#39;t connect") || !strings.Contains(page, "Save anyway") {
		t.Errorf("%d", res.StatusCode)
	}
	form.Set("port", strconv.Itoa(e.relayPort))
	res, page := b.post("/dashboard/sending", form)
	if res.StatusCode != 200 {
		t.Fatalf("%d", res.StatusCode)
	}
	has(t, page, "Sending connected")
	e.ok("POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "x"})
	e.eventually("the email goes out", func() bool { return len(e.relay.all()) == 1 })
	// A saved password stays when its box is left blank, but is never sent somewhere new.
	must(t, e.sending.Save(context.Background(), config.Relay{Host: "127.0.0.1", Port: e.relayPort, User: "u", Pass: "sw0rdfish", TLS: "none"}))
	b.post("/dashboard/sending", url.Values{"provider": {"other"}, "host": {"127.0.0.1"}, "port": {strconv.Itoa(e.relayPort)}, "tls": {"none"}, "user": {"u"}, "force": {"1"}})
	if got := e.sending.Get().Pass; got != "sw0rdfish" {
		t.Errorf("the password became %q", got)
	}
	if page := b.get("/dashboard/sending?edit"); strings.Contains(page, "sw0rdfish") {
		t.Error("the password is in the page")
	}
	if res, page := b.post("/dashboard/sending", url.Values{"provider": {"other"}, "host": {"elsewhere.example"}, "port": {"587"}, "tls": {"starttls"}, "user": {"u"}}); res.StatusCode != 400 || !strings.Contains(page, "Enter the password.") {
		t.Errorf("%d", res.StatusCode)
	}

	must(t, e.sending.Save(context.Background(), config.Relay{Host: "127.0.0.1", Port: e.relayPort, TLS: "none"}))

	// One that was typed but didn't work is kept for another try, and never for another server.
	try := func(host, kept string) (int, string) {
		res, page := b.post("/dashboard/sending", url.Values{"provider": {"other"}, "host": {host}, "port": {"1"}, "tls": {"none"}, "user": {"u"}, "pass": {map[bool]string{true: "typed-once"}[kept == ""]}, "kept": {kept}})
		if strings.Contains(page, "typed-once") {
			t.Error("the typed password is in the page")
		}
		return res.StatusCode, page
	}
	_, page = try("127.0.0.1", "")
	kept := html.UnescapeString(regexp.MustCompile(`name="kept" value="([^"]+)"`).FindStringSubmatch(page)[1])
	if _, page = try("127.0.0.1", kept); !strings.Contains(page, "Couldn&#39;t connect") {
		t.Error("the typed password wasn't kept")
	}
	if _, page = try("elsewhere.example", kept); !strings.Contains(page, "Enter the password.") {
		t.Error("the typed password would go to another server")
	}

	// A record that's there but wrong isn't the same as one that's missing.
	e.dns.set("mx:agents.b.example", "mx.google.example.")
	e.dns.set("agents.b.example", "v=spf1 include:_spf.google.example ~all")
	e.dns.set("_mailsend.agents.b.example", "something-else=1")
	page = b.get(at + "/records")
	has(t, page, "Different", "mx.google.example<", "Replacing it moves all", "_spf.google.example")
	if strings.Contains(page, "something-else") {
		t.Error("an unrelated TXT record counts as a wrong one")
	}

	// The records turn green as they appear, and the domain is verified on the spot.
	page = b.get(at + "/records")
	has(t, page, "Cloudflare", "Not found")
	zone := b.get(at + "/zone")
	for _, l := range strings.Split(strings.TrimSpace(zone), "\n") {
		f := strings.SplitN(l, "\t", 5)
		value := strings.ReplaceAll(strings.Trim(f[4], `"`), `" "`, "")
		if f[3] == "MX" {
			e.dns.set("mx:agents.b.example", strings.TrimPrefix(value, "10 "))
			continue
		}
		if len(f[4]) > 255 && !strings.Contains(f[4], `" "`) {
			t.Error("a long value isn't split")
		}
		e.dns.set(strings.TrimSuffix(f[0], "."), value)
	}
	res, page = b.open("GET", at+"/records", nil, "X-Part", "records")
	if res.Header.Get("X-Reload") == "" || strings.Contains(page, "<html") || strings.Contains(page, "Not found") {
		t.Error("not verified on the spot")
	}
	has(t, b.get("/dashboard/domains"), "Verified")
	// Verified isn't the whole story when a record has gone since.
	e.dns.set("mx:agents.b.example", "")
	has(t, b.get(at+"/records"), "1 DNS record to fix")
	has(t, b.get("/dashboard/domains"), "1 DNS record to fix")
	has(t, b.get("/dashboard"), "agents.b.example has 1 DNS record to fix")
	// Skipping DNS is only for a server nobody else can reach.
	if res, _ := b.post(at+"/skip-dns", nil); res.StatusCode != 404 {
		t.Errorf("skip-dns: %d", res.StatusCode)
	}

	// An invite, used by an agent.
	_, page = b.post("/dashboard/invites", url.Values{"domain": {d.ID}, "uses": {"1"}, "days": {"7"}, "label": {"For\nsupport"}})
	token := regexp.MustCompile(`msj_[\w-]+`).FindString(page)
	got := e.ok("POST", "/v1/agents", "", obj{"name": "helper", "join_token": token})
	if got["address"] != "helper@agents.b.example" {
		t.Errorf("got %v", got)
	}
	page = b.get("/dashboard/agents")
	has(t, page, "helper@agents.b.example", "For support", "used up")
	if strings.Contains(page, token) {
		t.Error("the token is shown again")
	}
	if res, page := b.post(at+"/delete", nil); res.StatusCode != 409 || !strings.Contains(page, "has agents, so") {
		t.Errorf("deleting a domain in use: %d", res.StatusCode)
	}

	// An agent made by hand, then stopped and started.
	_, page = b.post("/dashboard/agents", url.Values{"domain": {d.ID}, "name": {"Made"}, "display_name": {"Made  By Hand"}})
	made := regexp.MustCompile(`ms_[\w-]+`).FindString(page)
	if me := e.ok("GET", "/v1/me", made, nil); me["address"] != "made@agents.b.example" || me["display_name"] != "Made By Hand" {
		t.Errorf("got %v", me)
	}
	if res, page := b.post("/dashboard/agents", url.Values{"domain": {d.ID}, "name": {"made"}}); res.StatusCode != 400 || !strings.Contains(page, "Another agent has that name") {
		t.Errorf("%d", res.StatusCode)
	}
	ag, err := e.store.AgentByAddress(context.Background(), e.domain.OrgID, "made@agents.b.example")
	must(t, err)
	b.post("/dashboard/agents/"+ag.ID+"/suspend", nil)
	e.refused(401, "GET", "/v1/me", made, nil)
	b.post("/dashboard/agents/"+ag.ID+"/resume", nil)
	e.ok("GET", "/v1/me", made, nil)
	_, page = b.post("/dashboard/agents/"+ag.ID+"/rotate-key", nil)
	e.refused(401, "GET", "/v1/me", made, nil)
	e.ok("GET", "/v1/me", regexp.MustCompile(`ms_[\w-]+`).FindString(page), nil)

	// A test that can't be sent says so where it was asked for.
	_, page = b.post("/dashboard/sending/test", url.Values{"agent": {ag.ID}, "to": {"not an address"}})
	has(t, page, `value="not an address"`, "Test email", `role="alert"`)
	if strings.Contains(page, `name="provider"`) {
		t.Error("a failed test opens the login's form")
	}

	// Turning sending off keeps what's queued, and stops the rest.
	b.post("/dashboard/sending", url.Values{"off": {"1"}})
	e.refused(503, "POST", "/v1/messages", key, obj{"to": "ana@x.example", "text": "x"})
}

// Setting up leads back to the list of steps until there's nothing left on it.
func TestDashboardSteps(t *testing.T) {
	e := start(t, func(c *config.Config) { c.Relay = config.Relay{} })
	b := e.signedIn()
	must(t, e.store.DeleteDomain(context.Background(), e.domain.OrgID, e.domain.ID))
	has(t, b.get("/dashboard"), "Set up mailsend", `name="domain"`)
	// A mistake is put right where it was made, and nothing there refreshes into sending the form again.
	res, page := b.post("/dashboard/domains", url.Values{"domain": {"not a domain"}, "from": {"setup"}})
	if res.StatusCode != 400 || strings.Contains(page, "data-live") {
		t.Errorf("%d", res.StatusCode)
	}
	has(t, page, "Set up mailsend", `value="not a domain"`, "isn&#39;t a domain name")
	res, page = b.post("/dashboard/domains", url.Values{"domain": {"agents.c.example"}, "from": {"setup"}})
	if res.Request.URL.Path != "/dashboard" {
		t.Errorf("the first domain led to %s", res.Request.URL)
	}
	has(t, page, "View records")
	res, page = b.post("/dashboard/sending", url.Values{"provider": {"other"}, "host": {"127.0.0.1"}, "port": {strconv.Itoa(e.relayPort)}, "tls": {"none"}})
	if res.Request.URL.Path != "/dashboard" {
		t.Errorf("connecting led to %s", res.Request.URL)
	}
	has(t, page, "Sending connected", `class="button primary" href="/dashboard/domains/`, "Create invite")
	// An invite that's out is waited for, not made again.
	d, err := e.store.Domain(context.Background(), e.domain.OrgID, "agents.c.example")
	must(t, err)
	_, page = b.post("/dashboard/invites", url.Values{"domain": {d.ID}, "uses": {"1"}, "days": {"7"}})
	has(t, page, "data-join", "Works once agents.c.example is verified.")
	page = b.get("/dashboard")
	has(t, page, "Waiting for an agent to use it.")
	if strings.Contains(page, "Create invite") {
		t.Error("another invite is offered")
	}
}

func TestDashboardMail(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("bot")
	b := e.signedIn()
	must(t, e.deliver(e.mail("To: bot@a.example\nSubject: <b>Hi</b> & 100%\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=b", "--b\nContent-Type: text/html\n\n<script>alert(1)</script><p>Hello</p>\n--b\nContent-Type: text/html\nContent-Disposition: attachment; filename=\"a.html\"\n\n<script>\n--b--"), "bot@a.example"))
	e.ok("POST", "/v1/messages", key, obj{"to": "ana@x.example", "subject": "Out", "text": "x"})
	page := b.get("/dashboard/emails")
	has(t, page, "&lt;b&gt;Hi&lt;/b&gt; &amp; 100%", "Out")
	for q, want := range map[string][2]bool{"q=100%25": {true, false}, "q=ANA%40": {true, true}, "q=_i": {false, false}, "direction=out": {false, true}, "direction=in": {true, false}, "status=failed": {false, false}} {
		page := b.get("/dashboard/emails?" + q)
		if got := [2]bool{strings.Contains(page, "Hi&lt;/b&gt;"), strings.Contains(page, ">Out<")}; got != want {
			t.Errorf("%s: got %v, want %v", q, got, want)
		}
	}
	id := e.messages(key, "")[0].(obj)["id"].(string)
	page = b.get("/dashboard/emails/" + id)
	has(t, page, "Verified", "a.html", "sandbox")
	if strings.Contains(page, "<script>alert") {
		t.Error("the email's script is in the page")
	}
	res, body := b.open("GET", "/dashboard/emails/"+id+"/html", nil)
	policy := res.Header.Get("Content-Security-Policy")
	if !strings.Contains(body, "<p>Hello</p>") || !strings.HasPrefix(policy, "sandbox;") || !strings.Contains(policy, "default-src 'none'") || strings.Contains(policy, "allow-scripts") {
		t.Errorf("policy %q", policy)
	}
	at := regexp.MustCompile(`/dashboard/emails/[\w-]+/attachments/[\w-]+`).FindString(page)
	if res, body := b.open("GET", at, nil); body != "<script>" || res.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("attachment: %v", res.Header)
	}

	// Another customer's things aren't here, even by address.
	ctx := context.Background()
	other, err := e.store.Org(ctx, "other")
	must(t, err)
	must(t, e.store.AddDomain(ctx, store.Domain{OrgID: other, Name: "o.example", VerifyToken: "v", DKIMSelector: "s", DKIMKeySealed: []byte("x"), DKIMPublic: "x"}))
	od, err := e.store.Domain(ctx, other, "o.example")
	must(t, err)
	oa, err := e.store.CreateAgent(ctx, od, store.NewAgent{LocalPart: "bot", KeyHash: []byte("other")})
	must(t, err)
	hook, err := e.store.AddWebhook(ctx, oa, "https://app.example.com", store.Events, []byte("x"))
	must(t, err)
	for _, p := range []string{"/dashboard/domains/" + od.ID, "/dashboard/agents/" + oa.ID, "/dashboard/webhooks/" + hook.ID} {
		if res, _ := b.open("GET", p, nil); res.StatusCode != 404 {
			t.Errorf("GET %s: %d", p, res.StatusCode)
		}
	}
	for _, p := range []string{"/dashboard/agents/" + oa.ID + "/suspend", "/dashboard/domains/" + od.ID + "/delete", "/dashboard/webhooks/" + hook.ID + "/delete"} {
		if res, _ := b.post(p, nil); res.StatusCode != 404 {
			t.Errorf("POST %s: %d", p, res.StatusCode)
		}
	}
	if strings.Contains(b.get("/dashboard/agents")+b.get("/dashboard/domains")+b.get("/dashboard/webhooks"), "o.example") {
		t.Error("another customer's things are listed")
	}

	// A webhook, end to end from the pages.
	ag, err := e.store.AgentByAddress(ctx, e.domain.OrgID, "bot@a.example")
	must(t, err)
	if res, page := b.post("/dashboard/webhooks", url.Values{"agent": {ag.ID}, "url": {"http://app.example.com"}, "events": {"message.received"}}); res.StatusCode != 400 || !strings.Contains(page, "https://") {
		t.Errorf("%d", res.StatusCode)
	}
	_, page = b.post("/dashboard/webhooks", url.Values{"agent": {ag.ID}, "url": {"https://localhost/x"}, "events": {"message.received", "message.sent"}})
	has(t, page, "whsec_")
	at = regexp.MustCompile(`/dashboard/webhooks/[0-9a-f-]{36}`).FindString(page)
	b.post(at+"/test", nil)
	e.eventually("the test shows", func() bool { return strings.Contains(b.get(at), "private network") })

	// With something of everything in it, every link leads somewhere.
	b.post("/dashboard/invites", url.Values{"domain": {e.domain.ID}, "uses": {"0"}, "days": {"0"}})
	b.post("/dashboard/agents/"+ag.ID+"/catch-all", nil)
	e.relay.set("never@x.example", 550)
	e.relay.set("later@x.example", 451)
	for _, to := range []string{"never@x.example", "later@x.example"} {
		e.ok("POST", "/v1/messages", key, obj{"to": to, "cc": []string{"ana@x.example"}, "bcc": []string{"bo@x.example"}, "text": "x"})
	}
	e.signUp("stopped")
	sa, err := e.store.AgentByAddress(ctx, e.domain.OrgID, "stopped@a.example")
	must(t, err)
	b.post("/dashboard/agents/"+sa.ID+"/suspend", nil)
	e.eventually("mail is settled", func() bool { return strings.Contains(b.get("/dashboard/emails"), "Failed") })
	e.ok("POST", "/v1/messages", key, obj{"to": "never@x.example", "text": "x"})
	e.eventually("a failure is listed with its reason", func() bool {
		return strings.Contains(b.get("/dashboard/emails?status=failed"), `class="why"`)
	})
	id = regexp.MustCompile(`data-href="/dashboard/emails/([^"]+)"`).FindStringSubmatch(b.get("/dashboard/emails?status=failed"))[1]
	has(t, b.get("/dashboard/emails/"+id), "The sending service", "SMTP error 550")
	links := regexp.MustCompile(`(?:href|src)="(/[^"]*)"`)
	seen, next := map[string]bool{}, []string{"/dashboard", "/dashboard/sending?edit", "/dashboard/agents?invite", "/dashboard/webhooks?add"}
	for len(next) > 0 {
		at := strings.ReplaceAll(next[0], "&amp;", "&")
		next = next[1:]
		if seen[at] {
			continue
		}
		seen[at] = true
		res, page := b.open("GET", at, nil)
		if res.StatusCode != 200 || strings.Contains(page, "Something went wrong") {
			t.Errorf("GET %s: %d", at, res.StatusCode)
		}
		if strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") && !strings.HasSuffix(at, "/html") {
			for _, l := range links.FindAllStringSubmatch(page, -1) {
				next = append(next, l[1])
			}
		}
	}
	if len(seen) < 25 {
		t.Errorf("only %d pages: %v", len(seen), seen)
	}
}
