package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dandan002/mailsend/internal/cli"
)

// shell is a computer someone uses the command line on.
type shell struct {
	t   *testing.T
	dir string
	env map[string]string
}

func newShell(t *testing.T) *shell {
	return &shell{t, filepath.Join(t.TempDir(), "mailsend"), map[string]string{}}
}

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buffer) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func (s *shell) start(ctx context.Context, out, errs io.Writer, in string, args ...string) error {
	return cli.Run(ctx, cli.Terminal{In: strings.NewReader(in), Out: out, Err: errs, Dir: s.dir, Env: func(k string) string { return s.env[k] }}, args)
}

func (s *shell) try(in string, args ...string) (out, errs string, err error) {
	var o, e buffer
	err = s.start(context.Background(), &o, &e, in, args...)
	return o.String(), e.String(), err
}

func (s *shell) run(args ...string) string {
	s.t.Helper()
	out, errs, err := s.try("", args...)
	if err != nil {
		s.t.Fatalf("mailsend %q: %v\n%s%s", args, err, out, errs)
	}
	return out
}

func (s *shell) fails(want string, args ...string) {
	s.t.Helper()
	if out, _, err := s.try("", args...); err == nil || !strings.Contains(err.Error(), want) {
		s.t.Errorf("mailsend %q: got %v, want %q\n%s", args, err, want, out)
	}
}

