package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestDefaults(t *testing.T) {
	c, err := LoadFrom(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8080" || c.LogFormat != "json" || c.LogLevel != "info" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if c.ShutdownTimeout != 25*time.Second || c.ShutdownDrain != 0 {
		t.Errorf("unexpected shutdown defaults: drain=%v timeout=%v", c.ShutdownDrain, c.ShutdownTimeout)
	}
	if c.GRPCAddr != ":8443" || c.DefaultQuotaBytes != 1<<40 {
		t.Errorf("unexpected grpc/quota defaults: %q %d", c.GRPCAddr, c.DefaultQuotaBytes)
	}
	if c.Blob.Backend != "s3" || c.Blob.Region != "us-east-1" {
		t.Errorf("unexpected blob defaults: %+v", c.Blob)
	}
}

func TestPublicEndpointFallsBackToEndpoint(t *testing.T) {
	c, err := LoadFrom(env(map[string]string{"DBX_BLOB_ENDPOINT": "http://minio:9000"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Blob.PublicEndpoint != "http://minio:9000" {
		t.Errorf("PublicEndpoint = %q", c.Blob.PublicEndpoint)
	}

	c, err = LoadFrom(env(map[string]string{
		"DBX_BLOB_ENDPOINT":        "http://minio:9000",
		"DBX_BLOB_PUBLIC_ENDPOINT": "http://localhost:9000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Blob.PublicEndpoint != "http://localhost:9000" {
		t.Errorf("PublicEndpoint = %q", c.Blob.PublicEndpoint)
	}
}

func TestInvalidValues(t *testing.T) {
	for _, m := range []map[string]string{
		{"DBX_LOG_FORMAT": "xml"},
		{"DBX_SHUTDOWN_TIMEOUT": "soon"},
		{"DBX_SHUTDOWN_DRAIN": "-1s"},
		{"DBX_DEFAULT_QUOTA_BYTES": "1TB"},
		{"DBX_DEFAULT_QUOTA_BYTES": "0"},
		{"DBX_WEB_NOTIFY_URL": "http://localhost:8081"},
	} {
		if _, err := LoadFrom(env(m)); err == nil {
			t.Errorf("LoadFrom(%v): want error", m)
		}
	}
}

func TestWebSettings(t *testing.T) {
	c, err := LoadFrom(env(map[string]string{
		"DBX_WEB_NOTIFY_URL": "ws://localhost:8081",
		"DBX_WEB_ORIGINS":    " localhost:8080, ,localhost:5173 ",
		"DBX_WEB_URL":        "http://localhost:8080/",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.WebNotifyURL != "ws://localhost:8081" || strings.Join(c.WebOrigins, "|") != "localhost:8080|localhost:5173" {
		t.Errorf("web settings = %q %q", c.WebNotifyURL, c.WebOrigins)
	}
	if c.WebURL != "http://localhost:8080" {
		t.Errorf("WebURL = %q", c.WebURL)
	}
	if _, err := LoadFrom(env(map[string]string{"DBX_WEB_URL": "localhost:8080"})); err == nil {
		t.Error("want an error for a DBX_WEB_URL without scheme")
	}
}

func TestRequireBlob(t *testing.T) {
	c, _ := LoadFrom(env(nil))
	err := c.RequireBlob()
	if err == nil {
		t.Fatal("want error for empty blob config")
	}
	for _, k := range []string{"DBX_BLOB_BUCKET", "DBX_BLOB_ENDPOINT", "DBX_BLOB_ACCESS_KEY", "DBX_BLOB_SECRET_KEY"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error %q does not mention %s", err, k)
		}
	}

	c, _ = LoadFrom(env(map[string]string{
		"DBX_BLOB_BUCKET":     "b",
		"DBX_BLOB_ENDPOINT":   "http://minio:9000",
		"DBX_BLOB_ACCESS_KEY": "a",
		"DBX_BLOB_SECRET_KEY": "s",
	}))
	if err := c.RequireBlob(); err != nil {
		t.Errorf("RequireBlob: %v", err)
	}

	c, _ = LoadFrom(env(map[string]string{"DBX_BLOB_BACKEND": "gcs", "DBX_BLOB_BUCKET": "b"}))
	if err := c.RequireBlob(); err == nil || !strings.Contains(err.Error(), "DBX_BLOB_SIGNER") {
		t.Errorf("gcs without signer: %v", err)
	}
	c, _ = LoadFrom(env(map[string]string{"DBX_BLOB_BACKEND": "gcs", "DBX_BLOB_BUCKET": "b", "DBX_BLOB_SIGNER": "s@p.iam.gserviceaccount.com"}))
	if err := c.RequireBlob(); err != nil {
		t.Errorf("gcs RequireBlob: %v", err)
	}
}

func TestRequireJWT(t *testing.T) {
	c, _ := LoadFrom(env(map[string]string{"DBX_JWT_SIGNING_KEY": "short"}))
	if c.RequireJWT() == nil {
		t.Error("short key accepted")
	}
	c, _ = LoadFrom(env(map[string]string{"DBX_JWT_SIGNING_KEY": "0123456789abcdef"}))
	if err := c.RequireJWT(); err != nil {
		t.Error(err)
	}
}
