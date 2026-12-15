package verifier

import (
	"bytes"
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
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitorus/pdf"
	"github.com/digitorus/pdfsign"
	"github.com/digitorus/pdfsign/revocation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ocsp"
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
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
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

// forceRecheck lets the next verification look at the trust root directory, which is checked at most once a second.
func forceRecheck(client *Client) {
	client.roots.mu.Lock()
	defer client.roots.mu.Unlock()

	client.roots.lastCheck = time.Time{}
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

var byteRangePattern = regexp.MustCompile(`/ByteRange\s*\[\s*0\s+(\d+)\s+(\d+)\s+(\d+)\s*\]`)

func TestCoverageOf(t *testing.T) {
	key, cert := newRootCA(t, "eduseal coverage root")

	sealed, err := base64.StdEncoding.DecodeString(sealWith(t, key, cert, "tx-coverage"))
	require.NoError(t, err)

	loc := byteRangePattern.FindSubmatchIndex(sealed)
	require.NotNil(t, loc, "the sealed pdf must hold a ByteRange")

	number := func(group int) int {
		value, err := strconv.Atoi(string(sealed[loc[2*group]:loc[2*group+1]]))
		require.NoError(t, err)

		return value
	}

	firstLen, secondStart, secondLen := number(1), number(2), number(3)

	// withByteRange rewrites the ByteRange in place, padded with spaces to the same length, so every other offset stays.
	withByteRange := func(t *testing.T, first, start, length int) []byte {
		t.Helper()

		replacement := fmt.Sprintf("/ByteRange [0 %d %d %d]", first, start, length)
		require.LessOrEqual(t, len(replacement), loc[1]-loc[0])

		replacement += strings.Repeat(" ", loc[1]-loc[0]-len(replacement))

		out := bytes.Clone(sealed)
		copy(out[loc[0]:loc[1]], replacement)

		return out
	}

	coverage := func(t *testing.T, raw []byte) string {
		t.Helper()

		reader, err := pdf.NewReader(bytes.NewReader(raw), int64(len(raw)))
		require.NoError(t, err)

		signatures, err := signatureDicts(reader.Trailer().Key("Root"))
		require.NoError(t, err)
		require.Len(t, signatures, 1)

		return coverageOf(signatures[0], raw)
	}

	t.Run("the gap is the contents string", func(t *testing.T) {
		assert.Equal(t, CoverageEntireFile, coverage(t, sealed))
	})

	t.Run("bytes before the contents string are not signed", func(t *testing.T) {
		raw := withByteRange(t, firstLen-10, secondStart, secondLen)
		assert.Equal(t, CoverageUnclear, coverage(t, raw))
	})

	t.Run("bytes after the contents string are not signed", func(t *testing.T) {
		raw := withByteRange(t, firstLen, secondStart+1, secondLen-1)
		assert.Equal(t, CoverageUnclear, coverage(t, raw))
	})
}

func TestIsContentsGap(t *testing.T) {
	contents := "\x01\xab\xcd\x00"

	cases := map[string]struct {
		gap  string
		want bool
	}{
		"exact":                  {gap: "<01abcd00>", want: true},
		"upper case digits":      {gap: "<01ABCD00>", want: true},
		"white space in digits":  {gap: "<01ab\r\n cd 00>", want: true},
		"different digits":       {gap: "<01abcd01>", want: false},
		"shorter digits":         {gap: "<01abcd>", want: false},
		"no opening delimiter":   {gap: "01abcd00>", want: false},
		"no closing delimiter":   {gap: "<01abcd00", want: false},
		"byte before delimiters": {gap: " <01abcd00>", want: false},
		"byte after delimiters":  {gap: "<01abcd00> ", want: false},
		"not hexadecimal":        {gap: "<01abcdzz>", want: false},
		"empty":                  {gap: "", want: false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, isContentsGap([]byte(tc.gap), contents))
		})
	}
}

// buildPDF writes a pdf with a classic xref table. objects[i] is the body of object i+1, and object 1 is the catalog.
func buildPDF(objects ...string) []byte {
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

	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)

	return buf.Bytes()
}

