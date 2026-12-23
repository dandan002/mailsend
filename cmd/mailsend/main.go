// Mailsend gives AI agents their own email addresses on a domain you control.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/dandan002/mailsend/internal/cli"
	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/relay"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

const usage = `mailsend gives AI agents their own email addresses on a domain you control.

Email, from any computer:

%s
mailsend help <command> says more about each. All of them take --json.

Running a server, on the server itself:

  mailsend serve                              run the server
  mailsend dashboard                          make a link that signs you in to the dashboard, once

  mailsend domain add <domain>                add a domain and show the DNS records it needs
  mailsend domain check <domain>              look those records up, and verify the domain if they're right
  mailsend domain list
  mailsend domain catch-all <domain> <name>   send unclaimed addresses to one agent ("none" to stop)

  mailsend token create <domain>              make a join token agents sign up with
      [--uses N] [--expires 24h] [--label text]
  mailsend token list
  mailsend token revoke <id>

  mailsend agent list
  mailsend agent create <address>             make an agent yourself, and show its key
      [--display-name text]
  mailsend agent suspend <address>            stop an agent at once
  mailsend agent resume <address>
  mailsend agent rotate-key <address>         replace an agent's key, and show the new one

  mailsend webhook add <address> <url>        tell an app when an agent gets mail
      [--events message.received,message.sent,message.failed]
  mailsend webhook list <address>
  mailsend webhook delete <address> <id>

Those other than serve take --org <name>, for servers shared by several customers.
Settings come from MAILSEND_* environment variables; see the README.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Printf(usage, cli.Usage())
			return
		}
		if status, ok := errors.AsType[cli.Exit](err); ok {
			os.Exit(int(status))
		}
		fmt.Fprintln(os.Stderr, "mailsend:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		if len(args) == 2 && cli.Has(args[1]) {
			fmt.Print(cli.Help(args[1]))
			return nil
		}
		return flag.ErrHelp
	}
	cmd := args[0]
	if cli.Has(cmd) {
		return cli.Run(ctx, cli.Standard(), args)
	}
	args = args[1:]
	if cmd != "serve" && cmd != "dashboard" {
		if len(args) == 0 {
			return fmt.Errorf("unknown command %q; see mailsend help", cmd)
		}
		cmd, args = cmd+" "+args[0], args[1:]
	}
	c, ok := commands[cmd]
	if cmd != "serve" && !ok {
		return fmt.Errorf("unknown command %q; see mailsend help", cmd)
	}

	cfg, err := config.FromEnv()
	if err != nil && cmd != "serve" && os.Getenv("MAILSEND_DATABASE_URL") == "" {
		return fmt.Errorf("%q only works on the server itself, where MAILSEND_DATABASE_URL is set", "mailsend "+cmd)
	}
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	box, err := secret.LoadBox(cfg.SecretKey, cfg.DataDir)
	if err != nil {
		return err
	}
	sending, err := relay.New(ctx, cfg.Relay, st, box)
	if err != nil {
		return err
	}
	if cmd == "serve" {
		return serve(ctx, cfg, st, box, sending)
	}

	a := &admin{cfg: cfg, relay: sending.Get(), store: st, box: box}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = func() {}
	org := fs.String("org", "default", "")
	if c.flags != nil {
		c.flags(a, fs)
	}
	// Flags may come before or after the rest.
	var rest []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if args = fs.Args(); len(args) > 0 {
			rest, args = append(rest, args[0]), args[1:]
		}
	}
	if len(rest) != c.args {
		return fmt.Errorf("%q takes %d argument(s), not %d; see mailsend help", cmd, c.args, len(rest))
	}
	if a.org, err = st.Org(ctx, *org); err != nil {
		return err
	}
	return c.run(a, ctx, rest)
}
