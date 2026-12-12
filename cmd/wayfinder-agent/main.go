package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"wayfinder/internal/agent"
	"wayfinder/internal/config"
)

func main() {
	configPath := flag.String("config", "config.example.json", "Path to JSON configuration file")
	kubeconfig := flag.String("kubeconfig", "", "Path to kubeconfig file (optional, defaults to in-cluster or ~/.kube/config)")
	portDefault := 8080
	if rawPort := os.Getenv("WAYFINDER_PORT"); rawPort != "" {
		if parsed, parseErr := strconv.Atoi(rawPort); parseErr == nil && parsed > 0 && parsed <= 65535 {
			portDefault = parsed
		}
	}
	port := flag.Int("port", portDefault, "HTTP API port")
	flag.Parse()

	// Configure structured logger (JSON formatted for K8s container logs)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	// The DaemonSet passes this flag explicitly; the agent itself also reads
	// WAYFINDER_PORT so the setting remains available to library callers.
	if err := os.Setenv("WAYFINDER_PORT", strconv.Itoa(*port)); err != nil {
		slog.Warn("failed to set WAYFINDER_PORT", "error", err)
	}

	slog.Info("starting Wayfinder Kubernetes DaemonSet Agent (Phase 2)")

	// Load configuration or fall back to defaults
	var cfg *config.Config
	var err error
	if _, statErr := os.Stat(*configPath); statErr == nil {
		cfg, err = config.LoadConfig(*configPath)
		if err != nil {
			slog.Warn("failed to load configuration file, using baseline defaults", "path", *configPath, "error", err)
			def := config.DefaultConfig()
			cfg = &def
		} else {
			slog.Info("loaded configuration file", "path", *configPath)
		}
	} else {
		def := config.DefaultConfig()
		cfg = &def
		slog.Info("using built-in baseline configuration")
	}

	// Create Agent instance
	ag, err := agent.NewAgent(*cfg, *kubeconfig)
	if err != nil {
		slog.Error("failed to initialize agent", "error", err)
		os.Exit(1)
	}

	// Set up graceful shutdown on OS signals
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := ag.Run(ctx); err != nil {
		slog.Error("agent run failed", "error", err)
		os.Exit(1)
	}

	slog.Info("Wayfinder agent shut down successfully")
}
