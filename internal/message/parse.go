// Package message reads and writes email.
package message

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"net/mail"
	"regexp"
	"strings"
	"time"

	gomessage "github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
)

const (
	maxParts = 500
	// Bodies past this are cut in the parsed text; the raw source keeps everything.
	maxBody = 1 << 20
)

type Address struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

type Attachment struct {
	Filename    string
	ContentType string
	ContentID   string
	Inline      bool
	Data        []byte
}

// Parsed is an email with everything an agent needs pulled out of it.
type Parsed struct {
	MessageID   string
	InReplyTo   []string
	References  []string
	From        Address
	FromCount   int
	ReplyTo     []string
	To, Cc      []string
	Subject     string
	Date        time.Time
	Text, HTML  string
	NewText     string
	Automated   bool
	Attachments []Attachment
	Dedupe      []byte
}

// Parse reads an email. It does its best with malformed mail rather than failing: whatever can't be read is left out,
// and the caller keeps the raw source. envelopeFrom is the SMTP return path, empty for bounces.
func Parse(raw []byte, envelopeFrom string) Parsed {
	var p Parsed
	ent, err := gomessage.Read(bytes.NewReader(raw))
	if ent == nil || (err != nil && !tolerable(err)) {
		p.Text = clean(truncate(string(raw)))
		p.NewText = p.Text
		p.From = Address{Address: strings.ToLower(clean(envelopeFrom))}
		p.Automated = envelopeFrom == ""
		p.Dedupe = dedupe(string(raw))
		return p
	}
	h := gomail.Header{Header: ent.Header}
	p.MessageID = firstID(h.Get("Message-Id"))
	p.InReplyTo = ids(h.Get("In-Reply-To"))
	p.References = ids(h.Get("References"))
	from := addressList(h, "From")
	p.FromCount = len(from)
	if len(from) > 0 {
		p.From = from[0]
	} else {
		p.From = Address{Address: strings.ToLower(clean(envelopeFrom))}
	}
	p.ReplyTo = bare(addressList(h, "Reply-To"))
	p.To = bare(addressList(h, "To"))
	p.Cc = bare(addressList(h, "Cc"))
	p.Subject = oneLine(headerText(h, "Subject"))
	p.Date, _ = h.Date()

	// Hashed before the walk, which reads the body.
	p.Dedupe = dedupe(h.Get("Message-Id"), h.Get("From"), h.Get("Date"), h.Get("Subject"), string(bodyOf(raw)))
	walk(&p, gomail.NewReader(ent))

	if strings.TrimSpace(p.Text) == "" && p.HTML != "" {
		p.Text = HTMLToText(p.HTML)
	}
	p.NewText = NewText(p.Text)
	if ct, _, _ := h.ContentType(); ct == "multipart/report" && len(p.InReplyTo) == 0 {
		p.InReplyTo = returned(p.Attachments)
	}
	p.Automated = automated(h, p.From.Address, envelopeFrom)
	return p
}

func walk(p *Parsed, r *gomail.Reader) {
	for range maxParts {
		part, err := r.NextPart()
		if part == nil || (err != nil && !tolerable(err)) {
			return
		}
		switch h := part.Header.(type) {
		case *gomail.InlineHeader:
			ct, params, _ := h.ContentType()
			// An unreadable tail is dropped, not the part.
			data, _ := io.ReadAll(part.Body)
			switch {
			case ct == "text/plain" || ct == "":
				if p.Text != "" {
					p.Text += "\n"
				}
				p.Text = truncate(p.Text + clean(string(data)))
			case ct == "text/html":
				p.HTML = truncate(p.HTML + clean(string(data)))
			default:
				name := params["name"]
				if _, disp, _ := h.ContentDisposition(); disp["filename"] != "" {
					name = disp["filename"]
				}
				p.Attachments = append(p.Attachments, Attachment{
					Filename: filename(name, len(p.Attachments)), ContentType: clean(ct),
					ContentID: contentID(h.Get("Content-Id")), Inline: true, Data: data,
				})
			}
		case *gomail.AttachmentHeader:
			ct, _, _ := h.ContentType()
			name, _ := h.Filename()
			data, _ := io.ReadAll(part.Body)
			if ct == "" {
				ct = "application/octet-stream"
			}
			p.Attachments = append(p.Attachments, Attachment{
				Filename: filename(name, len(p.Attachments)), ContentType: clean(ct),
				ContentID: contentID(h.Get("Content-Id")), Data: data,
			})
		}
	}
}

// returned is the id of the email a bounce is about, from the copy bounces carry. They seldom name it any other way.
func returned(parts []Attachment) []string {
	for _, a := range parts {
		if a.ContentType != "message/rfc822" && a.ContentType != "text/rfc822-headers" {
			continue
		}
		// The copy may be only headers, with no blank line after them.
		if m, err := mail.ReadMessage(io.MultiReader(bytes.NewReader(a.Data), strings.NewReader("\r\n\r\n"))); err == nil {
			if id := firstID(m.Header.Get("Message-Id")); id != "" {
				return []string{id}
			}
		}
	}
	return []string{}
}

