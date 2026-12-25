package dashboard

import (
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/dandan002/mailsend/internal/config"
)

func docsHandler() http.Handler {
	return New(config.Config{Hostname: "mail.a.example", BaseURL: "https://mail.a.example", MaxMessageBytes: 7 << 20, SendsPerHour: 1234}, "", nil, nil, nil, nil, nil, nil, nil).Handler(http.NotFoundHandler())
}

// docsPages is each page of the docs as someone who isn't signed in gets it.
func docsPages(t *testing.T) map[string]string {
	h := docsHandler()
	out := map[string]string{}
	for _, p := range docPages {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", p.Path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", p.Path, w.Code)
		}
		out[p.Path] = w.Body.String()
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/docs/nope", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("/docs/nope: %d", w.Code)
	}
	return out
}

func source(t *testing.T, glob string) string {
	files, _ := filepath.Glob(glob)
	var all strings.Builder
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && !strings.HasSuffix(f, "_test.go") {
			all.Write(b)
		}
	}
	if all.Len() == 0 {
		t.Fatalf("there's nothing at %s", glob)
	}
	return all.String()
}

// same checks that the docs name exactly what there is.
func same(t *testing.T, what string, there, said []string) {
	t.Helper()
	slices.Sort(there)
	slices.Sort(said)
	there, said = slices.Compact(there), slices.Compact(said)
	if len(there) == 0 {
		t.Errorf("found no %s to check", what)
	}
	for _, s := range there {
		if !slices.Contains(said, s) {
			t.Errorf("the docs don't mention the %s %s", what, s)
		}
	}
	for _, s := range said {
		if !slices.Contains(there, s) {
			t.Errorf("the docs mention the %s %s, which doesn't exist", what, s)
		}
	}
}

func every(re, s string) []string {
	var out []string
	for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

func TestDocsMatchTheCode(t *testing.T) {
	pages := docsPages(t)
	api, run := pages["/docs/api"], pages["/docs/run"]
	code := source(t, "../api/*.go")
	same(t, "endpoint", every(`m\.Handle\("([A-Z]+ /v1/[^"]+)"`, code), every(`<b><code>([A-Z]+ /v1/[^<]+)</code>`, api))
	_, errs, _ := strings.Cut(api, `id="errors"`)
	same(t, "error", every(`problem\{http\.\w+, "([a-z_]+)"`, code), every(`<code>([a-z_]+)</code>`, errs))

	settings := slices.DeleteFunc(every(`"(MAILSEND_[A-Z_]+)"`, source(t, "../config/config.go")), func(s string) bool {
		// The image and compose file take care of these.
		return slices.Contains([]string{"MAILSEND_DATABASE_URL", "MAILSEND_DATA_DIR", "MAILSEND_HTTP_ADDR", "MAILSEND_SMTP_ADDR"}, s)
	})
	_, said, _ := strings.Cut(run, `id="settings"`)
	same(t, "setting", settings, every(`<code>(MAILSEND_[A-Z_]+)</code>`, said))
	same(t, "setting", append(settings, "POSTGRES_PASSWORD"), every(`(?m)^#?([A-Z_]+)=`, source(t, "../../.env.example")))

	if !strings.Contains(api, "up to 7 MB") || !strings.Contains(run, "1,234 emails an hour") {
		t.Error("this server's own limits aren't in the docs")
	}
}

func TestDocsLinks(t *testing.T) {
	pages := docsPages(t)
	for path, page := range pages {
		if strings.Contains(page, "mail.example.com") {
			t.Errorf("%s has the example address, not this server's", path)
		}
		ids := every(` id="([^"]+)"`, page)
		if u := slices.Compact(slices.Sorted(slices.Values(ids))); len(u) != len(ids) {
			t.Errorf("%s uses an id twice: %q", path, ids)
		}
		for _, to := range every(`href="([^"]+)"`, page) {
			to, at, _ := strings.Cut(html.UnescapeString(to), "#")
			if to == "" {
				to = path
			}
			there, ok := pages[to]
			if strings.HasPrefix(to, "/docs/mailsend.") {
				w := httptest.NewRecorder()
				docsHandler().ServeHTTP(w, httptest.NewRequest("GET", to, nil))
				ok = w.Code == http.StatusOK && strings.Contains(w.Body.String(), `SERVER = "https://mail.a.example"`)
			}
			if strings.HasPrefix(to, "/docs") && !ok || at != "" && ok && !strings.Contains(there, ` id="`+at+`"`) {
				t.Errorf("%s links to %s#%s, which isn't there", path, to, at)
			}
		}
	}
}

func TestPassages(t *testing.T) {
	got := passages("One\nline.\n\n  mailsend a\n  mailsend b\n\nEnd.\n")
	if !slices.Equal(got, []passage{{false, "One line."}, {true, "mailsend a\nmailsend b"}, {false, "End."}}) {
		t.Errorf("got %+v", got)
	}
}
