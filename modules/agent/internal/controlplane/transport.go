// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pgbelaycrew/agent/internal/config"
	pb "github.com/pgbelaycrew/agent/proto/pgbelaycrewv1"
)

// Transport is the wire-level interface the manager talks to. Concrete
// implementation is gRPC over mTLS (see grpcTransport below); test doubles
// plug in trivially.
type Transport interface {
	Hello(ctx context.Context) error
	SendHeartbeat(ctx context.Context, snap HealthSnapshot) error
	Send(ctx context.Context, kind string, payload []byte) error
	Recv(ctx context.Context) (Command, error)
	Ack(ctx context.Context, commandID, status, errMsg string) error
	CertExpiresInSeconds() float64
	Close() error
}

// HealthSnapshot is the per-tick health view a heartbeat carries to the
// console. Filled by a HealthProvider injected on the Manager.
type HealthSnapshot struct {
	Status string // healthy | degraded | unhealthy
	Role   string // primary | replica
	LSN    string
	WALAge int32
}

func newTransport(cfg *config.Config, agentVersion string, store *CertStore) (Transport, error) {
	tlsCfg, err := buildTLSConfig(cfg, store)
	if err != nil {
		return nil, err
	}
	return &grpcTransport{cfg: cfg, tlsCfg: tlsCfg, store: store, agentVersion: agentVersion}, nil
}

// buildTLSConfig assembles the client tls.Config. It deliberately leaves
// `Certificates` empty: GetClientCertificate is the single source of truth
// so a CertStore.Reload() takes effect on the very next handshake — no
// reconnect, no restart.
func buildTLSConfig(cfg *config.Config, store *CertStore) (*tls.Config, error) {
	if store == nil {
		return nil, errors.New("nil cert store")
	}
	if cfg.Console.CAPath == "" {
		return nil, errors.New("console.ca_path is required: refusing to dial console without a pinned CA (system trust would let any DV-issued cert MITM the agent fleet)")
	}
	caBytes, err := os.ReadFile(cfg.Console.CAPath)
	if err != nil {
		return nil, fmt.Errorf("read CA: %w", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caBytes) {
		return nil, errors.New("invalid console CA")
	}
	// A9: ServerName is the *expected SAN* for the console cert. Go matches
	// ServerName against the cert's SubjectAltName entries (CN is ignored), so
	// Console.SubjectCN must be set to a value that appears as a SAN — despite
	// its historical name it is not a CN match. When it is empty we fall back
	// to the dial host (host[:port] minus port), which is the standard TLS
	// behaviour and the safe default for split-horizon deployments where the
	// reachable host already equals a cert SAN.
	serverName := cfg.Console.SubjectCN
	if serverName == "" {
		if host, err := dialAddress(cfg.Console.URL); err == nil {
			serverName = hostWithoutPort(host)
		}
	}
	// HONEST GAP (A8): there is no client-side CRL enforcement here. We do not
	// set VerifyPeerCertificate to check the console's leaf against a fetched
	// CRL, and the agent does not poll the server's PullCRL RPC. Revocation is
	// enforced server-side only (the console rejects revoked agent certs at
	// handshake time). A console cert that is revoked but still chains to the
	// pinned CA would NOT be rejected by this agent. Wire a periodic CRL pull
	// into a VerifyPeerCertificate hook to close this if/when it matters.
	return &tls.Config{
		GetClientCertificate: store.GetClientCertificate,
		RootCAs:              caPool,
		MinVersion:           tls.VersionTLS13,
		ServerName:           serverName,
	}, nil
}

// hostWithoutPort strips a trailing :port from a host:port pair so it can be
// used as a TLS ServerName (which must be a bare host / SAN, never host:port).
func hostWithoutPort(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// grpcTransport is the production transport. It dials the console over
// HTTP/2 + mTLS and proxies messages on a bidirectional stream.
type grpcTransport struct {
	cfg          *config.Config
	tlsCfg       *tls.Config
	store        *CertStore
	agentVersion string

	mu     sync.Mutex
	conn   *grpc.ClientConn
	stream pb.AgentService_ConnectClient
	closed bool

	// sendMu serializes every stream.Send across the dispatch worker pool,
	// the heartbeat loop, and ack/replies. A1: gRPC client streams are NOT
	// safe for concurrent SendMsg — concurrent sends corrupt HTTP/2 framing
	// and can panic. The mutex is held ACROSS the Send call (not just while
	// reading g.stream) so Ack/Send/SendHeartbeat/Hello are mutually
	// exclusive on the wire. Recv is independent (gRPC allows one concurrent
	// reader + one writer), so it uses g.mu only to read the stream pointer.
	sendMu sync.Mutex
}

// sendLocked serializes a single frame onto the stream. The caller must hold
// nothing; sendLocked acquires sendMu for the duration of the Send so writes
// never interleave. It re-reads g.stream under g.mu to observe rotations/close.
func (g *grpcTransport) sendFrame(msg *pb.AgentMessage) error {
	g.sendMu.Lock()
	defer g.sendMu.Unlock()
	g.mu.Lock()
	stream := g.stream
	g.mu.Unlock()
	if stream == nil {
		return errors.New("not connected")
	}
	return stream.Send(msg)
}

// Hello dials the console, opens the bidi stream, and sends the initial
// Hello frame. The console's AcceptedHello is received as the first inbound
// message and consumed by the manager (handler ignores it).
func (g *grpcTransport) Hello(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return errors.New("transport closed")
	}
	addr, err := dialAddress(g.cfg.Console.URL)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(g.tlsCfg)))
	if err != nil {
		return fmt.Errorf("grpc dial: %w", err)
	}
	g.conn = conn
	client := pb.NewAgentServiceClient(conn)
	stream, err := client.Connect(ctx)
	if err != nil {
		_ = conn.Close()
		g.conn = nil
		return fmt.Errorf("open stream: %w", err)
	}
	g.stream = stream

	hostname, _ := os.Hostname()
	if err := stream.Send(&pb.AgentMessage{
		Payload: &pb.AgentMessage_Hello{Hello: &pb.Hello{
			Hostname:     hostname,
			AgentVersion: g.agentVersion,
		}},
	}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	// Drain AcceptedHello (or other initial frame) so subsequent Recv calls
	// pick up real commands.
	if _, err := stream.Recv(); err != nil {
		return fmt.Errorf("recv accepted-hello: %w", err)
	}
	return nil
}

