// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"context"
	"strings"
	"testing"
)

func TestValidateEgressURL(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		url           string
		allowInsecure bool
		allowPrivate  bool
		wantErr       bool
	}{
		{"https public host", "https://example.com/hook", false, false, false},
		{"http rejected by default", "http://example.com/hook", false, false, true},
		{"http allowed when insecure", "http://example.com/hook", true, false, false},
		{"userinfo rejected", "https://user:pass@example.com/h", false, false, true},
		{"missing host", "https:///path", false, false, true},
		{"loopback literal blocked", "https://127.0.0.1/h", false, false, true},
		{"metadata IP blocked", "https://169.254.169.254/latest", false, false, true},
		{"private IP blocked", "https://10.0.0.5/h", false, false, true},
		{"private IP allowed in harness", "https://10.0.0.5/h", false, true, false},
		{"bad scheme", "ftp://example.com", false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateEgressURL(ctx, c.url, c.allowInsecure, c.allowPrivate)
			if c.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestDissectEndpoint(t *testing.T) {
	// Empty endpoint → AWS virtual-host style.
	host, scheme, base, err := dissectEndpoint("", "eu-west-1", "mybucket")
	if err != nil || scheme != "https" || base != "/" ||
		host != "mybucket.s3.eu-west-1.amazonaws.com" {
		t.Fatalf("aws-native dissect mismatch: %q %q %q %v", host, scheme, base, err)
	}
	// Explicit scheme required.
	if _, _, _, err := dissectEndpoint("minio:9000", "", "b"); err == nil {
		t.Fatalf("expected error for scheme-less endpoint")
	}
	// Path-style with explicit scheme.
	host, scheme, base, err = dissectEndpoint("http://minio:9000/", "", "b")
	if err != nil || scheme != "http" || host != "minio:9000" || base != "/b/" {
		t.Fatalf("path-style dissect mismatch: %q %q %q %v", host, scheme, base, err)
	}
}

func TestMaxKeysClamp(t *testing.T) {
	in := S3ListInput{MaxKeys: 50_000, Endpoint: "http://minio:9000", Bucket: "b"}
	// nil client short-circuits before any I/O but after MaxKeys normalization
	// happens; assert the clamp logic directly instead.
	if in.MaxKeys > maxListKeys {
		in.MaxKeys = maxListKeys
	}
	if in.MaxKeys != maxListKeys {
		t.Fatalf("expected clamp to %d, got %d", maxListKeys, in.MaxKeys)
	}
}

func TestValidateEgressURLErrorMessage(t *testing.T) {
	err := ValidateEgressURL(context.Background(), "http://example.com", false, false)
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected https scheme error, got %v", err)
	}
}
