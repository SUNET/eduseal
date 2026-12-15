package model

import "time"

// APIServer holds the api server configuration
type APIServer struct {
	Addr       string            `yaml:"addr" validate:"required"`
	PublicKeys map[string]string `yaml:"public_keys"`
	TLS        TLS               `yaml:"tls" validate:"omitempty"`
}

// JWTAuth holds the jwt auth configuration
type JWTAuth struct {
	Enabled bool              `yaml:"enabled"`
	Access  map[string]string `yaml:"access"`
	JWKURL  string            `yaml:"jwk_url"`
}

// TLS holds the tls configuration.
//
// When Enabled is true, CertFilePath and KeyFilePath are required.
// RootCAPath is optional and only used when verifying a peer against a
// custom CA (client TLS / mTLS).
// ServerName overrides the server name used for certificate verification.
// It is only used by the queue (NATS) connection.  KV backends (Valkey /
// Redict) derive the correct ServerName per-connection from the configured
// node addresses, so ServerName is not needed for KV.
type TLS struct {
	Enabled      bool   `yaml:"enabled"`
	CertFilePath string `yaml:"cert_file_path" validate:"required_if=Enabled true"`
	KeyFilePath  string `yaml:"key_file_path" validate:"required_if=Enabled true"`
	RootCAPath   string `yaml:"root_ca_path"`
	ServerName   string `yaml:"server_name"`
}

// Mongo holds the database configuration
type Mongo struct {
	URI     string `yaml:"uri" validate:"required"`
	Disable bool   `yaml:"disable" validate:"required"`
}

// Log holds the log configuration
type Log struct {
	Level      string `yaml:"level"`
	FolderPath string `yaml:"folder_path"`
}

// Common holds the common configuration
type Common struct {
	HTTPProxy  string `yaml:"http_proxy"`
	Production bool   `yaml:"production"`
	Log        Log    `yaml:"log"`
	Mongo      Mongo  `yaml:"mongo" validate:"required"`
	Tracing    OTEL   `yaml:"tracing" validate:"required"`
	Metric     OTEL   `yaml:"metric" validate:"required"`
	KV         KV     `yaml:"kv" validate:"required"`
	Queue      Queue  `yaml:"queue" validate:"required"`
}

// KV holds the key/value store configuration.
// Type selects the backend: "valkey" (default) or "redict".
type KV struct {
	Type     string   `yaml:"type" validate:"omitempty,oneof=valkey redict" default:"valkey"`
	Nodes    []string `yaml:"nodes" validate:"required"`
	Password string   `yaml:"password"`
	TLS      TLS      `yaml:"tls" validate:"omitempty"`
}

// Revocation configures the revocation check of the sealing certificate. The verifier never waits for the network:
// it reads OCSP responses and CRLs from a cache that a background poller keeps fresh, and it only polls the addresses
// of certificates that chain to the trusted roots. PollInterval and MaxAge are in seconds. Data older than MaxAge is
// not used, and the check then soft-fails as if the certificate had no revocation data.
type Revocation struct {
	Enabled      bool `yaml:"enabled"`
	PollInterval int  `yaml:"poll_interval" validate:"min=1" default:"900"`
	MaxAge       int  `yaml:"max_age" validate:"min=1,gtefield=PollInterval" default:"86400"`
}

// Verifier holds the in-process PDF verifier configuration
type Verifier struct {
	ValidationCertificatesPath string     `yaml:"validation_certificates_path" default:"/validation_roots"`
	MaxConcurrent              int        `yaml:"max_concurrent" validate:"min=1" default:"8"`
	Revocation                 Revocation `yaml:"revocation"`
}

// APIGW holds the datastore configuration
type APIGW struct {
	APIServer  APIServer `yaml:"api_server" validate:"required"`
	JWTAuth    JWTAuth   `yaml:"jwt_auth" validate:"required"`
	ClientCert TLS       `yaml:"client_cert" validate:"required"`
	Verifier   Verifier  `yaml:"verifier" validate:"required"`
}

// PKCS11 selects the token, key and certificate used for sealing.
// The token is chosen by Slot if set, otherwise by Label.
type PKCS11 struct {
	Module    string `yaml:"module" validate:"required"`
	Pin       string `yaml:"pin" validate:"required"`
	Label     string `yaml:"label" validate:"required_without=Slot"`
	Slot      *int   `yaml:"slot"`
	KeyLabel  string `yaml:"key_label" validate:"required"`
	CertLabel string `yaml:"cert_label" validate:"required"`
}

// SealMetadata is written into the signature dictionary.
type SealMetadata struct {
	Location    string `yaml:"location"`
	Reason      string `yaml:"reason"`
	Name        string `yaml:"name"`
	ContactInfo string `yaml:"contact_info"`
}

// Retry configures an attempt loop. RetryDelay is in seconds.
type Retry struct {
	MaxRetries int     `yaml:"max_retries" json:"max_retries" validate:"min=1"`
	RetryDelay float64 `yaml:"retry_delay" json:"retry_delay" validate:"min=0"`
}

// Delay returns RetryDelay as a duration.
func (r Retry) Delay() time.Duration {
	return time.Duration(r.RetryDelay * float64(time.Second))
}

// Sealer holds the sealer configuration
type Sealer struct {
	PKCS11     PKCS11       `yaml:"pkcs11" validate:"required"`
	Metadata   SealMetadata `yaml:"metadata"`
	SealRetry  Retry        `yaml:"seal_retry" default:"{\"max_retries\":3,\"retry_delay\":2}"`
	QueueRetry Retry        `yaml:"queue_retry" default:"{\"max_retries\":10,\"retry_delay\":3}"`
}

// OTEL holds the opentelemetry configuration.
// Enabled is true unless the file says otherwise, so a deployment that already exports keeps doing so.
// A disabled exporter needs no address and no timeout: nothing is recorded or sent.
type OTEL struct {
	Enabled bool   `yaml:"enabled" default:"true"`
	Addr    string `yaml:"addr" validate:"required_if=Enabled true"`
	Timeout int64  `yaml:"timeout" validate:"required_if=Enabled true"`
}

// Queue holds the queue configuration
type Queue struct {
	Username       string   `yaml:"username" validate:"required"`
	Password       string   `yaml:"password" validate:"required"`
	Addr           []string `yaml:"addr" validate:"required"`
	TLS            TLS      `yaml:"tls" validate:"omitempty"`
	StreamReplicas int      `yaml:"stream_replicas" default:"3"`
}

// Cfg is the main configuration structure for this application.
// A service validates Common and its own section only.
type Cfg struct {
	Common Common `yaml:"common"`
	APIGW  APIGW  `yaml:"apigw" validate:"-"`
	Sealer Sealer `yaml:"sealer" validate:"-"`
}
