// Command feedreader runs the feed reader: the HTTP UI and the polling
// scheduler, sharing one SQLite database.
//
// Usage:
//
//	feedreader [-config <file>] [-version] [-reset-admin]
//
// While no account exists (a new database, or one from before accounts),
// each start prints a one-time setup link to stderr, whatever the log
// level: whoever opens it creates the administrator account, which owns
// everything already stored. -reset-admin is the way back in after a
// forgotten administrator password: it clears that account's username and
// password and signs it out everywhere, keeping all its data, so that the
// next start prints a setup link again. It needs the server stopped and
// access to its data directory, which is the trust root anyway.
//
// Configuration comes from FR_* environment variables, optionally preceded by
// KEY=VALUE lines in the -config file; the environment wins. See .env.example.
//
// SIGINT or SIGTERM stops the process gracefully: in-flight HTTP requests and
// fetches (feeds, and video transcripts) are drained (each bounded by a
// timeout), then the database is closed. A second signal during the drain
// terminates the process immediately.
//
// Digest ingestion times, and the times the UI shows, are in the time zone
// named by the TZ environment variable, else the system's. The binary embeds
// the time zone database (time/tzdata), so TZ also works on hosts that have
// none; the startup log names the zone in use.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
	// The time zone database, for TZ on hosts without one: a CGO-free
	// static binary has nothing else to read it from there, and an unknown
	// zone silently falls back to UTC.
	_ "time/tzdata"

	"github.com/giacomomicoli/feedreader/internal/auth"
	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/fetch"
	"github.com/giacomomicoli/feedreader/internal/resolve"
	"github.com/giacomomicoli/feedreader/internal/sched"
	"github.com/giacomomicoli/feedreader/internal/store"
	"github.com/giacomomicoli/feedreader/internal/transcript"
	"github.com/giacomomicoli/feedreader/internal/web"
)

// HTTP server limits. They bound slow or abusive clients; the UI itself only
// sends small forms.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 64 << 10

	// requestTimeout is the deadline of every handler's context. Adding a
	// source fetches remote pages; the deadline makes such a handler give
	// up and answer with an inline error before writeTimeout silently cuts
	// the connection.
	requestTimeout = writeTimeout - 10*time.Second

	// shutdownTimeout bounds the graceful drain of in-flight HTTP requests.
	shutdownTimeout = 15 * time.Second

	// schedStopTimeout bounds the wait for the scheduler once it has been
	// told to stop. It is a budget of its own, not what the HTTP drain left
	// over: a slow request can use all of shutdownTimeout, and the
	// scheduler only needs a moment because its fetches are cancelled.
	schedStopTimeout = 5 * time.Second

	// dataDirPerm is used when the data directory has to be created.
	dataDirPerm = 0o750
)

// exitUsage is the exit status for command-line usage errors.
const exitUsage = 2

// usageError reports bad command-line arguments. The flag package has
// already printed the problem and the usage text when it is returned.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

// options are the parsed command-line flags.
type options struct {
	configFile  string
	showVersion bool
	resetAdmin  bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop() // restore the default action: a second signal kills the process
	}()
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err == nil {
		return
	}
	var ue usageError
	if errors.As(err, &ue) {
		os.Exit(exitUsage)
	}
	fmt.Fprintf(os.Stderr, "%s: %v\n", config.AppName, err)
	os.Exit(1)
}

// run parses args, loads the configuration and serves until ctx is done.
// It returns nil after a clean shutdown.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	opts, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if opts.showVersion {
		_, err := fmt.Fprintf(stdout, "%s %s\n", config.AppName, config.Version)
		return err
	}
	cfg, err := config.Load(opts.configFile)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	if opts.resetAdmin {
		return resetAdmin(ctx, cfg, stdout)
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)
	return serve(ctx, cfg, log, stderr)
}

