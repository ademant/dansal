package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"sync/atomic"
)

type pubKeyEntry struct {
	pem       string
	owner     string
	fetchedAt time.Time
	gone      bool // true when the remote returned 404 or 410 (negative cache entry)
	denied    bool // true when the remote answered 401/403 to our (signed) fetch (#1432)
}

var (
	pubKeyCache    = map[string]pubKeyEntry{}
	pubKeyCacheMu  sync.Mutex
	pubKeyCacheTTL = 10 * time.Minute
	negCacheTTL    = 5 * time.Minute // how long to suppress re-fetches for dead actors
	// deniedCacheTTL suppresses re-fetches of a key whose server refused our
	// signed fetch with 401/403 (authorized fetch blocking us, suspended
	// account): every new delivery from that actor used to refetch (#1432).
	deniedCacheTTL = time.Hour
)

// errActorGone is returned by fetchActorPublicKey when the remote key endpoint
// responds with 410 Gone, indicating the actor has been permanently deleted.
// Callers can use errors.As to distinguish this from other fetch errors.
type errActorGone struct{ keyID string }

func (e errActorGone) Error() string {
	return fmt.Sprintf("actor key %q returned 410 Gone", e.keyID)
}

// errKeyRefused is returned by fetchActorPublicKey when the remote key
// endpoint answered 401/403 (also via the denied cache) or 404. Unlike
// errActorGone it is not proof of deletion, so callers may only use it to
// acknowledge an unverifiable self-Delete without acting on it (#1662).
// The messages match the earlier plain errors so log lines stay comparable.
type errKeyRefused struct {
	keyID  string
	status int  // HTTP status of the key fetch; 0 when served from the denied cache
	cached bool // true when the denied cache answered without a fetch
}

func (e errKeyRefused) Error() string {
	if e.cached {
		return "actor key fetch refused (cached)"
	}
	return fmt.Sprintf("actor fetch returned HTTP %d", e.status)
}

// doKeyFetchRequest issues one GET for the actor document at url, signed
// with the relay actor key (#1432) unless signed is false -- the #1456
// unsigned retry.
func doKeyFetchRequest(ctx context.Context, httpClient *http.Client, url string, signed bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/activity+json")
	if signed {
		if s := keyFetchSigner.Load(); s != nil {
			if err := SignGETRequest(req, s.keyID, s.privateKeyPEM); err != nil {
				logging.Errorf("sign key fetch: %v", err)
			}
		}
	}
	return httpClient.Do(req)
}

