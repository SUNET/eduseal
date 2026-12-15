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
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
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

var documentSigningEKU = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 36}

// verifySealed verifies a sealed pdf with the fluent API of pdfsign. The test certificate signs for itself, so it is
// trusted as its own root. Valid is true only when the signature holds and no validation error is left.
func verifySealed(t *testing.T, sealed []byte) []pdfsign.SignatureVerifyResult {
	t.Helper()

	doc, err := pdfsign.Open(bytes.NewReader(sealed), int64(len(sealed)))
	require.NoError(t, err)

	result := doc.Verify().TrustSelfSigned(true)
	require.NoError(t, result.Err())

	return result.Signatures()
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
		// The Document Signing EKU of RFC 9336, which the verification of pdfsign requires. Go has no constant for it.
		UnknownExtKeyUsage: []asn1.ObjectIdentifier{documentSigningEKU},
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
// The /Info dictionary is object 4 and has the given generation number.
func classicPDF(infoGeneration int, subject string) []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 1 /Kids [ 3 0 R ] >>",
		"<< /Type /Page /MediaBox [0 0 200 200] /Parent 2 0 R /Resources << >> >>",
		"<< /Title (classic) /Subject (" + subject + ") >>",
	}

	generation := func(i int) int {
		if i == 3 {
			return infoGeneration
		}

		return 0
	}

	var buf bytes.Buffer

	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, len(objects))

	for i, body := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d %d obj\n%s\nendobj\n", i+1, generation(i), body)
	}

	xref := buf.Len()

	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)

	for i, offset := range offsets {
		fmt.Fprintf(&buf, "%010d %05d n \n", offset, generation(i))
	}

	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info 4 %d R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, infoGeneration, xref)

	return buf.Bytes()
}

// objectsPDF builds a pdf with a classic xref table from the given objects, numbered from 1. Object 1 is the catalog
// and object 4 is the /Info dictionary.
func objectsPDF(objects ...string) []byte {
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

var startxrefPattern = regexp.MustCompile(`startxref\s+(\d+)\s+%%EOF\s*$`)

// previousXref returns the offset that the last startxref of pdfBytes names.
func previousXref(t *testing.T, pdfBytes []byte) int {
	t.Helper()

	match := startxrefPattern.FindSubmatch(pdfBytes)
	require.NotNil(t, match, "the pdf has no startxref")

	offset, err := strconv.Atoi(string(match[1]))
	require.NoError(t, err)

	return offset
}

// dropSignatureField appends an update, with a cross-reference stream as the seal of this package writes, whose catalog
// has no /AcroForm. The signature stays in the earlier revision, and no field tree reaches it.
func dropSignatureField(t *testing.T, signed []byte) []byte {
	t.Helper()

	reader, err := pdf.NewReader(bytes.NewReader(signed), int64(len(signed)))
	require.NoError(t, err)

	trailer := reader.Trailer()
	root := trailer.Key("Root")
	rootPtr := root.GetPtr()
	pagesPtr := root.Key("Pages").GetPtr()
	infoPtr := trailer.Key("Info").GetPtr()
	xrefStreamID := len(reader.Xref())

	var out bytes.Buffer

	out.Write(signed)

	catalogOffset := out.Len()
	fmt.Fprintf(&out, "%d %d obj\n<< /Type /Catalog /Pages %d %d R >>\nendobj\n", rootPtr.GetID(), rootPtr.GetGen(), pagesPtr.GetID(), pagesPtr.GetGen())

	streamOffset := out.Len()

	entry := func(offset int) []byte {
		b := make([]byte, 6)
		b[0] = 1
		binary.BigEndian.PutUint32(b[1:5], uint32(offset))

		return b
	}

	data := append(entry(catalogOffset), entry(streamOffset)...)

	fmt.Fprintf(&out, "%d 0 obj\n<< /Type /XRef /Length %d /W [ 1 4 1 ] /Prev %d /Size %d /Index [ %d 1 %d 1 ] /Root %d %d R /Info %d %d R >>\nstream\n",
		xrefStreamID, len(data), previousXref(t, signed), xrefStreamID+1, rootPtr.GetID(), xrefStreamID, rootPtr.GetID(), rootPtr.GetGen(), infoPtr.GetID(), infoPtr.GetGen())
	out.Write(data)
	fmt.Fprintf(&out, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", streamOffset)

	return out.Bytes()
}

// updateInfo appends a second revision, with a classic cross-reference section, that replaces the /Info dictionary
// (object 4 of classicPDF) with a new /Title.
func updateInfo(t *testing.T, base []byte) []byte {
	t.Helper()

	var out bytes.Buffer

	out.Write(base)

	offset := out.Len()
	out.WriteString("4 0 obj\n<< /Title (second revision) >>\nendobj\n")

	xref := out.Len()
	fmt.Fprintf(&out, "xref\n4 1\n%010d 00000 n \n", offset)
	fmt.Fprintf(&out, "trailer\n<< /Size 5 /Root 1 0 R /Info 4 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", previousXref(t, base), xref)

	return out.Bytes()
}

// trailerPDF builds a one page pdf with a classic xref table whose trailer dictionary is the given text, with the
// given line ending. Object 4 is the /Info dictionary.
func trailerPDF(trailer, lineEnding string) []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 1 /Kids [ 3 0 R ] >>",
		"<< /Type /Page /MediaBox [0 0 200 200] /Parent 2 0 R /Resources << >> >>",
		"<< /Title (trailer) >>",
	}

	var buf bytes.Buffer

	buf.WriteString("%PDF-1.4")
	buf.WriteString(lineEnding)

	offsets := make([]int, len(objects))

	for i, body := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj%s%s%sendobj%s", i+1, lineEnding, body, lineEnding, lineEnding)
	}

	xref := buf.Len()

	fmt.Fprintf(&buf, "xref%s0 %d%s0000000000 65535 f %s", lineEnding, len(objects)+1, lineEnding, lineEnding)

	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n %s", offset, lineEnding)
	}

	fmt.Fprintf(&buf, "trailer%s%s%sstartxref%s%d%s%%%%EOF%s", lineEnding, trailer, lineEnding, lineEnding, xref, lineEnding, lineEnding)

	return buf.Bytes()
}

