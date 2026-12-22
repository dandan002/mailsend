// Package dns says which records a domain needs and checks they're there.
package dns

import (
	"context"
	"strings"
	"time"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/store"
)

type Record struct {
	Type, Name, Value string
	// Required records must be found before the domain counts as verified.
	Required bool
	Why      string
}

type Check struct {
	Record
	OK bool
}

// Resolver is the part of net.Resolver used here.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

type MXResolver interface {
	Resolver
	LookupMXHosts(ctx context.Context, name string) ([]string, error)
}

func Records(d store.Domain, cfg config.Config) []Record {
	return []Record{
		{"TXT", "_mailsend." + d.Name, "mailsend-verify=" + d.VerifyToken, true, "proves the domain is yours"},
		{"TXT", d.DKIMSelector + "._domainkey." + d.Name, "v=DKIM1; k=rsa; p=" + d.DKIMPublic, true, "signs outgoing mail"},
		{"MX", d.Name, "10 " + cfg.Hostname, false, "receives mail here; without it agents can only send"},
		{"TXT", d.Name, cfg.Relay.SPFRecord(), false, "lets the relay send for the domain; if you have an SPF record already, add to it instead"},
		{"TXT", "_dmarc." + d.Name, "v=DMARC1; p=none", false, "what others do with mail that fails the checks; tighten it once mail flows"},
	}
}

// CheckAll looks every record up. The domain is verified when all the required ones are there.
func CheckAll(ctx context.Context, r MXResolver, d store.Domain, cfg config.Config) (checks []Check, verified bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	verified = true
	for _, rec := range Records(d, cfg) {
		ok := false
		if rec.Type == "MX" {
			hosts, _ := r.LookupMXHosts(ctx, rec.Name)
			for _, h := range hosts {
				ok = ok || strings.EqualFold(strings.TrimSuffix(h, "."), cfg.Hostname)
			}
		} else {
			txts, _ := r.LookupTXT(ctx, rec.Name)
			for _, t := range txts {
				ok = ok || matches(rec, t)
			}
		}
		if rec.Required && !ok {
			verified = false
		}
		checks = append(checks, Check{rec, ok})
	}
	return checks, verified
}

func matches(rec Record, found string) bool {
	f, want := squash(found), squash(rec.Value)
	if f == want {
		return true
	}
	switch {
	case strings.HasPrefix(want, "v=DKIM1"):
		return tag(f, "p") != "" && tag(f, "p") == tag(want, "p")
	case strings.HasPrefix(want, "v=DMARC1"):
		// Any policy the owner chose is fine.
		return strings.HasPrefix(f, "v=DMARC1")
	case strings.HasPrefix(rec.Value, "v=spf1"):
		// Theirs may allow more senders, but must allow ours.
		have := strings.Fields(found)
		if len(have) == 0 || have[0] != "v=spf1" {
			return false
		}
		for _, w := range strings.Fields(rec.Value)[1:] {
			if strings.HasSuffix(w, "all") {
				continue
			}
			in := false
			for _, h := range have {
				in = in || strings.EqualFold(h, w)
			}
			if !in {
				return false
			}
		}
		return true
	}
	return false
}

func tag(record, name string) string {
	for _, t := range strings.Split(record, ";") {
		if v, ok := strings.CutPrefix(t, name+"="); ok {
			return v
		}
	}
	return ""
}

func squash(s string) string { return strings.Join(strings.Fields(s), "") }
