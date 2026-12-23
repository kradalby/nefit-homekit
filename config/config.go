// Package config provides configuration management for the nefit-homekit application.
// It handles loading configuration from environment variables and validation.
package config

import (
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/Netflix/go-env"
)

const (
	defaultBridgeName = "nefit-homekit"
)

// Config holds all configuration for the nefit-homekit application.
type Config struct {
	BridgeName string `env:"NEFITHK_BRIDGE_NAME,default=nefit-homekit"`

	// Nefit Easy Configuration
	NefitSerial    string `env:"NEFITHK_NEFIT_SERIAL,required=true"`
	NefitAccessKey string `env:"NEFITHK_NEFIT_ACCESS_KEY,required=true"`
	NefitPassword  string `env:"NEFITHK_NEFIT_PASSWORD,required=true"`

	// Embedded device server (cloud remains the default).
	NefitMode         string `env:"NEFITHK_NEFIT_MODE,default=cloud"`
	NefitXMPPAddr     string `env:"NEFITHK_NEFIT_XMPP_ADDR,default=0.0.0.0:5222"`
	NefitDeviceIP     string `env:"NEFITHK_NEFIT_DEVICE_IP"`
	NefitUpstream     string `env:"NEFITHK_NEFIT_UPSTREAM"`
	NefitUpdatePolicy string `env:"NEFITHK_NEFIT_UPDATES,default=allow"`

	// HomeKit Configuration
	HAPPin         string `env:"NEFITHK_HAP_PIN,default=00102003"`
	HAPStoragePath string `env:"NEFITHK_HAP_STORAGE_PATH,default=/var/lib/nefit-homekit"`
	HAPAddr        string `env:"NEFITHK_HAP_ADDR,default=0.0.0.0:12345"`

	// Tailscale Configuration
	TailscaleAuthKey  string `env:"NEFITHK_TAILSCALE_AUTHKEY"`
	TailscaleHostname string `env:"NEFITHK_TAILSCALE_HOSTNAME"`
	TailscaleStateDir string `env:"NEFITHK_TAILSCALE_STATE_DIR"`

	// Web Server Configuration
	WebAddr string `env:"NEFITHK_WEB_ADDR,default=0.0.0.0:8080"`

	// XMPP Connection Configuration
	XMPPKeepaliveInterval time.Duration `env:"NEFITHK_XMPP_KEEPALIVE_INTERVAL,default=30s"`
	XMPPReconnectBackoff  time.Duration `env:"NEFITHK_XMPP_RECONNECT_BACKOFF,default=5s"`
	XMPPMaxReconnectWait  time.Duration `env:"NEFITHK_XMPP_MAX_RECONNECT_WAIT,default=5m"`

	// EventBus Configuration
	EventBusDebugEnabled bool `env:"NEFITHK_EVENTBUS_DEBUG_ENABLED,default=true"`

	// Logging
	LogLevel  string `env:"NEFITHK_LOG_LEVEL,default=info"`
	LogFormat string `env:"NEFITHK_LOG_FORMAT,default=json"`

	hapAddr netip.AddrPort
	webAddr netip.AddrPort
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	var cfg Config

	_, err := env.UnmarshalFromEnviron(&cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	cfg.applyDerivedDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	return &cfg, nil
}

// Validate checks that the configuration is valid.
// Note: Required field validation is handled by go-env library.
func (c *Config) Validate() error {
	if err := c.validateNefit(); err != nil {
		return err
	}
	// Validate HAP pin format (must be 8 digits)
	if len(c.HAPPin) != 8 {
		return fmt.Errorf("HAP pin must be exactly 8 digits, got %d", len(c.HAPPin))
	}

	if err := c.parseAddrPorts(); err != nil {
		return err
	}

	// Validate timing configurations
	if c.XMPPKeepaliveInterval < time.Second {
		return fmt.Errorf("XMPP keepalive interval must be at least 1 second, got %s", c.XMPPKeepaliveInterval)
	}
	if c.XMPPReconnectBackoff < time.Second {
		return fmt.Errorf("XMPP reconnect backoff must be at least 1 second, got %s", c.XMPPReconnectBackoff)
	}
	if c.XMPPMaxReconnectWait < c.XMPPReconnectBackoff {
		return fmt.Errorf("XMPP max reconnect wait (%s) must be >= reconnect backoff (%s)", c.XMPPMaxReconnectWait, c.XMPPReconnectBackoff)
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return fmt.Errorf("invalid log level: %w", err)
	}

	if c.LogFormat != "json" && c.LogFormat != "console" {
		return fmt.Errorf("invalid log format %q, must be one of: json, console", c.LogFormat)
	}

	return nil
}

func (c *Config) applyDerivedDefaults() {
	if c.BridgeName == "" {
		c.BridgeName = defaultBridgeName
	}
	if c.TailscaleHostname == "" {
		c.TailscaleHostname = c.BridgeName
	}
}

func (c *Config) parseAddrPorts() error {
	var err error
	if c.hapAddr, err = parseListenAddr(c.HAPAddr); err != nil {
		return fmt.Errorf("invalid HAP addr %q: %w", c.HAPAddr, err)
	}
	if c.webAddr, err = parseListenAddr(c.WebAddr); err != nil {
		return fmt.Errorf("invalid web addr %q: %w", c.WebAddr, err)
	}
	return nil
}

// parseListenAddr also takes the ":8081" form, which netip rejects.
func parseListenAddr(addr string) (netip.AddrPort, error) {
	if strings.HasPrefix(addr, ":") {
		addr = "[::]" + addr
	}
	return netip.ParseAddrPort(addr)
}

// HAPAddrPort returns the parsed HAP listener address.
func (c *Config) HAPAddrPort() netip.AddrPort {
	return c.hapAddr
}

// WebAddrPort returns the parsed web listener address.
func (c *Config) WebAddrPort() netip.AddrPort {
	return c.webAddr
}

// SetListenerAddrsForTesting overrides parsed listener addresses.
func (c *Config) SetListenerAddrsForTesting(hap, web string) {
	c.hapAddr = netip.MustParseAddrPort(hap)
	c.webAddr = netip.MustParseAddrPort(web)
}

func (c *Config) validateNefit() error {
	if c.NefitMode != "" && c.NefitMode != "cloud" && c.NefitMode != "offline" && c.NefitMode != "both" {
		return fmt.Errorf("invalid Nefit mode %q", c.NefitMode)
	}
	if c.NefitUpdatePolicy != "" && c.NefitUpdatePolicy != "allow" && c.NefitUpdatePolicy != "block" {
		return fmt.Errorf("invalid Nefit update policy %q", c.NefitUpdatePolicy)
	}
	if c.NefitMode == "offline" || c.NefitMode == "both" {
		if _, err := netip.ParseAddr(c.NefitDeviceIP); err != nil {
			return fmt.Errorf("nefit device IP is required for embedded server mode: %w", err)
		}
		if _, err := parseListenAddr(c.NefitXMPPAddr); err != nil {
			return fmt.Errorf("invalid Nefit XMPP addr: %w", err)
		}
	}

	return nil
}
