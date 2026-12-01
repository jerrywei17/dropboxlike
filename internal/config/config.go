// Package config loads server configuration from DBX_* environment variables.
//
// Configuration is read only from the environment (12-factor); nothing
// environment-specific is hard-coded. See docs/design.md §12.6.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full server configuration. Each role only validates the
// fields it needs (see the Require* methods).
type Config struct {
	DatabaseURL string
	RedisURL    string

	Blob Blob

	JWTSigningKey string

	// HTTPAddr serves /healthz, /readyz and (later) REST for the role.
	HTTPAddr string
	// GRPCAddr serves the gRPC API (api role only). Plaintext h2c: TLS is
	// terminated by the environment's load balancer.
	GRPCAddr string
	// DefaultQuotaBytes is the quota given to newly registered users.
	DefaultQuotaBytes int64
	// ShutdownDrain is how long to keep serving after SIGTERM while /readyz
	// already reports not-ready, so the load balancer stops routing to us.
	ShutdownDrain time.Duration
	// ShutdownTimeout bounds waiting for in-flight work after the drain.
	ShutdownTimeout time.Duration

	LogFormat string // "json" (default) or "text"
	LogLevel  string // "debug", "info" (default), "warn", "error"

	OTelEndpoint string

	// WebNotifyURL is the notify WebSocket base URL the web client
	// connects to (ws:// or wss://); empty makes the web client poll.
	WebNotifyURL string
	// WebOrigins are the host patterns (e.g. www.example.com,
	// localhost:5173) whose pages may open notify WebSockets.
	WebOrigins []string
	// WebURL is the web app's public URL (http:// or https://); device
	// authorization links point at it (design.md §9.2).
	WebURL string
}

// Blob configures the object store behind the BlobStore interface.
type Blob struct {
	Backend string // "s3" or "gcs"
	Bucket  string
	Region  string

	// Endpoint is the address the server itself uses (e.g. http://minio:9000
	// inside compose). PublicEndpoint is the address embedded in presigned
	// URLs handed to clients (e.g. http://localhost:9000).
	Endpoint       string
	PublicEndpoint string

	AccessKey string
	SecretKey string

	// Signer is the service account (gcs only) that signs presigned requests
	// through IAM signBlob; see design.md §12.2.
	Signer string
}

// Load reads the configuration from the process environment.
func Load() (*Config, error) {
	return LoadFrom(os.LookupEnv)
}

