package message

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
)

func TestNewText(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"plain":          {"Hello\n\nThere", "Hello\n\nThere"},
		"gmail":          {"Yes please.\n\nOn Tue, 3 Mar 2026 at 10:00, Ana <ana@x.example> wrote:\n> Want one?\n>\n> Ana", "Yes please."},
		"gmail wrapped":  {"Yes.\r\n\r\nOn Tue, 3 Mar 2026 at 10:00, Ana Long Name <ana@x.example>\r\nwrote:\r\n\r\n> Want one?", "Yes."},
		"outlook":        {"Agreed.\n\nFrom: Ana <ana@x.example>\nSent: Tuesday\nTo: Bo\nSubject: Q3\n\nThe old text", "Agreed."},
		"outlook rule":   {"Agreed.\n________________________________\nFrom: Ana <ana@x.example>\nSent: Tuesday\n\nThe old text", "Agreed."},
		"original":       {"Fine\n-----Original Message-----\nFrom: Ana", "Fine"},
		"between quotes": {"On Tue, 3 Mar 2026, Ana wrote:\n> One?\nYes to one.\n> Two?\nNo to two.", "Yes to one.\nNo to two."},
		"unmarked quote": {"Sure.\n\nOn Tue, 3 Mar 2026, Ana wrote:\nWant one?", "Sure."},
		"bare forward":   {"-----Original Message-----\nFrom: Ana\n\nLook at this", "-----Original Message-----\nFrom: Ana\n\nLook at this"},
		"not a quote":    {"On Tuesday I went out.\nFrom: here it looks fine", "On Tuesday I went out.\nFrom: here it looks fine"},
		"only quotes":    {"> hi", "> hi"},
	} {
		if got := NewText(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestHTMLToText(t *testing.T) {
	got := HTMLToText(`<html><head><style>p{}</style></head><body><p>Hi <b>Ana</b>,</p><div>See <a href="https://x.example/a">this</a>.</div><ul><li>One</li><li>Two</li></ul><script>x()</script></body></html>`)
	want := "Hi Ana,\n\nSee this (https://x.example/a).\n\n- One\n- Two"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func eml(headers, body string) []byte {
	return []byte(strings.ReplaceAll(headers+"\n\n"+body, "\n", "\r\n"))
}

func TestParse(t *testing.T) {
	p := Parse(eml(`From: =?utf-8?q?Ana_L=C3=B3pez?= <Ana@X.example>
To: Bot <bot@a.example>, "B, C" <c@a.example>
Subject: =?iso-8859-1?Q?Caf=E9?=
Message-ID: <1@x.example>
In-Reply-To: <0@x.example>
References: <a@x.example>
 <0@x.example>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=b`, `--b
Content-Type: multipart/alternative; boundary=c

--c
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

Ol=E9
--c
Content-Type: text/html

<p>Ole</p>
--c--
--b
Content-Type: application/pdf; name="x.pdf"
Content-Disposition: attachment; filename="../../x.pdf"
Content-Transfer-Encoding: base64

aGVsbG8=
--b--`), "ana@x.example")
	if p.From != (Address{"Ana López", "ana@x.example"}) || p.Subject != "Café" || p.Text != "Olé" || p.HTML != "<p>Ole</p>" {
		t.Errorf("got %+v", p)
	}
	if len(p.To) != 2 || p.To[1] != "c@a.example" || len(p.References) != 2 || p.InReplyTo[0] != "<0@x.example>" || p.MessageID != "<1@x.example>" {
		t.Errorf("got %+v", p)
	}
	if len(p.Attachments) != 1 || p.Attachments[0].Filename != "x.pdf" || string(p.Attachments[0].Data) != "hello" {
		t.Errorf("attachments: %+v", p.Attachments)
	}
	if p.Automated {
		t.Error("a person's mail was called automated")
	}
}

func TestAutomated(t *testing.T) {
	for _, h := range []string{"Auto-Submitted: auto-replied", "Precedence: bulk", "List-Id: <x>", "Content-Type: multipart/report; boundary=b"} {
		if !Parse(eml("From: a@x.example\n"+h, "hi"), "a@x.example").Automated {
			t.Errorf("%s should be automated", h)
		}
	}
	if !Parse(eml("From: a@x.example", "hi"), "").Automated || !Parse(eml("From: no-reply@x.example", "hi"), "b@x.example").Automated {
		t.Error("bounces and no-reply senders should be automated")
	}
	if Parse(eml("From: a@x.example\nAuto-Submitted: no", "hi"), "a@x.example").Automated {
		t.Error("Auto-Submitted: no is a person")
	}
}

// Addresses go out as SES would rewrite them, or its rewriting breaks the signature. The first two are what it did to
// a real email.
func TestAddressFormat(t *testing.T) {
	for want, a := range map[string]Address{
		"lantern@a.example":                        {"", "lantern@a.example"},
		"Harbor <harbor@a.example>":                {"Harbor", "harbor@a.example"},
		"Billing Bot <b@a.example>":                {"Billing Bot", "b@a.example"},
		`"Bot, the" <b@a.example>`:                 {"Bot, the", "b@a.example"},
		"=?utf-8?q?Ana_L=C3=B3pez?= <b@a.example>": {"Ana López", "b@a.example"},
	} {
		if got := formatAddress(a); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestBounce(t *testing.T) {
	// Shaped like the ones SES sends.
	bounce := func(kind, copy string) Parsed {
		return Parse(eml("From: MAILER-DAEMON@us-east-2.amazonses.com\nTo: bot@a.example\nMessage-ID: <b@us-east-2.amazonses.com>\nContent-Type: multipart/report; boundary=\"b\"; report-type=delivery-status",
			"--b\nContent-Type: text/plain\n\nAn error occurred\n--b\nContent-Type: message/delivery-status\n\nStatus: 5.1.1\n--b\nContent-Type: "+kind+"\n\n"+copy+"\n--b--"), "")
	}
	for _, p := range []Parsed{
		bounce("message/rfc822", "Message-ID: <0100-x@us-east-2.amazonses.com>\nSubject: Hi\n\nbody"),
		bounce("text/rfc822-headers", "Subject: Hi\nMessage-ID: <0100-x@us-east-2.amazonses.com>"),
	} {
		if !p.Automated || len(p.InReplyTo) != 1 || p.InReplyTo[0] != "<0100-x@us-east-2.amazonses.com>" {
			t.Errorf("got %+v", p)
		}
	}
	if p := bounce("message/rfc822", "junk"); len(p.InReplyTo) != 0 {
		t.Errorf("got %v", p.InReplyTo)
	}
}

// Whatever arrives must parse without panicking, into text Postgres will take.
func FuzzParse(f *testing.F) {
	f.Add([]byte("From: a@x.example\r\n\r\nhi\x00\xff"))
	f.Add([]byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/html; charset=nope\r\n\r\n<p>\xff\r\n--b"))
	f.Add([]byte("not an email"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, raw []byte) {
		p := Parse(raw, "a@x.example")
		for _, s := range append([]string{p.From.Address, p.From.Name, p.Subject, p.Text, p.HTML, p.NewText, p.MessageID}, append(p.To, p.References...)...) {
			if strings.Contains(s, "\x00") || s != strings.ToValidUTF8(s, "") {
				t.Fatalf("unsafe text %q", s)
			}
		}
		for _, a := range p.Attachments {
			if s := a.Filename + a.ContentType + a.ContentID; strings.Contains(s, "\x00") || s != strings.ToValidUTF8(s, "") {
				t.Fatalf("unsafe attachment %q", s)
			}
		}
	})
}

func TestComposeAndSign(t *testing.T) {
	private, public, err := NewDKIMKey()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Compose(Outgoing{
		MessageID: "<1@a.example>", From: Address{"Bot, the", "bot@a.example"}, To: []string{"ana@x.example"}, Cc: []string{"bo@x.example"},
		Subject: "Café\r\nBcc: evil@x.example", Text: "Olé\nline", HTML: "<p>Olé</p>", InReplyTo: "<0@x.example>", References: []string{"<a@x.example>", "<0@x.example>"},
		Date: time.Now(), Attachments: []Attachment{{Filename: "naïve.txt", ContentType: "text/plain", Data: []byte("data")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if raw, err = Sign(raw, private, "a.example", "mailsend"); err != nil {
		t.Fatal(err)
	}
	p := Parse(raw, "bot@a.example")
	if p.Text != "Olé\nline" && p.Text != "Olé\r\nline" || p.HTML != "<p>Olé</p>" || p.From.Name != "Bot, the" || len(p.References) != 2 || len(p.Attachments) != 1 || p.Attachments[0].Filename != "naïve.txt" || string(p.Attachments[0].Data) != "data" {
		t.Errorf("didn't survive the round trip: %+v", p)
	}
	if bytes.Contains(raw, []byte("\nBcc:")) {
		t.Error("a subject added a header")
	}
	// SES replaces these two; the signature must hold.
	raw = bytes.Replace(raw, []byte("Message-Id: <1@a.example>"), []byte("Message-Id: <2@us-west-2.amazonses.com>"), 1)
	if !bytes.Contains(raw, []byte("amazonses")) {
		t.Fatal("test didn't change the Message-ID")
	}
	v, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{LookupTXT: func(string) ([]string, error) { return []string{"v=DKIM1; k=rsa; p=" + public}, nil }})
	if err != nil || len(v) != 1 || v[0].Err != nil {
		t.Errorf("signature: %+v %v", v, err)
	}
}
