// Command orc.man is the event-source chat server: conversations a person shares
// with a model and with registered sources, served over HTTP with a PWA on top.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"orc.man/internal/config"
	"orc.man/internal/model"
	"orc.man/internal/server"
	"orc.man/internal/store"
)

// ticketLogin adds the login this server does not have yet, and which is the
// reason it listens on loopback by default.
const ticketLogin = "single-user-login-e5a40d7f"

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
	cfg, err := configFromFlags(args)
	if err != nil {
		return err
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
// depend on global state.
func configFromFlags(args []string) (config.Config, error) {
	flags := flag.NewFlagSet("orc.man", flag.ContinueOnError)
	configPath := flags.String("config", "",
		"config file (default $"+config.EnvConfig+" or ~/.config/orc.man/config.yaml)")
	listen := flags.String("listen", "",
		"address to listen on, overriding the config file and $"+config.EnvListen)
	if err := flags.Parse(args); err != nil {
		return config.Config{}, err
	}
	return resolveConfig(*configPath, *listen)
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

	// The listener is opened here, not inside ListenAndServe, so a bind failure
	// is reported before anything claims the server is up, and so an address on
	// port 0 reports the port it actually got.
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Server.Listen, err)
	}

	srv := &http.Server{
		Handler:           newMux(cfg, dataDir, mc),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errs := make(chan error, 1)
	go func() {
		log.Printf("orc.man listening on %s: data dir %s, model %s", ln.Addr(), dataDir, cfg.Model.Default)
		errs <- srv.Serve(ln)
	}()

	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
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
// so the conversation store sits on exactly that directory. The /v1 routing is
// the server package's to register; main owns config, listen and shutdown and
// nothing else of the API.
func newMux(cfg config.Config, dataDir string, mc *model.Client) *http.ServeMux {
	mux := http.NewServeMux()
	server.New(store.New(dataDir), mc).Register(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, "hello from orc.man")
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "ok data_dir=%s model=%s\n", dataDir, cfg.Model.Default)
	})
	return mux
}
