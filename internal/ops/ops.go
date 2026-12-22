// Package ops is what whoever runs the server does, from the command line or the dashboard.
package ops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/message"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

func AddDomain(ctx context.Context, st *store.Store, box *secret.Box, org, name string) (store.Domain, error) {
	typed := strings.TrimSpace(name)
	// People paste addresses from the browser.
	name = strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(typed), "https://"), "http://")
	name, _, _ = strings.Cut(name, "/")
	name, err := idna.Lookup.ToASCII(strings.TrimSuffix(name, "."))
	if err != nil || !strings.Contains(name, ".") || strings.ContainsAny(name, "@: ") {
		return store.Domain{}, fmt.Errorf("%q isn't a domain name", typed)
	}
	private, public, err := message.NewDKIMKey()
	if err != nil {
		return store.Domain{}, err
	}
	d := store.Domain{
		OrgID: org, Name: name, VerifyToken: secret.NewToken(""), DKIMSelector: "mailsend",
		DKIMKeySealed: box.Seal(private, "dkim:"+name), DKIMPublic: public,
	}
	if err := st.AddDomain(ctx, d); err != nil {
		return store.Domain{}, err
	}
	return st.Domain(ctx, org, name)
}

// NewJoinToken makes a token agents sign up with. 0 uses, or 0 for expires, is no limit.
func NewJoinToken(ctx context.Context, st *store.Store, d store.Domain, label string, uses int, expires time.Duration) (string, error) {
	if uses < 0 || expires < 0 {
		return "", fmt.Errorf("the number of uses and the time it lasts can't be negative")
	}
	var max *int
	if uses > 0 {
		max = &uses
	}
	var until *time.Time
	if expires > 0 {
		t := time.Now().Add(expires)
		until = &t
	}
	token := secret.NewToken(secret.JoinTokenPrefix)
	return token, st.AddJoinToken(ctx, d, secret.Hash(token), label, max, until)
}

func CreateAgent(ctx context.Context, st *store.Store, d store.Domain, name, displayName string) (store.Agent, string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if err := api.CheckName(name); err != nil {
		return store.Agent{}, "", err
	}
	key := secret.NewToken(secret.AgentKeyPrefix)
	a, err := st.CreateAgent(ctx, d, store.NewAgent{LocalPart: name, DisplayName: strings.TrimSpace(displayName), KeyHash: secret.Hash(key)})
	return a, key, err
}

// NewKey replaces an agent's key. The old one stops working.
func NewKey(ctx context.Context, st *store.Store, agentID string) (string, error) {
	key := secret.NewToken(secret.AgentKeyPrefix)
	return key, st.RotateKey(ctx, agentID, secret.Hash(key))
}

// LoginLink makes a link that signs one person in to the dashboard, once, within the hour.
func LoginLink(ctx context.Context, st *store.Store, baseURL string) (string, error) {
	code := secret.NewToken("")
	return baseURL + "/dashboard/login/" + code, st.AddLoginLink(ctx, secret.Hash(code), time.Now().Add(time.Hour))
}
