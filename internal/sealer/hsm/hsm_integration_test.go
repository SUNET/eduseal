//go:build integration

package hsm_test

import (
	"eduseal/internal/apigw/verifier"
	"eduseal/internal/sealer/hsm"
	"eduseal/internal/sealer/seal"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// softHSMConfig needs SOFTHSM2_CONF to point at a token holding the dev sealing key and certificate.
// PKI_DIR is the directory with the rootCA.crt that issued that certificate.
func softHSMConfig(t *testing.T) *model.Cfg {
	t.Helper()

	if os.Getenv("SOFTHSM2_CONF") == "" {
		t.Skip("SOFTHSM2_CONF is not set")
	}

	module := os.Getenv("PKCS11_MODULE")
	if module == "" {
		module = "/usr/lib/softhsm/libsofthsm2.so"
	}

	return &model.Cfg{Sealer: model.Sealer{
		PKCS11: model.PKCS11{
			Module:    module,
			Pin:       "1234",
			Label:     "test_label",
			KeyLabel:  "test_key_label",
			CertLabel: "test_cert_label",
		},
		Metadata: model.SealMetadata{Name: "eduSeal"},
	}}
}

func TestSealWithSoftHSM(t *testing.T) {
	cfg := softHSMConfig(t)
	log := logger.NewSimple("test")

	hsmClient, err := hsm.New(cfg, log)
	require.NoError(t, err)

	t.Cleanup(func() { assert.NoError(t, hsmClient.Close(t.Context())) })

	plain, err := os.ReadFile("../seal/testdata/plain.pdf")
	require.NoError(t, err)

	pkiDir := os.Getenv("PKI_DIR")
	if pkiDir == "" {
		pkiDir = "../../../developer_tools/pki"
	}

	rootDir := t.TempDir()

	root, err := os.ReadFile(filepath.Join(pkiDir, "rootCA.crt"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "rootCA.crt"), root, 0o600))

	verifierClient, err := verifier.New(rootDir, "integration", 0, log)
	require.NoError(t, err)

	sealClient := seal.New(cfg, hsmClient, log)

	sealAndVerify := func(t *testing.T, transactionID string) {
		t.Helper()

		sealed, err := sealClient.Seal(transactionID, base64.URLEncoding.EncodeToString(plain))
		require.NoError(t, err)

		got, err := verifierClient.Verify(t.Context(), sealed)
		require.NoError(t, err)

		assert.Empty(t, got.Error)
		assert.True(t, got.IntactSignature)
		assert.True(t, got.ValidSignature)
		assert.Equal(t, transactionID, got.TransactionID)
		assert.Equal(t, "ENTIRE_FILE", got.Coverage)
	}

	t.Run("seal and verify", func(t *testing.T) { sealAndVerify(t, "hsm-tx-1") })

	t.Run("seal after reopen", func(t *testing.T) {
		require.NoError(t, hsmClient.Reopen())
		sealAndVerify(t, "hsm-tx-2")
	})
}

func TestNewErrors(t *testing.T) {
	base := softHSMConfig(t)
	log := logger.NewSimple("test")

	t.Run("wrong pin", func(t *testing.T) {
		cfg := *base
		cfg.Sealer.PKCS11.Pin = "0000"

		_, err := hsm.New(&cfg, log)
		assert.Error(t, err)
	})

	t.Run("unknown key label", func(t *testing.T) {
		cfg := *base
		cfg.Sealer.PKCS11.KeyLabel = "does_not_exist"

		_, err := hsm.New(&cfg, log)
		assert.ErrorContains(t, err, "does_not_exist")
	})

	t.Run("unknown certificate label", func(t *testing.T) {
		cfg := *base
		cfg.Sealer.PKCS11.CertLabel = "does_not_exist"

		_, err := hsm.New(&cfg, log)
		assert.ErrorContains(t, err, "does_not_exist")
	})
}
