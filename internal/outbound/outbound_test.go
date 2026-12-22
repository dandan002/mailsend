package outbound

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/store"
)

type login struct{ ok bool }

func (l *login) Reset()                               {}
func (l *login) Logout() error                        { return nil }
func (l *login) Rcpt(string, *smtp.RcptOptions) error { return nil }
func (l *login) Data(r io.Reader) error               { _, err := io.Copy(io.Discard, r); return err }
func (l *login) AuthMechanisms() []string             { return []string{"PLAIN"} }
func (l *login) Mail(string, *smtp.MailOptions) error {
	if !l.ok {
		return smtp.ErrAuthRequired
	}
	return nil
}
func (l *login) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, user, pass string) error {
		if l.ok = user == "u" && pass == "p"; !l.ok {
			return errors.New("wrong password")
		}
		return nil
	}), nil
}

func TestRelayTLSAndLogin(t *testing.T) {
	// Borrowed for its certificate.
	web := httptest.NewTLSServer(nil)
	defer web.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) { return &login{}, nil }))
	srv.TLSConfig = &tls.Config{Certificates: web.TLS.Certificates}
	go srv.Serve(l)
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(web.Certificate())
	try := func(pass string, roots *x509.CertPool) (store.Outcome, []string) {
		cfg := config.Config{Hostname: "mail.a.example", Relay: config.Relay{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: "u", Pass: pass, TLS: "starttls"}}
		s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		s.tls.RootCAs = roots
		return s.send(context.Background(), store.Job{From: "a@a.example", Rcpts: []string{"b@x.example"}, Raw: []byte("Subject: x\r\n\r\nx\r\n")})
	}
	if o, _ := try("p", roots); len(o.Accepted) != 1 {
		t.Errorf("got %+v", o)
	}
	// A bad password or certificate is a setting to fix, so the email waits rather than failing.
	if o, retry := try("wrong", roots); len(o.Accepted) != 0 || len(retry) != 1 {
		t.Errorf("wrong password: %+v", o)
	}
	if o, retry := try("p", nil); len(o.Accepted) != 0 || len(retry) != 1 {
		t.Errorf("untrusted certificate: %+v", o)
	}
}
