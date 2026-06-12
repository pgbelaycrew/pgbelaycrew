// SPDX-License-Identifier: AGPL-3.0-or-later
// Package secretscrub centralises the agent's "never let plaintext
// credentials leave the host" rules. It exposes:
//
//   - IsSecretKey: classify a key name (env var, JSON field) as
//     credential-bearing.
//   - Hash: stable sha256:<hex> digest used to verify drift without
//     exposing plaintext.
//   - RedactMap / RedactWalgFile: produce redacted copies of structures
//     before they're serialised onto the gRPC stream or into a log line.
//   - ScrubText: heuristic line scrubber for tool output (wal-g stderr,
//     subprocess logs) where the field structure is unknown.
//
// Both the configadvisor (which ships effective config snapshots to the
// console) and the backup engine (which logs wal-g stderr/json) call
// into this package so the redaction taxonomy is single-sourced.
package secretscrub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// publicSuffixes are name suffixes that mark a key as a public knob,
// overriding any deny-pattern hit. Order doesn't matter; the list is
// scanned exhaustively.
var publicSuffixes = []string{
	"_ID", "_HANDLE", "_HASH", "_PATH", "_VERSION",
	"_METHOD", "_CONCURRENCY", "_ENABLED", "_LEVEL", "_SIZE",
	"_STEPS", "_COUNT", "_PREFIX", "_ENDPOINT", "_REGION",
	"_BUCKET", "_STORAGE_CLASS",
}

// secretSubstrings flag a key as secret regardless of suffix.
var secretSubstrings = []string{
	"SECRET", "PASSWORD", "PASSPHRASE", "CREDENTIAL", "TOKEN", "BEARER",
	"PWD", "AUTH", "PRIVATE", "SESSION",
}

// secretSuffixes catch raw key-material vars (WALG_LIBSODIUM_KEY,
// WALG_PGP_KEY, WALG_GS_KEY, AWS_SECRET_ACCESS_KEY) that don't already
// hit secretSubstrings. The publicSuffixes check runs first so e.g.
// AWS_ACCESS_KEY_ID is preserved.
var secretSuffixes = []string{"_KEY", "KEY"}

// IsSecretKey classifies a config / env / json key as credential-bearing.
// See package doc for the rules.
//
// CANONICAL SOURCE: this rule set is replicated byte-for-byte from
// modules/backend/internal/backups/walgrender.IsSecretKey. The agent is a
// separate Go module and cannot import the backend, so the predicate is
// duplicated here. Any change to publicSuffixes / secretSubstrings /
// secretSuffixes MUST land in both places; the golden test
// TestSecretKeyClassification on each side asserts identical classification
// for a shared key list (incl. GOOGLE_APPLICATION_CREDENTIALS_JSON).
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

// Hash stringifies the value (numbers, bools and strings all flatten
// to their text form), hashes the bytes, and returns "sha256:<hex>".
// nil flattens to "" so the digest is a stable known value the console
// can pattern-match if it wants to distinguish "unset" from "rotated".
func Hash(v any) string {
	if v == nil {
		return "sha256:" + emptyDigest
	}
	s := fmt.Sprintf("%v", v)
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

var emptyDigest = func() string {
	sum := sha256.Sum256(nil)
	return hex.EncodeToString(sum[:])
}()

// RedactMap returns a copy of `in` with every secret-bearing key's
// value replaced by a sha256 digest. Non-secret keys pass through.
// Nested maps are recursed into; nested slices/arrays are walked element-
// wise (each map-shaped element is recursed; non-map elements pass
// through unmodified — wal-g configs only nest one level deep in
// practice but we cover the general case to avoid surprises).
func RedactMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		if IsSecretKey(k) {
			out[k] = Hash(v)
			continue
		}
		switch typed := v.(type) {
		case map[string]any:
			out[k] = RedactMap(typed)
		case []any:
			out[k] = redactSlice(typed)
		default:
			out[k] = v
		}
	}
	return out
}

func redactSlice(in []any) []any {
	out := make([]any, len(in))
	for i, v := range in {
		switch typed := v.(type) {
		case map[string]any:
			out[i] = RedactMap(typed)
		case []any:
			out[i] = redactSlice(typed)
		default:
			out[i] = v
		}
	}
	return out
}

// RedactWalgFile parses a raw wal-g.json document, applies RedactMap,
// and returns a pretty-printed redacted form. On parse failure the
// returned string is a fixed redaction marker so a malformed file can
// never leak its raw bytes through this path.
func RedactWalgFile(raw string) string {
	if raw == "" {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return "redacted:walg-file-unparsable"
	}
	red := RedactMap(parsed)
	out, err := json.MarshalIndent(red, "", "  ")
	if err != nil {
		return "redacted:walg-file-remarshal-failed"
	}
	return string(out)
}

// scrubPatterns are heuristics for free-form text (wal-g stderr lines,
// subprocess output) where field structure is unknown. The aim is
// "never let a plausibly-sensitive substring through" rather than
// "redact everything that's not on an allowlist": tool output is too
// chaotic for the latter.
//
// Each pattern matches a credential-shaped substring; the captured
// group is what gets replaced with `***REDACTED***`.
var scrubPatterns = []*regexp.Regexp{
	// AWS access key ID: AKIA / AGPA / ASIA / AROA / AIDA / etc. + 16 base32 chars.
	regexp.MustCompile(`(?i)\b((?:AKIA|AGPA|ASIA|AROA|AIDA|ANPA|ANVA|AKID)[A-Z0-9]{16,})\b`),
	// Labeled secrets after = / : separators. Floor lowered to 4 chars so
	// short passwords don't leak (C16); the explicit label keeps false
	// positives low.
	regexp.MustCompile(`(?i)((?:secret|password|passphrase|token|bearer|key|credential|pwd|auth|private|session)[^=:]{0,40}[=:]\s*)([^\s"',]{4,})`),
	// Standalone hex strings >= 32 chars (encryption keys, tokens).
	regexp.MustCompile(`\b([a-fA-F0-9]{32,})\b`),
	// URLs with userinfo (postgres://user:pass@host).
	regexp.MustCompile(`([a-z][a-z0-9+\-.]*://[^\s/@]*:)([^\s/@]+)(@)`),
}

// ScrubText applies the heuristic scrubber to a free-form line. The
// substitution is conservative: longer matches are preferred (the
// regexes are anchored so each runs once over the full string), and
// the third-form (URL userinfo) preserves the scheme and the `@` so
// log readers can still see the structural shape.
func ScrubText(line string) string {
	if line == "" {
		return line
	}
	out := line
	// AWS access key ID: replace the entire match.
	out = scrubPatterns[0].ReplaceAllString(out, "***REDACTED-AWS-KEY-ID***")
	// secret=value patterns: keep the prefix, redact the value.
	out = scrubPatterns[1].ReplaceAllString(out, "${1}***REDACTED***")
	// hex strings: replace the entire match.
	out = scrubPatterns[2].ReplaceAllString(out, "***REDACTED-HEX***")
	// URL userinfo: keep scheme + colon, redact password, keep @.
	out = scrubPatterns[3].ReplaceAllString(out, "${1}***REDACTED***${3}")
	return out
}
