package seal

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/base64"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitorus/pdf"
	"github.com/digitorus/pdfsign/verify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type staticProvider struct {
	key  *rsa.PrivateKey
	cert *x509.Certificate
}

func (p staticProvider) Signer() (crypto.Signer, *x509.Certificate, error) {
	return p.key, p.cert, nil
}

func newTestClient(t *testing.T) *Client {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "eduseal test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	cfg := &model.Cfg{Sealer: model.Sealer{Metadata: model.SealMetadata{
		Location:    "SE",
		Reason:      "seal",
		Name:        "eduSeal",
		ContactInfo: "test@example.org",
	}}}

	return New(cfg, staticProvider{key: key, cert: cert}, logger.NewSimple("test"))
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)

	return base64.URLEncoding.EncodeToString(raw)
}

// classicPDF builds a one page pdf with a classic xref table and the given /Subject in /Info.
func classicPDF(subject string) []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 1 /Kids [ 3 0 R ] >>",
		"<< /Type /Page /MediaBox [0 0 200 200] /Parent 2 0 R /Resources << >> >>",
		"<< /Title (classic) /Subject (" + subject + ") >>",
	}

	var buf bytes.Buffer

	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, len(objects))

	for i, body := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}

	xref := buf.Len()

	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)

	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offset)
	}

	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info 4 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)

	return buf.Bytes()
}

func TestSeal(t *testing.T) {
	client := newTestClient(t)

	t.Run("plain pdf is sealed with transaction id keyword", func(t *testing.T) {
		out, err := client.Seal("abc-123", loadFixture(t, "plain.pdf"))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		reader, err := pdf.NewReader(bytes.NewReader(sealed), int64(len(sealed)))
		require.NoError(t, err)

		info := reader.Trailer().Key("Info")
		require.False(t, info.IsNull(), "the trailer of the sealed pdf must keep /Info")
		assert.Equal(t, "transaction_id:abc-123", info.Key("Keywords").Text())
		assert.Equal(t, "spike", info.Key("Title").Text())

		resp, err := verify.Verify(bytes.NewReader(sealed), int64(len(sealed)))
		require.NoError(t, err)
		require.Len(t, resp.Signers, 1)
		assert.True(t, resp.Signers[0].ValidSignature)
		assert.Equal(t, "eduSeal", resp.Signers[0].Name)
	})

	t.Run("encrypted pdf is rejected", func(t *testing.T) {
		for _, name := range []string{"encrypted_user_password.pdf", "encrypted_empty_password.pdf"} {
			_, err := client.Seal("abc-123", loadFixture(t, name))
			assert.ErrorIs(t, err, helpers.ErrEncryptedPDF, name)
		}
	})

	t.Run("already signed pdf is rejected", func(t *testing.T) {
		out, err := client.Seal("abc-123", loadFixture(t, "plain.pdf"))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		_, err = client.Seal("abc-124", base64.URLEncoding.EncodeToString(sealed))
		assert.ErrorIs(t, err, helpers.ErrAlreadySigned)
	})

	t.Run("pdf that contains the signature placeholder is rejected", func(t *testing.T) {
		// The text of the byte range and contents placeholders, with more zeros than any signature needs.
		placeholders := "/ByteRange[0 ********** ********** **********] /Contents<" + strings.Repeat("0", 10000) + ">"

		_, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(classicPDF(placeholders)))
		assert.ErrorIs(t, err, helpers.ErrUnsupportedPDF)
	})

	t.Run("classic pdf without placeholder text is sealed", func(t *testing.T) {
		raw := classicPDF("plain subject")

		out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		assert.True(t, bytes.HasPrefix(sealed, raw), "the seal must only append to the input")

		resp, err := verify.Verify(bytes.NewReader(sealed), int64(len(sealed)))
		require.NoError(t, err)
		require.Len(t, resp.Signers, 1)
		assert.True(t, resp.Signers[0].ValidSignature)
	})

	t.Run("input that is not base64", func(t *testing.T) {
		_, err := client.Seal("abc-123", "!!not base64!!")
		assert.ErrorIs(t, err, helpers.ErrNotBase64)
	})

	t.Run("input that is not a pdf", func(t *testing.T) {
		_, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString([]byte("hello")))
		assert.ErrorIs(t, err, helpers.ErrInvalidPDF)
	})

	t.Run("truncated pdf is rejected without panic", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "plain.pdf"))
		require.NoError(t, err)

		truncated := base64.URLEncoding.EncodeToString(raw[:len(raw)/2])

		assert.NotPanics(t, func() {
			_, err = client.Seal("abc-123", truncated)
		})
		assert.Error(t, err)
	})
}
