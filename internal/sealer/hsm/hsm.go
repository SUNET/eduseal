// Package hsm wraps a PKCS#11 session and exposes the sealing key and certificate.
package hsm

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/asn1"
	"errors"
	"fmt"
	"io"
	"math/big"
	"path/filepath"
	"strings"
	"sync"

	"github.com/eclipse-keypont/pkcs11-go/cryptoki"
	"github.com/eclipse-keypont/pkcs11-go/p11"
)

// Client holds one PKCS#11 session. Reopen replaces it, which recovers from a dead session.
type Client struct {
	cfg model.PKCS11
	log *logger.Log

	mu     sync.Mutex
	module *p11.Module
	p11s   *p11.Session
	signer *signer
	cert   *x509.Certificate
}

// New connects to the token and loads the signing key and certificate.
func New(cfg *model.Cfg, log *logger.Log) (*Client, error) {
	c := &Client{cfg: cfg.Sealer.PKCS11, log: log.New("hsm")}

	if err := c.Reopen(); err != nil {
		return nil, err
	}

	c.log.Info("Started")

	return c, nil
}

// Reopen closes the current session, if any, and opens a new one.
func (c *Client) Reopen() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// The old session may already be dead, so a close error is not actionable.
	_ = c.closeLocked()

	if !filepath.IsAbs(c.cfg.Module) {
		return fmt.Errorf("%w: %q", helpers.ErrPKCS11ModulePath, c.cfg.Module)
	}

	module, err := p11.OpenModule(c.cfg.Module)
	if err != nil {
		return fmt.Errorf("pkcs11 open module: %w", err)
	}

	session, key, cert, err := c.openSession(module)
	if err != nil {
		_ = module.Close()
		return err
	}

	c.module, c.p11s = module, session
	c.signer = &signer{key: key, public: cert.PublicKey}
	c.cert = cert

	return nil
}

func (c *Client) openSession(module *p11.Module) (*p11.Session, p11.PrivateKey, *x509.Certificate, error) {
	slot, err := c.findSlot(module)
	if err != nil {
		return nil, p11.PrivateKey{}, nil, err
	}

	session, err := slot.OpenSession()
	if err != nil {
		return nil, p11.PrivateKey{}, nil, fmt.Errorf("pkcs11 open session: %w", err)
	}

	fail := func(err error) (*p11.Session, p11.PrivateKey, *x509.Certificate, error) {
		_ = session.Close()
		return nil, p11.PrivateKey{}, nil, err
	}

	// Another session on the same token may already hold the login.
	if err := session.Login([]byte(c.cfg.Pin)); err != nil && !errors.Is(err, cryptoki.Error(cryptoki.CKR_USER_ALREADY_LOGGED_IN)) {
		return fail(fmt.Errorf("pkcs11 login: %w", err))
	}

	key, err := session.FindPrivateKey(c.cfg.KeyLabel)
	if err != nil {
		return fail(fmt.Errorf("pkcs11 find key %q: %w", c.cfg.KeyLabel, err))
	}

	certObject, err := session.FindObject([]*cryptoki.Attribute{
		cryptoki.NewAttribute(cryptoki.CKA_CLASS, uint(cryptoki.CKO_CERTIFICATE)),
		cryptoki.NewAttribute(cryptoki.CKA_LABEL, c.cfg.CertLabel),
	})
	if err != nil {
		return fail(fmt.Errorf("pkcs11 find certificate %q: %w", c.cfg.CertLabel, err))
	}

	der, err := certObject.Attribute(cryptoki.CKA_VALUE)
	if err != nil {
		return fail(fmt.Errorf("pkcs11 read certificate %q: %w", c.cfg.CertLabel, err))
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return fail(fmt.Errorf("pkcs11 parse certificate %q: %w", c.cfg.CertLabel, err))
	}

	return session, key, cert, nil
}

