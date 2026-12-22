package dns

import (
	"context"
	"testing"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/store"
)

type fake struct {
	txt map[string][]string
	mx  []string
}

func (f fake) LookupTXT(_ context.Context, n string) ([]string, error)     { return f.txt[n], nil }
func (f fake) LookupMXHosts(_ context.Context, _ string) ([]string, error) { return f.mx, nil }

func TestCheckAll(t *testing.T) {
	d := store.Domain{Name: "a.example", VerifyToken: "tok", DKIMSelector: "mailsend", DKIMPublic: "KEY=="}
	relay := config.Relay{Host: "email-smtp.us-east-1.amazonaws.com"}
	f := fake{txt: map[string][]string{
		"_mailsend.a.example":           {"other", "mailsend-verify=tok"},
		"mailsend._domainkey.a.example": {"v=DKIM1;k=rsa;  p=KEY=="},
		"a.example":                     {"v=spf1 include:_spf.google.com include:amazonses.com -all"},
		"_dmarc.a.example":              {"v=DMARC1; p=reject"},
	}, mx: []string{"MAIL.a.example."}}
	checks, ok := CheckAll(context.Background(), f, d, "mail.a.example", relay)
	if !ok {
		t.Error("not verified")
	}
	for _, c := range checks {
		if !c.OK {
			t.Errorf("%s %s not found", c.Type, c.Name)
		}
	}

	f.txt["a.example"] = []string{"v=spf1 include:_spf.google.com -all"}
	f.mx = nil
	checks, ok = CheckAll(context.Background(), f, d, "mail.a.example", relay)
	if !ok || checks[2].OK || checks[3].OK {
		t.Errorf("MX and SPF are missing, and only advice: %+v", checks)
	}
	f.txt["_mailsend.a.example"] = []string{"mailsend-verify=someone-else"}
	if _, ok = CheckAll(context.Background(), f, d, "mail.a.example", relay); ok {
		t.Error("verified with another's token")
	}
	f.txt["_mailsend.a.example"] = []string{"mailsend-verify=tok"}
	f.txt["mailsend._domainkey.a.example"] = []string{"v=DKIM1; k=rsa; p=OLD"}
	if _, ok = CheckAll(context.Background(), f, d, "mail.a.example", relay); ok {
		t.Error("verified with the wrong key")
	}
}
