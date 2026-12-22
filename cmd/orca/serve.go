package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ausosagie/orca/internal/api"
)

// serve runs the Orca server until it fails or the user stops it.
func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	port := flags.Int("port", 4141, "local port to listen on")
	anthropicURL := flags.String("anthropic_url", "https://api.anthropic.com", "Anthropic API address")
	ollamaURL := flags.String("ollama_url", "http://localhost:11434", "Ollama address")
	batchModel := flags.String("batch_model", "llama3.1:latest", "Ollama model that serves orca/batch")
	forwardLogin := flags.Bool("forward_claude_login", false, "pass Claude Code's own account sign-in to Anthropic")
	if err := flags.Parse(args); err != nil {
		return err
	}
	// "-forward_claude_login false" would turn the flag on and leave "false"
	// behind, so leftover arguments can't be ignored.
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (to turn a setting off, write -name=false)", flags.Arg(0))
	}

	anthropic, err := parseHTTPURL(*anthropicURL)
	if err != nil {
		return fmt.Errorf("invalid -anthropic_url: %w", err)
	}
	ollama, err := parseHTTPURL(*ollamaURL)
	if err != nil {
		return fmt.Errorf("invalid -ollama_url: %w", err)
	}

	// Orca has no app keys yet, so only this device may connect. Opening the
	// port first means a port that is already in use is reported right away.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	server := &http.Server{
		Handler: api.New(api.Options{
			AnthropicURL:       anthropic,
			OllamaURL:          ollama,
			BatchModel:         *batchModel,
			ForwardClaudeLogin: *forwardLogin,
			Logger:             logger,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Serve blocks, so it runs in the background while this function waits for a
	// stop signal. It returns once Shutdown is called, and the buffered channel
	// lets it finish even if nobody reads the result.
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	logger.Info("Orca is running", "address", "http://"+listener.Addr().String(), "batch_model", *batchModel)

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	logger.Info("Stopping, press Ctrl+C again to stop immediately")
	stop() // restores normal Ctrl+C handling
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("wait for open requests to finish: %w", err)
	}
	return nil
}

// parseHTTPURL parses a web address. Unlike url.Parse, it rejects addresses with
// no scheme, such as "localhost:11434".
func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q must start with http:// or https:// and name a host", raw)
	}
	return u, nil
}