func signatureDictsOf(t *testing.T, raw []byte) ([]pdf.Value, error) {
	t.Helper()

	reader, err := pdf.NewReader(bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)

	return signatureDicts(reader.Trailer().Key("Root"))
}

func TestSignatureDicts(t *testing.T) {
	catalog := "<< /Type /Catalog /AcroForm << /Fields [ 2 0 R ] /SigFlags 3 >> >>"

	t.Run("a field listed many times at every level is walked once", func(t *testing.T) {
		const levels = 18

		repeated := strings.Repeat("%d 0 R ", 8)

		objects := []string{catalog}

		for level := range levels {
			next := level + 3
			objects = append(objects, fmt.Sprintf("<< /T (f) /Kids [ "+repeated+"] >>", next, next, next, next, next, next, next, next))
		}

		objects = append(objects, "<< /T (leaf) >>")

		type outcome struct {
			signatures []pdf.Value
			err        error
		}

		done := make(chan outcome, 1)

		go func() {
			signatures, err := signatureDictsOf(t, buildPDF(objects...))
			done <- outcome{signatures, err}
		}()

		select {
		case got := <-done:
			require.NoError(t, got.err)
			assert.Empty(t, got.signatures)
		case <-time.After(5 * time.Second):
			t.Fatal("the walk of repeated /Kids did not end")
		}
	})

	t.Run("too many fields", func(t *testing.T) {
		const fields = 3 * maxFieldNodes

		var list strings.Builder

		objects := []string{catalog, ""}

		for i := range fields {
			fmt.Fprintf(&list, "%d 0 R ", i+3)

			objects = append(objects, "<< /T (f) >>")
		}

		objects[1] = "<< /T (root) /Kids [ " + list.String() + "] >>"

		_, err := signatureDictsOf(t, buildPDF(objects...))
		assert.ErrorIs(t, err, errTooManyFields)
	})

	t.Run("a value that is a dictionary is a signature whatever the type says", func(t *testing.T) {
		raw := buildPDF(catalog, "<< /T (decoy) /V << /ByteRange [0 1 2 3] >> >>")

		signatures, err := signatureDictsOf(t, raw)
		require.NoError(t, err)
		assert.Len(t, signatures, 1)
	})
}

