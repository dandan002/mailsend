package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The docs list the server's commands by hand, so they're checked against the real ones, as is help.
func TestDocsListCommands(t *testing.T) {
	b, err := os.ReadFile("../../internal/dashboard/templates/docs-commands.html")
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]bool{}
	for _, m := range regexp.MustCompile(`<b><code>mailsend ([a-z -]+?)(?: &lt;|</code>)`).FindAllStringSubmatch(string(b), -1) {
		said[m[1]] = true
		if _, ok := commands[m[1]]; !ok {
			t.Errorf("the docs list %q, which doesn't exist", m[1])
		}
	}
	for c := range commands {
		if !said[c] {
			t.Errorf("the docs don't list %q", c)
		}
		if !strings.Contains(usage, "mailsend "+c) {
			t.Errorf("help doesn't list %q", c)
		}
	}
}