// parseFlags parses the command line. -h yields flag.ErrHelp; anything
// invalid yields a usageError after printing the usage text to stderr.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	var opts options
	fs := flag.NewFlagSet(config.AppName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.configFile, "config", "", "read `file` (KEY=VALUE lines) before the FR_* environment variables")
	fs.BoolVar(&opts.showVersion, "version", false, "print the version and exit")
	fs.BoolVar(&opts.resetAdmin, "reset-admin", false,
		"clear the administrator's username and password, keeping its data, and exit (stop the server first)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: %s [-config <file>] [-version] [-reset-admin]\n\n", config.AppName)
		fmt.Fprintf(fs.Output(), "Self-hosted feed reader. Settings come from FR_* environment\n")
		fmt.Fprintf(fs.Output(), "variables (see .env.example); the environment overrides the config file.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, err
		}
		return opts, usageError{err}
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q", fs.Arg(0))
		fmt.Fprintln(fs.Output(), err)
		fs.Usage()
		return opts, usageError{err}
	}
	return opts, nil
}

// adminUserID is the administrator account: the first one, created by the
// setup flow.
const adminUserID = 1

// resetAdmin un-claims the administrator account so that the next start
// prints a setup link (see the package documentation).
func resetAdmin(ctx context.Context, cfg config.Config, stdout io.Writer) (err error) {
	if _, err := os.Stat(cfg.DBPath()); err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	st, err := store.OpenSQLite(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close database: %w", cerr))
		}
	}()
	if err := st.UnclaimUser(ctx, adminUserID); err != nil {
		return fmt.Errorf("reset the administrator: %w", err)
	}
	_, err = fmt.Fprintln(stdout, "The administrator account was reset; its data is kept. "+
		"Start the server and open the setup link it prints to choose a new username and password.")
	return err
}

// serve wires store, fetcher, scheduler, resolver and web UI, then runs the
// scheduler and the HTTP server until ctx is done or the server fails.
func serve(ctx context.Context, cfg config.Config, log *slog.Logger, stderr io.Writer) (err error) {
	if err := os.MkdirAll(cfg.DataDir, dataDirPerm); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	st, err := store.OpenSQLite(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close database: %w", cerr))
		}
	}()

	unclaimed, err := st.Unclaimed(ctx)
	if err != nil {
		return fmt.Errorf("check accounts: %w", err)
	}
	var setupToken string
	var setupDigest []byte
	if unclaimed {
		if setupToken, setupDigest, err = auth.NewToken(); err != nil {
			return err
		}
	}

	fetcher := fetch.New(cfg)
	scheduler := sched.New(st, fetcher, cfg, log.With("component", "sched"))
	handler, err := web.New(web.Deps{
		Config:       cfg,
		Store:        st,
		SetupToken:   setupDigest,
		Sched:        scheduler,
		Resolver:     resolve.New(scheduler.ResolveFetcher()),
		Log:          log.With("component", "web"),
		AllowedHosts: cfg.AllowedHosts,
	})
	if err != nil {
		return fmt.Errorf("build web UI: %w", err)
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := newHTTPServer(handler, log)

	// The scheduler outlives ctx until the HTTP server has drained, so
	// requests still in flight can trigger refreshes.
	schedCtx, stopSched := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSched()
	schedDone := runBackground(schedCtx, scheduler, transcript.New(fetcher), st, log)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	log.Info("feedreader started", "version", config.Version, "listen", "http://"+ln.Addr().String(),
		"db", cfg.DBPath(), "time_zone", timeZone(time.Now()), "transcripts", cfg.Transcripts,
		"youtube_fallback", cfg.YouTubeFallback, "signup", cfg.Signup,
		"fetch_private", fetchPrivate(cfg))
	if unclaimed {
		printSetupLink(stderr, ln.Addr(), setupToken)
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down", "reason", context.Cause(ctx))
	case err = <-serveErr:
		err = fmt.Errorf("http server: %w", err)
		log.Error("http server failed", "err", err)
	}
	err = errors.Join(err, shutdown(srv, stopSched, schedDone, shutdownTimeout, schedStopTimeout))
	if err == nil {
		log.Info("feedreader stopped")
	}
	return err
}

// timeZone names the time zone of now, which the startup log shows: that of
// digest ingestion times. It is the zone TZ names, "system" for the
// system's (TZ unset), or UTC, also when TZ names a zone that does not
// exist; with its abbreviation and offset from UTC at now.
func timeZone(now time.Time) string {
	name := now.Location().String()
	if name == "Local" {
		name = "system"
	}
	abbr, _ := now.Zone()
	return fmt.Sprintf("%s (%s, UTC%s)", name, abbr, now.Format("-07:00"))
}