// LoadFrom reads the configuration using lookup, which has the signature of
// os.LookupEnv. It exists so tests do not have to mutate the environment.
func LoadFrom(lookup func(string) (string, bool)) (*Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}

	duration := func(key, def string) (time.Duration, error) {
		d, err := time.ParseDuration(get(key, def))
		if err != nil {
			return 0, fmt.Errorf("%s: %w", key, err)
		}
		if d < 0 {
			return 0, fmt.Errorf("%s: must not be negative", key)
		}
		return d, nil
	}
	drain, err := duration("DBX_SHUTDOWN_DRAIN", "0s")
	if err != nil {
		return nil, err
	}
	timeout, err := duration("DBX_SHUTDOWN_TIMEOUT", "25s")
	if err != nil {
		return nil, err
	}

	quota, err := strconv.ParseInt(get("DBX_DEFAULT_QUOTA_BYTES", "1099511627776"), 10, 64)
	if err != nil || quota <= 0 {
		return nil, fmt.Errorf("DBX_DEFAULT_QUOTA_BYTES: want a positive number of bytes")
	}

	c := &Config{
		DatabaseURL: get("DBX_DATABASE_URL", ""),
		RedisURL:    get("DBX_REDIS_URL", ""),
		Blob: Blob{
			Backend:        get("DBX_BLOB_BACKEND", "s3"),
			Bucket:         get("DBX_BLOB_BUCKET", ""),
			Region:         get("DBX_BLOB_REGION", "us-east-1"),
			Endpoint:       get("DBX_BLOB_ENDPOINT", ""),
			PublicEndpoint: get("DBX_BLOB_PUBLIC_ENDPOINT", ""),
			AccessKey:      get("DBX_BLOB_ACCESS_KEY", ""),
			SecretKey:      get("DBX_BLOB_SECRET_KEY", ""),
			Signer:         get("DBX_BLOB_SIGNER", ""),
		},
		JWTSigningKey:     get("DBX_JWT_SIGNING_KEY", ""),
		HTTPAddr:          get("DBX_HTTP_ADDR", ":8080"),
		GRPCAddr:          get("DBX_GRPC_ADDR", ":8443"),
		DefaultQuotaBytes: quota,
		ShutdownDrain:     drain,
		ShutdownTimeout:   timeout,
		LogFormat:         strings.ToLower(get("DBX_LOG_FORMAT", "json")),
		LogLevel:          strings.ToLower(get("DBX_LOG_LEVEL", "info")),
		OTelEndpoint:      get("DBX_OTEL_ENDPOINT", ""),
		WebNotifyURL:      get("DBX_WEB_NOTIFY_URL", ""),
		WebOrigins:        splitList(get("DBX_WEB_ORIGINS", "")),
		WebURL:            strings.TrimRight(get("DBX_WEB_URL", ""), "/"),
	}
	if u := c.WebURL; u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, fmt.Errorf("DBX_WEB_URL: want an http:// or https:// URL, got %q", u)
	}
	if u := c.WebNotifyURL; u != "" && !strings.HasPrefix(u, "ws://") && !strings.HasPrefix(u, "wss://") {
		return nil, fmt.Errorf("DBX_WEB_NOTIFY_URL: want a ws:// or wss:// URL, got %q", u)
	}

	switch c.LogFormat {
	case "json", "text":
	default:
		return nil, fmt.Errorf("DBX_LOG_FORMAT: want json or text, got %q", c.LogFormat)
	}
	if c.Blob.PublicEndpoint == "" {
		c.Blob.PublicEndpoint = c.Blob.Endpoint
	}
	return c, nil
}

// RequireDatabase reports an error if the database is not configured.
func (c *Config) RequireDatabase() error {
	if c.DatabaseURL == "" {
		return errors.New("DBX_DATABASE_URL is required")
	}
	return nil
}

// RequireRedis reports an error if Redis is not configured.
func (c *Config) RequireRedis() error {
	if c.RedisURL == "" {
		return errors.New("DBX_REDIS_URL is required")
	}
	return nil
}

// RequireJWT reports an error if the access-token signing key is unusable.
func (c *Config) RequireJWT() error {
	if len(c.JWTSigningKey) < 16 {
		return errors.New("DBX_JWT_SIGNING_KEY is required and must be at least 16 bytes")
	}
	return nil
}

// RequireBlob reports an error if the object store is not fully configured.
func (c *Config) RequireBlob() error {
	var missing []string
	if c.Blob.Bucket == "" {
		missing = append(missing, "DBX_BLOB_BUCKET")
	}
	switch c.Blob.Backend {
	case "s3":
		if c.Blob.Endpoint == "" {
			missing = append(missing, "DBX_BLOB_ENDPOINT")
		}
		if c.Blob.AccessKey == "" {
			missing = append(missing, "DBX_BLOB_ACCESS_KEY")
		}
		if c.Blob.SecretKey == "" {
			missing = append(missing, "DBX_BLOB_SECRET_KEY")
		}
	case "gcs":
		if c.Blob.Signer == "" {
			missing = append(missing, "DBX_BLOB_SIGNER")
		}
	default:
		return fmt.Errorf("DBX_BLOB_BACKEND: want s3 or gcs, got %q", c.Blob.Backend)
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	return nil
}

// splitList splits a comma-separated setting, dropping empty items.
func splitList(v string) []string {
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
