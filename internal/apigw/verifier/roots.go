package verifier

import (
	"crypto/x509"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const rootsCheckInterval = time.Second

// roots is a trust pool loaded from a directory and reloaded when the directory changes.
type roots struct {
	dir string
	log *logger.Log

	mu        sync.Mutex
	pool      *x509.CertPool
	modTime   time.Time
	lastCheck time.Time
}

func newRoots(dir string, log *logger.Log) (*roots, error) {
	r := &roots{dir: dir, log: log}

	if err := r.load(); err != nil {
		return nil, err
	}

	return r, nil
}

// get returns the current pool, reloading it when the directory changed since the last call.
// A failed reload keeps the previous pool.
func (r *roots) get() *x509.CertPool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if time.Since(r.lastCheck) < rootsCheckInterval {
		return r.pool
	}

	r.lastCheck = time.Now()

	info, err := os.Stat(r.dir)
	if err != nil {
		r.log.Error(err, "failed to stat validation certificates directory")
		return r.pool
	}

	if info.ModTime().Equal(r.modTime) {
		return r.pool
	}

	if err := r.loadLocked(); err != nil {
		r.log.Error(err, "failed to reload validation certificates, keeping previous")
	}

	return r.pool
}

func (r *roots) load() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.loadLocked()
}

// loadLocked reads every .crt, .pem and .der file. Unreadable files are skipped with a warning.
func (r *roots) loadLocked() error {
	info, err := os.Stat(r.dir)
	if err != nil {
		return err
	}

	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return err
	}

	names := make([]string, 0, len(entries))

	for _, entry := range entries {
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".crt", ".pem", ".der":
			names = append(names, entry.Name())
		}
	}

	sort.Strings(names)

	pool := x509.NewCertPool()
	loaded := 0

	for _, name := range names {
		certs, err := readCertificates(filepath.Join(r.dir, name))
		if err != nil {
			r.log.Info("Skipping trust root", "file", name, "error", err.Error())
			continue
		}

		for _, cert := range certs {
			pool.AddCert(cert)
		}

		loaded++

		r.log.Info("Loaded trust root", "file", name)
	}

	if loaded == 0 {
		return fmt.Errorf("%w in %s", helpers.ErrNoRootCertificates, r.dir)
	}

	r.pool, r.modTime, r.lastCheck = pool, info.ModTime(), time.Now()

	return nil
}

// readCertificates accepts PEM, with one or more certificates, or a single DER certificate.
func readCertificates(path string) ([]*x509.Certificate, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}

	var certs []*x509.Certificate

	rest := raw

	for {
		var block *pem.Block

		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}

		if block.Type != "CERTIFICATE" {
			continue
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}

		certs = append(certs, cert)
	}

	if len(certs) > 0 {
		return certs, nil
	}

	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		return nil, helpers.ErrInvalidCertificate
	}

	return []*x509.Certificate{cert}, nil
}
