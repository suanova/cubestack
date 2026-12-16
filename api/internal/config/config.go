// Package config loads the file service's runtime configuration from the
// environment. Defaults match the chart, so a bare binary run works against a
// local mount.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DataSpaceLabel marks a PVC as a managed data space. The Portal writes it at
// creation and the IAM reconciler trusts it; the file service only reads it.
const DataSpaceLabel = "ai.cubestack.io/data-space"

// DataSpaceTypeAnnotation is the use convention whose file owner the service
// maps for anything it writes: container → 1000:1000, vm → 107:107. It is read
// from the claim, never inferred from a name or from the files already there
// (design §5.4), and it fixes the owner of the space root on the first write.
const DataSpaceTypeAnnotation = "ai.cubestack.io/data-space-type"

// The two types the owner mapping knows.
const (
	DataSpaceTypeContainer = "container"
	DataSpaceTypeVM        = "vm"
)

type Config struct {
	ListenAddr      string
	MountRoot       string
	RootPathPrefix  string
	FSName          string
	CSIDriver       string
	CacheTTL        time.Duration
	CacheSize       int
	PreviewMaxBytes int64
	MaxDirEntries   int
	MaxDirDepth     int
	MaxConcurrent   int
	MaxZipEntries   int
	MaxDirScan      int
	OpTimeout       time.Duration
	LogLevel        string

	// The write path's own limits (design §8, §8.1).
	UploadMaxBytes int64
	UploadTimeout  time.Duration
	TempRetention  time.Duration
	SweepInterval  time.Duration
}

// lookup reports a variable's value and whether it is set at all. Presence is
// needed because "unset" must default while "set to empty" must fail validation.
type lookup func(string) (string, bool)

func Load() (Config, error) { return load(os.LookupEnv) }

