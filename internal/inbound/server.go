// Package inbound is the SMTP server that receives mail for agents. It takes mail only for their addresses, and never
// passes any on.
package inbound

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/mail"
	"strings"
	"time"

	"blitiri.com.ar/go/spf"
	"github.com/emersion/go-smtp"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/store"
)

const (
	// An email that's been through this many servers is going round in circles.
	maxHops = 50
	saveFor = 60 * time.Second
)

// New sets up the server. Resolver is for checking senders, and is normally net.DefaultResolver.
func New(cfg config.Config, st *store.Store, resolver spf.DNSResolver, log *slog.Logger) (*smtp.Server, error) {
	cert, err := certificate(cfg)
	if err != nil {
		return nil, err
	}
	s := smtp.NewServer(&backend{cfg, st, ownKeys{resolver, st}, log})
	s.Addr = cfg.SMTPAddr
	s.Domain = cfg.Hostname
	s.MaxMessageBytes = cfg.MaxMessageBytes
	s.MaxRecipients = 100
	// The standard says 1000, and plenty of real mail ignores it.
	s.MaxLineLength = 1 << 20
	s.ReadTimeout = 5 * time.Minute
	s.WriteTimeout = time.Minute
	s.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	s.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelDebug)
	return s, nil
}

func certificate(cfg config.Config) (tls.Certificate, error) {
	if cfg.TLSCert != "" || cfg.TLSKey != "" {
		return tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cfg.Hostname}, DNSNames: []string{cfg.Hostname},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

type backend struct {
	cfg      config.Config
	store    *store.Store
	resolver spf.DNSResolver
	log      *slog.Logger
}

func (b *backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	s := &session{backend: b, conn: c}
	if a, ok := c.Conn().RemoteAddr().(*net.TCPAddr); ok {
		s.ip = a.IP
	}
	return s, nil
}

type delivery struct {
	agent store.Agent
	to    []string
}

type session struct {
	*backend
	conn *smtp.Conn
	ip   net.IP
	from string
	to   map[string]*delivery
}

func (s *session) Reset()        { s.from, s.to = "", nil }
func (s *session) Logout() error { return nil }

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	s.from, s.to = from, map[string]*delivery{}
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a, err := s.store.Recipient(ctx, to)
	if errors.Is(err, store.ErrNotFound) {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "No such mailbox here"}
	}
	if err != nil {
		s.log.Error("looking up a recipient", "err", err)
		return tryLater
	}
	d := s.to[a.ID]
	if d == nil {
		d = &delivery{agent: a}
		s.to[a.ID] = d
	}
	d.to = append(d.to, strings.ToLower(to))
	return nil
}

var tryLater = &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Temporary trouble, please try again"}

func (s *session) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), saveFor)
	defer cancel()

	if hops(raw) > maxHops {
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 4, 6}, Message: "Mail loop"}
	}
	p := message.Parse(raw, s.from)
	// With two From addresses, the one checked needn't be the one shown.
	if p.FromCount > 1 {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "More than one From address"}
	}
	helo := s.conn.Hostname()
	v := authenticate(ctx, s.resolver, raw, s.ip, helo, s.from, p.From.Address)
	if v.refuse {
		if v.unsure {
			return tryLater
		}
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Refused by the From domain's DMARC policy"}
	}

	trace := fmt.Sprintf("Received: from %s ([%s]) by %s with ESMTP; %s\r\n", token(helo), s.ip, s.cfg.Hostname, time.Now().Format(time.RFC1123Z))
	raw = append([]byte(trace), raw...)
	var in []store.Inbound
	for _, d := range s.to {
		in = append(in, store.Inbound{Agent: d.agent, DeliveredTo: d.to, Parsed: p, Auth: v.Auth, Raw: raw})
	}
	if err := s.store.SaveInbound(ctx, in); err != nil {
		s.log.Error("saving received mail", "err", err)
		return tryLater
	}
	s.log.Info("received mail", "agents", len(in), "bytes", len(raw), "sender_verified", v.SenderVerified)
	return nil
}

func hops(raw []byte) int {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return 0
	}
	return len(m.Header["Received"])
}

// token keeps what a client called itself from writing headers of its own.
func token(s string) string {
	return strings.Map(func(r rune) rune {
		if r > ' ' && r < 127 && !strings.ContainsRune("()<>;", r) {
			return r
		}
		return -1
	}, s)
}
