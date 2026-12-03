// Command cpa-sync keeps several CLIProxyAPI instances on one configuration.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	cpasync "github.com/CHIMOOO/cpa-sync"
	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/follower"
	"github.com/CHIMOOO/cpa-sync/internal/master"
	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	command := "run"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		command, args = args[0], args[1:]
	}
	var err error
	switch command {
	case "run":
		err = run(args)
	case "init":
		err = initConfig(args)
	case "info":
		err = info(args)
	case "version", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cpa-sync:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cpa-sync `+version+`

  cpa-sync run  -config /etc/cpa-sync/config.yaml   start the service
  cpa-sync init -mode master|follower -out FILE ...  write a settings file
  cpa-sync version

Run "cpa-sync init -h" for the init options.
`)
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	path := fs.String("config", "config.yaml", "settings file")
	_ = fs.Parse(args)

	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	auth := web.NewAuth(cfg.Password)
	var handler http.Handler
	var loop func(context.Context)
	switch cfg.Mode {
	case config.ModeMaster:
		m, err := master.New(cfg, version, cpasync.Installer)
		if err != nil {
			return err
		}
		handler, loop = m.Handler(auth), m.Run
	case config.ModeFollower:
		f, err := follower.New(cfg, version)
		if err != nil {
			return err
		}
		handler, loop = f.Handler(auth), f.Run
	}

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	serverErr := make(chan error, 1)
	go func() {
		log.Printf("cpa-sync %s (%s, node %q) listening on %s", version, cfg.Mode, cfg.NodeName, cfg.Listen)
		var err error
		if cfg.TLS.Cert != "" {
			err = server.ListenAndServeTLS(cfg.TLS.Cert, cfg.TLS.Key)
		} else {
			err = server.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()
	loopDone := make(chan struct{})
	go func() {
		loop(ctx)
		close(loopDone)
	}()

	select {
	case <-ctx.Done():
	case err := <-serverErr:
		stop()
		<-loopDone
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdown)
	<-loopDone
	return nil
}

// info prints what the installer shows at the end, one key=value per line.
func info(args []string) error {
	fs := flag.NewFlagSet("info", flag.ExitOnError)
	path := fs.String("config", "config.yaml", "settings file")
	_ = fs.Parse(args)
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	baseURL, key := cfg.CPAEndpoint()
	fmt.Printf("mode=%s\n", cfg.Mode)
	fmt.Printf("listen=%s\n", cfg.Listen)
	fmt.Printf("tls=%t\n", cfg.TLS.Cert != "")
	fmt.Printf("admin_password=%s\n", cfg.Password())
	fmt.Printf("cpa_url=%s\n", baseURL)
	fmt.Printf("cpa_configured=%t\n", baseURL != "" && key != "")
	fmt.Printf("public_url=%s\n", cfg.Master.PublicURL)
	fmt.Printf("master_url=%s\n", cfg.Follower.MasterURL)
	return nil
}

func initConfig(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	var opts config.InitOptions
	out := fs.String("out", "config.yaml", "settings file to write")
	force := fs.Bool("force", false, "overwrite an existing file")
	fs.StringVar(&opts.Mode, "mode", "", "master or follower")
	fs.StringVar(&opts.NodeName, "name", "", "node name shown on the master (default: host name)")
	fs.StringVar(&opts.Listen, "listen", "", "listen address (default :8320)")
	fs.StringVar(&opts.CPAURL, "cpa-url", "http://127.0.0.1:8317", "this server's CLIProxyAPI")
	fs.StringVar(&opts.CPAKey, "cpa-key", "", "this server's CPA management key (plaintext); may stay empty and be filled in on the web page")
	fs.StringVar(&opts.MasterURL, "master", "", "follower: the master's URL")
	fs.StringVar(&opts.SyncSecret, "secret", "", "shared sync secret (master: generated when empty)")
	fs.StringVar(&opts.AdminPassword, "admin-password", "", "web page password (generated when empty)")
	fs.StringVar(&opts.PublicURL, "public-url", "", "master: URL followers use to reach it")
	fs.StringVar(&opts.DataDir, "data-dir", "", "data directory (default: data next to the settings file)")
	_ = fs.Parse(args)

	if opts.Mode != config.ModeMaster && opts.Mode != config.ModeFollower {
		return errors.New("-mode must be master or follower")
	}
	if opts.Mode == config.ModeFollower && (opts.MasterURL == "" || opts.SyncSecret == "") {
		return errors.New("a follower needs -master and -secret from the master's page")
	}
	if opts.NodeName == "" {
		opts.NodeName, _ = os.Hostname()
	}
	if _, err := os.Stat(*out); err == nil && !*force {
		return fmt.Errorf("%s already exists; pass -force to overwrite", *out)
	}
	text, filled := config.Render(opts)
	if err := os.MkdirAll(filepath.Dir(*out), 0o700); err != nil {
		return err
	}
	if err := state.WriteFile(*out, []byte(text)); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", *out)
	fmt.Printf("admin_password: %s\n", filled.AdminPassword)
	if opts.Mode == config.ModeMaster {
		fmt.Printf("sync_secret:    %s\n", filled.SyncSecret)
	}
	if opts.CPAKey == "" {
		fmt.Println("cpa.management_key is empty: fill it in on the web page under 设置")
	}
	return nil
}
