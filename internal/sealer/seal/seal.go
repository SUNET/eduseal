// Package seal signs PDF documents.
package seal

import (
	"bytes"
	"crypto"
	"crypto/x509"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/digitorus/pdf"
	"github.com/digitorus/pdfsign"
	"github.com/digitorus/pdfsign/revocation"
)

const slowSealLimit = 4 * time.Second

// urlSafeToStandard maps the URL-safe alphabet onto the standard one, so that either alphabet decodes.
var urlSafeToStandard = strings.NewReplacer("-", "+", "_", "/")

// SignerProvider returns the current signing key and certificate. It may return a new key after a session restart.
type SignerProvider interface {
	Signer() (crypto.Signer, *x509.Certificate, error)
}

// Client seals PDF documents.
type Client struct {
	meta     model.SealMetadata
	provider SignerProvider
	log      *logger.Log
}

// New creates a seal client that signs with the keys of provider.
func New(cfg *model.Cfg, provider SignerProvider, log *logger.Log) *Client {
	return &Client{
		meta:     cfg.Sealer.Metadata,
		provider: provider,
		log:      log.New("seal"),
	}
}

// Seal signs a base64 encoded PDF and returns the sealed PDF as standard base64. The input may use the standard
// or the URL-safe alphabet, as apigw accepts standard base64 and forwards it unchanged.
func (c *Client) Seal(transactionID, data string) (string, error) {
	start := time.Now()

	signer, cert, err := c.provider.Signer()
	if err != nil {
		return "", fmt.Errorf("pkcs11 signer: %w", err)
	}

	pdfBytes, err := base64.StdEncoding.DecodeString(urlSafeToStandard.Replace(data))
	if err != nil {
		return "", fmt.Errorf("%w: %w", helpers.ErrNotBase64, err)
	}

	doc, err := pdfsign.Open(bytes.NewReader(pdfBytes), int64(len(pdfBytes)))
	if errors.Is(err, pdf.ErrInvalidPassword) {
		return "", helpers.ErrEncryptedPDF
	}

	if err != nil {
		return "", fmt.Errorf("%w: %w", helpers.ErrInvalidPDF, err)
	}

	reader := doc.Reader()

	if reader.IsEncrypted() || !reader.Trailer().Key("Encrypt").IsNull() {
		return "", helpers.ErrEncryptedPDF
	}

	// The update rewrites /Info as an object of its own, so it must be an indirect dictionary. A reference to a string,
	// a number, an array or null passes the object number test, and would fail later as seal_failed, which is retried.
	info := reader.Trailer().Key("Info")
	if info.GetPtr().GetID() == 0 || info.Kind() != pdf.Dict {
		return "", helpers.ErrNoInfoDictionary
	}

	// A second signature leaves the first one without full coverage, so no seal on the file would validate.
	signed, err := hasSignature(doc)
	if err != nil {
		return "", fmt.Errorf("%w: %w", helpers.ErrInvalidPDF, err)
	}

	if signed {
		return "", helpers.ErrAlreadySigned
	}

	// An update can drop a signed field from the field tree and leave the signature in an earlier revision. The
	// field tree then shows no signature, but the verifier finds the old one there and counts it, so a seal on
	// this file would not be intact.
	if signedEarlier(pdfBytes) {
		return "", helpers.ErrAlreadySigned
	}

	inUse := inUseObjects(reader)

	// SetInfo writes /Keywords in the same revision as the signature, so the signature covers it.
	if err := doc.SetInfo("Keywords", "transaction_id:"+transactionID); err != nil {
		return "", fmt.Errorf("%w: %w", helpers.ErrSealFailed, err)
	}

	doc.Sign(signer, cert).
		SignerName(c.meta.Name).
		Location(c.meta.Location).
		Reason(c.meta.Reason).
		Contact(c.meta.ContactInfo).
		RevocationFunction(skipRevocation)

	var sealed bytes.Buffer

	if _, err := doc.Write(&sealed); err != nil {
		return "", fmt.Errorf("%w: %w", helpers.ErrSealFailed, err)
	}

	// The seal is an incremental update, so the output must start with the input. This holds for every
	// input with the pinned pdfsign. The check stays as a guard: a library that changes the original bytes
	// would otherwise return a document without a valid seal, and no error.
	if !bytes.HasPrefix(sealed.Bytes(), pdfBytes) {
		return "", fmt.Errorf("%w: the seal changed the original bytes", helpers.ErrUnsupportedPDF)
	}

	if err := checkSealed(inUse, sealed.Bytes(), transactionID); err != nil {
		return "", fmt.Errorf("%w: %w", helpers.ErrUnsupportedPDF, err)
	}

	if elapsed := time.Since(start); elapsed > slowSealLimit {
		c.log.Error(nil, "sealing was slow", "transaction_id", transactionID, "seconds", elapsed.Seconds())
	}

	return base64.StdEncoding.EncodeToString(sealed.Bytes()), nil
}

