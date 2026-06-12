// SPDX-License-Identifier: AGPL-3.0-or-later
// Package grpcsrv implements the AgentService gRPC server that the agent's
// runtime control plane connects to. The server bridges:
//
//   - inbound `AgentMessage` frames (Hello, Heartbeat, Ack, Backup*) from
//     each connected agent to the in-process Dispatcher / Bus / DB,
//
//   - outbound `ConsoleMessage` frames pulled from the Dispatcher's per-agent
//     queue (queued backup runs, config applies, restore commands, …).
//
// Authentication is mTLS: the server presents a cert minted on the fly
// from the internal CA (see internal/auth/pki) and requires the client
// to present a cert signed by that same CA. The agent's identity is
// the SHA-256 fingerprint of its leaf cert, looked up against
// `agent_certificates`.
package grpcsrv

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/auth/pki"
	pgbcadvisor "github.com/pgbelaycrew/console/internal/configadvisor"
	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/events"
	pgbcrestores "github.com/pgbelaycrew/console/internal/restores"
	pb "github.com/pgbelaycrew/console/proto/pgbelaycrewv1"
)

// ptrOrNil returns &s when s is non-empty, otherwise nil. Used by the
// upgrade-assertion relay where the underlying schema columns are
// nullable text and "no value" should land as NULL rather than "".
func ptrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type Deps struct {
	Pool       *pgxpool.Pool
	Agents     *pgbcagents.Store
	Dispatcher *pgbcagents.Dispatcher
	// Holder gives the connect handler access to the *active* CA at
	// dispatch time rather than freezing the pointer at construction
	// time — important because a CA rollover swaps the active row
	// mid-process and the gRPC server has to start signing new agent
	// leaves under the new CA the moment the rotation flips.
	Holder *pki.Holder
	// Rotator threads the rotation engine in so the gRPC server can
	// MarkPropagated / MarkLeafReissued from inside the agent message
	// handlers. nil while the system is sealed; the OnUnseal hook
	// fills it in.
	Rotator *pki.Rotator
	// Advisor is used to ingest ConfigSnapshot frames and run drift
	// detection against the cluster's active configuration baseline.
	Advisor *pgbcadvisor.Store
	// Restores ingests RestoreProgress / RestoreCompleted / RestoreFailed
	// frames pushed by the agent during agent-driven real-restore runs.
	Restores *pgbcrestores.Store
	Bus      *events.Memory
	Logger   *slog.Logger
}

// activeCA returns the currently signing CA. Replaces the previous
// frozen `s.d.CA` field, which captured whatever CA was active at
// process start. Callers must tolerate a nil return — the system can
// be transiently sealed even after a successful boot (manual /seal).
func (s *Server) activeCA() *pki.CA {
	if s.d.Holder == nil {
		return nil
	}
	return s.d.Holder.Get()
}

type Server struct {
	pb.UnimplementedAgentServiceServer
	d Deps
}

// PullCRL serves the current X.509 v2 CRL over the agent's mTLS
// stream. The CRL is also exposed publicly at /pki/crl.pem on the
// console; the gRPC variant exists for two reasons:
//
//  1. Agents already authenticate over mTLS — using the same channel
//     avoids a second port (SNI fan-out, firewall rule) and avoids
//     a second auth surface (CRL polling over HTTPS would need its
//     own client cert handling).
//
//  2. The mid-stream revocation watchdog (see Connect) closes the
//     stream when an agent's own cert is revoked, but agents also
//     maintain their own list of revoked peers (other agents in
//     multi-cluster topologies). Pulling the CRL through the
//     authenticated stream means the agent always sees the same
//     cutoff the console enforces — no time-of-check / time-of-use
//     gap from a stale public CRL cache.
//
// next_update_unix is the same NextUpdate the X.509 CRL header
// carries (5 minutes ahead), surfaced separately so the agent can
// schedule its next pull without re-parsing the PEM.
func (s *Server) PullCRL(ctx context.Context, _ *pb.CRLRequest) (*pb.CRLResponse, error) {
	ca := s.activeCA()
	if ca == nil {
		return nil, errors.New("no active CA — system is sealed")
	}
	pemBytes, err := ca.CRL(ctx)
	if err != nil {
		return nil, fmt.Errorf("render crl: %w", err)
	}
	return &pb.CRLResponse{
		CrlPem:         pemBytes,
		NextUpdateUnix: time.Now().Add(5 * time.Minute).Unix(),
	}, nil
}

// rotationLeadTime is the fixed advance window we recommend to agents:
// 30 days for a 90-day cert puts the rotation point at exactly 2/3 of
// lifetime, in line with the rest of the system.
const rotationLeadTime = 30 * 24 * time.Hour

// handshakeRevocationTTL bounds how long a per-handshake revocation result
// is cached. The TLS VerifyConnection callback fires on EVERY handshake; a
// fleet-wide CA rotation or a reconnect storm would otherwise spawn N
// concurrent 5s pool-holding SELECTs and self-inflict pool exhaustion (I6).
// A short TTL keeps correctness — a revocation still takes effect within
// the window, and the mid-stream revocation watchdog (60s) is the backstop
// for already-established streams.
const handshakeRevocationTTL = 30 * time.Second

// handshakeRevCache memoizes recent fingerprint→validity decisions for the
// TLS handshake check. It is process-global (the handshake callback in
// Listen is not bound to a Server) and self-trimming under contention.
type handshakeRevCache struct {
	mu      sync.Mutex
	entries map[string]handshakeRevEntry
}

type handshakeRevEntry struct {
	valid     bool
	checkedAt time.Time
}

var revCache = &handshakeRevCache{entries: make(map[string]handshakeRevEntry)}

// get returns (valid, ok) where ok is false when there is no fresh entry and
// the caller must consult the DB. Expired entries are treated as misses.
func (c *handshakeRevCache) get(fp string, now time.Time) (valid, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.entries[fp]
	if !found || now.Sub(e.checkedAt) >= handshakeRevocationTTL {
		return false, false
	}
	return e.valid, true
}

// put records a fresh decision and opportunistically evicts stale entries so
// the map stays bounded by the count of *recently active* fingerprints.
func (c *handshakeRevCache) put(fp string, valid bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[fp] = handshakeRevEntry{valid: valid, checkedAt: now}
	if len(c.entries) > 256 {
		for k, e := range c.entries {
			if now.Sub(e.checkedAt) >= handshakeRevocationTTL {
				delete(c.entries, k)
			}
		}
	}
}

func New(d Deps) *Server {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &Server{d: d}
}

// CertReloader exposes the live server cert store so the console main can
// drive a periodic renewal loop. Callers should treat this as opaque:
// just hand it to RunRenewalLoop alongside the CA and logger. The CA
// argument is typed to the package-private issuer interface — *pki.CA
// satisfies it implicitly.
type CertReloader interface {
	RunRenewalLoop(ctx context.Context, ca serverCertIssuer, logger *slog.Logger)
}

