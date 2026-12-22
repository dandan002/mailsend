// Package webhook tells apps that something happened to an agent's mail. Requests are signed the Standard Webhooks way
// (standardwebhooks.com), which has libraries in most languages.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

const (
	workers = 16
	// One slow webhook can hold up only this many workers, so the rest still get theirs.
	perWebhook = 4
	timeout    = 15 * time.Second
	// How long events are kept, for looking back at what was delivered.
	keep = 30 * 24 * time.Hour

	secretPrefix = "whsec_"
)

// How long to wait after each failed try. After the last, the event has failed.
var backoff = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 12 * time.Hour}

// NewSecret makes a signing secret.
func NewSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return secretPrefix + base64.StdEncoding.EncodeToString(b)
}

// SealContext binds a stored secret to the agent it belongs to.
func SealContext(agentID string) string { return "webhook:" + agentID }

// Sign is the webhook-signature header for a request.
func Sign(secret, id string, at time.Time, body []byte) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, secretPrefix))
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "%s.%d.", id, at.Unix())
	h.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

// CheckURL is whether a webhook may have this address. What a name resolves to is checked on every delivery.
func CheckURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Hostname() == "" || len(raw) > 2000:
		return errors.New("url must be a full web address, such as https://app.example.com/webhooks/mail")
	case u.Scheme != "https" && !(allowPrivate && u.Scheme == "http"):
		return errors.New("url must start with https://")
	case u.User != nil || u.Fragment != "":
		return errors.New("url can't have a username, password or #fragment")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !allowPrivate && !public(ip) {
		return errPrivate
	}
	return nil
}

var errPrivate = errors.New("that address is on a private network. Whoever runs this server can allow those with MAILSEND_ALLOW_PRIVATE_WEBHOOKS")

// Ranges that aren't on the internet, or that lead to addresses that aren't, beyond those netip knows.
var special = func() (out []netip.Prefix) {
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.88.99.0/24", "198.18.0.0/15", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "2001::/23", "2002::/16", "fec0::/10"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func public(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range special {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type Sender struct {
	store  *store.Store
	box    *secret.Box
	log    *slog.Logger
	client *http.Client
	wake   chan struct{}

	mu   sync.Mutex
	busy map[string]int
}

func New(cfg config.Config, st *store.Store, box *secret.Box, log *slog.Logger) *Sender {
	return &Sender{store: st, box: box, log: log, client: newClient(cfg.AllowPrivateWebhooks), wake: make(chan struct{}, workers), busy: map[string]int{}}
}

func newClient(allowPrivate bool) *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	if !allowPrivate {
		// Checked on the address being connected to, after DNS, so a name can't be pointed somewhere private later.
		d.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !public(ap.Addr()) {
				return errPrivate
			}
			return nil
		}
	}
	return &http.Client{
		Timeout: timeout,
		// No proxy from the environment: it would do the connecting, and the check above would see only the proxy.
		Transport:     &http.Transport{DialContext: d.DialContext, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: perWebhook, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Wake says there's something new to deliver, rather than waiting for the next look.
func (s *Sender) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run delivers until ctx ends, letting deliveries already underway finish.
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
	wg.Go(func() {
		for {
			if err := s.store.ForgetDeliveries(ctx, time.Now().Add(-keep)); err != nil && ctx.Err() == nil {
				s.log.Error("clearing out old webhook events", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	})
	wg.Wait()
}

func (s *Sender) next(ctx context.Context) bool {
	job, err := s.claim(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("reading webhook events", "err", err)
		}
		return false
	}
	defer s.release(job.WebhookID)
	// There may be more where that came from.
	s.Wake()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*timeout)
	defer cancel()

	status, err := s.deliver(ctx, job)
	problem, retryIn := "", time.Duration(0)
	if err != nil {
		problem = err.Error()
		if job.Attempts <= len(backoff) {
			retryIn = backoff[job.Attempts-1]
		}
	}
	// Addresses can have secrets in them, so they're for the agent and not the log.
	s.log.Info("delivered a webhook event", "webhook", job.WebhookID, "event", job.ID, "type", job.Type, "attempt", job.Attempts, "status", status, "ok", err == nil)
	if err := s.store.RecordDelivery(ctx, job.ID, status, problem, retryIn); err != nil {
		s.log.Error("recording a webhook delivery", "event", job.ID, "err", err)
	}
	return true
}

// claim takes the next event, leaving out webhooks that have their share of workers.
func (s *Sender) claim(ctx context.Context) (store.WebhookJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var full []string
	for id, n := range s.busy {
		if n >= perWebhook {
			full = append(full, id)
		}
	}
	job, err := s.store.ClaimWebhook(ctx, full)
	if err == nil {
		s.busy[job.WebhookID]++
	}
	return job, err
}

func (s *Sender) release(webhookID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[webhookID]--; s.busy[webhookID] <= 0 {
		delete(s.busy, webhookID)
	}
}

type event struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      eventData `json:"data"`
}

// eventData says which message, and nothing of what's in it: the app reads that with the agent's key.
type eventData struct {
	Address   string  `json:"address"`
	MessageID *string `json:"message_id,omitempty"`
	ThreadID  *string `json:"thread_id,omitempty"`
	Seq       *int64  `json:"seq,omitempty"`
}

func (s *Sender) deliver(ctx context.Context, job store.WebhookJob) (status int, err error) {
	key, err := s.box.Open(job.SecretSealed, SealContext(job.AgentID))
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(event{job.Type, job.CreatedAt.UTC(), eventData{job.Address, job.MessageID, job.ThreadID, job.Seq}})
	if err != nil {
		return 0, err
	}
	now := time.Now()
	signature, err := Sign(string(key), job.ID, now, body)
	if err != nil {
		return 0, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, job.URL, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("the url can't be used")
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "mailsend")
	r.Header.Set("webhook-id", job.ID)
	r.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	r.Header.Set("webhook-signature", signature)
	res, err := s.client.Do(r)
	if err != nil {
		return 0, explain(err)
	}
	defer res.Body.Close()
	// Read so the connection can be used again, and otherwise ignored.
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return res.StatusCode, nil
	case res.StatusCode >= 300 && res.StatusCode < 400:
		return res.StatusCode, errors.New("it redirected; use the address it leads to")
	}
	return res.StatusCode, fmt.Errorf("it answered %s", res.Status)
}

// explain says what went wrong without the detail an http error carries, which has the whole address in it.
func explain(err error) error {
	var timedOut net.Error
	var dns *net.DNSError
	switch {
	case errors.Is(err, errPrivate):
		return errPrivate
	case errors.As(err, &dns):
		return errors.New("its name couldn't be looked up")
	case errors.As(err, &timedOut) && timedOut.Timeout():
		return fmt.Errorf("it didn't answer within %d seconds", int(timeout.Seconds()))
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("it refused the connection")
	case strings.Contains(err.Error(), "tls:") || strings.Contains(err.Error(), "x509:"):
		return errors.New("its certificate isn't valid")
	}
	return errors.New("the connection failed")
}
