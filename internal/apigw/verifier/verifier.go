// Package verifier validates sealed PDF documents in process.
package verifier

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"

	"github.com/digitorus/pdf"
	"github.com/digitorus/pdfsign/verify"
)

// Coverage values, named as pyHanko names them.
const (
	CoverageUnclear                   = "UNCLEAR"
	CoverageContiguousBlockFromStart  = "CONTIGUOUS_BLOCK_FROM_START"
	CoverageEntireRevision            = "ENTIRE_REVISION"
	CoverageEntireFile                = "ENTIRE_FILE"
	ModificationNone                  = "NONE"
	ModificationOther                 = "OTHER"
	defaultMaxConcurrentVerifications = 8
	verifyHTTPTimeout                 = 10 * time.Second

	// noTransactionIDMessage is part of the validate API reply, so callers can match on it.
	noTransactionIDMessage = "No transaction_id found in sealed PDF"
)

// Result is the outcome of one verification. Document problems are reported in Error, not as a Go error.
type Result struct {
	IntactSignature   bool
	ValidSignature    bool
	TransactionID     string
	Coverage          string
	ModificationLevel string
	DocMDPOK          bool
	Error             string
	Backend           string
}

// Client validates sealed PDFs against a directory of trust roots.
type Client struct {
	backend    string
	log        *logger.Log
	roots      *roots
	slots      chan struct{}
	revocation *revocationCache
}

// Option changes how New builds the client.
type Option func(*Client)

// WithRevocation turns on the revocation check of the sealing certificate. A background poller fetches the OCSP
// responses and CRLs that the certificate names, every poll interval. Verify only reads what the poller fetched, so it
// never waits for the network. An answer that is older than maxAge is not used, and the check then soft-fails: the
// certificate is accepted as if it had no revocation data. Close stops the poller.
func WithRevocation(pollInterval, maxAge time.Duration) Option {
	return func(c *Client) {
		c.revocation = newRevocationCache(pollInterval, maxAge, c.log.New("revocation"))
	}
}

// New loads the trust roots from certsPath. It fails when no certificate can be loaded.
// maxConcurrent caps simultaneous verifications; zero uses a default.
func New(certsPath, backend string, maxConcurrent int, log *logger.Log, opts ...Option) (*Client, error) {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentVerifications
	}

	log = log.New("verifier")

	r, err := newRoots(certsPath, log.New("roots"))
	if err != nil {
		return nil, err
	}

	c := &Client{
		backend: backend,
		log:     log,
		roots:   r,
		slots:   make(chan struct{}, maxConcurrent),
	}

	for _, opt := range opts {
		opt(c)
	}

	return c, nil
}

// Close stops the revocation poller, if there is one.
func (v *Client) Close(ctx context.Context) error {
	if v.revocation == nil {
		return nil
	}

	return v.revocation.close(ctx)
}

