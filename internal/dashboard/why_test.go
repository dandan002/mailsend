package dashboard

import "testing"

func TestExplain(t *testing.T) {
	for stored, want := range map[string]refusal{
		"bo@x.example: SMTP error 550: mailbox unavailable":                              {To: "bo@x.example", Short: "mailbox unavailable", Text: "This mailbox doesn't exist or can't get mail. Check the address."},
		"bo@x.example: SMTP error 554: Message rejected: Email address is not verified.": {To: "bo@x.example", Short: "Message rejected: Email address is not verified.", Text: "The sending service hasn't verified this address or its domain. Verify it there, then send again."},
		"bo@x.example: SMTP error 550: 5.7.1 go away":                                    {To: "bo@x.example", Short: "go away", Text: "The sending service refused it."},
		"bo@x.example: gave up: SMTP error 451: 4.3.0 try later":                         {To: "bo@x.example", Short: "try later", Text: "The sending service couldn't take it after several tries."},
		"dialing the relay: connection refused":                                          {Short: "dialing the relay: connection refused", Text: "The sending service refused it."},
		"":                                                                               {Text: "The sending service refused it."},
	} {
		got := explain(stored)
		if got.To != want.To || got.Short != want.Short || got.Text != want.Text {
			t.Errorf("%q: got %+v", stored, got)
		}
	}
}