func tolerable(err error) bool {
	return gomessage.IsUnknownCharset(err) || gomessage.IsUnknownEncoding(err)
}

func automated(h gomail.Header, from, envelopeFrom string) bool {
	if v := strings.ToLower(strings.TrimSpace(h.Get("Auto-Submitted"))); v != "" && v != "no" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("Precedence"))) {
	case "bulk", "list", "junk", "auto_reply":
		return true
	}
	for _, k := range []string{"List-Id", "List-Unsubscribe", "X-Autoreply", "X-Autorespond"} {
		if h.Has(k) {
			return true
		}
	}
	if ct, _, _ := h.ContentType(); ct == "multipart/report" {
		return true
	}
	local, _, _ := strings.Cut(from, "@")
	switch strings.NewReplacer("-", "", "_", "", ".", "").Replace(local) {
	case "mailerdaemon", "postmaster", "noreply", "donotreply":
		return true
	}
	// Bounces and automatic replies have an empty return path.
	return envelopeFrom == ""
}

func addressList(h gomail.Header, key string) []Address {
	list, err := h.AddressList(key)
	var out []Address
	if err != nil {
		// One bad address shouldn't lose the rest.
		for _, s := range strings.Split(h.Get(key), ",") {
			if a, err := mail.ParseAddress(strings.TrimSpace(s)); err == nil {
				list = append(list, &gomail.Address{Name: a.Name, Address: a.Address})
			}
		}
	}
	for _, a := range list {
		out = append(out, Address{Name: oneLine(clean(a.Name)), Address: strings.ToLower(clean(a.Address))})
	}
	return out
}

func bare(list []Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, a.Address)
	}
	return out
}

func headerText(h gomail.Header, key string) string {
	v, err := h.Text(key)
	if err != nil {
		v = h.Get(key)
	}
	return clean(v)
}

// Headers are an email's headers, decoded, by lowercase name. raw may be cut short after them.
func Headers(raw []byte) map[string][]string {
	out := map[string][]string{}
	ent, _ := gomessage.Read(bytes.NewReader(raw))
	if ent == nil {
		return out
	}
	for f := ent.Header.Fields(); f.Next(); {
		v, err := f.Text()
		if err != nil {
			v = f.Value()
		}
		k := strings.ToLower(clean(f.Key()))
		out[k] = append(out[k], oneLine(clean(v)))
	}
	return out
}

// Names are what the people on an email are called in it, by address.
func Names(raw []byte) map[string]string {
	out := map[string]string{}
	ent, _ := gomessage.Read(bytes.NewReader(raw))
	if ent == nil {
		return out
	}
	h := gomail.Header{Header: ent.Header}
	for _, key := range []string{"From", "Reply-To", "To", "Cc"} {
		for _, a := range addressList(h, key) {
			if a.Name != "" && out[a.Address] == "" {
				out[a.Address] = a.Name
			}
		}
	}
	return out
}

// IsID is whether a string is one Message-ID, brackets and all.
func IsID(s string) bool { return idPattern.FindString(s) == s && s != "" && len(s) <= 900 }

var idPattern = regexp.MustCompile(`<[^<>\s]+>`)

func ids(v string) []string {
	found := idPattern.FindAllString(clean(v), 100)
	if found == nil {
		return []string{}
	}
	return found
}

func firstID(v string) string {
	if l := ids(v); len(l) > 0 {
		return l[0]
	}
	return ""
}

func contentID(v string) string { return strings.Trim(clean(strings.TrimSpace(v)), "<>") }

func filename(name string, idx int) string {
	name = oneLine(clean(name))
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if name == "" || name == "." || name == ".." {
		return "attachment-" + string(rune('1'+idx%9))
	}
	if r := []rune(name); len(r) > 200 {
		name = string(r[len(r)-200:])
	}
	return name
}

// clean makes a string safe for Postgres, which refuses NUL bytes and invalid UTF-8.
func clean(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func truncate(s string) string {
	if len(s) <= maxBody {
		return s
	}
	return strings.ToValidUTF8(s[:maxBody], "")
}

func bodyOf(raw []byte) []byte {
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		return raw[i:]
	}
	if i := bytes.Index(raw, []byte("\n\n")); i >= 0 {
		return raw[i:]
	}
	return raw
}

// dedupe identifies an email across redeliveries, whose trace headers differ. Message-ID alone isn't enough: some
// senders reuse them, and real mail would be lost.
func dedupe(parts ...string) []byte {
	h := sha256.New()
	for _, p := range parts {
		s := sha256.Sum256([]byte(p))
		h.Write(s[:])
	}
	return h.Sum(nil)
}

var errNoAttachment = errors.New("no such attachment")

// AttachmentAt reads one attachment back out of a message's raw source.
func AttachmentAt(raw []byte, idx int) (Attachment, error) {
	p := Parse(raw, "")
	if idx < 0 || idx >= len(p.Attachments) {
		return Attachment{}, errNoAttachment
	}
	return p.Attachments[idx], nil
}
