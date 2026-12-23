package dashboard

import (
	"html/template"
	"testing"
	"time"
)

func TestExplain(t *testing.T) {
	for stored, want := range map[string]refusal{
		"bo@x.example: SMTP error 550: mailbox unavailable":                              {To: "bo@x.example", Short: "Mailbox doesn't exist", Text: "This mailbox doesn't exist or can't get mail. Check the address."},
		"bo@x.example: SMTP error 554: Message rejected: Email address is not verified.": {To: "bo@x.example", Short: "Not verified at the sending service", Text: "The sending service hasn't verified this address or its domain. Verify it there, then send again."},
		"bo@x.example: SMTP error 550: 5.7.1 go away":                                    {To: "bo@x.example", Short: "go away", Text: "The sending service refused it."},
		"bo@x.example: gave up: SMTP error 451: 4.3.0 try later":                         {To: "bo@x.example", Short: "Gave up after several tries", Text: "The sending service couldn't take it after several tries."},
		"dialing the relay: connection refused":                                          {Short: "dialing the relay: connection refused", Text: "The sending service refused it."},
		"":                                                                               {Text: "The sending service refused it."},
	} {
		got := explain(stored)
		if got.To != want.To || got.Short != want.Short || got.Text != want.Text {
			t.Errorf("%q: got %+v", stored, got)
		}
	}
}

func TestWrap(t *testing.T) {
	wrap := (&Dashboard{}).funcs(time.UTC)["wrap"].(func(string) template.HTML)
	for in, want := range map[string]string{
		"bot@agents.example.com":  "bot<wbr>@agents.example.com",
		"app.example.com/hooks/a": "app.example.com/<wbr>hooks/<wbr>a",
		`<script>"@x</script>&'`:  "&lt;script&gt;&#34;<wbr>@x&lt;/<wbr>script&gt;&amp;&#39;",
	} {
		if got := string(wrap(in)); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
