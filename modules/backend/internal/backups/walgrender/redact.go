// SPDX-License-Identifier: AGPL-3.0-or-later
package walgrender

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// The agent's secretscrub package lives in modules/agent and is not
// importable from here without restructuring into a shared Go module —
// out of scope for this change. The redaction rules below are kept in
// lockstep with modules/agent/internal/secretscrub: any change in the
// agent's IsSecretKey / RedactWalgFile output format must land in both
// places, otherwise the out-of-band edit detector will throw false
// positives for every dispatch.
//
// Until a shared module exists, the secretscrub test suite on the agent
// side and the renderer tests here are the safety net.

var publicSuffixes = []string{
	"_ID", "_HANDLE", "_HASH", "_PATH", "_VERSION",
	"_METHOD", "_CONCURRENCY", "_ENABLED", "_LEVEL", "_SIZE",
	"_STEPS", "_COUNT", "_PREFIX", "_ENDPOINT", "_REGION",
	"_BUCKET", "_STORAGE_CLASS",
}

var secretSubstrings = []string{
	"SECRET", "PASSWORD", "PASSPHRASE", "CREDENTIAL", "TOKEN", "BEARER",
	"PWD", "AUTH", "PRIVATE", "SESSION",
}

var secretSuffixes = []string{"_KEY", "KEY"}

// IsSecretKey is the CANONICAL predicate for "does this config / env / json
// key carry credential material". It is the single source of truth on the
// backend: backups/dispatch.go reuses it, and the agent's
// modules/agent/internal/secretscrub.IsSecretKey replicates this exact
// rule set byte-for-byte (it lives in a separate Go module and cannot
// import this package). Any change here MUST be mirrored there, and the
// golden test on each side (TestSecretKeyClassification) guards the
// equivalence.
//
// Note: GOOGLE_APPLICATION_CREDENTIALS_JSON is classified secret here via
// the "CREDENTIAL" substring (the "_JSON" tail is not a public suffix), so
// the GCP service-account private key never leaks into a preview/snapshot.
func IsSecretKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	for _, sfx := range publicSuffixes {
		if strings.HasSuffix(upper, sfx) {
			return false
		}
	}
	for _, sub := range secretSubstrings {
		if strings.Contains(upper, sub) {
			return true
		}
	}
	for _, sfx := range secretSuffixes {
		if strings.HasSuffix(upper, sfx) {
			return true
		}
	}
	return false
}

func hashAny(v any) string {
	s := fmt.Sprintf("%v", v)
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// redactWalgFile reproduces modules/agent/internal/secretscrub.RedactWalgFile
// byte-for-byte: parse the JSON, replace secret-bearing values with
// "sha256:<hex>" digests, re-marshal indented. We mirror the agent
// here so the dispatcher can pre-compute the hash that the agent will
// later send back as ConfigSnapshot.walg_file.
func redactWalgFile(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "redacted:walg-file-unparsable"
	}
	red := make(map[string]any, len(parsed))
	for k, v := range parsed {
		if IsSecretKey(k) {
			red[k] = hashAny(v)
		} else {
			red[k] = v
		}
	}
	out, err := json.MarshalIndent(red, "", "  ")
	if err != nil {
		return "redacted:walg-file-remarshal-failed"
	}
	return string(out)
}

// RedactedHash is what the agent's ConfigSnapshot.walg_file should
// hash to once it writes our rendered bytes verbatim. The configadvisor
// ingest path persists this at dispatch time and compares against
// sha256(snap.walg_file) on each incoming snapshot to detect
// out-of-band edits.
func RedactedHash(rendered []byte) string {
	red := redactWalgFile(rendered)
	sum := sha256.Sum256([]byte(red))
	return hex.EncodeToString(sum[:])
}

// RedactPreview is the redacted JSON the UI shows in the
// "Effective walg.json" panel. Same scrub the agent applies before
// shipping a ConfigSnapshot, so the preview matches what an operator
// would also see in the configuration page once the agent has written
// our bytes to disk.
func RedactPreview(rendered []byte) string {
	return redactWalgFile(rendered)
}
