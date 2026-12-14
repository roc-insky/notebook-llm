// Package config parses the notebook server's runtime configuration.
package config

import (
	"flag"
	"fmt"
)

// Config is the server's runtime configuration.
type Config struct {
	// Addr is the HTTP listen address. It defaults to loopback only.
	Addr string
	// DataDir is the root of the on-disk data tree (notes truth lives here).
	DataDir string
	// ChromiumPath is the chrome-headless-shell executable used for rendering.
	// Empty means "discover later" (rendering lands in a later task).
	ChromiumPath string
}

const (
	// DefaultAddr keeps the service reachable only from the local machine;
	// remote access goes through an SSH tunnel or a TLS reverse proxy.
	DefaultAddr = "127.0.0.1:8087"
	// DefaultDataDir is the default root for notes and derived data.
	DefaultDataDir = "./data"
)

// Load parses args (without the program name) into a Config.
func Load(args []string) (Config, error) {
	cfg := Config{
		Addr:    DefaultAddr,
		DataDir: DefaultDataDir,
	}

	fs := flag.NewFlagSet("notebook", flag.ContinueOnError)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data", cfg.DataDir, "data directory")
	fs.StringVar(&cfg.ChromiumPath, "chromium", cfg.ChromiumPath, "path to chrome-headless-shell executable")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	if cfg.Addr == "" {
		return Config{}, fmt.Errorf("config: -addr must not be empty")
	}
	if cfg.DataDir == "" {
		return Config{}, fmt.Errorf("config: -data must not be empty")
	}
	return cfg, nil
}
