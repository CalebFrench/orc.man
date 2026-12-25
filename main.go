// Command orc.man is the event-source chat server: conversations a person shares
// with a model and with registered sources, served over HTTP with a PWA on top.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/config"
	"orc.man/internal/delivery"
	"orc.man/internal/model"
	"orc.man/internal/server"
	"orc.man/internal/store"
)

// tokenUsage is every token subcommand, in one line, quoted into every
// refusal that could have been avoided by reading it.
const tokenUsage = "orc.man token mint <name> [-callback URL] | orc.man token list | orc.man token revoke <name>"

// ticketLogin adds the login this server does not have yet, and which is the
// reason it listens on loopback by default.
const ticketLogin = "single-user-login-e5a40d7f"

// webFS is the chat app: index.html, app.css, app.js, the manifest, the
// service worker and the icon, packed into the binary at build, so serving it
// needs no files on disk and no network. The server package roots its static
// handler on the web directory inside it (server.SiteDir) and can reach
// nothing else in here.
//
//go:embed web
var webFS embed.FS

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// -h and -help printed the usage; that is not a failure.
			os.Exit(0)
		}
		log.Fatalf("orc.man: %v", err)
	}
}

// run is main apart from the exit, so the lock on the data dir is released on
// every way out, including the one that ends in a fatal listen error. The
// arguments come in as a parameter, and the signal handling lives here rather
// than deeper down, so both are the caller's to drive in a test.
func run(args []string) error {
	return runWithOutput(os.Stdout, args)
}

