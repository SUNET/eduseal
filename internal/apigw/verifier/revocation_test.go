package verifier

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"eduseal/pkg/logger"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crlServer serves one CRL, signed by the CA, and counts the requests. The CRL lists the serials that revoked holds,
// and it can be changed while the server runs.
type crlServer struct {
	*httptest.Server

	hits    atomic.Int32
	revoked atomic.Pointer[[]*big.Int]
	status  atomic.Int32
}

func newCRLServer(t *testing.T, caKey *rsa.PrivateKey, caCert *x509.Certificate) *crlServer {
	t.Helper()

	s := &crlServer{}
	s.status.Store(http.StatusOK)

	var number int64

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)

		if code := int(s.status.Load()); code != http.StatusOK {
			http.Error(w, "down", code)
			return
		}

		number++

		var entries []x509.RevocationListEntry

		if list := s.revoked.Load(); list != nil {
			for _, serial := range *list {
				entries = append(entries, x509.RevocationListEntry{SerialNumber: serial, RevocationTime: time.Now().Add(-time.Minute)})
			}
		}

		der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
			Number:                    big.NewInt(number),
			ThisUpdate:                time.Now().Add(-time.Minute),
			NextUpdate:                time.Now().Add(time.Hour),
			RevokedCertificateEntries: entries,
		}, caCert, caKey)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/pkix-crl")
		_, _ = w.Write(der)
	}))

	t.Cleanup(s.Close)

	return s
}

func (s *crlServer) revoke(serials ...*big.Int) { s.revoked.Store(&serials) }

// issuedLeaf returns a sealing certificate that the CA issued, with the CRL address of the server.
func issuedLeaf(t *testing.T, caKey *rsa.PrivateKey, caCert *x509.Certificate, serial int64, crlURL string) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "eduseal sealing certificate"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment,
		CRLDistributionPoints: []string{crlURL},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return key, cert
}

// newRevocationClient builds a verifier that trusts caCert and polls every interval.
func newRevocationClient(t *testing.T, caCert *x509.Certificate, interval, maxAge time.Duration) *Client {
	t.Helper()

	dir := t.TempDir()
	writeRoots(t, dir, "ca.pem", caCert)

	client, err := New(dir, "test_validator", 0, logger.NewSimple("test"), WithRevocation(interval, maxAge))
	require.NoError(t, err)

	t.Cleanup(func() { _ = client.Close(t.Context()) })

	return client
}

func verifyValid(t *testing.T, client *Client, sealed string) bool {
	t.Helper()

	got, err := client.Verify(t.Context(), sealed)
	require.NoError(t, err)
	require.Empty(t, got.Error)
	require.True(t, got.IntactSignature)

	return got.ValidSignature
}

// waitFor waits until condition holds. The poller runs in the background, so a test cannot know when it is done.
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()

	require.Eventually(t, condition, 5*time.Second, 10*time.Millisecond, what)
}