// Listen binds a TLS-enabled gRPC server with mTLS client-cert verification.
//
// The serving cert and client trust roots both come from the internal
// pgBelayCrew CA so agents (which trust the CA from their enrollment) can
// verify the console without extra material.
//
// The cert is held behind an atomic.Pointer and resolved per-handshake via
// tls.Config.GetCertificate, so the returned CertReloader can swap it in
// at any time without disturbing in-flight streams. New connections pick
// up the new cert on their next handshake; existing streams keep theirs.
//
// The ClientCAs pool is recomputed per-handshake from the holder so a CA
// rollover (which adds a `pending` row to the trust pool, then later
// flips active/retiring) takes effect on the very next handshake without
// a listener restart. New connections see the union of every CA whose
// status places it in the trust pool; in-flight streams kept their own
// negotiated chain.
func Listen(addr string, holder *pki.Holder, dnsNames []string) (net.Listener, *grpc.Server, CertReloader, error) {
	if holder == nil {
		return nil, nil, nil, errors.New("nil CA holder")
	}
	active := holder.Get()
	if active == nil {
		return nil, nil, nil, errors.New("no active CA loaded")
	}
	store, err := newServerCertStore(active, dnsNames)
	if err != nil {
		return nil, nil, nil, err
	}
	tlsCfg := &tls.Config{
		GetCertificate: store.GetCertificate,
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		// GetConfigForClient is called once per handshake; the returned
		// *tls.Config is a shallow clone with ClientCAs set to the live
		// holder pool. The original tlsCfg's GetCertificate callback
		// stays attached so the cert renewal loop continues to work.
		GetConfigForClient: func(_ *tls.ClientHelloInfo) (*tls.Config, error) {
			pool := holder.BuildClientCAPool()
			if pool == nil {
				return nil, errors.New("no trusted CAs in pool — refuse handshake")
			}
			cfg := &tls.Config{
				GetCertificate: store.GetCertificate,
				MinVersion:     tls.VersionTLS13,
				ClientCAs:      pool,
				ClientAuth:     tls.RequireAndVerifyClientCert,
				// auth S7: reject a revoked-but-unexpired agent cert at the
				// TLS handshake, not just via the post-connect revocation
				// watchdog. IsAgentFingerprintValid consults
				// agent_certificates (revoked_at), so a revoked agent can no
				// longer even establish the stream.
				VerifyConnection: func(cs tls.ConnectionState) error {
					if len(cs.PeerCertificates) == 0 {
						return errors.New("no peer certificate")
					}
					sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
					fp := hex.EncodeToString(sum[:])
					// Short-TTL cache: under a reconnect storm / fleet CA
					// rotation, every handshake would otherwise open a fresh
					// 5s DB query and exhaust the pool (I6). A cached "valid"
					// fast-paths; a cached "revoked" rejects immediately.
					now := time.Now()
					if valid, ok := revCache.get(fp, now); ok {
						if !valid {
							return errors.New("agent cert rejected at handshake: revoked or unknown")
						}
						return nil
					}
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					ca := holder.Get()
					if ca == nil {
						return errors.New("no active CA")
					}
					if _, err := ca.IsAgentFingerprintValid(ctx, fp); err != nil {
						// Only cache a definitive revoked/unknown decision, not
						// a transient DB/timeout error — those must re-check.
						if ctx.Err() == nil {
							revCache.put(fp, false, now)
						}
						return fmt.Errorf("agent cert rejected at handshake: %w", err)
					}
					revCache.put(fp, true, now)
					return nil
				},
			}
			return cfg, nil
		},
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("listen: %w", err)
	}
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		// Bound resource use per connection/stream so a single (even
		// authenticated) agent can't exhaust the server (grpc S3):
		grpc.MaxRecvMsgSize(8<<20), // 8 MiB — agent frames are small
		grpc.MaxConcurrentStreams(64),
		// Enforce a keepalive floor so abusive clients can't ping-flood,
		// and reap idle/half-open connections.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             30 * time.Second,
			PermitWithoutStream: false,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: 10 * time.Minute,
			Time:              2 * time.Minute,
			Timeout:           20 * time.Second,
		}),
	)
	return lis, srv, store, nil
}

// logAgentEvent persists a control-plane lifecycle event into event_log
// (persistent=true, so PGBC_EVENT_LOG_RETENTION_DAYS governs its lifetime)
// and fans it out on the SSE bus for live tails. Best-effort: a failed
// insert is logged, never breaks the stream. Heartbeats and per-frame
// traffic are deliberately NOT logged — only lifecycle transitions and
// command outcomes, so the table stays readable.
func (s *Server) logAgentEvent(ctx context.Context, clusterID uuid.UUID, typ string, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	body, _ := json.Marshal(payload)
	var cid any
	if clusterID != uuid.Nil {
		cid = clusterID
	}
	if _, err := s.d.Pool.Exec(ctx,
		`INSERT INTO event_log (type, cluster_id, payload, persistent) VALUES ($1, $2, $3, true)`,
		typ, cid, body,
	); err != nil {
		s.d.Logger.Warn("agent event log insert", "type", typ, "err", err)
	}
	if clusterID != uuid.Nil {
		s.publishCluster(typ, clusterID, payload)
	}
}

