// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

// Minimal S3 ListObjectsV2 client. The console uses this for the bucket
// explorer panel on the storage-backend detail page; we don't link in the
// AWS SDK because the only call we make is ListObjectsV2 against an
// S3-compatible endpoint (MinIO in the validation harness, AWS S3 in
// production). SigV4 signing is implemented inline.
//
// Read-only by design — Put/Delete are deliberately not exposed.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// S3Object is a single key in a bucket.
type S3Object struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"lastModified"`
	StorageClass string    `json:"storageClass,omitempty"`
}

// S3ListResult is the projected ListObjectsV2 response.
type S3ListResult struct {
	Prefix                string     `json:"prefix"`
	Delimiter             string     `json:"delimiter"`
	CommonPrefixes        []string   `json:"commonPrefixes"`
	Objects               []S3Object `json:"objects"`
	IsTruncated           bool       `json:"isTruncated"`
	NextContinuationToken string     `json:"nextContinuationToken,omitempty"`
	KeyCount              int        `json:"keyCount"`
}

// listObjectsV2Resp mirrors the XML wire shape we care about.
type listObjectsV2Resp struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	Prefix                string   `xml:"Prefix"`
	Delimiter             string   `xml:"Delimiter"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	KeyCount              int      `xml:"KeyCount"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
		StorageClass string `xml:"StorageClass"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// S3ListInput captures everything ListObjectsV2 needs.
type S3ListInput struct {
	Endpoint          string // e.g. http://minio:9000 (path-style); empty → AWS regional host
	Region            string
	Bucket            string
	AccessKey         string
	SecretKey         string
	Prefix            string
	Delimiter         string
	ContinuationToken string
	MaxKeys           int
}

// ListObjectsV2 issues a single GET against the bucket endpoint and returns
// the parsed response. Errors include the HTTP status + body excerpt so the
// caller can surface a useful message to the operator.
func ListObjectsV2(ctx context.Context, in S3ListInput, hc *http.Client) (*S3ListResult, error) {
	if hc == nil {
		// A nil client used to silently fall back to a default http.Client
		// with no SSRF guard — the exact bypass that let the bucket
		// explorer hit 169.254.169.254 / loopback (C4). Callers must pass a
		// SafeHTTPClient; nil is now a programming error, not a fallback.
		return nil, fmt.Errorf("ListObjectsV2: nil http client (use storage.SafeHTTPClient)")
	}
	if in.Region == "" {
		in.Region = "us-east-1"
	}
	if in.MaxKeys <= 0 {
		in.MaxKeys = 200
	}
	if in.MaxKeys > maxListKeys {
		// S3 ListObjectsV2 caps at 1000; clamp so a hostile/buggy caller
		// cannot request an unbounded page (memory) or have the value
		// silently ignored by the backend.
		in.MaxKeys = maxListKeys
	}

	host, scheme, basePath, err := dissectEndpoint(in.Endpoint, in.Region, in.Bucket)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("list-type", "2")
	q.Set("max-keys", strconv.Itoa(in.MaxKeys))
	if in.Prefix != "" {
		q.Set("prefix", in.Prefix)
	}
	if in.Delimiter != "" {
		q.Set("delimiter", in.Delimiter)
	}
	if in.ContinuationToken != "" {
		q.Set("continuation-token", in.ContinuationToken)
	}

	target := scheme + "://" + host + basePath + "?" + canonicalQuery(q)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	// Anonymous mode: backend was registered with empty creds (e.g. public
	// MinIO bucket). Skip SigV4 entirely — the bucket policy decides.
	if in.AccessKey != "" {
		signRequest(req, in.AccessKey, in.SecretKey, in.Region, "s3", time.Now().UTC())
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	const maxListBody = 4 * 1024 * 1024
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxListBody+1))
	bodyTruncated := len(body) > maxListBody
	if bodyTruncated {
		body = body[:maxListBody]
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("s3 list %d: %s", resp.StatusCode, truncateForErr(body))
	}
	if bodyTruncated {
		// The response exceeded our read cap; the XML is necessarily
		// incomplete, so fail loudly rather than parsing a partial document.
		return nil, fmt.Errorf("s3 list response exceeded %d bytes (truncated)", maxListBody)
	}
	var parsed listObjectsV2Resp
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse list xml: %w", err)
	}
	out := &S3ListResult{
		Prefix:                parsed.Prefix,
		Delimiter:             parsed.Delimiter,
		IsTruncated:           parsed.IsTruncated,
		NextContinuationToken: parsed.NextContinuationToken,
		KeyCount:              parsed.KeyCount,
		CommonPrefixes:        []string{},
		Objects:               []S3Object{},
	}
	for _, c := range parsed.CommonPrefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, c.Prefix)
	}
	for _, c := range parsed.Contents {
		t, _ := time.Parse(time.RFC3339Nano, c.LastModified)
		out.Objects = append(out.Objects, S3Object{
			Key: c.Key, Size: c.Size, LastModified: t.UTC(), StorageClass: c.StorageClass,
		})
	}
	return out, nil
}

