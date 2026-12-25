package e2e

import (
	"bytes"
	"context"
	"html"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// clientLang is a language with a client, which the server hands out at /docs.
type clientLang struct {
	name, run, file, test string
	answer                string // the part of the docs' agent that's left to the reader
}

var clientLangs = []clientLang{
	{"python", "python3", "mailsend.py", "client.py", "def answer(text):\n    return 'You said: ' + text\n"},
	{"javascript", "node", "mailsend.mjs", "client.mjs", "const answer = async (text) => 'You said: ' + text;\n"},
}

// eachClient runs a test with the client for each language, in a folder with nothing but it.
func eachClient(t *testing.T, fn func(t *testing.T, e *env, l clientLang, c *clientRun)) {
	for _, l := range clientLangs {
		t.Run(l.name, func(t *testing.T) {
			if _, err := exec.LookPath(l.run); err != nil {
				if os.Getenv("CI") != "" {
					t.Fatal(err)
				}
				t.Skip(err)
			}
			e := start(t, nil)
			c := &clientRun{t: t, l: l, dir: t.TempDir(), url: e.url, token: e.join}
			c.write(l.file, e.page("/docs/"+l.file))
			b, err := os.ReadFile(filepath.Join("testdata", l.test))
			must(t, err)
			c.write(l.test, string(b))
			fn(t, e, l, c)
		})
	}
}

func (e *env) page(path string) string {
	e.t.Helper()
	res, err := http.Get(e.url + path)
	must(e.t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(e.t, err)
	if res.StatusCode != http.StatusOK {
		e.t.Fatalf("%s: %d", path, res.StatusCode)
	}
	return string(b)
}

type clientRun struct {
	t                    *testing.T
	l                    clientLang
	dir, url, token, key string
}

func (c *clientRun) write(name, s string) {
	c.t.Helper()
	must(c.t, os.WriteFile(filepath.Join(c.dir, name), []byte(s), 0o600))
}

func (c *clientRun) command(ctx context.Context, out, errs io.Writer, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.l.run, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = c.dir, out, errs
	cmd.Env = append(os.Environ(), "MAILSEND_URL="+c.url, "MAILSEND_KEY="+c.key, "PYTHONDONTWRITEBYTECODE=1", "no_proxy=*", "NO_PROXY=*")
	return cmd
}

func (c *clientRun) start(ctx context.Context, out, errs io.Writer, mode string) *exec.Cmd {
	return c.command(ctx, out, errs, c.l.test, mode, c.token, "clea", c.t.TempDir())
}

func (c *clientRun) run(mode string) []string {
	c.t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 40*time.Second)
	defer stop()
	var out, errs bytes.Buffer
	if err := c.start(ctx, &out, &errs, mode).Run(); err != nil {
		c.t.Fatalf("%s: %v\n%s%s", mode, err, out.String(), errs.String())
	}
	return strings.Split(strings.TrimSpace(out.String()), "\n")
}

func (c *clientRun) signUp() {
	c.t.Helper()
	out := c.run("signup")
	if len(out) != 4 || out[0] != "clea@a.example" || !strings.HasPrefix(out[1], "ms_") || out[2] != "name_taken 409" || out[3] != "bad_key 401" {
		c.t.Fatalf("got %q", out)
	}
	c.key = out[1]
}

func (c *clientRun) is(what string, got []string, want ...string) {
	c.t.Helper()
	if strings.ToLower(strings.Join(got, "\n")) != strings.ToLower(strings.Join(want, "\n")) {
		c.t.Errorf("%s: got\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestClientLoop(t *testing.T) {
	eachClient(t, func(t *testing.T, e *env, l clientLang, c *clientRun) {
		c.signUp()
		for _, s := range []string{"breaks", "news", "later", "answer me", "last"} {
			headers := "To: clea@a.example\nSubject: " + s + "\nMessage-ID: <" + strings.ReplaceAll(s, " ", "") + "@x.example>"
			if s == "news" {
				headers += "\nAuto-Submitted: auto-generated"
			}
			must(t, e.deliver(e.mail(headers, "Hello there"), "clea@a.example"))
		}
		// What a loop failed on comes again, what it finished with doesn't, and what was put off waits for next time.
		c.is("the loop", c.run("loop"),
			"breaks ana@x.example true false", "failed",
			"breaks ana@x.example true false", "news ana@x.example true true", "later ana@x.example true false",
			"answer me ana@x.example true false", "replied Re: answer me", "last ana@x.example true false",
			"unread: later, last")
		e.eventually("the reply is sent", func() bool { return len(e.relay.all()) == 1 })
		if raw := e.relay.all()[0].raw; !bytes.Contains(raw, []byte("You wrote: Hello there")) || !bytes.Contains(raw, []byte("<answerme@x.example>")) {
			t.Errorf("got %s", raw)
		}
	})
}

func TestClientSend(t *testing.T) {
	eachClient(t, func(t *testing.T, e *env, l clientLang, c *clientRun) {
		c.signUp()
		f := newFlaky(t, e.url)
		c.url = f.URL
		f.lose.Store(2) // the server takes the first email, and its answer is lost, twice
		c.is("sending", c.run("send"), "2 cy@x.example", "true", "invalid_request 400", "not_found 404")
		e.eventually("both are sent", func() bool { return len(e.relay.all()) == 2 })
		time.Sleep(300 * time.Millisecond)
		if n := len(e.relay.all()); n != 2 {
			t.Errorf("%d were sent", n)
		}
		for _, m := range e.relay.all() {
			if len(m.to) == 3 && (!bytes.Contains(m.raw, []byte("application/pdf")) || !bytes.Contains(m.raw, []byte("<b>Hi</b>"))) {
				t.Errorf("got %.2000s", m.raw)
			}
		}
	})
}

func TestClientFiles(t *testing.T) {
	eachClient(t, func(t *testing.T, e *env, l clientLang, c *clientRun) {
		c.signUp()
		part := "--b\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=\"%\"\n\nPDF\n"
		must(t, e.deliver(e.mail("To: clea@a.example\nSubject: files\nMessage-ID: <f@x.example>\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=b",
			"--b\nContent-Type: text/plain\n\nHi\n"+strings.ReplaceAll(part, "%", "../../.evil.pdf")+strings.ReplaceAll(part, "%", "a:b.pdf")+strings.ReplaceAll(part, "%", "a:b.pdf")+"--b--"), "clea@a.example"))
		out := c.run("files")
		if len(out) != 4 {
			t.Fatalf("got %q", out)
		}
		for i, line := range out[:3] {
			ok, name, _ := strings.Cut(line, " ")
			if strings.ToLower(ok) != "true" || strings.ContainsAny(name, `/\:`) || strings.HasPrefix(name, ".") || i > 0 && line == out[i-1] {
				t.Errorf("got %q", line)
			}
		}
		if out[2] != out[1][:len(out[1])-len(".pdf")]+" (2).pdf" {
			t.Errorf("got %q then %q", out[1], out[2])
		}
		c.is("the rest", []string{strings.NewReplacer("None", "null").Replace(out[3])}, "1 "+map[string]string{"python": "null", "javascript": ""}[l.name]+" true")
	})
}

func TestClientAway(t *testing.T) {
	eachClient(t, func(t *testing.T, e *env, l clientLang, c *clientRun) {
		c.signUp()
		c.is("no server", c.run("nowhere"), "unreachable 0")
		f := newFlaky(t, e.url)
		c.url = f.URL
		f.refuse.Store(5)
		ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		var out, errs buffer
		cmd := c.start(ctx, &out, &errs, "away")
		must(t, cmd.Start())
		e.eventually("it says the server's away", func() bool { return strings.Contains(errs.String(), "Still trying") })
		must(t, e.deliver(e.mail("To: clea@a.example\nSubject: back\nMessage-ID: <b@x.example>", "Hi"), "clea@a.example"))
		if err := cmd.Wait(); err != nil || strings.TrimSpace(out.String()) != "back" {
			t.Errorf("got %q %q %v", out.String(), errs.String(), err)
		}
	})
}

// The agent in the docs is run just as it's printed there.
func TestDocsAgent(t *testing.T) {
	eachClient(t, func(t *testing.T, e *env, l clientLang, c *clientRun) {
		c.signUp()
		_, page, _ := strings.Cut(e.page("/docs/api?lang="+l.name), `id="agent"`)
		m := regexp.MustCompile(`data-copy="([^"]+)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatal("there's no agent in the docs")
		}
		name := "agent" + filepath.Ext(l.file)
		c.write(name, l.answer+html.UnescapeString(m[1]))
		ctx, stop := context.WithCancel(context.Background())
		var errs buffer
		cmd := c.command(ctx, io.Discard, &errs, name)
		must(t, cmd.Start())
		defer cmd.Wait()
		defer stop()
		must(t, e.deliver(e.mail("To: clea@a.example\nSubject: hello\nMessage-ID: <h@x.example>", "Are you there?"), "clea@a.example"))
		e.eventually("it answers "+errs.String(), func() bool {
			sent := e.relay.all()
			return len(sent) == 1 && bytes.Contains(sent[0].raw, []byte("You said: Are you there?"))
		})
	})
}
