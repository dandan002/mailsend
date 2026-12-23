package message

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var (
	wrote       = regexp.MustCompile(`(?i)^\s*on\b.{4,250}\bwrote:\s*$`)
	original    = regexp.MustCompile(`(?i)^\s*-{2,}\s*(original|forwarded) message\s*-{2,}\s*$`)
	outlookRule = regexp.MustCompile(`^\s*_{10,}\s*$`)
	fromLine    = regexp.MustCompile(`(?i)^\s*\*?from:\*?\s*\S`)
	afterFrom   = regexp.MustCompile(`(?i)^\s*\*?(sent|date|to|subject):`)
)

// NewText is what the sender wrote, without the history quoted below it. When nothing would be left (a bare forward),
// it's the whole text.
func NewText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	start, resume := len(lines), len(lines)
	quoteOnly := false
	for i, l := range lines {
		next := ""
		if i+1 < len(lines) {
			next = lines[i+1]
		}
		if wrote.MatchString(l) {
			start, resume, quoteOnly = i, i+1, true
			break
		}
		// Clients wrap this line when it's long.
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), "on ") && wrote.MatchString(l+" "+strings.TrimSpace(next)) {
			start, resume, quoteOnly = i, i+2, true
			break
		}
		if original.MatchString(l) ||
			((outlookRule.MatchString(l) || strings.TrimSpace(l) == "") && fromLine.MatchString(next) && i+2 < len(lines) && afterFrom.MatchString(lines[i+2])) {
			start = i
			break
		}
	}
	kept := lines[:start:start]
	// After "On … wrote:", quoted lines mixed with unquoted ones are answers written between the quotes. Without any
	// ">", the history is just unmarked, and all of it goes.
	if quoteOnly && hasQuoted(lines[resume:]) {
		kept = append(kept, lines[resume:]...)
	}
	var own []string
	for _, l := range kept {
		if !strings.HasPrefix(l, ">") {
			own = append(own, l)
		}
	}
	if s := strings.TrimSpace(strings.Join(own, "\n")); s != "" {
		return s
	}
	return strings.TrimSpace(text)
}

func hasQuoted(lines []string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, ">") {
			return true
		}
	}
	return false
}

var (
	spaces     = regexp.MustCompile(`[ \t\r\n\f]+`)
	blankLines = regexp.MustCompile(`\n[ \t]*(\n[ \t]*)+`)
)

// HTMLToText is the readable text of an HTML email, with links kept.
func HTMLToText(src string) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return ""
	}
	var b strings.Builder
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n.Type == html.TextNode {
			t := spaces.ReplaceAllString(n.Data, " ")
			if s := b.String(); s == "" || strings.HasSuffix(s, "\n") || strings.HasSuffix(s, " ") {
				t = strings.TrimPrefix(t, " ")
			}
			b.WriteString(t)
			return
		}
		end := ""
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Script, atom.Style, atom.Head, atom.Title, atom.Noscript, atom.Template:
				return
			case atom.Br:
				b.WriteString("\n")
				return
			case atom.Li:
				b.WriteString("\n- ")
			case atom.P, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Blockquote, atom.Table, atom.Ul, atom.Ol:
				b.WriteString("\n\n")
				end = "\n\n"
			case atom.Div, atom.Tr:
				if !strings.HasSuffix(b.String(), "\n") {
					b.WriteString("\n")
				}
				end = "\n"
			case atom.Td, atom.Th:
				b.WriteString(" ")
			}
		}
		from := b.Len()
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			visit(c)
		}
		if n.DataAtom == atom.A {
			for _, a := range n.Attr {
				if a.Key == "href" && (strings.HasPrefix(a.Val, "http") || strings.HasPrefix(a.Val, "mailto:")) && !strings.Contains(b.String()[from:], a.Val) {
					b.WriteString(" (" + a.Val + ")")
				}
			}
		}
		b.WriteString(end)
	}
	visit(doc)
	return strings.TrimSpace(blankLines.ReplaceAllString(b.String(), "\n\n"))
}

var rePrefix = regexp.MustCompile(`(?i)^\s*re\s*:`)

// ReplySubject is the subject of a reply, without stacking "Re: Re:".
// What came may be too long or have control characters in it, and that mustn't
// keep it from being answered.
func ReplySubject(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "")))
	if !rePrefix.MatchString(s) {
		s = strings.TrimSpace("Re: " + s)
	}
	if len(s) > MaxSubject {
		s = strings.TrimSpace(strings.ToValidUTF8(s[:MaxSubject], ""))
	}
	return s
}

// MaxSubject is the longest subject an email can be sent with, in bytes.
const MaxSubject = 900