// findSlot picks the slot by number, or else by token label.
func (c *Client) findSlot(module *p11.Module) (p11.Slot, error) {
	slots, err := module.Slots()
	if err != nil {
		return p11.Slot{}, fmt.Errorf("pkcs11 list slots: %w", err)
	}

	for _, slot := range slots {
		if c.cfg.Slot != nil {
			if slot.ID() == uint(*c.cfg.Slot) {
				return slot, nil
			}

			continue
		}

		info, err := slot.TokenInfo()
		if err != nil {
			continue
		}

		if strings.TrimSpace(info.Label) == c.cfg.Label {
			return slot, nil
		}
	}

	if c.cfg.Slot != nil {
		return p11.Slot{}, fmt.Errorf("%w: slot %d", helpers.ErrPKCS11NotFound, *c.cfg.Slot)
	}

	return p11.Slot{}, fmt.Errorf("%w: token %q", helpers.ErrPKCS11NotFound, c.cfg.Label)
}

// Signer returns the current signing key and certificate.
func (c *Client) Signer() (crypto.Signer, *x509.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.signer == nil || c.cert == nil {
		return nil, nil, helpers.ErrPKCS11NotOpen
	}

	return c.signer, c.cert, nil
}

// Close releases the PKCS#11 session and module. ctx is unused, the PKCS#11 calls cannot be cancelled.
func (c *Client) Close(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.closeLocked()
}

func (c *Client) closeLocked() error {
	var errs []error

	if c.p11s != nil {
		errs = append(errs, c.p11s.Close())
	}

	if c.module != nil {
		errs = append(errs, c.module.Close())
	}

	c.module, c.p11s, c.signer, c.cert = nil, nil, nil, nil

	return errors.Join(errs...)
}

// signer is a crypto.Signer backed by a token key. RSA keys use the raw CKM_RSA_PKCS
// mechanism with a DigestInfo built here, ECDSA keys use CKM_ECDSA on the digest.
type signer struct {
	key    p11.PrivateKey
	public crypto.PublicKey
}

func (s *signer) Public() crypto.PublicKey { return s.public }

func (s *signer) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	switch s.public.(type) {
	case *rsa.PublicKey:
		if _, pss := opts.(*rsa.PSSOptions); pss {
			return nil, fmt.Errorf("%w: RSA-PSS", helpers.ErrPKCS11Unsupported)
		}

		prefix, ok := digestInfoPrefix[opts.HashFunc()]
		if !ok {
			return nil, fmt.Errorf("%w: hash %v for RSA", helpers.ErrPKCS11Unsupported, opts.HashFunc())
		}

		return s.key.Sign(cryptoki.NewMechanism(cryptoki.CKM_RSA_PKCS, nil), append(append([]byte{}, prefix...), digest...))

	case *ecdsa.PublicKey:
		raw, err := s.key.Sign(cryptoki.NewMechanism(cryptoki.CKM_ECDSA, nil), digest)
		if err != nil {
			return nil, err
		}

		if len(raw) == 0 || len(raw)%2 != 0 {
			return nil, fmt.Errorf("%w: ECDSA signature length %d", helpers.ErrPKCS11BadSignature, len(raw))
		}

		half := len(raw) / 2

		return asn1.Marshal(struct{ R, S *big.Int }{
			new(big.Int).SetBytes(raw[:half]),
			new(big.Int).SetBytes(raw[half:]),
		})

	default:
		return nil, fmt.Errorf("%w: key type %T", helpers.ErrPKCS11Unsupported, s.public)
	}
}

// digestInfoPrefix is the DER DigestInfo header from RFC 8017 section 9.2, note 1.
var digestInfoPrefix = map[crypto.Hash][]byte{
	crypto.SHA1:   {0x30, 0x21, 0x30, 0x09, 0x06, 0x05, 0x2b, 0x0e, 0x03, 0x02, 0x1a, 0x05, 0x00, 0x04, 0x14},
	crypto.SHA256: {0x30, 0x31, 0x30, 0x0d, 0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x01, 0x05, 0x00, 0x04, 0x20},
	crypto.SHA384: {0x30, 0x41, 0x30, 0x0d, 0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x02, 0x05, 0x00, 0x04, 0x30},
	crypto.SHA512: {0x30, 0x51, 0x30, 0x0d, 0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x03, 0x05, 0x00, 0x04, 0x40},
}
