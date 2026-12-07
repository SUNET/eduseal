package verifier

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"eduseal/internal/sealer/seal"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const plainPDF = "../../sealer/seal/testdata/plain.pdf"

type staticProvider struct {
	key  *rsa.PrivateKey
	cert *x509.Certificate
}

func (p staticProvider) Signer() (crypto.Signer, *x509.Certificate, error) {
	return p.key, p.cert, nil
}

// newRootCA creates a self-signed CA named commonName.
func newRootCA(t *testing.T, commonName string) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return key, cert
}

// writeRoots writes certs as PEM into dir/name, several certificates in one file when given more than one.
func writeRoots(t *testing.T, dir, name string, certs ...*x509.Certificate) {
	t.Helper()

	var data []byte

	for _, cert := range certs {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}

	require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
}

// testRoot creates a self-signed CA and a directory holding it as the only trust root.
func testRoot(t *testing.T) (*rsa.PrivateKey, *x509.Certificate, string) {
	t.Helper()

	key, cert := newRootCA(t, "eduseal test root")

	dir := t.TempDir()
	writeRoots(t, dir, "root.pem", cert)

	return key, cert, dir
}

// sealWith seals the plain test pdf with a CA that signs for itself.
func sealWith(t *testing.T, key *rsa.PrivateKey, cert *x509.Certificate, transactionID string) string {
	t.Helper()

	plain, err := os.ReadFile(plainPDF)
	require.NoError(t, err)

	cfg := &model.Cfg{Sealer: model.Sealer{Metadata: model.SealMetadata{Name: "eduSeal"}}}

	sealed, err := seal.New(cfg, staticProvider{key: key, cert: cert}, logger.NewSimple("test")).
		Seal(transactionID, base64.URLEncoding.EncodeToString(plain))
	require.NoError(t, err)

	return sealed
}

func newClient(t *testing.T, certsDir string) *Client {
	t.Helper()

	client, err := New(certsDir, "test_validator", 0, logger.NewSimple("test"))
	require.NoError(t, err)

	return client
}

func readBase64(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	return base64.StdEncoding.EncodeToString(raw)
}

