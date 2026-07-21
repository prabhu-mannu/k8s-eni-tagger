package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// Config holds all application configuration
type Config struct {
	MetricsBindAddress      string   `mapstructure:"metrics-bind-address"`
	HealthProbeBindAddress  string   `mapstructure:"health-probe-bind-address"`
	EnableLeaderElection    bool     `mapstructure:"leader-elect"`
	AnnotationKey           string   `mapstructure:"annotation-key"`
	MaxConcurrentReconciles int      `mapstructure:"max-concurrent-reconciles"`
	DryRun                  bool     `mapstructure:"dry-run"`
	WatchNamespace          string   `mapstructure:"watch-namespace"`
	PrintVersion            bool     `mapstructure:"version"`
	SubnetIDs               []string `mapstructure:"subnet-ids"`
	AllowSharedENITagging   bool     `mapstructure:"allow-shared-eni-tagging"`
	EnableENICache          bool     `mapstructure:"enable-eni-cache"`
	// VPCID scopes ENI lookups to a single VPC (optional). Recommended:
	// private IPs are not unique across VPCs in a region.
	VPCID string `mapstructure:"vpc-id"`
	// AutoDetectVPCID enables discovering the VPC ID from EC2 instance
	// metadata (IMDS) when --vpc-id is not set. Best-effort: off EC2 the
	// controller simply runs without VPC scoping.
	AutoDetectVPCID   bool    `mapstructure:"auto-detect-vpc-id"`
	AWSRateLimitQPS   float64 `mapstructure:"aws-rate-limit-qps"`
	AWSRateLimitBurst int     `mapstructure:"aws-rate-limit-burst"`
	PprofBindAddress  string  `mapstructure:"pprof-bind-address"`
	TagNamespace      string  `mapstructure:"tag-namespace"`
	PodRateLimitQPS   float64 `mapstructure:"pod-rate-limit-qps"`
	PodRateLimitBurst int     `mapstructure:"pod-rate-limit-burst"`
	// RateLimiterCleanupInterval defines how often to run cleanup of stale per-pod rate limiters.
	// The cleanup threshold is automatically set to 5x this interval (threshold = interval * 5).
	// For example, with a 1m interval, rate limiters unused for 5+ minutes will be cleaned up.
	RateLimiterCleanupInterval time.Duration `mapstructure:"rate-limiter-cleanup-interval"`
	// AWSHealthMaxSuccesses controls after how many successful AWS health checks
	// the checker will latch and stop making further AWS API calls for subsequent probes.
	// Set to 0 to disable latching (always call AWS API). Must be >= 0.
	AWSHealthMaxSuccesses int `mapstructure:"aws-health-max-successes"`
}

