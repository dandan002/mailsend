package dashboard

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/dns"
	"github.com/dandan002/mailsend/internal/ops"
	"github.com/dandan002/mailsend/internal/outbound"
	"github.com/dandan002/mailsend/internal/store"
)

// step is one of the things to do before agents can email.
type step struct {
	Number          int
	ID, Title, Text string
	Done, Now       bool // Now is the first that isn't done
	Waiting         bool // for someone else
}

type bar struct {
	Date           time.Time
	Received, Sent int
	In, Out        float64 // of the chart's height, in percent
	Label          bool
}

func (d *Dashboard) overview(w http.ResponseWriter, r *http.Request) error {
	return d.overviewPage(w, r, http.StatusOK, "", "")
}

// overviewPage has what was typed for the first domain, and what's wrong with it.
func (d *Dashboard) overviewPage(w http.ResponseWriter, r *http.Request, status int, typed, problem string) error {
	ctx := r.Context()
	t, err := d.store.Totals(ctx, d.org)
	if err != nil {
		return err
	}
	domains, err := d.store.Domains(ctx, d.org)
	if err != nil {
		return err
	}
	also := ""
	if s := serviceFor(d.sending.Get()); s != "" {
		also = "And add the domain to " + s + "."
	}
	steps := []step{
		{ID: "domain", Title: "Add a domain", Text: "Already get mail there? Use a subdomain.", Done: t.Domains > 0},
		{ID: "sending", Title: "Connect a sending service", Text: "Amazon SES or any SMTP service.", Done: d.sending.Get().Enabled()},
		{ID: "dns", Title: "Add the DNS records", Text: also, Done: t.Verified > 0},
		{ID: "invite", Title: "Invite an agent", Done: t.Agents > 0},
	}
	if t.Tokens > 0 {
		steps[3].Text, steps[3].Waiting = "Invite created. Waiting for an agent to use it.", true
	}
	finished := true
	for i := range steps {
		steps[i].Number = i + 1
		if !steps[i].Done && finished {
			steps[i].Now, finished = true, false
		}
	}
	data := map[string]any{"Steps": steps, "Finished": finished, "Totals": t, "Domains": domains, "Typed": typed, "Problem": problem, "Localhost": d.cfg.Hostname == "localhost"}
	if len(domains) > 0 {
		data["Domain"] = domains[0]
	}
	if t.Messages > 0 {
		days, err := d.store.Days(ctx, d.org, zoneOf(r).String(), 14)
		if err != nil {
			return err
		}
		bars, top, in, out := chart(days)
		data["Bars"], data["Top"], data["Half"], data["Received"], data["Sent"] = bars, top, top/2, in, out
		if data["Emails"], err = d.store.Emails(ctx, d.org, store.EmailFilter{Limit: 8}); err != nil {
			return err
		}
	}
	return d.render(w, r, status, "overview", view{Nav: "overview", Title: "Overview", D: data})
}

func chart(days []store.Day) (bars []bar, top, in, out int) {
	most := 0
	for _, day := range days {
		most = max(most, day.Received, day.Sent)
		in, out = in+day.Received, out+day.Sent
	}
	// A round number at the top, whose half is whole.
	top = 4
	for unit := 1; top < most; unit *= 10 {
		for _, n := range []int{4, 6, 8, 10, 12, 16, 20, 30} {
			if top = n * unit; top >= most {
				break
			}
		}
	}
	for i, day := range days {
		bars = append(bars, bar{day.Date, day.Received, day.Sent, 100 * float64(day.Received) / float64(top), 100 * float64(day.Sent) / float64(top), i%3 == 1 || i == len(days)-1})
	}
	return bars, top, in, out
}

// --- domains

func (d *Dashboard) domains(w http.ResponseWriter, r *http.Request) error {
	return d.domainList(w, r, http.StatusOK, "", "")
}

func (d *Dashboard) domainList(w http.ResponseWriter, r *http.Request, status int, typed, problem string) error {
	ds, err := d.store.Domains(r.Context(), d.org)
	if err != nil {
		return err
	}
	agents, err := d.store.AgentRows(r.Context(), d.org)
	if err != nil {
		return err
	}
	on := map[string]int{}
	for _, a := range agents {
		on[a.DomainID]++
	}
	return d.render(w, r, status, "domains", view{Nav: "domains", Title: "Domains", D: map[string]any{"Domains": ds, "Agents": on, "Typed": typed, "Problem": problem}})
}

