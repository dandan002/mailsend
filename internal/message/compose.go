package message

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-msgauth/dkim"
)

// Outgoing is an email to write. Bcc isn't here: it belongs only in the envelope.
type Outgoing struct {
	MessageID   string
	From        Address
	To, Cc      []string
	Subject     string
	Text, HTML  string
	InReplyTo   string
	References  []string
	Date        time.Time
	Attachments []Attachment
}

// Compose writes an email's source.
func Compose(o Outgoing) ([]byte, error) {
	var h gomail.Header
	h.Set("From", formatAddress(o.From))
	for key, list := range map[string][]string{"To": o.To, "Cc": o.Cc} {
		if len(list) == 0 {
			continue
		}
		h.Set(key, strings.Join(list, ", "))
	}
	h.SetSubject(oneLine(o.Subject))
	h.SetDate(o.Date)
	h.SetMessageID(strings.Trim(o.MessageID, "<>"))
	if o.InReplyTo != "" {
		h.SetMsgIDList("In-Reply-To", []string{strings.Trim(o.InReplyTo, "<>")})
	}
	if len(o.References) > 0 {
		refs := make([]string, len(o.References))
		for i, r := range o.References {
			refs[i] = strings.Trim(r, "<>")
		}
		h.SetMsgIDList("References", refs)
	}

	var buf bytes.Buffer
	if len(o.Attachments) == 0 {
		w, err := gomail.CreateInlineWriter(&buf, h)
		if err != nil {
			return nil, err
		}
		if err := writeBodies(w, o); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	w, err := gomail.CreateWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	iw, err := w.CreateInline()
	if err != nil {
		return nil, err
	}
	if err := writeBodies(iw, o); err != nil {
		return nil, err
	}
	for i, a := range o.Attachments {
		var ah gomail.AttachmentHeader
		ah.SetContentType(a.ContentType, nil)
		ah.SetFilename(filename(a.Filename, i))
		aw, err := w.CreateAttachment(ah)
		if err != nil {
			return nil, err
		}
		if _, err := aw.Write(a.Data); err != nil {
			return nil, err
		}
		if err := aw.Close(); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var plainName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+( [A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")

// formatAddress writes an address without quotes or brackets it doesn't need. SES takes those off, and since these
// headers are signed, that would break the signature.
func formatAddress(a Address) string {
	switch {
	case a.Name == "":
		return a.Address
	case plainName.MatchString(a.Name) && !strings.Contains(a.Name, "=?"):
		return a.Name + " <" + a.Address + ">"
	}
	return (&gomail.Address{Name: a.Name, Address: a.Address}).String()
}

func writeBodies(w *gomail.InlineWriter, o Outgoing) error {
	for _, b := range []struct{ kind, body string }{{"text/plain", o.Text}, {"text/html", o.HTML}} {
		// There's always a plain part, for clients that show nothing else.
		if b.body == "" && b.kind == "text/html" {
			continue
		}
		var h gomail.InlineHeader
		h.SetContentType(b.kind, map[string]string{"charset": "utf-8"})
		h.Set("Content-Transfer-Encoding", "quoted-printable")
		pw, err := w.CreatePart(h)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(pw, b.body); err != nil {
			return err
		}
		if err := pw.Close(); err != nil {
			return err
		}
	}
	return w.Close()
}

// NewDKIMKey makes a domain's signing key: the private half as PKCS#8, the public as it goes in DNS.
func NewDKIMKey() (private []byte, public string, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, "", err
	}
	if private, err = x509.MarshalPKCS8PrivateKey(key); err != nil {
		return nil, "", err
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, "", err
	}
	return private, base64.StdEncoding.EncodeToString(pub), nil
}

// Sign adds a DKIM signature. Date and Message-ID are left out of it: SES replaces both, which would break it.
func Sign(raw, private []byte, domain, selector string) ([]byte, error) {
	key, err := x509.ParsePKCS8PrivateKey(private)
	if err != nil {
		return nil, err
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unsupported DKIM key %T", key)
	}
	var out bytes.Buffer
	err = dkim.Sign(&out, bytes.NewReader(raw), &dkim.SignOptions{
		Domain: domain, Selector: selector, Signer: signer,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
		HeaderKeys:             []string{"From", "To", "Cc", "Subject", "In-Reply-To", "References", "MIME-Version", "Content-Type"},
	})
	return out.Bytes(), err
}