// runWithOutput is run with stdout handed in, because one command's whole
// product is a line it prints exactly once — a minted token — and a test of
// "exactly once" has to see the printing. A bare orc.man still serves, so
// `devenv shell run` is unchanged; a first argument that is not a flag is the
// start of the `token` subcommand, and any other such word is refused rather
// than quietly served past.
func runWithOutput(out io.Writer, args []string) error {
	cfg, rest, healthcheck, err := configAndArgs(args)
	if err != nil {
		return err
	}
	// The check asks a server that is already running; it opens no data dir and
	// takes no lock, so it can run beside the server it is checking.
	if healthcheck {
		return healthCheck(cfg.Server.Listen)
	}
	if len(rest) > 0 {
		if rest[0] != "token" {
			return fmt.Errorf("unknown command %q: orc.man serves with no arguments, or runs %s",
				rest[0], tokenUsage)
		}
		return tokenCommand(out, cfg, rest[1:])
	}

	if warning := listenWarning(cfg.Server.Listen); warning != "" {
		log.Print(warning)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return serve(ctx, cfg)
}

// configFromFlags parses the command line and resolves the configuration. The
// flag set is its own rather than the process default, so parsing does not
// depend on global state. The second result says the process was asked to check a
// running server rather than to become one.
func configFromFlags(args []string) (config.Config, bool, error) {
	cfg, _, healthcheck, err := configAndArgs(args)
	return cfg, healthcheck, err
}

// configAndArgs resolves the configuration and hands back whatever arguments
// sat past the flags: the flag set stops at the first non-flag word, which is
// where a subcommand begins and the flags end. The bool says the -healthcheck
// flag was given: a probe of a running server, not a server to become.
func configAndArgs(args []string) (config.Config, []string, bool, error) {
	flags := flag.NewFlagSet("orc.man", flag.ContinueOnError)
	configPath := flags.String("config", "",
		"config file (default $"+config.EnvConfig+" or ~/.config/orc.man/config.yaml)")
	listen := flags.String("listen", "",
		"address to listen on, overriding the config file and $"+config.EnvListen)
	healthcheck := flags.Bool("healthcheck", false,
		"ask the running server's /health and exit 0, or exit 1 saying why")
	if err := flags.Parse(args); err != nil {
		return config.Config{}, nil, false, err
	}
	cfg, err := resolveConfig(*configPath, *listen)
	if err != nil {
		return config.Config{}, nil, false, err
	}
	return cfg, flags.Args(), *healthcheck, nil
}

// tokenCommand is orc.man token list, mint and revoke, run against the data
// dir the configuration names. None of the three takes the data dir's lock:
// minting a token is exactly the thing you do while the server runs, and the
// server re-reads tokens.json when it verifies, so a mint or a revoke here
// reaches the running server on its next request.
func tokenCommand(out io.Writer, cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New(tokenUsage)
	}
	tokens := authz.NewTokens(cfg.Server.DataDir)

	switch args[0] {
	case "mint":
		name, callback, err := parseMintArgs(args[1:])
		if err != nil {
			return err
		}
		secret, err := tokens.Mint(name, callback)
		if err != nil {
			return err
		}
		// The one and only printing of this token. tokens.json holds its
		// SHA-256 hash and not it; no list, log line or error anywhere in the
		// program repeats it. If this write fails the token is issued but
		// unprintable — lost, like one dropped on the floor, which is what
		// revoke and a fresh mint are for.
		fmt.Fprintln(out, secret)
		return nil
	case "list":
		if len(args) != 1 {
			return fmt.Errorf("token list takes no arguments, got %q: %s",
				strings.Join(args[1:], " "), tokenUsage)
		}
		return printTokenList(out, tokens)
	case "revoke":
		if len(args) != 2 {
			return fmt.Errorf("token revoke takes exactly one name: %s", tokenUsage)
		}
		if err := tokens.Revoke(args[1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "revoked %s\n", args[1])
		return nil
	default:
		return fmt.Errorf("unknown token command %q: %s", args[0], tokenUsage)
	}
}

// parseMintArgs takes what followed `token mint` and finds the one name and
// the optional -callback URL, in either order — `mint <name> [-callback URL]`
// is the spelling the ticket asks for, and stdlib flag would stop at the name
// and never see a flag behind it.
func parseMintArgs(args []string) (name, callback string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-callback" || a == "--callback":
			if i+1 >= len(args) {
				return "", "", fmt.Errorf("-callback needs a URL: %s", tokenUsage)
			}
			i++
			callback = args[i]
		case strings.HasPrefix(a, "-callback=") || strings.HasPrefix(a, "--callback="):
			callback = strings.SplitN(a, "=", 2)[1]
		case strings.HasPrefix(a, "-"):
			return "", "", fmt.Errorf("unknown flag %q on token mint: %s", a, tokenUsage)
		default:
			if name != "" {
				return "", "", fmt.Errorf("token mint takes one name, got %q and %q: %s", name, a, tokenUsage)
			}
			name = a
		}
	}
	if name == "" {
		return "", "", fmt.Errorf("token mint needs a name: %s", tokenUsage)
	}
	return name, callback, nil
}

// printTokenList shows what `token list` owes — name, callback, created, last
// used — and nothing else: never a hash, never a prefix, never a token.
func printTokenList(out io.Writer, tokens *authz.Tokens) error {
	list, err := tokens.Load()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "no tokens yet: mint one with `orc.man token mint <name> [-callback URL]`")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tCALLBACK\tCREATED\tLAST USED")
	for _, t := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			t.Name, orDash(t.Callback), stampTime(t.Created), stampTime(t.LastUsed))
	}
	return w.Flush()
}

// orDash renders an empty optional column as a dash, so a table row never
// reads as a missing value.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// stampTime is a token timestamp in the list: UTC, to the second, and a dash
// for a token that has never been used.
func stampTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// healthCheckTimeout sits under the Dockerfile's HEALTHCHECK --timeout, so the
// reason a check failed is this error and not docker killing a slow probe.
const healthCheckTimeout = 2 * time.Second

// healthCheck is the container's HEALTHCHECK: one GET /health, made by the same
// binary under the same config, so a check that passes means the listener the
// config asked for is answering on it. The scratch image carries no curl and no
// shell to run it in, which is why the check is a flag on the server rather than
// a line in the Dockerfile.
func healthCheck(listenAddr string) error {
	url, err := healthURL(listenAddr)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: healthCheckTimeout}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("health check %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check %s: status %d, want 200", url, resp.StatusCode)
	}
	return nil
}

