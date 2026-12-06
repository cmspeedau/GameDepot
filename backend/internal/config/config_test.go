package config

import (
	"strings"
	"testing"
	"time"
)

// baseEnv pins the required variables and blanks the store ones: config treats an
// empty value as unset, so no process-level unset is needed.
func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://u:p@localhost/db")
	t.Setenv("EXTERNAL_URL", "http://localhost:4000")
	t.Setenv("GAMEDEPOT_CREDENTIAL_KEY", "")
	t.Setenv("GAMEDEPOT_INTEGRITY_INTERVAL", "")
	t.Setenv("GAMEDEPOT_CLEANUP_INTERVAL", "")
	t.Setenv("GAMEDEPOT_METADATA", "")
	t.Setenv("METADATA_TIMEOUT", "")
	t.Setenv("GAMEDEPOT_SCAN_INTERVAL", "")
}

func TestMissingKeyDoesNotRefuseBoot(t *testing.T) {
	baseEnv(t)
	// Store ingestion is off without a key, but that must not stop the server: games,
	// libraries, releases and cloud saves do not use it. This replaced an earlier rule
	// that refused to boot when GAMEDEPOT_STORE was true and the key absent.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() without a credential key: %v", err)
	}
	if cfg.HasCredentialKey() {
		t.Fatal("HasCredentialKey() true with no key set")
	}
	t.Setenv("GAMEDEPOT_CREDENTIAL_KEY", strings.Repeat("ab", 32))
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HasCredentialKey() {
		t.Fatal("HasCredentialKey() false with a valid key set")
	}
}

func TestMalformedKeyRefusedAtBoot(t *testing.T) {
	baseEnv(t)
	for _, key := range []string{"tooshort", strings.Repeat("z", 64), strings.Repeat("ab", 16)} {
		t.Setenv("GAMEDEPOT_CREDENTIAL_KEY", key)
		if _, err := Load(); err == nil {
			t.Errorf("Load() accepted a malformed key %q", key)
		}
	}
}

func TestValidKeysAccepted(t *testing.T) {
	baseEnv(t)
	t.Setenv("GAMEDEPOT_CREDENTIAL_KEY", strings.Repeat("ab", 32))
	cfg, err := Load()
	if err != nil {
		t.Fatalf("hex key rejected: %v", err)
	}
	if !cfg.HasCredentialKey() || cfg.CredentialKey == "" {
		t.Fatalf("cfg = %+v", cfg)
	}

	// The same size as base64, which is what `openssl rand -base64 32` prints.
	t.Setenv("GAMEDEPOT_CREDENTIAL_KEY", "oaXdA9W0XsU3DdF1WlRUlVCo0dLZbXp0CdqH9dGd4Xk=")
	if _, err := Load(); err != nil {
		t.Fatalf("base64 key rejected: %v", err)
	}
}

func TestStoreDisabledNeedsNoKey(t *testing.T) {
	baseEnv(t)
	if _, err := Load(); err != nil {
		t.Fatalf("the default configuration must boot without store settings: %v", err)
	}
}

func TestMaintenanceIntervalDefaultsAndOverride(t *testing.T) {
	baseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntegrityInterval.Hours() != 24 || cfg.CleanupInterval.Minutes() != 60 {
		t.Fatalf("defaults = %v / %v", cfg.IntegrityInterval, cfg.CleanupInterval)
	}
	t.Setenv("GAMEDEPOT_INTEGRITY_INTERVAL", "0")
	t.Setenv("GAMEDEPOT_CLEANUP_INTERVAL", "90s")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntegrityInterval != 0 || cfg.CleanupInterval.String() != "1m30s" {
		t.Fatalf("override = %v / %v", cfg.IntegrityInterval, cfg.CleanupInterval)
	}
	t.Setenv("GAMEDEPOT_CLEANUP_INTERVAL", "not-a-duration")
	if _, err := Load(); err == nil {
		t.Fatal("an unparseable interval must fail at boot")
	}
}

func TestMetadataDefaultsAndOverride(t *testing.T) {
	baseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MetadataEnabled || cfg.MetadataTimeout != 5*time.Second {
		t.Fatalf("defaults = enabled %v, timeout %v", cfg.MetadataEnabled, cfg.MetadataTimeout)
	}
	t.Setenv("GAMEDEPOT_METADATA", "false")
	t.Setenv("METADATA_TIMEOUT", "1500")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MetadataEnabled || cfg.MetadataTimeout != 1500*time.Millisecond {
		t.Fatalf("override = enabled %v, timeout %v", cfg.MetadataEnabled, cfg.MetadataTimeout)
	}
	for _, bad := range []string{"0", "-1", "soon"} {
		t.Setenv("METADATA_TIMEOUT", bad)
		if _, err := Load(); err == nil {
			t.Errorf("METADATA_TIMEOUT=%q must be refused", bad)
		}
	}
}

func TestScanIntervalDefaultsOff(t *testing.T) {
	baseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	// Unlike the other intervals this one starts silent: walking a whole library root is
	// the most expensive job in the server, so the operator opts in.
	if cfg.ScanInterval != 0 {
		t.Fatalf("default ScanInterval = %v, want 0 (off)", cfg.ScanInterval)
	}
	t.Setenv("GAMEDEPOT_SCAN_INTERVAL", "30m")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScanInterval != 30*time.Minute {
		t.Fatalf("override = %v, want 30m", cfg.ScanInterval)
	}
	t.Setenv("GAMEDEPOT_SCAN_INTERVAL", "0")
	cfg, err = Load()
	if err != nil || cfg.ScanInterval != 0 {
		t.Fatalf("0 must disable the loop, got %v / %v", cfg.ScanInterval, err)
	}
	// A negative value would panic time.NewTicker, so it has to fail at boot instead.
	for _, bad := range []string{"-1h", "soon"} {
		t.Setenv("GAMEDEPOT_SCAN_INTERVAL", bad)
		if _, err := Load(); err == nil {
			t.Errorf("GAMEDEPOT_SCAN_INTERVAL=%q must be refused", bad)
		}
	}
}
