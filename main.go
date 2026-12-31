// Command orc.man is the event-source chat server: conversations a person shares
// with a model and with registered sources, served over HTTP with a PWA on top.
package main

import (
	"bufio"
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

	"golang.org/x/crypto/bcrypt"

	"orc.man/internal/approvals"
	"orc.man/internal/auth"
	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/config"
	"orc.man/internal/delivery"
	"orc.man/internal/model"
	"orc.man/internal/orcai"
	"orc.man/internal/push"
	"orc.man/internal/server"
	"orc.man/internal/store"
	"orc.man/internal/timers"
)

// tokenUsage is every token subcommand, in one line, quoted into every
// refusal that could have been avoided by reading it.
const tokenUsage = "orc.man token mint <name> [-callback URL] | orc.man token list | orc.man token revoke <name>"

// passwdUsage is the login side of the command line: the one way a password
// becomes the bcrypt hash the config takes, so the clear text never has to be
// written into a file. The prompt note is in there because stdlib reads a
// terminal with echo on, and a person typing at a shell deserves to know
// before the password is on screen, not after.
const passwdUsage = "read -rs PASSWORD | orc.man passwd  (prints the bcrypt hash for auth.password_hash; " +
	"piping from `read -rs` keeps the terminal from echoing)"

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
// product is a line it prints exactly once — a minted token, a hashed
// password — and a test of "exactly once" has to see the printing. A bare
// orc.man still serves, so `devenv shell run` is unchanged; a first argument
// that is not a flag is the start of the `version`, `token` or `passwd`
// subcommand, and any other such word is refused rather than quietly served past.
func runWithOutput(out io.Writer, args []string) error {
	flags, err := parseFlags(args)
	if err != nil {
		return err
	}

	// `version` is a question about this file rather than about the deployment, so it is
	// answered before the configuration is read. A container that will not come up — a
	// mounted config with a key nobody recognises, a value that will not parse — is the one
	// someone asks "which build is that" about, and a command that needs the broken config
	// to load in order to say what it is does not answer.
	if !flags.healthcheck && len(flags.rest) > 0 && flags.rest[0] == "version" {
		return versionCommand(out)
	}

	cfg, err := resolveConfig(flags.configPath, flags.listen)
	if err != nil {
		return err
	}
	// The check asks a server that is already running; it opens no data dir and
	// takes no lock, so it can run beside the server it is checking.
	if flags.healthcheck {
		return healthCheck(cfg.Server.Listen)
	}
	rest := flags.rest
	if len(rest) > 0 {
		switch rest[0] {
		case "token":
			return tokenCommand(out, cfg, rest[1:])
		case "passwd":
			return passwdCommand(out, os.Stdin, rest[1:])
		default:
			return fmt.Errorf("unknown command %q: orc.man serves with no arguments, runs %s, runs %s, or runs %s",
				rest[0], tokenUsage, passwdUsage, versionUsage)
		}
	}

	// Which build this is, logged as the serve path begins — before the reachability check,
	// the data dir and the port, so a server that came up only to refuse says what it was on
	// the way out. The question a person reads `docker logs` to answer is "what was serving
	// when that went wrong" — which a tag is not an answer to, since two images can carry one
	// tag and neither is this file.
	//
	// The configuration above is the one thing it cannot cover: a container mounted with a
	// config this build does not recognise dies before the log line exists, and an exited
	// container cannot be asked anything — `docker exec` needs one that is up. `orc.man
	// version` is the answer for that case, the same line read off the file itself with no
	// config in the way, reached by overriding the entrypoint: `docker run --rm --entrypoint
	// /orc.man <image> version`.
	log.Printf("orc.man %s", versionLine())

	// What used to be a warning. A server others can reach — by its bind
	// address or through a proxy that trusts the address it forwards — is not
	// a server without a password, whatever it listens on.
	if err := refuseReachableWithoutAuth(cfg); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return serve(ctx, cfg)
}

