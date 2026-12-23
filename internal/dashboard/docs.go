package dashboard

import (
	"cmp"
	"net/http"
	"slices"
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

// passage is a stretch of help: something to read, or something to type.
type passage struct {
	Code bool
	Text string
}

type docCommand struct {
	cli.Doc
	More []passage
}

func (d *Dashboard) docs(w http.ResponseWriter, r *http.Request) error {
	id := cmp.Or(r.PathValue("page"), docPages[0].ID)
	i := slices.IndexFunc(docPages, func(p docPage) bool { return p.ID == id })
	if i < 0 {
		return store.ErrNotFound
	}
	var commands []docCommand
	for _, c := range cli.Docs() {
		commands = append(commands, docCommand{c, passages(strings.ReplaceAll(c.More, "https://mail.example.com", d.cfg.BaseURL))})
	}
	return d.render(w, r, http.StatusOK, "docs-"+id, view{Nav: id, Title: docPages[i].Title, Docs: docPages, D: map[string]any{
		"Base": d.cfg.BaseURL, "Commands": commands, "MaxMB": d.cfg.MaxMessageBytes >> 20, "PerHour": d.cfg.SendsPerHour, "PerThread": d.cfg.SendsPerThreadHour,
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