func number(t *testing.T, list, about string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^ *(\d+) .*` + regexp.QuoteMeta(about)).FindStringSubmatch(list)
	if m == nil {
		t.Fatalf("%q isn't in\n%s", about, list)
	}
	return m[1]
}

func TestCommandLine(t *testing.T) {
	e := start(t, nil)
	s := newShell(t)
	s.fails("not signed in", "inbox")
	s.fails("join token is wrong", "login", e.url, "--token", "msj_nope", "--name", "billing")
	s.fails("isn't valid", "login", e.url, "--token", "ms_nope")
	s.fails("--name", "login", e.url, "--token", e.join)

	// The token can come in without showing up in a list of what's running.
	out, errs, err := s.try(e.join+"\n", "login", e.url+"/llms.txt", "--name", "billing", "--display-name", "Billing")
	must(t, err)
	if out != "Signed up as billing@a.example\n" || strings.Contains(out+errs, "ms_") {
		t.Errorf("got %q %q", out, errs)
	}
	if out := s.run("whoami"); out != "billing@a.example\n" {
		t.Errorf("got %q", out)
	}
	if out := s.run("inbox"); out != "" {
		t.Errorf("got %q", out)
	}

	// An email that would like to run things.
	must(t, e.deliver(e.mail("To: billing@a.example\nSubject: =?utf-8?q?Refund_=1B]0;owned=07_=E2=80=AEplease?=\nMessage-ID: <1@x.example>\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=b",
		"--b\nContent-Type: text/plain; charset=utf-8\n\nHello \x1b[2Jthere.\n\nOn Tue, Bo wrote:\n> before\n--b\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=\"../../../evil.pdf\"\n\nPDF1\n--b\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=\"../../../evil.pdf\"\n\nPDF2\n--b--"), "billing@a.example"))
	list := s.run("wait", "--for", "5s")
	n := number(t, list, "Refund")
	if !strings.Contains(list, "* Ana") || strings.ContainsAny(list, "\x1b\x07\u202e") {
		t.Errorf("got %q", list)
	}
	if again := s.run("wait"); again != list {
		t.Errorf("waiting marked it read: %q", again)
	}
	var m struct {
		Seq     int64
		ID      string
		Subject string
		Read    bool
	}
	must(t, json.Unmarshal([]byte(s.run("inbox", "--json", "--unread")), &m))
	if fmt.Sprint(m.Seq) != n || !strings.Contains(m.Subject, "Refund") {
		t.Errorf("got %+v", m)
	}
	s.run("read", "--peek", n)
	if list := s.run("inbox", "--unread"); !strings.Contains(list, "Refund") {
		t.Error("peeking marked it read")
	}
	shown := s.run("read", n)
	for _, want := range []string{"Ana <ana@x.example>", "Verified", "evil.pdf (", "Hello [2Jthere."} {
		if !strings.Contains(shown, want) {
			t.Errorf("no %q in\n%s", want, shown)
		}
	}
	if strings.Contains(shown, "\x1b") || strings.Contains(shown, "> before") {
		t.Errorf("got %q", shown)
	}
	if full := s.run("read", "--full", m.ID); !strings.Contains(full, "> before") {
		t.Errorf("got %q", full)
	}
	if list := s.run("inbox", "--unread"); list != "" {
		t.Errorf("reading left it unread: %q", list)
	}
	s.run("mark", "unread", n)
	if list := s.run("inbox", "--unread"); !strings.Contains(list, "Refund") {
		t.Error("it isn't unread")
	}

	// What's attached lands in the folder and nowhere else, one beside the other.
	dir := t.TempDir()
	saved := strings.Fields(strings.ReplaceAll(s.run("save", n, "--to", dir), " (2)", "(2)"))
	files, _ := os.ReadDir(dir)
	if len(saved) != 2 || len(files) != 2 {
		t.Errorf("got %q, %v", saved, files)
	}
	for _, f := range files {
		if b, _ := os.ReadFile(filepath.Join(dir, f.Name())); !strings.HasPrefix(string(b), "PDF") || !strings.HasSuffix(f.Name(), ".pdf") {
			t.Errorf("%s: %q", f.Name(), b)
		}
	}

	// Answering, with a list, and the file that came.
	out = s.run("reply", n, "- one\n- two", "--attach", filepath.Join(dir, files[0].Name()))
	if !regexp.MustCompile(`^Sent to ana@x\.example \(\d+\)\n$`).MatchString(out) {
		t.Errorf("got %q", out)
	}
	sent := e.relay.all()
	if len(sent) != 1 || !bytes.Contains(sent[0].raw, []byte("<1@x.example>")) || !bytes.Contains(sent[0].raw, []byte("- one")) {
		t.Errorf("got %d sent", len(sent))
	}
	if list := s.run("inbox", "--unread"); list != "" {
		t.Errorf("answering left it unread: %q", list)
	}
	if conv := s.run("thread", n); !strings.Contains(conv, "Hello") || !strings.Contains(conv, "- two") {
		t.Errorf("got %q", conv)
	}

	// A saved email can be passed on.
	eml := filepath.Join(dir, "saved.eml")
	must(t, os.WriteFile(eml, []byte("From: x\r\n\r\nx"), 0o600))
	s.run("send", "ana@x.example", "--subject", "Look at this", "Hi", "--attach", eml)

	// Sending: from standard input, to several, and when some or all are refused.
	out, _, err = s.try("From a file\n", "send", "ana@x.example,bo@x.example", "--cc", "cy@x.example", "--subject", "Report")
	if must(t, err); !strings.HasPrefix(out, "Sent to ana@x.example, bo@x.example, cy@x.example (") {
		t.Errorf("got %q", out)
	}
	e.relay.set("bo@x.example", 550)
	out, errs, err = s.try("", "send", "ana@x.example,bo@x.example", "--subject", "x", "Hi")
	if err != nil || !strings.HasPrefix(out, "Sent to") || !strings.Contains(errs, "Refused: bo@x.example") {
		t.Errorf("got %q %q %v", out, errs, err)
	}
	s.fails("not sent: bo@x.example", "send", "bo@x.example", "--subject", "x", "Hi")
	out, _, err = s.try("", "send", "bo@x.example", "--subject", "x", "Hi", "--json")
	if status, _ := errors.AsType[cli.Exit](err); status != 1 || !strings.Contains(out, `"status":"failed"`) {
		t.Errorf("got %q %v", out, err)
	}
	e.relay.set("later@x.example", 451)
	if out := s.run("send", "later@x.example", "--subject", "x", "Hi"); !strings.Contains(out, "trying again soon") {
		t.Errorf("got %q", out)
	}
	s.fails("--subject", "send", "ana@x.example", "Hi")
	s.fails("nothing to send", "send", "ana@x.example", "--subject", "x")
	s.fails("no email numbered 999999", "read", "999999")
	s.fails("no email", "reply", "00000000-0000-0000-0000-000000000000", "x")
	s.fails("no email", "read", "../me")
	if list := s.run("inbox", "--sent"); !strings.Contains(list, "To ana@x.example") || !strings.Contains(list, "(failed)") || !strings.Contains(list, "(waiting)") {
		t.Errorf("got\n%s", list)
	}
	// Running the same thing again with --once doesn't send it again.
	before := len(e.relay.all())
	first, second := s.run("send", "ana@x.example", "--subject", "x", "Hi", "--once", "a"), s.run("send", "ana@x.example", "--subject", "x", "Hi", "--once", "a")
	if first != second || len(e.relay.all()) != before+1 {
		t.Errorf("got %q then %q, and %d more sent", first, second, len(e.relay.all())-before)
	}

	// A second agent on the same computer doesn't become the first.
	out, errs, err = s.try("", "login", e.url, "--token", e.join, "--name", "desk")
	if must(t, err); out != "Signed up as desk@a.example\n" || !strings.Contains(errs, "--as desk@a.example") {
		t.Errorf("got %q %q", out, errs)
	}
	if out := s.run("whoami"); out != "billing@a.example\n" {
		t.Errorf("now it's %q", out)
	}
	if out := s.run("send", "billing@a.example", "--subject", "Between us", "Hi", "--as", "desk"); !strings.Contains(out, "from desk@a.example") {
		t.Errorf("got %q", out)
	}
	s.env["MAILSEND_AS"] = "desk"
	if out := s.run("whoami"); out != "desk@a.example\n" {
		t.Errorf("got %q", out)
	}
	delete(s.env, "MAILSEND_AS")
	s.run("use", "desk")
	if out := s.run("whoami"); out != "desk@a.example\n" {
		t.Errorf("got %q", out)
	}
	s.fails("--yes", "logout")
	s.run("logout", "--yes")
	if out := s.run("whoami"); out != "billing@a.example\n" {
		t.Errorf("got %q", out)
	}

	// Without signing in, from the environment alone.
	key := e.signUp("cloud")
	bare := newShell(t)
	bare.env["MAILSEND_KEY"] = key
	bare.fails("MAILSEND_URL", "whoami")
	bare.env["MAILSEND_URL"] = e.url
	if out := bare.run("whoami"); out != "cloud@a.example\n" {
		t.Errorf("got %q", out)
	}
	// And with a key from elsewhere.
	other := newShell(t)
	if out := other.run("login", e.url, "--token", key); out != "Signed in as cloud@a.example\n" {
		t.Errorf("got %q", out)
	}
	if _, err := os.Stat(bare.dir); err == nil {
		t.Error("it kept something without being asked")
	}
}

// flaky stands between the command line and the server, and loses things.
type flaky struct {
	*httptest.Server
	lose, refuse atomic.Int32 // answers to lose after the server has acted, and requests to refuse
}

func newFlaky(t *testing.T, to string) *flaky {
	u, err := url.Parse(to)
	must(t, err)
	f := &flaky{}
	p := httputil.NewSingleHostReverseProxy(u)
	p.ModifyResponse = func(*http.Response) error {
		if f.lose.Add(-1) >= 0 {
			return errors.New("lost")
		}
		return nil
	}
	p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			c.Close()
		}
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.refuse.Add(-1) >= 0 {
			http.Error(w, "away", http.StatusBadGateway)
			return
		}
		p.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func TestCommandLineBadLine(t *testing.T) {
	e := start(t, nil)
	f := newFlaky(t, e.url)
	s := newShell(t)
	s.run("login", f.URL, "--token", e.join, "--name", "billing")

	// The server took the email, and its answer never came back.
	f.lose.Store(2)
	if out := s.run("send", "ana@x.example", "--subject", "Once", "Hi"); !strings.HasPrefix(out, "Sent to ana@x.example") {
		t.Errorf("got %q", out)
	}
	if n := len(e.relay.all()); n != 1 {
		t.Errorf("sent %d times", n)
	}

	// A signup whose answer is lost isn't tried again: it would only say the name's taken.
	f.lose.Store(1)
	if _, _, err := s.try("", "login", f.URL, "--token", e.join, "--name", "desk"); err == nil || strings.Contains(err.Error(), "has that name") {
		t.Errorf("got %v", err)
	}
	f.lose.Store(0)

	// Waiting outlasts the server being away.
	f.refuse.Store(5)
	var out, errs buffer
	done := make(chan error, 1)
	go func() { done <- s.start(context.Background(), &out, &errs, "", "wait", "--for", "40s") }()
	e.eventually("it's told", func() bool { return strings.Contains(errs.String(), "Still trying") })
	must(t, e.deliver(e.mail("To: billing@a.example\nSubject: Worth it\nMessage-ID: <2@x.example>", "Hi"), "billing@a.example"))
	select {
	case err := <-done:
		if must(t, err); !strings.Contains(out.String(), "Worth it") {
			t.Errorf("got %q", out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it never noticed the mail")
	}

	// But not a key that's stopped working.
	e.ok("POST", "/v1/me/rotate-key", key(t, s, "billing@a.example"), nil)
	s.fails("isn't valid", "wait")
}

func key(t *testing.T, s *shell, address string) string {
	b, err := os.ReadFile(filepath.Join(s.dir, address+".json"))
	must(t, err)
	var a struct{ Key string }
	must(t, json.Unmarshal(b, &a))
	return a.Key
}

func TestCommandLineFollow(t *testing.T) {
	e := start(t, nil)
	s := newShell(t)
	s.run("login", e.url, "--token", e.join, "--name", "billing")
	started := time.Now()
	if _, _, err := s.try("", "wait", "--for", "1s"); err != cli.NoMail || time.Since(started) < time.Second {
		t.Errorf("got %v after %v", err, time.Since(started))
	}
	send := func(n int) {
		must(t, e.deliver(e.mail(fmt.Sprintf("To: billing@a.example\nSubject: Number %d\nMessage-ID: <n%d@x.example>", n, n), "Hi"), "billing@a.example"))
	}
	send(1)
	s.run("read", number(t, s.run("inbox"), "Number 1"))
	send(2)
	send(3)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var out, errs buffer
	done := make(chan error, 1)
	go func() { done <- s.start(ctx, &out, &errs, "", "wait", "--follow", "--json") }()
	e.eventually("what's waiting is listed", func() bool { return strings.Count(out.String(), "\n") == 2 })
	send(4)
	e.eventually("a new one is", func() bool { return strings.Count(out.String(), "\n") == 3 })
	// Reading one elsewhere doesn't bring it back, nor stop the next.
	s.run("read", number(t, s.run("inbox"), "Number 4"))
	send(5)
	e.eventually("and the next", func() bool { return strings.Count(out.String(), "\n") == 4 })
	stop()
	if err := <-done; err != cli.Exit(130) {
		t.Errorf("got %v", err)
	}
	for i, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m struct{ Subject string }
		if err := json.Unmarshal([]byte(l), &m); err != nil || m.Subject != fmt.Sprintf("Number %d", i+2) {
			t.Errorf("line %d is %q, %v", i, m.Subject, err)
		}
	}
}
