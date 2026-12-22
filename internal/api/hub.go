package api

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/dandan002/mailsend/internal/store"
)

// hub wakes agents waiting for mail.
type hub struct {
	mu      sync.Mutex
	waiting map[string]map[chan struct{}]bool
}

func (h *hub) subscribe(agentID string) (ch chan struct{}, stop func()) {
	ch = make(chan struct{}, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waiting == nil {
		h.waiting = map[string]map[chan struct{}]bool{}
	}
	if h.waiting[agentID] == nil {
		h.waiting[agentID] = map[chan struct{}]bool{}
	}
	h.waiting[agentID][ch] = true
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.waiting[agentID], ch)
		if len(h.waiting[agentID]) == 0 {
			delete(h.waiting, agentID)
		}
	}
}

// notify wakes one agent's waiters, or everyone's when agentID is empty.
func (h *hub) notify(agentID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, chans := range h.waiting {
		if agentID != "" && id != agentID {
			continue
		}
		for ch := range chans {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

func (h *hub) run(ctx context.Context, st *store.Store, onWebhook func(), log *slog.Logger) {
	for ctx.Err() == nil {
		if err := st.Listen(ctx, h.notify, onWebhook); err != nil && ctx.Err() == nil {
			log.Warn("lost the database's notifications, reconnecting", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}