func (d *Dashboard) addDomain(w http.ResponseWriter, r *http.Request) error {
	typed := r.PostFormValue("domain")
	dom, err := ops.AddDomain(r.Context(), d.store, d.box, d.org, typed)
	if err != nil && r.PostFormValue("from") == "setup" {
		return d.overviewPage(w, r, http.StatusBadRequest, typed, sentence(err))
	}
	if err != nil {
		return d.domainList(w, r, http.StatusBadRequest, typed, sentence(err))
	}
	// The first one is a step in setting up, so back to the list of those.
	if t, err := d.store.Totals(r.Context(), d.org); err == nil && t.Domains == 1 {
		return done(w, r, "/dashboard", "")
	}
	return done(w, r, "/dashboard/domains/"+dom.ID, "")
}

// record is a DNS record as it's typed into a DNS provider's form.
type record struct {
	dns.Record
	Host, Zone string // the name, split where the provider's zone starts
	Priority   string
	State      string // checking, found, different or missing
	Now        string // what's there, if it's different
	Hint       string
}

func (d *Dashboard) records(r *http.Request, dom store.Domain, check bool) (rs []record, verified bool, zone string, servers, addresses []string) {
	ctx := r.Context()
	relay := d.sending.Get()
	seen := map[string]dns.Check{}
	all := dns.Records(dom, d.cfg.Hostname, relay)
	if check {
		var wg sync.WaitGroup
		wg.Go(func() { zone, servers = d.dns.Zone(ctx, dom.Name) })
		wg.Go(func() { addresses, _ = d.dns.LookupHost(ctx, d.cfg.Hostname) })
		var checks []dns.Check
		wg.Go(func() { checks, verified = dns.CheckAll(ctx, d.dns, dom, d.cfg.Hostname, relay) })
		wg.Wait()
		if wrong, known := dns.Wrong(checks); known && dom.VerifiedAt != nil && wrong != dom.RecordsWrong {
			if err := d.store.SetRecordsWrong(ctx, dom.ID, wrong); err != nil {
				d.log.Error("saving what a domain's records are like", "err", err)
			}
		}
		for _, c := range checks {
			seen[c.Type+c.Name] = c
		}
	}
	for _, rec := range all {
		out := record{Record: rec, Host: rec.Name, State: "missing"}
		switch c, checked := seen[rec.Type+rec.Name]; {
		case !checked:
			out.State = "checking"
		case c.OK:
			out.State = "found"
		case c.Found != "":
			out.State, out.Now = "different", c.Found
		}
		if zone != "" {
			out.Host, out.Zone = strings.TrimSuffix(strings.TrimSuffix(rec.Name, zone), "."), zone
			if out.Host == "" {
				out.Host = "@"
			}
		}
		// The heading says what a record does. Advice goes with the value.
		out.Why, out.Hint, _ = strings.Cut(rec.Why, ". ")
		if out.Hint != "" {
			out.Hint += "."
		}
		if relay.Enabled() && providerOf(relay) == "other" && strings.HasPrefix(rec.Value, "v=spf1") {
			out.Hint += " Add your sending service's own include too: this one only covers this server."
		}
		if rec.Type == "MX" {
			out.Priority, out.Value, _ = strings.Cut(rec.Value, " ")
		}
		rs = append(rs, out)
	}
	return rs, verified, zone, servers, addresses
}

