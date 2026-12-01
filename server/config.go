package server

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Token           string
	CrossUsageURL   string
	CrossUsageCmd   string
	CrossUsageBin   string
	CollectorSocket string
	DBPath          string
	ListenAddr      string
	MaxDevices      int

	APNsKeyPath  string
	APNsKeyID    string
	APNsTeamID   string
	APNsBundleID string
	APNsEnv      string
}

func (c Config) APNsEnabled() bool {
	return c.APNsKeyPath != "" && c.APNsKeyID != "" && c.APNsTeamID != "" && c.APNsBundleID != ""
}

func LoadConfig() (Config, error) {
	token := os.Getenv("USAGEWIDGET_TOKEN")
	if len(token) < 32 {
		return Config{}, fmt.Errorf("USAGEWIDGET_TOKEN must be at least 32 characters")
	}
	if token != strings.TrimSpace(token) {
		return Config{}, fmt.Errorf("USAGEWIDGET_TOKEN must not have surrounding whitespace")
	}

	maxDevices, err := strconv.Atoi(envOr("MAX_DEVICES", strconv.Itoa(DefaultMaxDevices)))
	if err != nil || maxDevices <= 0 {
		return Config{}, fmt.Errorf("MAX_DEVICES must be a positive integer")
	}
	apnsEnv := envOr("APNS_ENV", "sandbox")
	if apnsEnv != "sandbox" && apnsEnv != "production" {
		return Config{}, fmt.Errorf("APNS_ENV must be sandbox or production")
	}

	return Config{
		MaxDevices:      maxDevices,
		Token:           token,
		CrossUsageURL:   strings.TrimSpace(os.Getenv("CROSSUSAGE_URL")),
		CrossUsageCmd:   strings.TrimSpace(os.Getenv("CROSSUSAGE_CMD")),
		CrossUsageBin:   strings.TrimSpace(os.Getenv("CROSSUSAGE_BIN")),
		CollectorSocket: CanonicalCollectorSocket(envOr("COLLECTOR_SOCKET", "/run/usagewidget/collector.sock")),
		DBPath:          envOr("DB_PATH", "./usagewidget.db"),
		ListenAddr:      envOr("LISTEN_ADDR", "127.0.0.1:8377"),

		APNsKeyPath:  os.Getenv("APNS_KEY_PATH"),
		APNsKeyID:    os.Getenv("APNS_KEY_ID"),
		APNsTeamID:   os.Getenv("APNS_TEAM_ID"),
		APNsBundleID: os.Getenv("APNS_BUNDLE_ID"),
		APNsEnv:      apnsEnv,
	}, nil
}

func CanonicalCollectorSocket(path string) string {
	if path == "/run/usagewidget/codexbar.sock" {
		return "/run/usagewidget/collector.sock"
	}
	return path
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func NewUsageSourceFromConfig(cfg Config) UsageSource {
	if cfg.CrossUsageCmd != "" {
		return NewCrossUsageCommandClient(cfg.CrossUsageCmd)
	}
	if cfg.CrossUsageURL != "" {
		return NewCrossUsageHTTPClient(cfg.CrossUsageURL)
	}
	if cfg.CrossUsageBin != "" {
		return NewCrossUsageBinaryClient(cfg.CrossUsageBin)
	}
	return NewCrossUsageCollectorClient(cfg.CollectorSocket)
}
