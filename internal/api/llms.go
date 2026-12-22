package api

import (
	_ "embed"
	"net/http"
	"strings"
)

//go:embed llms.txt
var llms string

// instructions tell an agent how to use this server, starting from nothing.
func (a *API) instructions(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(strings.ReplaceAll(llms, "{{base}}", a.cfg.BaseURL)))
}