// appendDecoy adds an update to a sealed pdf. The new catalog lists a decoy field in front of the original signature
// field. The decoy's value claims a /ByteRange that ends at the end of the file, with only "<>" outside it, and has
// no /Contents, so the pinned verifier skips it, and it verifies the original signature.
func appendDecoy(t *testing.T, sealed []byte) []byte {
	t.Helper()

	reader, err := pdf.NewReader(bytes.NewReader(sealed), int64(len(sealed)))
	require.NoError(t, err)

	trailer := reader.Trailer()
	root := trailer.Key("Root")

	size := int(trailer.Key("Size").Int64())
	pagesID := root.Key("Pages").GetPtr().GetID()
	fieldID := root.Key("AcroForm").Key("Fields").Index(0).GetPtr().GetID()
	infoID := trailer.Key("Info").GetPtr().GetID()

	match := regexp.MustCompile(`startxref\s+(\d+)\s+%%EOF\s*$`).FindSubmatch(sealed)
	require.NotNil(t, match, "the sealed pdf must end with startxref")

	// The sealed pdf ends with a cross-reference stream, and its /Size does not count that stream, so the new
	// objects are numbered from size+1.
	catalogID, decoyID, xrefID := size+1, size+2, size+3

	build := func(firstLen, secondStart, secondLen int) []byte {
		var buf bytes.Buffer

		buf.Write(sealed)
		buf.WriteString("\n")

		catalog := buf.Len()

		fmt.Fprintf(&buf, "%d 0 obj\n<< /Type /Catalog /Pages %d 0 R /AcroForm << /Fields [ %d 0 R %d 0 R ] /SigFlags 3 >> >>\nendobj\n",
			catalogID, pagesID, decoyID, fieldID)

		decoy := buf.Len()

		// The numbers have a fixed width, so the offsets do not depend on them.
		fmt.Fprintf(&buf, "%d 0 obj\n<< /FT /Sig /T (decoy) /V << /Type /Sig /ByteRange [0 %-10d %-10d %-10d] /Pad <> >> >>\nendobj\n",
			decoyID, firstLen, secondStart, secondLen)

		xref := buf.Len()

		// An update of a file that has a cross-reference stream needs one as well: /Prev must point at a table
		// when the update has a table. The stream is not compressed, and its three entries are 1 byte for the
		// type, 4 for the offset and 1 for the generation.
		fmt.Fprintf(&buf, "%d 0 obj\n<< /Type /XRef /Size %d /W [ 1 4 1 ] /Index [ %d 3 ] /Prev %s /Root %d 0 R /Info %d 0 R /Length 18 >>\nstream\n",
			xrefID, xrefID+1, catalogID, match[1], catalogID, infoID)

		for _, offset := range []int{catalog, decoy, xref} {
			buf.Write([]byte{1, byte(offset >> 24), byte(offset >> 16), byte(offset >> 8), byte(offset), 0})
		}

		fmt.Fprintf(&buf, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", xref)

		return buf.Bytes()
	}

	probe := build(0, 0, 0)
	gap := bytes.Index(probe, []byte("/Pad <>")) + len("/Pad ")

	return build(gap, gap+2, len(probe)-gap-2)
}

func TestVerifyDecoySignatureField(t *testing.T) {
	key, cert, certsDir := testRoot(t)
	client := newClient(t, certsDir)

	sealed, err := base64.StdEncoding.DecodeString(sealWith(t, key, cert, "tx-decoy"))
	require.NoError(t, err)

	attacked := appendDecoy(t, sealed)

	t.Run("the decoy looks like a signature of the whole file", func(t *testing.T) {
		signatures, err := signatureDictsOf(t, attacked)
		require.NoError(t, err)
		require.Len(t, signatures, 2)

		assert.Equal(t, CoverageEntireFile, coverageOf(signatures[0], attacked))
		assert.NotEqual(t, CoverageEntireFile, coverageOf(signatures[1], attacked), "the original stops before the update")
	})

	t.Run("the verdict is not intact", func(t *testing.T) {
		got, err := client.Verify(t.Context(), base64.StdEncoding.EncodeToString(attacked))
		require.NoError(t, err)

		require.Empty(t, got.Error)
		require.Equal(t, "tx-decoy", got.TransactionID, "the verdict must come from the signature check, not from a read error")

		assert.False(t, got.IntactSignature)
		assert.False(t, got.ValidSignature)
		assert.NotEqual(t, CoverageEntireFile, got.Coverage)
	})

	t.Run("the sealed pdf without the decoy is intact", func(t *testing.T) {
		got, err := client.Verify(t.Context(), base64.StdEncoding.EncodeToString(sealed))
		require.NoError(t, err)

		assert.True(t, got.IntactSignature)
		assert.True(t, got.ValidSignature)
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

// sealWithOCSP seals the plain test pdf like sealWith, and embeds an OCSP response with the given status for cert.
func sealWithOCSP(t *testing.T, key *rsa.PrivateKey, cert *x509.Certificate, transactionID string, status int) string {
	t.Helper()

	now := time.Now()

	template := ocsp.Response{
		Status:       status,
		SerialNumber: cert.SerialNumber,
		ThisUpdate:   now.Add(-time.Minute),
		NextUpdate:   now.Add(time.Hour),
	}

	if status == ocsp.Revoked {
		template.RevokedAt = now.Add(-time.Minute)
		template.RevocationReason = ocsp.KeyCompromise
	}

	response, err := ocsp.CreateResponse(cert, cert, template, key)
	require.NoError(t, err)

	return sealWithOCSPBytes(t, key, cert, transactionID, response)
}

// sealWithOCSPBytes seals the plain test pdf and embeds response, which need not be a valid OCSP response.
func sealWithOCSPBytes(t *testing.T, key *rsa.PrivateKey, cert *x509.Certificate, transactionID string, response []byte) string {
	t.Helper()

	plain, err := os.ReadFile(plainPDF)
	require.NoError(t, err)

	doc, err := pdfsign.Open(bytes.NewReader(plain), int64(len(plain)))
	require.NoError(t, err)

	require.NoError(t, doc.SetInfo("Keywords", "transaction_id:"+transactionID))

	// The revocation function is only called for the certificates of a chain.
	doc.Sign(key, cert).
		SignerName("eduSeal").
		CertificateChains([][]*x509.Certificate{{cert}}).
		RevocationFunction(func(_, _ *x509.Certificate, info *revocation.InfoArchival) error {
			return info.AddOCSP(response)
		})

	var sealed bytes.Buffer

	_, err = doc.Write(&sealed)
	require.NoError(t, err)

	return base64.StdEncoding.EncodeToString(sealed.Bytes())
}

func TestVerifyEmbeddedRevocation(t *testing.T) {
	key, cert, certsDir := testRoot(t)
	client := newClient(t, certsDir)

	t.Run("an embedded response that marks the signer revoked is not valid", func(t *testing.T) {
		got, err := client.Verify(t.Context(), sealWithOCSP(t, key, cert, "tx-revoked", ocsp.Revoked))
		require.NoError(t, err)

		require.Empty(t, got.Error)
		require.Equal(t, "tx-revoked", got.TransactionID, "the verdict must come from the signature check, not from a read error")

		assert.True(t, got.IntactSignature, "the signature itself is fine")
		assert.False(t, got.ValidSignature)
	})

	t.Run("an embedded response that marks the signer good is valid", func(t *testing.T) {
		got, err := client.Verify(t.Context(), sealWithOCSP(t, key, cert, "tx-good", ocsp.Good))
		require.NoError(t, err)

		require.Empty(t, got.Error)

		assert.True(t, got.IntactSignature)
		assert.True(t, got.ValidSignature)
	})

	// The test certificate has no extended key usage, so the library joins that error with the revocation error.
	t.Run("an embedded response that cannot be parsed is not valid", func(t *testing.T) {
		got, err := client.Verify(t.Context(), sealWithOCSPBytes(t, key, cert, "tx-garbage", []byte{0x30, 0x00}))
		require.NoError(t, err)

		require.Empty(t, got.Error)
		require.Equal(t, "tx-garbage", got.TransactionID, "the verdict must come from the signature check, not from a read error")

		assert.True(t, got.IntactSignature, "the signature itself is fine")
		assert.False(t, got.ValidSignature)
	})
}

func TestBlockingErrors(t *testing.T) {
	keyUsage := errors.New("certificate has no Extended Key Usage extension")
	parseErr := errors.New("Failed to parse OCSP response: malformed")
	chain := errors.New("certificate chain could not be verified")

	cases := map[string]struct {
		errs []error
		want []string
	}{
		"no errors":                  {errs: nil, want: nil},
		"key usage alone is dropped": {errs: []error{keyUsage}, want: nil},
		"other error is kept":        {errs: []error{parseErr}, want: []string{parseErr.Error()}},
		"joined key usage and revocation keeps only the revocation": {
			errs: []error{errors.Join(keyUsage, parseErr)},
			want: []string{parseErr.Error()},
		},
		"nested joins are unwrapped": {
			errs: []error{errors.Join(keyUsage, errors.Join(chain, parseErr))},
			want: []string{chain.Error(), parseErr.Error()},
		},
		"joined key usage errors are all dropped": {
			errs: []error{errors.Join(keyUsage, keyUsage)},
			want: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, blockingErrors(tc.errs))
		})
	}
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
		forceRecheck(client)

		assertValid(t, client, sealedA, "tx-a")
		assertValid(t, client, sealedB, "tx-b")
	})

	t.Run("root overwritten in place is picked up", func(t *testing.T) {
		dir := t.TempDir()
		writeRoots(t, dir, "root.pem", certA)

		client := newClient(t, dir)

		assertValid(t, client, sealedA, "tx-a")
		assertUntrusted(t, client, sealedB)

		info, err := os.Stat(dir)
		require.NoError(t, err)

		writeRoots(t, dir, "root.pem", certB)

		// Overwriting a file leaves the directory mtime as it was. Restore it in case the filesystem moved it, and move
		// the file mtime so that a coarse clock cannot hide the change.
		require.NoError(t, os.Chtimes(dir, info.ModTime(), info.ModTime()))

		future := time.Now().Add(time.Minute)
		require.NoError(t, os.Chtimes(filepath.Join(dir, "root.pem"), future, future))

		forceRecheck(client)

		assertUntrusted(t, client, sealedA)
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
