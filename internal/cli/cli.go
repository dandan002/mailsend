// Package cli is email from a terminal: signing up for an address on a mailsend server anywhere, then reading, waiting
// for and sending mail. It uses the same API as any agent.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"
)

// Terminal is what a command reads from and writes to.
type Terminal struct {
	In       io.Reader
	Out, Err io.Writer
	Env      func(string) string
	Dir      string // where signed-in addresses are kept
	// People is whether someone is there to answer (In) or look (Out), rather than another program.
	PeopleIn, PeopleOut bool
	Width               int
	Secret              func(context.Context) (string, error) // reads a line without showing it
}

// Standard is the terminal this program was started from.
func Standard() Terminal {
	t := Terminal{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Env: os.Getenv, Width: 80}
	if dir, err := os.UserConfigDir(); err == nil {
		t.Dir = filepath.Join(dir, "mailsend")
	}
	t.PeopleIn, t.PeopleOut = term.IsTerminal(int(os.Stdin.Fd())), term.IsTerminal(int(os.Stdout.Fd()))
	if w, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		t.Width = w
	}
	t.Secret = func(ctx context.Context) (string, error) {
		fd := int(os.Stdin.Fd())
		was, err := term.GetState(fd)
		if err != nil {
			return "", err
		}
		b, err := unlessStopped(ctx, func() ([]byte, error) { return term.ReadPassword(fd) })
		if ctx.Err() != nil {
			term.Restore(fd, was) // or what's typed next wouldn't show
		}
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	return t
}

