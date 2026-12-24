package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"julie.ai/internal/telemetry"
	"julie.ai/internal/websearch"
)

func main() {
	if err := run(); err != nil {
		slog.Error("julie-web-search exited", "error", err.Error())
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", ":8083", "MCP HTTP listen address")
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	stopTelemetry, err := telemetry.Start("julie-web-search")
	if err != nil {
		return err
	}
	defer stopTelemetry()
	searcher, err := newSearcher()
	if err != nil {
		return err
	}
	handler, err := websearch.MCPHandler(searcher, os.Getenv("WEB_SEARCH_MCP_TOKEN"))
	if err != nil {
		return err
	}
	server := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve web search MCP: %w", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shut down web search MCP: %w", err)
		}
	}
	return nil
}

func newSearcher() (websearch.Searcher, error) {
	switch os.Getenv("WEB_SEARCH_PROVIDER") {
	case "", "brave":
		return websearch.NewBrave(os.Getenv("BRAVE_SEARCH_API_KEY"))
	case "searxng":
		return websearch.NewSearXNG(os.Getenv("SEARXNG_URL"))
	default:
		return nil, fmt.Errorf("WEB_SEARCH_PROVIDER must be brave or searxng")
	}
}