// configFromFlags is the flag-plus-config plumbing in one call: parse, then resolve. The flag
// set is its own rather than the process default, so parsing does not depend on global state,
// and the second result says the process was asked to check a running server rather than to
// become one. Whatever sat past the flags is not returned.
//
// Nothing in the program comes to its configuration this way. `runWithOutput` parses and
// resolves in two steps because one command — `version` — has to be answered between them, about
// a binary whose configuration may be the thing that is broken. What is left here is the pair
// for a caller that does not care what sat past the flags, which today means the tests and nobody
// else: a reader looking for how the server comes to its configuration should read
// `runWithOutput`, not this.
func configFromFlags(args []string) (config.Config, bool, error) {
	parsed, err := parseFlags(args)
	if err != nil {
		return config.Config{}, false, err
	}
	cfg, err := resolveConfig(parsed.configPath, parsed.listen)
	if err != nil {
		return config.Config{}, false, err
	}
	return cfg, parsed.healthcheck, nil
}

// invocation is what the command line said, before any of it was resolved into a
// configuration. Split from the resolving because one command (`version`) is about the
// binary and wants an answer even when the configuration named on the command line, or
// found by default, is the thing that is broken.
type invocation struct {
	configPath  string
	listen      string
	healthcheck bool
	rest        []string
}