func (g *grpcTransport) SendHeartbeat(ctx context.Context, snap HealthSnapshot) error {
	if snap.Status == "" {
		snap.Status = "healthy"
	}
	return g.sendFrame(&pb.AgentMessage{
		Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.Heartbeat{
			Status:                    snap.Status,
			Role:                      snap.Role,
			CurrentLsn:                snap.LSN,
			LastArchivedWalAgeSeconds: snap.WALAge,
		}},
	})
}

// Send is the catch-all path used by handler-side code that wants to push a
// typed message back to the console (e.g. BackupCompleted). The wire layer
// expects a JSON-encoded body that we wrap in the right oneof variant.
func (g *grpcTransport) Send(ctx context.Context, kind string, payload []byte) error {
	msg, err := agentMessageFor(kind, payload)
	if err != nil {
		return err
	}
	return g.sendFrame(msg)
}

// Recv reads the next ConsoleMessage off the wire and projects it onto the
// agent's local Command shape (kind + JSON payload).
func (g *grpcTransport) Recv(ctx context.Context) (Command, error) {
	g.mu.Lock()
	stream := g.stream
	g.mu.Unlock()
	if stream == nil {
		return Command{}, errors.New("not connected")
	}
	// A3: loop over skippable/unknown frames instead of recursing. The previous
	// `return g.Recv(ctx)` grew the stack one frame per skipped message, so a
	// console (or MITM) streaming many skippable frames (e.g. repeated
	// AcceptedHello) could crash the agent — a remote-driven DoS.
	for {
		msg, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return Command{}, errClosedByConsole
			}
			return Command{}, err
		}
		cmd, err := commandFromConsoleMessage(msg)
		if err != nil {
			// Unknown/skippable kind: drop it and read the next frame. The
			// console only ever sees an ack for known kinds, so a silent skip
			// here is intentional.
			continue
		}
		return cmd, nil
	}
}

