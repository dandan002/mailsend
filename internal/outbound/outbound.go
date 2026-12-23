// Package outbound hands queued mail to the relay.
package outbound

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/store"
)

const workers = 4

// How long to wait after each failed try. After the last, the email has failed.
var backoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour}

type Sender struct {
	// relay is the settings to use, which may change.
	relay func() config.Relay
	host  string
	store *store.Store
	log   *slog.Logger
	wake  chan struct{}
	// roots are the certificates to trust, or nil for the system's.
	roots *x509.CertPool
}

func New(hostname string, relay func() config.Relay, st *store.Store, log *slog.Logger) *Sender {
	return &Sender{relay: relay, host: hostname, store: st, log: log, wake: make(chan struct{}, workers)}
}

// Check is whether a relay can be reached and signed in to with these settings.
func Check(ctx context.Context, hostname string, relay config.Relay) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, err := (&Sender{host: hostname}).connect(ctx, relay)
	if err != nil {
		return err
	}
	c.Quit()
	return nil
}

// Wake says there's something new to send, rather than waiting for the next look.
func (s *Sender) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run sends until ctx ends, letting emails already underway finish.
func (s *Sender) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			tick := time.NewTicker(5 * time.Second)
			defer tick.Stop()
			for {
				for ctx.Err() == nil && s.next(ctx) {
				}
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				case <-s.wake:
				}
			}
		})
	}
	wg.Wait()
}

func (s *Sender) next(ctx context.Context) bool {
	// Mail waits until there's somewhere to send it.
	if !s.relay().Enabled() {
		return false
	}
	job, err := s.store.Claim(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("reading the outbox", "err", err)
		}
		return false
	}
	// Stopping the server shouldn't leave it unknown whether this one went.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	res, retry := s.send(ctx, job)
	log := s.log.With("message", job.ID, "attempt", job.Attempts)
	if len(retry) > 0 {
		if job.Attempts > len(backoff) {
			for _, to := range retry {
				res.Refused = append(res.Refused, store.Refusal{Rcpt: to, Why: "gave up: " + res.Error})
			}
			retry = nil
		} else {
			res.RetryIn = backoff[job.Attempts-1]
		}
	}
	// The relay's words can quote an address, so they're for the agent and not the log.
	log.Info("handed mail to the relay", "accepted", len(res.Accepted), "refused", len(res.Refused), "to_retry", len(retry))
	if err := s.store.Record(ctx, job, res); err != nil {
		log.Error("recording what happened to mail", "err", err)
	}
	return true
}

// send hands an email to the relay, and returns how it went and who's still to reach.
func (s *Sender) send(ctx context.Context, job store.Job) (res store.Outcome, retry []string) {
	refuse := func(rcpts []string, err error) {
		for _, to := range rcpts {
			res.Refused = append(res.Refused, store.Refusal{Rcpt: to, Why: err.Error()})
		}
	}
	later := func(rcpts []string, err error) { retry, res.Error = append(retry, rcpts...), err.Error() }
	c, err := s.connect(ctx, s.relay())
	if err != nil {
		s.log.Warn("can't use the relay", "err", err)
		later(job.Rcpts, err)
		return res, retry
	}
	defer c.Close()
	settle := func(rcpts []string, err error) {
		if permanent(err) {
			refuse(rcpts, err)
		} else {
			later(rcpts, err)
		}
	}
	if err := c.Mail(job.From, nil); err != nil {
		settle(job.Rcpts, err)
		return res, retry
	}
	var ok []string
	for _, to := range job.Rcpts {
		if err := c.Rcpt(to, nil); err != nil {
			settle([]string{to}, err)
		} else {
			ok = append(ok, to)
		}
	}
	if len(ok) == 0 {
		return res, retry
	}
	text, err := data(c, job.Raw)
	if err != nil {
		settle(ok, err)
		return res, retry
	}
	res.Accepted = ok
	// SES answers "Ok 010001…-000000", the id replies will name. Other relays' answers match nothing.
	if f := strings.Fields(text); len(f) > 0 {
		res.ProviderID = &f[len(f)-1]
	}
	c.Quit()
	return res, retry
}

func data(c *smtp.Client, raw []byte) (string, error) {
	w, err := c.Data()
	if err != nil {
		return "", err
	}
	if _, err := w.Write(raw); err != nil {
		return "", err
	}
	r, err := w.CloseWithResponse()
	if err != nil {
		return "", err
	}
	return r.StatusText, nil
}

func (s *Sender) connect(ctx context.Context, relay config.Relay) (*smtp.Client, error) {
	addr := net.JoinHostPort(relay.Host, strconv.Itoa(relay.Port))
	conn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(4 * time.Minute)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetDeadline(deadline)
	secure := &tls.Config{ServerName: relay.Host, RootCAs: s.roots}
	var c *smtp.Client
	switch relay.TLS {
	case "tls":
		c = smtp.NewClient(tls.Client(conn, secure))
	case "none":
		c = smtp.NewClient(conn)
	default:
		if c, err = smtp.NewClientStartTLS(conn, secure); err != nil {
			conn.Close()
			return nil, fmt.Errorf("starting TLS with the relay: %w", err)
		}
	}
	if err := c.Hello(s.host); err != nil {
		c.Close()
		return nil, err
	}
	if relay.User != "" {
		if err := c.Auth(sasl.NewPlainClient("", relay.User, relay.Pass)); err != nil {
			c.Close()
			// Never final: it's the server's settings that are wrong, not the email.
			return nil, fmt.Errorf("signing in to the relay: %w", err)
		}
	}
	return c, nil
}

func permanent(err error) bool {
	var e *smtp.SMTPError
	return errors.As(err, &e) && !e.Temporary()
}
