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
	"github.com/dandan002/mailsend/internal/dashboard"
	"github.com/dandan002/mailsend/internal/dns"
	"github.com/dandan002/mailsend/internal/inbound"
	"github.com/dandan002/mailsend/internal/outbound"
	"github.com/dandan002/mailsend/internal/relay"
	"github.com/dandan002/mailsend/internal/secret"
	"github.com/dandan002/mailsend/internal/store"
	"github.com/dandan002/mailsend/internal/webhook"
)

// Each may hold a whole email in memory.
const maxSMTPConnections = 100

func serve(ctx context.Context, cfg config.Config, st *store.Store, box *secret.Box, sending *relay.Source) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	sender := outbound.New(cfg.Hostname, sending.Get, st, log)
	hooks := webhook.New(cfg, st, box, log)
	a := api.New(cfg, sending.Get, st, box, sender.Wake, log)
	in, err := inbound.New(cfg, st, net.DefaultResolver, log)
	if err != nil {
		return err
	}
	org, err := st.Org(ctx, "default")
	if err != nil {
		return err
	}
	resolver := &dns.Net{}
	handler := a.Handler()
	if cfg.Dashboard {
		handler = dashboard.New(cfg, org, sending, st, box, a, resolver, sender.Wake, log).Handler(handler)
	}
	web := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 10 * time.Minute, IdleTimeout: 2 * time.Minute,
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
	wg.Go(func() { verifyDomains(ctx, cfg, sending, resolver, st, log) })
	wg.Go(func() { sending.Run(ctx, log) })
	wg.Go(func() { sender.Run(ctx) })
	if !sending.Get().Enabled() {
		log.Warn("no sending service is set up, so agents can receive mail but not send it")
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

// verifyDomains keeps looking for the DNS records of domains that aren't verified yet, and now and then at the others'.
func verifyDomains(ctx context.Context, cfg config.Config, sending *relay.Source, resolver *dns.Net, st *store.Store, log *slog.Logger) {
	for {
		ds, err := st.UnverifiedDomains(ctx)
		if err != nil && ctx.Err() == nil {
			log.Error("reading unverified domains", "err", err)
		}
		for _, d := range ds {
			if _, ok := dns.CheckAll(ctx, resolver, d, cfg.Hostname, sending.Get()); !ok {
				continue
			}
			if err := st.MarkVerified(ctx, d.ID); err != nil {
				log.Warn("can't verify a domain", "domain", d.Name, "err", err)
				continue
			}
			log.Info("verified a domain", "domain", d.Name)
		}
		// A server only this machine can reach has no use for DNS.
		if cfg.Hostname != "localhost" {
			ds, err := st.DomainsToRecheck(ctx)
			if err != nil && ctx.Err() == nil {
				log.Error("reading domains to check again", "err", err)
			}
			for _, d := range ds {
				checks, _ := dns.CheckAll(ctx, resolver, d, cfg.Hostname, sending.Get())
				wrong, known := dns.Wrong(checks)
				if !known {
					continue
				}
				if wrong > d.RecordsWrong {
					log.Warn("a domain's DNS records aren't right any more", "domain", d.Name, "wrong", wrong)
				}
				if err := st.SetRecordsWrong(ctx, d.ID, wrong); err != nil && ctx.Err() == nil {
					log.Error("saving what a domain's records are like", "err", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Minute):
		}
	}
}
