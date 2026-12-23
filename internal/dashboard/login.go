package dashboard

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
)

const (
	sessionFor      = 30 * 24 * time.Hour
	passwordSetting = "dashboard-password"
	minPassword     = 10
)

func (d *Dashboard) secure() bool { return strings.HasPrefix(d.cfg.BaseURL, "https://") }

func (d *Dashboard) cookieName() string {
	if d.secure() {
		return "__Host-mailsend"
	}
	return "mailsend"
}

// session is the hash of the reader's session, and whether they're signed in.
func (d *Dashboard) session(r *http.Request) ([]byte, bool) {
	c, err := r.Cookie(d.cookieName())
	if err != nil {
		return nil, false
	}
	hash := secret.Hash(c.Value)
	ok, err := d.store.HasSession(r.Context(), hash)
	return hash, err == nil && ok
}

func (d *Dashboard) signedIn(fn page) page {
	return func(w http.ResponseWriter, r *http.Request) error {
		if _, ok := d.session(r); ok {
			return fn(w, r)
		}
		to := "/dashboard/login"
		if r.Method == http.MethodGet && r.URL.Path != "/dashboard" {
			to += "?next=" + url.QueryEscape(r.URL.RequestURI())
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
		return nil
	}
}

func (d *Dashboard) signIn(w http.ResponseWriter, r *http.Request) error {
	token := secret.NewToken("")
	if err := d.store.AddSession(r.Context(), secret.Hash(token), time.Now().Add(sessionFor)); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: d.cookieName(), Value: token, Path: "/", MaxAge: int(sessionFor.Seconds()), HttpOnly: true, Secure: d.secure(), SameSite: http.SameSiteLaxMode})
	return nil
}

// passwordHash is the saved one, or nil when none has been chosen.
func (d *Dashboard) passwordHash(r *http.Request) ([]byte, error) {
	sealed, err := d.store.Setting(r.Context(), passwordSetting)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return d.box.Open(sealed, "setting:"+passwordSetting)
}

func (d *Dashboard) login(w http.ResponseWriter, r *http.Request) error {
	next := r.FormValue("next")
	// Only ever back into the dashboard.
	if next != "/dashboard" && !strings.HasPrefix(next, "/dashboard/") && !strings.HasPrefix(next, "/dashboard?") {
		next = "/dashboard"
	}
	if _, ok := d.session(r); ok {
		return done(w, r, next, "")
	}
	hash, err := d.passwordHash(r)
	if err != nil {
		return err
	}
	v := view{Title: "Sign in", D: map[string]any{"HasPassword": hash != nil, "Next": next}}
	if r.Method == http.MethodGet || hash == nil {
		return d.render(w, r, http.StatusOK, "login", v)
	}
	if !d.tries.allowed() {
		v.Error = "Too many attempts. Wait a few minutes or use a sign-in link."
		return d.render(w, r, http.StatusTooManyRequests, "login", v)
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(r.PostFormValue("password"))) != nil {
		d.tries.wrong()
		d.log.Warn("wrong dashboard password")
		v.Error = "Wrong password."
		return d.render(w, r, http.StatusUnauthorized, "login", v)
	}
	if err := d.signIn(w, r); err != nil {
		return err
	}
	return done(w, r, next, "")
}

// loginLink signs in with a link from the command line. Opening it only shows a button, so that something fetching a
// preview of the link doesn't use it up.
func (d *Dashboard) loginLink(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodGet {
		if _, ok := d.session(r); ok {
			return done(w, r, "/dashboard", "")
		}
		return d.render(w, r, http.StatusOK, "login", view{Title: "Sign in", D: map[string]any{"Link": true}})
	}
	ok, err := d.store.UseLoginLink(r.Context(), secret.Hash(r.PathValue("code")))
	if err != nil {
		return err
	}
	if !ok {
		return d.render(w, r, http.StatusUnauthorized, "login", view{Title: "Sign in", Error: "This link has been used or has expired.", D: map[string]any{"HasPassword": false}})
	}
	if err := d.signIn(w, r); err != nil {
		return err
	}
	hash, err := d.passwordHash(r)
	if err != nil {
		return err
	}
	if hash == nil {
		return done(w, r, "/dashboard/password", "")
	}
	return done(w, r, "/dashboard", "")
}

func (d *Dashboard) logout(w http.ResponseWriter, r *http.Request) error {
	hash, _ := d.session(r)
	if err := d.store.DeleteSession(r.Context(), hash); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: d.cookieName(), Path: "/", MaxAge: -1, HttpOnly: true, Secure: d.secure(), SameSite: http.SameSiteLaxMode})
	return done(w, r, "/dashboard/login", "")
}

func (d *Dashboard) password(w http.ResponseWriter, r *http.Request) error {
	hash, err := d.passwordHash(r)
	if err != nil {
		return err
	}
	v := view{Nav: "settings", Title: "Change password", D: map[string]any{"First": hash == nil}}
	if hash == nil {
		v.Title = "Set a password"
	}
	if r.Method == http.MethodGet {
		return d.render(w, r, http.StatusOK, "password", v)
	}
	chosen := r.PostFormValue("password")
	switch {
	case len([]rune(chosen)) < minPassword:
		v.Error = "Use at least 10 characters."
	case len(chosen) > 72:
		v.Error = "Use 72 characters or fewer."
	case chosen != r.PostFormValue("again"):
		v.Error = "Passwords don't match."
	}
	if v.Error != "" {
		return d.render(w, r, http.StatusBadRequest, "password", v)
	}
	hash, err = bcrypt.GenerateFromPassword([]byte(chosen), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := d.store.SetSetting(r.Context(), passwordSetting, d.box.Seal(hash, "setting:"+passwordSetting)); err != nil {
		return err
	}
	mine, _ := d.session(r)
	if err := d.store.DeleteOtherSessions(r.Context(), mine); err != nil {
		return err
	}
	if v.D.(map[string]any)["First"].(bool) {
		return done(w, r, "/dashboard", "")
	}
	return done(w, r, "/dashboard/settings", "password")
}

// tries slows down guessing: ten wrong passwords in a quarter of an hour, from anyone, is the most.
type tries struct {
	mu    sync.Mutex
	times []time.Time
}

func (t *tries) allowed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := t.times[:0]
	for _, at := range t.times {
		if time.Since(at) < 15*time.Minute {
			kept = append(kept, at)
		}
	}
	t.times = kept
	return len(t.times) < 10
}

func (t *tries) wrong() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.times = append(t.times, time.Now())
}
