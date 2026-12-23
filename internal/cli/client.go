package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dandan002/mailsend/internal/store"
)

// client talks to a server's API as one agent.
type client struct {
	server, key string
	http        *http.Client
	pause       time.Duration // before the first retry
}

func newClient(server, key string) *client {
	return &client{server: server, key: key, pause: 500 * time.Millisecond, http: &http.Client{
		// A redirect would turn a POST into a GET, or take the key somewhere it wasn't meant for.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// refusal is the server saying no.
type refusal struct {
	status        int
	code, message string
}

func (r refusal) Error() string { return r.message }

// temporary is whether the same request might work shortly.
func temporary(err error) bool {
	var r refusal
	if errors.As(err, &r) {
		return r.status >= 502 && r.status <= 504
	}
	// A certificate that's wrong now will be wrong in a second too.
	_, certificate := errors.AsType[*tls.CertificateVerificationError](err)
	return !certificate && !errors.Is(err, context.Canceled)
}

// call makes a request and reads its JSON answer into out. It's tried again when that can't do anything twice: for
// anything but a GET, that takes an idempotency key.
func (c *client) call(ctx context.Context, method, path string, body, out any, idempotency string) error {
	b, err := c.fetch(ctx, method, path, body, idempotency, 30*time.Second)
	if err != nil || out == nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s doesn't answer like a mailsend server", c.server)
	}
	return nil
}

func (c *client) fetch(ctx context.Context, method, path string, body any, idempotency string, timeout time.Duration) ([]byte, error) {
	var sent []byte
	if body != nil {
		sent, _ = json.Marshal(body)
	}
	pause := c.pause
	for try := 1; ; try++ {
		b, err := c.once(ctx, method, path, sent, idempotency, timeout)
		if err == nil || try == 4 || ctx.Err() != nil || !temporary(err) || method != http.MethodGet && idempotency == "" {
			return b, err
		}
		select {
		case <-time.After(pause):
			pause *= 2
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *client) once(ctx context.Context, method, path string, body []byte, idempotency string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout+time.Duration(len(body)>>14)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "mailsend-cli")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	if idempotency != "" {
		req.Header.Set("Idempotency-Key", idempotency)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return nil, fmt.Errorf("can't reach %s: %w", c.server, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("lost %s partway: %w", c.server, err)
	}
	if res.StatusCode < 300 {
		return b, nil
	}
	if to, err := res.Location(); err == nil {
		return nil, refusal{status: res.StatusCode, message: fmt.Sprintf("%s sends people on to %s://%s; use that address", c.server, to.Scheme, to.Host)}
	}
	var said struct {
		Error struct{ Code, Message string }
	}
	if json.Unmarshal(b, &said) == nil && said.Error.Message != "" {
		return nil, refusal{res.StatusCode, said.Error.Code, said.Error.Message}
	}
	return nil, refusal{status: res.StatusCode, message: fmt.Sprintf("%s answered %s, which isn't what a mailsend server says", c.server, res.Status)}
}

// email is a message, along with the JSON it came as.
type email struct {
	store.Message
	raw json.RawMessage
}

func (e *email) UnmarshalJSON(b []byte) error {
	e.raw = bytes.Clone(b)
	return json.Unmarshal(b, &e.Message)
}

func (c *client) list(ctx context.Context, q url.Values, wait time.Duration) ([]email, error) {
	if wait > 0 {
		q.Set("wait", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	}
	b, err := c.fetch(ctx, http.MethodGet, "/v1/messages?"+q.Encode(), nil, "", wait+30*time.Second)
	if err != nil {
		return nil, err
	}
	var out struct{ Messages []email }
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s doesn't answer like a mailsend server", c.server)
	}
	return out.Messages, nil
}

// message is the one with a number, as lists show it, or an id, as JSON does.
func (c *client) message(ctx context.Context, which string) (email, error) {
	id := strings.TrimPrefix(which, "#")
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		ms, err := c.list(ctx, url.Values{"direction": {"all"}, "after": {strconv.FormatInt(max(n-1, 0), 10)}, "limit": {"1"}}, 0)
		if err != nil {
			return email{}, err
		}
		if n < 1 || len(ms) == 0 || ms[0].Seq != n {
			return email{}, fmt.Errorf("you have no email numbered %d; mailsend inbox lists them", n)
		}
		id = ms[0].ID
	}
	var m email
	err := c.call(ctx, http.MethodGet, "/v1/messages/"+url.PathEscape(id), nil, &m, "")
	var r refusal
	if errors.As(err, &r) && r.status == http.StatusNotFound {
		return m, fmt.Errorf("you have no email %q; mailsend inbox lists them", which)
	}
	return m, err
}

func (c *client) mark(ctx context.Context, id string, read bool) error {
	to := "/unread"
	if read {
		to = "/read"
	}
	// Marking twice is the same as once, so it can be tried again.
	return c.call(ctx, http.MethodPost, "/v1/messages/"+url.PathEscape(id)+to, nil, nil, "mark")
}
