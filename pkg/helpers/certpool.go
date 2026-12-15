package helpers

import (
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
)

// LoadCertPool reads the PEM certificates in path into a pool.
func LoadCertPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read root ca: %w", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRootCA, path)
	}

	return pool, nil
}
