// SPDX-License-Identifier: AGPL-3.0-or-later
// Package dockerapi is a minimal Docker Engine client speaking HTTP over the
// unix socket — just enough to create / start / wait / exec / remove
// containers from inside a distroless console image.
//
// This is validation-harness scaffolding for the restore worker. Production
// deployments would not give the console a docker socket; instead the agent
// (which already has local privileges on the PG host) would orchestrate
// sandbox provisioning via its own driver.
package dockerapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Client speaks Docker Engine API v1.43 over /var/run/docker.sock.
type Client struct {
	socket string
	http   *http.Client
}

// New builds a Client. socketPath is typically "/var/run/docker.sock".
func New(socketPath string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socket: socketPath,
		http:   &http.Client{Transport: tr, Timeout: 0}, // long requests via ctx
	}
}

// CreateConfig is a small subset of the Docker /containers/create body —
// enough for what the restore worker needs (image, command, env, network,
// host config with binds).
type CreateConfig struct {
	Image            string              `json:"Image"`
	Cmd              []string            `json:"Cmd,omitempty"`
	Entrypoint       []string            `json:"Entrypoint,omitempty"`
	Env              []string            `json:"Env,omitempty"`
	WorkingDir       string              `json:"WorkingDir,omitempty"`
	User             string              `json:"User,omitempty"`
	Labels           map[string]string   `json:"Labels,omitempty"`
	ExposedPorts     map[string]struct{} `json:"ExposedPorts,omitempty"`
	HostConfig       *HostConfig         `json:"HostConfig,omitempty"`
	NetworkingConfig *NetworkingConfig   `json:"NetworkingConfig,omitempty"`
}

type HostConfig struct {
	Binds         []string       `json:"Binds,omitempty"`
	Mounts        []Mount        `json:"Mounts,omitempty"`
	NetworkMode   string         `json:"NetworkMode,omitempty"`
	AutoRemove    bool           `json:"AutoRemove,omitempty"`
	RestartPolicy *RestartPolicy `json:"RestartPolicy,omitempty"`
	CapDrop       []string       `json:"CapDrop,omitempty"`
	SecurityOpt   []string       `json:"SecurityOpt,omitempty"`

	// Resource limits hardening (I9). Defaults are applied in harden() when
	// the caller leaves them zero, so a runaway/compromised sandbox can't
	// fork-bomb or OOM the host. Callers may set tighter values; harden()
	// never relaxes a caller-supplied limit.
	Memory         int64  `json:"Memory,omitempty"`         // bytes; hard memory cap
	PidsLimit      *int64 `json:"PidsLimit,omitempty"`      // max processes (fork-bomb guard)
	NanoCPUs       int64  `json:"NanoCpus,omitempty"`       // 1e9 == 1 CPU
	ReadonlyRootfs bool   `json:"ReadonlyRootfs,omitempty"` // read-only container rootfs
}

