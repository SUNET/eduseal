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
	"time"

	"github.com/digitorus/pdf"
	"github.com/digitorus/pdfsign"
	"github.com/digitorus/pdfsign/revocation"
)

const slowSealLimit = 4 * time.Second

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

// Seal signs a URL-safe base64 encoded PDF and returns the sealed PDF as standard base64.
func (c *Client) Seal(transactionID, data string) (string, error) {
	start := time.Now()

	signer, cert, err := c.provider.Signer()
	if err != nil {
		return "", fmt.Errorf("pkcs11 signer: %w", err)
	}

	pdfBytes, err := base64.URLEncoding.DecodeString(data)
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

	if reader.Trailer().Key("Info").GetPtr().GetID() == 0 {
		return "", helpers.ErrNoInfoDictionary
	}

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

	if elapsed := time.Since(start); elapsed > slowSealLimit {
		c.log.Error(nil, "sealing was slow", "transaction_id", transactionID, "seconds", elapsed.Seconds())
	}

	return base64.StdEncoding.EncodeToString(sealed.Bytes()), nil
}

// skipRevocation embeds no OCSP or CRL data, so sealing makes no network calls.
func skipRevocation(_, _ *x509.Certificate, _ *revocation.InfoArchival) error {
	return nil
}
