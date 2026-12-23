package dashboard

import (
	"regexp"
	"testing"

	"github.com/dandan002/mailsend/internal/config"
)

// Files are cached for good, so what the styles ask for has to change address when it changes.
func TestStylesNameVersions(t *testing.T) {
	d := New(config.Config{}, "", nil, nil, nil, nil, nil, nil, nil)
	for _, m := range regexp.MustCompile(`url\(([a-z]+\.woff2)([^)]*)\)`).FindAllStringSubmatch(string(d.assets["app.css"].data), -1) {
		if want := "?v=" + d.assets[m[1]].hash; m[2] != want {
			t.Errorf("%s is asked for with %q, not %q", m[1], m[2], want)
		}
	}
}
