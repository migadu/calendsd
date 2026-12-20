// Command calendsd runs the CalDAV/CardDAV server against its Postgres
// database.
package main

import (
	"context"
	"crypto/tls"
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

	// Every listener is bound before any background work starts: a taken
	// port or a bad TLS key used to exit after the job queue had claimed
	// sends, which then sat until reclaim and could go out twice
	// (review-2026-12 O7).
	tlsOn := tlsCertV != "" || tlsKeyV != ""
	if tlsOn && (tlsCertV == "" || tlsKeyV == "") {
		slog.Error("TLS requires both a certificate and a key (tls-cert/tls-key)")
		os.Exit(1)
	}
	httpSrv := &http.Server{
		Addr:              addrV,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		// 300 s rather than 60: a whole-calendar export or a large import
		// PUT over a slow link was cut off mid-body. The per-request
		// deadline the server installs (server.RequestDeadline) is what
		// bounds the work behind a connection; these only bound the bytes.
		ReadTimeout:    m.Server.RequestTimeoutOrDefault(),
		WriteTimeout:   m.Server.RequestTimeoutOrDefault(),
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20, // 1 MiB of request headers
	}
	if tlsOn {
		cert, err := tls.LoadX509KeyPair(tlsCertV, tlsKeyV)
		if err != nil {
			slog.Error("loading the TLS certificate", "err", err)
			os.Exit(1)
		}
		httpSrv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	listeners := []*listener{{name: "dav", srv: httpSrv, tls: tlsOn}}
	if metricsAddrV != "" {
		listeners = append(listeners, &listener{name: "metrics", srv: &http.Server{
			Addr: metricsAddrV, Handler: metricsMux(set), ReadHeaderTimeout: 15 * time.Second}})
	}
	if pprofAddrV != "" {
		listeners = append(listeners, &listener{name: "pprof", srv: &http.Server{
			Addr: pprofAddrV, Handler: pprofMux(), ReadHeaderTimeout: 15 * time.Second}})
	}
	// The webmail contacts API: its own loopback listener, sharing the DAV
	// server's database and credential backend, never mounted on the DAV
	// port. Needs the database — there is nothing to serve in-memory.
	switch {
	case apiAddrV != "" && contactsAPI == nil:
		slog.Warn("api-addr set but no database configured; the contacts API is not started", "addr", apiAddrV)
	case contactsAPI != nil:
		listeners = append(listeners, &listener{name: "contacts api", srv: apiServer(apiAddrV, contactsAPI)})
	}
	// The account API: its own listener too, on the private network.
	switch {
	case adminAPI.Addr != "" && accountAPI == nil:
		slog.Warn("[server.admin_api] addr set but no database configured; the account API is not started", "addr", adminAPI.Addr)
	case accountAPI != nil:
		listeners = append(listeners, &listener{name: "account api", srv: apiServer(adminAPI.Addr, accountAPI)})
	}
	if err := bindAll(listeners); err != nil {
		slog.Error("binding listeners", "err", err)
		os.Exit(1)
	}

	// background tracks what must finish before the process exits once ctx
	// is cancelled: the push worker, the pruners, the job queue.
	var background sync.WaitGroup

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

	ver, commit, built := version.Info()
	slog.Info("listening", "addr", addrV, "base_uri", m.Server.BaseURI, "db", m.DSN != "", "tls", tlsOn,
		"version", ver, "commit", commit, "built", built)
	// A listener failing while serving stops the process through ctx, like
	// a signal, so the others drain and the background work settles, and
	// then exits non-zero; side listeners used to os.Exit from their
	// goroutines.
	failed := serveAll(ctx, listeners)
	exitCode := 0
	select {
	case <-ctx.Done():
	case err := <-failed:
		slog.Error("listener failed; shutting down", "err", err)
		exitCode = 1
		stop()
	}
	shutdownAll(listeners, 10*time.Second)
	waitBackground(&background, 30*time.Second)
	if exitCode != 0 {
		os.Exit(exitCode)
	}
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

// listener is one of calendsd's HTTP listeners, bound by bindAll before it
// serves.
type listener struct {
	name string
	srv  *http.Server
	tls  bool // serve TLS with srv.TLSConfig
	ln   net.Listener
	done chan struct{} // closed once Serve has returned
}

// apiServer is the HTTP server of a side listener (the contacts API, the
// account API).
func apiServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

// bindAll binds every listener's address, or none: on a failure it closes
// those it bound and names the one that failed.
func bindAll(ls []*listener) error {
	for i, l := range ls {
		ln, err := net.Listen("tcp", l.srv.Addr)
		if err != nil {
			for _, bound := range ls[:i] {
				bound.ln.Close()
				bound.ln = nil
			}
			return fmt.Errorf("%s listener on %s: %w", l.name, l.srv.Addr, err)
		}
		l.ln = ln
	}
	return nil
}

// serveAll serves every bound listener on its own goroutine. The channel
// receives the first error a listener stops with other than a shutdown.
func serveAll(ctx context.Context, ls []*listener) <-chan error {
	failed := make(chan error, len(ls))
	for _, l := range ls {
		l.done = make(chan struct{})
		if l.name != "dav" {
			slog.Info(l.name+" listening", "addr", l.ln.Addr().String())
		}
		go func() {
			defer close(l.done)
			var err error
			if l.tls {
				err = l.srv.ServeTLS(l.ln, "", "")
			} else {
				err = l.srv.Serve(l.ln)
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) && ctx.Err() == nil {
				failed <- fmt.Errorf("%s listener: %w", l.name, err)
			}
		}()
	}
	return failed
}

// shutdownAll stops every listener gracefully, together, waiting up to
// limit for in-flight requests to drain.
func shutdownAll(ls []*listener, limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var wg sync.WaitGroup
	for _, l := range ls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.srv.Shutdown(ctx); err != nil {
				slog.Warn(l.name+" shutdown", "err", err)
			}
			if l.done != nil {
				<-l.done
			}
		}()
	}
	wg.Wait()
}
