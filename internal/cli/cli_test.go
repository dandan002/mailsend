package cli

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestParse(t *testing.T) {
	for _, c := range []struct {
		args, rest, cc []string
		subject        string
		quick          bool
	}{
		{args: []string{"ana@x.example", "Hi"}, rest: []string{"ana@x.example", "Hi"}},
		{args: []string{"--no-wait", "--cc", "a", "ana", "--cc=b,c", "text", "--subject", "--odd"}, rest: []string{"ana", "text"}, cc: []string{"a", "b", "c"}, subject: "--odd", quick: true},
		// Lists and signatures start with dashes too.
		{args: []string{"ana", "- one\n- two"}, rest: []string{"ana", "- one\n- two"}},
		{args: []string{"ana", "-"}, rest: []string{"ana", "-"}},
		{args: []string{"ana", "--Ana says hi"}, rest: []string{"ana", "--Ana says hi"}},
		{args: []string{"ana", "-5 degrees", "--subject", "x"}, rest: []string{"ana", "-5 degrees"}, subject: "x"},
		{args: []string{"--subject", "x", "--", "ana", "--no-wait"}, rest: []string{"ana", "--no-wait"}, subject: "x"},
	} {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		var cc several
		fs.Var(&cc, "cc", "")
		subject, quick := fs.String("subject", "", ""), fs.Bool("no-wait", false, "")
		rest, err := parse(fs, c.args)
		if err != nil || !slices.Equal(rest, c.rest) || !slices.Equal(cc, c.cc) || *subject != c.subject || *quick != c.quick {
			t.Errorf("%q: got %q %q %q %v, %v", c.args, rest, cc, *subject, *quick, err)
		}
	}
	for _, args := range [][]string{{"--nope"}, {"-x"}, {"--subject"}} {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		fs.SetOutput(new(strings.Builder))
		fs.String("subject", "", "")
		if _, err := parse(fs, args); err == nil {
			t.Errorf("%q was taken", args)
		}
	}
}

func TestSafe(t *testing.T) {
	// Colours, a title, a link that isn't what it says, a hidden overwrite, a C1 escape and reversed text.
	nasty := "a\x1b[31mb\x1b]0;title\x07c\x1b]8;;http://evil\x1b\\d\re\x08f\u009b2Jg\u202ehsj\u202ci\r\nend\tok 👩‍👩‍👧 café"
	got := safe(nasty)
	for _, r := range got {
		if hidden(r) && r != '\n' && r != '\t' {
			t.Errorf("%U got through: %q", r, got)
		}
	}
	if !strings.HasSuffix(got, "\nend\tok 👩‍👩‍👧 café") {
		t.Errorf("ordinary text was changed: %q", got)
	}
	if l := line("one\ntwo\x1b[2K\r three"); l != "one two[2K three" {
		t.Errorf("got %q", l)
	}
	raw, _ := json.Marshal(map[string]string{"text": nasty})
	out := safeJSON(raw)
	var back map[string]string
	if err := json.Unmarshal(out, &back); err != nil || back["text"] != nasty {
		t.Errorf("JSON means something else now: %q, %v", back["text"], err)
	}
	if strings.ContainsFunc(string(out), hidden) {
		t.Errorf("JSON has what a terminal would act on: %q", out)
	}
}

func TestFit(t *testing.T) {
	for _, s := range []string{"", "short", "a much longer line than that", "日本語のとても長い件名です", "👋 hello 👋 hello 👋", "e\u0301e\u0301e\u0301e\u0301e\u0301e\u0301e\u0301e\u0301e\u0301e\u0301e\u0301"} {
		if got := fit(s, 10); columns(got) != 10 {
			t.Errorf("%q takes %d columns: %q", s, columns(got), got)
		}
	}
}

