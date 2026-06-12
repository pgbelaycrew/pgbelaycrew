// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/domain"
)

// maxProbeRedirects bounds how many redirects a storage probe follows. It
// matches the webhook dispatcher's cap (notifications.maxWebhookRedirects) so
// an operator-supplied endpoint cannot 302-chain to arbitrary hosts; every hop
// is still re-checked by the SSRF-guarded dialer's Control hook.
const maxProbeRedirects = 3

// Prober wraps the per-backend accessibility check. For S3-compatible
// backends it issues real HEAD + ?versioning + ?object-lock subresource
// requests against the configured endpoint, signs them with SigV4 (or
// leaves them unsigned for anonymous backends), and folds the result back
// into storage_backends.
//
// SSRF defence: the underlying transport's Control hook rejects any
// connection to a loopback / link-local / private / unspecified IP unless
// AllowPrivate is true (validation harness only). This blocks the obvious
// pivot points — local DB on 127.0.0.1, cloud metadata at 169.254.169.254,
// internal RFC1918 hosts — and is enforced *after* DNS resolution so a
// hostname that resolves to a public address but rebinds to private later
// is also blocked.
type Prober struct {
	store        *Store
	client       *http.Client
	AllowPrivate bool
}

// NewProber returns a hardened prober (SSRF guard ON). Use
// NewProberAllowingPrivateNetworks for the validation harness, where the
// probe targets MinIO inside the docker network at minio:9000.
func NewProber(store *Store) *Prober {
	return newProber(store, false)
}

// NewProberAllowingPrivateNetworks is the dev/validation constructor. It
// disables the SSRF guard so the harness can probe minio:9000.
func NewProberAllowingPrivateNetworks(store *Store) *Prober {
	return newProber(store, true)
}

func newProber(store *Store, allowPrivate bool) *Prober {
	transport := &http.Transport{
		DialContext: ssrfSafeDial(allowPrivate),
		// Mirror http.DefaultTransport tuning for the rest.
		MaxIdleConns:        16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	return &Prober{
		store:        store,
		client:       &http.Client{Timeout: 8 * time.Second, Transport: transport, CheckRedirect: capRedirects(maxProbeRedirects)},
		AllowPrivate: allowPrivate,
	}
}

// capRedirects returns a CheckRedirect hook that stops after n hops. Combined
// with the SSRF-guarded dialer (which re-checks each resolved IP), this bounds
// redirect-chain SSRF on every egress client.
func capRedirects(n int) func(*http.Request, []*http.Request) error {
	return func(_ *http.Request, via []*http.Request) error {
		if len(via) >= n {
			return fmt.Errorf("stopped after %d redirects", n)
		}
		return nil
	}
}

// SafeHTTPClient returns an http.Client whose transport refuses connections
// to loopback / link-local / private / cloud-metadata addresses (unless
// allowPrivate is set for the validation harness). Every object-storage
// egress path (bucket explorer, usage) MUST use this client rather than the
// default http.Client so an operator-supplied endpoint cannot pivot to
// 169.254.169.254 / 127.0.0.1 / RFC1918 (C4).
func SafeHTTPClient(allowPrivate bool) *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext:         ssrfSafeDial(allowPrivate),
			MaxIdleConns:        16,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 5 * time.Second,
		},
		CheckRedirect: capRedirects(maxProbeRedirects),
	}
}

