package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"julie.ai/internal/agent"
	"julie.ai/internal/knowledge"
	"julie.ai/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		slog.Error("julie-mcp exited", "error", err.Error())
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", ":8081", "MCP HTTP listen address")
	configPath := flag.String("config", "/etc/julie/model.json", "Model configuration file")
	workspacePath := flag.String("workspace", "/workspace", "Read-only workspace directory")
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	stopTelemetry, err := telemetry.Start("julie-mcp")
	if err != nil {
		return err
	}
	defer stopTelemetry()
	token := os.Getenv("JULIE_MCP_TOKEN")
	if token == "" {
		return fmt.Errorf("JULIE_MCP_TOKEN is required")
	}
	root, err := os.OpenRoot(*workspacePath)
	if err != nil {
		return fmt.Errorf("open workspace: %w", err)
	}
	defer root.Close()
	config, _, err := agent.LoadConfig(*configPath, "")
	if err != nil {
		return err
	}
	store, err := knowledge.NewStore(config.Embeddings, config.VectorStore, config.EmbeddingAPIKey)
	if err != nil {
		return err
	}
	var remotes []agent.MCPToolProvider
	for _, remoteConfig := range []struct{ name, envPrefix string }{
		{"Telegram", "JULIE_TELEGRAM_MCP"},
		{"web search", "JULIE_WEB_SEARCH_MCP"},
	} {
		urlEnv, tokenEnv := remoteConfig.envPrefix+"_URL", remoteConfig.envPrefix+"_TOKEN"
		endpoint := os.Getenv(urlEnv)
		if endpoint == "" {
			continue
		}
		remoteToken := os.Getenv(tokenEnv)
		if remoteToken == "" {
			return fmt.Errorf("%s is required when %s is set", tokenEnv, urlEnv)
		}
		connectCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		remote, err := agent.NewMCPToolClient(connectCtx, endpoint, remoteToken)
		cancel()
		if err != nil {
			return fmt.Errorf("connect %s MCP: %w", remoteConfig.name, err)
		}
		defer remote.Close()
		remotes = append(remotes, remote)
	}
	mcpServer, err := agent.NewMCPServer(root, store, remotes...)
	if err != nil {
		return err
	}
	handler, err := agent.NewMCPHTTPHandler(mcpServer, token)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("serve MCP: %w", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shut down MCP server: %w", err)
		}
	}
	return nil
}