// Load parses flags and environment variables to create a Config
func Load() (*Config, error) {
	cfg := &Config{}

	// Initialize viper
	v := viper.New()

	// Set environment variable prefix and automatic env binding
	v.SetEnvPrefix("ENI_TAGGER")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()

	// Define flags
	defineFlags(v)

	// Parse flags
	pflag.Parse()

	// Bind flags to viper
	if err := v.BindPFlags(pflag.CommandLine); err != nil {
		return nil, fmt.Errorf("failed to bind flags: %w", err)
	}

	// Set defaults
	setDefaults(v)

	// Parse subnet IDs (special handling for comma-separated values)
	if subnetStr := v.GetString("subnet-ids"); subnetStr != "" {
		parts := strings.Split(subnetStr, ",")
		for _, p := range parts {
			trimmed := strings.TrimSpace(p)
			if trimmed != "" {
				if !strings.HasPrefix(trimmed, "subnet-") {
					return nil, fmt.Errorf("invalid subnet ID format: %s", trimmed)
				}
				cfg.SubnetIDs = append(cfg.SubnetIDs, trimmed)
			}
		}
	}

	// Unmarshal config
	if err := v.Unmarshal(cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// Early return for version flag
	if cfg.PrintVersion {
		return cfg, nil
	}

	// Normalize bind addresses
	var err error
	cfg.MetricsBindAddress, err = normalizeBindAddress(cfg.MetricsBindAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid metrics bind address: %w", err)
	}
	cfg.HealthProbeBindAddress, err = normalizeBindAddress(cfg.HealthProbeBindAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid health probe bind address: %w", err)
	}
	cfg.PprofBindAddress, err = normalizeBindAddress(cfg.PprofBindAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid pprof bind address: %w", err)
	}

	// Validate annotation key
	if cfg.AnnotationKey == "" {
		return nil, fmt.Errorf("annotation-key cannot be empty")
	}

	// Validate VPC ID format
	if cfg.VPCID != "" && !strings.HasPrefix(cfg.VPCID, "vpc-") {
		return nil, fmt.Errorf("invalid vpc-id format: %s", cfg.VPCID)
	}

	// Validate tag namespace
	// Valid values: "" (disabled), "enable" (enabled). Any other value is treated as disabled with a warning.
	if cfg.TagNamespace != "" && cfg.TagNamespace != "enable" {
		fmt.Fprintf(os.Stderr, "Warning: invalid tag-namespace value '%s', treating as disabled. Valid values are '' (disabled) or 'enable' (enabled) for pod namespace-based tag namespacing.\n", cfg.TagNamespace)
	}

	// Validate rate limiting configuration
	if cfg.PodRateLimitQPS < 0 {
		return nil, fmt.Errorf("pod-rate-limit-qps cannot be negative: %f", cfg.PodRateLimitQPS)
	}
	if cfg.PodRateLimitQPS > 0 && cfg.PodRateLimitBurst < 1 {
		return nil, fmt.Errorf("pod-rate-limit-burst must be at least 1 when rate limiting enabled (got %d)", cfg.PodRateLimitBurst)
	}
	if cfg.RateLimiterCleanupInterval < 0 {
		return nil, fmt.Errorf("rate-limiter-cleanup-interval cannot be negative: %v", cfg.RateLimiterCleanupInterval)
	}
	if cfg.AWSRateLimitQPS <= 0 {
		return nil, fmt.Errorf("aws-rate-limit-qps must be positive: %f", cfg.AWSRateLimitQPS)
	}
	if cfg.AWSRateLimitBurst < 1 {
		return nil, fmt.Errorf("aws-rate-limit-burst must be at least 1: %d", cfg.AWSRateLimitBurst)
	}
	// Validate AWS health check latch threshold
	if cfg.AWSHealthMaxSuccesses < 0 {
		return nil, fmt.Errorf("aws-health-max-successes cannot be negative (got %d). Set to 0 to disable latching, or a positive value to enable", cfg.AWSHealthMaxSuccesses)
	}

	return cfg, nil
}

func defineFlags(v *viper.Viper) {
	pflag.String("metrics-bind-address", "8090", "Port (or address) the metrics endpoint binds to. Use plain port (e.g., 8090) or address:port (e.g., 0.0.0.0:8090).")
	pflag.String("health-probe-bind-address", "8081", "Port (or address) the health probe endpoint binds to. Use plain port (e.g., 8081) or address:port.")
	pflag.Bool("leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	pflag.String("annotation-key", "eni-tagger.io/tags", "The annotation key to watch for tags.")
	pflag.Int("max-concurrent-reconciles", 1, "Maximum number of concurrent reconciles.")
	pflag.Bool("dry-run", false, "Enable dry-run mode (no AWS changes).")
	pflag.String("watch-namespace", "", "Namespace to watch for Pods. If empty, watches all namespaces.")
	pflag.Bool("version", false, "Print version information and exit.")
	pflag.String("subnet-ids", "", "Comma-separated list of allowed Subnet IDs. If empty, all subnets are allowed (subject to safety checks). Can also be set via ENI_TAGGER_SUBNET_IDS env var.")
	pflag.Bool("allow-shared-eni-tagging", false, "Allow tagging of shared ENIs (e.g. standard EKS nodes). WARNING: This can cause tag thrashing.")

	// ENI Cache flags
	pflag.Bool("enable-eni-cache", true, "Enable in-memory ENI caching (cached until pod deletion).")

	// VPC scoping flags
	pflag.String("vpc-id", "", "Optional: scope ENI lookups to this VPC ID (e.g., vpc-0abc123). Recommended because private IPs are not unique across VPCs in a region.")
	pflag.Bool("auto-detect-vpc-id", true, "Auto-detect the VPC ID from EC2 instance metadata when --vpc-id is not set. Best-effort: falls back to unscoped lookups off EC2. Set to false to disable.")

	// Rate limiting flags
	pflag.Float64("aws-rate-limit-qps", 10, "AWS API rate limit (requests per second).")
	pflag.Int("aws-rate-limit-burst", 20, "AWS API rate limit burst size.")

	// Pprof flag
	pflag.String("pprof-bind-address", "0", "The address the pprof endpoint binds to. Set to '0' to disable.")

	// Tag namespace flag
	pflag.String("tag-namespace", "", "Control automatic pod namespace-based tag namespacing. Set to 'enable' to use the pod's Kubernetes namespace as tag prefix. Any other value (including empty) disables namespacing.")

	// Per-pod rate limiting flags
	pflag.Float64("pod-rate-limit-qps", 0.1, "Per-pod reconciliation rate limit (requests per second). Default 0.1 = 1 reconciliation every 10 seconds per pod.")
	pflag.Int("pod-rate-limit-burst", 1, "Per-pod rate limit burst size (allows brief bursts above QPS).")
	pflag.Duration("rate-limiter-cleanup-interval", 1*time.Minute, "Interval for cleaning up stale pod rate limiters (e.g., 1m).")
	// AWS health check latch successes before skipping AWS calls
	pflag.Int("aws-health-max-successes", 3, "Number of successful AWS health checks before latching and skipping further AWS API calls for probes. Set to 0 to disable latching.")
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("metrics-bind-address", "8090")
	v.SetDefault("health-probe-bind-address", "8081")
	v.SetDefault("leader-elect", false)
	v.SetDefault("annotation-key", "eni-tagger.io/tags")
	v.SetDefault("max-concurrent-reconciles", 1)
	v.SetDefault("dry-run", false)
	v.SetDefault("watch-namespace", "")
	v.SetDefault("version", false)
	v.SetDefault("subnet-ids", "")
	v.SetDefault("allow-shared-eni-tagging", false)
	v.SetDefault("enable-eni-cache", true)
	v.SetDefault("vpc-id", "")
	v.SetDefault("auto-detect-vpc-id", true)
	v.SetDefault("aws-rate-limit-qps", 10.0)
	v.SetDefault("aws-rate-limit-burst", 20)
	v.SetDefault("pprof-bind-address", "0")
	v.SetDefault("tag-namespace", "")
	v.SetDefault("pod-rate-limit-qps", 0.1)
	v.SetDefault("pod-rate-limit-burst", 1)
	v.SetDefault("rate-limiter-cleanup-interval", 1*time.Minute)
	v.SetDefault("aws-health-max-successes", 3)
}