// inUseObjects returns, by object number, the reference of every object that the cross-reference data of
// the document marks as in use. The entry of a free object is the zero reference.
func inUseObjects(reader *pdf.Reader) []pdf.Ptr {
	xref := reader.Xref()
	objects := make([]pdf.Ptr, len(xref))

	for id := 1; id < len(xref); id++ {
		if ptr := xref[id].Ptr(); ptr.GetID() == uint32(id) {
			objects[id] = ptr
		}
	}

	return objects
}

// checkSealed reads the sealed pdf the way any reader of the file does, from the last trailer, and returns an
// error when the seal cannot be found there. pdfsign reports success for some inputs it cannot update, for
// example when it fails to rewrite their trailer: the output then has a signature that nothing points at, or
// objects of earlier revisions that no cross-reference table reaches.
//
// The signature itself is not verified here. This only checks that the document is what a verifier will see.
func checkSealed(inUse []pdf.Ptr, sealed []byte, transactionID string) error {
	doc, err := pdfsign.Open(bytes.NewReader(sealed), int64(len(sealed)))
	if err != nil {
		return fmt.Errorf("the sealed pdf cannot be read: %w", err)
	}

	reader := doc.Reader()
	xref := reader.Xref()

	// Every object of the original must still be in use with the same generation. A trailer that does not chain
	// to the previous cross-reference section, or an update that lost the generation of an object, fails here.
	for id, old := range inUse {
		if old.GetID() == 0 {
			continue
		}

		if id >= len(xref) || xref[id].Ptr() != old {
			return fmt.Errorf("object %d %d of the original cannot be reached in the sealed pdf", old.GetID(), old.GetGen())
		}
	}

	want := "transaction_id:" + transactionID
	if got := reader.Trailer().Key("Info").Key("Keywords").Text(); got != want {
		return fmt.Errorf("the keywords of the sealed pdf are %q, not %q", got, want)
	}

	signatures := 0

	for signature, err := range doc.Signatures() {
		if err != nil {
			return fmt.Errorf("the signatures of the sealed pdf cannot be read: %w", err)
		}

		signatures++

		byteRange := signature.ByteRange()
		if len(byteRange) != 4 || byteRange[0] != 0 || byteRange[1] > byteRange[2] || byteRange[2]+byteRange[3] != int64(len(sealed)) {
			return fmt.Errorf("the signature does not cover the whole file, its byte range is %v", byteRange)
		}

		// A signature value is a DER sequence. A placeholder that was never filled in is all zeros.
		if value := signature.Contents(); len(value) == 0 || value[0] != 0x30 {
			return errors.New("the signature of the sealed pdf holds no signature value")
		}
	}

	if signatures != 1 {
		return fmt.Errorf("the sealed pdf has %d signatures that a reader can reach, not 1", signatures)
	}

	return nil
}

// hasSignature reports whether the document already holds a signature.
func hasSignature(doc *pdfsign.Document) (bool, error) {
	next, stop := iter.Pull2(doc.Signatures())
	defer stop()

	signature, err, ok := next()
	if !ok {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return signature != nil, nil
}

var (
	eofMarker      = []byte("%%EOF")
	byteRangeToken = []byte("/ByteRange")
)

// signedEarlier reports whether an earlier revision of the file holds a signature in its field tree. A revision
// ends at a %%EOF marker. Only a revision that wrote a /ByteRange can hold a signature, so the others are not opened,
// and a file of one revision, or with no /ByteRange, costs one pass over the bytes. A revision that does not read as
// a document holds nothing, as it does for the verifier, and so does one whose text only mentions /ByteRange.
func signedEarlier(pdfBytes []byte) bool {
	// The last revision is the file itself, which the caller has checked. Line ends after its marker are not part of it.
	last := len(bytes.TrimRight(pdfBytes, "\r\n"))

	start := 0

	for start < len(pdfBytes) {
		marker := bytes.Index(pdfBytes[start:], eofMarker)
		if marker < 0 {
			return false
		}

		end := start + marker + len(eofMarker)
		wroteSignature := bytes.Contains(pdfBytes[start:end], byteRangeToken)
		start = end

		if !wroteSignature || end >= last {
			continue
		}

		doc, err := pdfsign.Open(bytes.NewReader(pdfBytes[:end]), int64(end))
		if err != nil {
			continue
		}

		if found, err := hasSignature(doc); err == nil && found {
			return true
		}
	}

	return false
}

// skipRevocation embeds no OCSP or CRL data, so sealing makes no network calls.
func skipRevocation(_, _ *x509.Certificate, _ *revocation.InfoArchival) error {
	return nil
}
