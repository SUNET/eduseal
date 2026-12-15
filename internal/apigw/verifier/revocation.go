package verifier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"eduseal/pkg/logger"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// maxRevocationBody bounds one OCSP response or CRL. The CRL of a large CA is several megabytes.
	maxRevocationBody = 32 << 20

	// maxRevocationRequestBody bounds the body of one OCSP request, which is a few hundred bytes.
	maxRevocationRequestBody = 64 << 10

	// maxPendingRevocation bounds the requests that are remembered until their address is trusted.
	maxPendingRevocation = 256

	// maxRevocationEntries bounds the requests that the poller repeats.
	maxRevocationEntries = 1024

	revocationFetchTimeout = 30 * time.Second
)

var errNotCached = errors.New("revocation data is not cached")

// revocationEntry is one request that the poller repeats, and the last answer to it. method, url, body and header never
// change after the entry is made. data, contentType and fetched are guarded by revocationCache.mu.
type revocationEntry struct {
	method string
	url    string
	body   []byte
	header http.Header

	data        []byte
	contentType string
	fetched     time.Time
}

// revocationCache is an http.RoundTripper for the OCSP and CRL requests of the pdfsign verifier. It never uses the
// network for a request. An answer that a background poller fetched less than maxAge ago is returned, and anything else
// is an error, which the verifier takes as "no revocation data" and goes on.
//
// The verifier asks for the addresses that the signing certificate of the uploaded pdf names, so the pdf decides which
// address is asked for. Fetching those would let a caller make this service request any address. A request is
// therefore remembered, and the poller repeats it only once an address is trusted: trust is given for the addresses of
// a certificate that chains to the trusted roots, which only the CA of those roots can issue.
type revocationCache struct {
	log      *logger.Log
	client   *http.Client
	interval time.Duration
	maxAge   time.Duration
	now      func() time.Time

	// httpClient is the client that the verifier hands to pdfsign. Its transport is this cache.
	httpClient *http.Client

	mu      sync.Mutex
	trusted map[string]bool
	pending map[string]*revocationEntry
	entries map[string]*revocationEntry

	kick   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func newRevocationCache(interval, maxAge time.Duration, log *logger.Log) *revocationCache {
	ctx, cancel := context.WithCancel(context.Background())

	c := &revocationCache{
		log:      log,
		client:   &http.Client{Timeout: revocationFetchTimeout},
		interval: interval,
		maxAge:   maxAge,
		now:      time.Now,
		trusted:  make(map[string]bool),
		pending:  make(map[string]*revocationEntry),
		entries:  make(map[string]*revocationEntry),
		kick:     make(chan struct{}, 1),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}

	c.httpClient = &http.Client{Transport: c, Timeout: verifyHTTPTimeout}

	go c.run()

	return c
}

// RoundTrip answers from the cache and never from the network.
func (c *revocationCache) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := readRevocationRequestBody(req)
	if err != nil {
		return nil, err
	}

	url := req.URL.String()
	key := revocationKey(req.Method, url, body)

	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, ok := c.entries[key]; ok {
		if entry.data != nil && c.now().Sub(entry.fetched) <= c.maxAge {
			return entry.response(req), nil
		}

		return nil, fmt.Errorf("%w: %s", errNotCached, url)
	}

	entry := &revocationEntry{method: req.Method, url: url, body: body, header: req.Header.Clone()}

	switch {
	case c.trusted[url]:
		if len(c.entries) < maxRevocationEntries {
			c.entries[key] = entry
			c.wake()
		}
	case len(c.pending) < maxPendingRevocation:
		c.pending[key] = entry
	}

	return nil, fmt.Errorf("%w: %s", errNotCached, url)
}

// trustCertificate trusts the OCSP and CRL addresses of cert, and starts the poller on the requests that were made to
// them. The caller has checked that cert chains to the trusted roots.
func (c *revocationCache) trustCertificate(cert *x509.Certificate) {
	if cert == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	added := false

	for _, url := range append(append([]string{}, cert.OCSPServer...), cert.CRLDistributionPoints...) {
		if !c.trusted[url] {
			c.trusted[url] = true
			added = true
		}
	}

	if !added {
		return
	}

	for key, entry := range c.pending {
		if c.trusted[entry.url] && len(c.entries) < maxRevocationEntries {
			c.entries[key] = entry
			delete(c.pending, key)
		}
	}

	c.wake()
}

// wake asks the poller to fetch what it has not fetched yet. The caller holds c.mu or needs no lock.
func (c *revocationCache) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (c *revocationCache) run() {
	defer close(c.done)

	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.kick:
			c.refresh(false)
		case <-ticker.C:
			c.refresh(true)
		}
	}
}

// refresh fetches every entry, or only the entries that have no answer yet. A failed fetch keeps the old answer, which
// stays in use until it is older than maxAge.
func (c *revocationCache) refresh(all bool) {
	c.mu.Lock()

	var todo []*revocationEntry

	for _, entry := range c.entries {
		if all || entry.data == nil {
			todo = append(todo, entry)
		}
	}

	c.mu.Unlock()

	for _, entry := range todo {
		if c.ctx.Err() != nil {
			return
		}

		data, contentType, err := c.fetch(entry)
		if err != nil {
			c.log.Error(err, "Failed to fetch revocation data", "url", entry.url)
			continue
		}

		c.mu.Lock()
		entry.data, entry.contentType, entry.fetched = data, contentType, c.now()
		c.mu.Unlock()

		c.log.Debug("Fetched revocation data", "url", entry.url, "bytes", len(data))
	}
}

func (c *revocationCache) fetch(entry *revocationEntry) ([]byte, string, error) {
	var body io.Reader
	if len(entry.body) > 0 {
		body = bytes.NewReader(entry.body)
	}

	req, err := http.NewRequestWithContext(c.ctx, entry.method, entry.url, body)
	if err != nil {
		return nil, "", err
	}

	req.Header = entry.header.Clone()

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, "", err
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRevocationBody+1))
	if err != nil {
		return nil, "", err
	}

	if len(data) > maxRevocationBody {
		return nil, "", fmt.Errorf("the answer is larger than %d bytes", maxRevocationBody)
	}

	return data, resp.Header.Get("Content-Type"), nil
}

// close stops the poller and waits for it, or for ctx.
func (c *revocationCache) close(ctx context.Context) error {
	c.cancel()

	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the revocation poller: %w", ctx.Err())
	}
}

// answered reports whether url has an answer in the cache. It is for tests.
func (c *revocationCache) answered(url string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, entry := range c.entries {
		if entry.url == url && entry.data != nil {
			return true
		}
	}

	return false
}

func (e *revocationEntry) response(req *http.Request) *http.Response {
	header := http.Header{}
	if e.contentType != "" {
		header.Set("Content-Type", e.contentType)
	}

	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(e.data)),
		ContentLength: int64(len(e.data)),
		Request:       req,
	}
}

func readRevocationRequestBody(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}

	defer req.Body.Close()

	body, err := io.ReadAll(io.LimitReader(req.Body, maxRevocationRequestBody+1))
	if err != nil {
		return nil, err
	}

	if len(body) > maxRevocationRequestBody {
		return nil, errors.New("the revocation request is too large")
	}

	return body, nil
}

func revocationKey(method, url string, body []byte) string {
	sum := sha256.Sum256(body)

	return method + " " + url + " " + hex.EncodeToString(sum[:])
}