// maxListKeys is the upper bound on a single ListObjectsV2 page; S3 itself
// caps at 1000, so requesting more is pointless and risks unbounded memory.
const maxListKeys = 1000

// dissectEndpoint returns (host, scheme, basePath). Empty endpoint → AWS
// virtual-host style; non-empty → path-style with /<bucket> appended. A
// non-empty endpoint must be a parseable absolute http/https URL with an
// explicit scheme and host — naive string-splitting previously accepted
// scheme-less / malformed endpoints.
func dissectEndpoint(endpoint, region, bucket string) (host, scheme, basePath string, err error) {
	if endpoint == "" {
		return bucket + ".s3." + region + ".amazonaws.com", "https", "/", nil
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", "", "", fmt.Errorf("invalid endpoint: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", "", fmt.Errorf("endpoint scheme must be http or https (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return "", "", "", fmt.Errorf("endpoint missing host")
	}
	return u.Host, u.Scheme, "/" + bucket + "/", nil
}

// canonicalQuery returns sorted, RFC3986-encoded form of url.Values, the
// shape SigV4's canonical request requires.
func canonicalQuery(v url.Values) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		for j, val := range v[k] {
			if j > 0 {
				b.WriteByte('&')
			}
			b.WriteString(uriEncode(k, true))
			b.WriteByte('=')
			b.WriteString(uriEncode(val, true))
		}
	}
	return b.String()
}

// uriEncode follows the AWS SigV4 rules — unreserved chars passthrough,
// everything else is %XX uppercase. `/` is preserved when encodeSlash=false.
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9'),
			c == '-' || c == '_' || c == '.' || c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// signRequest applies the AWS SigV4 Authorization header for an unsigned-payload
// GET. We always send `x-amz-content-sha256: UNSIGNED-PAYLOAD` since we don't
// have a body.
func signRequest(req *http.Request, accessKey, secretKey, region, service string, now time.Time) {
	const unsignedPayload = "UNSIGNED-PAYLOAD"
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"

	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", unsignedPayload)

	signedHeaderNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	canonicalHeaders := "host:" + req.URL.Host + "\n" +
		"x-amz-content-sha256:" + unsignedPayload + "\n" +
		"x-amz-date:" + amzDate + "\n"
	signedHeaders := strings.Join(signedHeaderNames, ";")

	canonicalReq := req.Method + "\n" +
		uriEncode(req.URL.Path, false) + "\n" +
		req.URL.RawQuery + "\n" +
		canonicalHeaders + "\n" +
		signedHeaders + "\n" +
		unsignedPayload
	hashedCanonical := sha256Hex([]byte(canonicalReq))

	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hashedCanonical
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	auth := "AWS4-HMAC-SHA256 Credential=" + accessKey + "/" + scope +
		", SignedHeaders=" + signedHeaders + ", Signature=" + signature
	req.Header.Set("Authorization", auth)
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func truncateForErr(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 240 {
		return s[:240] + "…"
	}
	return s
}