func (d *Dashboard) domain(w http.ResponseWriter, r *http.Request) error {
	dom, err := d.store.DomainInOrg(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	// The page comes at once, and its script then asks for the checks, which can take a few seconds.
	check := r.URL.Query().Has("check")
	rs, _, zone, servers, addresses := d.records(r, dom, check)
	agents, err := d.store.AgentRows(r.Context(), d.org)
	if err != nil {
		return err
	}
	on := 0
	for _, a := range agents {
		if a.DomainID == dom.ID {
			on++
		}
	}
	return d.render(w, r, http.StatusOK, "domain", view{Nav: "domains", Title: dom.Name, D: d.domainData(dom, rs, check, zone, servers, addresses, on, len(agents) == 0)})
}

func (d *Dashboard) domainData(dom store.Domain, rs []record, checked bool, zone string, servers, addresses []string, agents int, settingUp bool) map[string]any {
	provider, link := dns.Provider(servers)
	missing := 0
	for _, r := range rs {
		if r.State == "missing" || r.State == "different" {
			missing++
		}
	}
	return map[string]any{
		"Domain": dom, "Records": rs, "Checked": checked, "Missing": missing, "Zone": zone, "Provider": provider, "ProviderLink": link, "Addresses": addresses,
		"Agents": agents, "SettingUp": settingUp, "Sending": d.sending.Get().Enabled(), "Service": serviceFor(d.sending.Get()), "SES": d.sending.Get().IsSES(), "Region": sesRegion(d.sending.Get().Host), "Localhost": d.cfg.Hostname == "localhost", "Local": d.cfg.Hostname == "localhost" && dom.VerifiedAt != nil,
	}
}

func (d *Dashboard) domainRecords(w http.ResponseWriter, r *http.Request) error {
	dom, err := d.store.DomainInOrg(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	rs, verified, zone, servers, addresses := d.records(r, dom, true)
	if r.Context().Err() != nil {
		return nil
	}
	if verified && dom.VerifiedAt == nil {
		if err := d.store.MarkVerified(r.Context(), dom.ID); errors.Is(err, store.ErrVerifiedByOther) {
			w.Header().Set("X-Problem", "Another account on this server verified this domain.")
		} else if err != nil {
			return err
		} else {
			// The rest of the page has changed too.
			w.Header().Set("X-Reload", "1")
		}
	}
	return d.render(w, r, http.StatusOK, "domain", view{D: d.domainData(dom, rs, true, zone, servers, addresses, 0, false)})
}

// zoneFile is the records as a file most DNS providers can import.
func (d *Dashboard) zoneFile(w http.ResponseWriter, r *http.Request) error {
	dom, err := d.store.DomainInOrg(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", dom.Name+".zone.txt"))
	for _, rec := range dns.Records(dom, d.cfg.Hostname, d.sending.Get()) {
		value := rec.Value + "."
		if rec.Type == "TXT" {
			// A string in a DNS record holds 255 bytes, and a long value is several.
			var parts []string
			for v := rec.Value; v != ""; {
				n := min(len(v), 255)
				parts, v = append(parts, `"`+v[:n]+`"`), v[n:]
			}
			value = strings.Join(parts, " ")
		}
		fmt.Fprintf(w, "%s.\t300\tIN\t%s\t%s\n", rec.Name, rec.Type, value)
	}
	return nil
}

// skipDNS verifies a domain without its records, for trying things out on a server only this machine can reach.
func (d *Dashboard) skipDNS(w http.ResponseWriter, r *http.Request) error {
	dom, err := d.store.DomainInOrg(r.Context(), d.org, r.PathValue("id"))
	if err != nil {
		return err
	}
	if d.cfg.Hostname != "localhost" {
		return store.ErrNotFound
	}
	if err := d.store.MarkVerified(r.Context(), dom.ID); err != nil {
		return err
	}
	return done(w, r, "/dashboard/domains/"+dom.ID, "dns-skipped")
}

func (d *Dashboard) deleteDomain(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !store.IsID(id) {
		return store.ErrNotFound
	}
	if err := d.store.DeleteDomain(r.Context(), d.org, id); errors.Is(err, store.ErrDomainInUse) {
		return d.domainList(w, r, http.StatusConflict, "", "This domain has agents, so it can't be removed.")
	} else if err != nil {
		return err
	}
	return done(w, r, "/dashboard/domains", "domain-deleted")
}

// --- sending

type provider struct {
	ID, Name, Host, User, Hint, Link string
	Port                             int
}

var providers = []provider{
	{ID: "ses", Name: "Amazon SES", Port: 587, Link: "https://console.aws.amazon.com/ses/home#/smtp", Hint: "Use SMTP credentials, not AWS access keys."},
	{ID: "resend", Name: "Resend", Host: "smtp.resend.com", User: "resend", Port: 587, Link: "https://resend.com/api-keys", Hint: "Create an API key with Sending access."},
	{ID: "postmark", Name: "Postmark", Host: "smtp.postmarkapp.com", Port: 587, Link: "https://account.postmarkapp.com/servers", Hint: "Use your server API token for both."},
	{ID: "sendgrid", Name: "SendGrid", Host: "smtp.sendgrid.net", User: "apikey", Port: 587, Link: "https://app.sendgrid.com/settings/api_keys", Hint: "Needs Mail Send access."},
	{ID: "mailgun", Name: "Mailgun", Host: "smtp.mailgun.org", Port: 587, Link: "https://app.mailgun.com", Hint: "Use your sending domain's SMTP credentials."},
	{ID: "other", Name: "Other SMTP", Port: 587},
}

var sesRegions = []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "eu-west-1", "eu-west-2", "eu-west-3", "eu-central-1", "eu-north-1", "eu-south-1", "ap-south-1", "ap-southeast-1", "ap-southeast-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "sa-east-1", "me-south-1", "af-south-1", "il-central-1"}

func sesRegion(host string) string {
	region, ok := strings.CutPrefix(strings.SplitN(host, ".amazonaws.com", 2)[0], "email-smtp.")
	if !ok {
		return ""
	}
	return region
}

func providerOf(r config.Relay) string {
	switch {
	case !r.Enabled() || r.IsSES():
		return "ses"
	}
	for _, p := range providers {
		if p.Host != "" && p.Host == r.Host {
			return p.ID
		}
	}
	return "other"
}

type sendingForm struct {
	Provider, Region, Host, User, TLS string
	Port                              int
	HasPass                           bool
	Kept                              string // a password that was typed but not saved yet, sealed

	TestProblem, TestFrom, TestTo string
}

func (d *Dashboard) sendingPage(w http.ResponseWriter, r *http.Request) error {
	now := d.sending.Get()
	f := sendingForm{Provider: providerOf(now), Region: sesRegion(now.Host), Host: now.Host, User: now.User, TLS: now.TLS, Port: now.Port, HasPass: now.Pass != ""}
	return d.renderSending(w, r, http.StatusOK, f, "", "", false)
}

func (d *Dashboard) renderSending(w http.ResponseWriter, r *http.Request, status int, f sendingForm, problem, detail string, offerForce bool) error {
	now := d.sending.Get()
	agents, err := d.store.AgentRows(r.Context(), d.org)
	if err != nil {
		return err
	}
	if f.Port == 0 {
		f.Port = 587
	}
	if f.TLS == "" {
		f.TLS = "starttls"
	}
	return d.render(w, r, status, "sending", view{Nav: "sending", Title: "Sending", D: map[string]any{
		"On": now.Enabled(), "Now": now, "FromEnv": d.sending.FromEnv(), "Form": f, "Providers": providers, "Regions": sesRegions, "Agents": agents,
		"Problem": problem, "Detail": detail, "OfferForce": offerForce, "Editing": problem != "" || r.URL.Query().Has("edit") || !now.Enabled(), "Name": providerName(now),
	}})
}

func providerName(r config.Relay) string {
	id := providerOf(r)
	for _, p := range providers {
		if p.ID == id && id != "other" {
			return p.Name
		}
	}
	return r.Host
}

// serviceFor is the sending service's name, when it's one that has to be told about each domain too.
func serviceFor(r config.Relay) string {
	if r.Enabled() && providerOf(r) != "other" {
		return providerName(r)
	}
	return ""
}

func (d *Dashboard) saveSending(w http.ResponseWriter, r *http.Request) error {
	now := d.sending.Get()
	if r.PostFormValue("off") != "" {
		if err := d.sending.Save(r.Context(), config.Relay{}); err != nil {
			return err
		}
		return done(w, r, "/dashboard/sending", "sending-off")
	}
	f := sendingForm{Provider: r.PostFormValue("provider"), Region: r.PostFormValue("region"), Host: strings.ToLower(strings.TrimSpace(r.PostFormValue("host"))), User: strings.TrimSpace(r.PostFormValue("user")), TLS: r.PostFormValue("tls")}
	f.Port, _ = strconv.Atoi(r.PostFormValue("port"))
	if f.Provider != "other" {
		f.Port, f.TLS = 587, "starttls"
	}
	for _, p := range providers {
		if p.ID == f.Provider && p.Host != "" {
			f.Host = p.Host
			if p.User != "" {
				f.User = p.User
			}
		}
	}
	if f.Provider == "ses" {
		f.Host = "email-smtp." + f.Region + ".amazonaws.com"
	}
	next := config.Relay{Host: f.Host, Port: f.Port, User: f.User, Pass: strings.TrimSpace(r.PostFormValue("pass")), TLS: f.TLS}
	// Left blank, the password stays as it was, but only for the same service: never sent somewhere new.
	if next.Pass == "" && now.Host == next.Host && now.User == next.User {
		next.Pass = now.Pass
		f.HasPass = next.Pass != ""
	}
	// One that was typed but didn't work out comes back sealed, so it needn't be found again. It's only for that server.
	sealedFor := "a password typed for " + next.Host
	if kept, err := base64.StdEncoding.DecodeString(r.PostFormValue("kept")); err == nil && next.Pass == "" && len(kept) > 0 {
		if plain, err := d.box.Open(kept, sealedFor); err == nil {
			next.Pass = string(plain)
		}
	}
	if next.Pass != "" && !f.HasPass {
		f.HasPass, f.Kept = true, base64.StdEncoding.EncodeToString(d.box.Seal([]byte(next.Pass), sealedFor))
	}
	problem := ""
	switch {
	case d.sending.FromEnv():
		problem = "Sending is set by environment variables. Change it there."
	case f.Provider == "ses" && !slices.Contains(sesRegions, f.Region):
		problem = "Choose an AWS region."
	case next.Host == "" || strings.ContainsAny(next.Host, "/: "):
		problem = "Enter a server, like smtp.example.com."
	case next.Port < 1 || next.Port > 65535:
		problem = "Enter a port, usually 587."
	case next.TLS != "starttls" && next.TLS != "tls" && next.TLS != "none":
		problem = "Choose an encryption type."
	case next.User != "" && next.Pass == "":
		problem = "Enter the password."
	}
	if problem != "" {
		return d.renderSending(w, r, http.StatusBadRequest, f, problem, "", false)
	}
	force := r.PostFormValue("force") != ""
	if !force {
		if err := outbound.Check(r.Context(), d.cfg.Hostname, next); err != nil {
			return d.renderSending(w, r, http.StatusBadRequest, f, explainRelay(err), err.Error(), true)
		}
	}
	if err := d.sending.Save(r.Context(), next); err != nil {
		return err
	}
	d.wake()
	// While setting up, there's no agent to test with yet, and more to do.
	if t, err := d.store.Totals(r.Context(), d.org); err == nil && t.Agents == 0 {
		return done(w, r, "/dashboard", "sending-saved")
	}
	if force {
		return done(w, r, "/dashboard/sending", "sending-forced")
	}
	return done(w, r, "/dashboard/sending", "sending-saved")
}

func explainRelay(err error) string {
	switch s := err.Error(); {
	case strings.Contains(s, "signing in to the relay"):
		return "Wrong username or password."
	case strings.Contains(s, "starting TLS"), strings.Contains(s, "x509"), strings.Contains(s, "tls:"):
		return "Couldn't connect securely. Check that the encryption matches the port."
	case strings.Contains(s, "no such host"):
		return "Server not found."
	}
	return "Couldn't connect. Check the server, port and firewall."
}

func (d *Dashboard) sendTest(w http.ResponseWriter, r *http.Request) error {
	ag, err := d.store.AgentInOrg(r.Context(), d.org, r.PostFormValue("agent"))
	if err != nil {
		return err
	}
	m, err := d.api.Send(r.Context(), ag, r.PostFormValue("to"), "A test from mailsend", "Sending works from "+ag.Address+".\n\nReply to test receiving.")
	if err != nil {
		msg, known := explained(err)
		if !known {
			return err
		}
		now := d.sending.Get()
		return d.renderSending(w, r, http.StatusBadRequest, sendingForm{Provider: providerOf(now), TestProblem: msg, TestFrom: ag.ID, TestTo: r.PostFormValue("to")}, "", "", false)
	}
	return done(w, r, "/dashboard/emails/"+m.ID, "")
}

// explained is an error from the API in the words of a form, which has labels and not field names.
func explained(err error) (string, bool) {
	msg, known := api.Explain(err)
	for field, label := range map[string]string{"url ": "The URL ", "name ": "The address ", "display_name ": "The display name "} {
		if rest, ok := strings.CutPrefix(msg, field); ok {
			return label + rest, known
		}
	}
	return msg, known
}

func sentence(err error) string {
	s := err.Error()
	if msg, known := explained(err); known {
		return msg
	}
	if s == "" {
		return s
	}
	// A domain keeps its small letters.
	if first, _, _ := strings.Cut(s, " "); !strings.Contains(first, ".") {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	return s + "."
}
