// SPDX-License-Identifier: AGPL-3.0-or-later
package dockerapi

import "testing"

func TestHarden_RejectsEscapeConfigs(t *testing.T) {
	cases := []struct {
		name string
		cfg  CreateConfig
	}{
		{"docker.sock bind", CreateConfig{Image: "postgres:16", HostConfig: &HostConfig{
			Mounts: []Mount{{Type: "bind", Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"}}}}},
		{"root bind", CreateConfig{Image: "postgres:16", HostConfig: &HostConfig{
			Mounts: []Mount{{Type: "bind", Source: "/", Target: "/host"}}}}},
		{"etc bind", CreateConfig{Image: "postgres:16", HostConfig: &HostConfig{
			Mounts: []Mount{{Type: "bind", Source: "/etc/shadow", Target: "/x"}}}}},
		{"legacy Binds", CreateConfig{Image: "postgres:16", HostConfig: &HostConfig{
			Binds: []string{"/etc:/etc"}}}},
		{"host network", CreateConfig{Image: "postgres:16", HostConfig: &HostConfig{NetworkMode: "host"}}},
		{"container network", CreateConfig{Image: "postgres:16", HostConfig: &HostConfig{NetworkMode: "container:abc"}}},
		{"bad image", CreateConfig{Image: "; rm -rf /"}},
	}
	for _, c := range cases {
		cfg := c.cfg
		if err := cfg.harden(); err == nil {
			t.Errorf("%s: expected harden to reject", c.name)
		}
	}
}

func TestHarden_AllowsSandboxConfig(t *testing.T) {
	cfg := CreateConfig{
		Image: "postgres:16-alpine",
		HostConfig: &HostConfig{
			Mounts:      []Mount{{Type: "volume", Source: "pgbc-vol", Target: "/sandbox"}},
			NetworkMode: "pgbc",
		},
	}
	if err := cfg.harden(); err != nil {
		t.Fatalf("legit sandbox config rejected: %v", err)
	}
	hc := cfg.HostConfig
	foundNNP := false
	for _, o := range hc.SecurityOpt {
		if o == "no-new-privileges:true" {
			foundNNP = true
		}
	}
	if !foundNNP {
		t.Error("expected no-new-privileges security opt to be added")
	}
	if len(hc.CapDrop) == 0 {
		t.Error("expected capabilities to be dropped")
	}
	// I9: resource limits defaulted in.
	if hc.Memory == 0 {
		t.Error("expected a default Memory limit")
	}
	if hc.PidsLimit == nil || *hc.PidsLimit == 0 {
		t.Error("expected a default PidsLimit")
	}
	if hc.NanoCPUs == 0 {
		t.Error("expected a default NanoCPUs limit")
	}
}

func TestHarden_RejectsArbitraryNamedNetwork(t *testing.T) {
	cfg := CreateConfig{
		Image:      "postgres:16-alpine",
		HostConfig: &HostConfig{NetworkMode: "attacker-net"},
	}
	if err := cfg.harden(); err == nil {
		t.Fatal("expected harden to reject an un-allow-listed named network")
	}
}

func TestHarden_AllowsRegisteredNetwork(t *testing.T) {
	AllowNetwork("ops-internal")
	cfg := CreateConfig{
		Image:      "postgres:16-alpine",
		HostConfig: &HostConfig{NetworkMode: "ops-internal"},
	}
	if err := cfg.harden(); err != nil {
		t.Fatalf("registered network rejected: %v", err)
	}
}

func TestHarden_PreservesCallerLimits(t *testing.T) {
	custom := int64(64)
	cfg := CreateConfig{
		Image: "postgres:16-alpine",
		HostConfig: &HostConfig{
			NetworkMode: "pgbc",
			Memory:      128 << 20,
			PidsLimit:   &custom,
			NanoCPUs:    500_000_000,
		},
	}
	if err := cfg.harden(); err != nil {
		t.Fatalf("rejected: %v", err)
	}
	hc := cfg.HostConfig
	if hc.Memory != 128<<20 || hc.NanoCPUs != 500_000_000 || hc.PidsLimit == nil || *hc.PidsLimit != 64 {
		t.Error("harden must not relax caller-supplied resource limits")
	}
}
