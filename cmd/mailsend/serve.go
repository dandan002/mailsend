package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/emersion/go-smtp"
	"golang.org/x/net/netutil"

	"github.com/dandan002/mailsend/internal/api"
	"github.com/dandan002/mailsend/internal/config"
	"github.com/dandan002/mailsend/internal/dns"
	"github.com/dandan002/mailsend/internal/inbound"
	"github.com/dandan002/mailsend/internal/outbound"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
	"github.com/dandan002/mailsend/internal/webhook"
)

// Each may hold a whole email in memory.
const maxSMTPConnections = 100

func serve(ctx context.Context, cfg config.Config, st *store.Store, box *secret.Box) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	sender := outbound.New(cfg, st, log)
	hooks := webhook.New(cfg, st, box, log)
	a := api.New(cfg, st, box, sender.Wake, log)
	in, err := inbound.New(cfg, st, net.DefaultResolver, log)
	if err != nil {
		return err
	}
	web := &http.Server{
		Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 10 * time.Minute, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	webListener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return err
	}
	smtpListener, err := net.Listen("tcp", cfg.SMTPAddr)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	wg.Go(func() { a.Run(ctx, hooks.Wake) })
	wg.Go(func() { hooks.Run(ctx) })
	wg.Go(func() { verifyDomains(ctx, cfg, st, log) })
	if cfg.Relay.Enabled() {
		wg.Go(func() { sender.Run(ctx) })
	} else {
		log.Warn("MAILSEND_RELAY_HOST isn't set, so agents can receive mail but not send it")
	}
	failed := make(chan error, 2)
	go func() {
		if err := web.Serve(webListener); !errors.Is(err, http.ErrServerClosed) {
			failed <- fmt.Errorf("http: %w", err)
		}
	}()
	go func() {
		if err := in.Serve(netutil.LimitListener(smtpListener, maxSMTPConnections)); err != nil && !errors.Is(err, smtp.ErrServerClosed) {
			failed <- fmt.Errorf("smtp: %w", err)
		}
	}()
	log.Info("mailsend is running", "http", cfg.HTTPAddr, "smtp", cfg.SMTPAddr, "url", cfg.BaseURL)

	select {
	case err = <-failed:
	case <-ctx.Done():
	}
	stop()
	log.Info("stopping")
	grace, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	web.Shutdown(grace)
	in.Shutdown(grace)
	in.Close()
	wg.Wait()
	return err
}

// verifyDomains keeps looking for the DNS records of domains that aren't verified yet.
func verifyDomains(ctx context.Context, cfg config.Config, st *store.Store, log *slog.Logger) {
	for {
		ds, err := st.UnverifiedDomains(ctx)
		if err != nil && ctx.Err() == nil {
			log.Error("reading unverified domains", "err", err)
		}
		for _, d := range ds {
			if _, ok := dns.CheckAll(ctx, &dns.Net{}, d, cfg); !ok {
				continue
			}
			if err := st.MarkVerified(ctx, d.ID); err != nil {
				log.Warn("can't verify a domain", "domain", d.Name, "err", err)
				continue
			}
			log.Info("verified a domain", "domain", d.Name)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Minute):
		}
	}
}
