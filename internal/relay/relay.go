// Package relay keeps the settings of the SMTP service mail goes out through. They come from the environment, or else
// from the dashboard, which can change them while the server runs.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

const setting = "relay"

var ErrFromEnv = errors.New("sending is set up by MAILSEND_RELAY_* in the server's environment, so it can only be changed there")

type Source struct {
	env   config.Relay
	store *store.Store
	box   *secret.Box
	saved atomic.Pointer[config.Relay]
}

func New(ctx context.Context, env config.Relay, st *store.Store, box *secret.Box) (*Source, error) {
	s := &Source{env: env, store: st, box: box}
	s.saved.Store(&config.Relay{})
	return s, s.load(ctx)
}

// Get is the settings in use, which may be none.
func (s *Source) Get() config.Relay {
	if s.env.Enabled() {
		return s.env
	}
	r := *s.saved.Load()
	if r.SPF == "" {
		r.SPF = s.env.SPF
	}
	return r
}

func (s *Source) FromEnv() bool { return s.env.Enabled() }

func (s *Source) Save(ctx context.Context, r config.Relay) error {
	if s.FromEnv() {
		return ErrFromEnv
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := s.store.SetSetting(ctx, setting, s.box.Seal(raw, "setting:"+setting)); err != nil {
		return err
	}
	s.saved.Store(&r)
	return nil
}

func (s *Source) load(ctx context.Context) error {
	sealed, err := s.store.Setting(ctx, setting)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := s.box.Open(sealed, "setting:"+setting)
	if err != nil {
		return err
	}
	var r config.Relay
	if err := json.Unmarshal(raw, &r); err != nil {
		return err
	}
	s.saved.Store(&r)
	return nil
}

// Run keeps up with changes made through another server, until ctx ends.
func (s *Source) Run(ctx context.Context, log *slog.Logger) {
	for !s.FromEnv() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		if err := s.load(ctx); err != nil && ctx.Err() == nil {
			log.Error("reading the sending settings", "err", err)
		}
	}
}
