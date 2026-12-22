package inbound

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/dandan002/mailsend/internal/message"
)

type records map[string]string

func (r records) LookupTXT(_ context.Context, name string) ([]string, error) {
	v, ok := r[strings.TrimSuffix(name, ".")]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	if v == "broken" {
		return nil, &net.DNSError{Err: "server misbehaving", Name: name, IsTemporary: true}
	}
	return []string{v}, nil
}
func (records) LookupMX(context.Context, string) ([]*net.MX, error)        { return nil, nil }
func (records) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) { return nil, nil }
func (records) LookupAddr(context.Context, string) ([]string, error)       { return nil, nil }

func TestAuthenticate(t *testing.T) {
	private, public, err := message.NewDKIMKey()
	if err != nil {
		t.Fatal(err)
	}
	dns := records{
		"bank.example":              "v=spf1 ip4:203.0.113.5 -all",
		"mail.bank.example":         "v=spf1 ip4:203.0.113.5 -all",
		"_dmarc.bank.example":       "v=DMARC1; p=reject",
		"strict.example":            "v=spf1 -all",
		"_dmarc.strict.example":     "v=DMARC1; p=reject; adkim=s; aspf=s",
		"mail.strict.example":       "v=spf1 ip4:203.0.113.5 -all",
		"_dmarc.lax.example":        "v=DMARC1; p=none",
		"evil.example":              "v=spf1 ip4:198.51.100.9 -all",
		"s._domainkey.bank.example": "v=DKIM1; k=rsa; p=" + public,
		"s._domainkey.evil.example": "v=DKIM1; k=rsa; p=" + public,
		"broken.example":            "broken",
		"_dmarc.broken.example":     "v=DMARC1; p=reject",
	}
	theirs, stranger, local := "203.0.113.5", "198.51.100.9", "172.17.0.1"
	for name, c := range map[string]struct {
		ip, mailFrom, from, signedBy string
		verified, refuse, unsure     bool
		dmarc                        string
	}{
		"by its own server":            {theirs, "a@bank.example", "a@bank.example", "", true, false, false, "pass"},
		"from a subdomain's":           {theirs, "a@mail.bank.example", "a@bank.example", "", true, false, false, "pass"},
		"forwarded, signature intact":  {stranger, "x@evil.example", "a@bank.example", "bank.example", true, false, false, "pass"},
		"forged":                       {stranger, "a@bank.example", "a@bank.example", "", false, true, false, "fail"},
		"forged by someone signed":     {stranger, "x@evil.example", "a@bank.example", "evil.example", false, true, false, "fail"},
		"forged subdomain":             {stranger, "x@evil.example", "a@pay.bank.example", "", false, true, false, "fail"},
		"strict wants the exact name":  {theirs, "a@mail.strict.example", "a@strict.example", "", false, true, false, "fail"},
		"policy only watches":          {stranger, "x@evil.example", "a@lax.example", "", false, false, false, "fail"},
		"no policy":                    {stranger, "x@evil.example", "a@quiet.example", "", false, false, false, "none"},
		"forged, but sender is hidden": {local, "a@bank.example", "a@bank.example", "", false, false, false, "fail"},
		"their DNS is down":            {theirs, "a@broken.example", "a@broken.example", "", false, true, true, "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte("From: " + c.from + "\r\nSubject: x\r\n\r\nhi\r\n")
			if c.signedBy != "" {
				var err error
				if raw, err = message.Sign(raw, private, c.signedBy, "s"); err != nil {
					t.Fatal(err)
				}
			}
			v := authenticate(context.Background(), dns, raw, net.ParseIP(c.ip), "helo.example", c.mailFrom, c.from)
			if v.SenderVerified != c.verified || v.refuse != c.refuse || v.unsure != c.unsure || v.DMARC != c.dmarc {
				t.Errorf("got %+v", v)
			}
		})
	}
}