func (g *grpcTransport) Ack(ctx context.Context, commandID, status, errMsg string) error {
	err := g.sendFrame(&pb.AgentMessage{
		Payload: &pb.AgentMessage_Ack{Ack: &pb.AckCommand{
			CommandId: commandID, Status: status, Error: errMsg,
		}},
	})
	// Ack on a torn-down stream is a no-op (the console re-issues the command
	// on reconnect, the replay path re-acks). Preserve the prior contract that
	// a missing stream is not an error for Ack specifically.
	if err != nil && err.Error() == "not connected" {
		return nil
	}
	return err
}

// CertExpiresInSeconds reads the leaf NotAfter from the live CertStore so
// the metric tracks the cert that *will* be presented on the next handshake,
// not the one that was loaded at process start.
func (g *grpcTransport) CertExpiresInSeconds() float64 {
	if g.store == nil {
		return 0
	}
	leaf := g.store.Current()
	if leaf == nil {
		return 0
	}
	return time.Until(leaf.NotAfter).Seconds()
}

func (g *grpcTransport) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	g.closed = true
	if g.stream != nil {
		_ = g.stream.CloseSend()
	}
	if g.conn != nil {
		_ = g.conn.Close()
		g.conn = nil
	}
	return nil
}

// dialAddress strips the scheme from a `https://host:port` form so grpc.NewClient
// gets a host:port pair (the scheme is implied by the credentials).
func dialAddress(consoleURL string) (string, error) {
	if !strings.Contains(consoleURL, "://") {
		return consoleURL, nil
	}
	u, err := url.Parse(consoleURL)
	if err != nil {
		return "", fmt.Errorf("parse console URL: %w", err)
	}
	return u.Host, nil
}

