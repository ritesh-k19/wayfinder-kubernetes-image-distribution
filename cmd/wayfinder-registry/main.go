// Command wayfinder-registry serves a local, read-only OCI Distribution
// endpoint backed by a Wayfinder content store.
//
// It is the first step towards participating in a real containerd image pull:
// it speaks enough of the distribution protocol for a container runtime to
// resolve a manifest and fetch its config and layers. It does not yet consult
// the Wayfinder scoring engine, does not forward blobs between peers, and is not
// wired to Kubernetes or containerd in any way.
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
	"strings"
	"syscall"
	"time"

	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
	"wayfinder/internal/oci/registry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "wayfinder-registry: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		listen      = flag.String("listen", "127.0.0.1:5000", "listen address for the registry")
		root        = flag.String("root", "oci-content", "content store directory")
		seedFixture = flag.Bool("seed-fixture", true, "write the deterministic test image when the store has no tags")
		readyFile   = flag.String("ready-file", "", "optional file to create once the listener is bound")
		verbose     = flag.Bool("verbose", false, "log every served request")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	store, err := content.NewStore(*root)
	if err != nil {
		return fmt.Errorf("open content store: %w", err)
	}

	if *seedFixture && len(store.Tags()) == 0 {
		image, err := fixture.Ensure(store)
		if err != nil {
			return fmt.Errorf("seed fixture image: %w", err)
		}
		logger.Info("seeded deterministic fixture image",
			"repository", image.Reference.Name(),
			"tag", image.Reference.Tag,
			"manifest_digest", image.Manifest.Digest,
			"config_digest", image.Config.Digest,
			"layer_digests", layerDigests(image))
	}

	handler, err := registry.NewHandler(store, logger)
	if err != nil {
		return fmt.Errorf("create registry handler: %w", err)
	}

	server := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Bind synchronously so a port conflict is reported before the process
	// claims to be running.
	listener, err := listenAndBind(*listen)
	if err != nil {
		return fmt.Errorf("bind %s: %w", *listen, err)
	}

	tags := store.SortedTags()
	logger.Info("wayfinder registry listening",
		"addr", listener.Addr().String(),
		"content_root", store.Root(),
		"tags", tags)
	for _, tag := range tags {
		logger.Info("available image", "reference", tag)
	}
	if *readyFile != "" {
		if err := os.WriteFile(*readyFile, []byte(listener.Addr().String()+"\n"), 0o644); err != nil {
			_ = listener.Close()
			return fmt.Errorf("write ready file: %w", err)
		}
		defer os.Remove(*readyFile)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}

// listenAndBind binds the address and returns the listener. Binding
// synchronously means a port conflict is reported before the process claims to
// be running, and it lets a caller pass port 0 and still learn the real port.
func listenAndBind(address string) (net.Listener, error) {
	return net.Listen("tcp", address)
}

func layerDigests(image *fixture.Image) string {
	parts := make([]string, 0, len(image.Layers))
	for _, layer := range image.Layers {
		parts = append(parts, layer.Digest.String())
	}
	return strings.Join(parts, ",")
}