// fetchActorPublicKey fetches the public key PEM and owner URL for the given
// keyID. keyID may include a fragment (e.g. "https://host/actor#main-key");
// the fragment is stripped for the actual HTTP GET, but used as a cache key.
func fetchActorPublicKey(ctx context.Context, httpClient *http.Client, keyID string) (pemStr, owner string, err error) {
	if err := validateAPURL(keyID); err != nil {
		return "", "", fmt.Errorf("key ID: %w", err)
	}
	u, err := url.Parse(keyID)
	if err != nil {
		return "", "", fmt.Errorf("key ID must be an https URL with non-empty host: %q", keyID)
	}

	pubKeyCacheMu.Lock()
	if e, ok := pubKeyCache[keyID]; ok {
		if e.gone && time.Since(e.fetchedAt) < negCacheTTL {
			pubKeyCacheMu.Unlock()
			return "", "", errActorGone{keyID: keyID}
		}
		if e.denied && time.Since(e.fetchedAt) < deniedCacheTTL {
			pubKeyCacheMu.Unlock()
			return "", "", errKeyRefused{keyID: keyID, cached: true}
		}
		if !e.gone && time.Since(e.fetchedAt) < pubKeyCacheTTL {
			pubKeyCacheMu.Unlock()
			return e.pem, e.owner, nil
		}
	}
	pubKeyCacheMu.Unlock()

	// Strip fragment for the HTTP request (fragments are client-side only).
	u.Fragment = ""
	ctx, cancel := context.WithTimeout(ctx, keyFetchTimeout)
	defer cancel()
	resp, err := doKeyFetchRequest(ctx, httpClient, u.String(), true)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		resp.Body.Close()
		// #1456: some servers (e.g. Mastodon's authorized-fetch/secure mode)
		// refuse our signed fetch with 401/403 even for an actor that's
		// actually gone, rather than answering with 410 -- a signed fetch
		// for a deleted account's self-Delete would otherwise always look
		// like a generic refusal instead of the gone-actor case below.
		// Retry once unsigned before giving up.
		if resp2, err2 := doKeyFetchRequest(ctx, httpClient, u.String(), false); err2 == nil {
			resp = resp2
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusNotFound {
		// Negatively cache 404/410 so repeat inbox deliveries for the same
		// dead actor short-circuit without a new outbound HTTP fetch.
		pubKeyCacheMu.Lock()
		pubKeyCache[keyID] = pubKeyEntry{gone: true, fetchedAt: time.Now()}
		pubKeyCacheMu.Unlock()
		if resp.StatusCode == http.StatusGone {
			return "", "", errActorGone{keyID: keyID}
		}
		return "", "", errKeyRefused{keyID: keyID, status: resp.StatusCode}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		pubKeyCacheMu.Lock()
		pubKeyCache[keyID] = pubKeyEntry{denied: true, fetchedAt: time.Now()}
		pubKeyCacheMu.Unlock()
		return "", "", errKeyRefused{keyID: keyID, status: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("actor fetch returned HTTP %d", resp.StatusCode)
	}

	var actor struct {
		PublicKey struct {
			Owner        string `json:"owner"`
			PublicKeyPem string `json:"publicKeyPem"`
		} `json:"publicKey"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRemoteJSONBody)).Decode(&actor); err != nil {
		return "", "", fmt.Errorf("decode actor: %w", err)
	}
	if actor.PublicKey.PublicKeyPem == "" {
		return "", "", fmt.Errorf("no publicKeyPem in actor response")
	}

	pubKeyCacheMu.Lock()
	pubKeyCache[keyID] = pubKeyEntry{
		pem:       actor.PublicKey.PublicKeyPem,
		owner:     actor.PublicKey.Owner,
		fetchedAt: time.Now(),
	}
	pubKeyCacheMu.Unlock()

	return actor.PublicKey.PublicKeyPem, actor.PublicKey.Owner, nil
}

func generateRSAKeyPair() (publicPEM, privatePEM string, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	privDER := x509.MarshalPKCS1PrivateKey(key)
	privatePEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: privDER}))

	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", err
	}
	publicPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return publicPEM, privatePEM, nil
}

func parsePrivateKey(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, fmt.Errorf("no PEM block found")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func parsePublicKey(pemStr string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, fmt.Errorf("no PEM block found")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("not an RSA public key")
	}
	return rsaPub, nil
}

// keyFetchTimeout bounds a sender-key fetch made while the sender waits for
// our inbox answer; senders give up after ~10 s (499 in nginx) (#1432). A var
// so tests can shorten it.
var keyFetchTimeout = 5 * time.Second

// keyFetchSigner is the key fetchActorPublicKey signs its GETs with — the
// relay actor's, set at startup by setKeyFetchSigner (#1432). nil = unsigned.
var keyFetchSigner atomic.Pointer[fetchSigner]

type fetchSigner struct{ keyID, privateKeyPEM string }

func setKeyFetchSigner(keyID, privateKeyPEM string) {
	keyFetchSigner.Store(&fetchSigner{keyID: keyID, privateKeyPEM: privateKeyPEM})
}

// SignGETRequest signs a body-less request (draft-cavage, rsa-sha256) over
// (request-target), host and date — what servers with authorized fetch
// expect on an actor/key fetch. Sets Date and Signature.
func SignGETRequest(r *http.Request, keyID, privateKeyPEM string) error {
	privKey, err := parsePrivateKey(privateKeyPEM)
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	r.Header.Set("Date", date)
	host := r.URL.Host
	if host == "" {
		host = r.Host
	}
	signingString := fmt.Sprintf("(request-target): %s %s\nhost: %s\ndate: %s",
		strings.ToLower(r.Method), r.URL.RequestURI(), host, date)
	hashed := sha256.Sum256([]byte(signingString))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, hashed[:])
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	r.Header.Set("Signature", fmt.Sprintf(
		`keyId="%s",algorithm="rsa-sha256",headers="(request-target) host date",signature="%s"`,
		keyID, base64.StdEncoding.EncodeToString(sig)))
	return nil
}

// SignRequest signs an outgoing HTTP POST request using HTTP Signatures (rsa-sha256).
// It sets Date, Digest, and Signature headers.
func SignRequest(r *http.Request, keyID, privateKeyPEM string, body []byte) error {
	privKey, err := parsePrivateKey(privateKeyPEM)
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}

	date := time.Now().UTC().Format(http.TimeFormat)
	r.Header.Set("Date", date)

	digest := sha256.Sum256(body)
	digestHeader := "SHA-256=" + base64.StdEncoding.EncodeToString(digest[:])
	r.Header.Set("Digest", digestHeader)

	host := r.URL.Host
	if host == "" {
		host = r.Host
	}

	requestTarget := strings.ToLower(r.Method) + " " + r.URL.RequestURI()
	signingString := fmt.Sprintf(
		"(request-target): %s\nhost: %s\ndate: %s\ndigest: %s",
		requestTarget, host, date, digestHeader,
	)

	h := sha256.New()
	h.Write([]byte(signingString))
	hashed := h.Sum(nil)

	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, hashed)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}

	sigB64 := base64.StdEncoding.EncodeToString(sig)
	sigHeader := fmt.Sprintf(
		`keyId="%s",algorithm="rsa-sha256",headers="(request-target) host date digest",signature="%s"`,
		keyID, sigB64,
	)
	r.Header.Set("Signature", sigHeader)
	return nil
}

// VerifyRequest verifies an incoming HTTP request's HTTP Signature against the provided public key PEM.
func VerifyRequest(r *http.Request, pubKeyPEM string) error {
	sigHeader := r.Header.Get("Signature")
	if sigHeader == "" {
		return fmt.Errorf("missing Signature header")
	}

	params := parseSignatureHeader(sigHeader)
	sigB64, ok := params["signature"]
	if !ok {
		return fmt.Errorf("missing signature in Signature header")
	}
	headersParam, ok := params["headers"]
	if !ok {
		headersParam = "date"
	}

	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return fmt.Errorf("decode signature: %w", err)
	}

	headerNames := strings.Split(headersParam, " ")
	var parts []string
	for _, h := range headerNames {
		h = strings.TrimSpace(h)
		var val string
		switch h {
		case "(request-target)":
			parts = append(parts, fmt.Sprintf("(request-target): %s %s", strings.ToLower(r.Method), r.URL.RequestURI()))
			continue
		case "host":
			// Go's HTTP server moves Host out of r.Header into r.Host.
			val = r.Host
		default:
			val = r.Header.Get(http.CanonicalHeaderKey(h))
		}
		parts = append(parts, fmt.Sprintf("%s: %s", h, val))
	}
	signingString := strings.Join(parts, "\n")

	pubKey, err := parsePublicKey(pubKeyPEM)
	if err != nil {
		return fmt.Errorf("parse public key: %w", err)
	}

	h := sha256.New()
	h.Write([]byte(signingString))
	hashed := h.Sum(nil)

	return rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, hashed, sig)
}

const inboxDateTolerance = 12 * time.Hour

// Inbound ActivityPub authentication model (#2008)
//
// Every inbox POST (org, shared, tag inboxes) goes through readInboxActivity →
// verifyInboxRequest before any processing; authorized-fetch GETs go through
// verifyGETRequest (requireAPSignature / requireAPSignatureErr). Accepted:
//
//   - HTTP Signatures only: draft-cavage (Signature header, rsa-sha256) or
//     RFC 9421 (Signature-Input + Signature; rsa-v1_5-sha256, rsa-pss-sha512).
//     Linked Data Signatures (a "signature" member in the JSON body,
//     RsaSignature2017) are not parsed or trusted anywhere: the body is only
//     authenticated through the HTTP signature's digest coverage.
//   - FEP-8b32 Object Integrity Proofs ("proof", DataIntegrityProof /
//     eddsa-jcs-2022, #2009) are neither verified nor produced, and never
//     count as authentication. dansal doesn't forward third-party
//     activities (the relay only Announces its own events), so there is no
//     forwarding path that would need to preserve them; a proof on a stored
//     Event object stays verbatim in federated_events.raw_json, one on the
//     activity is dropped with the rest of the activity envelope.
//   - Coverage: POST must sign method + target + host/date + body digest
//     (Digest / Content-Digest, compared against the received body); GET must
//     sign method + target (+ host/date for cavage).
//   - Freshness: Date (cavage) or created (RFC 9421) within ±12 h; RFC 9421
//     expires is honoured. There is no replay cache: a captured request can
//     be replayed inside that window (the handlers are idempotent per
//     activity/object id).
//   - Identity: the signature authenticates the activity's actor only when
//     the key is that actor's — the keyId is on the actor's origin
//     (checkKeyOnActorOrigin, before the key is fetched) and the fetched key
//     document names the actor as owner (or has no owner and the keyId is
//     the actor's URL). Before #2008 only the owner field was compared, so
//     any server could publish a key claiming another actor as owner.
//   - Unverifiable self-Delete: a 410 on the key fetch confirms deletion only
//     for the actor's own key (isActorOwnKey); 401/403/404 are acked, never
//     processed (#1662).

// checkKeyOnActorOrigin requires keyID to be on the same origin (scheme and
// host, including port) as the activity's actor (#2008). A key document
// served from another origin can claim any owner, so its owner field proves
// nothing about the actor.
func checkKeyOnActorOrigin(keyID, actor string) error {
	ku, err1 := url.Parse(keyID)
	au, err2 := url.Parse(actor)
	if err1 != nil || err2 != nil || ku.Host == "" ||
		!strings.EqualFold(ku.Scheme, au.Scheme) || !strings.EqualFold(ku.Host, au.Host) {
		return fmt.Errorf("key %q is not on the origin of activity actor %q", keyID, actor)
	}
	return nil
}

// isActorOwnKey reports whether keyID is the actor's own key: the actor URL
// with a fragment (Mastodon "…#main-key") or a path below it (GoToSocial
// "…/main-key"). Used for the 410 gone-actor shortcut, where no signature
// can be checked.
func isActorOwnKey(keyID, actor string) bool {
	base, _, _ := strings.Cut(keyID, "#")
	return base == actor || strings.HasPrefix(base, strings.TrimSuffix(actor, "/")+"/")
}

// verifyInboxRequest performs full HTTP Signature verification for an inbound
// ActivityPub POST: required-header enforcement, Digest validation, Date
// freshness, key-owner↔actor matching, and RSA signature verification.
func verifyInboxRequest(ctx context.Context, httpClient *http.Client, r *http.Request, body []byte, actorField string) error {
	// RFC 9421 requests carry Signature-Input; draft-cavage ones don't
	// (CLAUDE.md httpsig rule 1).
	if r.Header.Get("Signature-Input") != "" {
		if body == nil {
			body = []byte{}
		}
		return verifyRFC9421(ctx, httpClient, r, body, actorField)
	}
	sigHeader := r.Header.Get("Signature")
	if sigHeader == "" {
		return fmt.Errorf("missing Signature header")
	}
	params := parseSignatureHeader(sigHeader)

	keyID := params["keyId"]
	if keyID == "" {
		return fmt.Errorf("missing keyId in Signature header")
	}
	if actorField != "" {
		if err := checkKeyOnActorOrigin(keyID, actorField); err != nil {
			return err
		}
	}

	// Enforce required signed headers for inbox POSTs.
	headersParam := params["headers"]
	for _, required := range []string{"(request-target)", "host", "date", "digest"} {
		found := false
		for _, h := range strings.Fields(headersParam) {
			if h == required {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("required header %q not covered by signature", required)
		}
	}

	// Validate Digest against the raw body.
	digestHdr := r.Header.Get("Digest")
	if digestHdr == "" {
		return fmt.Errorf("missing Digest header")
	}
	bodyHash := sha256.Sum256(body)
	expectedDigest := "SHA-256=" + base64.StdEncoding.EncodeToString(bodyHash[:])
	if digestHdr != expectedDigest {
		return fmt.Errorf("Digest header mismatch")
	}

	// Enforce Date freshness.
	dateHdr := r.Header.Get("Date")
	if dateHdr == "" {
		return fmt.Errorf("missing Date header")
	}
	t, err := http.ParseTime(dateHdr)
	if err != nil {
		return fmt.Errorf("invalid Date header: %w", err)
	}
	if age := time.Since(t); age < -inboxDateTolerance || age > inboxDateTolerance {
		return fmt.Errorf("Date header outside ±12 h window: %v", t)
	}

	// Fetch key PEM and owner via the keyId from the Signature header.
	pubKeyPEM, owner, err := fetchActorPublicKey(ctx, httpClient, keyID)
	if err != nil {
		return fmt.Errorf("fetch public key %q: %w", keyID, err)
	}

	// Verify that the key's owner matches the declared activity actor.
	if actorField != "" {
		// Derive the base actor URL by stripping any key fragment.
		keyBase := keyID
		if before, _, ok := strings.Cut(keyBase, "#"); ok {
			keyBase = before
		}
		effectiveOwner := owner
		if effectiveOwner == "" {
			effectiveOwner = keyBase // fallback when owner absent in actor doc
		}
		if effectiveOwner != actorField {
			return fmt.Errorf("key owner %q does not match activity actor %q", effectiveOwner, actorField)
		}
	}

	return VerifyRequest(r, pubKeyPEM)
}

// verifyGETRequest verifies the HTTP Signature on an inbound AP GET request.
// GET requests have no body, so Digest is not required or checked. The
// signed headers must cover (request-target), host, and date at minimum.
func verifyGETRequest(ctx context.Context, httpClient *http.Client, r *http.Request) error {
	if r.Header.Get("Signature-Input") != "" {
		return verifyRFC9421(ctx, httpClient, r, nil, "")
	}
	sigHeader := r.Header.Get("Signature")
	if sigHeader == "" {
		return fmt.Errorf("missing Signature header")
	}
	params := parseSignatureHeader(sigHeader)

	keyID := params["keyId"]
	if keyID == "" {
		return fmt.Errorf("missing keyId in Signature header")
	}

	headersParam := params["headers"]
	for _, required := range []string{"(request-target)", "host", "date"} {
		found := false
		for _, h := range strings.Fields(headersParam) {
			if h == required {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("required header %q not covered by GET signature", required)
		}
	}

	// Enforce Date freshness.
	dateHdr := r.Header.Get("Date")
	if dateHdr == "" {
		return fmt.Errorf("missing Date header")
	}
	t, err := http.ParseTime(dateHdr)
	if err != nil {
		return fmt.Errorf("invalid Date header: %w", err)
	}
	if age := time.Since(t); age < -inboxDateTolerance || age > inboxDateTolerance {
		return fmt.Errorf("Date header outside ±12 h window: %v", t)
	}

	pubKeyPEM, _, err := fetchActorPublicKey(ctx, httpClient, keyID)
	if err != nil {
		return fmt.Errorf("fetch public key %q: %w", keyID, err)
	}

	return VerifyRequest(r, pubKeyPEM)
}

// requireAPSignatureErr checks the HTTP Signature on an AP GET when
// cfg.AuthorizedFetch is true. Returns nil when the feature is disabled or
// verification succeeds. Use this inside dual-path handlers (AP+HTML) that
// cannot be wrapped as a whole; use requireAPSignature for pure-AP endpoints.
func requireAPSignatureErr(cfg *Config, r *http.Request) error {
	if !cfg.AuthorizedFetch {
		return nil
	}
	return verifyGETRequest(r.Context(), fedHTTPClient, r)
}

// requireAPSignature returns middleware that enforces authorized fetch: every
// AP GET request must carry a valid HTTP Signature. When cfg.AuthorizedFetch
// is false the middleware is a transparent pass-through. Discovery endpoints
// (WebFinger, nodeinfo) must never be wrapped with this — they must stay open
// so remote servers can bootstrap a follow before they can sign anything.
func requireAPSignature(cfg *Config, next http.HandlerFunc) http.HandlerFunc {
	if !cfg.AuthorizedFetch {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if err := verifyGETRequest(r.Context(), fedHTTPClient, r); err != nil {
			writeAuthorizedFetchRequired(w, r, cfg, err)
			return
		}
		next(w, r)
	}
}

// writeAuthorizedFetchRequired answers an unsigned or badly signed AP GET
// with 401. RFC 9110 §15.5.2 requires a 401 to carry WWW-Authenticate
// (#2259); it names the draft-cavage scheme and the headers a GET must sign.
// RFC 9421 signatures are accepted as well (see verifyGETRequest). The error
// text stays "authorized fetch required: …" — log analysis greps it.
func writeAuthorizedFetchRequired(w http.ResponseWriter, r *http.Request, cfg *Config, err error) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Signature realm=%q, headers="(request-target) host date"`, cfg.Domain))
	writeJSONError(w, r, http.StatusUnauthorized, "authorized fetch required: "+err.Error())
}

func parseSignatureHeader(header string) map[string]string {
	result := make(map[string]string)
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		idx := strings.IndexByte(part, '=')
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(part[:idx])
		val := strings.TrimSpace(part[idx+1:])
		val = strings.Trim(val, `"`)
		result[key] = val
	}
	return result
}
