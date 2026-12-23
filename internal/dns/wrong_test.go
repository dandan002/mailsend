package dns

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/store"
)

type failing struct{ err error }

func (f failing) LookupTXT(context.Context, string) ([]string, error)     { return nil, f.err }
func (f failing) LookupMXHosts(context.Context, string) ([]string, error) { return nil, f.err }

// Not hearing back isn't the same as hearing there's nothing: a bad connection mustn't make every domain look broken.
func TestSilenceIsntMissing(t *testing.T) {
	for _, c := range []struct {
		err   error
		known bool
	}{
		{nil, true},
		{&net.DNSError{IsNotFound: true}, true},
		{&net.DNSError{IsTimeout: true}, false},
		{errors.New("network is unreachable"), false},
	} {
		checks, verified := CheckAll(context.Background(), failing{c.err}, store.Domain{Name: "a.example", DKIMSelector: "s"}, "mail.a.example", config.Relay{})
		if n, known := Wrong(checks); known != c.known || n != len(checks) || verified {
			t.Errorf("%v: %d wrong, known %v, verified %v", c.err, n, known, verified)
		}
	}
}