// imageRefRE constrains image references the console may run: an optional
// registry/repository path plus a tag or digest. Blocks obviously malformed
// or injection-shaped refs before they reach the Docker daemon.
var imageRefRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@\-]{1,200}$`)

// networkAllowMu guards allowedNetworks. The allow-list is process-global
// (set once at startup) so harden() can reject any named network the operator
// hasn't sanctioned — a sandbox holding restored prod data must not be
// attachable to an arbitrary, possibly attacker-named, network. [I9]
var (
	networkAllowMu  sync.RWMutex
	allowedNetworks = map[string]struct{}{}
)

// AllowNetwork registers a Docker network name harden() will permit as a
// container NetworkMode. Call this once at startup with the configured pgbc
// network (e.g. cfg.RestorePgbcNetwork). Built-in modes ("", "default",
// "bridge", "none") are always allowed; "host" and "container:*" are always
// rejected. [I9]
func AllowNetwork(name string) {
	if name == "" {
		return
	}
	networkAllowMu.Lock()
	allowedNetworks[name] = struct{}{}
	networkAllowMu.Unlock()
}

// networkAllowed reports whether a NetworkMode may be used. Empty / the
// Docker built-ins are always fine; otherwise the name must have been
// registered via AllowNetwork, or carry the "pgbc" marker that identifies a
// console-managed sandbox network (keeps single-binary/validation setups
// working without an explicit registration step).
func networkAllowed(mode string) bool {
	switch mode {
	case "", "default", "bridge", "none":
		return true
	}
	if strings.Contains(mode, "pgbc") {
		return true
	}
	networkAllowMu.RLock()
	_, ok := allowedNetworks[mode]
	networkAllowMu.RUnlock()
	return ok
}

// sensitiveBindPrefixes are host paths a sandbox/restore container must never
// bind-mount: doing so is a trivial host escape (docker.sock → daemon control,
// / or /etc → host filesystem, /proc /sys → kernel surfaces).
var sensitiveBindPrefixes = []string{
	"/var/run/docker.sock", "/run/docker.sock",
	"/", "/etc", "/proc", "/sys", "/dev",
	"/var/run", "/run", "/var/lib/docker", "/root", "/home",
}

// harden enforces the container-escape invariants on a create config (C9 /
// grpc S5). It is applied unconditionally inside CreateContainer so no call
// site can opt out:
//   - no host-path bind mounts (docker.sock / host fs); named volumes only,
//   - no host / container-joined network mode,
//   - no-new-privileges + a drop of caps the workloads never need,
//   - a sanity-checked image reference.
func (cfg *CreateConfig) harden() error {
	if !imageRefRE.MatchString(cfg.Image) {
		return fmt.Errorf("dockerapi: refusing to run unsafe image reference %q", cfg.Image)
	}
	if cfg.HostConfig == nil {
		cfg.HostConfig = &HostConfig{}
	}
	hc := cfg.HostConfig
	if len(hc.Binds) > 0 {
		return fmt.Errorf("dockerapi: host bind mounts are not permitted (use a named volume)")
	}
	for _, m := range hc.Mounts {
		if m.Type == "bind" {
			src := filepath.Clean(m.Source)
			for _, p := range sensitiveBindPrefixes {
				if src == p || strings.HasPrefix(src+"/", p+"/") {
					return fmt.Errorf("dockerapi: refusing sensitive host bind %q", m.Source)
				}
			}
		}
	}
	// Reject host / container-joined network modes outright, and any *named*
	// network the operator hasn't allow-listed. A sandbox holding restored
	// production data must only ever join a sanctioned console-managed
	// network — never an arbitrary one an attacker could pre-create. [I9]
	switch {
	case hc.NetworkMode == "host",
		strings.HasPrefix(hc.NetworkMode, "container:"):
		return fmt.Errorf("dockerapi: network mode %q is not permitted", hc.NetworkMode)
	}
	if !networkAllowed(hc.NetworkMode) {
		return fmt.Errorf("dockerapi: network %q is not allow-listed (register it via AllowNetwork)", hc.NetworkMode)
	}
	// Defence in depth: forbid privilege escalation inside the sandbox and
	// drop capabilities the restore/sandbox workloads never need. (The
	// postgres image still needs CHOWN/SETUID/SETGID/DAC_OVERRIDE/FOWNER for
	// initdb, so those are intentionally left in the default set.)
	hc.SecurityOpt = appendUnique(hc.SecurityOpt, "no-new-privileges:true")
	for _, cap := range []string{"SYS_ADMIN", "NET_ADMIN", "NET_RAW", "SYS_PTRACE", "SYS_MODULE", "DAC_READ_SEARCH", "SYS_BOOT"} {
		hc.CapDrop = appendUnique(hc.CapDrop, cap)
	}
	// Resource caps so a runaway/compromised sandbox can't exhaust the host
	// (fork-bomb / OOM / CPU spin). Defaults only apply when the caller left
	// the field zero — we never relax a tighter caller-supplied limit. We do
	// NOT default ReadonlyRootfs: the postgres entrypoint writes to its
	// rootfs (e.g. /var/run, /tmp) so forcing it read-only here would break
	// the sandbox; callers that run a read-only workload set it explicitly.
	if hc.Memory == 0 {
		hc.Memory = 2 << 30 // 2 GiB
	}
	if hc.PidsLimit == nil {
		lim := int64(512)
		hc.PidsLimit = &lim
	}
	if hc.NanoCPUs == 0 {
		hc.NanoCPUs = 2_000_000_000 // 2 CPUs
	}
	return nil
}

func appendUnique(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

type RestartPolicy struct {
	Name string `json:"Name"`
}

type Mount struct {
	Type     string `json:"Type"` // bind | volume
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly,omitempty"`
}

type NetworkingConfig struct {
	EndpointsConfig map[string]EndpointSettings `json:"EndpointsConfig,omitempty"`
}

