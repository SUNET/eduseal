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
	"strconv"
	"strings"
	"sync"
	"time"
)

const rootsCheckInterval = time.Second

// roots is a trust pool loaded from a directory and reloaded when its certificate files change.
type roots struct {
	dir string
	log *logger.Log

	mu          sync.Mutex
	pool        *x509.CertPool
	fingerprint string
	lastCheck   time.Time
}

func newRoots(dir string, log *logger.Log) (*roots, error) {
	r := &roots{dir: dir, log: log}

	if err := r.load(); err != nil {
		return nil, err
	}

	return r, nil
}

// get returns the current pool, reloading it when a certificate file was added, removed, replaced or overwritten
// since the last call. A failed reload keeps the previous pool.
func (r *roots) get() *x509.CertPool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if time.Since(r.lastCheck) < rootsCheckInterval {
		return r.pool
	}

	r.lastCheck = time.Now()

	names, current, err := scanRoots(r.dir)
	if err != nil {
		r.log.Error(err, "failed to scan validation certificates directory")
		return r.pool
	}

	if current == r.fingerprint {
		return r.pool
	}

	if err := r.loadLocked(names, current); err != nil {
		r.log.Error(err, "failed to reload validation certificates, keeping previous")
	}

	return r.pool
}

func (r *roots) load() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	names, current, err := scanRoots(r.dir)
	if err != nil {
		return err
	}

	return r.loadLocked(names, current)
}

// scanRoots lists the .crt, .pem and .der files of dir in name order. The fingerprint changes when the directory or
// any of those files changes, including an overwrite in place, which leaves the directory modification time as it
// was. Files are followed through symbolic links, so a link that is swapped for another target is seen as well.
func scanRoots(dir string) (names []string, fingerprint string, err error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, "", err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", err
	}

	for _, entry := range entries {
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".crt", ".pem", ".der":
			names = append(names, entry.Name())
		}
	}

	sort.Strings(names)

	var sum strings.Builder

	sum.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))

	for _, name := range names {
		sum.WriteString("|" + name)

		fileInfo, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			sum.WriteString(":unreadable")
			continue
		}

		sum.WriteString(":" + strconv.FormatInt(fileInfo.Size(), 10) + ":" + strconv.FormatInt(fileInfo.ModTime().UnixNano(), 10))
	}

	return names, sum.String(), nil
}

// loadLocked reads the named files. Unreadable files are skipped with a warning. fingerprint is the one that was
// taken before the files were read, so a change during the read is noticed by the next check.
func (r *roots) loadLocked(names []string, fingerprint string) error {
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

	r.pool, r.fingerprint, r.lastCheck = pool, fingerprint, time.Now()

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