func TestFileName(t *testing.T) {
	for in, want := range map[string]string{
		"report.pdf":            "report.pdf",
		"../../.ssh/authorized": "_.._.ssh_authorized",
		`C:\Windows\x.dll`:      "C_Windows_x.dll",
		".bashrc":               "bashrc",
		"":                      "file-3.pdf",
		"...":                   "file-3.pdf",
		"///":                   "file-3.pdf",
		"con.txt":               "_con.txt",
		"in\x1b[31mvoice\n.pdf": "in[31mvoice .pdf",
		"invoice\u202efdp.exe":  "invoicefdp.exe",
		"résumé 1 (final).docx": "résumé 1 (final).docx",
		"/etc/passwd":           "_etc_passwd",
		"a/b":                   "a_b",
		"trailing. . ":          "trailing",
	} {
		if got := fileName(in, "application/pdf", 3); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	long := fileName(strings.Repeat("é", 300)+".pdf", "", 1)
	if len(long) > 200 || !strings.HasSuffix(long, ".pdf") {
		t.Errorf("got %d bytes: %q", len(long), long)
	}
}

func TestSaveAs(t *testing.T) {
	dir := t.TempDir()
	for _, want := range []string{"a.pdf", "a (2).pdf", "a (3).pdf"} {
		got, err := saveAs(dir, "a.pdf", []byte(want))
		if err != nil || got != filepath.Join(dir, want) {
			t.Fatalf("got %q, %v", got, err)
		}
		if b, _ := os.ReadFile(got); string(b) != want {
			t.Errorf("%s has %q", got, b)
		}
	}
	// A link left in the way isn't followed.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Symlink(outside, filepath.Join(dir, "b.pdf")); err != nil {
		t.Skip(err)
	}
	if got, err := saveAs(dir, "b.pdf", []byte("x")); err != nil || got != filepath.Join(dir, "b (2).pdf") {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Error("it wrote through a link")
	}
}

func TestServerURL(t *testing.T) {
	for in, want := range map[string]string{
		"mail.x.example":                     "https://mail.x.example",
		"https://mail.x.example/":            "https://mail.x.example",
		"https://mail.x.example/llms.txt":    "https://mail.x.example",
		" https://mail.x.example/dashboard/": "https://mail.x.example",
		"https://x.example/mail/v1":          "https://x.example/mail",
		"localhost:8080":                     "http://localhost:8080",
		"127.0.0.1:8080":                     "http://127.0.0.1:8080",
		"http://10.0.0.5:8080":               "http://10.0.0.5:8080",
	} {
		if got, err := serverURL(in); got != want || err != nil {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "https://", "ftp://x.example", "https://me:pass@x.example"} {
		if got, err := serverURL(in); err == nil {
			t.Errorf("%q became %q", in, got)
		}
	}
}

func TestAccounts(t *testing.T) {
	s := accounts{filepath.Join(t.TempDir(), "deep", "mailsend")}
	if a, err := s.chosen(); a != "" || err != nil {
		t.Errorf("got %q, %v", a, err)
	}
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	// Agents signing up at once keep all their keys, and agree on who's used.
	var wg sync.WaitGroup
	names := []string{"a@x.example", "b@x.example", "c@x.example", "d@y.example"}
	for _, n := range names {
		wg.Go(func() {
			if err := s.save(account{n, "https://x.example", "ms_" + n}); err != nil {
				t.Error(err)
			}
			if err := s.chooseFirst(n); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if all, _ := s.list(); !slices.Equal(all, names) {
		t.Errorf("got %q", all)
	}
	first, err := s.chosen()
	if err != nil || !slices.Contains(names, first) {
		t.Errorf("got %q, %v", first, err)
	}
	for _, n := range names {
		if a, err := s.load(n); err != nil || a.Key != "ms_"+n {
			t.Errorf("%s: got %+v, %v", n, a, err)
		}
		if i, err := os.Stat(s.path(n)); err != nil || i.Mode().Perm() != 0o600 {
			t.Errorf("%s can be read by others: %v, %v", n, i.Mode(), err)
		}
	}
	if err := s.save(account{Address: "e@y.example"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.find("d"); got != "d@y.example" || err != nil {
		t.Errorf("got %q, %v", got, err)
	}
	if err := s.save(account{Address: "d@x.example"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.find("d"); err == nil {
		t.Errorf("d could be two, and was %q", got)
	}
	// With whoever was used gone, nobody's quietly picked instead.
	if err := s.remove(first); err != nil {
		t.Fatal(err)
	}
	if got, err := s.chosen(); err == nil {
		t.Errorf("%s was picked", got)
	}
	for _, bad := range []string{"../../x@y", "a/b@x.example", "", "x", "a@..", "A@x.example"} {
		if err := s.save(account{Address: bad}); err == nil && bad != "a@.." {
			t.Errorf("saved %q", bad)
		}
	}
}

func TestHelp(t *testing.T) {
	if len(Order) != len(commands) {
		t.Errorf("help lists %d of %d commands", len(Order), len(commands))
	}
	for _, name := range Order {
		if h := Help(name); !strings.Contains(h, "mailsend "+commands[name].usage) || !strings.Contains(h, "--json") {
			t.Errorf("%s: %s", name, h)
		}
	}
}
