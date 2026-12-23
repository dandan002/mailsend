package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// account is an address this computer can use, and the key that goes with it.
type account struct {
	Address string `json:"address"`
	Server  string `json:"server"`
	Key     string `json:"key"`
}

// accounts are kept one to a file, so agents signing up side by side can't lose each other's keys.
type accounts struct{ dir string }

var addressPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]*@[a-z0-9][a-z0-9.-]*$`)

func (s accounts) path(address string) string { return filepath.Join(s.dir, address+".json") }

// prepare makes sure a key can be saved. It's done before asking for one, since a key is only given once.
func (s accounts) prepare() error {
	if s.dir == "" {
		return errors.New("there's nowhere to keep a key: neither HOME nor XDG_CONFIG_HOME is set")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".new-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

func (s accounts) save(a account) error {
	// The address came from a server, and is about to be a file's name.
	if !addressPattern.MatchString(a.Address) {
		return fmt.Errorf("the server gave an address that can't be right: %q", a.Address)
	}
	b, _ := json.MarshalIndent(a, "", "  ")
	return s.write(s.path(a.Address), append(b, '\n'))
}

// write replaces a file in one go, readable only by its owner.
func (s accounts) write(path string, b []byte) error {
	f, err := os.CreateTemp(s.dir, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s accounts) list() ([]string, error) {
	if s.dir == "" {
		return nil, nil
	}
	es, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range es {
		if a, ok := strings.CutSuffix(e.Name(), ".json"); ok && addressPattern.MatchString(a) {
			out = append(out, a)
		}
	}
	return out, err
}

func (s accounts) load(address string) (account, error) {
	var a account
	b, err := os.ReadFile(s.path(address))
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return a, fmt.Errorf("%s can't be read: %w", s.path(address), err)
	}
	return a, nil
}

// find is the saved address someone means by its whole, or by the part before the @.
func (s accounts) find(name string) (string, error) {
	all, err := s.list()
	if err != nil {
		return "", err
	}
	name = strings.ToLower(name)
	if slices.Contains(all, name) {
		return name, nil
	}
	var found []string
	for _, a := range all {
		if strings.HasPrefix(a, name+"@") {
			found = append(found, a)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return "", fmt.Errorf("%s could be any of %s; use the whole address", name, strings.Join(found, ", "))
	case len(all) == 0:
		return "", errSignedOut
	}
	return "", fmt.Errorf("%s isn't signed in here; there's %s", name, strings.Join(all, ", "))
}

// chosen is the address used when none is named, or "" if there's none. It's the first to have signed in, until
// someone says otherwise: another agent signing up on the same computer mustn't change who this one is.
func (s accounts) chosen() (string, error) {
	all, err := s.list()
	if err != nil || len(all) == 0 {
		return "", err
	}
	if len(all) == 1 {
		return all[0], nil
	}
	b, err := os.ReadFile(filepath.Join(s.dir, "default"))
	if a := strings.TrimSpace(string(b)); err == nil && slices.Contains(all, a) {
		return a, nil
	}
	return "", fmt.Errorf("several addresses are signed in here: %s. Pick one with --as, or for good with: mailsend use <address>", strings.Join(all, ", "))
}

func (s accounts) choose(address string) error {
	return s.write(filepath.Join(s.dir, "default"), []byte(address+"\n"))
}

// chooseFirst chooses an address unless one has been chosen already, even at the same moment.
func (s accounts) chooseFirst(address string) error {
	f, err := os.OpenFile(filepath.Join(s.dir, "default"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(address + "\n")
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

func (s accounts) remove(address string) error {
	chosen, _ := s.chosen()
	if err := os.Remove(s.path(address)); err != nil {
		return err
	}
	if chosen == address {
		if err := os.Remove(filepath.Join(s.dir, "default")); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// serverURL is the server someone means, from anything they'd likely paste.
func serverURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		s = "https://" + s
		if u, err := url.Parse(s); err == nil && local(u) {
			u.Scheme = "http"
			s = u.String()
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil {
		return "", fmt.Errorf("%q isn't a server's address, such as https://mail.example.com", s)
	}
	path := strings.TrimRight(u.Path, "/")
	for _, page := range []string{"/llms.txt", "/mcp", "/dashboard", "/v1"} {
		path = strings.TrimSuffix(path, page)
	}
	return u.Scheme + "://" + u.Host + path, nil
}

// local is whether a server is this computer itself.
func local(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || strings.HasSuffix(u.Hostname(), ".localhost") || ip != nil && ip.IsLoopback()
}