func (s *Server) Connect(stream grpc.BidiStreamingServer[pb.AgentMessage, pb.ConsoleMessage]) error {
	ctx := stream.Context()

	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("recv hello: %w", err)
	}
	hello := first.GetHello()
	if hello == nil {
		return errors.New("first message must be Hello")
	}

	ca := s.activeCA()
	if ca == nil {
		return errors.New("no active CA — system is sealed")
	}
	fingerprint, err := peerCertFingerprint(ctx)
	if err != nil {
		return fmt.Errorf("peer cert: %w", err)
	}
	agentID, err := ca.IsAgentFingerprintValid(ctx, fingerprint)
	if err != nil {
		s.logAgentEvent(ctx, uuid.Nil, "agent.grpc.auth_failed", map[string]any{
			"fingerprint": fingerprint,
			"hostname":    hello.GetHostname(),
			"error":       err.Error(),
		})
		return fmt.Errorf("agent not enrolled: %w", err)
	}

	// Compute the recommended rotation timestamp from the cert's expiry:
	// we want agents to rotate ~30 days before NotAfter, which for the
	// fleet's 90-day lifetime is the standard 2/3-of-lifetime mark. If
	// the lookup fails the field stays zero and the agent skips the
	// nudge — never break a connect because of a soft-recommendation.
	var recommendAtUnix int64
	if exp, perr := ca.CertExpiresAt(ctx, fingerprint); perr == nil && !exp.IsZero() {
		recommendAtUnix = exp.Add(-rotationLeadTime).Unix()
	}
	if err := stream.Send(&pb.ConsoleMessage{
		Payload: &pb.ConsoleMessage_AcceptedHello{
			AcceptedHello: &pb.AcceptedHello{
				AgentId:                     agentID.String(),
				CertRotateRecommendedAtUnix: recommendAtUnix,
			},
		},
	}); err != nil {
		return err
	}
	_ = s.d.Agents.SetStatus(ctx, agentID, "online")
	_ = s.d.Agents.SetVersion(ctx, agentID, hello.GetAgentVersion())
	s.d.Logger.Info("agent connected", "agent_id", agentID, "hostname", hello.GetHostname(), "version", hello.GetAgentVersion())

	// Resolve the agent's owning cluster once at stream start. Every
	// backup/restore state mutation the agent reports is then constrained
	// to runs belonging to this cluster (AND cluster_id = $N). Without this
	// a single compromised/enrolled agent could forge backup/restore state
	// for ANY cluster by sending an arbitrary run_id (C8).
	connAgent, err := s.d.Agents.Get(ctx, agentID)
	if err != nil {
		return fmt.Errorf("resolve agent cluster: %w", err)
	}
	agentClusterID := connAgent.ClusterID

	s.logAgentEvent(ctx, agentClusterID, "agent.grpc.connected", map[string]any{
		"agent_id": agentID.String(),
		"hostname": hello.GetHostname(),
		"version":  hello.GetAgentVersion(),
	})

	// Nudge the agent to rotate if its current cert is past 2/3 of its
	// 90-day lifetime. Sending the command on connect (rather than on a
	// background tick) keeps the nudge close to a fresh handshake — the
	// agent is most able to rotate when it just opened a connection. The
	// server-side RotateCertificate handler is rate-limited per-fingerprint
	// so a flapping agent can't trigger sign storms.
	if recommendAtUnix > 0 && time.Now().Unix() >= recommendAtUnix {
		_ = stream.Send(&pb.ConsoleMessage{
			CommandId: uuid.NewString(),
			Payload:   &pb.ConsoleMessage_CertRotate{CertRotate: &pb.CertRotateCommand{}},
		})
		s.d.Logger.Info("rotation nudge sent",
			"agent_id", agentID, "recommend_at", time.Unix(recommendAtUnix, 0))
	}
	disconnectReason := "stream closed"
	defer func() {
		_ = s.d.Agents.SetStatus(context.Background(), agentID, "offline")
		s.d.Logger.Info("agent disconnected", "agent_id", agentID, "reason", disconnectReason)
		s.logAgentEvent(context.Background(), agentClusterID, "agent.grpc.disconnected", map[string]any{
			"agent_id": agentID.String(),
			"hostname": hello.GetHostname(),
			"reason":   disconnectReason,
		})
	}()

	cmdCh, cancel := s.d.Dispatcher.Subscribe(agentID)
	defer cancel()

	var sendMu sync.Mutex
	send := func(m *pb.ConsoleMessage) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(m)
	}

	// Replay any commands queued for this agent while it was disconnected.
	if pending, err := s.d.Dispatcher.Pending(ctx, agentID); err == nil {
		for _, cmd := range pending {
			cmd.AgentID = agentID
			msg, terr := commandToConsoleMessage(cmd)
			if terr != nil {
				continue
			}
			if err := send(msg); err != nil {
				return err
			}
			_ = s.d.Dispatcher.MarkSent(ctx, cmd.ID)
		}
	}

	go func() {
		for cmd := range cmdCh {
			msg, err := commandToConsoleMessage(cmd)
			if err != nil {
				s.d.Logger.Warn("translate command", "kind", cmd.Kind, "err", err)
				continue
			}
			if err := send(msg); err != nil {
				s.d.Logger.Warn("stream send", "err", err)
				s.logAgentEvent(context.Background(), agentClusterID, "agent.grpc.send_failed", map[string]any{
					"agent_id":   agentID.String(),
					"command_id": cmd.ID.String(),
					"kind":       cmd.Kind,
					"error":      err.Error(),
				})
				return
			}
			_ = s.d.Dispatcher.MarkSent(ctx, cmd.ID)
			s.logAgentEvent(ctx, agentClusterID, "agent.grpc.command_sent", map[string]any{
				"agent_id":   agentID.String(),
				"command_id": cmd.ID.String(),
				"kind":       cmd.Kind,
			})
		}
	}()

	// Per-agent rate limit. 50 msgs/sec sustained, 100 burst is generous
	// for a healthy agent (heartbeat every 5s, plus progress frames during
	// large backups/restores) and drops nothing at steady state — but
	// shuts down a flooding agent before it can saturate the goroutine
	// pool or the audit/event bus.
	limiter := rate.NewLimiter(rate.Limit(50), 100)

	// Mid-stream revocation watchdog. The TLS handshake's cert chain
	// check happens once, at connection time. After that the stream
	// stays open until natural disconnect — which means a cert that's
	// revoked at 12:00 still ferries data until the agent reconnects
	// (potentially hours later for a long-lived backup stream).
	//
	// We close that gap by re-validating the peer's fingerprint
	// against agent_certificates every minute. On revocation we
	// signal the read loop and return — gRPC closes the stream.
	revokedCh := make(chan struct{}, 1)
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	go s.watchRevocation(streamCtx, agentID, fingerprint, revokedCh)

	// Run Recv in a goroutine so the main loop can select on it
	// alongside the revocation channel and ctx.Done(). Recv blocks
	// otherwise and would mask both signals until the next message.
	recvCh := make(chan *pb.AgentMessage)
	recvErrCh := make(chan error, 1)
	go func() {
		defer close(recvCh)
		for {
			m, err := stream.Recv()
			if err != nil {
				recvErrCh <- err
				return
			}
			select {
			case recvCh <- m:
			case <-streamCtx.Done():
				return
			}
		}
	}()

	for {
		select {
		case <-streamCtx.Done():
			disconnectReason = "context done: " + streamCtx.Err().Error()
			return streamCtx.Err()
		case <-revokedCh:
			s.d.Logger.Warn("agent cert revoked mid-stream — closing connection",
				"agent_id", agentID, "fingerprint", fingerprint)
			disconnectReason = "certificate revoked mid-stream"
			return errors.New("agent cert revoked")
		case err := <-recvErrCh:
			if errors.Is(err, io.EOF) {
				return nil
			}
			disconnectReason = "recv error: " + err.Error()
			return err
		case msg, ok := <-recvCh:
			if !ok {
				return nil
			}
			if !limiter.Allow() {
				s.d.Logger.Warn("agent rate limit tripped — dropping connection",
					"agent_id", agentID)
				disconnectReason = "rate limit exceeded"
				return errors.New("rate limit exceeded")
			}
			s.handleAgentMessage(streamCtx, agentID, agentClusterID, msg)
		}
	}
}

// revocationCheckInterval is how often the watchdog re-validates the
// peer's fingerprint against agent_certificates. 60s closes the
// "agent revoked but still streaming" gap to at most one minute,
// without hammering the DB on healthy fleets — at 50 clusters × 3
// agents = 150 connections that's 150 SELECTs per minute on a
// fingerprint-indexed table. Negligible.
const revocationCheckInterval = 60 * time.Second

