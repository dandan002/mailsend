package inbound

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"blitiri.com.ar/go/spf"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-msgauth/dmarc"
	"golang.org/x/net/publicsuffix"

	"github.com/dandan002/mailsend/internal/store"
)

// ownKeys answers for the signing keys of domains here from the database, so agents on this server can verify each
// other's mail whatever DNS says, or without any.
type ownKeys struct {
	spf.DNSResolver
	store *store.Store
}

func (o ownKeys) LookupTXT(ctx context.Context, name string) ([]string, error) {
	if selector, domain, ok := strings.Cut(strings.TrimSuffix(name, "."), "._domainkey."); ok {
		if key, err := o.store.DKIMPublic(ctx, selector, domain); err == nil {
			return []string{"v=DKIM1; k=rsa; p=" + key}, nil
		}
	}
	return o.DNSResolver.LookupTXT(ctx, name)
}

type verdict struct {
	store.Auth
	// refuse is set when the From domain asks for mail like this to be turned away; unsure when DNS trouble means it
	// might yet pass.
	refuse, unsure bool
}

// authenticate checks whether mail really comes from the domain in its From header.
func authenticate(ctx context.Context, r spf.DNSResolver, raw []byte, ip net.IP, helo, mailFrom, fromAddr string) verdict {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	txt := func(name string) ([]string, error) { return r.LookupTXT(ctx, name) }
	from := domainOf(fromAddr)
	var v verdict
	temp := false

	spfDomain := domainOf(mailFrom)
	if spfDomain == "" {
		spfDomain = strings.ToLower(helo)
	}
	v.SPF = string(spf.None)
	// Behind some proxies and Docker setups every sender seems to be a private address. SPF can't be checked then, and
	// refusing mail for it would turn away real senders: it's only marked.
	known := ip != nil && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
	if known {
		res, _ := spf.CheckHostWithSender(ip, helo, mailFrom, spf.WithContext(ctx), spf.WithResolver(r))
		v.SPF = string(res)
		temp = temp || res == spf.TempError
	}

	v.DKIM = "none"
	var signers []string
	sigs, _ := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{LookupTXT: txt, MaxVerifications: 10})
	for _, s := range sigs {
		switch {
		case s.Err == nil:
			v.DKIM = "pass"
			signers = append(signers, strings.ToLower(s.Domain))
		case v.DKIM != "pass":
			v.DKIM = "fail"
			temp = temp || dkim.IsTempFail(s.Err)
		}
	}

	policy, policyAt, err := dmarcPolicy(from, txt)
	temp = temp || dmarc.IsTempFail(err)
	strictSPF := policy != nil && policy.SPFAlignment == dmarc.AlignmentStrict
	strictDKIM := policy != nil && policy.DKIMAlignment == dmarc.AlignmentStrict
	pass := v.SPF == string(spf.Pass) && aligned(spfDomain, from, strictSPF)
	for _, d := range signers {
		pass = pass || aligned(d, from, strictDKIM)
	}
	v.SenderVerified = pass
	switch {
	case policy == nil:
		v.DMARC = "none"
	case pass:
		v.DMARC = "pass"
	default:
		v.DMARC = "fail"
		p := policy.Policy
		if policyAt != from && policy.SubdomainPolicy != "" {
			p = policy.SubdomainPolicy
		}
		v.refuse = known && p == dmarc.PolicyReject
		v.unsure = temp
	}
	return v
}

// dmarcPolicy finds the policy for a domain: its own, else its organisation's.
func dmarcPolicy(domain string, txt func(string) ([]string, error)) (*dmarc.Record, string, error) {
	if domain == "" {
		return nil, "", nil
	}
	opts := &dmarc.LookupOptions{LookupTXT: txt}
	rec, err := dmarc.LookupWithOptions(domain, opts)
	if err == nil {
		return rec, domain, nil
	}
	org := orgDomain(domain)
	if org == domain || !errors.Is(err, dmarc.ErrNoPolicy) {
		return nil, "", err
	}
	if rec, err = dmarc.LookupWithOptions(org, opts); err != nil {
		return nil, "", err
	}
	return rec, org, nil
}

func aligned(d, from string, strict bool) bool {
	if d == "" || from == "" {
		return false
	}
	return d == from || (!strict && orgDomain(d) == orgDomain(from))
}

// orgDomain is the registered domain: mail.acme.co.uk -> acme.co.uk
func orgDomain(d string) string {
	if o, err := publicsuffix.EffectiveTLDPlusOne(d); err == nil {
		return o
	}
	return d
}

func domainOf(addr string) string {
	return strings.ToLower(addr[strings.LastIndex(addr, "@")+1:])
}
