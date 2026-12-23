package cli

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/width"
)

// hidden is whether a character could change what a terminal shows rather than be shown: escape codes, and marks that
// turn the direction of writing around.
func hidden(r rune) bool {
	return unicode.IsControl(r) || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r == 0x200e || r == 0x200f || r == 0x2028 || r == 0x2029
}

// safe is text from a stranger, fit for a terminal.
func safe(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if hidden(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

// line is safe text on one line.
func line(s string) string { return strings.Join(strings.Fields(safe(s)), " ") }

// safeJSON is the same JSON with those characters written as escapes, which mean the same to whatever reads it.
func safeJSON(raw []byte) []byte {
	var out bytes.Buffer
	for _, r := range string(raw) {
		if hidden(r) && r >= 0x7f {
			fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.Bytes()
}

// columns is how wide text is in a terminal.
func columns(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		case width.LookupRune(r).Kind() == width.EastAsianWide, width.LookupRune(r).Kind() == width.EastAsianFullwidth:
			n += 2
		default:
			n++
		}
	}
	return n
}

// fit cuts text to n columns, or pads it to them.
func fit(s string, n int) string {
	if w := columns(s); w <= n {
		return s + strings.Repeat(" ", n-w)
	}
	cut, w := "", 0
	for _, r := range s {
		if w += columns(string(r)); w > n-1 {
			break
		}
		cut += string(r)
	}
	cut += "…"
	return cut + strings.Repeat(" ", max(0, n-columns(cut)))
}

func ago(t, now time.Time) string {
	switch s := now.Sub(t); {
	case s < time.Minute:
		return "now"
	case s < time.Hour:
		return fmt.Sprintf("%dm ago", int(s.Minutes()))
	case s < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(s.Hours()))
	case s < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(s.Hours()/24))
	case t.Year() == now.Year():
		return t.Local().Format("2 Jan")
	}
	return t.Local().Format("2 Jan 2006")
}

func size(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d bytes", n)
	case n < 1000000:
		return fmt.Sprintf("%d KB", (n+500)/1000)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/1e6)
}

var (
	unsafeInName = regexp.MustCompile(`[<>:"/\\|?*]+`)
	deviceName   = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)
)

// fileName is what to call a stranger's file: never a path, a hidden file, or a name that means something else to the
// system.
func fileName(name, contentType string, n int) string {
	name = strings.Trim(unsafeInName.ReplaceAllString(line(name), "_"), ". ")
	if strings.Trim(name, "_") == "" {
		name = fmt.Sprintf("file-%d", n)
		if e := extensions[contentType]; e != "" {
			name += e
		}
	}
	if deviceName.MatchString(name) {
		name = "_" + name
	}
	for ext := filepath.Ext(name); len(name) > 200; {
		if len(ext) > 20 {
			ext = ""
		}
		name = strings.ToValidUTF8(name[:200-len(ext)], "") + ext
	}
	return name
}

var extensions = map[string]string{
	"application/pdf": ".pdf", "image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "text/plain": ".txt",
	"text/html": ".html", "text/csv": ".csv", "text/calendar": ".ics", "message/rfc822": ".eml", "application/json": ".json",
}