func TestVerify(t *testing.T) {
	_, _, certsDir := testRoot(t)
	client := newClient(t, certsDir)

	t.Run("untampered pdf reports intact", func(t *testing.T) {
		got, err := client.Verify(t.Context(), readBase64(t, "testdata/untampered.pdf"))
		require.NoError(t, err)

		assert.Empty(t, got.Error)
		assert.True(t, got.IntactSignature)
		assert.Equal(t, "ENTIRE_FILE", got.Coverage)
		assert.Equal(t, "NONE", got.ModificationLevel)
		assert.True(t, got.DocMDPOK)
		assert.Equal(t, "c986b0e9-f6a2-49dd-9390-89ed9193b739", got.TransactionID)
		assert.Equal(t, "test_validator", got.Backend)
	})

	t.Run("tampered pdf is not intact", func(t *testing.T) {
		got, err := client.Verify(t.Context(), readBase64(t, "testdata/tampered.pdf"))
		require.NoError(t, err)

		assert.Empty(t, got.Error)
		assert.False(t, got.IntactSignature)
		assert.False(t, got.ValidSignature)
		assert.Equal(t, "ENTIRE_REVISION", got.Coverage)
		assert.Equal(t, "OTHER", got.ModificationLevel)
		assert.False(t, got.DocMDPOK)
	})

	t.Run("bad input", func(t *testing.T) {
		cases := map[string]string{
			"invalid base64": "!!!not-base64!!!",
			"not a pdf":      base64.StdEncoding.EncodeToString([]byte("not a pdf")),
			"empty":          "",
		}

		for name, data := range cases {
			t.Run(name, func(t *testing.T) {
				got, err := client.Verify(t.Context(), data)
				require.NoError(t, err)

				assert.False(t, got.IntactSignature)
				assert.False(t, got.ValidSignature)
				assert.NotEmpty(t, got.Error)
			})
		}
	})

	t.Run("pdf without signature", func(t *testing.T) {
		got, err := client.Verify(t.Context(), readBase64(t, plainPDF))
		require.NoError(t, err)

		assert.Equal(t, "No signature found", got.Error)
		assert.False(t, got.IntactSignature)
	})

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := client.Verify(ctx, readBase64(t, "testdata/untampered.pdf"))
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestVerifySealedByGo(t *testing.T) {
	key, cert, certsDir := testRoot(t)

	plain, err := os.ReadFile(plainPDF)
	require.NoError(t, err)

	cfg := &model.Cfg{Sealer: model.Sealer{Metadata: model.SealMetadata{Name: "eduSeal"}}}

	sealed, err := seal.New(cfg, staticProvider{key: key, cert: cert}, logger.NewSimple("test")).
		Seal("go-tx-1", base64.URLEncoding.EncodeToString(plain))
	require.NoError(t, err)

	got, err := newClient(t, certsDir).Verify(t.Context(), sealed)
	require.NoError(t, err)

	assert.Empty(t, got.Error)
	assert.True(t, got.IntactSignature)
	assert.True(t, got.ValidSignature)
	assert.Equal(t, "go-tx-1", got.TransactionID)
	assert.Equal(t, "ENTIRE_FILE", got.Coverage)
	assert.Equal(t, "NONE", got.ModificationLevel)
	assert.True(t, got.DocMDPOK)
}

func TestVerifyMultipleRoots(t *testing.T) {
	keyA, certA := newRootCA(t, "eduseal test root A")
	keyB, certB := newRootCA(t, "eduseal test root B")
	keyOther, certOther := newRootCA(t, "eduseal untrusted root")

	sealedA := sealWith(t, keyA, certA, "tx-a")
	sealedB := sealWith(t, keyB, certB, "tx-b")
	sealedOther := sealWith(t, keyOther, certOther, "tx-other")

	assertValid := func(t *testing.T, client *Client, sealed, transactionID string) {
		t.Helper()

		got, err := client.Verify(t.Context(), sealed)
		require.NoError(t, err)

		assert.Empty(t, got.Error)
		assert.True(t, got.IntactSignature)
		assert.True(t, got.ValidSignature)
		assert.Equal(t, transactionID, got.TransactionID)
	}

	assertUntrusted := func(t *testing.T, client *Client, sealed string) {
		t.Helper()

		got, err := client.Verify(t.Context(), sealed)
		require.NoError(t, err)

		assert.True(t, got.IntactSignature, "the signature itself is fine")
		assert.False(t, got.ValidSignature, "but no trusted root signed the chain")
	}

	t.Run("roots in separate files", func(t *testing.T) {
		dir := t.TempDir()
		writeRoots(t, dir, "a.pem", certA)
		writeRoots(t, dir, "b.pem", certB)

		client := newClient(t, dir)

		assertValid(t, client, sealedA, "tx-a")
		assertValid(t, client, sealedB, "tx-b")
		assertUntrusted(t, client, sealedOther)
	})

	t.Run("roots in one file", func(t *testing.T) {
		dir := t.TempDir()
		writeRoots(t, dir, "bundle.pem", certA, certB)

		client := newClient(t, dir)

		assertValid(t, client, sealedA, "tx-a")
		assertValid(t, client, sealedB, "tx-b")
		assertUntrusted(t, client, sealedOther)
	})

	t.Run("root added after start is picked up", func(t *testing.T) {
		dir := t.TempDir()
		writeRoots(t, dir, "a.pem", certA)

		client := newClient(t, dir)

		assertValid(t, client, sealedA, "tx-a")
		assertUntrusted(t, client, sealedB)

		writeRoots(t, dir, "b.pem", certB)

		// A fresh write can leave the directory mtime unchanged, and the pool is checked at most once a second.
		future := time.Now().Add(time.Minute)
		require.NoError(t, os.Chtimes(dir, future, future))

		client.roots.mu.Lock()
		client.roots.lastCheck = time.Time{}
		client.roots.mu.Unlock()

		assertValid(t, client, sealedA, "tx-a")
		assertValid(t, client, sealedB, "tx-b")
	})

	t.Run("unreadable file is skipped", func(t *testing.T) {
		dir := t.TempDir()
		writeRoots(t, dir, "a.pem", certA)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.pem"), []byte("garbage"), 0o600))

		assertValid(t, newClient(t, dir), sealedA, "tx-a")
	})
}

func TestNew(t *testing.T) {
	t.Run("no loadable root", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.pem"), []byte("garbage"), 0o600))

		_, err := New(dir, "test", 0, logger.NewSimple("test"))
		assert.ErrorIs(t, err, helpers.ErrNoRootCertificates)
	})
}