// ValidateEgressURL parses rawURL and enforces the destination is a safe HTTP
// egress target: it must be an absolute http/https URL with a host and no
// embedded userinfo, https is required unless allowInsecure is set (dev/harness
// only), and the host must resolve exclusively to public addresses (no
// loopback/link-local/private/metadata) unless allowPrivate is set. It performs
// DNS resolution so a hostname that points at an internal IP is rejected before
// any request is dialed. The SSRF-guarded dialer remains the authoritative
// per-hop check (covering DNS-rebind at connect time); this is the pre-persist
// gate so a hostile destination is never stored.
func ValidateEgressURL(ctx context.Context, rawURL string, allowInsecure, allowPrivate bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "https" && (!allowInsecure || u.Scheme != "http") {
		return fmt.Errorf("url scheme must be https (got %q)", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("credentials must not be embedded in the url")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("url missing host")
	}
	if allowPrivate {
		return nil
	}
	// If the host is a literal IP, check it directly; otherwise resolve.
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateOrLocalIP(ip) {
			return fmt.Errorf("ssrf: refusing %s (loopback/link-local/private)", ip)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("resolve %q: no addresses", host)
	}
	for _, ip := range ips {
		if isPrivateOrLocalIP(ip) {
			return fmt.Errorf("ssrf: %s resolves to %s (loopback/link-local/private)", host, ip)
		}
	}
	return nil
}

// ssrfSafeDial returns a DialContext that refuses connections to
// link-local / loopback / private / unspecified networks unless
// allowPrivate is true.
func ssrfSafeDial(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 5 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
		if allowPrivate {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("split host/port: %w", err)
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return fmt.Errorf("dial control received non-IP host %q", host)
		}
		if isPrivateOrLocalIP(ip) {
			return fmt.Errorf("ssrf: refusing to connect to %s (loopback/link-local/private)", ip)
		}
		return nil
	}}
	return d.DialContext
}

func isPrivateOrLocalIP(ip net.IP) bool {
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsPrivate() {
		return true
	}
	// Cloud metadata endpoints sit in link-local / unique local; isPrivate
	// covers RFC1918+RFC4193 but not 100.64/10 (carrier-grade NAT) which we
	// also refuse for safety.
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
	}
	return false
}

// ProbeOnce probes a single backend and persists the result.
func (p *Prober) ProbeOnce(ctx context.Context, id uuid.UUID) error {
	b, err := p.store.Get(ctx, id)
	if err != nil {
		return err
	}
	creds, _ := p.store.PrimaryCredentials(ctx, id) // may return nil for anonymous
	start := time.Now()
	status, versioning, objectLock, errMsg := p.checkReachability(ctx, b, creds)
	latency := int(time.Since(start).Milliseconds())
	return p.store.RecordProbe(ctx, id, status, latency, errMsg, versioning, objectLock)
}

// checkReachability runs a HEAD bucket + versioning + object-lock probe and
// returns a (status, versioning, objectLock, errMsg) tuple. Anything other
// than s3-compatible bypasses the live probe (the GCS/Azure adapters can
// fill this in later).
func (p *Prober) checkReachability(
	ctx context.Context, b *domain.StorageBackend, creds *Credentials,
) (status string, versioning, objectLock bool, errMsg string) {
	if b.Type != "s3" {
		return "connected", false, false, ""
	}
	endpoint := ""
	if b.Endpoint != nil {
		endpoint = *b.Endpoint
	}
	// Re-validate at probe time rather than trusting the store boundary: the
	// row could predate validation, or have been mutated out of band.
	if err := validateEndpoint(b.Endpoint, b.Bucket); err != nil {
		return "inaccessible", false, false, "invalid endpoint: " + err.Error()
	}
	access, secret := "", ""
	if creds != nil {
		access, secret = creds.AccessKey, creds.SecretKey
	}
	host, scheme, basePath, err := dissectEndpoint(endpoint, b.Region, b.Bucket)
	if err != nil {
		return "inaccessible", false, false, "invalid endpoint: " + err.Error()
	}
	// Confirm the assembled target is a parseable absolute URL with a host
	// before we dial it (defence-in-depth over dissectEndpoint's own parse).
	if pu, perr := url.Parse(scheme + "://" + host + basePath); perr != nil || pu.Host == "" {
		return "inaccessible", false, false, "invalid endpoint url"
	}
	region := b.Region
	if region == "" {
		region = "us-east-1"
	}

	// HEAD on the bucket. 200/204 → connected; 403 still means "reachable
	// but auth wrong"; anything else is degraded.
	headStatus, headErr := p.headBucket(ctx, scheme, host, basePath, access, secret, region)
	switch {
	case headErr != nil:
		return "inaccessible", false, false, headErr.Error()
	case headStatus == http.StatusOK || headStatus == http.StatusNoContent:
		// good
	case headStatus == http.StatusForbidden:
		return "degraded", false, false, "head: 403 (creds rejected or bucket policy)"
	case headStatus == http.StatusNotFound:
		return "inaccessible", false, false, "bucket not found"
	default:
		return "degraded", false, false, fmt.Sprintf("head: %d", headStatus)
	}

	versioning = p.bucketVersioning(ctx, scheme, host, basePath, access, secret, region)
	objectLock = p.bucketObjectLock(ctx, scheme, host, basePath, access, secret, region)
	return "connected", versioning, objectLock, ""
}

