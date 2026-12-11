package certreloader

import (
	"crypto/tls"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Client watches a TLS cert+key file pair on disk and atomically
// reloads them when the files change. It exposes GetCertificate and
// GetClientCertificate callbacks suitable for tls.Config.
type Client struct {
	certPath  string
	keyPath   string
	cert      atomic.Pointer[tls.Certificate]
	log       *logger.Log
	watcher   *fsnotify.Watcher
	done      chan struct{}
	loop      sync.WaitGroup
	closeOnce sync.Once
}

// New loads the initial certificate and starts watching for file changes.
func New(certPath, keyPath string, log *logger.Log) (*Client, error) {
	r := &Client{
		certPath: certPath,
		keyPath:  keyPath,
		log:      log,
		done:     make(chan struct{}),
	}

	if err := r.reload(); err != nil {
		return nil, fmt.Errorf("initial cert load: %w", err)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("fsnotify new watcher: %w", err)
	}
	r.watcher = watcher

	// Watch the directories, not the files: handles atomic rename, symlink recreation, etc.
	dirs := uniqueDirs(certPath, keyPath)
	for _, d := range dirs {
		if err := watcher.Add(d); err != nil {
			watcher.Close()
			return nil, fmt.Errorf("fsnotify watch %q: %w", d, err)
		}
	}

	r.loop.Go(r.watchLoop)

	r.log.Info("Started", "cert", certPath, "key", keyPath)
	return r, nil
}

// GetCertificate is a tls.Config.GetCertificate callback (server-side).
func (r *Client) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	p := r.cert.Load()
	if p == nil {
		return nil, helpers.ErrNoCertificateLoaded
	}
	cert := *p
	return &cert, nil
}

// GetClientCertificate is a tls.Config.GetClientCertificate callback (client-side).
func (r *Client) GetClientCertificate(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	p := r.cert.Load()
	if p == nil {
		return nil, helpers.ErrNoCertificateLoaded
	}
	cert := *p
	return &cert, nil
}

// Close stops the file watcher and waits for the watch loop to exit. Safe to call multiple times.
func (r *Client) Close() error {
	var err error
	r.closeOnce.Do(func() {
		close(r.done)
		err = r.watcher.Close()
	})

	r.loop.Wait()

	return err
}

func (r *Client) reload() error {
	cert, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		return err
	}
	r.cert.Store(&cert)
	return nil
}

func (r *Client) watchLoop() {
	// Debounce: after the first relevant event, wait before reloading
	// so that both cert and key files have time to be written.
	const debounce = 2 * time.Second
	var timer *time.Timer

	certClean := filepath.Clean(r.certPath)
	keyClean := filepath.Clean(r.keyPath)

	for {
		select {
		case <-r.done:
			if timer != nil {
				timer.Stop()
			}
			return

		case event, ok := <-r.watcher.Events:
			if !ok {
				return
			}
			clean := filepath.Clean(event.Name)
			if clean != certClean && clean != keyClean {
				continue
			}
			relevant := event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) != 0
			if !relevant {
				continue
			}

			if timer == nil {
				timer = time.AfterFunc(debounce, r.debouncedReload)
			} else {
				timer.Reset(debounce)
			}

		case err, ok := <-r.watcher.Errors:
			if !ok {
				return
			}
			r.log.Error(err, "certreloader fsnotify error")
		}
	}
}

func (r *Client) debouncedReload() {
	if err := r.reload(); err != nil {
		r.log.Error(err, "certreloader reload failed, keeping previous certificate")
		return
	}
	r.log.Info("TLS certificate reloaded", "cert", r.certPath, "key", r.keyPath)
}

func uniqueDirs(paths ...string) []string {
	seen := make(map[string]struct{})
	var dirs []string
	for _, p := range paths {
		d := filepath.Dir(p)
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			dirs = append(dirs, d)
		}
	}
	return dirs
}