// fetchPrivate names the effective private-address policy for the startup
// log, and whether FR_FETCH_PRIVATE set it or FR_SIGNUP implied it.
func fetchPrivate(cfg config.Config) string {
	mode := config.FetchPrivateAllow
	if cfg.DenyPrivateFetches() {
		mode = config.FetchPrivateDeny
	}
	if cfg.FetchPrivate == "" {
		return mode + " (from FR_SIGNUP=" + cfg.Signup + ")"
	}
	return mode
}

// printSetupLink writes the one-time setup link. It goes straight to
// stderr, not through the logger: FR_LOG_LEVEL=error must not hide it, and
// it is printed nowhere else. The code is in the URL fragment, which
// browsers never send, so it stays out of request and proxy logs.
func printSetupLink(w io.Writer, addr net.Addr, token string) {
	host := addr.String()
	if h, port, err := net.SplitHostPort(host); err == nil {
		if ip := net.ParseIP(h); ip == nil || ip.IsUnspecified() {
			host = net.JoinHostPort("localhost", port)
		}
	}
	fmt.Fprintf(w, "\nNo account exists yet. To create the administrator account, open:\n\n"+
		"    http://%s/setup#%s\n\n"+
		"Use the address you reach this server at, if it differs. The link works once,\n"+
		"and a new one is printed at every start until it is used.\n\n", host, token)
}

// purgeSessions deletes expired and idle sessions now and then until ctx
// is done.
func purgeSessions(ctx context.Context, st store.Accounts, log *slog.Logger) {
	policy := store.SessionPolicy{Idle: config.SessionIdle, Touch: config.SessionTouch}
	t := time.NewTicker(config.SessionPurgeInterval)
	defer t.Stop()
	for {
		if n, err := st.PurgeSessions(ctx, time.Now(), policy); err != nil && ctx.Err() == nil {
			log.Warn("could not purge expired sessions", "err", err)
		} else if n > 0 {
			log.Debug("purged expired sessions", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runBackground runs the scheduler and its transcript worker (fetching
// through tr) until ctx is done. The worker always runs, so the UI's switch
// can turn transcripts on without a restart; it makes no request while any
// switch is off (FR_TRANSCRIPTS, cfg.Transcripts, is one). The returned
// channel is closed once they and the session purge have returned, so
// shutdown waits for all of them before the database is closed.
func runBackground(ctx context.Context, scheduler *sched.Scheduler, tr sched.Transcriber, st store.Accounts, log *slog.Logger) <-chan struct{} {
	var wg sync.WaitGroup
	wg.Go(func() { purgeSessions(ctx, st, log) })
	wg.Go(func() {
		if err := scheduler.Run(ctx); err != nil {
			log.Error("scheduler failed", "err", err)
		}
	})
	wg.Go(func() {
		if err := scheduler.RunTranscripts(ctx, tr); err != nil {
			log.Error("transcript worker failed", "err", err)
		}
	})
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

// newHTTPServer returns the server with its timeouts and header limit.
func newHTTPServer(h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           withRequestTimeout(h, requestTimeout),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(log.With("component", "http").Handler(), slog.LevelWarn),
	}
}

// withRequestTimeout gives every request context a deadline of d.
func withRequestTimeout(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

// shutdown drains the HTTP server for up to httpBudget (then closes it),
// and only then stops the scheduler, so requests still in flight can trigger
// refreshes. It waits up to schedBudget, counted from the stop, for the
// scheduler's in-flight fetches to finish.
func shutdown(srv *http.Server, stopSched context.CancelFunc, schedDone <-chan struct{}, httpBudget, schedBudget time.Duration) error {
	var errs []error
	ctx, cancel := context.WithTimeout(context.Background(), httpBudget)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("http shutdown: %w", err))
		_ = srv.Close()
	}

	stopSched()
	timer := time.NewTimer(schedBudget)
	defer timer.Stop()
	select {
	case <-schedDone:
	case <-timer.C:
		errs = append(errs, fmt.Errorf("scheduler did not stop within %s", schedBudget))
	}
	return errors.Join(errs...)
}