// twoRevisionPDF is a pdf with two revisions: the second one adds object 5 and chains to the first with /Prev.
func twoRevisionPDF(trailer string) []byte {
	first := trailerPDF("<< /Size 5 /Root 1 0 R /Info 4 0 R >>", "\n")
	firstXref := bytes.LastIndex(first, []byte("\nxref\n")) + 1

	var buf bytes.Buffer

	buf.Write(first)

	object := buf.Len()

	buf.WriteString("5 0 obj\n<< /Note (second revision) >>\nendobj\n")

	xref := buf.Len()

	fmt.Fprintf(&buf, "xref\n5 1\n%010d 00000 n \ntrailer\n", object)
	fmt.Fprintf(&buf, trailer, firstXref)
	fmt.Fprintf(&buf, "\nstartxref\n%d\n%%%%EOF\n", xref)

	return buf.Bytes()
}

func TestSealTrailers(t *testing.T) {
	client := newTestClient(t)

	inputs := map[string][]byte{
		"single spaces":                         trailerPDF("<< /Size 5 /Root 1 0 R /Info 4 0 R >>", "\n"),
		"tabs at the start of lines":            trailerPDF("<<\n\t/Size 5\n\t/Root 1 0 R\n\t/Info 4 0 R\n>>", "\n"),
		"CRLF line endings":                     trailerPDF("<<\r\n/Size 5\r\n/Root 1 0 R\r\n/Info 4 0 R\r\n>>", "\r\n"),
		"key text inside a string":              trailerPDF("<< /Size 5 /Root 1 0 R /Info 4 0 R /Note (Size 5 and Root 1 0 R) >>", "\n"),
		"a key that starts like /Size":          trailerPDF("<< /Size 5 /Root 1 0 R /Info 4 0 R /SizeHint 50 >>", "\n"),
		"two revisions with single spaces":      twoRevisionPDF("<< /Size 6 /Root 1 0 R /Info 4 0 R /Prev %d >>"),
		"two spaces between keys and values":    trailerPDF("<<  /Size  5  /Root  1 0 R  /Info 4 0 R  >>", "\n"),
		"a value on a line of its own":          trailerPDF("<<\n/Size\n5\n/Root\n1 0 R\n/Info\n4 0 R\n>>", "\n"),
		"a newline between /Root and its value": trailerPDF("<< /Size 5 /Root\n 1 0 R /Info 4 0 R >>", "\n"),
		"two revisions with two spaces":         twoRevisionPDF("<<  /Size  6  /Root  1 0 R  /Info 4 0 R  /Prev  %d  >>"),
	}

	// pdfsign builds the trailer of the update from the values of the reader, so every spelling seals.
	for name, raw := range inputs {
		t.Run(name, func(t *testing.T) {
			out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
			require.NoError(t, err)

			sealed, err := base64.StdEncoding.DecodeString(out)
			require.NoError(t, err)

			signatures := verifySealed(t, sealed)
			require.Len(t, signatures, 1)
			assert.True(t, signatures[0].Valid, "%v", signatures[0].Errors)
		})
	}
}

