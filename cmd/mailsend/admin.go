package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/net/idna"

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/dns"
	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

type admin struct {
	cfg   config.Config
	store *store.Store
	box   *secret.Box
	org   string

	uses                int
	expires             time.Duration
	label, displayName  string
	events              string
	verifyWithoutChecks bool
}

type command struct {
	args  int
	flags func(*admin, *flag.FlagSet)
	run   func(*admin, context.Context, []string) error
}

var commands = map[string]command{
	"domain add":       {1, nil, (*admin).domainAdd},
	"domain list":      {0, nil, (*admin).domainList},
	"domain catch-all": {2, nil, (*admin).domainCatchAll},
	"domain check": {1, func(a *admin, f *flag.FlagSet) {
		// For trying things out on a domain that isn't real.
		f.BoolVar(&a.verifyWithoutChecks, "skip-dns", false, "")
	}, (*admin).domainCheck},
	"token create": {1, func(a *admin, f *flag.FlagSet) {
		f.IntVar(&a.uses, "uses", 0, "")
		f.DurationVar(&a.expires, "expires", 0, "")
		f.StringVar(&a.label, "label", "", "")
	}, (*admin).tokenCreate},
	"token list":       {0, nil, (*admin).tokenList},
	"token revoke":     {1, nil, (*admin).tokenRevoke},
	"agent list":       {0, nil, (*admin).agentList},
	"agent create":     {1, func(a *admin, f *flag.FlagSet) { f.StringVar(&a.displayName, "display-name", "", "") }, (*admin).agentCreate},
	"agent suspend":    {1, nil, (*admin).agentSuspend},
	"agent resume":     {1, nil, (*admin).agentResume},
	"agent rotate-key": {1, nil, (*admin).agentRotateKey},
	"webhook add":      {2, func(a *admin, f *flag.FlagSet) { f.StringVar(&a.events, "events", store.MessageReceived, "") }, (*admin).webhookAdd},
	"webhook list":     {1, nil, (*admin).webhookList},
	"webhook delete":   {2, nil, (*admin).webhookDelete},
}

func (a *admin) domainAdd(ctx context.Context, args []string) error {
	name, err := idna.Lookup.ToASCII(strings.TrimSuffix(strings.TrimSpace(args[0]), "."))
	if err != nil || !strings.Contains(name, ".") {
		return fmt.Errorf("%q isn't a domain name", args[0])
	}
	name = strings.ToLower(name)
	private, public, err := message.NewDKIMKey()
	if err != nil {
		return err
	}
	d := store.Domain{
		OrgID: a.org, Name: name, VerifyToken: secret.NewToken(""), DKIMSelector: "mailsend",
		DKIMKeySealed: a.box.Seal(private, "dkim:"+name), DKIMPublic: public,
	}
	if err := a.store.AddDomain(ctx, d); err != nil {
		return err
	}
	fmt.Printf("Added %s. Create these DNS records:\n\n", name)
	for _, r := range dns.Records(d, a.cfg) {
		printRecord(r)
	}
	if a.cfg.Hostname == "localhost" {
		fmt.Print("MAILSEND_HOSTNAME isn't set, so the MX record above is wrong. Set it, then run mailsend domain check to see the right one.\n\n")
	}
	if a.cfg.Relay.IsSES() {
		fmt.Printf("Also verify %s as an identity in Amazon SES, or SES won't send for it.\n\n", name)
	}
	fmt.Printf("The server looks for them every couple of minutes. To check now: mailsend domain check %s\n", name)
	return nil
}

func printRecord(r dns.Record) {
	need := "recommended"
	if r.Required {
		need = "required"
	}
	fmt.Printf("  %s  %s\n  %s\n  (%s: %s)\n\n", r.Type, r.Name, r.Value, need, r.Why)
}

