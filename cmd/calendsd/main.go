// Command calendsd runs the CalDAV/CardDAV server against its Postgres
// database.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/migadu/calendsd/internal/adminapi"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/config"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
	"github.com/migadu/calendsd/internal/jobs"
	"github.com/migadu/calendsd/internal/logging"
	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/push"
	"github.com/migadu/calendsd/internal/server"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/version"
)

func main() {
	resolve := config.SharedServerFlags("Postgres DSN of the calendsd database (e.g. postgres://localhost/calserver); required unless -in-memory")
	addr := flag.String("addr", ":8080", "listen address")
	metricsAddr := flag.String("metrics-addr", "", "listen address for Prometheus /metrics (plain HTTP, no auth — bind loopback or a firewalled interface, e.g. 127.0.0.1:9464); empty disables")
	pprofAddr := flag.String("pprof-addr", "", "loopback listen address for Go's /debug/pprof profiles (e.g. 127.0.0.1:6060); empty disables")
	apiAddr := flag.String("api-addr", "", "listen address for the webmail contacts JSON API (plain HTTP, Basic auth with mailbox credentials via the same backend as DAV; loopback only, e.g. 127.0.0.1:8081); empty disables. Needs -db")
	tlsCert := flag.String("tls-cert", "", "path to a TLS certificate; enables HTTPS (Basic/Digest send credentials, so terminate TLS here or in front)")
	tlsKey := flag.String("tls-key", "", "path to the TLS private key (required with -tls-cert)")
	inMemory := flag.Bool("in-memory", false, "with no -db, serve a bare in-memory WebDAV tree with no authentication, for protocol test suites such as litmus; never for real use")
	showVersion := version.Flags()
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String("calendsd"))
		return
	}

	m, err := resolve()
	if err != nil {
		slog.Error("loading config", "err", err)
		os.Exit(1)
	}
	if err := logging.Setup(m.LogLevel); err != nil {
		slog.Error("configuring logging", "err", err)
		os.Exit(1)
	}
	if m.ConfigPath != "" {
		slog.Info("loaded config", "path", m.ConfigPath)
	}
	if err := checkStorageMode(m.DSN, *inMemory); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	addrV := m.Str("addr", *addr, m.File.Server.Addr)
	metricsAddrV := m.Str("metrics-addr", *metricsAddr, m.File.Server.MetricsAddr)
	pprofAddrV := m.Str("pprof-addr", *pprofAddr, m.File.Server.PprofAddr)
	if err := checkLoopback(pprofAddrV); err != nil {
		slog.Error("pprof_addr", "err", err)
		os.Exit(1)
	}
	apiAddrV := m.Str("api-addr", *apiAddr, m.File.Server.APIAddr)
	tlsCertV := m.Str("tls-cert", *tlsCert, m.File.Server.TLS.Cert)
	tlsKeyV := m.Str("tls-key", *tlsKey, m.File.Server.TLS.Key)

	// A nil Set is valid everywhere and records nothing, so all wiring below
	// is unconditional.
	var set *metrics.Set
	if metricsAddrV != "" {
		// version.Version surfaces as the calserver_build_info metric.
		set = metrics.New(version.Version)
		m.Server.Metrics = set
	}

	// A signal-cancelled context drives graceful shutdown of the HTTP server
	// and the WebDAV-Push worker (which holds a LISTEN connection).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var srv http.Handler
	var pushWorker *push.Worker
	var jobQueue *jobs.Queue
	var contactsAPI, accountAPI http.Handler
	var db *sql.DB
	// The account API has no flags: its token must not sit on a command
	// line. A listener without a token is refused here, before anything
	// starts, whether or not there is a database to serve it from.
	adminAPI := m.File.Server.AdminAPI
	adminAPIKey := adminAPI.APIKey
	if adminAPIKey == "" {
		adminAPIKey = os.Getenv("CALSERVER_ADMIN_API_KEY")
	}
	if adminAPI.Addr != "" && adminAPIKey == "" {
		slog.Error("[server.admin_api] addr is set but api_key is empty (and $CALSERVER_ADMIN_API_KEY is unset); the account API never runs without a token")
		os.Exit(1)
	}
	if m.DSN != "" {
		db, err = storage.OpenPool(m.DSN, m.DBPool)
		if err != nil {
			slog.Error("opening database", "err", err)
			os.Exit(1)
		}
		if err := db.Ping(); err != nil {
			slog.Error("connecting to database", "err", err)
			os.Exit(1)
		}
		set.RegisterDBStats(db)
		set.RegisterJobDepth(db)
		// The passwd-file is read here, not in Config.Validate: calctl panel
		// shares the config but never authenticates against the file, and
		// typically runs as a user that cannot read it.
		if m.Server.PasswdFile != "" {
			if err := auth.CheckPasswdFile(m.Server.PasswdFile); err != nil {
				slog.Error("reading passwd_file", "err", err)
				os.Exit(1)
			}
		}
		// Same line `calctl panel` logs: drift shows as a string diff.
		slog.Info("effective config", "config", m.Server.Canonical())
		built := server.Build(db, m.Server, m.DSN)
		srv, pushWorker, jobQueue = built.Handler, built.Worker, built.Queue
		if apiAddrV != "" {
			contactsAPI = built.ContactsAPI(db)
		}
		if adminAPI.Addr != "" {
			accountAPI, err = adminapi.New(&storage.AdminWrites{DB: db}, adminapi.Options{
				APIKey:        adminAPIKey,
				AllowedHosts:  adminAPI.AllowedHosts,
				RetentionDays: m.Server.RetentionDays,
				Sharing:       &storage.DomainPolicy{DB: db},
				Metrics:       set,
			})
			if err != nil {
				slog.Error("configuring the account API", "err", err)
				os.Exit(1)
			}
			accountAPI = server.WrapRecoverJSON(accountAPI)
		}
	} else {
		// Dead-property capable in-memory root, so WebDAV suites
		// (litmus props class) can exercise PROPPATCH.
		davSrv := dav.NewServer(m.Server.BaseURI, mock.NewPropCollection("root", nil))
		davSrv.Metrics = set
		slog.Warn("serving an in-memory WebDAV tree without authentication (-in-memory); for protocol test suites only", "addr", addrV)
		srv = server.WrapMetrics(server.WrapHealth(server.WrapRecover(serialize(davSrv)), nil), set, davSrv.BaseURI)
	}

	if metricsAddrV != "" {
		go serveMetrics(metricsAddrV, set)
	}
	if pprofAddrV != "" {
		go servePprof(pprofAddrV)
	}

	// background tracks what must finish before the process exits once ctx
	// is cancelled: the contacts API's drain, the push worker, the job queue.
	var background sync.WaitGroup

	// The webmail contacts API: its own loopback listener, sharing the DAV
	// server's database and credential backend, never mounted on the DAV
	// port. Needs the database — there is nothing to serve in-memory.
	switch {
	case apiAddrV != "" && contactsAPI == nil:
		slog.Warn("api-addr set but no database configured; the contacts API is not started", "addr", apiAddrV)
	case contactsAPI != nil:
		background.Add(1)
		go func() {
			defer background.Done()
			serveAPI(ctx, "contacts api", apiAddrV, contactsAPI)
		}()
	}

	// The account API: its own listener too, on the private network.
	switch {
	case adminAPI.Addr != "" && accountAPI == nil:
		slog.Warn("[server.admin_api] addr set but no database configured; the account API is not started", "addr", adminAPI.Addr)
	case accountAPI != nil:
		background.Add(1)
		go func() {
			defer background.Done()
			serveAPI(ctx, "account api", adminAPI.Addr, accountAPI)
		}()
	}

	// Deliver WebDAV-Push notifications in the background (advertisement and
	// registration already work through the plugin; this drives delivery).
	if pushWorker != nil {
		background.Add(1)
		go func() {
			defer background.Done()
			pushWorker.Run(ctx)
		}()
	}

	// Prune sync change rows older than [retention].change_log_days.
	if db != nil {
		if retention := config.ChangeLogRetention(m.File.Retention.ChangeLogDays); retention > 0 {
			background.Add(1)
			go func() {
				defer background.Done()
				storage.RunChangeLogPruner(ctx, db, retention, time.Hour)
			}()
		}
	}

	// Expire cross-domain share invitations nobody answered
	// (docs/cross-domain-sharing.md).
	if db != nil {
		background.Add(1)
		go func() {
			defer background.Done()
			storage.RunShareInvitationExpiry(ctx, db, time.Hour)
		}()
	}

	// Process durable scheduling sends (per-user retries + relay-native sends).
	// Start spawns its own goroutines and returns; the shared ctx stops it on
	// shutdown. Without this, enqueued sends would never run.
	if jobQueue != nil {
		jobQueue.Start(ctx)
		background.Add(1)
		go func() {
			defer background.Done()
			<-ctx.Done()
			jobQueue.Wait()
		}()
	}

	httpSrv := &http.Server{
		Addr:              addrV,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		// 300 s rather than 60: a whole-calendar export or a large import
		// PUT over a slow link was cut off mid-body. The per-request
		// deadline the server installs (server.RequestDeadline) is what
		// bounds the work behind a connection; these only bound the bytes.
		ReadTimeout:    server.RequestDeadline,
		WriteTimeout:   server.RequestDeadline,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20, // 1 MiB of request headers
	}

	tls := tlsCertV != "" || tlsKeyV != ""
	if tls && (tlsCertV == "" || tlsKeyV == "") {
		slog.Error("TLS requires both a certificate and a key (tls-cert/tls-key)")
		os.Exit(1)
	}

	// Shut the HTTP server down when a termination signal cancels ctx, so the
	// listener stops and the push worker's ctx (shared) unwinds its LISTEN
	// connection cleanly. ListenAndServe returns as soon as Shutdown starts;
	// shutDone closes once in-flight requests have drained.
	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			slog.Warn("graceful shutdown", "err", err)
		}
	}()

	ver, commit, built := version.Info()
	slog.Info("listening", "addr", addrV, "base_uri", m.Server.BaseURI, "db", m.DSN != "", "tls", tls,
		"version", ver, "commit", commit, "built", built)
	if tls {
		err = httpSrv.ListenAndServeTLS(tlsCertV, tlsKeyV)
	} else {
		err = httpSrv.ListenAndServe()
	}
	// A clean Shutdown returns ErrServerClosed from ListenAndServe; that is the
	// expected exit on SIGINT/SIGTERM, not a failure.
	if err != nil && err != http.ErrServerClosed {
		slog.Error("server exited", "err", err)
		os.Exit(1)
	}
	<-shutDone
	waitBackground(&background, 30*time.Second)
}

