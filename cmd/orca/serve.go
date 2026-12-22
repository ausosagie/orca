package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ausosagie/orca/internal/api"
	"github.com/ausosagie/orca/internal/config"
	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/ollama"
)

// serve runs the Orca server until it fails or the user stops it.
func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	configDir := configDirFlag(flags)
	port := flags.Int("port", 4141, "local port to listen on")
	anthropicURL := flags.String("anthropic_url", "https://api.anthropic.com", "Anthropic API address")
	ollamaURL := flags.String("ollama_url", "http://localhost:11434", "Ollama address")
	batchModel := flags.String("batch_model", "llama3.1:latest", "Ollama model that serves orca/batch")
	forwardLogin := flags.Bool("forward_claude_login", false, "pass Claude Code's own account sign-in to Anthropic")
	fastModel := flags.String("fast_model", "", "Ollama model for Claude Code's small side requests (default: send them to Claude)")
	maxWait := flags.Duration("max_wait", 15*time.Second, "longest wait for the fast model before Claude answers instead")
	if err := flags.Parse(args); err != nil {
		return err
	}
	// "-forward_claude_login false" would turn the flag on and leave "false"
	// behind, so leftover arguments can't be ignored.
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (to turn a setting off, write -name=false)", flags.Arg(0))
	}

	if err := checkConfigDir(*configDir); err != nil {
		return err
	}
	if err := config.Apply(flags, filepath.Join(*configDir, "orca.yaml")); err != nil {
		return err
	}

	anthropicAddress, err := parseHTTPURL(*anthropicURL)
	if err != nil {
		return fmt.Errorf("invalid -anthropic_url: %w", err)
	}
	if anthropicAddress.Scheme != "https" && !api.IsThisDevice(anthropicAddress.Hostname()) {
		return errors.New("invalid -anthropic_url: it must start with https://, so that prompts and keys are encrypted")
	}
	anthropicKey := os.Getenv("ANTHROPIC_API_KEY")
	if strings.Contains(anthropicKey, keys.Prefix) {
		return errors.New("ANTHROPIC_API_KEY holds an Orca key, set it to a key from Anthropic before starting Orca")
	}
	ollamaAddress, err := parseHTTPURL(*ollamaURL)
	if err != nil {
		return fmt.Errorf("invalid -ollama_url: %w", err)
	}
	if !api.IsThisDevice(ollamaAddress.Hostname()) {
		return errors.New("invalid -ollama_url: it must be on this device, because local-only apps rely on that")
	}

	for _, model := range []string{*batchModel, *fastModel} {
		if ollama.IsCloudModel(model) {
			return fmt.Errorf("%q runs on Ollama's cloud service, choose a model that runs on this device", model)
		}
	}

	store, err := openStore(*configDir)
	if err != nil {
		return err
	}
	apps, err := store.Apps()
	if err != nil {
		return err
	}

	// Traffic isn't encrypted yet, so only this device may connect. Opening the
	// port first means a port that is already in use is reported right away.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	handler := api.New(api.Options{
		AnthropicURL:       anthropicAddress,
		OllamaURL:          ollamaAddress,
		BatchModel:         *batchModel,
		Keys:               store,
		AnthropicKey:       anthropicKey,
		Logger:             logger,
		ForwardClaudeLogin: *forwardLogin,
		FastModel:          *fastModel,
		MaxWait:            *maxWait,
	})
	server := &http.Server{
		Handler:           handler,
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
	logger.Info("Orca is running", "address", "http://"+listener.Addr().String(), "batch_model", *batchModel, "app_keys", len(apps))
	if len(apps) == 0 {
		logger.Warn("There are no app keys, so any program on this device can use Orca", "config_dir", *configDir)
	}

	// Measuring is slow, so requests are served in the meantime. It ends by
	// itself, or when ctx is cancelled.
	go func() {
		if err := handler.MeasureLocalModels(ctx); err != nil && ctx.Err() == nil {
			logger.Error("Could not measure the fast model, so Claude answers side requests until Orca restarts", "error", err)
		}
	}()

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
