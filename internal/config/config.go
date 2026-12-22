// Package config reads mailsend's settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	DatabaseURL string
	// Hostname is this server's public name: what MX records point at and what it says in HELO.
	Hostname string
	// BaseURL is where agents reach the HTTP API.
	BaseURL  string
	HTTPAddr string
	SMTPAddr string
	// TLSCert and TLSKey are PEM files for SMTP STARTTLS. Without them a self-signed certificate is used, which other
	// mail servers accept for opportunistic TLS.
	TLSCert, TLSKey string
	// SecretKey is 32 bytes in base64. Without it one is generated in DataDir.
	SecretKey string
	DataDir   string

	Relay Relay

	MaxMessageBytes int64
	// SendsPerHour and SendsPerThreadHour stop a runaway agent, or two auto-repliers answering each other. 0 is no limit.
	SendsPerHour       int
	SendsPerThreadHour int
	// AllowPrivateWebhooks lets webhooks use http and addresses on private networks, for apps running beside mailsend.
	AllowPrivateWebhooks bool
	// Dashboard is whether to serve the web pages for whoever runs the server.
	Dashboard bool
}

// Relay is the SMTP service outgoing mail goes through.
type Relay struct {
	Host, User, Pass string
	Port             int
	// TLS is "starttls" (default), "tls" or "none".
	TLS string
	// SPF overrides the SPF record suggested for a domain.
	SPF string
}

func (r Relay) Enabled() bool { return r.Host != "" }

// IsSES is whether the relay is Amazon SES.
func (r Relay) IsSES() bool {
	return strings.HasPrefix(r.Host, "email-smtp") && strings.Contains(r.Host, ".amazonaws.com")
}

// SESDomain is the domain of the Message-IDs SES gives what it sends, "email" standing for us-east-1.
func (r Relay) SESDomain() string {
	region := strings.TrimPrefix(strings.SplitN(r.Host, ".amazonaws.com", 2)[0], "email-smtp.")
	if region == "us-east-1" {
		region = "email"
	}
	return region + ".amazonses.com"
}

// SPFRecord is the SPF record a domain sending through this relay should have.
func (r Relay) SPFRecord() string {
	switch {
	case r.SPF != "":
		return r.SPF
	case r.IsSES():
		return "v=spf1 include:amazonses.com ~all"
	}
	for host, include := range map[string]string{"smtp.resend.com": "amazonses.com", "smtp.postmarkapp.com": "spf.mtasv.net", "smtp.sendgrid.net": "sendgrid.net", "smtp.mailgun.org": "mailgun.org", "smtp.eu.mailgun.org": "mailgun.org"} {
		if r.Host == host {
			return "v=spf1 include:" + include + " ~all"
		}
	}
	return "v=spf1 mx ~all"
}

func FromEnv() (Config, error) {
	c := Config{
		DatabaseURL: os.Getenv("MAILSEND_DATABASE_URL"),
		Hostname:    strings.ToLower(env("MAILSEND_HOSTNAME", "localhost")),
		HTTPAddr:    env("MAILSEND_HTTP_ADDR", ":8080"),
		SMTPAddr:    env("MAILSEND_SMTP_ADDR", ":2525"),
		TLSCert:     os.Getenv("MAILSEND_TLS_CERT"),
		TLSKey:      os.Getenv("MAILSEND_TLS_KEY"),
		SecretKey:   os.Getenv("MAILSEND_SECRET_KEY"),
		DataDir:     env("MAILSEND_DATA_DIR", "./data"),
		Relay: Relay{
			Host: os.Getenv("MAILSEND_RELAY_HOST"),
			User: os.Getenv("MAILSEND_RELAY_USER"),
			Pass: os.Getenv("MAILSEND_RELAY_PASS"),
			TLS:  env("MAILSEND_RELAY_TLS", "starttls"),
			SPF:  os.Getenv("MAILSEND_SPF"),
		},
	}
	if c.DatabaseURL == "" {
		return c, fmt.Errorf("MAILSEND_DATABASE_URL is not set")
	}
	c.BaseURL = strings.TrimRight(env("MAILSEND_BASE_URL", "https://"+c.Hostname), "/")
	for _, b := range []struct {
		name, def string
		to        *bool
	}{
		{"MAILSEND_ALLOW_PRIVATE_WEBHOOKS", "false", &c.AllowPrivateWebhooks},
		{"MAILSEND_DASHBOARD", "true", &c.Dashboard},
	} {
		v, err := strconv.ParseBool(env(b.name, b.def))
		if err != nil {
			return c, fmt.Errorf("%s must be true or false", b.name)
		}
		*b.to = v
	}
	switch c.Relay.TLS {
	case "starttls", "tls", "none":
	default:
		return c, fmt.Errorf("MAILSEND_RELAY_TLS must be starttls, tls or none, not %q", c.Relay.TLS)
	}
	var maxMB int
	for _, n := range []struct {
		name string
		def  int
		to   *int
	}{
		{"MAILSEND_RELAY_PORT", 587, &c.Relay.Port},
		{"MAILSEND_MAX_MESSAGE_MB", 25, &maxMB},
		{"MAILSEND_SENDS_PER_HOUR", 200, &c.SendsPerHour},
		{"MAILSEND_SENDS_PER_THREAD_HOUR", 20, &c.SendsPerThreadHour},
	} {
		v, err := strconv.Atoi(env(n.name, strconv.Itoa(n.def)))
		if err != nil || v < 0 {
			return c, fmt.Errorf("%s must be a whole number, 0 or more", n.name)
		}
		*n.to = v
	}
	if maxMB == 0 {
		return c, fmt.Errorf("MAILSEND_MAX_MESSAGE_MB must be at least 1")
	}
	c.MaxMessageBytes = int64(maxMB) << 20
	return c, nil
}

func env(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}