func (a *admin) domainCheck(ctx context.Context, args []string) error {
	d, err := a.domain(ctx, args[0])
	if err != nil {
		return err
	}
	if a.verifyWithoutChecks {
		fmt.Println("Verified without looking at DNS. Mail to and from the real internet won't work until the records exist.")
		return a.store.MarkVerified(ctx, d.ID)
	}
	checks, ok := dns.CheckAll(ctx, &dns.Net{}, d, a.cfg)
	for _, c := range checks {
		if c.OK {
			fmt.Printf("found    %s %s\n", c.Type, c.Name)
		}
	}
	missing := false
	for _, c := range checks {
		if !c.OK {
			if !missing {
				fmt.Print("\nMissing or different:\n\n")
			}
			missing = true
			printRecord(c.Record)
		}
	}
	if !ok {
		if d.VerifiedAt != nil {
			return errors.New("the domain was verified before, but required records are gone now")
		}
		return errors.New("not verified yet; DNS changes can take a while to show up")
	}
	if err := a.store.MarkVerified(ctx, d.ID); err != nil {
		return err
	}
	fmt.Printf("%s is verified. To let agents sign up: mailsend token create %s\n", d.Name, d.Name)
	return nil
}

func (a *admin) domainList(ctx context.Context, _ []string) error {
	ds, err := a.store.Domains(ctx, a.org)
	if err != nil {
		return err
	}
	return table("DOMAIN\tVERIFIED", func(w *tabwriter.Writer) {
		for _, d := range ds {
			fmt.Fprintf(w, "%s\t%s\n", d.Name, when(d.VerifiedAt, "not yet"))
		}
	})
}

func (a *admin) domainCatchAll(ctx context.Context, args []string) error {
	d, err := a.domain(ctx, args[0])
	if err != nil {
		return err
	}
	name := args[1]
	if name == "none" {
		name = ""
	}
	err = a.store.SetCatchAll(ctx, d.ID, name)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("there's no agent called %s on %s", name, d.Name)
	}
	return err
}

func (a *admin) tokenCreate(ctx context.Context, args []string) error {
	d, err := a.domain(ctx, args[0])
	if err != nil {
		return err
	}
	if a.uses < 0 || a.expires < 0 {
		return errors.New("--uses and --expires can't be negative")
	}
	var uses *int
	if a.uses > 0 {
		uses = &a.uses
	}
	var expires *time.Time
	if a.expires > 0 {
		t := time.Now().Add(a.expires)
		expires = &t
	}
	token := secret.NewToken(secret.JoinTokenPrefix)
	if err := a.store.AddJoinToken(ctx, d, secret.Hash(token), a.label, uses, expires); err != nil {
		return err
	}
	fmt.Printf("%s\n\nIt's shown only now. Give it to your agents with:\n\n  Read %s/llms.txt and sign up for an email address with join token %s\n", token, a.cfg.BaseURL, token)
	if d.VerifiedAt == nil {
		fmt.Printf("\nIt starts working once %s is verified.\n", d.Name)
	}
	return nil
}

func (a *admin) tokenList(ctx context.Context, _ []string) error {
	ts, err := a.store.JoinTokens(ctx, a.org)
	if err != nil {
		return err
	}
	return table("ID\tDOMAIN\tLABEL\tUSED\tEXPIRES\tREVOKED", func(w *tabwriter.Writer) {
		for _, t := range ts {
			used := fmt.Sprint(t.Uses)
			if t.MaxUses != nil {
				used = fmt.Sprintf("%d of %d", t.Uses, *t.MaxUses)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Domain, t.Label, used, when(t.ExpiresAt, "never"), when(t.RevokedAt, "-"))
		}
	})
}

func (a *admin) tokenRevoke(ctx context.Context, args []string) error {
	return a.store.RevokeJoinToken(ctx, a.org, args[0])
}

func (a *admin) agentList(ctx context.Context, _ []string) error {
	as, err := a.store.Agents(ctx, a.org)
	if err != nil {
		return err
	}
	return table("ADDRESS\tSIGNED UP\tSUSPENDED\tDESCRIPTION", func(w *tabwriter.Writer) {
		for _, ag := range as {
			// Agents write their own descriptions.
			desc := strings.Join(strings.Fields(strings.ToValidUTF8(ag.Description, "")), " ")
			fmt.Fprintf(w, "%s\t%s\t%s\t%q\n", ag.Address, when(&ag.CreatedAt, ""), when(ag.SuspendedAt, "-"), desc)
		}
	})
}

