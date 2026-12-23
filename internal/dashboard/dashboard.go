// Package dashboard is the web pages for whoever runs the server: setting it up, and seeing what goes in and out. The
// pages are plain HTML made here, so there's nothing to build or run beside mailsend.
package dashboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // the container has no time zones of its own

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/dns"
	"github.com/dandan002/mailsend/internal/relay"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static/*
var staticFiles embed.FS

// Resolver looks up DNS records, and who's in charge of them.
type Resolver interface {
	dns.MXResolver
	LookupHost(ctx context.Context, name string) ([]string, error)
	Zone(ctx context.Context, name string) (string, []string)
}

type Dashboard struct {
	cfg     config.Config
	org     string
	sending *relay.Source
	store   *store.Store
	box     *secret.Box
	api     *api.API
	dns     Resolver
	wake    func()
	log     *slog.Logger
	pages   map[string]*template.Template
	assets  map[string]asset
	tries   tries
}

type asset struct {
	data []byte
	hash string
	kind string
}

func New(cfg config.Config, org string, sending *relay.Source, st *store.Store, box *secret.Box, a *api.API, resolver Resolver, wake func(), log *slog.Logger) *Dashboard {
	d := &Dashboard{cfg: cfg, org: org, sending: sending, store: st, box: box, api: a, dns: resolver, wake: wake, log: log, pages: map[string]*template.Template{}, assets: map[string]asset{}}
	files, _ := fs.Glob(staticFiles, "static/*")
	// The styles last, since they name other files, whose addresses change with their content.
	css := slices.IndexFunc(files, func(f string) bool { return path.Ext(f) == ".css" })
	files = append(slices.Delete(slices.Clone(files), css, css+1), files[css])
	for _, f := range files {
		data, _ := staticFiles.ReadFile(f)
		if path.Ext(f) == ".css" {
			for name, a := range d.assets {
				data = bytes.ReplaceAll(data, []byte("url("+name+")"), []byte("url("+name+"?v="+a.hash+")"))
			}
		}
		sum := sha256.Sum256(data)
		kind := mime.TypeByExtension(path.Ext(f))
		if strings.HasSuffix(f, ".woff2") {
			kind = "font/woff2"
		}
		d.assets[path.Base(f)] = asset{data, hex.EncodeToString(sum[:6]), kind}
	}
	shared := []string{"templates/layout.html", "templates/icons.html", "templates/parts.html"}
	files, _ = fs.Glob(templateFiles, "templates/*.html")
	for _, f := range files {
		if name := strings.TrimSuffix(path.Base(f), ".html"); f != shared[0] && f != shared[1] && f != shared[2] {
			d.pages[name] = template.Must(template.New(name).Funcs(d.funcs(time.UTC)).ParseFS(templateFiles, append(shared, f)...))
		}
	}
	return d
}

// Handler serves the dashboard, and hands everything else to next.
func (d *Dashboard) Handler(next http.Handler) http.Handler {
	m := http.NewServeMux()
	m.Handle("/", next)
	// People with a browser want the dashboard; agents want the instructions.
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept")
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
	m.HandleFunc("GET /dashboard/static/{file}", d.static)
	open := func(pattern string, fn page) { m.Handle(pattern, d.serve(fn)) }
	in := func(pattern string, fn page) { m.Handle(pattern, d.serve(d.signedIn(fn))) }

	open("GET /docs", d.docs)
	open("GET /docs/{page}", d.docs)
	open("GET /dashboard/login", d.login)
	open("POST /dashboard/login", d.login)
	open("GET /dashboard/login/{code}", d.loginLink)
	open("POST /dashboard/login/{code}", d.loginLink)
	in("POST /dashboard/logout", d.logout)
	in("GET /dashboard/password", d.password)
	in("POST /dashboard/password", d.password)

	in("GET /dashboard", d.overview)
	in("GET /dashboard/emails", d.emails)
	in("GET /dashboard/emails/{id}", d.email)
	in("GET /dashboard/emails/{id}/html", d.emailHTML)
	in("GET /dashboard/emails/{id}/raw", d.emailRaw)
	in("GET /dashboard/emails/{id}/attachments/{attachment}", d.emailAttachment)
	in("GET /dashboard/agents", d.agents)
	in("POST /dashboard/agents", d.createAgent)
	in("GET /dashboard/agents/{id}", d.agent)
	in("POST /dashboard/agents/{id}/{do}", d.changeAgent)
	in("POST /dashboard/invites", d.createInvite)
	in("POST /dashboard/invites/{id}/revoke", d.revokeInvite)
	in("GET /dashboard/domains", d.domains)
	in("POST /dashboard/domains", d.addDomain)
	in("GET /dashboard/domains/{id}", d.domain)
	in("GET /dashboard/domains/{id}/records", d.domainRecords)
	in("GET /dashboard/domains/{id}/zone", d.zoneFile)
	in("POST /dashboard/domains/{id}/delete", d.deleteDomain)
	in("POST /dashboard/domains/{id}/skip-dns", d.skipDNS)
	in("GET /dashboard/webhooks", d.webhooks)
	in("POST /dashboard/webhooks", d.addWebhook)
	in("GET /dashboard/webhooks/{id}", d.webhook)
	in("POST /dashboard/webhooks/{id}/{do}", d.changeWebhook)
	in("POST /dashboard/webhooks/{id}/deliveries/{delivery}/retry", d.retryDelivery)
	in("GET /dashboard/sending", d.sendingPage)
	in("POST /dashboard/sending", d.saveSending)
	in("POST /dashboard/sending/test", d.sendTest)
	in("GET /dashboard/settings", d.settings)
	in("/dashboard/", func(http.ResponseWriter, *http.Request) error { return store.ErrNotFound })
	// Another site can't have someone's browser press buttons here.
	return http.NewCrossOriginProtection().Handler(m)
}

type page func(http.ResponseWriter, *http.Request) error

func (d *Dashboard) serve(fn page) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src-attr 'unsafe-inline'; img-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}
		err := fn(w, r)
		if err == nil {
			return
		}
		status, title, text := http.StatusInternalServerError, "Something went wrong", "Try again. Details are in the server log."
		if errors.Is(err, store.ErrNotFound) {
			status, title, text = http.StatusNotFound, "Not found", "This page doesn't exist or was removed."
		} else if r.Context().Err() == nil {
			d.log.Error("dashboard page failed", "route", r.Pattern, "err", err)
		}
		d.render(w, r, status, "problem", view{Title: title, D: text})
	})
}

func (d *Dashboard) static(w http.ResponseWriter, r *http.Request) {
	a, ok := d.assets[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", a.kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The address changes with the content.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.data))
}

// view is what every page is made from. D is the page's own part.
type view struct {
	Nav   string // the part of the menu it's under
	Title string
	Note  string // something that just went well
	Error string // something that just didn't
	D     any

	Host, BaseURL string
	SignedIn      bool
	Docs          []docPage // the docs' own menu, on their pages
}

// notes are what a page can be asked to say with ?ok=, so an address can't put words in it.
var notes = map[string]string{
	"dns-skipped":     "DNS skipped",
	"domain-deleted":  "Domain removed",
	"revoked":         "Invite revoked",
	"suspended":       "Agent stopped",
	"resumed":         "Agent started",
	"catch-all":       "Catch-all on",
	"catch-all-off":   "Catch-all off",
	"webhook-deleted": "Webhook removed",
	"sending-saved":   "Sending connected",
	"sending-forced":  "Saved without checking. Send a test to confirm.",
	"sending-off":     "Sending off. Waiting mail goes out when it's back on.",
	"password":        "Password saved",
}

func (d *Dashboard) render(w http.ResponseWriter, r *http.Request, status int, name string, v view) error {
	v.Host, v.BaseURL = d.cfg.Hostname, d.cfg.BaseURL
	_, v.SignedIn = d.session(r)
	if v.Note == "" {
		v.Note = notes[r.URL.Query().Get("ok")]
	}
	t, err := d.pages[name].Clone()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	part := "layout"
	if r.Header.Get("X-Part") != "" {
		part = r.Header.Get("X-Part")
		if part != "records" {
			part = "layout"
		}
	}
	if err := t.Funcs(d.funcs(zoneOf(r))).ExecuteTemplate(&buf, part, v); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
	return nil
}

func done(w http.ResponseWriter, r *http.Request, to, note string) error {
	if note != "" {
		to += "?ok=" + url.QueryEscape(note)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

// zoneOf is the reader's time zone, which the page's script keeps in a cookie.
func zoneOf(r *http.Request) *time.Location {
	if c, err := r.Cookie("tz"); err == nil {
		if name, err := url.QueryUnescape(c.Value); err == nil && len(name) < 64 {
			if z, err := time.LoadLocation(name); err == nil && name != "Local" {
				return z
			}
		}
	}
	return time.UTC
}

func (d *Dashboard) funcs(zone *time.Location) template.FuncMap {
	return template.FuncMap{
		"static":   func(name string) string { return "/dashboard/static/" + name + "?v=" + d.assets[name].hash },
		"ago":      func(t any) template.HTML { return stamp(t, zone, true) },
		"at":       func(t any) template.HTML { return stamp(t, zone, false) },
		"join":     strings.Join,
		"count":    count,
		"soon":     func(t *time.Time) bool { return time.Until(*t) < time.Minute },
		"why":      explain,
		"domainof": func(address string) string { return address[strings.LastIndex(address, "@")+1:] },
		"local":    func(address string) string { return address[:max(0, strings.LastIndex(address, "@"))] },
		"bare":     func(url string) string { return strings.TrimPrefix(url, "https://") },
		// Long addresses break where they'd be read, not mid-word.
		"wrap": func(s string) template.HTML {
			return template.HTML(strings.NewReplacer("@", "<wbr>@", "/", "/<wbr>").Replace(template.HTMLEscapeString(s)))
		},
		// The same thing in the reader's language, with this server's address in it.
		"code": func(d map[string]any, javascript, python string) string {
			if d["Lang"] == "python" {
				javascript = python
			}
			return strings.ReplaceAll(javascript, "{{url}}", d["Base"].(string))
		},
		// What's to be typed keeps each flag in one piece, however narrow the screen.
		"typed": func(s string) template.HTML {
			return template.HTML(flagPattern.ReplaceAllString(template.HTMLEscapeString(s), `$1<span class="whole">$2</span>`))
		},
		"first": func(v any) string {
			s, _ := v.(string)
			if p, ok := v.(*string); ok && p != nil {
				s = *p
			}
			if s == "" {
				return s
			}
			return strings.ToUpper(s[:1]) + s[1:]
		},
		"num": number,
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
		"size": func(n int) string {
			switch {
			case n < 1000:
				return fmt.Sprintf("%d bytes", n)
			case n < 1000000:
				return fmt.Sprintf("%d KB", (n+500)/1000)
			}
			return fmt.Sprintf("%.1f MB", float64(n)/1e6)
		},
	}
}

var flagPattern = regexp.MustCompile(`(^|\s)(--?[A-Za-z][\w-]*)`)

func stamp(v any, zone *time.Location, relative bool) template.HTML {
	var t time.Time
	switch v := v.(type) {
	case time.Time:
		t = v
	case *time.Time:
		if v == nil {
			return ""
		}
		t = *v
	}
	local := t.In(zone)
	full := local.Format("Mon 2 Jan 2006, 15:04:05 MST")
	text := local.Format("2 Jan 2006, 15:04")
	if relative {
		text = since(t, local)
	}
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`, t.UTC().Format(time.RFC3339), template.HTMLEscapeString(full), template.HTMLEscapeString(text)))
}

func since(t, local time.Time) string {
	switch s := time.Since(t); {
	case s < -time.Minute:
		s = -s
		if s < time.Hour {
			return fmt.Sprintf("in %d min", int(s.Minutes()+0.5))
		}
		if s < 48*time.Hour {
			return "in " + count(int(s.Hours()+0.5), "hour")
		}
		return "in " + count(int(s.Hours()/24+0.5), "day")
	case s < time.Minute:
		return "now"
	case s < time.Hour:
		return fmt.Sprintf("%dm ago", int(s.Minutes()))
	case s < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(s.Hours()))
	case s < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(s.Hours()/24))
	case t.Year() == time.Now().Year():
		return local.Format("2 Jan")
	}
	return local.Format("2 Jan 2006")
}

func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return number(n) + " " + thing + "s"
}

func number(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
