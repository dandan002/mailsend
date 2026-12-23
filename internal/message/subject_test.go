package message

import (
	"strings"
	"testing"
)

func TestReplySubject(t *testing.T) {
	for in, want := range map[string]string{
		"Hello":             "Re: Hello",
		"RE: Hello":         "RE: Hello",
		"":                  "Re:",
		"a\x1b[2J\r\nb\x00": "Re: a [2J  b",
		"\tRe: tabbed":      "Re: tabbed",
		"bad \xff bytes":    "Re: bad  bytes",
	} {
		if got := ReplySubject(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	for _, s := range []string{strings.Repeat("x", 899), strings.Repeat("é", 2000), "Re: " + strings.Repeat("日", 900)} {
		if got := ReplySubject(s); len(got) > MaxSubject || !strings.HasPrefix(got, "Re: ") || strings.ContainsRune(got, '\ufffd') {
			t.Errorf("got %d bytes: %.20q", len(got), got)
		}
	}
}
