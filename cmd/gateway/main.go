// Command gateway is the reverse proxy in front of the showcase demos.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/proxy"
)

func main() {
	path := flag.String("config", "gateway.json", "config file")
	check := flag.Bool("check", false, "validate the config and exit")
	flag.Parse()

	c, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(2)
	}
	if *check {
		fmt.Println("config ok")
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c, log); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, c *config.Config, log *slog.Logger) error {
	gw := proxy.New(c, log)
	defer gw.Close()

	errLog := slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	var (
		servers []*http.Server
		lns     []net.Listener
	)
	// Every address is bound before anything is served, so a port that is
	// taken stops the start instead of leaving some routes down.
	listen := func(addr string, h http.Handler) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		lns = append(lns, ln)
		servers = append(servers, &http.Server{
			Handler:           h,
			ReadHeaderTimeout: c.Server.ReadHeaderTimeout.D(),
			IdleTimeout:       c.Server.IdleTimeout.D(),
			MaxHeaderBytes:    c.Server.MaxHeaderBytes,
			ErrorLog:          errLog,
		})
		return nil
	}
	addrs := gw.Listeners()
	for _, addr := range addrs {
		if err := listen(addr, gw.Handler(addr)); err != nil {
			closeAll(lns)
			return err
		}
	}
	if c.Admin != "" {
		if err := listen(c.Admin, admin(gw.Observer().Metrics())); err != nil {
			closeAll(lns)
			return err
		}
	}

	errc := make(chan error, len(servers))
	for i, srv := range servers {
		go func() {
			if err := srv.Serve(lns[i]); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	log.Info("gateway started", "listen", addrs, "admin", c.Admin, "routes", len(c.Routes))

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	// Streams would keep Shutdown waiting until the timeout; end them first
	// and let their clients reconnect elsewhere.
	streams := gw.Drain()
	log.Info("shutting down", "streams_ended", streams)
	sctx, cancel := context.WithTimeout(context.Background(), c.Server.ShutdownTimeout.D())
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Go(func() {
			if err := srv.Shutdown(sctx); err != nil {
				log.Warn("shutdown timed out, closing connections", "err", err)
				srv.Close()
			}
		})
	}
	wg.Wait()
	log.Info("gateway stopped")
	return err
}

func admin(metrics http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	return mux
}

func closeAll(lns []net.Listener) {
	for _, ln := range lns {
		ln.Close()
	}
}
