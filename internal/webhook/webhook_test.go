package webhook

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

// The public example from the Standard Webhooks documentation. The prefix is added here because secret scanners take the
// whole thing for a real Stripe key.
func TestSign(t *testing.T) {
	got, err := Sign(secretPrefix+"MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", time.Unix(1614265330, 0), []byte(`{"test": 2432232314}`))
	if err != nil || got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Errorf("got %s %v", got, err)
	}
}

func TestPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.17.0.1": false, "192.168.1.1": false, "169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "255.255.255.255": false, "224.0.0.1": false,
		"::1": false, "::": false, "fe80::1": false, "fd00:ec2::254": false, "::ffff:127.0.0.1": false, "::ffff:169.254.169.254": false, "64:ff9b::a9fe:a9fe": false, "2002:7f00:1::": false,
	} {
		if got := public(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: got %v", ip, got)
		}
	}
}

func TestCheckURL(t *testing.T) {
	for url, want := range map[string][2]bool{ // allowed, allowed with private addresses on
		"https://app.example.com/hook?x=1":   {true, true},
		"http://app.example.com":             {false, true},
		"https://127.0.0.1/":                 {false, true},
		"https://[::1]:8443/":                {false, true},
		"https://169.254.169.254/latest/api": {false, true},
		"https://user:pass@app.example.com":  {false, false},
		"https://app.example.com/#x":         {false, false},
		"ftp://app.example.com":              {false, false},
		"file:///etc/passwd":                 {false, false},
		"app.example.com":                    {false, false},
		"":                                   {false, false},
	} {
		if got := [2]bool{CheckURL(url, false) == nil, CheckURL(url, true) == nil}; got != want {
			t.Errorf("%q: got %v, want %v", url, got, want)
		}
	}
}

// A public-looking name that leads somewhere private is stopped when connecting.
func TestPrivateAddressesAreRefused(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	for _, host := range []string{"127.0.0.1", "localhost"} {
		_, err := newClient(false).Get("http://" + host + srv.URL[len("http://127.0.0.1"):])
		if !errors.Is(err, errPrivate) || !errors.Is(explain(err), errPrivate) {
			t.Errorf("%s: %v", host, err)
		}
	}
	if hit {
		t.Error("the private server was reached")
	}
	if r, err := newClient(true).Get(srv.URL); err != nil || r.StatusCode != 200 {
		t.Errorf("allowed, but: %v", err)
	}
}