// watchRevocation polls IsAgentFingerprintValid every
// revocationCheckInterval and writes to revokedCh on the first
// failure. Stops when ctx is cancelled (i.e. the stream returned).
//
// We treat *any* lookup error as revoked: a missing row, a "revoked"
// status, or a transient DB error. Fail-closed is the right posture
// for a security-relevant check, and the watchdog re-fires on the
// next handshake anyway (the agent will reconnect when the stream
// closes).
func (s *Server) watchRevocation(ctx context.Context, agentID uuid.UUID, fingerprint string, revokedCh chan<- struct{}) {
	t := time.NewTicker(revocationCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ca := s.activeCA()
			if ca == nil {
				// Sealed mid-stream is itself a reason to drop —
				// the system has lost its trust anchor.
				select {
				case revokedCh <- struct{}{}:
				default:
				}
				return
			}
			gotID, err := ca.IsAgentFingerprintValid(ctx, fingerprint)
			if err != nil || gotID != agentID {
				select {
				case revokedCh <- struct{}{}:
				default:
				}
				return
			}
		}
	}
}

// ownsRun reports whether the run identified by id in the given table belongs
// to clusterID. Used to reject cross-cluster state forgery from a compromised
// agent (C8): a run_id the agent reports must belong to the agent's cluster.
func (s *Server) ownsRun(ctx context.Context, table string, id, clusterID uuid.UUID) bool {
	q := "SELECT 1 FROM " + table + " WHERE id=$1 AND cluster_id=$2"
	var one int
	err := s.d.Pool.QueryRow(ctx, q, id, clusterID).Scan(&one)
	return err == nil
}

func (s *Server) handleAgentMessage(ctx context.Context, agentID, agentClusterID uuid.UUID, msg *pb.AgentMessage) {
	switch payload := msg.GetPayload().(type) {
	case *pb.AgentMessage_Heartbeat:
		_ = s.d.Agents.UpdateHeartbeat(ctx, agentID)
		// The agent now stamps its live Postgres role on every heartbeat.
		// Treat that as the source of truth: a missed RoleChanged frame
		// (e.g. the agent was offline during failover) is reconciled on
		// the next tick.
		if role := payload.Heartbeat.GetRole(); role != "" {
			s.applyRoleUpdate(ctx, agentID, role)
		}
	case *pb.AgentMessage_Discovery:
		s.handleDiscoveryReport(ctx, agentID, payload.Discovery)
	case *pb.AgentMessage_RoleChanged:
		rc := payload.RoleChanged
		s.d.Logger.Info("agent reported role transition",
			"agent_id", agentID, "from", rc.GetFrom(), "to", rc.GetTo())
		s.applyRoleUpdate(ctx, agentID, rc.GetTo())
	case *pb.AgentMessage_Ack:
		ack := payload.Ack
		ok := ack.GetStatus() == "done"
		if id, perr := uuid.Parse(ack.GetCommandId()); perr == nil {
			_ = s.d.Dispatcher.Ack(ctx, id, ok, ack.GetError())
			if !ok {
				s.logAgentEvent(ctx, agentClusterID, "agent.grpc.command_failed", map[string]any{
					"agent_id":   agentID.String(),
					"command_id": ack.GetCommandId(),
					"error":      ack.GetError(),
				})
			}
		}
	case *pb.AgentMessage_BackupProgress:
		bp := payload.BackupProgress
		runID, perr := uuid.Parse(bp.GetRunId())
		if perr != nil {
			break
		}
		// WP-E: gate on ownership like the other backup frames — an agent
		// must not emit progress for a run it doesn't own. Publish with the
		// cluster id so the SSE layer can RBAC-scope it.
		if !s.ownsRun(ctx, "backup_runs", runID, agentClusterID) {
			s.d.Logger.Warn("dropping backup-progress for foreign/unknown run",
				"agent_id", agentID, "cluster_id", agentClusterID, "run_id", runID)
			break
		}
		s.publishCluster("backup.progress", agentClusterID, map[string]any{
			"id":             bp.GetRunId(),
			"bytes_uploaded": bp.GetBytesUploaded(),
		})
	case *pb.AgentMessage_BackupCompleted:
		bc := payload.BackupCompleted
		runID, _ := uuid.Parse(bc.GetRunId())
		if !s.ownsRun(ctx, "backup_runs", runID, agentClusterID) {
			s.d.Logger.Warn("dropping backup-completed for foreign/unknown run",
				"agent_id", agentID, "cluster_id", agentClusterID, "run_id", runID)
			break
		}
		duration := bc.GetCompletedAtUnix() - bc.GetStartedAtUnix()
		// Merge defensively: an agent that couldn't determine a field sends
		// it empty/zero, and overwriting here would wipe the values the
		// backup worker probes at ack time (LSNs, size proxy). Non-empty
		// agent values are authoritative — in particular walg_backup_name,
		// which the verification pipeline feeds to `wal-g backup-fetch`.
		const upd = `
			UPDATE backup_runs SET status='success', completed_at=now(),
			       duration_seconds=$2,
			       size_bytes = CASE WHEN $3::bigint > 0 THEN $3 ELSE size_bytes END,
			       lsn_start = COALESCE(NULLIF($4, ''), lsn_start),
			       lsn_end = COALESCE(NULLIF($5, ''), lsn_end),
			       walg_backup_name = COALESCE(NULLIF($6, ''), walg_backup_name),
			       sha256 = COALESCE(NULLIF($7, ''), sha256),
			       pg_version = COALESCE(NULLIF($9, ''), pg_version)
			WHERE id=$1 AND cluster_id=$8`
		if _, err := s.d.Pool.Exec(ctx, upd, runID, duration,
			bc.GetSizeBytes(), bc.GetLsnStart(), bc.GetLsnEnd(),
			bc.GetWalgBackupName(), bc.GetSha256(), agentClusterID,
			bc.GetPgVersion()); err != nil {
			s.d.Logger.Warn("backup completed update", "run_id", runID, "err", err)
		}
		s.publishCluster("backup.completed", agentClusterID, map[string]any{"id": runID})
	case *pb.AgentMessage_BackupFailed:
		bf := payload.BackupFailed
		runID, _ := uuid.Parse(bf.GetRunId())
		if !s.ownsRun(ctx, "backup_runs", runID, agentClusterID) {
			s.d.Logger.Warn("dropping backup-failed for foreign/unknown run",
				"agent_id", agentID, "cluster_id", agentClusterID, "run_id", runID)
			break
		}
		// Persist the agent-supplied failure detail (it used to be dropped
		// here, leaving the UI with a bare "backup failed").
		detail := bf.GetMessage()
		if code := bf.GetErrorCode(); code != "" {
			detail = "[" + code + "] " + detail
		}
		if excerpt := bf.GetLogExcerpt(); excerpt != "" {
			detail += "\n" + excerpt
		}
		if _, err := s.d.Pool.Exec(ctx,
			`UPDATE backup_runs SET status='failed', completed_at=now(),
			        error_message = COALESCE(error_message, NULLIF($3, ''))
			 WHERE id=$1 AND cluster_id=$2`,
			runID, agentClusterID, detail,
		); err != nil {
			s.d.Logger.Warn("backup failed update", "run_id", runID, "err", err)
		}
		s.publishCluster("backup.failed", agentClusterID, map[string]any{
			"id": runID, "error_code": bf.GetErrorCode(), "message": bf.GetMessage(),
		})
	case *pb.AgentMessage_RestoreProgress:
		// Two flavors share this wire frame:
		//
		//   * status="log"    → per-line stream output from a long-running
		//     command (wal-g, pg_ctl) or an info-level milestone. Detail
		//     is "<level>\t<line>"; appended to restore_logs and fanned
		//     out as restore.log on the bus. Reusing this oneof variant
		//     (rather than adding a dedicated RestoreLog message) keeps
		//     the proto stable; the convention is documented at the
		//     agent's emit helper.
		//
		//   * any other status → real stage transition. Mapped onto
		//     restore_runs.stages JSON via StageUpdate, identical to the
		//     wire shape the worker emits for sandbox/drill flows.
		rp := payload.RestoreProgress
		runID, perr := uuid.Parse(rp.GetRunId())
		if perr != nil {
			break
		}
		if !s.ownsRun(ctx, "restore_runs", runID, agentClusterID) {
			s.d.Logger.Warn("dropping restore-progress for foreign/unknown run",
				"agent_id", agentID, "cluster_id", agentClusterID, "run_id", runID)
			break
		}
		if rp.GetStatus() == "log" {
			level, line := splitLogDetail(rp.GetDetail())
			seq, err := s.d.Restores.AppendLog(ctx, runID, rp.GetStage(), level, line)
			if err != nil {
				s.d.Logger.Warn("restore log append", "run_id", runID, "err", err)
				break
			}
			s.publishCluster("restore.log", agentClusterID, map[string]any{
				"id":    runID,
				"seq":   seq,
				"stage": rp.GetStage(),
				"level": level,
				"line":  line,
			})
			break
		}
		if rp.GetStatus() == "assertion" {
			// Upgrade-test assertion result emitted by the agent (or a
			// re-runner). Detail carries an optional human note; the
			// structured assertion payload comes through a side-band
			// JSON envelope which we'd want to reach via a richer
			// proto field — for now we store name + passed flag only,
			// since older agents won't emit the rich body.
			//
			// Future revisions add a dedicated proto message; until
			// then the per-line detail in restore_logs is the source of
			// truth for the actual + expected values.
			_ = s.d.Restores.RecordUpgradeAssertion(ctx, runID, domain.UpgradeAssertion{
				Name:   rp.GetStage(),
				Passed: false,
				Detail: ptrOrNil(rp.GetDetail()),
			})
			s.publishCluster("restore.assertion", agentClusterID, map[string]any{
				"id": runID, "stage": rp.GetStage(), "detail": rp.GetDetail(),
			})
			break
		}
		now := time.Now().UTC()
		u := pgbcrestores.StageUpdate{
			Name:     rp.GetStage(),
			Status:   rp.GetStatus(),
			Detail:   rp.GetDetail(),
			Progress: float64(rp.GetProgress()),
		}
		switch rp.GetStatus() {
		case "running":
			u.StartedAt = &now
		case "done", "failed":
			u.CompletedAt = &now
		}
		if err := s.d.Restores.UpdateStage(ctx, runID, u); err != nil {
			s.d.Logger.Warn("restore stage update", "run_id", runID, "stage", rp.GetStage(), "err", err)
		}
		s.publishCluster("restore.progress", agentClusterID, map[string]any{
			"id": runID, "stage": rp.GetStage(), "status": rp.GetStatus(),
		})
	case *pb.AgentMessage_RestoreCompleted:
		rc := payload.RestoreCompleted
		runID, perr := uuid.Parse(rc.GetRunId())
		if perr != nil {
			break
		}
		if !s.ownsRun(ctx, "restore_runs", runID, agentClusterID) {
			s.d.Logger.Warn("dropping restore-completed for foreign/unknown run",
				"agent_id", agentID, "cluster_id", agentClusterID, "run_id", runID)
			break
		}
		if err := s.d.Restores.MarkSuccess(ctx, runID); err != nil {
			s.d.Logger.Warn("restore mark success", "run_id", runID, "err", err)
		}
		s.publishCluster("restore.completed", agentClusterID, map[string]any{
			"id": runID, "rto_seconds": rc.GetRtoSeconds(),
		})
	case *pb.AgentMessage_RestoreFailed:
		rf := payload.RestoreFailed
		runID, perr := uuid.Parse(rf.GetRunId())
		if perr != nil {
			break
		}
		if !s.ownsRun(ctx, "restore_runs", runID, agentClusterID) {
			s.d.Logger.Warn("dropping restore-failed for foreign/unknown run",
				"agent_id", agentID, "cluster_id", agentClusterID, "run_id", runID)
			break
		}
		reason := rf.GetError()
		if rf.GetStageFailed() != "" {
			reason = rf.GetStageFailed() + ": " + reason
		}
		if err := s.d.Restores.MarkFailed(ctx, runID, reason); err != nil {
			s.d.Logger.Warn("restore mark failed", "run_id", runID, "err", err)
		}
		s.publishCluster("restore.failed", agentClusterID, map[string]any{
			"id": runID, "stage": rf.GetStageFailed(), "error": rf.GetError(),
		})
	case *pb.AgentMessage_ConfigSnapshot:
		s.handleConfigSnapshot(ctx, agentID, payload.ConfigSnapshot)
	case *pb.AgentMessage_CaTrustAck:
		s.handleCATrustAck(ctx, agentID, payload.CaTrustAck)
	}
}

