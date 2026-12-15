package configuration

import (
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const commonYAML = `
common:
  mongo:
    uri: mongodb://mongo:27017
    disable: true
  tracing:
    addr: jaeger:4318
    timeout: 5
  metric:
    addr: jaeger:4318
    timeout: 5
  queue:
    username: user
    password: pass
    addr: ["nats:4222"]
  kv:
    nodes: ["kv:6379"]
`

const sealerYAML = `
sealer:
  pkcs11:
    pin: "1234"
    module: /usr/lib/softhsm/libsofthsm2.so
    label: test_label
    key_label: test_key_label
    cert_label: test_cert_label
  metadata:
    name: SUNET
`

const apigwYAML = `
apigw:
  api_server:
    addr: ":443"
  jwt_auth:
    enabled: false
  client_cert:
    root_ca_path: /ca.crt
  verifier:
    validation_certificates_path: /validation_roots
`

func writeConfig(t *testing.T, content string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	t.Setenv("EDUSEAL_CONFIG_YAML", path)
}

func TestNew(t *testing.T) {
	log := logger.NewSimple("test")

	t.Run("sealer gets defaults", func(t *testing.T) {
		writeConfig(t, commonYAML+sealerYAML)

		cfg, err := New(Sealer, log)
		require.NoError(t, err)

		assert.Equal(t, 3, cfg.Common.Queue.StreamReplicas)
		assert.Equal(t, 3, cfg.Sealer.SealRetry.MaxRetries)
		assert.Equal(t, 2*time.Second, cfg.Sealer.SealRetry.Delay())
		assert.Equal(t, 10, cfg.Sealer.QueueRetry.MaxRetries)
		assert.Equal(t, "SUNET", cfg.Sealer.Metadata.Name)
	})

	t.Run("explicit retry overrides defaults", func(t *testing.T) {
		writeConfig(t, commonYAML+sealerYAML+"  seal_retry:\n    max_retries: 5\n    retry_delay: 0.5\n")

		cfg, err := New(Sealer, log)
		require.NoError(t, err)

		assert.Equal(t, 5, cfg.Sealer.SealRetry.MaxRetries)
		assert.Equal(t, 500*time.Millisecond, cfg.Sealer.SealRetry.Delay())
	})

	t.Run("partial retry override keeps the other defaults", func(t *testing.T) {
		writeConfig(t, commonYAML+sealerYAML+"  seal_retry:\n    retry_delay: 0.5\n  queue_retry:\n    max_retries: 4\n")

		cfg, err := New(Sealer, log)
		require.NoError(t, err)

		assert.Equal(t, 3, cfg.Sealer.SealRetry.MaxRetries)
		assert.Equal(t, 500*time.Millisecond, cfg.Sealer.SealRetry.Delay())
		assert.Equal(t, 4, cfg.Sealer.QueueRetry.MaxRetries)
		assert.Equal(t, 3*time.Second, cfg.Sealer.QueueRetry.Delay())
	})

	t.Run("explicit zero delay is kept", func(t *testing.T) {
		writeConfig(t, commonYAML+sealerYAML+"  seal_retry:\n    retry_delay: 0\n")

		cfg, err := New(Sealer, log)
		require.NoError(t, err)

		assert.Equal(t, 3, cfg.Sealer.SealRetry.MaxRetries)
		assert.Zero(t, cfg.Sealer.SealRetry.Delay())
	})

	t.Run("revocation is off by default and has a poll interval and a maximum age", func(t *testing.T) {
		writeConfig(t, commonYAML+apigwYAML)

		cfg, err := New(APIGW, log)
		require.NoError(t, err)

		assert.False(t, cfg.APIGW.Verifier.Revocation.Enabled)
		assert.Equal(t, 900, cfg.APIGW.Verifier.Revocation.PollInterval)
		assert.Equal(t, 86400, cfg.APIGW.Verifier.Revocation.MaxAge)
	})

	t.Run("a partly set revocation section keeps the other defaults", func(t *testing.T) {
		writeConfig(t, commonYAML+apigwYAML+"    revocation:\n      enabled: true\n      poll_interval: 60\n")

		cfg, err := New(APIGW, log)
		require.NoError(t, err)

		assert.True(t, cfg.APIGW.Verifier.Revocation.Enabled)
		assert.Equal(t, 60, cfg.APIGW.Verifier.Revocation.PollInterval)
		assert.Equal(t, 86400, cfg.APIGW.Verifier.Revocation.MaxAge)
	})

	t.Run("a maximum age shorter than the poll interval is refused", func(t *testing.T) {
		// Every answer would be too old before the next poll could renew it.
		writeConfig(t, commonYAML+apigwYAML+"    revocation:\n      enabled: true\n      poll_interval: 600\n      max_age: 60\n")

		_, err := New(APIGW, log)
		require.Error(t, err)
	})

	t.Run("tracing and metric are enabled unless the file says otherwise", func(t *testing.T) {
		writeConfig(t, commonYAML+sealerYAML)

		cfg, err := New(Sealer, log)
		require.NoError(t, err)

		assert.True(t, cfg.Common.Tracing.Enabled)
		assert.True(t, cfg.Common.Metric.Enabled)
	})

	t.Run("disabled tracing and metric need no address and no timeout", func(t *testing.T) {
		disabled := strings.NewReplacer(
			"  tracing:\n    addr: jaeger:4318\n    timeout: 5\n", "  tracing:\n    enabled: false\n",
			"  metric:\n    addr: jaeger:4318\n    timeout: 5\n", "  metric:\n    enabled: false\n",
		).Replace(commonYAML)
		require.NotEqual(t, commonYAML, disabled)

		writeConfig(t, disabled+sealerYAML+apigwYAML)

		for _, service := range []string{Sealer, APIGW} {
			cfg, err := New(service, log)
			require.NoError(t, err, service)

			assert.False(t, cfg.Common.Tracing.Enabled, service)
			assert.False(t, cfg.Common.Metric.Enabled, service)
		}
	})

	t.Run("enabled tracing and metric need an address and a timeout", func(t *testing.T) {
		missing := strings.NewReplacer(
			"  tracing:\n    addr: jaeger:4318\n    timeout: 5\n", "  tracing:\n    enabled: true\n",
			"  metric:\n    addr: jaeger:4318\n    timeout: 5\n", "  metric:\n    enabled: false\n",
		).Replace(commonYAML)

		writeConfig(t, missing+sealerYAML)

		_, err := New(Sealer, log)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Tracing.Addr")
		assert.Contains(t, err.Error(), "Tracing.Timeout")
		assert.NotContains(t, err.Error(), "Metric", "a disabled metric is not validated")
	})

	t.Run("the checked-in config.yaml loads for both services", func(t *testing.T) {
		t.Setenv("EDUSEAL_CONFIG_YAML", "../../config.yaml")

		for _, service := range []string{Sealer, APIGW} {
			_, err := New(service, log)
			assert.NoError(t, err, service)
		}
	})

	t.Run("apigw does not need the sealer section", func(t *testing.T) {
		writeConfig(t, commonYAML+apigwYAML)

		cfg, err := New(APIGW, log)
		require.NoError(t, err)

		assert.Equal(t, "/validation_roots", cfg.APIGW.Verifier.ValidationCertificatesPath)
	})

	t.Run("apigw verifier gets defaults", func(t *testing.T) {
		writeConfig(t, commonYAML+strings.Replace(apigwYAML, "  verifier:\n    validation_certificates_path: /validation_roots\n", "  verifier: {}\n", 1))

		cfg, err := New(APIGW, log)
		require.NoError(t, err)

		assert.Equal(t, "/validation_roots", cfg.APIGW.Verifier.ValidationCertificatesPath)
		assert.Equal(t, 8, cfg.APIGW.Verifier.MaxConcurrent)
	})

	t.Run("apigw non-positive max_concurrent is rejected", func(t *testing.T) {
		for _, value := range []string{"-1", "0"} {
			writeConfig(t, commonYAML+apigwYAML+"    max_concurrent: "+value+"\n")

			_, err := New(APIGW, log)
			assert.Error(t, err, value)
		}
	})

	t.Run("sealer without token is rejected", func(t *testing.T) {
		writeConfig(t, commonYAML+"sealer:\n  pkcs11:\n    pin: \"1234\"\n")

		_, err := New(Sealer, log)
		assert.Error(t, err)
	})

	t.Run("unknown service", func(t *testing.T) {
		writeConfig(t, commonYAML)

		_, err := New("other", log)
		assert.ErrorIs(t, err, helpers.ErrUnknownService)
	})

	t.Run("config path is a folder", func(t *testing.T) {
		t.Setenv("EDUSEAL_CONFIG_YAML", t.TempDir())

		_, err := New(Sealer, log)
		assert.ErrorIs(t, err, helpers.ErrConfigIsFolder)
	})
}