// waitBackground waits for the background services to finish after ctx is
// cancelled — running jobs settle, the push worker closes its connection —
// but no longer than limit, so one stuck send cannot hold the process.
func waitBackground(wg *sync.WaitGroup, limit time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
		slog.Warn("shutdown: background work still running; exiting anyway", "waited", limit)
	}
}

// serveAPI runs one of the side listeners (the contacts API, the account
// API) until ctx is cancelled, then shuts it down gracefully, returning once
// in-flight requests have drained. It exits the process on a bind failure,
// the same posture as the metrics listener: a configured listener that
// silently is not there is worse than a crash at startup.
func serveAPI(ctx context.Context, name, addr string, h http.Handler) {
	asrv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := asrv.Shutdown(shutCtx); err != nil {
			slog.Warn(name+" shutdown", "err", err)
		}
	}()
	slog.Info(name+" listening", "addr", addr)
	if err := asrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error(name+" server exited", "err", err)
		os.Exit(1)
	}
	<-shutDone
}

// serveMetrics runs the metrics listener. It exits the process on
// failure rather than log-and-continue: a monitoring endpoint that silently
// fails to come up is the one failure monitoring must not have.
func serveMetrics(addr string, set *metrics.Set) {
	msrv := &http.Server{
		Addr:              addr,
		Handler:           metricsMux(set),
		ReadHeaderTimeout: 15 * time.Second,
	}
	slog.Info("metrics listening", "addr", addr)
	if err := msrv.ListenAndServe(); err != nil {
		slog.Error("metrics server exited", "err", err)
		os.Exit(1)
	}
}

