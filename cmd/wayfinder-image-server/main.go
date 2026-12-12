package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wayfinder/internal/transfer"
)

func main() {
	name := flag.String("name", "peer-0", "peer name")
	imagePath := flag.String("image", "", "path to the test image file")
	listenAddr := flag.String("listen", "127.0.0.1:8081", "HTTP listen address")
	maxConcurrent := flag.Int("max-concurrent", 4, "maximum simultaneous transfers")
	bandwidthMbps := flag.Float64("bandwidth-mbps", 0, "optional peer bandwidth limit; 0 means unlimited")
	flag.Parse()

	if *imagePath == "" {
		fmt.Fprintln(os.Stderr, "-image is required")
		os.Exit(2)
	}
	bandwidthBytes := int64(*bandwidthMbps * 1000.0 * 1000.0 / 8.0)
	server, err := transfer.NewServer(transfer.ServerConfig{
		Name:                    *name,
		ImagePath:               *imagePath,
		ListenAddr:              *listenAddr,
		MaxConcurrentTransfers:  *maxConcurrent,
		BandwidthBytesPerSecond: bandwidthBytes,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "create image server: %v\n", err)
		os.Exit(1)
	}
	if err := server.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start image server: %v\n", err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	logger.Info("image peer server started", "name", server.Name(), "url", server.URL(), "image", server.ImageSHA256())

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	<-ctx.Done()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := server.Close(closeCtx); err != nil {
		logger.Error("image peer server shutdown failed", "error", err)
		os.Exit(1)
	}
	logger.Info("image peer server stopped", "stats", server.Stats())
}