// handleCATrustAck records that an agent successfully loaded the new CA
// PEM. The ack carries the SPKI fingerprint of the loaded CA; the
// console matches that against the in-flight rotation's `to_ca_id` and
// increments the propagated_agents counter, then checks whether the
// rotation can transition into 'flipped'. Errors in the ack mark the
// agent as failed — the trust-window expiry path will flag it for
// re-enrollment via the rotator's Complete handler.
func (s *Server) handleCATrustAck(ctx context.Context, agentID uuid.UUID, ack *pb.CATrustAck) {
	if s.d.Rotator == nil || ack == nil {
		return
	}
	if ack.GetError() != "" {
		s.d.Logger.Warn("CA trust ack failed",
			"agent_id", agentID, "fingerprint", ack.GetCaFingerprint(), "err", ack.GetError())
		return
	}
	rot, err := s.d.Rotator.ActiveRotation(ctx)
	if err != nil || rot == nil || rot.ToCAID == nil {
		return
	}
	// Cross-check the ack matches the in-flight rotation's target CA.
	// We compare on the SPKI hash of the cert PEM, computed at mint time
	// and stored in pki_ca.fingerprint. A mismatch means the ack belongs
	// to a different (older) rotation's broadcast, possibly a replay
	// from a long-disconnected agent — drop it.
	var fp string
	if err := s.d.Pool.QueryRow(ctx,
		`SELECT COALESCE(fingerprint,'') FROM pki_ca WHERE id = $1`,
		*rot.ToCAID,
	).Scan(&fp); err != nil {
		return
	}
	if fp == "" || ack.GetCaFingerprint() == "" || fp != ack.GetCaFingerprint() {
		s.d.Logger.Debug("CA trust ack ignored (fingerprint mismatch)",
			"agent_id", agentID,
			"want", fp, "got", ack.GetCaFingerprint())
		return
	}
	if err := s.d.Rotator.MarkPropagated(ctx, rot.ID); err != nil {
		s.d.Logger.Warn("MarkPropagated", "rotation_id", rot.ID, "err", err)
	}
	if ok, _ := s.d.Rotator.ShouldFlip(ctx, rot.ID); ok {
		// Flip is fast (transactional active/retiring swap + holder
		// refresh). Run inline so the next agent that completes its
		// CSR rotation already sees the new CA in the pool.
		if err := s.d.Rotator.MarkFlipped(ctx, rot.ID); err != nil {
			s.d.Logger.Warn("MarkFlipped", "rotation_id", rot.ID, "err", err)
		}
	}
}