func TestCheckSealed(t *testing.T) {
	client := newTestClient(t)

	raw := classicPDF(0, "plain subject")

	doc, err := pdfsign.Open(bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)

	inUse := inUseObjects(doc.Reader())

	out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
	require.NoError(t, err)

	sealed, err := base64.StdEncoding.DecodeString(out)
	require.NoError(t, err)

	t.Run("a sealed pdf passes", func(t *testing.T) {
		assert.NoError(t, checkSealed(inUse, sealed, "abc-123"))
	})

	t.Run("keywords of another transaction", func(t *testing.T) {
		err := checkSealed(inUse, sealed, "abc-999")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "keywords")
	})

	t.Run("the original is not what the sealed pdf continues", func(t *testing.T) {
		other := trailerPDF("<< /Size 5 /Root 1 0 R /Info 4 0 R >>", "\n")

		otherDoc, err := pdfsign.Open(bytes.NewReader(other), int64(len(other)))
		require.NoError(t, err)

		// A fifth object that the sealed pdf does not have in use.
		inUse := append(inUseObjects(otherDoc.Reader()), pdf.NewPtr(40, 0))

		err = checkSealed(inUse, sealed, "abc-123")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "object 40 0")
	})

	t.Run("bytes after the signature", func(t *testing.T) {
		err := checkSealed(inUse, append(bytes.Clone(sealed), "\n% appended\n"...), "abc-123")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cover the whole file")
	})

	t.Run("a pdf that is not readable", func(t *testing.T) {
		err := checkSealed(inUse, []byte("not a pdf"), "abc-123")
		assert.Error(t, err)
	})

	t.Run("a pdf with the right keywords but without a signature", func(t *testing.T) {
		// The subject ends its string early and adds the keywords that a seal would add, so only the signature is missing.
		unsigned := classicPDF(0, "x) /Keywords (transaction_id:abc-123")

		unsignedDoc, err := pdfsign.Open(bytes.NewReader(unsigned), int64(len(unsigned)))
		require.NoError(t, err)

		err = checkSealed(inUseObjects(unsignedDoc.Reader()), unsigned, "abc-123")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "0 signatures")
	})

	t.Run("a signature value that was never filled in", func(t *testing.T) {
		start := bytes.Index(sealed, []byte("/Contents<")) + len("/Contents<")
		end := start + bytes.IndexByte(sealed[start:], '>')

		empty := bytes.Clone(sealed)
		copy(empty[start:end], bytes.Repeat([]byte("0"), end-start))

		err := checkSealed(inUse, empty, "abc-123")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no signature value")
	})

	t.Run("a pdf that has not been sealed at all", func(t *testing.T) {
		err := checkSealed(inUse, raw, "abc-123")
		require.Error(t, err)
	})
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

		signatures := verifySealed(t, sealed)
		require.Len(t, signatures, 1)
		assert.True(t, signatures[0].Valid, "%v", signatures[0].Errors)
		assert.Equal(t, "eduSeal", signatures[0].SignerName)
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

	t.Run("a signature that an update removed from the field tree is still found", func(t *testing.T) {
		out, err := client.Seal("abc-123", loadFixture(t, "plain.pdf"))
		require.NoError(t, err)

		signed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		updated := dropSignatureField(t, signed)

		// The update is a document of its own: no field tree reaches the signature any more.
		doc, err := pdfsign.Open(bytes.NewReader(updated), int64(len(updated)))
		require.NoError(t, err)

		now, err := hasSignature(doc)
		require.NoError(t, err)
		require.False(t, now, "the field tree of the updated file must not reach the signature")

		_, err = client.Seal("abc-124", base64.URLEncoding.EncodeToString(updated))
		assert.ErrorIs(t, err, helpers.ErrAlreadySigned)
	})

	t.Run("an earlier revision that only mentions /ByteRange does not stop the seal", func(t *testing.T) {
		// The first revision holds the text of a byte range in a string, and no signature.
		raw := updateInfo(t, classicPDF(0, "the text /ByteRange [ 0 1 2 3 ]"))
		require.Equal(t, 2, strings.Count(string(raw), "%%EOF"))

		out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		signatures := verifySealed(t, sealed)
		require.Len(t, signatures, 1)
		assert.True(t, signatures[0].Valid, "%v", signatures[0].Errors)
	})

	t.Run("pdf that contains the signature placeholder text is sealed without touching it", func(t *testing.T) {
		// The text of the byte range and contents placeholders, with more zeros than any signature needs.
		// pdfsign used to find this text before its own placeholders and write the signature over it.
		placeholders := "/ByteRange[0 ********** ********** **********] /Contents<" + strings.Repeat("0", 10000) + ">"
		raw := classicPDF(0, placeholders)

		out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		assert.True(t, bytes.HasPrefix(sealed, raw), "the seal must only append to the input")

		signatures := verifySealed(t, sealed)
		require.Len(t, signatures, 1)
		assert.True(t, signatures[0].Valid, "%v", signatures[0].Errors)
	})

	t.Run("info dictionary with generation 1 is updated as generation 1", func(t *testing.T) {
		raw := classicPDF(1, "plain subject")

		out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		// The reader of pdfsign finds the dictionary through the trailer whatever its generation is, so the
		// bytes of the update are checked. A strict reader follows /Info 4 1 R to the object 4 1 only.
		update := string(sealed[len(raw):])

		assert.Contains(t, update, "\n4 1 obj\n")
		assert.NotContains(t, update, "\n4 0 obj\n")
		assert.Regexp(t, `(?m)^4 1\r?\n\d{10} 00001 n`, update)
		assert.Contains(t, update, "/Info 4 1 R")
		assert.Contains(t, update[:strings.Index(update, "xref")], "transaction_id:abc-123")

		// A second seal is refused because of the signature, not because /Info went missing.
		_, err = client.Seal("abc-124", base64.URLEncoding.EncodeToString(sealed))
		assert.ErrorIs(t, err, helpers.ErrAlreadySigned)
	})

	t.Run("classic pdf without placeholder text is sealed", func(t *testing.T) {
		raw := classicPDF(0, "plain subject")

		out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
		require.NoError(t, err)

		sealed, err := base64.StdEncoding.DecodeString(out)
		require.NoError(t, err)

		assert.True(t, bytes.HasPrefix(sealed, raw), "the seal must only append to the input")

		signatures := verifySealed(t, sealed)
		require.Len(t, signatures, 1)
		assert.True(t, signatures[0].Valid, "%v", signatures[0].Errors)
	})

	t.Run("standard and URL-safe base64 give the same seal input", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "plain.pdf"))
		require.NoError(t, err)

		standard := base64.StdEncoding.EncodeToString(raw)
		urlSafe := base64.URLEncoding.EncodeToString(raw)

		require.NotEqual(t, standard, urlSafe, "the fixture must hold characters that differ between the alphabets")
		require.True(t, strings.ContainsAny(standard, "+/"))

		for name, data := range map[string]string{"standard": standard, "url-safe": urlSafe} {
			out, err := client.Seal("abc-123", data)
			require.NoError(t, err, name)

			sealed, err := base64.StdEncoding.DecodeString(out)
			require.NoError(t, err, name)

			assert.True(t, bytes.HasPrefix(sealed, raw), name)

			signatures := verifySealed(t, sealed)
			require.Len(t, signatures, 1, name)
			assert.True(t, signatures[0].Valid, "%s: %v", name, signatures[0].Errors)
		}
	})

	t.Run("input that is not base64", func(t *testing.T) {
		_, err := client.Seal("abc-123", "!!not base64!!")
		assert.ErrorIs(t, err, helpers.ErrNotBase64)
	})

	t.Run("input that is not a pdf", func(t *testing.T) {
		_, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString([]byte("hello")))
		assert.ErrorIs(t, err, helpers.ErrInvalidPDF)
	})

	t.Run("an /Info that is not a dictionary is rejected as no_info_dictionary", func(t *testing.T) {
		// The trailer points at an object, so the object number test passes. The update cannot rewrite it, and used to
		// fail as seal_failed, which is retried and never answered.
		pages := "<< /Type /Pages /Count 1 /Kids [ 3 0 R ] >>"
		page := "<< /Type /Page /MediaBox [0 0 200 200] /Parent 2 0 R /Resources << >> >>"

		for name, info := range map[string]string{
			"string":  "(just a string)",
			"integer": "42",
			"array":   "[ 1 2 3 ]",
			"null":    "null",
		} {
			t.Run(name, func(t *testing.T) {
				raw := objectsPDF("<< /Type /Catalog /Pages 2 0 R >>", pages, page, info)

				_, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
				assert.ErrorIs(t, err, helpers.ErrNoInfoDictionary)
			})
		}
	})

	t.Run("a page tree that refers to itself is answered, not followed", func(t *testing.T) {
		// The pages object lists itself as its only kid. pdfsign used to loop in Open, and then to overflow the
		// stack in Write, which ends the process and cannot be recovered. The replacement keeps the length of the
		// text, so the cross-reference offsets stay right.
		raw := bytes.Replace(classicPDF(0, "cycle"), []byte("/Kids [ 3 0 R ]"), []byte("/Kids [ 2 0 R ]"), 1)
		require.Contains(t, string(raw), "/Kids [ 2 0 R ]")

		type result struct {
			out string
			err error
		}

		done := make(chan result, 1)

		go func() {
			out, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
			done <- result{out: out, err: err}
		}()

		select {
		case got := <-done:
			assert.Error(t, got.err)
			assert.Empty(t, got.out)
		case <-time.After(5 * time.Second):
			t.Fatal("Seal did not return for a page tree that refers to itself")
		}
	})

	t.Run("a metadata dictionary that refers to itself is answered, not followed", func(t *testing.T) {
		// pdfsign copies the /Info dictionary and the catalog into the update. A value that carries the number of the
		// object being copied is taken as a direct value, so an entry that points back at that object used to be
		// expanded without end, until the stack overflowed. That is a fatal error: it ends the process, and recover
		// cannot catch it.
		pages := "<< /Type /Pages /Count 1 /Kids [ 3 0 R ] >>"
		page := "<< /Type /Page /MediaBox [0 0 200 200] /Parent 2 0 R /Resources << >> >>"

		cases := map[string][]byte{
			"info entry":    objectsPDF("<< /Type /Catalog /Pages 2 0 R >>", pages, page, "<< /Title 4 0 R /Author (a) >>"),
			"info array":    objectsPDF("<< /Type /Catalog /Pages 2 0 R >>", pages, page, "<< /Title (t) /List [ 4 0 R ] >>"),
			"catalog entry": objectsPDF("<< /Type /Catalog /Pages 2 0 R /Names 1 0 R >>", pages, page, "<< /Title (t) >>"),
		}

		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				done := make(chan error, 1)

				go func() {
					_, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(raw))
					done <- err
				}()

				select {
				case err := <-done:
					assert.Error(t, err)
				case <-time.After(5 * time.Second):
					t.Fatal("Seal did not return")
				}
			})
		}

		// The same documents without the reference are sealed, so the test does not pass for another reason.
		clean := objectsPDF("<< /Type /Catalog /Pages 2 0 R >>", pages, page, "<< /Title (t) /Author (a) >>")

		_, err := client.Seal("abc-123", base64.URLEncoding.EncodeToString(clean))
		assert.NoError(t, err)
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
