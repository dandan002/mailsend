package dashboard

import (
	"regexp"
	"strings"
)

// refusal is why an email didn't go, as its reader needs it.
type refusal struct {
	To    string // who it was for, or empty for everyone
	Text  string // what it means and what to do
	Short string // the reason in a few words, for a list
	Raw   string // the sending service's own words
}

var smtpCode = regexp.MustCompile(`^(SMTP error \d{3}: )?(\d\.\d+\.\d+ )?`)

// explain reads a reason as it's stored: the address, then what the sending service said about it.
func explain(stored string) refusal {
	to, raw, ok := strings.Cut(stored, ": ")
	if !ok || !strings.Contains(to, "@") {
		to, raw = "", stored
	}
	r := refusal{To: to, Raw: raw, Text: "The sending service refused it."}
	said, gaveUp := strings.CutPrefix(raw, "gave up: ")
	r.Short = strings.TrimSpace(smtpCode.ReplaceAllString(said, ""))
	if r.Short == "" {
		r.Short = said
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(strings.ToLower(said), w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("not verified"):
		r.Short, r.Text = "Not verified at the sending service", "The sending service hasn't verified this address or its domain. Verify it there, then send again."
	case has("signing in to the relay"):
		r.Short, r.Text = "Login refused", "The sending service refused the login. Check it in Sending."
	case has("mailbox unavailable", "user unknown", "unknown user", "no such user", "does not exist", "5.1.1"):
		r.Short, r.Text = "Mailbox doesn't exist", "This mailbox doesn't exist or can't get mail. Check the address."
	case has("too large", "5.3.4", "size limit"):
		r.Short, r.Text = "Too large", "The email is too large for the sending service."
	case gaveUp:
		r.Short, r.Text = "Gave up after several tries", "The sending service couldn't take it after several tries."
	}
	return r
}