// handleConfigSnapshot ingests a ConfigSnapshot, auto-adopts the active
// baseline if the cluster has none yet, and otherwise runs drift detection
// against the existing baseline. Agents send a canonical snapshot hash;
// the console trusts that hash so the two sides can never disagree on what
// "the same configuration" means.
func (s *Server) handleConfigSnapshot(ctx context.Context, agentID uuid.UUID, snap *pb.ConfigSnapshot) {
	if snap == nil || s.d.Advisor == nil {
		return
	}
	a, err := s.d.Agents.Get(ctx, agentID)
	if err != nil {
		s.d.Logger.Warn("config snapshot: lookup agent", "agent_id", agentID, "err", err)
		return
	}
	walgEnv := jsonBytesToMap(snap.GetWalgEnvJson())
	settings := jsonBytesToMap(snap.GetPostgresSettingsJson())
	walgFile := snap.GetWalgFile()
	hash := snap.GetSnapshotHash()
	if hash == "" {
		s.d.Logger.Warn("config snapshot: empty hash, dropping", "agent_id", agentID)
		return
	}
	if err := s.d.Advisor.IngestSnapshot(ctx, agentID, a.ClusterID,
		walgEnv, settings, walgFile, snap.GetWalgVersion(), hash); err != nil {
		s.d.Logger.Warn("config snapshot: persist", "agent_id", agentID, "err", err)
		return
	}
	// For console-managed clusters, compare the reported (redacted)
	// walg.json against the hash the dispatcher persisted on last
	// policy.apply. On mismatch the advisor opens a single
	// "walg_file_out_of_band_edit" finding; on match any open one is
	// resolved. No-op for operator-managed clusters.
	matchesDispatch, err := s.d.Advisor.DetectWalgOOBEdit(ctx, a.ClusterID, walgFile)
	if err != nil {
		s.d.Logger.Warn("config snapshot: oob edit check failed",
			"cluster_id", a.ClusterID, "err", err)
	}
	adopted, err := s.d.Advisor.EnsureActiveBaseline(ctx, a.ClusterID, hash, walgEnv, settings)
	if err != nil {
		s.d.Logger.Warn("config snapshot: ensure baseline", "cluster_id", a.ClusterID, "err", err)
		return
	}
	if adopted {
		s.d.Logger.Info("config baseline auto-adopted",
			"cluster_id", a.ClusterID, "hash", hash)
		s.publishCluster("cluster.configuration.adopted", a.ClusterID, map[string]any{
			"cluster_id":  a.ClusterID.String(),
			"agent_id":    agentID.String(),
			"config_hash": hash,
		})
		return
	}
	// The host is running exactly what the console last dispatched
	// (walg.json hash matches), so any baseline divergence is the
	// console's own policy push, not an out-of-band edit. Move the
	// baseline instead of reporting the push as permanent drift.
	if matchesDispatch {
		rebased, rerr := s.d.Advisor.Rebaseline(ctx, a.ClusterID, hash, walgEnv, settings)
		if rerr != nil {
			s.d.Logger.Warn("config snapshot: rebaseline", "cluster_id", a.ClusterID, "err", rerr)
		} else if rebased {
			s.d.Logger.Info("config baseline moved to console-dispatched state",
				"cluster_id", a.ClusterID, "hash", hash)
			s.publishCluster("cluster.configuration.adopted", a.ClusterID, map[string]any{
				"cluster_id":  a.ClusterID.String(),
				"agent_id":    agentID.String(),
				"config_hash": hash,
			})
		}
		return
	}
	drifted, err := s.d.Advisor.CompareToActive(ctx, a.ClusterID, agentID, hash, walgEnv, settings)
	if err != nil {
		s.d.Logger.Warn("config snapshot: compare", "cluster_id", a.ClusterID, "err", err)
		return
	}
	if drifted {
		s.d.Logger.Info("config drift detected",
			"cluster_id", a.ClusterID, "actual_hash", hash)
		s.publishCluster("cluster.drift.detected", a.ClusterID, map[string]any{
			"cluster_id":  a.ClusterID.String(),
			"agent_id":    agentID.String(),
			"actual_hash": hash,
		})
	}
}

func jsonBytesToMap(b []byte) map[string]any {
	m := map[string]any{}
	if len(b) == 0 {
		return m
	}
	_ = json.Unmarshal(b, &m)
	return m
}