// headBucket issues a HEAD against /<bucket>/. Used to confirm reachability
// independent of versioning/object-lock subresources, which return 4xx on
// providers that don't implement them.
func (p *Prober) headBucket(ctx context.Context, scheme, host, basePath, access, secret, region string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, scheme+"://"+host+basePath, nil)
	if err != nil {
		return 0, err
	}
	if access != "" {
		signRequest(req, access, secret, region, "s3", time.Now().UTC())
	} else {
		req.Header.Set("Host", req.URL.Host)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close() //nolint:errcheck
	return resp.StatusCode, nil
}

// bucketVersioning fetches the bucket versioning subresource and reports
// whether it's enabled. Failures (auth/perm/not-implemented) → false.
func (p *Prober) bucketVersioning(ctx context.Context, scheme, host, basePath, access, secret, region string) bool {
	body, err := p.subresourceGET(ctx, scheme, host, basePath, "versioning", access, secret, region)
	if err != nil {
		return false
	}
	type cfg struct {
		Status string `xml:"Status"`
	}
	var v cfg
	if err := xml.Unmarshal(body, &v); err != nil {
		return false
	}
	return strings.EqualFold(v.Status, "Enabled")
}

// bucketObjectLock fetches the object-lock configuration. MinIO and AWS
// return 404/501 if not configured — both map to "off".
func (p *Prober) bucketObjectLock(ctx context.Context, scheme, host, basePath, access, secret, region string) bool {
	body, err := p.subresourceGET(ctx, scheme, host, basePath, "object-lock", access, secret, region)
	if err != nil {
		return false
	}
	type cfg struct {
		ObjectLockEnabled string `xml:"ObjectLockEnabled"`
	}
	var v cfg
	if err := xml.Unmarshal(body, &v); err != nil {
		return false
	}
	return strings.EqualFold(v.ObjectLockEnabled, "Enabled")
}

// subresourceGET issues a signed (or anonymous) GET against /<bucket>/?<sub>
// and returns the raw body on 2xx. Non-2xx returns an error so the caller
// reports `false` for the capability without distinguishing the reason.
func (p *Prober) subresourceGET(ctx context.Context, scheme, host, basePath, sub, access, secret, region string) ([]byte, error) {
	target := scheme + "://" + host + basePath + "?" + sub + "="
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	// Rewrite RawQuery so the canonical query in SigV4 matches what we send
	// over the wire. AWS treats `versioning` as a key with empty value.
	req.URL.RawQuery = sub + "="
	if access != "" {
		signRequest(req, access, secret, region, "s3", time.Now().UTC())
	} else {
		req.Header.Set("Host", req.URL.Host)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return body, nil
}

// CronTick walks every active backend, probes them, records results.
// EPIC-BE-12 schedules this every 6h via the river cron registry.
func (p *Prober) CronTick(ctx context.Context) error {
	ids, err := p.store.IDsActive(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := p.ProbeOnce(ctx, id); err != nil {
			return fmt.Errorf("probe %s: %w", id, err)
		}
	}
	return nil
}
