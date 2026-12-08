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