// healthURL turns the address the server is configured to listen on into the URL
// of its /health. A wildcard binds every address, loopback included, so those go
// to 127.0.0.1: the one address the check reaches without depending on the
// container's name, its IP or /etc/hosts. Anything specific is asked where it
// listens, so a check cannot pass against a server bound elsewhere.
func healthURL(listenAddr string) (string, error) {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "", fmt.Errorf("health check: listen address %q: %w", listenAddr, err)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/health", nil
}

// serve opens the data dir and serves until ctx is done, releasing the lock on
// every way out: the clean shutdown, the listen error that never got to accept a
// request, and anything that ends the serve.
func serve(ctx context.Context, cfg config.Config) error {
	// The model wiring is checked before anything is opened or bound: a router with
	// no address, a model with no name and a call with no deadline are all
	// mistakes in a config file, and the person who has to edit one should hear
	// about it as the server refuses to start, naming the key, and not as the first
	// message somebody posts failing with a 502.
	mc, err := modelClient(cfg)
	if err != nil {
		return err
	}

	// And so is compaction.method, checked the same way and for the same reason: a method
	// nobody wrote is not a key that gets to run as some other method, and the error names
	// the key and the two values it takes. It is checked before the data dir is opened and
	// before the router is asked anything, because it is a mistake in a file and the person
	// who has to edit that file should read it once, at startup.
	strategy, err := compact.NewStrategy(cfg.Compaction.Method, mc)
	if err != nil {
		return err
	}

	// And if the router is there to be asked, it is asked whether it carries the
	// default model with a context length on its entry. A router that does not
	// answer at boot is not a mistake in a file — it may be restarting after this
	// one, or be reachable only later — so silence is allowed past, and the same
	// question is asked again of every call, where the answer is a failed turn.
	if err := mc.CheckAtStart(ctx); err != nil {
		return fmt.Errorf("start with model.default %q: %w", cfg.Model.Default, err)
	}

	dataDir, release, err := openDataDir(cfg.Server.DataDir)
	if err != nil {
		return err
	}
	defer release()

	// A tokens.json the server cannot trust is not a server: refuse at start,
	// naming the file, rather than serve sources on whatever half of it parsed.
	// The check costs one read, and after this the server never trusts the
	// file blindly either — every verification reads it afresh.
	tokens := authz.NewTokens(dataDir)
	if _, err := tokens.Load(); err != nil {
		return err
	}

	// The listener is opened here, not inside ListenAndServe, so a bind failure
	// is reported before anything claims the server is up, and so an address on
	// port 0 reports the port it actually got.
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Server.Listen, err)
	}

	handler, notifier := newMux(cfg, dataDir, mc, tokens, strategy)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	// The delivery loop starts with the server and stops with it: answers answered
	// while it was down are attempted on its first walk, and answers answered
	// after its last are attempted by the next process, because the pending
	// records are meta state and not goroutines. Bounded by the per-request
	// timeout, like everything else about it: `docker stop`'s ten seconds still
	// close the listener first.
	runCtx, stopDelivering := context.WithCancel(ctx)
	defer stopDelivering()
	go notifier.Run(runCtx)

	errs := make(chan error, 1)
	go func() {
		// The compaction method is on this line because it is otherwise invisible until
		// the first conversation long enough to need it, which is the worst time to find
		// out which of the two a deployment has been running.
		log.Printf("orc.man listening on %s: data dir %s, model %s, compaction %s",
			ln.Addr(), dataDir, cfg.Model.Default, cfg.Compaction.Method)
		errs <- srv.Serve(ln)
	}()

	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-ctx.Done():
		// Two lines, because the reader is standing outside a container: `docker stop`
		// signals the process and waits ten seconds before it kills it, and `docker logs`
		// is the only place to see which of the two happened. The first line says the
		// signal reached this process; the second says the drain finished and how long it
		// took, with the `shutdown: ...` line above it naming a request still in flight
		// when the budget ran out. A container killed mid-drain leaves the first line
		// without the second.
		log.Print("orc.man shutting down")
		started := time.Now()
		// Five seconds of the container's ten, so an in-flight request finishes here
		// rather than being cut off at the kill.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
		log.Printf("orc.man stopped in %s", time.Since(started))
	}
	return nil
}

