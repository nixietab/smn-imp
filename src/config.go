// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Mode selects which interface is served for a route.
type Mode string

const (
	ModeAuto   Mode = "auto"
	ModeBasic  Mode = "basic"
	ModeDotted Mode = "dotted"
	ModeText   Mode = "text"
)

type Config struct {
	Server ServerConfig `toml:"server"`
	Cache  CacheConfig  `toml:"cache"`
	SMN    SMNConfig    `toml:"smn"`
	Geo    GeoConfig    `toml:"geo"`
	API    APIConfig    `toml:"api"`
	UI     UIConfig     `toml:"ui"`

	// BaseDir is the directory that contains the config file. Templates,
	// static files and the default database path are resolved from it.
	BaseDir string `toml:"-"`
}

type ServerConfig struct {
	Addr            string        `toml:"addr"`
	ReadTimeout     time.Duration `toml:"read_timeout"`
	WriteTimeout    time.Duration `toml:"write_timeout"`
	IdleTimeout     time.Duration `toml:"idle_timeout"`
	ShutdownTimeout time.Duration `toml:"shutdown_timeout"`
	TrustProxy      bool          `toml:"trust_proxy"`
}

type CacheConfig struct {
	TTL        time.Duration `toml:"ttl"`
	Revalidate time.Duration `toml:"revalidate"`
	StaleTTL   time.Duration `toml:"stale_ttl"`
	MaxEntries int           `toml:"max_entries"`
}

type SMNConfig struct {
	BaseURL              string `toml:"base_url"`
	ProvisioningPassword string `toml:"provisioning_password"`
	DefaultCity          string `toml:"default_city"`
	Debug                bool   `toml:"debug"`
}

type GeoConfig struct {
	Enabled      bool          `toml:"enabled"`
	Database     string        `toml:"database"`
	LicenseKey   string        `toml:"license_key"`
	EditionID    string        `toml:"edition_id"`
	AutoDownload bool          `toml:"auto_download"`
	UpdateAfter  time.Duration `toml:"update_after"`
}

type APIConfig struct {
	// Raw exposes the upstream SMN payloads under ?raw=1. It is off by
	// default
	Raw bool `toml:"raw"`
}

type UIConfig struct {
	Default     string            `toml:"default"`
	AutoBrowser string            `toml:"auto_browser"`
	CurlText    bool              `toml:"curl_text"`
	Routes      map[string]string `toml:"routes"`
	Hosts       map[string]string `toml:"hosts"`
}

func defaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Addr:            ":9072",
			ReadTimeout:     15 * time.Second,
			WriteTimeout:    30 * time.Second,
			IdleTimeout:     60 * time.Second,
			ShutdownTimeout: 10 * time.Second,
		},
		Cache: CacheConfig{
			TTL:        1 * time.Hour,
			Revalidate: 15 * time.Minute,
			StaleTTL:   6 * time.Hour,
			MaxEntries: 2048,
		},
		SMN: SMNConfig{
			BaseURL:     "https://apimobilecloud.smn.gob.ar/api",
			DefaultCity: "Capital Federal",
		},
		Geo: GeoConfig{
			Enabled:      true,
			Database:     "db/GeoLite2-City.mmdb",
			EditionID:    "GeoLite2-City",
			AutoDownload: true,
			UpdateAfter:  30 * 24 * time.Hour,
		},
		API: APIConfig{Raw: false},
		UI: UIConfig{
			Default:     string(ModeAuto),
			AutoBrowser: string(ModeDotted),
			CurlText:    true,
			Routes:      map[string]string{"/": string(ModeAuto)},
			Hosts:       map[string]string{},
		},
	}
}

func loadConfig(path string) (*Config, error) {
	cfg := defaultConfig()
	if path == "" {
		path = "smn-imp.toml"
	}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("config file %q not found: copy smn-imp.example.toml to %s and fill in the SMN password", path, path)
		}
		return nil, err
	}
	// The file contains the upstream provisioning password, warn when other
	// users on the machine can read it.
	if st.Mode().Perm()&0o077 != 0 {
		log.Printf("config: warning: %s is readable by group/others (mode %04o); chmod 600 is recommended", path, st.Mode().Perm())
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cfg.BaseDir = filepath.Dir(absPath)
	if _, err := toml.DecodeFile(absPath, cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Geo.Database != "" && !filepath.IsAbs(cfg.Geo.Database) {
		cfg.Geo.Database = filepath.Join(cfg.BaseDir, cfg.Geo.Database)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.Server.Addr == "" {
		return errors.New("server.addr must not be empty")
	}
	if c.SMN.BaseURL == "" {
		return errors.New("smn.base_url must not be empty")
	}
	if strings.TrimSpace(c.SMN.ProvisioningPassword) == "" ||
		strings.Contains(strings.ToLower(c.SMN.ProvisioningPassword), "replace") {
		return errors.New("smn.provisioning_password is required in the TOML file")
	}
	if c.Cache.TTL <= 0 {
		return errors.New("cache.ttl must be positive")
	}
	if c.Cache.Revalidate <= 0 {
		c.Cache.Revalidate = c.Cache.TTL
	}
	if c.Cache.StaleTTL < 0 {
		c.Cache.StaleTTL = 0
	}
	if c.Cache.MaxEntries <= 0 {
		c.Cache.MaxEntries = 2048
	}

	defaultMode, err := parseMode(c.UI.Default)
	if err != nil {
		return fmt.Errorf("ui.default: %w", err)
	}
	c.UI.Default = string(defaultMode)
	browserMode, err := parseMode(c.UI.AutoBrowser)
	if err != nil || browserMode == ModeAuto || browserMode == ModeText {
		return fmt.Errorf("ui.auto_browser must be %q or %q", ModeBasic, ModeDotted)
	}
	c.UI.AutoBrowser = string(browserMode)

	if c.UI.Routes == nil {
		c.UI.Routes = map[string]string{}
	}
	if _, ok := c.UI.Routes["/"]; !ok {
		c.UI.Routes["/"] = string(ModeAuto)
	}
	for path, raw := range c.UI.Routes {
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("ui.routes: path %q must start with /", path)
		}
		m, err := parseMode(raw)
		if err != nil {
			return fmt.Errorf("ui.routes[%q]: %w", path, err)
		}
		c.UI.Routes[path] = string(m)
	}
	if c.UI.Hosts == nil {
		c.UI.Hosts = map[string]string{}
	}
	for host, raw := range c.UI.Hosts {
		clean := strings.TrimSpace(host)
		if clean == "" || strings.ContainsAny(clean, "/\\") {
			return fmt.Errorf("ui.hosts: invalid hostname %q", host)
		}
		m, err := parseMode(raw)
		if err != nil {
			return fmt.Errorf("ui.hosts[%q]: %w", host, err)
		}
		c.UI.Hosts[host] = string(m)
	}
	if c.Geo.Enabled && c.Geo.Database == "" {
		return errors.New("geo.database must not be empty when geo.enabled is true")
	}
	if c.Geo.UpdateAfter <= 0 {
		c.Geo.UpdateAfter = 30 * 24 * time.Hour
	}
	return nil
}

func parseMode(s string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case ModeAuto:
		return ModeAuto, nil
	case ModeBasic:
		return ModeBasic, nil
	case ModeDotted:
		return ModeDotted, nil
	case ModeText:
		return ModeText, nil
	default:
		return "", fmt.Errorf("unknown interface mode %q (want auto, basic, dotted or text)", s)
	}
}
