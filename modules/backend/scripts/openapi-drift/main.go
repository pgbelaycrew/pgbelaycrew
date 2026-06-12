// SPDX-License-Identifier: AGPL-3.0-or-later
// Drift checker between the OpenAPI contract and the UI domain types. The
// goal is to catch divergence in CI before it lands in main.
//
// Heuristic: extract the schema names from openapi/v1.yaml and the exported
// type/interface/enum names from modules/ui/src/lib/domain/index.ts, then
// flag any name present on one side but missing on the other.
//
// This is intentionally name-level only — exhaustive shape comparison would
// require bringing TypeScript into the build chain, which is overkill for a
// CI guard.
package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

func main() {
	openapi := flag.String("openapi", "openapi/v1.yaml", "Path to the OpenAPI contract")
	domain := flag.String("domain", "../ui/src/lib/domain/index.ts", "Path to the UI domain types")
	flag.Parse()

	openapiNames, err := readOpenAPISchemas(*openapi)
	if err != nil {
		fmt.Fprintln(os.Stderr, "openapi:", err)
		os.Exit(1)
	}
	domainNames, err := readDomainNames(*domain)
	if err != nil {
		fmt.Fprintln(os.Stderr, "domain:", err)
		os.Exit(1)
	}

	missingInDomain := diff(openapiNames, domainNames)
	missingInOpenAPI := diff(domainNames, openapiNames)

	// Some OpenAPI-only schemas are accepted (Page, Problem, *Create/*Update,
	// HealthStatus, VersionInfo, Me…). These don't have direct UI counterparts.
	allowed := map[string]struct{}{
		"HealthStatus": {}, "VersionInfo": {}, "Problem": {}, "Page": {},
		"Me": {}, "Discovery": {}, "EnrollmentToken": {},
		"ClusterCreate": {}, "ClusterUpdate": {},
		"StorageBackendCreate": {}, "StorageBackendUpdate": {},
		"StorageProbeResult": {}, "StorageStatus": {},
		"PolicyInput": {}, "BackupCreate": {}, "WalArchiveStatus": {},
		"BackupScore": {}, "RestoreCreate": {}, "RestorePointCreate": {},
		"LibsodiumKeyInput": {},
		"SandboxConnection": {}, "ConfigurableLevel": {},
		"ClusterConfiguration": {}, "ConfigScore": {},
		"ApprovalRequest": {}, "ComplianceFrameworkInfo": {},
		"WebhookDestinationCreate": {}, "WebhookDelivery": {},
		"WebhookDestination": {}, "EmailDestination": {},
	}

	filtered := []string{}
	for _, n := range missingInDomain {
		if _, ok := allowed[n]; !ok {
			filtered = append(filtered, n)
		}
	}

	if len(filtered) == 0 && len(missingInOpenAPI) == 0 {
		fmt.Println("OpenAPI ↔ UI domain: no drift")
		return
	}

	if len(filtered) > 0 {
		fmt.Println("Schemas declared in OpenAPI but missing from UI domain:")
		for _, n := range filtered {
			fmt.Println("  -", n)
		}
	}
	if len(missingInOpenAPI) > 0 {
		fmt.Println("Types declared in UI domain but missing from OpenAPI:")
		for _, n := range missingInOpenAPI {
			fmt.Println("  -", n)
		}
	}
	os.Exit(2)
}

func readOpenAPISchemas(path string) ([]string, error) {
	// #nosec G304 -- developer tool; path comes from a CLI flag the maintainer
	// passes ("-openapi=openapi/v1.yaml"), not untrusted input.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// crude: pull section after `components:` and `schemas:`, then the
	// top-level keys with two-space indent.
	idx := strings.Index(string(data), "schemas:")
	if idx < 0 {
		return nil, fmt.Errorf("could not find 'schemas:' section")
	}
	body := string(data)[idx+len("schemas:"):]
	re := regexp.MustCompile(`(?m)^    ([A-Z][A-Za-z0-9]+):`)
	matches := re.FindAllStringSubmatch(body, -1)
	out := make([]string, 0, len(matches))
	seen := map[string]bool{}
	for _, m := range matches {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	sort.Strings(out)
	return out, nil
}

func readDomainNames(path string) ([]string, error) {
	// #nosec G304 -- developer tool; CLI flag, not untrusted input.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	src := string(data)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?m)^export interface ([A-Z][A-Za-z0-9]+)\b`),
		regexp.MustCompile(`(?m)^export type ([A-Z][A-Za-z0-9]+)\b`),
	}
	out := []string{}
	seen := map[string]bool{}
	for _, p := range patterns {
		for _, m := range p.FindAllStringSubmatch(src, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func diff(a, b []string) []string {
	bset := map[string]struct{}{}
	for _, n := range b {
		bset[n] = struct{}{}
	}
	out := []string{}
	for _, n := range a {
		if _, ok := bset[n]; !ok {
			out = append(out, n)
		}
	}
	return out
}
