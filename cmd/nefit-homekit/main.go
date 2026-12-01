// Nefit Easy HomeKit Bridge - Main application entry point.
package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/kradalby/nefit-homekit/config"
	"github.com/kradalby/nefit-homekit/events"
	"github.com/kradalby/nefit-homekit/homekit"
	"github.com/kradalby/nefit-homekit/nefit"
	"github.com/kradalby/nefit-homekit/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// shutdownTimeout bounds shutdown so a wedged component cannot block exit.
const shutdownTimeout = 10 * time.Second

type component struct {
	name string
	io.Closer
}

// shutdown closes components newest first and gives up after shutdownTimeout.
// Cleanup is best-effort: errors are logged, not returned.
func shutdown(logger *slog.Logger, components []component) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, c := range slices.Backward(components) {
			logger.Info("closing " + c.name)
			if err := c.Close(); err != nil {
				logger.Warn(
					"failed to close",
					slog.String("component", c.name),
					slog.Any("error", err),
				)
			}
		}
	}()

	select {
	case <-done:
		logger.Info("shutdown complete")
	case <-time.After(shutdownTimeout):
		logger.Warn("shutdown timeout exceeded, forcing exit")
	}
}

func run() error {
	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return fmt.Errorf("parsing log level: %w", err)
	}
	opts := &slog.HandlerOptions{Level: level}
	handler := slog.Handler(slog.NewJSONHandler(os.Stdout, opts))
	if cfg.LogFormat == "console" {
		handler = slog.NewTextHandler(os.Stdout, opts)
	}
	logger := slog.New(handler)

	logger.Info(
		"starting nefit-homekit",
		slog.String("log_level", cfg.LogLevel),
		slog.String("log_format", cfg.LogFormat),
		slog.String("nefit_serial", cfg.NefitSerial),
		slog.String("hap_addr", cfg.HAPAddrPort().String()),
		slog.String("web_addr", cfg.WebAddrPort().String()),
		slog.String("bridge_name", cfg.BridgeName),
	)

	var components []component
	defer func() { shutdown(logger, components) }()

	// Initialize EventBus
	logger.Info("initializing eventbus")
	bus, err := events.New(logger)
	if err != nil {
		return fmt.Errorf("failed to create eventbus: %w", err)
	}
	components = append(components, component{"eventbus", bus})

	// Initialize Nefit client
	logger.Info("initializing nefit client")
	nefitClient, err := nefit.New(cfg, logger, bus)
	if err != nil {
		return fmt.Errorf("failed to create nefit client: %w", err)
	}
	components = append(components, component{"nefit client", nefitClient})

	// Initialize HomeKit server
	logger.Info("initializing homekit server")
	homekitServer, err := homekit.New(cfg, logger, bus)
	if err != nil {
		return fmt.Errorf("failed to create homekit server: %w", err)
	}
	components = append(components, component{"homekit server", homekitServer})

	// Initialize Web server
	logger.Info("initializing web server")
	webServer, err := web.New(cfg, logger, bus)
	if err != nil {
		return fmt.Errorf("failed to create web server: %w", err)
	}
	components = append(components, component{"web server", webServer})

	// Start all services
	logger.Info("starting services")

	if err := nefitClient.Start(); err != nil {
		return fmt.Errorf("failed to start nefit client: %w", err)
	}

	if err := homekitServer.Start(); err != nil {
		return fmt.Errorf("failed to start homekit server: %w", err)
	}

	if err := webServer.Start(); err != nil {
		return fmt.Errorf("failed to start web server: %w", err)
	}

	logger.Info(
		"nefit-homekit started successfully",
		slog.String("hap_addr", cfg.HAPAddrPort().String()),
		slog.String("web_addr", cfg.WebAddrPort().String()),
	)
	logger.Info(
		"homekit pairing",
		slog.String("pin", cfg.HAPPin),
		slog.String("instructions", "Use the Home app to add accessory with PIN"),
	)
	logger.Info(
		"web interface",
		slog.String("url", fmt.Sprintf("http://%s", cfg.WebAddrPort().String())),
	)

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	sig := <-sigChan
	logger.Info(
		"received shutdown signal",
		slog.String("signal", sig.String()),
	)

	logger.Info("shutting down gracefully")

	return nil
}