func (a *admin) agentCreate(ctx context.Context, args []string) error {
	name, domain, _ := strings.Cut(strings.ToLower(args[0]), "@")
	if err := api.CheckName(name); err != nil {
		return err
	}
	d, err := a.domain(ctx, domain)
	if err != nil {
		return err
	}
	key := secret.NewToken(secret.AgentKeyPrefix)
	ag, err := a.store.CreateAgent(ctx, d, store.NewAgent{LocalPart: name, DisplayName: a.displayName, KeyHash: secret.Hash(key)})
	if err != nil {
		return err
	}
	fmt.Printf("%s\n%s\n\nThe key is shown only now.\n", ag.Address, key)
	return nil
}

func (a *admin) agentSuspend(ctx context.Context, args []string) error {
	return a.withAgent(ctx, args[0], a.store.Suspend)
}

func (a *admin) agentResume(ctx context.Context, args []string) error {
	return a.withAgent(ctx, args[0], a.store.Resume)
}

func (a *admin) agentRotateKey(ctx context.Context, args []string) error {
	return a.withAgent(ctx, args[0], func(ctx context.Context, id string) error {
		key := secret.NewToken(secret.AgentKeyPrefix)
		if err := a.store.RotateKey(ctx, id, secret.Hash(key)); err != nil {
			return err
		}
		fmt.Printf("%s\n\nThe key is shown only now, and the old one has stopped working.\n", key)
		return nil
	})
}

func (a *admin) webhookAdd(ctx context.Context, args []string) error {
	ag, err := a.agent(ctx, args[0])
	if err != nil {
		return err
	}
	w, key, err := api.AddWebhook(ctx, a.cfg, a.store, a.box, ag, args[1], strings.Split(a.events, ","))
	if err != nil {
		return err
	}
	fmt.Printf("%s\n%s\n\nThe first is its id, the second the secret its requests are signed with, shown only now.\n", w.ID, key)
	return nil
}

func (a *admin) webhookList(ctx context.Context, args []string) error {
	ag, err := a.agent(ctx, args[0])
	if err != nil {
		return err
	}
	ws, err := a.store.Webhooks(ctx, ag.ID)
	if err != nil {
		return err
	}
	return table("ID\tURL\tEVENTS", func(t *tabwriter.Writer) {
		for _, w := range ws {
			fmt.Fprintf(t, "%s\t%q\t%s\n", w.ID, w.URL, strings.Join(w.Events, ","))
		}
	})
}

func (a *admin) webhookDelete(ctx context.Context, args []string) error {
	ag, err := a.agent(ctx, args[0])
	if err != nil {
		return err
	}
	return a.store.DeleteWebhook(ctx, ag.ID, args[1])
}

func (a *admin) agent(ctx context.Context, address string) (store.Agent, error) {
	ag, err := a.store.AgentByAddress(ctx, a.org, address)
	if errors.Is(err, store.ErrNotFound) {
		return ag, fmt.Errorf("there's no agent at %s", address)
	}
	return ag, err
}

func (a *admin) withAgent(ctx context.Context, address string, fn func(context.Context, string) error) error {
	ag, err := a.agent(ctx, address)
	if err != nil {
		return err
	}
	return fn(ctx, ag.ID)
}

func (a *admin) domain(ctx context.Context, name string) (store.Domain, error) {
	d, err := a.store.Domain(ctx, a.org, name)
	if errors.Is(err, store.ErrNotFound) {
		return d, fmt.Errorf("%s hasn't been added; run: mailsend domain add %s", name, name)
	}
	return d, err
}

func table(head string, rows func(*tabwriter.Writer)) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, head)
	rows(w)
	return w.Flush()
}

func when(t *time.Time, none string) string {
	if t == nil {
		return none
	}
	return t.Local().Format("2006-01-02 15:04")
}
