package dashboard

import (
	"bytes"
	"cmp"
	"embed"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/dandan002/mailsend/internal/cli"
	"github.com/dandan002/mailsend/internal/store"
)

// docPage is one page of the docs, which are open to anyone and use this server's own address in what they say to type.
type docPage struct{ ID, Name, Title, Path string }

var docPages = []docPage{
	{"start", "Start", "Get started", "/docs"},
	{"connect", "Connect", "Connect", "/docs/connect"},
	{"commands", "Commands", "Commands", "/docs/commands"},
	{"api", "API", "API", "/docs/api"},
	{"run", "Run", "Running it", "/docs/run"},
}

// docLang is a language the examples are in, and its client.
type docLang struct{ ID, Name, Client string }

var docLangs = []docLang{{"javascript", "JavaScript", "mailsend.mjs"}, {"python", "Python", "mailsend.py"}}

// passage is a stretch of help: something to read, or something to type.
type passage struct {
	Code bool
	Text string
}

type docCommand struct {
	cli.Doc
	More []passage
}

// clients are small libraries for calling the API, each one file. They come with this server's address in them.
//
//go:embed client/*
var clients embed.FS

func (d *Dashboard) docs(w http.ResponseWriter, r *http.Request) error {
	id := cmp.Or(r.PathValue("page"), docPages[0].ID)
	if file, err := clients.ReadFile("client/" + id); err == nil {
		kind := "text/x-python; charset=utf-8"
		if path.Ext(id) == ".mjs" {
			kind = "text/javascript; charset=utf-8"
		}
		w.Header().Set("Content-Type", kind)
		w.Write(bytes.Replace(file, []byte(`"https://mail.example.com"`), []byte(strconv.Quote(d.cfg.BaseURL)), 1))
		return nil
	}
	i := slices.IndexFunc(docPages, func(p docPage) bool { return p.ID == id })
	if i < 0 {
		return store.ErrNotFound
	}
	// The language someone picks is kept, so each page is in it.
	lang := r.URL.Query().Get("lang")
	known := func(l docLang) bool { return l.ID == lang }
	if slices.ContainsFunc(docLangs, known) {
		http.SetCookie(w, &http.Cookie{Name: "lang", Value: lang, Path: "/docs", MaxAge: 365 * 24 * 60 * 60, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	} else if c, err := r.Cookie("lang"); err == nil {
		lang = c.Value
	}
	at := max(0, slices.IndexFunc(docLangs, known))
	var commands []docCommand
	for _, c := range cli.Docs() {
		commands = append(commands, docCommand{c, passages(strings.ReplaceAll(c.More, "https://mail.example.com", d.cfg.BaseURL))})
	}
	return d.render(w, r, http.StatusOK, "docs-"+id, view{Nav: id, Title: docPages[i].Title, Docs: docPages, D: map[string]any{
		"Base": d.cfg.BaseURL, "Lang": docLangs[at].ID, "Client": docLangs[at].Client, "Langs": docLangs, "Commands": commands, "MaxMB": d.cfg.MaxMessageBytes >> 20, "PerHour": d.cfg.SendsPerHour, "PerThread": d.cfg.SendsPerThreadHour,
	}})
}

// passages splits a command's help into paragraphs, and what's indented as something to type.
func passages(s string) []passage {
	var out []passage
	for p := range strings.SplitSeq(s, "\n\n") {
		if p = strings.Trim(p, "\n"); p == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(p, "  "); ok {
			out = append(out, passage{true, strings.ReplaceAll(rest, "\n  ", "\n")})
		} else {
			out = append(out, passage{false, strings.ReplaceAll(p, "\n", " ")})
		}
	}
	return out
}