func load(getenv lookup) (Config, error) {
	cfg := Config{
		ListenAddr:     str(getenv, "FILE_SERVICE_LISTEN_ADDR", ":8080"),
		MountRoot:      strSet(getenv, "FILE_SERVICE_MOUNT_ROOT", "/cephfs"),
		RootPathPrefix: strSet(getenv, "FILE_SERVICE_ROOT_PATH_PREFIX", "/volumes/csi"),
		FSName:         strSet(getenv, "FILE_SERVICE_FS_NAME", "cephfs"),
		CSIDriver:      strSet(getenv, "FILE_SERVICE_CSI_DRIVER", "rook-ceph.cephfs.csi.ceph.com"),
		LogLevel:       str(getenv, "FILE_SERVICE_LOG_LEVEL", "info"),
	}

	var err error
	if cfg.CacheTTL, err = dur(getenv, "FILE_SERVICE_CACHE_TTL", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.OpTimeout, err = dur(getenv, "FILE_SERVICE_OP_TIMEOUT", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.CacheSize, err = intVal(getenv, "FILE_SERVICE_CACHE_SIZE", 1024); err != nil {
		return Config{}, err
	}
	if cfg.PreviewMaxBytes, err = int64Val(getenv, "FILE_SERVICE_PREVIEW_MAX_BYTES", 1<<20); err != nil {
		return Config{}, err
	}
	if cfg.MaxDirEntries, err = intVal(getenv, "FILE_SERVICE_MAX_DIR_ENTRIES", 5000); err != nil {
		return Config{}, err
	}
	if cfg.MaxDirDepth, err = intVal(getenv, "FILE_SERVICE_MAX_DIR_DEPTH", 8); err != nil {
		return Config{}, err
	}
	if cfg.MaxConcurrent, err = intVal(getenv, "FILE_SERVICE_MAX_CONCURRENT", 8); err != nil {
		return Config{}, err
	}
	if cfg.MaxZipEntries, err = intVal(getenv, "FILE_SERVICE_MAX_ZIP_ENTRIES", 50000); err != nil {
		return Config{}, err
	}
	if cfg.MaxDirScan, err = intVal(getenv, "FILE_SERVICE_MAX_DIR_SCAN", 50000); err != nil {
		return Config{}, err
	}
	if cfg.UploadMaxBytes, err = int64Val(getenv, "FILE_SERVICE_UPLOAD_MAX_BYTES", 1<<30); err != nil {
		return Config{}, err
	}
	if cfg.UploadTimeout, err = dur(getenv, "FILE_SERVICE_UPLOAD_TIMEOUT", 30*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.TempRetention, err = dur(getenv, "FILE_SERVICE_TEMP_RETENTION", time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.SweepInterval, err = dur(getenv, "FILE_SERVICE_SWEEP_INTERVAL", 5*time.Minute); err != nil {
		return Config{}, err
	}

	if !filepath.IsAbs(cfg.MountRoot) {
		return Config{}, fmt.Errorf("FILE_SERVICE_MOUNT_ROOT must be absolute, got %q", cfg.MountRoot)
	}
	if !strings.HasPrefix(cfg.RootPathPrefix, "/") {
		return Config{}, fmt.Errorf("FILE_SERVICE_ROOT_PATH_PREFIX must start with /, got %q", cfg.RootPathPrefix)
	}
	cfg.RootPathPrefix = strings.TrimSuffix(filepath.Clean(cfg.RootPathPrefix), "/")
	if cfg.RootPathPrefix == "" {
		return Config{}, fmt.Errorf("FILE_SERVICE_ROOT_PATH_PREFIX must not be /")
	}
	if cfg.CSIDriver == "" {
		return Config{}, fmt.Errorf("FILE_SERVICE_CSI_DRIVER must not be empty")
	}
	if cfg.FSName == "" {
		return Config{}, fmt.Errorf("FILE_SERVICE_FS_NAME must not be empty")
	}
	if cfg.CacheTTL <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_CACHE_TTL must be positive, got %s", cfg.CacheTTL)
	}
	if cfg.OpTimeout <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_OP_TIMEOUT must be positive, got %s", cfg.OpTimeout)
	}
	if cfg.CacheSize <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_CACHE_SIZE must be positive, got %d", cfg.CacheSize)
	}
	if cfg.PreviewMaxBytes <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_PREVIEW_MAX_BYTES must be positive, got %d", cfg.PreviewMaxBytes)
	}
	if cfg.MaxDirEntries <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_MAX_DIR_ENTRIES must be positive, got %d", cfg.MaxDirEntries)
	}
	if cfg.MaxDirDepth <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_MAX_DIR_DEPTH must be positive, got %d", cfg.MaxDirDepth)
	}
	if cfg.MaxConcurrent <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_MAX_CONCURRENT must be positive, got %d", cfg.MaxConcurrent)
	}
	if cfg.MaxZipEntries <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_MAX_ZIP_ENTRIES must be positive, got %d", cfg.MaxZipEntries)
	}
	if cfg.MaxDirScan <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_MAX_DIR_SCAN must be positive, got %d", cfg.MaxDirScan)
	}
	if cfg.UploadMaxBytes <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_UPLOAD_MAX_BYTES must be positive, got %d", cfg.UploadMaxBytes)
	}
	if cfg.UploadTimeout <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_UPLOAD_TIMEOUT must be positive, got %s", cfg.UploadTimeout)
	}
	if cfg.TempRetention <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_TEMP_RETENTION must be positive, got %s", cfg.TempRetention)
	}
	if cfg.SweepInterval <= 0 {
		return Config{}, fmt.Errorf("FILE_SERVICE_SWEEP_INTERVAL must be positive, got %s", cfg.SweepInterval)
	}
	return cfg, nil
}

func str(getenv lookup, key, def string) string {
	if v, _ := getenv(key); v != "" {
		return v
	}
	return def
}

// strSet defaults only when the variable is unset, so an explicitly empty value
// reaches the validation below instead of silently taking the default.
func strSet(getenv lookup, key, def string) string {
	if v, ok := getenv(key); ok {
		return v
	}
	return def
}

func dur(getenv lookup, key string, def time.Duration) (time.Duration, error) {
	raw, ok := getenv(key)
	if !ok {
		return def, nil
	}
	if raw == "" {
		return 0, fmt.Errorf("%s must not be empty", key)
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}

func intVal(getenv lookup, key string, def int) (int, error) {
	raw, ok := getenv(key)
	if !ok {
		return def, nil
	}
	if raw == "" {
		return 0, fmt.Errorf("%s must not be empty", key)
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}

func int64Val(getenv lookup, key string, def int64) (int64, error) {
	raw, ok := getenv(key)
	if !ok {
		return def, nil
	}
	if raw == "" {
		return 0, fmt.Errorf("%s must not be empty", key)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}
