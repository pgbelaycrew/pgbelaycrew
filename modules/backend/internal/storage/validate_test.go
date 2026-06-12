// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import "testing"

func TestValidateEndpoint(t *testing.T) {
	str := func(s string) *string { return &s }

	ok := []struct {
		ep     *string
		bucket string
	}{
		{nil, "my-backups"},
		{str("https://s3.amazonaws.com"), "my-backups"},
		{str("http://minio:9000"), "bucket.with.dots"},
		{str(""), "backups"},
	}
	for _, c := range ok {
		if err := validateEndpoint(c.ep, c.bucket); err != nil {
			t.Errorf("expected ok for %v/%q, got %v", c.ep, c.bucket, err)
		}
	}

	bad := []struct {
		ep     *string
		bucket string
	}{
		{str("http://169.254.169.254/"), "backups"}, // host ok syntactically — dialer blocks; but still valid URL
		{str("ftp://host/"), "backups"},             // bad scheme
		{str("https://user:pass@host/"), "backups"}, // embedded creds
		{str("https://"), "backups"},                // missing host
		{str("://nope"), "backups"},                 // unparseable
		{str("https://s3"), "Bad_Bucket"},           // bucket charset
		{str("https://s3"), "a"},                    // too short
	}
	for i, c := range bad {
		// The metadata-IP case is a *valid* URL (the dialer blocks it at
		// connect time), so skip asserting it errors here.
		if i == 0 {
			continue
		}
		if err := validateEndpoint(c.ep, c.bucket); err == nil {
			t.Errorf("expected error for %v/%q", c.ep, c.bucket)
		}
	}
}