// parseFlags reads the flags. The flag set is its own rather than the process default,
// so parsing does not depend on global state, and it stops at the first non-flag word:
// that is where a subcommand begins.
func parseFlags(args []string) (invocation, error) {
	set := flag.NewFlagSet("orc.man", flag.ContinueOnError)
	configPath := set.String("config", "",
		"config file (default $"+config.EnvConfig+" or ~/.config/orc.man/config.yaml)")
	listen := set.String("listen", "",
		"address to listen on, overriding the config file and $"+config.EnvListen)
	healthcheck := set.Bool("healthcheck", false,
		"ask the running server's /health and exit 0, or exit 1 saying why")
	if err := set.Parse(args); err != nil {
		return invocation{}, err
	}
	return invocation{
		configPath:  *configPath,
		listen:      *listen,
		healthcheck: *healthcheck,
		rest:        set.Args(),
	}, nil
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

	// And so is delivery.attempts, which is now the whole of how long a delivery is
	// retried: a count outside its bounds is a mistake in a file, and either one —
	// negative, or past the ceiling the doubling needs a ceiling for — is refused
	// naming the key and the value rather than run as a shorter ladder than the one
	// that was written. Same place, same reason as the two above: before the data dir
	// is opened and before the router is asked anything.
	if err := delivery.CheckAttempts(cfg.Delivery.Attempts.RetriesOrDefault()); err != nil {
		return err
	}

	// And so are the two orc.ai keys, checked the same way and for the same
	// reason: an address that is not a URL, and a token file that is missing,
	// group-readable, or empty, are mistakes in files, and the person who has
	// to edit them reads the refusal naming the key or the file — before the
	// data dir is opened and before the router is asked anything. An unset
	// orcai.base_url is not a mistake and passes: that is orc.ai not being
	// configured, which gets its own startup line below rather than a refusal.
	if err := orcai.CheckConfig(cfg.OrcAI.BaseURL, cfg.OrcAI.TokenFile); err != nil {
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

	// The login, resolved before anything is opened or bound: a hash file that
	// cannot be read, or a hash that is not a hash, is a mistake in files, and
	// files get fixed from the line the server refuses to start with — not
	// from a login form that never accepts the password somebody typed.
	passwordHash, err := resolvePasswordHash(cfg)
	if err != nil {
		return err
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

	// The VAPID pair, loaded from where the config points or minted into the
	// data dir on first start. A file that is there and cannot be trusted is
	// refused the way tokens.json is: silently minting a new pair would
	// invalidate every subscription the old public key made, so the damage
	// names the file and the server waits for a human — and a fresh
	// deployment gets its key before the first browser can ask for it.
	pushKeys, err := push.LoadOrCreateKeys(cfg.Push.VapidKeyFile, dataDir)
	if err != nil {
		return err
	}

	// The orc.ai operator endpoint: the MCP endpoint the ticket tools call.
	// One line at start says where this server stands with it — not
	// configured, or configured and refused — because a person who later asks
	// the model to close a ticket and hears "no such tool" will look for
	// exactly that line, and it is said once, at the start, never per turn.
	// Neither case stops the chat: an orc.ai that is down may be back before
	// the next message, and a phone still needs the assistant it called;
	// what is missing are the ticket tools, and the line names them.
	var tickets *orcai.Client
	if strings.TrimSpace(cfg.OrcAI.BaseURL) == "" {
		log.Print("orc.man: orc.ai not configured (orcai.base_url is unset): the ticket tools are not offered")
	} else if tc, err := orcai.Connect(ctx, orcai.Config{BaseURL: cfg.OrcAI.BaseURL, TokenFile: cfg.OrcAI.TokenFile}); err != nil {
		log.Printf("orc.man: the orc.ai operator endpoint at %s could not be put to use: %v; the ticket tools are not offered",
			cfg.OrcAI.BaseURL, err)
	} else {
		tickets = tc
		// The turn's tools grow by exactly the commands the endpoint lists,
		// named as the endpoint names them; the getter is what keeps a later
		// refresh visible to the next turn without any restart.
		//
		// The projects are not listed here, which a reader of a startup log will
		// look for. They belong to orc.ai: it refuses a name that is not one by
		// printing the list, so a copy here would be a second answer to a question
		// the first one already answers better, and the one that can be wrong.
		mc.SetExtraTurnTools(tc.Tools)
		log.Printf("orc.man: orc.ai operator endpoint %s: %d ticket tools offered (orc.ai owns the project list; project_list says what it serves)",
			cfg.OrcAI.BaseURL, len(tc.Tools()))
	}

	// The listener is opened here, not inside ListenAndServe, so a bind failure
	// is reported before anything claims the server is up, and so an address on
	// port 0 reports the port it actually got.
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Server.Listen, err)
	}

	handler, notifier, pushNotifier, timerScheduler, askGate := newMux(cfg, dataDir, mc, tokens, strategy, passwordHash, pushKeys, tickets)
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

	// The push worker starts and stops with the server for the same reasons
	// the delivery loop does. Nothing waits on it: offers handed to its
	// channel while the listener is up are pushes that will go out; ones
	// handed over as it stops are notifications a restart does not owe —
	// the offer itself is in the conversation, which is where the answer to
	// a notification lives anyway.
	go pushNotifier.Run(runCtx)

	// The timer scheduler starts with the server for the same reasons the
	// delivery loop and the push worker do, and its start is load-bearing in
	// one more way: Run's first act is a tick, so a timer whose deadline
	// passed while the server was down rings on this start — against the
	// deadline stored in timers.json, not a fresh duration. A timer set and
	// due entirely while the process was down still rings once; one that had
	// time left keeps the time it had.
	go timerScheduler.Run(runCtx)

	// The approval gate starts with the server for the same reasons the timer
	// scheduler does — and its start is load-bearing in the same way: the
	// first act is recovery, so an ask that was allowed and whose call the old
	// process never finished says so in its conversation now. It is not sent
	// again: a write that may have landed does not get repeated on the
	// machine's own initiative. After that first walk the loop is the expiry
	// sweep, and an ask nobody answered goes stale on it — a line in the
	// conversation, not a silence.
	askGate.RecoverInterrupted()
	go askGate.Run(runCtx)

	errs := make(chan error, 1)
	go func() {
		// The compaction method is on this line because it is otherwise invisible until
		// the first conversation long enough to need it, which is the worst time to find
		// out which of the two a deployment has been running.
		// The VAPID path is on this line because it is the one push file a
		// person ends up looking for — the half a reverse proxy's TLS has to
		// match, the half to back up, the half to move with a data dir.
		log.Printf("orc.man listening on %s: data dir %s, model %s, compaction %s, push keys %s",
			ln.Addr(), dataDir, cfg.Model.Default, cfg.Compaction.Method, pushKeys.Path())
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

// refuseReachableWithoutAuth is the check that replaces the old no-login
// warning: a server that others can reach cannot start without a password.
//
// "Reachable" is two answers, because the VPS deployment is one of them:
// server.listen outside loopback is the obvious one, and server.trust_proxy_
// headers true is the one the bind address hides — behind a reverse proxy the
// app listens on 127.0.0.1 and is on the public internet, so the address it
// binds cannot be the test and the trust setting stands in for it.
//
// The error names the keys involved and the tool that fixes it, because the
// person editing the config is the reader this message exists for. A loopback
// start with no password is still allowed: that is `devenv shell run` with no
// config anywhere, one user sitting at the machine, and refusing it would
// trade the ticket's stated default for friction nobody asked for.
func refuseReachableWithoutAuth(cfg config.Config) error {
	if cfg.Auth.PasswordHash != "" || cfg.Auth.PasswordHashFile != "" {
		return nil
	}
	if cfg.Server.TrustProxyHeaders {
		return fmt.Errorf(
			"server.trust_proxy_headers is true, so this server answers to whoever the proxy forwards — "+
				"that is the public internet wearing the proxy's address, whatever server.listen (%s) binds.\n"+
				"A reachable orc.man needs a password: put a bcrypt hash in auth.password_hash, or in the file "+
				"auth.password_hash_file names (`%s`)",
			cfg.Server.Listen, passwdUsage)
	}
	if !isLoopback(cfg.Server.Listen) {
		return fmt.Errorf(
			"server.listen %s is not loopback, so whoever can reach that address is the one user.\n"+
				"A reachable orc.man needs a password: put a bcrypt hash in auth.password_hash, or in the file "+
				"auth.password_hash_file names (`%s`)",
			cfg.Server.Listen, passwdUsage)
	}
	return nil
}

// resolvePasswordHash reads the configured password hash into the form the
// server checks against: auth.password_hash as written, or the contents of
// the file auth.password_hash_file names, trimmed of the newline whatever
// wrote it left behind. A hash that is not bcrypt-shaped is refused here, at
// start and naming the key, rather than at the first login — a truncated paste
// into a config file is a mistake in a file, and files get fixed from start
// lines. Both keys set is refused too: two answers to "what is the password"
// is a question about the config, not a tie-break this server should make.
func resolvePasswordHash(cfg config.Config) (string, error) {
	if cfg.Auth.PasswordHash != "" && cfg.Auth.PasswordHashFile != "" {
		return "", errors.New("auth.password_hash and auth.password_hash_file are both set; " +
			"name the hash once — the value, or the file that holds it")
	}
	hash := cfg.Auth.PasswordHash
	source := "auth.password_hash"
	if cfg.Auth.PasswordHashFile != "" {
		body, err := os.ReadFile(cfg.Auth.PasswordHashFile)
		if err != nil {
			return "", fmt.Errorf("read auth.password_hash_file: %w", err)
		}
		hash = strings.TrimSpace(string(body))
		source = "auth.password_hash_file (" + cfg.Auth.PasswordHashFile + ")"
		if hash == "" {
			return "", fmt.Errorf("auth.password_hash_file %s holds no hash", cfg.Auth.PasswordHashFile)
		}
	}
	if hash == "" {
		return "", nil
	}
	if !auth.ValidHash(hash) {
		return "", fmt.Errorf("%s is not a bcrypt hash; `orc.man passwd` prints the hash to paste there", source)
	}
	return hash, nil
}

// passwdCommand is `orc.man passwd`: it reads a password and prints its bcrypt
// hash, which is the one value auth.password_hash takes. Nothing else is
// printed on the success path — the output line is for pasting, and for
// `orc.man passwd < pw` in a script — and the clear text passes through this
// process and nowhere else: not the config, not a log line, not a hash file.
//
// The password arrives on stdin. A terminal echoes, and stdlib offers no way
// around it; `read -rs pw | orc.man passwd` is the spelling that does not,
// which is why it is the usage line rather than a discovered affordance.
func passwdCommand(out io.Writer, in io.Reader, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("passwd takes no arguments: %s", passwdUsage)
	}
	if tf, ok := in.(*os.File); ok {
		if fi, err := tf.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintln(out, "Type the password, then Enter.")
			fmt.Fprintln(out, "This terminal echoes it; to keep it off the screen: "+passwdUsage)
		}
	}

	pw, err := readLine(in)
	if err != nil {
		return fmt.Errorf("read password: %w", err)
	}
	if pw == "" {
		return errors.New("passwd: no password was given (" + passwdUsage + ")")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	fmt.Fprintln(out, string(hash))
	return nil
}

// readLine reads one line and drops its line ending, whatever shape that
// ending had. Nothing else is trimmed: a password whose first or last
// character is a space is a password, and "trim" is what a config file's
// newline is, not what a person's boundary whitespace is.
func readLine(in io.Reader) (string, error) {
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", err
		}
		return "", nil // an empty stdin is an empty password, refused by the caller
	}
	return strings.TrimRight(scanner.Text(), "\r"), nil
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
// passwordHash is the resolved login hash — resolvePasswordHash's answer, empty
// when the config names none — and it is resolved by serve for the same reason
// strategy is: a config that cannot be trusted is refused before anything is
// opened.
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
func newMux(cfg config.Config, dataDir string, mc *model.Client, tokens *authz.Tokens,
	strategy compact.Strategy, passwordHash string, pushKeys *push.Keys,
	tickets *orcai.Client) (http.Handler, *delivery.Notifier, *push.Notifier, *timers.Scheduler, *approvals.Manager) {
	mux := http.NewServeMux()
	st := store.New(dataDir)
	notifier := delivery.New(st)
	notifier.Attempts = cfg.Delivery.Attempts.RetriesOrDefault()
	// The browser notifier over the same store and the same data dir: the
	// subscriptions join sessions.json and tokens.json at 0600, and the
	// sender pushes under the pair serve loaded or minted. The Run nobody
	// starts here is serve's; a test of the endpoints gets the notifier
	// wired and idle, the way it gets the delivery loop.
	pushNotifier := push.NewNotifier(st, push.NewRegistry(dataDir), push.NewSender(pushKeys, cfg.Push.Subject))
	// The timer scheduler over the same store and data dir: timers.json joins
	// sessions.json and push_subscriptions.json at 0600, and a fired timer
	// hands its notification to the same notifier an offer hands its push to.
	// The Run nobody starts here is serve's, the way the delivery loop's and
	// the push worker's are; a test of the endpoints gets it wired and idle,
	// so set_timer works and nothing rings by itself.
	timerScheduler := timers.New(dataDir, st)
	timerScheduler.Notify = pushNotifier.NotifyTimer
	// The change gate over the same store: a ticket call that changes anything
	// asks the person before it runs, and the ask lives in that conversation's
	// own meta — restart-proof, deleted with the conversation. The Run nobody
	// starts here is serve's, the way the delivery loop's and the timer
	// scheduler's are; a test of the endpoints gets the gate wired and idle.
	askGate := approvals.New(st, cfg.Approvals.AskExpiry.Std(), cfg.Approvals.NeverGrantable)
	srv := server.New(st, mc)
	srv.Timers = timerScheduler
	srv.Approvals = askGate
	// The gate's voice is the server's: expiry and interrupted-allow lines are
	// conversation prose, and the server is who writes conversation prose.
	askGate.OnExpired = srv.AnnounceExpired
	askGate.OnInterrupted = srv.AnnounceInterrupted
	// The ticket wiring, handed to the turn through the narrow TicketRunner
	// interface. The nil of the typed pointer is checked here rather than
	// stored as an interface's non-nil nil: no wiring, and a call naming a
	// ticket command reads the way a call to a never-offered function reads.
	if tickets != nil {
		srv.Tickets = tickets
	}
	srv.Tokens = tokens
	srv.Web = webFS
	srv.Deliver = notifier
	srv.Push = pushNotifier
	srv.PushKeys = pushKeys
	// The person's login beside the sources' tokens. passwordHash is what
	// resolvePasswordHash checked; empty is no login. The session table is
	// built either way — sessions.json lives beside tokens.json in the data
	// dir, and an empty one costs nothing until someone logs in.
	srv.PasswordHash = passwordHash
	srv.Sessions = auth.NewSessions(dataDir)
	srv.TrustProxyHeaders = cfg.Server.TrustProxyHeaders
	// A nil strategy is a caller that asked for no compaction, and the server then lets a
	// conversation grow, which is what it did before compaction existed.
	if strategy != nil {
		srv.Compact = compact.NewCompactor(st, strategy)
	}
	srv.Register(mux)
	// The scheme and the proxy-trust flag are on this line because the way to
	// notice a misconfigured start is one curl, before a hostname points at
	// the box: `scheme=http proxy_trust=false` answering a deployment meant to
	// sit behind a proxy says the config that loaded was not the one intended.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "ok data_dir=%s model=%s scheme=%s proxy_trust=%t\n",
			dataDir, cfg.Model.Default,
			server.RequestScheme(r, cfg.Server.TrustProxyHeaders), cfg.Server.TrustProxyHeaders)
	})
	return server.RejectDotSegments(mux), notifier, pushNotifier, timerScheduler, askGate
}
