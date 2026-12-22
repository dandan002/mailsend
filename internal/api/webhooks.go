package api

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
	"github.com/dandan002/mailsend/internal/webhook"
)

func (a *API) listWebhooks(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	ws, err := a.store.Webhooks(r.Context(), ag.ID)
	return map[string]any{"webhooks": ws}, err
}

func (a *API) addWebhook(w http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	var in struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
	}
	if err := readJSON(w, r, 64<<10, &in); err != nil {
		return nil, err
	}
	hook, key, err := AddWebhook(r.Context(), a.cfg, a.store, a.box, ag, in.URL, in.Events)
	if err != nil {
		return nil, err
	}
	return struct {
		store.Webhook
		Secret string `json:"secret"`
		Note   string `json:"note"`
	}{hook, key, "Save the secret now: it isn't shown again. Check requests are signed with it."}, nil
}

// AddWebhook makes a webhook for an agent, and returns the secret its requests will be signed with. No events means
// just message.received.
func AddWebhook(ctx context.Context, cfg config.Config, st *store.Store, box *secret.Box, ag store.Agent, url string, events []string) (store.Webhook, string, error) {
	var none store.Webhook
	if err := webhook.CheckURL(url, cfg.AllowPrivateWebhooks); err != nil {
		return none, "", bad("%v.", err)
	}
	if len(events) == 0 {
		events = []string{store.MessageReceived}
	}
	for _, e := range events {
		if !slices.Contains(store.Events, e) {
			return none, "", bad("%q isn't an event. They are: %s.", e, strings.Join(store.Events, ", "))
		}
	}
	events = slices.Compact(slices.Sorted(slices.Values(events)))
	key := webhook.NewSecret()
	w, err := st.AddWebhook(ctx, ag, url, events, box.Seal([]byte(key), webhook.SealContext(ag.ID)))
	return w, key, err
}

func (a *API) deleteWebhook(w http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	if err := a.store.DeleteWebhook(r.Context(), ag.ID, r.PathValue("id")); err != nil {
		return nil, err
	}
	return map[string]bool{"deleted": true}, nil
}

func (a *API) testWebhook(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	return result(a.store.TestWebhook(r.Context(), ag.ID, r.PathValue("id")))
}

func (a *API) listDeliveries(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	ds, err := a.store.Deliveries(r.Context(), ag.ID, r.PathValue("id"))
	return map[string]any{"deliveries": ds}, err
}

func (a *API) retryDelivery(_ http.ResponseWriter, r *http.Request, ag store.Agent) (any, error) {
	return result(a.store.RetryDelivery(r.Context(), ag.ID, r.PathValue("id"), r.PathValue("delivery")))
}