// Verify validates a base64 encoded PDF. It returns an error only when ctx ends first.
func (v *Client) Verify(ctx context.Context, data string) (Result, error) {
	select {
	case v.slots <- struct{}{}:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}

	done := make(chan Result, 1)

	go func() {
		defer func() { <-v.slots }()

		done <- v.verify(data)
	}()

	select {
	case result := <-done:
		return result, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (v *Client) fail(format string, args ...any) Result {
	msg := fmt.Sprintf(format, args...)
	v.log.Info("Validation failed", "error", msg)

	return Result{Backend: v.backend, Error: msg}
}

func (v *Client) verify(data string) (result Result) {
	defer func() {
		if r := recover(); r != nil {
			result = v.fail("Validation error %v", r)
		}
	}()

	raw, err := decodeLenient(data)
	if err != nil {
		return v.fail("Error decoding base64: %v", err)
	}

	size := int64(len(raw))

	reader, err := pdf.NewReader(bytes.NewReader(raw), size)
	if err != nil {
		return v.fail("Error reading PDF: %v", err)
	}

	signatures, err := signatureDicts(reader.Trailer().Key("Root"))
	if err != nil {
		return v.fail("Error reading PDF: %v", err)
	}

	if len(signatures) == 0 {
		return v.fail("No signature found")
	}

	// The EKU policy is off (no RequiredEKUs or AllowedEKUs): pyHanko does not enforce it
	// for the sealing certificate. OCSP responses and CRLs embedded in the signature are applied, so a revoked
	// signer is rejected. External lookups are on only with a revocation cache, and they are answered from that cache,
	// never from the network, so verifying does not wait for a responder.
	options := &verify.VerifyOptions{
		RequireDigitalSignatureKU:     true,
		ValidateTimestampCertificates: true,
		HTTPTimeout:                   verifyHTTPTimeout,
		TrustedRoots:                  v.roots.get(),
		EnableExternalRevocationCheck: false,
	}

	if v.revocation != nil {
		options.EnableExternalRevocationCheck = true
		options.HTTPClient = v.revocation.httpClient
	}

	signers, _ := verify.VerifySignatures(reader, bytes.NewReader(raw), size, options)
	if len(signers) == 0 {
		return v.fail("Validation error no signature could be processed")
	}

	v.trustRevocationAddresses(signers)

	signer := signers[0]

	transactionID, err := transactionIDFromKeywords(reader, raw)
	if err != nil {
		return v.fail(noTransactionIDMessage)
	}

	coverage := coverageOfAll(signatures, raw)

	// VerifySignatures does not say which dictionary a signer came from. When it processed a different number of
	// signatures than the file holds, some dictionary was skipped, and the verdict may belong to another one.
	if len(signers) != len(signatures) && coverage == CoverageEntireFile {
		coverage = CoverageUnclear
	}

	// Anything appended after the signed range means the file is not what was sealed.
	intact := signer.ValidSignature && coverage == CoverageEntireFile

	validationErrors := blockingErrors(signer.ValidationErrors)

	// Phase (a) of the plan: any update after the signature is reported as OTHER.
	modification := ModificationNone
	if coverage != CoverageEntireFile {
		modification = ModificationOther
	}

	docMDPOK := modification == ModificationNone

	for _, validationErr := range validationErrors {
		if strings.HasPrefix(validationErr, "DocMDP validation failed") {
			docMDPOK = false
		}
	}

	// The library keeps only the first certificate error, and the key usage error of the sealing certificate comes
	// before a revocation error and is dropped above. RevokedCertificate is set either way, so it is checked on its own.
	valid := intact && signer.TrustedIssuer && docMDPOK && !signer.RevokedCertificate && len(validationErrors) == 0

	if !valid {
		v.log.Info("Signature verdict failed",
			"transaction_id", transactionID,
			"intact", intact,
			"trusted_issuer", signer.TrustedIssuer,
			"revoked", signer.RevokedCertificate,
			"coverage", coverage,
			"docmdp_ok", docMDPOK,
			"errors", validationErrors,
		)
	}

	return Result{
		IntactSignature:   intact,
		ValidSignature:    valid,
		TransactionID:     transactionID,
		Coverage:          coverage,
		ModificationLevel: modification,
		DocMDPOK:          docMDPOK,
		Backend:           v.backend,
	}
}

// trustRevocationAddresses lets the poller fetch the revocation addresses of the certificates that chain to a trusted
// root. The addresses come from the pdf, so only a certificate that the roots vouch for can name one: anything else
// would let a caller make this service request any address.
func (v *Client) trustRevocationAddresses(signers []*verify.Signer) {
	if v.revocation == nil {
		return
	}

	for _, signer := range signers {
		if !signer.TrustedIssuer {
			continue
		}

		for _, cert := range signer.Certificates {
			if cert.VerifyError == "" {
				v.revocation.trustCertificate(cert.Certificate)
			}
		}
	}
}

// blockingErrors drops key usage policy errors, which pyHanko does not enforce for the sealing certificate.
// The library joins the errors of one certificate, so a joined error is unwrapped and only its key usage parts are
// dropped. Any other part, for example a revocation error, still blocks.
func blockingErrors(errs []error) []string {
	var out []string

	for _, err := range errs {
		out = appendBlocking(out, err)
	}

	return out
}

func appendBlocking(out []string, err error) []string {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range joined.Unwrap() {
			out = appendBlocking(out, part)
		}

		return out
	}

	msg := err.Error()

	if strings.Contains(strings.ToLower(msg), "key usage") {
		return out
	}

	return append(out, msg)
}

// decodeLenient mirrors Python's b64decode(validate=False): characters outside the alphabet are dropped.
func decodeLenient(data string) ([]byte, error) {
	cleaned := make([]byte, 0, len(data))

	for i := range len(data) {
		c := data[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=' {
			cleaned = append(cleaned, c)
		}
	}

	return base64.StdEncoding.DecodeString(string(cleaned))
}

const (
	maxFieldDepth = 16
	maxFieldNodes = 4096
)

var errTooManyFields = errors.New("too many form fields")

// signatureDicts returns the dictionaries that the fields of the AcroForm hold as their value, in field tree order,
// followed by the certification signature of /Perms /DocMDP when no field holds it. A field whose value is a
// dictionary is taken as a signature whatever its type says, so a decoy cannot hide by leaving the type out.
//
// A crafted /Kids can list one field many times, and the depth bound alone would let that cost fan-out to the power
// of the depth. Each indirect field is walked once, and the walk fails after maxFieldNodes entries.
func signatureDicts(root pdf.Value) ([]pdf.Value, error) {
	walk := fieldWalk{visited: make(map[pdf.Ptr]bool)}

	if err := walk.fields(root.Key("AcroForm").Key("Fields"), 0); err != nil {
		return nil, err
	}

	perms := root.Key("Perms").Key("DocMDP")
	if perms.Kind() == pdf.Dict && !walk.has(perms) {
		walk.found = append(walk.found, perms)
	}

	return walk.found, nil
}

type fieldWalk struct {
	visited map[pdf.Ptr]bool
	nodes   int
	found   []pdf.Value
}

func (w *fieldWalk) has(signature pdf.Value) bool {
	contents := signature.Key("Contents").RawString()

	for _, other := range w.found {
		if contents != "" && other.Key("Contents").RawString() == contents {
			return true
		}
	}

	return false
}

func (w *fieldWalk) fields(fields pdf.Value, depth int) error {
	if depth > maxFieldDepth || fields.Kind() != pdf.Array {
		return nil
	}

	for i := range fields.Len() {
		w.nodes++
		if w.nodes > maxFieldNodes {
			return errTooManyFields
		}

		field := fields.Index(i)

		if ptr := field.GetPtr(); ptr.GetID() != 0 {
			if w.visited[ptr] {
				continue
			}

			w.visited[ptr] = true
		}

		// A field that holds a value is not walked into: its kids would only inherit that value.
		if value := field.Key("V"); value.Kind() == pdf.Dict {
			w.found = append(w.found, value)
			continue
		}

		if err := w.fields(field.Key("Kids"), depth+1); err != nil {
			return err
		}
	}

	return nil
}

// coverageOfAll is the coverage of the whole set of signatures: ENTIRE_FILE only when every one of them covers the
// whole file. Otherwise it is the coverage of the first one that does not. A signature that covers less than the
// file leaves room for a change that the verified signature does not see.
func coverageOfAll(signatures []pdf.Value, raw []byte) string {
	if len(signatures) == 0 {
		return CoverageUnclear
	}

	for _, signature := range signatures {
		if coverage := coverageOf(signature, raw); coverage != CoverageEntireFile {
			return coverage
		}
	}

	return CoverageEntireFile
}

func coverageOf(signature pdf.Value, raw []byte) string {
	byteRange := signature.Key("ByteRange")
	if byteRange.Kind() != pdf.Array || byteRange.Len() != 4 {
		return CoverageUnclear
	}

	start, firstLen := byteRange.Index(0).Int64(), byteRange.Index(1).Int64()
	secondStart, secondLen := byteRange.Index(2).Int64(), byteRange.Index(3).Int64()
	size := int64(len(raw))

	if start != 0 || firstLen <= 0 || secondStart < firstLen || secondLen < 0 || secondStart+secondLen > size {
		return CoverageUnclear
	}

	end := secondStart + secondLen

	switch {
	case end == size:
		// Reaching the end of the file is not enough: the only unsigned bytes may be the signature value itself.
		if !isContentsGap(raw[firstLen:secondStart], signature.Key("Contents").RawString()) {
			return CoverageUnclear
		}

		return CoverageEntireFile
	case bytes.HasSuffix(bytes.TrimRight(raw[:end], " \t\r\n"), []byte("%%EOF")):
		return CoverageEntireRevision
	default:
		return CoverageContiguousBlockFromStart
	}
}

// isContentsGap reports whether gap, the bytes between the two signed ranges, is exactly the hexadecimal string of
// /Contents: a "<", the hexadecimal digits of contents (white space allowed between them) and a ">". The signature
// hashes only the two ranges, so any other byte in the gap can change without the signature noticing.
func isContentsGap(gap []byte, contents string) bool {
	if len(gap) < 2 || gap[0] != '<' || gap[len(gap)-1] != '>' {
		return false
	}

	digits := make([]byte, 0, len(gap))

	for _, c := range gap[1 : len(gap)-1] {
		switch c {
		case ' ', '\t', '\r', '\n', '\f', 0:
		default:
			digits = append(digits, c)
		}
	}

	decoded := make([]byte, hex.DecodedLen(len(digits)))

	n, err := hex.Decode(decoded, digits)
	if err != nil {
		return false
	}

	return bytes.Equal(decoded[:n], []byte(contents))
}

// infoReference finds /Info in a trailer or xref stream dictionary. pdfsign omits /Info from the
// xref stream it writes, so the keywords of such a file are reachable only through this reference.
var infoReference = regexp.MustCompile(`/Info\s+(\d+)\s+(\d+)\s+R`)

func transactionIDFromKeywords(reader *pdf.Reader, raw []byte) (string, error) {
	info := reader.Trailer().Key("Info")

	if info.IsNull() {
		matches := infoReference.FindAllSubmatch(raw, -1)
		if len(matches) > 0 {
			last := matches[len(matches)-1]

			var id uint32
			if _, err := fmt.Sscan(string(last[1]), &id); err == nil {
				if value, err := reader.GetObject(id); err == nil {
					info = value
				}
			}
		}
	}

	for keyword := range strings.SplitSeq(info.Key("Keywords").Text(), ",") {
		name, value, found := strings.Cut(strings.TrimSpace(keyword), ":")
		if found && name == "transaction_id" && value != "" {
			return value, nil
		}
	}

	return "", helpers.ErrNoTransactionID
}