// unlessStopped waits for something that can't itself be interrupted, such as someone typing.
func unlessStopped[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := read()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// Exit is a status to leave with when there's nothing more to say.
type Exit int

func (e Exit) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// NoMail is what wait leaves with when none came.
const NoMail Exit = 2

var errSignedOut = errors.New("not signed in here yet; run: mailsend login https://mail.example.com")

type command struct {
	usage    string
	about    string
	more     string
	min, max int // how many arguments; -1 is any number
	setup    func(*flag.FlagSet) func(*call) error
}

// call is one run of a command.
type call struct {
	Terminal
	ctx  context.Context
	args []string
	json bool
	as   string
	now  func() time.Time
}

// Has is whether a command is one of these.
func Has(name string) bool { _, ok := commands[name]; return ok }

// Order is the commands as help lists them.
var Order = []string{"login", "inbox", "read", "thread", "wait", "send", "reply", "save", "mark", "whoami", "use", "logout"}

// Usage is a line for each command.
func Usage() string {
	var b strings.Builder
	for _, name := range Order {
		fmt.Fprintf(&b, "  mailsend %-34s %s\n", commands[name].usage, commands[name].about)
	}
	return b.String()
}

// Doc is all there is to say about one command.
type Doc struct {
	Name, Usage, About, More string
	Flags                    []Flag
}

type Flag struct{ Name, Value, About string }

// Docs is every command, in the order help lists them.
func Docs() []Doc {
	var out []Doc
	for _, name := range Order {
		c := commands[name]
		d := Doc{Name: name, Usage: c.usage, About: c.about, More: strings.TrimSpace(c.more)}
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		c.setup(fs)
		common(fs, &call{})
		fs.VisitAll(func(f *flag.Flag) {
			value, about := flag.UnquoteUsage(f)
			d.Flags = append(d.Flags, Flag{f.Name, value, about})
		})
		out = append(out, d)
	}
	return out
}

// Help is the same as text.
func Help(name string) string {
	d := Docs()[slices.Index(Order, name)]
	var b strings.Builder
	fmt.Fprintf(&b, "mailsend %s\n\n%s.\n", d.Usage, strings.ToUpper(d.About[:1])+d.About[1:])
	if d.More != "" {
		fmt.Fprintf(&b, "\n%s\n", d.More)
	}
	b.WriteString("\n")
	for _, f := range d.Flags {
		fmt.Fprintf(&b, "  %-24s %s\n", strings.TrimSpace("--"+f.Name+" "+f.Value), f.About)
	}
	return b.String()
}

func common(fs *flag.FlagSet, c *call) {
	fs.BoolVar(&c.json, "json", false, "print JSON, one object to a line")
	fs.StringVar(&c.as, "as", "", "the `address` to use, if several are signed in")
}

// Run runs a command. args starts with its name.
func Run(ctx context.Context, t Terminal, args []string) error {
	cmd := commands[args[0]]
	c := &call{Terminal: t, ctx: ctx, now: time.Now}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := cmd.setup(fs)
	common(fs, c)
	rest, err := parse(fs, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(t.Out, Help(args[0]))
		return nil
	}
	if err == nil && (len(rest) < cmd.min || cmd.max >= 0 && len(rest) > cmd.max) {
		err = errors.New("something's missing")
		if len(rest) > cmd.max && cmd.max >= 0 {
			err = fmt.Errorf("didn't expect %q; put text with spaces in quotes", rest[cmd.max])
		}
	}
	if err != nil {
		return fmt.Errorf("%w\n\n  mailsend %s\n\nMore: mailsend help %s", err, cmd.usage, args[0])
	}
	c.args = rest
	err = run(c)
	if ctx.Err() != nil {
		return Exit(130)
	}
	return err
}

var looksLikeFlag = regexp.MustCompile(`^--?[A-Za-z][A-Za-z-]*(=|$)`)

// parse reads flags from anywhere among the arguments. Something like "- a list" is text, and so is all after --.
func parse(fs *flag.FlagSet, args []string) (rest []string, err error) {
	for len(args) > 0 {
		if args[0] == "--" {
			return append(rest, args[1:]...), nil
		}
		if !looksLikeFlag.MatchString(args[0]) {
			rest, args = append(rest, args[0]), args[1:]
			continue
		}
		// One flag at a time, along with its value if that's the next argument.
		name, _, joined := strings.Cut(strings.TrimLeft(args[0], "-"), "=")
		f := fs.Lookup(name)
		if f == nil && name != "h" && name != "help" {
			return nil, fmt.Errorf("there's no --%s", name)
		}
		n := 1
		if f != nil && !joined && len(args) > 1 {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				n = 2
			}
		}
		if err := fs.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return rest, nil
}

// several is a flag that can be given more than once, or once with commas.
type several []string

func (s *several) String() string { return strings.Join(*s, ",") }
func (s *several) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

// paths is the same for files, whose names may have commas.
type paths []string

func (p *paths) String() string     { return strings.Join(*p, ",") }
func (p *paths) Set(v string) error { *p = append(*p, v); return nil }

func (c *call) accounts() accounts { return accounts{c.Dir} }

// account is who the command is for: whoever --as or MAILSEND_AS names, the key in MAILSEND_KEY, or whoever is signed
// in here.
func (c *call) account() (account, error) {
	as := c.as
	if as == "" {
		key, server := c.Env("MAILSEND_KEY"), c.Env("MAILSEND_URL")
		if key != "" && server == "" {
			return account{}, errors.New("MAILSEND_KEY is set but MAILSEND_URL isn't; set it to the server's address, such as https://mail.example.com")
		}
		if key != "" {
			server, err := serverURL(server)
			return account{Server: server, Key: strings.TrimSpace(key)}, err
		}
		as = c.Env("MAILSEND_AS")
	}
	var err error
	if as != "" {
		as, err = c.accounts().find(as)
	} else if as, err = c.accounts().chosen(); err == nil && as == "" {
		err = errSignedOut
	}
	if err != nil {
		return account{}, err
	}
	return c.accounts().load(as)
}

func (c *call) client() (*client, error) {
	a, err := c.account()
	if err != nil {
		return nil, err
	}
	return newClient(a.Server, a.Key), nil
}

// say tells whoever's watching something that isn't part of the output.
func (c *call) say(format string, args ...any) { fmt.Fprintf(c.Err, format+"\n", args...) }

func (c *call) print(format string, args ...any) { fmt.Fprintf(c.Out, format+"\n", args...) }

func (c *call) printJSON(v any) {
	raw, ok := v.(json.RawMessage)
	if !ok {
		raw, _ = json.Marshal(v)
	}
	fmt.Fprintf(c.Out, "%s\n", safeJSON(raw))
}

// style marks text up, for people who can see it.
func (c *call) style(code, s string) string {
	if !c.PeopleOut || c.Env("NO_COLOR") != "" || c.Env("TERM") == "dumb" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (c *call) bold(s string) string { return c.style("1", s) }
func (c *call) dim(s string) string  { return c.style("2", s) }

// ask asks whoever's there a yes or no question. No answer is no.
func (c *call) ask(question string) bool {
	fmt.Fprintf(c.Err, "%s [y/N] ", question)
	a := strings.ToLower(strings.TrimSpace(c.readLine()))
	return a == "y" || a == "yes"
}

// readLine reads no further than the end of the line, so what follows is still there.
func (c *call) readLine() string {
	s, _ := unlessStopped(c.ctx, func() (string, error) {
		var out []byte
		b := make([]byte, 1)
		for {
			n, err := c.In.Read(b)
			if n > 0 && b[0] == '\n' || err != nil {
				return string(out), nil
			}
			if n > 0 {
				out = append(out, b[0])
			}
		}
	})
	return s
}