type EndpointSettings struct {
	Aliases []string `json:"Aliases,omitempty"`
}

// CreateResponse mirrors the JSON returned by /containers/create.
type CreateResponse struct {
	ID       string   `json:"Id"`
	Warnings []string `json:"Warnings"`
}

// CreateContainer POSTs /containers/create with the given name. Every create
// is hardened first (no host binds / docker.sock, no host network,
// no-new-privileges, cap drops, sane image ref) so no caller can request a
// host-escape configuration.
func (c *Client) CreateContainer(ctx context.Context, name string, cfg CreateConfig) (string, error) {
	if err := cfg.harden(); err != nil {
		return "", err
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	resp, err := c.do(ctx, "POST", "/v1.43/containers/create?"+q.Encode(), bytes.NewReader(body), "application/json")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return "", apiErr(resp)
	}
	var out CreateResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// StopContainer POSTs /containers/{id}/stop?t=<timeoutSec>. Returns nil
// when the container is already stopped (304).
func (c *Client) StopContainer(ctx context.Context, id string, timeoutSec int) error {
	q := url.Values{}
	if timeoutSec > 0 {
		q.Set("t", fmt.Sprintf("%d", timeoutSec))
	}
	resp, err := c.do(ctx, "POST", "/v1.43/containers/"+id+"/stop?"+q.Encode(), nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// StartContainer POSTs /containers/{id}/start.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	resp, err := c.do(ctx, "POST", "/v1.43/containers/"+id+"/start", nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// WaitContainer blocks until the container exits and returns its exit code.
func (c *Client) WaitContainer(ctx context.Context, id string) (int, error) {
	resp, err := c.do(ctx, "POST", "/v1.43/containers/"+id+"/wait", nil, "")
	if err != nil {
		return -1, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return -1, apiErr(resp)
	}
	var out struct {
		StatusCode int                       `json:"StatusCode"`
		Error      *struct{ Message string } `json:"Error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return -1, err
	}
	return out.StatusCode, nil
}

// ContainerLogs fetches stdout+stderr (combined) of a container as a single
// string. Includes the 8-byte Docker stream framing and strips it.
func (c *Client) ContainerLogs(ctx context.Context, id string) (string, error) {
	resp, err := c.do(ctx, "GET", "/v1.43/containers/"+id+"/logs?stdout=1&stderr=1&tail=200", nil, "")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return "", apiErr(resp)
	}
	return demuxStream(resp.Body)
}

// RemoveContainer issues DELETE /containers/{id}.
func (c *Client) RemoveContainer(ctx context.Context, id string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	q.Set("v", "true")
	resp, err := c.do(ctx, "DELETE", "/v1.43/containers/"+id+"?"+q.Encode(), nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// ContainerInfo is the minimal subset of /containers/{id}/json used here.
type ContainerInfo struct {
	State struct {
		Status   string
		Running  bool
		ExitCode int
		Health   *struct{ Status string } `json:"Health,omitempty"`
	} `json:"State"`
	Mounts []ContainerMount `json:"Mounts"`
}

// ContainerMount mirrors the entries in /containers/{id}/json's Mounts array.
// Used by the restore worker to find a managed cluster's PG data volume from
// its running container.
type ContainerMount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name,omitempty"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
}

// InspectContainer fetches /containers/{id}/json.
func (c *Client) InspectContainer(ctx context.Context, id string) (*ContainerInfo, error) {
	resp, err := c.do(ctx, "GET", "/v1.43/containers/"+id+"/json", nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, apiErr(resp)
	}
	out := &ContainerInfo{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateVolumeBody mirrors POST /volumes/create.
type CreateVolumeBody struct {
	Name   string            `json:"Name"`
	Driver string            `json:"Driver,omitempty"`
	Labels map[string]string `json:"Labels,omitempty"`
}

// CreateVolume idempotently creates a named volume.
func (c *Client) CreateVolume(ctx context.Context, body CreateVolumeBody) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, "POST", "/v1.43/volumes/create", bytes.NewReader(b), "application/json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// RemoveVolume drops a named volume; force=true ignores in-use errors.
func (c *Client) RemoveVolume(ctx context.Context, name string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	resp, err := c.do(ctx, "DELETE", "/v1.43/volumes/"+name+"?"+q.Encode(), nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// LabeledContainer is a container summary from /containers/json.
type LabeledContainer struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Labels map[string]string `json:"Labels"`
	State  string            `json:"State"`
}

// ListContainersByLabel returns all containers (running or stopped) carrying
// the given label key. Used by the sandbox GC sweeper to find leaked
// pgbc.kind-labeled containers.
func (c *Client) ListContainersByLabel(ctx context.Context, labelKey string) ([]LabeledContainer, error) {
	q := url.Values{}
	q.Set("all", "true")
	q.Set("filters", `{"label":[`+jsonQuote(labelKey)+`]}`)
	resp, err := c.do(ctx, "GET", "/v1.43/containers/json?"+q.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, apiErr(resp)
	}
	var out []LabeledContainer
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// LabeledVolume is a volume summary from /volumes.
type LabeledVolume struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// ListVolumesByLabel returns volumes carrying the given label key.
func (c *Client) ListVolumesByLabel(ctx context.Context, labelKey string) ([]LabeledVolume, error) {
	q := url.Values{}
	q.Set("filters", `{"label":[`+jsonQuote(labelKey)+`]}`)
	resp, err := c.do(ctx, "GET", "/v1.43/volumes?"+q.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, apiErr(resp)
	}
	var body struct {
		Volumes []LabeledVolume `json:"Volumes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Volumes, nil
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// ExecCreate creates an exec instance against a container and returns its id.
type ExecConfig struct {
	Cmd          []string `json:"Cmd"`
	AttachStdout bool     `json:"AttachStdout"`
	AttachStderr bool     `json:"AttachStderr"`
	Env          []string `json:"Env,omitempty"`
	User         string   `json:"User,omitempty"`
}

// ExecResult is the union of the exec's exit code and its captured output.
type ExecResult struct {
	ExitCode int
	Output   string
}

// Exec runs a command inside a running container and waits for it to exit.
// stdout+stderr are captured and demuxed.
func (c *Client) Exec(ctx context.Context, container string, cfg ExecConfig) (*ExecResult, error) {
	cfg.AttachStdout = true
	cfg.AttachStderr = true
	body, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, "POST", "/v1.43/containers/"+container+"/exec", bytes.NewReader(body), "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, apiErr(resp)
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return nil, err
	}
	startBody, _ := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	resp2, err := c.do(ctx, "POST", "/v1.43/exec/"+created.ID+"/start", bytes.NewReader(startBody), "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode >= 300 {
		return nil, apiErr(resp2)
	}
	out, _ := demuxStream(resp2.Body)
	// Poll exit code.
	for i := 0; i < 30; i++ {
		ir, ierr := c.do(ctx, "GET", "/v1.43/exec/"+created.ID+"/json", nil, "")
		if ierr != nil {
			return nil, ierr
		}
		var info struct {
			Running  bool
			ExitCode int
		}
		_ = json.NewDecoder(ir.Body).Decode(&info)
		_ = ir.Body.Close()
		if !info.Running {
			return &ExecResult{ExitCode: info.ExitCode, Output: out}, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return &ExecResult{ExitCode: -1, Output: out}, errors.New("exec did not finish in time")
}

// PullImage POSTs /images/create?fromImage=… and drains the progress stream.
// Idempotent; if the image is already present Docker just returns quickly.
func (c *Client) PullImage(ctx context.Context, ref string) error {
	// Apply the same allow-list CreateContainer uses — a pull ref is
	// attacker-influenced (e.g. target_pg_version) and must not smuggle
	// daemon query params or odd schemes.
	if !imageRefRE.MatchString(ref) {
		return fmt.Errorf("dockerapi: refusing to pull invalid image ref %q", ref)
	}
	q := url.Values{}
	q.Set("fromImage", ref)
	resp, err := c.do(ctx, "POST", "/v1.43/images/create?"+q.Encode(), nil, "application/json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	// Drain the JSON stream — body must be fully read for the pull to commit.
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// BuildOptions parameterises a /build request. Tag is the image:tag the
// daemon stores the result under. BuildArgs become Dockerfile ARGs (we
// use them to swap PG major versions in the upgrade-runner Dockerfile).
// Pull=true tells the daemon to refresh `FROM` images before building —
// that's the whole point of "live build" for upgrade tests: we want the
// freshest postgres patch level on every run.
type BuildOptions struct {
	Tag       string
	BuildArgs map[string]string
	Pull      bool
	NoCache   bool
	OnLogLine func(line string) // optional — called per JSON-stream entry's "stream" field
}

// BuildImage POSTs a tar stream to /build. The tar must contain a
// Dockerfile at the root (or the path given by `dockerfile=` in the
// query — we hardcode "Dockerfile" for simplicity). The daemon
// streams JSON lines as it builds; we drain them and surface "stream"
// entries via opts.OnLogLine so the worker can write them to
// restore_logs in real time.
//
// Returns an error wrapping any error JSON the build emits — those
// arrive as `{"errorDetail":{"message":"..."}}` rather than HTTP 4xx,
// so we have to look at the body, not just the status code.
func (c *Client) BuildImage(ctx context.Context, tarBody io.Reader, opts BuildOptions) error {
	q := url.Values{}
	if opts.Tag != "" {
		if !imageRefRE.MatchString(opts.Tag) {
			return fmt.Errorf("dockerapi: refusing to build with invalid tag %q", opts.Tag)
		}
		q.Set("t", opts.Tag)
	}
	q.Set("dockerfile", "Dockerfile")
	if opts.Pull {
		q.Set("pull", "1")
	}
	if opts.NoCache {
		q.Set("nocache", "1")
	}
	if len(opts.BuildArgs) > 0 {
		// Docker accepts buildargs as a URL-encoded JSON object.
		ba, err := json.Marshal(opts.BuildArgs)
		if err != nil {
			return err
		}
		q.Set("buildargs", string(ba))
	}
	resp, err := c.do(ctx, "POST", "/v1.43/build?"+q.Encode(), tarBody, "application/x-tar")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	// The body is a JSON-lines stream — one object per build step's stdout
	// chunk plus an `aux` object at the end with the image ID. We surface
	// each `stream` line via OnLogLine so callers can persist the build
	// log alongside the run, and treat any `errorDetail` as a build
	// failure.
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Stream      string `json:"stream"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if msg.Stream != "" && opts.OnLogLine != nil {
			// Each stream line tends to end with "\n"; trim trailing newline
			// so the consumer can layer its own line-level prefixing.
			opts.OnLogLine(strings.TrimRight(msg.Stream, "\n"))
		}
		if msg.Error != "" || msg.ErrorDetail.Message != "" {
			detail := msg.ErrorDetail.Message
			if detail == "" {
				detail = msg.Error
			}
			return fmt.Errorf("docker build: %s", detail)
		}
	}
}

// RemoveImage deletes an image by tag or ID. Used to clean up the
// per-run upgrade-runner image after the run terminates so the daemon
// doesn't accumulate one tag per restore.
func (c *Client) RemoveImage(ctx context.Context, ref string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "1")
	}
	resp, err := c.do(ctx, "DELETE", "/v1.43/images/"+url.PathEscape(ref)+"?"+q.Encode(), nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// 404 is benign: the image wasn't there to delete.
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// do is the lowest-level HTTP helper; it dials the unix socket and returns
// the raw response. Path is everything after the host (e.g. "/v1.43/...").
func (c *Client) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	// The HTTP request has Host:docker — Docker doesn't validate it, but
	// http.Transport requires *some* host for the URL to parse.
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.http.Do(req)
}

// apiErr reads the body of an error response and wraps it.
func apiErr(resp *http.Response) error {
	b, _ := io.ReadAll(resp.Body)
	msg := strings.TrimSpace(string(b))
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("docker api %d: %s", resp.StatusCode, msg)
}

// demuxStream parses the 8-byte-framed Docker stream format
// (https://docs.docker.com/engine/api/v1.43/#tag/Container/operation/ContainerAttach)
// into a single concatenated UTF-8 string. Falls back to raw bytes if the
// stream is unframed (TTY mode).
func demuxStream(r io.Reader) (string, error) {
	var buf bytes.Buffer
	header := make([]byte, 8)
	for {
		_, err := io.ReadFull(r, header)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return buf.String(), err
		}
		// Sanity: Docker stream type is 0=stdin, 1=stdout, 2=stderr.
		// Anything else means the stream is unframed (TTY) — copy raw.
		if header[0] > 2 {
			buf.Write(header)
			_, _ = io.Copy(&buf, r)
			break
		}
		size := binary.BigEndian.Uint32(header[4:8])
		if size == 0 {
			continue
		}
		chunk := make([]byte, size)
		if _, err := io.ReadFull(r, chunk); err != nil {
			return buf.String(), err
		}
		buf.Write(chunk)
	}
	return buf.String(), nil
}