// marshalPayloadMap re-marshals a map-shaped command payload section into
// the opaque JSON-bytes form the config command protos carry. Nil for
// anything that isn't a non-empty map.
func marshalPayloadMap(v any) []byte {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

func commandToConsoleMessage(cmd pgbcagents.Command) (*pb.ConsoleMessage, error) {
	switch cmd.Kind {
	case "ca-trust-update":
		var pemBytes []byte
		switch v := cmd.Payload["pem"].(type) {
		case string:
			// PEM is carried as base64 (BroadcastCATrustUpdate). This branch
			// serves both the live send and the reconnect-replay path (where
			// JSON unmarshal of the persisted command yields a string).
			// Decode to raw PEM so agents never receive base64 text as their
			// trust anchor during a CA rotation (#8).
			decoded, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fmt.Errorf("ca-trust-update: decode pem: %w", err)
			}
			pemBytes = decoded
		case []byte:
			pemBytes = v
		}
		fp, _ := cmd.Payload["spki"].(string)
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_CaTrustUpdate{
				CaTrustUpdate: &pb.CATrustUpdate{
					CaPem:       pemBytes,
					Fingerprint: fp,
				},
			},
		}, nil
	case "config.snapshot-request":
		// Tells the agent to capture + ship a fresh ConfigSnapshot
		// immediately instead of waiting for its periodic tick. Used to
		// give the console near-instant feedback after a policy push or
		// drift-resolve action.
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_ConfigSnapshotRequest{
				ConfigSnapshotRequest: &pb.ConfigSnapshotRequest{Force: true},
			},
		}, nil
	case "discover":
		// Force a discovery refresh (agents handler's force-discover /
		// TriggerDiscovery). This kind used to be enqueued without a
		// translation case, so every such command died with "unsupported
		// command kind" and the button silently did nothing.
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_Discovery{
				Discovery: &pb.DiscoveryRequest{Force: true},
			},
		}, nil
	case "config.dry-run":
		dryRunID, _ := cmd.Payload["dry_run_id"].(string)
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_ConfigDryRun{
				ConfigDryRun: &pb.ConfigDryRunCommand{
					DryRunId:     dryRunID,
					WalgJson:     marshalPayloadMap(cmd.Payload["walg"]),
					PostgresJson: marshalPayloadMap(cmd.Payload["postgres"]),
				},
			},
		}, nil
	case "config.apply":
		dryRunID, _ := cmd.Payload["dry_run_id"].(string)
		idemKey, _ := cmd.Payload["idempotency_key"].(string)
		restartPG, _ := cmd.Payload["restart_pg"].(bool)
		expectedHash, _ := cmd.Payload["expected_hash_after"].(string)
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_ConfigApply{
				ConfigApply: &pb.ConfigApplyCommand{
					DryRunId:          dryRunID,
					IdempotencyKey:    idemKey,
					RestartPg:         restartPG,
					ExpectedHashAfter: expectedHash,
				},
			},
		}, nil
	case "config.rollback":
		toSnapshotID, _ := cmd.Payload["to_snapshot_id"].(string)
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_ConfigRollback{
				ConfigRollback: &pb.ConfigRollbackCommand{ToSnapshotId: toSnapshotID},
			},
		}, nil
	case "config.enforce":
		expectedHash, _ := cmd.Payload["expected_hash"].(string)
		idemKey, _ := cmd.Payload["idempotency_key"].(string)
		restartPG, _ := cmd.Payload["restart_pg"].(bool)
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_ConfigEnforce{
				ConfigEnforce: &pb.ConfigEnforceCommand{
					ExpectedHash:   expectedHash,
					IdempotencyKey: idemKey,
					RestartPg:      restartPG,
					WalgJson:       marshalPayloadMap(cmd.Payload["walg"]),
					PostgresJson:   marshalPayloadMap(cmd.Payload["postgres"]),
				},
			},
		}, nil
	case "agent.config-apply":
		// Full agent.toml content push. Carried as base64 in the queued
		// payload (same encoding round-trip as ca-trust-update's pem).
		var tomlBytes []byte
		switch v := cmd.Payload["toml"].(type) {
		case string:
			decoded, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fmt.Errorf("agent.config-apply: decode toml: %w", err)
			}
			tomlBytes = decoded
		case []byte:
			tomlBytes = v
		}
		if len(tomlBytes) == 0 {
			return nil, errors.New("agent.config-apply: empty toml payload")
		}
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_AgentConfigApply{
				AgentConfigApply: &pb.AgentConfigApplyCommand{Toml: tomlBytes},
			},
		}, nil
	case "policy.apply":
		// Pull the partial-update merged policy off the dispatcher payload
		// and translate it into a PolicyApplyCommand. Numeric fields come
		// back from agent_commands.payload (JSONB) as float64; coerce
		// explicitly. walg_env (a map[string]any) is re-marshalled so the
		// agent decodes it directly into its `map[string]string` shape.
		fullSched, _ := cmd.Payload["full_schedule"].(string)
		deltaSched, _ := cmd.Payload["delta_schedule"].(string)
		walgFile, _ := cmd.Payload["walg_file"].(string)
		var walgEnvJSON []byte
		if walgEnv, ok := cmd.Payload["walg_env"].(map[string]any); ok && len(walgEnv) > 0 {
			walgEnvJSON, _ = json.Marshal(walgEnv)
		}
		retentionDays := toInt32(cmd.Payload["retention_days"])
		retentionMinFulls := toInt32(cmd.Payload["retention_min_fulls"])
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_PolicyApply{
				PolicyApply: &pb.PolicyApplyCommand{
					FullSchedule:      fullSched,
					DeltaSchedule:     deltaSched,
					WalgEnvJson:       walgEnvJSON,
					WalgFile:          walgFile,
					RetentionDays:     retentionDays,
					RetentionMinFulls: retentionMinFulls,
				},
			},
		}, nil
	case "verify-l1":
		// L1 integrity verification: the agent runs `wal-g wal-verify
		// integrity` on host and the command ack carries the outcome
		// (the VerificationWorker polls agent_commands for it).
		runID, _ := cmd.Payload["run_id"].(string)
		backupID, _ := cmd.Payload["backup_id"].(string)
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_VerifyL1{
				VerifyL1: &pb.VerifyL1Command{RunId: runID, BackupId: backupID},
			},
		}, nil
	case "backup.full", "backup.delta":
		typ := "full"
		if cmd.Kind == "backup.delta" {
			typ = "delta"
		}
		runID, _ := cmd.Payload["run_id"].(string)
		var walgEnvJSON []byte
		if walgEnv, ok := cmd.Payload["walg_env"].(map[string]any); ok && len(walgEnv) > 0 {
			walgEnvJSON, _ = json.Marshal(walgEnv)
		}
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_Backup{
				Backup: &pb.BackupCommand{
					RunId:           runID,
					Type:            typ,
					WalgOptionsJson: walgEnvJSON,
				},
			},
		}, nil
	case "restore":
		runID, _ := cmd.Payload["run_id"].(string)
		intent, _ := cmd.Payload["intent"].(string)
		mode, _ := cmd.Payload["cluster_mode"].(string)
		target, _ := cmd.Payload["target"].(string)
		targetType, _ := cmd.Payload["target_type"].(string)
		destroy, _ := cmd.Payload["destroy_existing"].(bool)
		targetPG, _ := cmd.Payload["target_pg_version"].(string)
		upMethod, _ := cmd.Payload["upgrade_method"].(string)
		upTest, _ := cmd.Payload["is_upgrade_test"].(bool)
		// Optional auto-injected assertions are passed as []map; we tolerate
		// `nil` (same-version sandbox) and `[]any` (JSON decoded form).
		var asserts []*pb.AssertionSpec
		if raw, ok := cmd.Payload["upgrade_assertions"].([]any); ok {
			for _, e := range raw {
				m, _ := e.(map[string]any)
				if m == nil {
					continue
				}
				asserts = append(asserts, &pb.AssertionSpec{
					Name:     stringOf(m["name"]),
					Sql:      stringOf(m["sql"]),
					Expected: stringOf(m["expected"]),
					Severity: stringOf(m["severity"]),
				})
			}
		}
		return &pb.ConsoleMessage{
			CommandId: cmd.ID.String(),
			Payload: &pb.ConsoleMessage_Restore{
				Restore: &pb.RestoreCommand{
					RunId:             runID,
					Intent:            intent,
					ClusterMode:       mode,
					Target:            target,
					TargetType:        targetType,
					DestroyExisting:   destroy,
					TargetPgVersion:   targetPG,
					UpgradeMethod:     upMethod,
					IsUpgradeTest:     upTest,
					UpgradeAssertions: asserts,
				},
			},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported command kind: %s", cmd.Kind)
	}
}

