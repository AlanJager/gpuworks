// fake-modelhub is a test-only stand-in for Hugging Face and ModelScope that
// a real-host test run points the platform at: it serves the model
// repositories under a directory with the requests, answers and errors the
// platform's registration and download paths rely on. See README.md.
//
//	fake-modelhub seed  --root DIR
//	fake-modelhub serve --root DIR [--listen ADDR] [--rate-limit-kib N] [--access-log FILE]
//
// It is test infrastructure and is not part of any release package.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "fake-modelhub:", err)
		os.Exit(2)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: fake-modelhub seed|serve --root DIR [flags]")
	}
	switch args[0] {
	case "seed":
		flags := flag.NewFlagSet("seed", flag.ContinueOnError)
		root := flags.String("root", "", "directory holding the repositories as <org>/<name>/")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *root == "" {
			return errors.New("seed: --root is required")
		}
		dir, err := seed(*root)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "seeded %s at %s\n", DefaultRepo, dir)
		return nil
	case "serve":
		return serve(args[1:], stdout)
	}
	return fmt.Errorf("unknown command %q: use seed or serve", args[0])
}

func serve(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	root := flags.String("root", "", "directory holding the repositories as <org>/<name>/")
	listen := flags.String("listen", "127.0.0.1:8890", "address to listen on")
	rateKiB := flags.Int64("rate-limit-kib", 0, "cap each file response at this many KiB/s (0: no cap)")
	logPath := flags.String("access-log", "", "write one JSON line per request to this file (- for stdout)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *root == "" {
		return errors.New("serve: --root is required")
	}
	repos, err := loadRepositories(*root)
	if err != nil {
		return err
	}
	h := &hub{repos: repos, rateLimit: *rateKiB << 10, log: &accessLog{}}
	switch *logPath {
	case "":
	case "-":
		h.log.out = stdout
	default:
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		h.log.out = f
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(repos))
	for id := range repos {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		fmt.Fprintf(stdout, "repository %s commit %s files %d\n", id, repos[id].Commit, len(repos[id].Files))
	}
	fmt.Fprintf(stdout, "serving http://%s\n", ln.Addr())
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