// metricsMux serves /metrics, and nothing else.
func metricsMux(set *metrics.Set) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", set.Handler())
	return mux
}

// pprofMux serves Go's profiles. pprof used to share the metrics listener,
// which deployments open to a monitoring host, and served
// /debug/pprof/cmdline, the process's argv with any DSN or token passed
// as a flag; now it has a loopback listener of its own, off by default,
// and no cmdline (review-2026-12 O2).
func pprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// servePprof runs the pprof listener, exiting the process on failure like
// serveMetrics.
func servePprof(addr string) {
	psrv := &http.Server{
		Addr:              addr,
		Handler:           pprofMux(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	slog.Info("pprof listening", "addr", addr)
	if err := psrv.ListenAndServe(); err != nil {
		slog.Error("pprof server exited", "err", err)
		os.Exit(1)
	}
}

// checkLoopback refuses a listen address that is not on a loopback
// interface; empty (disabled) passes.
func checkLoopback(addr string) error {
	if addr == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%q is not a loopback address", addr)
	}
	return nil
}

// checkStorageMode refuses to start without a database unless the
// in-memory test server was asked for by name. An empty DSN used to start
// it silently: no authentication, writable, on every interface, and
// /health answering ok (review-2026-12 O1).
func checkStorageMode(dsn string, inMemory bool) error {
	switch {
	case dsn == "" && !inMemory:
		return errors.New("no database configured: set -db (or dsn in the config file); -in-memory starts an unauthenticated test server instead")
	case dsn != "" && inMemory:
		return errors.New("-in-memory and a database DSN are both set; pick one")
	}
	return nil
}

// serialize runs one request at a time: the in-memory tree (dav/mock) has
// no locks, and concurrent writes to it can crash the process.
func serialize(next http.Handler) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		next.ServeHTTP(w, r)
	})
}
