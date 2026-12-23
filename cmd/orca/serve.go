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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ausosagie/orca/internal/api"
	"github.com/ausosagie/orca/internal/config"
	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/ollama"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

// serve runs the Orca server until it fails or the user stops it.
func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	configDir := configDirFlag(flags)
	port := flags.Int("port", defaultPort, "local port to listen on")
	anthropicURL := flags.String("anthropic_url", "https://api.anthropic.com", "Anthropic API address")
	ollamaURL := flags.String("ollama_url", "http://localhost:11434", "Ollama address")
	lmstudioURL := flags.String("lmstudio_url", "", "LM Studio address, such as http://localhost:1234 (uses LM Studio instead of Ollama, but not for local-only apps, because it may run models on a linked device)")
	batchModel := flags.String("batch_model", "llama3.1:latest", "local model that serves orca/batch")
	batchThinking := flags.Bool("batch_thinking", true, "let the batch model think before it answers; false applies only to requests that don't use tools")
	forwardLogin := flags.Bool("forward_claude_login", false, "pass Claude Code's own account sign-in to Anthropic")
	fastModel := flags.String("fast_model", "", "local model for Claude Code's small side requests (default: send them to Claude)")
	openRouterURL := flags.String("openrouter_url", "https://openrouter.ai/api", "OpenRouter API address")
	openRouterModels := flags.String("openrouter_models", "", "OpenRouter models that apps may use, separated by commas; orca/auto uses the first (default: none)")
	geminiURL := flags.String("gemini_url", "https://generativelanguage.googleapis.com", "Gemini API address")
	planModel := flags.String("plan_model", "", "model that orca/auto uses while the Antigravity CLI plans, a Gemini model or one of openrouter_models (default: the usual choice)")
	monthlyLimit := flags.Float64(limitFlag, 0, "most that Orca's own API keys may spend in a month (UTC), in US dollars (default: nothing)")
	monthlyLimitPerApp := flags.Float64(appLimitFlag, 0, "most that each app may spend of "+limitFlag+" (default: all of it)")
	maxWait := flags.Duration("max_wait", 15*time.Second, "longest wait for a local model before a cloud model answers instead")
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
	if err := config.Apply(flags, settingsPath(*configDir)); err != nil {
		return err
	}

	anthropicAddress, err := parseCloudURL(*anthropicURL)
	if err != nil {
		return fmt.Errorf("invalid -anthropic_url: %w", err)
	}
	openRouterAddress, err := parseCloudURL(*openRouterURL)
	if err != nil {
		return fmt.Errorf("invalid -openrouter_url: %w", err)
	}
	geminiAddress, err := parseCloudURL(*geminiURL)
	if err != nil {
		return fmt.Errorf("invalid -gemini_url: %w", err)
	}
	anthropicKey, err := providerKey("ANTHROPIC_API_KEY", openRouterPrefix, googlePrefix)
	if err != nil {
		return err
	}
	openRouterKey, err := providerKey("OPENROUTER_API_KEY", anthropicPrefix, googlePrefix)
	if err != nil {
		return err
	}
	geminiKey, err := providerKey("GEMINI_API_KEY", anthropicPrefix, openRouterPrefix)
	if err != nil {
		return err
	}
	cloudModels, err := parseOpenRouterModels(*openRouterModels)
	if err != nil {
		return fmt.Errorf("invalid -openrouter_models: %w", err)
	}
	if err := checkPlanModel(*planModel, cloudModels); err != nil {
		return err
	}
	limits, err := spendingLimits(flags, *monthlyLimit, *monthlyLimitPerApp)
	if err != nil {
		return err
	}
	ollamaSet := false
	batchSet := false
	flags.Visit(func(f *flag.Flag) {
		ollamaSet = ollamaSet || f.Name == "ollama_url"
		batchSet = batchSet || f.Name == "batch_model"
	})
	if *lmstudioURL != "" && ollamaSet {
		return errors.New("set either -ollama_url or -lmstudio_url, not both")
	}

	var ollamaAddress, lmstudioAddress *url.URL
	localProvider := "ollama"
	if *lmstudioURL != "" {
		localProvider = "lmstudio"
		lmstudioAddress, err = parseHTTPURL(*lmstudioURL)
		if err != nil {
			return fmt.Errorf("invalid -lmstudio_url: %w", err)
		}
		if !api.IsThisDevice(lmstudioAddress.Hostname()) {
			return errors.New("invalid -lmstudio_url: it must be on this device, because prompts are sent to it unencrypted")
		}
		if !batchSet || *batchModel == "" {
			return errors.New("set -batch_model (or batch_model in orca.yaml) when using -lmstudio_url")
		}
	} else {
		ollamaAddress, err = parseHTTPURL(*ollamaURL)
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
	var ledger *spending.Ledger // stays nil without a limit, so nothing can be spent
	if limits.Total > 0 {
		ledger, err = spending.Open(*configDir, limits)
		if err != nil {
			listener.Close()
			return err
		}
		defer ledger.Close()
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if ledger == nil {
		// Only "orca status" needs this, so Orca can run without it.
		if err := spending.ForgetLimits(*configDir); err != nil {
			logger.Warn("orca status may show an old spending limit", "error", err)
		}
	}
	handler := api.New(api.Options{
		AnthropicURL:       anthropicAddress,
		OllamaURL:          ollamaAddress,
		LMStudioURL:        lmstudioAddress,
		BatchModel:         *batchModel,
		NoBatchThinking:    !*batchThinking,
		Keys:               store,
		AnthropicKey:       anthropicKey,
		OpenRouterModels:   cloudModels,
		OpenRouterURL:      openRouterAddress,
		OpenRouterKey:      openRouterKey,
		GeminiURL:          geminiAddress,
		GeminiKey:          geminiKey,
		PlanModel:          *planModel,
		Ledger:             ledger,
		Usage:              usage.NewLog(usageDir(*configDir)),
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
	logger.Info("Orca is running", "address", "http://"+listener.Addr().String(), "local_provider", localProvider, "batch_model", *batchModel, "app_keys", len(apps))
	if localProvider == "lmstudio" {
		logger.Warn("LM Studio may run models on a device linked to this one, so local-only apps can't use it")
	}
	if len(apps) == 0 {
		logger.Warn("There are no app keys, so any program on this device can use Orca", "config_dir", *configDir)
	}

	if len(cloudModels) > 0 && (openRouterKey == "" || ledger == nil) {
		logger.Warn("OpenRouter is off, it needs OPENROUTER_API_KEY and " + limitFlag)
	}
	if geminiKey != "" && ledger == nil {
		logger.Warn("Gemini is off, it needs " + limitFlag)
	}
	if needs := planModelNeeds(*planModel, geminiKey, openRouterKey, ledger != nil); needs != "" {
		logger.Warn("plan_model is off, it needs "+needs, "plan_model", *planModel)
	}
	if ledger != nil {
		logger.Info("Orca's own API keys have a spending limit", limitFlag, limits.Total, appLimitFlag, limits.PerApp, "openrouter_models", cloudModels)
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

// Names of settings that messages mention.
const (
	limitFlag    = "monthly_limit"
	appLimitFlag = "monthly_limit_per_app"
)

// spendingLimits checks the limits that the user set. An app's own limit is the
// total if the user didn't choose one, but zero means zero.
func spendingLimits(flags *flag.FlagSet, total, perApp float64) (spending.Limits, error) {
	perAppIsSet := false
	flags.Visit(func(f *flag.Flag) { perAppIsSet = perAppIsSet || f.Name == appLimitFlag })
	if !perAppIsSet {
		perApp = total
	}
	for _, limit := range []struct {
		name    string
		dollars float64
	}{{name: limitFlag, dollars: total}, {name: appLimitFlag, dollars: perApp}} {
		if !(limit.dollars >= 0 && limit.dollars <= maxLimit) { // also true if it is not a number
			return spending.Limits{}, fmt.Errorf("invalid -%s: want a number of US dollars from 0 to %d, got %v", limit.name, maxLimit, limit.dollars)
		}
	}
	return spending.Limits{Total: spending.Dollars(total), PerApp: spending.Dollars(perApp)}, nil
}

// maxLimit catches mistyped limits, such as one with a missing decimal point.
const maxLimit = 10_000

// parseOpenRouterModels splits a list of model names. It refuses names that let
// OpenRouter pick the model, because the user should know what they pay for.
func parseOpenRouterModels(list string) ([]string, error) {
	var models []string
	for name := range strings.SplitSeq(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		author, _, ok := strings.Cut(name, "/")
		if !ok || author == "" || author == "orca" || strings.ContainsAny(name, "@ ") {
			return nil, fmt.Errorf("%q is not the full name of an OpenRouter model, such as openai/gpt-5-mini", name)
		}
		if author == "openrouter" || strings.HasPrefix(name, "~") {
			return nil, fmt.Errorf("%q can stand for different models, choose one model", name)
		}
		models = append(models, name)
	}
	return models, nil
}

// checkPlanModel returns an error if Orca can't use model for planning. Checking
// this at the start keeps a mistyped name from being ignored.
func checkPlanModel(model string, openRouterModels []string) error {
	if _, ok := prices.GeminiModel(model); ok || model == "" || slices.Contains(openRouterModels, model) {
		return nil
	}
	return fmt.Errorf("invalid -plan_model: %q must be one of openrouter_models, or a Gemini model that Orca knows the price of, such as gemini-4-hydrogen", model)
}

// planModelNeeds returns what is missing before Orca can use model for planning, or
// "" if nothing is.
func planModelNeeds(model, geminiKey, openRouterKey string, hasLimit bool) string {
	if model == "" {
		return ""
	}
	variable, key := "OPENROUTER_API_KEY", openRouterKey
	if _, ok := prices.GeminiModel(model); ok {
		variable, key = "GEMINI_API_KEY", geminiKey
	}
	var needs []string
	if key == "" {
		needs = append(needs, variable)
	}
	if !hasLimit {
		needs = append(needs, limitFlag)
	}
	return strings.Join(needs, " and ")
}

// Prefixes of the providers' API keys. Google also has keys that start
// differently.
const (
	anthropicPrefix  = "sk-ant-"
	openRouterPrefix = "sk-or-"
	googlePrefix     = "AIza"
)

// providerKey returns the provider's API key in an environment variable, or "" if
// it isn't set. It refuses an Orca key, and a key with the prefix of another
// provider, because Orca would send it to the wrong company.
func providerKey(variable string, otherPrefixes ...string) (string, error) {
	key := os.Getenv(variable)
	if strings.Contains(key, keys.Prefix) {
		return "", fmt.Errorf("%s holds an Orca key, set it to the provider's key before starting Orca", variable)
	}
	for _, prefix := range otherPrefixes {
		if strings.Contains(key, prefix) {
			return "", fmt.Errorf("%s holds another provider's key", variable)
		}
	}
	return key, nil
}

// parseCloudURL parses the address of a provider. Prompts and keys must be
// encrypted on the way there, unless it is on this device.
func parseCloudURL(raw string) (*url.URL, error) {
	u, err := parseHTTPURL(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" && !api.IsThisDevice(u.Hostname()) {
		return nil, errors.New("it must start with https://, so that prompts and keys are encrypted")
	}
	return u, nil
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