func peerCertFingerprint(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil {
		return "", errors.New("no peer info")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", errors.New("no TLS auth info — gRPC server must run with TLS")
	}
	chain := tlsInfo.State.PeerCertificates
	if len(chain) == 0 {
		return "", errors.New("no peer certificate")
	}
	sum := sha256.Sum256(chain[0].Raw)
	return hex.EncodeToString(sum[:]), nil
}

// stringOf coerces a JSON-decoded value to a string. Used by the
// upgrade-test path to translate JSON map payloads into proto field
// values (which are typed `string`). Non-string inputs become "".
func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// toInt32 coerces a JSON-decoded numeric (float64 after json.Unmarshal
// into map[string]any) to int32, clamping to the int32 range. The proto
// layer uses int32; the dispatcher payload carries `int` from in-process
// callers and `float64` from agent_commands replay. Returns 0 for
// non-numeric or absent values.
func toInt32(v any) int32 {
	switch n := v.(type) {
	case int32:
		return n
	case int:
		return clampInt32(int64(n))
	case int64:
		return clampInt32(n)
	case float64:
		if n >= float64(math.MaxInt32) {
			return math.MaxInt32
		}
		if n <= float64(math.MinInt32) {
			return math.MinInt32
		}
		return int32(n)
	}
	return 0
}

func clampInt32(n int64) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// splitLogDetail decodes the "<level>\t<line>" envelope the agent uses for
// status="log" RestoreProgress frames. Falls back to level="info" and the
// raw detail as the line when no tab is present, so older agents (that may
// have only stuffed plain text) degrade gracefully.
func splitLogDetail(detail string) (level, line string) {
	for i := 0; i < len(detail); i++ {
		if detail[i] == '\t' {
			return detail[:i], detail[i+1:]
		}
	}
	return "info", detail
}

func (s *Server) publishCluster(typ string, clusterID uuid.UUID, payload map[string]any) {
	if s.d.Bus == nil {
		return
	}
	_ = s.d.Bus.Publish(context.Background(), events.Event{
		Type: typ, ClusterID: clusterID.String(), Payload: payload,
	})
}

// applyRoleUpdate persists a role observation and, on transition, publishes
// `agent.role.changed` so the UI refreshes the cluster's primary/replica
// badge without a hard reload.
func (s *Server) applyRoleUpdate(ctx context.Context, agentID uuid.UUID, role string) {
	if role != "primary" && role != "replica" {
		return
	}
	prev, changed, err := s.d.Agents.UpdateRole(ctx, agentID, role)
	if err != nil {
		s.d.Logger.Warn("update agent role", "agent_id", agentID, "role", role, "err", err)
		return
	}
	if !changed || s.d.Bus == nil {
		return
	}
	clusterID := ""
	if a, gerr := s.d.Agents.Get(ctx, agentID); gerr == nil {
		clusterID = a.ClusterID.String()
	}
	_ = s.d.Bus.Publish(ctx, events.Event{
		Type:      "agent.role.changed",
		ClusterID: clusterID,
		Payload: map[string]any{
			"agent_id": agentID.String(),
			"from":     prev,
			"to":       role,
		},
	})
}

// handleDiscoveryReport persists the latest pg snapshot for an agent and
// reconciles its role. Failures are logged but never close the stream — a
// missed snapshot is recovered on the next refresh tick.
func (s *Server) handleDiscoveryReport(ctx context.Context, agentID uuid.UUID, d *pb.DiscoveryReport) {
	a, err := s.d.Agents.Get(ctx, agentID)
	if err != nil {
		s.d.Logger.Warn("discovery report: lookup agent", "agent_id", agentID, "err", err)
		return
	}
	exts := make([]map[string]string, 0, len(d.GetExtensions()))
	for _, e := range d.GetExtensions() {
		exts = append(exts, map[string]string{"name": e.GetName(), "version": e.GetVersion()})
	}
	extJSON, _ := json.Marshal(exts)
	settingsJSON, _ := json.Marshal(d.GetPgSettings())
	walAge := 0
	if t := d.GetLastArchivedTimeUnix(); t > 0 {
		walAge = int(time.Now().Unix() - t)
		if walAge < 0 {
			walAge = 0
		}
	}
	if err := s.d.Agents.SaveDiscovery(ctx, agentID, a.ClusterID,
		d.GetPgVersion(), extJSON, settingsJSON, d.GetDbSizeBytes(),
		d.GetCurrentWalLsn(), walAge,
	); err != nil {
		s.d.Logger.Warn("save discovery", "agent_id", agentID, "err", err)
	}
	if role := d.GetRole(); role != "" {
		s.applyRoleUpdate(ctx, agentID, role)
	}
	// The report carries the primary's pg_stat_archiver snapshot (read by
	// the agent over its local socket). Persist it into wal_archive_status
	// — this replaces the console-side rollup that dialed every primary
	// with a superuser DSN. Replica reports are skipped: archiving health
	// is the primary's signal.
	if d.GetRole() == "primary" {
		s.saveWalArchiveStatus(ctx, a.ClusterID, d)
	}
}

// saveWalArchiveStatus upserts the cluster's WAL archiving signal from an
// agent DiscoveryReport. Only overwrites the archived-at fields when the
// agent actually observed an archived WAL, so a transient probe failure on
// the agent can't blank a useful historical row; archive_mode/command are
// always refreshed (they describe current configuration, not history).
func (s *Server) saveWalArchiveStatus(ctx context.Context, clusterID uuid.UUID, d *pb.DiscoveryReport) {
	settings := d.GetPgSettings()
	var lastAt, lastFailedAt *time.Time
	if t := d.GetLastArchivedTimeUnix(); t > 0 {
		v := time.Unix(t, 0).UTC()
		lastAt = &v
	}
	if t := d.GetArchiverLastFailedTimeUnix(); t > 0 {
		v := time.Unix(t, 0).UTC()
		lastFailedAt = &v
	}
	const q = `
		INSERT INTO wal_archive_status
			(cluster_id, last_archived_lsn, last_archived_at, failed_count_24h,
			 archive_mode, archive_command, last_failed_at, updated_at)
		VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6, $7, now())
		ON CONFLICT (cluster_id) DO UPDATE SET
			last_archived_lsn = COALESCE(NULLIF(EXCLUDED.last_archived_lsn, ''), wal_archive_status.last_archived_lsn),
			last_archived_at  = COALESCE(EXCLUDED.last_archived_at, wal_archive_status.last_archived_at),
			failed_count_24h  = EXCLUDED.failed_count_24h,
			archive_mode      = EXCLUDED.archive_mode,
			archive_command   = EXCLUDED.archive_command,
			last_failed_at    = COALESCE(EXCLUDED.last_failed_at, wal_archive_status.last_failed_at),
			updated_at        = now()
	`
	if _, err := s.d.Pool.Exec(ctx, q, clusterID,
		d.GetLastArchivedWal(), lastAt, d.GetArchiverFailedCount(),
		settings["archive_mode"], settings["archive_command"], lastFailedAt,
	); err != nil {
		s.d.Logger.Warn("save wal_archive_status", "cluster_id", clusterID, "err", err)
	}
}