func TestRevocationCache(t *testing.T) {
	caKey, caCert := newRootCA(t, "revocation ca")
	crl := newCRLServer(t, caKey, caCert)
	url := crl.URL + "/ca.crl"

	t.Run("the request that finds a certificate never waits for the responder", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer slow.Close()

		key, leaf := issuedLeaf(t, caKey, caCert, 11, slow.URL+"/slow.crl")
		client := newRevocationClient(t, caCert, time.Hour, time.Hour)

		start := time.Now()
		valid := verifyValid(t, client, sealWith(t, key, leaf, "tx-slow"))

		assert.True(t, valid, "no answer yet means no revocation data, which is accepted")
		assert.Less(t, time.Since(start), 3*time.Second, "the verifier must not wait for a responder that never answers")
	})

	t.Run("a revoked certificate is rejected once the poller has the list", func(t *testing.T) {
		key, leaf := issuedLeaf(t, caKey, caCert, 22, url)
		crl.revoke(leaf.SerialNumber)

		client := newRevocationClient(t, caCert, time.Hour, time.Hour)
		sealed := sealWith(t, key, leaf, "tx-revoked")

		// The first look finds nothing cached, starts the poller and soft-fails.
		assert.True(t, verifyValid(t, client, sealed))

		waitFor(t, "the poller to fetch the CRL", func() bool { return client.revocation.answered(url) })

		assert.False(t, verifyValid(t, client, sealed), "the CRL lists the certificate")
	})

	t.Run("a certificate that is not revoked stays valid with a fresh list", func(t *testing.T) {
		key, leaf := issuedLeaf(t, caKey, caCert, 33, url)
		crl.revoke(big.NewInt(9999))

		client := newRevocationClient(t, caCert, time.Hour, time.Hour)
		sealed := sealWith(t, key, leaf, "tx-good")

		assert.True(t, verifyValid(t, client, sealed))

		waitFor(t, "the poller to fetch the CRL", func() bool { return client.revocation.answered(url) })

		assert.True(t, verifyValid(t, client, sealed))
	})

	t.Run("a revocation that happens later is found at the next poll", func(t *testing.T) {
		key, leaf := issuedLeaf(t, caKey, caCert, 44, url)
		crl.revoke()

		client := newRevocationClient(t, caCert, 100*time.Millisecond, time.Hour)
		sealed := sealWith(t, key, leaf, "tx-later")

		assert.True(t, verifyValid(t, client, sealed))

		waitFor(t, "the first fetch", func() bool { return client.revocation.answered(url) })
		require.True(t, verifyValid(t, client, sealed))

		crl.revoke(leaf.SerialNumber)

		waitFor(t, "the next poll to see the revocation", func() bool { return !verifyValid(t, client, sealed) })
	})

	t.Run("data older than the maximum age is not used", func(t *testing.T) {
		key, leaf := issuedLeaf(t, caKey, caCert, 55, url)
		crl.revoke(leaf.SerialNumber)

		client := newRevocationClient(t, caCert, time.Hour, time.Minute)
		sealed := sealWith(t, key, leaf, "tx-old")

		assert.True(t, verifyValid(t, client, sealed))

		waitFor(t, "the poller to fetch the CRL", func() bool { return client.revocation.answered(url) })
		require.False(t, verifyValid(t, client, sealed))

		// The answer was fetched an hour ago, and the poller has not renewed it: soft-fail.
		client.revocation.now = func() time.Time { return time.Now().Add(time.Hour) }

		assert.True(t, verifyValid(t, client, sealed), "an old answer is treated as no answer")
	})

	t.Run("a failed poll keeps the last answer until it is too old", func(t *testing.T) {
		key, leaf := issuedLeaf(t, caKey, caCert, 66, url)
		crl.revoke(leaf.SerialNumber)
		crl.status.Store(http.StatusOK)

		client := newRevocationClient(t, caCert, 50*time.Millisecond, time.Hour)
		sealed := sealWith(t, key, leaf, "tx-down")

		assert.True(t, verifyValid(t, client, sealed))

		waitFor(t, "the poller to fetch the CRL", func() bool { return client.revocation.answered(url) })

		crl.status.Store(http.StatusServiceUnavailable)
		before := crl.hits.Load()

		waitFor(t, "a failed poll", func() bool { return crl.hits.Load() > before+1 })

		assert.False(t, verifyValid(t, client, sealed), "the responder is down, and the last list still says revoked")

		crl.status.Store(http.StatusOK)
	})
}

func TestRevocationCacheDoesNotFollowThePdf(t *testing.T) {
	caKey, caCert := newRootCA(t, "revocation ca")
	crl := newCRLServer(t, caKey, caCert)

	t.Run("a certificate that the roots do not vouch for does not start a fetch", func(t *testing.T) {
		// The certificate is self-signed, so it names an address that nobody trusted. The address belongs to the
		// caller of the verifier, and the service must not request it.
		rogueKey, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)

		rogueCert := selfSignedWithCRL(t, rogueKey, crl.URL+"/rogue.crl")

		client := newRevocationClient(t, caCert, 20*time.Millisecond, time.Hour)

		got, err := client.Verify(t.Context(), sealWith(t, rogueKey, rogueCert, "tx-rogue"))
		require.NoError(t, err)
		assert.False(t, got.ValidSignature, "the roots do not vouch for the certificate")

		time.Sleep(300 * time.Millisecond)

		assert.Zero(t, crl.hits.Load(), "the address of an untrusted certificate must not be requested")
	})

	t.Run("a request that is not remembered cannot fill the cache", func(t *testing.T) {
		client := newRevocationClient(t, caCert, time.Hour, time.Hour)

		for i := range maxPendingRevocation + 50 {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, crl.URL+"/"+big.NewInt(int64(i)).String(), http.NoBody)
			require.NoError(t, err)

			_, err = client.revocation.RoundTrip(req)
			require.ErrorIs(t, err, errNotCached)
		}

		client.revocation.mu.Lock()
		defer client.revocation.mu.Unlock()

		assert.LessOrEqual(t, len(client.revocation.pending), maxPendingRevocation)
		assert.Empty(t, client.revocation.entries)
		assert.Zero(t, crl.hits.Load())
	})

	t.Run("the transport never uses the network itself", func(t *testing.T) {
		client := newRevocationClient(t, caCert, time.Hour, time.Hour)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, crl.URL+"/direct.crl", http.NoBody)
		require.NoError(t, err)

		resp, err := client.revocation.httpClient.Do(req)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}

		require.ErrorIs(t, err, errNotCached)
		assert.Zero(t, crl.hits.Load())
	})
}

// selfSignedWithCRL returns a certificate that signs for itself and names a CRL address.
func selfSignedWithCRL(t *testing.T, key *rsa.PrivateKey, crlURL string) *x509.Certificate {
	t.Helper()

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               pkix.Name{CommonName: "rogue sealing certificate"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		CRLDistributionPoints: []string{crlURL},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert
}
