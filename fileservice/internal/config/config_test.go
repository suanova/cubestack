package config

import (
	"strings"
	"testing"
	"time"
)

// env is map-backed and reports presence, so a case can distinguish "unset"
// (default applies) from "set to empty" (rejected).
func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(env(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":8080" {
		t.Errorf("ListenAddr = %q, want :8080", cfg.ListenAddr)
	}
	if cfg.MountRoot != "/cephfs" {
		t.Errorf("MountRoot = %q, want /cephfs", cfg.MountRoot)
	}
	if cfg.RootPathPrefix != "/volumes/csi" {
		t.Errorf("RootPathPrefix = %q, want /volumes/csi", cfg.RootPathPrefix)
	}
	if cfg.FSName != "cephfs" {
		t.Errorf("FSName = %q, want cephfs", cfg.FSName)
	}
	if cfg.CacheTTL != 30*time.Second {
		t.Errorf("CacheTTL = %v, want 30s", cfg.CacheTTL)
	}
	if cfg.PreviewMaxBytes != 1<<20 {
		t.Errorf("PreviewMaxBytes = %d, want 1MiB", cfg.PreviewMaxBytes)
	}
	if cfg.OpTimeout != 30*time.Second {
		t.Errorf("OpTimeout = %v, want 30s", cfg.OpTimeout)
	}
	if cfg.MaxConcurrent != 8 {
		t.Errorf("MaxConcurrent = %d, want 8", cfg.MaxConcurrent)
	}
	if cfg.MaxZipEntries != 50000 {
		t.Errorf("MaxZipEntries = %d, want 50000", cfg.MaxZipEntries)
	}
	if cfg.MaxDirScan != 50000 {
		t.Errorf("MaxDirScan = %d, want 50000", cfg.MaxDirScan)
	}
	if cfg.UploadMaxBytes != 1<<30 {
		t.Errorf("UploadMaxBytes = %d, want 1GiB", cfg.UploadMaxBytes)
	}
	if cfg.UploadTimeout != 30*time.Minute {
		t.Errorf("UploadTimeout = %v, want 30m", cfg.UploadTimeout)
	}
	if cfg.TempRetention != time.Hour {
		t.Errorf("TempRetention = %v, want 1h", cfg.TempRetention)
	}
	if cfg.SweepInterval != 5*time.Minute {
		t.Errorf("SweepInterval = %v, want 5m", cfg.SweepInterval)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"FILE_SERVICE_LISTEN_ADDR":       ":9090",
		"FILE_SERVICE_CACHE_TTL":         "5s",
		"FILE_SERVICE_CACHE_SIZE":        "8",
		"FILE_SERVICE_PREVIEW_MAX_BYTES": "2048",
		"FILE_SERVICE_MAX_DIR_ENTRIES":   "10",
		"FILE_SERVICE_MAX_DIR_DEPTH":     "2",
		"FILE_SERVICE_MAX_CONCURRENT":    "4",
		"FILE_SERVICE_MAX_ZIP_ENTRIES":   "7",
		"FILE_SERVICE_MAX_DIR_SCAN":      "9",
		"FILE_SERVICE_OP_TIMEOUT":        "3s",
		"FILE_SERVICE_CSI_DRIVER":        "example.csi",
		"FILE_SERVICE_ROOT_PATH_PREFIX":  "/volumes/other",
		"FILE_SERVICE_MOUNT_ROOT":        "/mnt/cephfs",
	}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":9090" || cfg.CacheSize != 8 || cfg.PreviewMaxBytes != 2048 {
		t.Errorf("overrides not applied: %+v", cfg)
	}
	if cfg.MaxDirEntries != 10 || cfg.MaxDirDepth != 2 || cfg.OpTimeout != 3*time.Second {
		t.Errorf("limits not applied: %+v", cfg)
	}
	if cfg.MaxConcurrent != 4 || cfg.MaxZipEntries != 7 || cfg.MaxDirScan != 9 {
		t.Errorf("bound limits not applied: %+v", cfg)
	}
	if cfg.MountRoot != "/mnt/cephfs" || cfg.RootPathPrefix != "/volumes/other" {
		t.Errorf("storage paths not applied: %+v", cfg)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := map[string]map[string]string{
		"relative mount root": {"FILE_SERVICE_MOUNT_ROOT": "cephfs"},
		"relative prefix":     {"FILE_SERVICE_ROOT_PATH_PREFIX": "volumes/csi"},
		"empty mount root":    {"FILE_SERVICE_MOUNT_ROOT": ""},
		"empty prefix":        {"FILE_SERVICE_ROOT_PATH_PREFIX": ""},
		"zero cache ttl":      {"FILE_SERVICE_CACHE_TTL": "0s"},
		"zero preview bytes":  {"FILE_SERVICE_PREVIEW_MAX_BYTES": "0"},
		"zero dir entries":    {"FILE_SERVICE_MAX_DIR_ENTRIES": "0"},
		"zero dir depth":      {"FILE_SERVICE_MAX_DIR_DEPTH": "0"},
		"zero concurrency":    {"FILE_SERVICE_MAX_CONCURRENT": "0"},
		"zero zip entries":    {"FILE_SERVICE_MAX_ZIP_ENTRIES": "0"},
		"zero dir scan":       {"FILE_SERVICE_MAX_DIR_SCAN": "0"},
		"zero upload bytes":   {"FILE_SERVICE_UPLOAD_MAX_BYTES": "0"},
		"zero upload timeout": {"FILE_SERVICE_UPLOAD_TIMEOUT": "0s"},
		"zero retention":      {"FILE_SERVICE_TEMP_RETENTION": "0s"},
		"zero sweep interval": {"FILE_SERVICE_SWEEP_INTERVAL": "0s"},
		"empty csi driver":    {"FILE_SERVICE_CSI_DRIVER": ""},
		"empty cache ttl":     {"FILE_SERVICE_CACHE_TTL": ""},
		"empty dir scan":      {"FILE_SERVICE_MAX_DIR_SCAN": ""},
		"empty upload bytes":  {"FILE_SERVICE_UPLOAD_MAX_BYTES": ""},
		"unparseable ttl":     {"FILE_SERVICE_CACHE_TTL": "soon"},
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := load(env(m)); err == nil {
				t.Fatalf("want error for %v", m)
			}
		})
	}
}

func TestLoadErrorNamesTheVariable(t *testing.T) {
	_, err := load(env(map[string]string{"FILE_SERVICE_CACHE_TTL": "soon"}))
	if err == nil {
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "FILE_SERVICE_CACHE_TTL") {
		t.Errorf("error %q does not name the variable", err)
	}
}

// TestLoadRejectsEmptyApprovedStoragePaths: these two define the approved
// storage subtree, so an explicitly empty value must fail at startup instead of
// silently falling back to the default (which would serve a different tree).
func TestLoadRejectsEmptyApprovedStoragePaths(t *testing.T) {
	for _, key := range []string{"FILE_SERVICE_MOUNT_ROOT", "FILE_SERVICE_ROOT_PATH_PREFIX"} {
		t.Run(key, func(t *testing.T) {
			_, err := load(env(map[string]string{key: ""}))
			if err == nil {
				t.Fatalf("%s explicitly empty: want an error", key)
			}
			if !strings.Contains(err.Error(), key) {
				t.Errorf("error %q does not name %s", err, key)
			}
		})
	}
}