// jsonMapOrNil decodes an opaque JSON-bytes proto field into a map for
// re-embedding in a handler payload. Empty/invalid blobs become nil, which
// the handlers treat as "section not supplied".
func jsonMapOrNil(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// commandFromConsoleMessage maps a wire frame to the agent's Command shape.
// Unknown kinds return an error; the caller skips them.
func commandFromConsoleMessage(msg *pb.ConsoleMessage) (Command, error) {
	cmd := Command{ID: msg.GetCommandId()}
	switch p := msg.GetPayload().(type) {
	case *pb.ConsoleMessage_AcceptedHello:
		// Ignored — Hello() drains this synchronously, but harmless if it
		// arrives later (e.g. reconnect).
		return Command{}, errors.New("skip accepted-hello")
	case *pb.ConsoleMessage_CertRotate:
		// Empty body today (the proto reserves this oneof for the future
		// CSR-based flow). Routed as an empty-payload `cert-rotate`
		// command: the handler treats that as "your on-disk cert may have
		// changed, reload the in-memory one". Combined with the fsnotify
		// watcher this gives both push (console-signalled) and pull
		// (filesystem-driven) rotation paths a single point of effect.
		cmd.Kind = "cert-rotate"
		cmd.Payload = json.RawMessage(`{}`)
		return cmd, nil
	case *pb.ConsoleMessage_Backup:
		cmd.Kind = "backup"
		body, _ := json.Marshal(map[string]any{
			"run_id":   p.Backup.GetRunId(),
			"type":     p.Backup.GetType(),
			"walg_env": walgEnvFromOpts(p.Backup.GetWalgOptionsJson()),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_ConfigSnapshotRequest:
		// Translates to the snapshot-request handler the advisor
		// registered at startup; payload only carries the `force` flag.
		cmd.Kind = "config-snapshot-request"
		body, _ := json.Marshal(map[string]any{
			"force": p.ConfigSnapshotRequest.GetForce(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_Discovery:
		cmd.Kind = "discovery-request"
		body, _ := json.Marshal(map[string]any{
			"force": p.Discovery.GetForce(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_ConfigDryRun:
		cmd.Kind = "config-dry-run"
		body, _ := json.Marshal(map[string]any{
			"dry_run_id": p.ConfigDryRun.GetDryRunId(),
			"walg":       jsonMapOrNil(p.ConfigDryRun.GetWalgJson()),
			"postgres":   jsonMapOrNil(p.ConfigDryRun.GetPostgresJson()),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_ConfigApply:
		cmd.Kind = "config-apply"
		body, _ := json.Marshal(map[string]any{
			"dry_run_id":          p.ConfigApply.GetDryRunId(),
			"idempotency_key":     p.ConfigApply.GetIdempotencyKey(),
			"restart_pg":          p.ConfigApply.GetRestartPg(),
			"expected_hash_after": p.ConfigApply.GetExpectedHashAfter(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_ConfigRollback:
		cmd.Kind = "config-rollback"
		body, _ := json.Marshal(map[string]any{
			"to_snapshot_id": p.ConfigRollback.GetToSnapshotId(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_ConfigEnforce:
		cmd.Kind = "config-enforce"
		body, _ := json.Marshal(map[string]any{
			"expected_hash":   p.ConfigEnforce.GetExpectedHash(),
			"idempotency_key": p.ConfigEnforce.GetIdempotencyKey(),
			"restart_pg":      p.ConfigEnforce.GetRestartPg(),
			"walg":            jsonMapOrNil(p.ConfigEnforce.GetWalgJson()),
			"postgres":        jsonMapOrNil(p.ConfigEnforce.GetPostgresJson()),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_PolicyApply:
		cmd.Kind = "policy-apply"
		// Decode the proto's walg_env_json blob (an opaque bytes field on
		// the wire) into the JSON map the agent's HandlePolicy expects
		// under `walg_env`. An empty/missing blob produces nil, which the
		// handler treats as "no wal-g env override" — the scheduler will
		// fall back to whatever's in /etc/pgbelaycrew/walg.json on disk.
		var walgEnv map[string]string
		if raw := p.PolicyApply.GetWalgEnvJson(); len(raw) > 0 {
			_ = json.Unmarshal(raw, &walgEnv)
		}
		body, _ := json.Marshal(map[string]any{
			"full_schedule":       p.PolicyApply.GetFullSchedule(),
			"delta_schedule":      p.PolicyApply.GetDeltaSchedule(),
			"retention_days":      p.PolicyApply.GetRetentionDays(),
			"retention_min_fulls": p.PolicyApply.GetRetentionMinFulls(),
			"walg_env":            walgEnv,
			"walg_file":           p.PolicyApply.GetWalgFile(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_Restore:
		cmd.Kind = "restore"
		// Forward upgrade-test fields as well so the agent's HandleRestore
		// can branch into the dump-and-load pipeline. Older consoles that
		// don't set these fields produce zero values, which the agent
		// treats as "same-version sandbox" — bug-for-bug compatible.
		assertions := make([]map[string]any, 0)
		for _, a := range p.Restore.GetUpgradeAssertions() {
			assertions = append(assertions, map[string]any{
				"name":     a.GetName(),
				"sql":      a.GetSql(),
				"expected": a.GetExpected(),
				"severity": a.GetSeverity(),
			})
		}
		body, _ := json.Marshal(map[string]any{
			"run_id":             p.Restore.GetRunId(),
			"intent":             p.Restore.GetIntent(),
			"cluster_mode":       p.Restore.GetClusterMode(),
			"target":             p.Restore.GetTarget(),
			"target_type":        p.Restore.GetTargetType(),
			"sandbox_driver":     p.Restore.GetSandboxDriver(),
			"recovered_tables":   p.Restore.GetRecoveredTables(),
			"destroy_existing":   p.Restore.GetDestroyExisting(),
			"target_pg_version":  p.Restore.GetTargetPgVersion(),
			"upgrade_method":     p.Restore.GetUpgradeMethod(),
			"is_upgrade_test":    p.Restore.GetIsUpgradeTest(),
			"upgrade_assertions": assertions,
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_VerifyL1:
		// L1 integrity verification: routed to the verifier's HandleL1
		// (wal-g wal-verify integrity on host). The generic command ack
		// reports the outcome back to the console.
		cmd.Kind = "verify-l1"
		body, _ := json.Marshal(map[string]any{
			"run_id":    p.VerifyL1.GetRunId(),
			"backup_id": p.VerifyL1.GetBackupId(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_RestoreAbort:
		cmd.Kind = "restore-abort"
		body, _ := json.Marshal(map[string]any{
			"run_id": p.RestoreAbort.GetRunId(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_CaTrustUpdate:
		cmd.Kind = "ca-trust-update"
		body, _ := json.Marshal(map[string]any{
			"ca_pem":      p.CaTrustUpdate.GetCaPem(),
			"fingerprint": p.CaTrustUpdate.GetFingerprint(),
		})
		cmd.Payload = body
		return cmd, nil
	case *pb.ConsoleMessage_AgentConfigApply:
		cmd.Kind = "agent-config-apply"
		body, _ := json.Marshal(map[string]any{
			"toml": p.AgentConfigApply.GetToml(),
		})
		cmd.Payload = body
		return cmd, nil
	default:
		return Command{}, fmt.Errorf("unsupported console message kind: %T", p)
	}
}

// agentMessageFor wraps a JSON payload in the matching protobuf oneof variant
// for a given handler-emitted kind. Today only backup completion is wired;
// extend this switch as more agent-side notifications land.
func agentMessageFor(kind string, payload []byte) (*pb.AgentMessage, error) {
	// A7: decode with protojson, not encoding/json. The payloads are protobuf
	// messages; encoding/json silently drops oneof variants, enum names, and
	// proto-renamed (json_name) fields, so an agent notification could ship
	// with missing fields and no error. protojson honours the proto schema.
	// DiscardUnknown keeps us forgiving toward producers that add fields ahead
	// of a proto bump (matching the prior encoding/json leniency).
	switch kind {
	case "backup.completed":
		var bc pb.BackupCompleted
		if err := unmarshalProto(payload, &bc); err != nil {
			return nil, fmt.Errorf("decode backup.completed: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_BackupCompleted{BackupCompleted: &bc}}, nil
	case "backup.failed":
		var bf pb.BackupFailed
		if err := unmarshalProto(payload, &bf); err != nil {
			return nil, fmt.Errorf("decode backup.failed: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_BackupFailed{BackupFailed: &bf}}, nil
	case "backup.progress":
		var bp pb.BackupProgress
		if err := unmarshalProto(payload, &bp); err != nil {
			return nil, fmt.Errorf("decode backup.progress: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_BackupProgress{BackupProgress: &bp}}, nil
	case "discovery.report":
		var d pb.DiscoveryReport
		if err := unmarshalProto(payload, &d); err != nil {
			return nil, fmt.Errorf("decode discovery.report: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_Discovery{Discovery: &d}}, nil
	case "role.changed":
		var rc pb.RoleChanged
		if err := unmarshalProto(payload, &rc); err != nil {
			return nil, fmt.Errorf("decode role.changed: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_RoleChanged{RoleChanged: &rc}}, nil
	case "config.snapshot":
		var cs pb.ConfigSnapshot
		if err := unmarshalProto(payload, &cs); err != nil {
			return nil, fmt.Errorf("decode config.snapshot: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_ConfigSnapshot{ConfigSnapshot: &cs}}, nil
	case "restore.progress":
		var rp pb.RestoreProgress
		if err := unmarshalProto(payload, &rp); err != nil {
			return nil, fmt.Errorf("decode restore.progress: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_RestoreProgress{RestoreProgress: &rp}}, nil
	case "restore.completed":
		var rc pb.RestoreCompleted
		if err := unmarshalProto(payload, &rc); err != nil {
			return nil, fmt.Errorf("decode restore.completed: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_RestoreCompleted{RestoreCompleted: &rc}}, nil
	case "restore.failed":
		var rf pb.RestoreFailed
		if err := unmarshalProto(payload, &rf); err != nil {
			return nil, fmt.Errorf("decode restore.failed: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_RestoreFailed{RestoreFailed: &rf}}, nil
	case "ca.trust.ack":
		// Confirms an inbound CATrustUpdate has been written to disk and
		// will be picked up on the next dial. The fingerprint field is
		// the SPKI hash of the new CA cert; the console matches that
		// against the rotation's to_ca_id.
		var ack pb.CATrustAck
		if err := unmarshalProto(payload, &ack); err != nil {
			return nil, fmt.Errorf("decode ca.trust.ack: %w", err)
		}
		return &pb.AgentMessage{Payload: &pb.AgentMessage_CaTrustAck{CaTrustAck: &ack}}, nil
	default:
		return nil, fmt.Errorf("unsupported send kind: %s", kind)
	}
}

// unmarshalProto decodes a JSON payload into a protobuf message using
// protojson, tolerating unknown fields so the agent stays forward-compatible
// with producers running ahead of a proto bump.
func unmarshalProto(payload []byte, m proto.Message) error {
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(payload, m)
}

func walgEnvFromOpts(b []byte) map[string]string {
	if len(b) == 0 {
		return nil
	}
	var m map[string]string
	_ = json.Unmarshal(b, &m)
	return m
}