// resolveConfig layers the sources for every key: this flag, then the
// environment, then the config file, then the built-in default. config.Load
// covers file, environment and defaults; the flag lands on top here.
func resolveConfig(configPath, listenFlag string) (config.Config, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return config.Config{}, err
	}
	if listenFlag != "" {
		cfg.Server.Listen = listenFlag
	}
	return cfg, nil
}

// listenWarning is the warning for an address beyond loopback, and "" for an
// address on loopback. There is no login yet, so anything reachable from another
// machine is open to whoever can reach it.
func listenWarning(addr string) string {
	if isLoopback(addr) {
		return ""
	}
	return fmt.Sprintf(
		"listening on %s, which is not loopback: orc.man has no auth and no login yet, "+
			"so whoever can reach that address is the one user. Ticket %s adds the login.",
		addr, ticketLogin)
}

// isLoopback reports whether addr can only be reached from this host. An empty
// host, as in ":8090", is every interface and so is not loopback.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// modelClient wires the model package to the configuration. Every value it hands
// over is config's: the router address and its key, the default model, the system
// prompt, the timeout, the working window. Nothing here names a host or a model,
// and nothing here is optional at runtime — model.New says which key is missing by
// name, and serve passes that error straight out.
func modelClient(cfg config.Config) (*model.Client, error) {
	return model.New(model.Config{
		BaseURL:          cfg.Router.BaseURL,
		APIKey:           cfg.Router.APIKey,
		Model:            cfg.Model.Default,
		SystemPrompt:     cfg.Model.SystemPrompt,
		Timeout:          cfg.Model.Timeout.Std(),
		MaxContextTokens: cfg.Model.MaxContextTokens,
	})
}

// newMux is the HTTP surface. dataDir is the one already opened and locked, so
// /health reports what the process actually has, not what config asked for, and
// so the conversation store sits on exactly that directory — as does the token
// table, which is loaded and handed to the server rather than opened per
// request. The /v1 routing and the embedded page are the server package's to
// register; main owns config, listen and shutdown and nothing else of the API.
//
// strategy is the resolved compaction.method, and it is resolved by serve rather than
// here because serve is where a config is refused before it has opened anything. One
// store is built for both the endpoints and the cut-overs: two Store values over one
// directory would be two sets of in-memory locks over one set of logs.
//
// The notifier the endpoints hand answers to comes back alongside the handler, over
// that same store — serve starts it and stops it with the process. It is returned
// rather than started here because newMux assembles a surface and starts nothing:
// a test of the endpoints gets the loop wired but idle, and attempts only what a
// test walks it through.
//
// The mux comes back wrapped in server.RejectDotSegments, and the wrap belongs
// here rather than inside Register because that is where the whole surface is
// assembled: a path carrying "." or ".." is refused before ServeMux can clean
// it into the path of something else and redirect — see static.go.
func newMux(cfg config.Config, dataDir string, mc *model.Client, tokens *authz.Tokens, strategy compact.Strategy) (http.Handler, *delivery.Notifier) {
	mux := http.NewServeMux()
	st := store.New(dataDir)
	notifier := delivery.New(st)
	notifier.Window = cfg.Delivery.Window.Std()
	srv := server.New(st, mc)
	srv.Tokens = tokens
	srv.Web = webFS
	srv.Deliver = notifier
	// A nil strategy is a caller that asked for no compaction, and the server then lets a
	// conversation grow, which is what it did before compaction existed.
	if strategy != nil {
		srv.Compact = compact.NewCompactor(st, strategy)
	}
	srv.Register(mux)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "ok data_dir=%s model=%s\n", dataDir, cfg.Model.Default)
	})
	return server.RejectDotSegments(mux), notifier
}
