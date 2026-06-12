// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/pgbelaycrew/agent/internal/config"
	"github.com/pgbelaycrew/agent/internal/runtime"
	pb "github.com/pgbelaycrew/agent/proto/pgbelaycrewv1"
)

// rotateViaCSR performs the secure-rotation flow on the agent side.
//
// Steps:
//  1. Generate a fresh ECDSA P-256 keypair locally. The private key
//     never leaves this host.
//  2. Build a PKCS#10 CSR signed with the new private key, with the
//     hostname as Subject CN (the console doesn't trust this — identity
//     is bound from mTLS peer fingerprint — but it's useful for logging
//     and human inspection).
//  3. Open a one-shot gRPC connection using the *current* (still-valid)
//     mTLS material and call RotateCertificate. The server signs the
//     CSR, returns the new leaf + CA chain.
//  4. Atomically write cert and key to disk under the configured paths.
//  5. Reload the live CertStore so the next handshake — including the
//     persistent control-plane reconnect — picks up the new identity.
//
// Returns the leaf NotAfter so the manager can refresh metrics
// immediately rather than wait for the next expiry tick.
func rotateViaCSR(ctx context.Context, deps *runtime.Deps, store *CertStore) (time.Time, error) {
	if deps == nil || store == nil {
		return time.Time{}, errors.New("nil deps or store")
	}
	cfg := deps.Config.Get()
	hostname, _ := os.Hostname()

	newKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return time.Time{}, fmt.Errorf("generate keypair: %w", err)
	}
	csrTmpl := &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: hostname},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTmpl, newKey)
	if err != nil {
		return time.Time{}, fmt.Errorf("create CSR: %w", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})

	resp, err := callRotateCertificate(ctx, cfg, store, csrPEM)
	if err != nil {
		return time.Time{}, err
	}
	if len(resp.GetCertPem()) == 0 {
		return time.Time{}, errors.New("rotate: empty cert in response")
	}

	// WP-C: verify the freshly issued leaf actually chains to the CA the
	// console is telling us to trust BEFORE we overwrite anything on disk.
	// Previously the response's ca_chain_pem was written over the pinned CA
	// unverified — a console returning a mismatched chain (misconfig or
	// compromise) would leave the agent pinned to a CA that can't validate
	// its own cert, or silently swap the trust anchor. If verification
	// fails we abort without touching cert/key/CA.
	if err := verifyLeafChainsToCA(resp.GetCertPem(), resp.GetCaChainPem(), cfg.Console.CAPath); err != nil {
		return time.Time{}, fmt.Errorf("rotate: issued cert does not validate against CA chain: %w", err)
	}

	// Encode the new private key in PEM form. Match the format used at
	// enrollment time so any out-of-band tooling that reads the agent
	// key sees a consistent shape.
	keyDER, err := x509.MarshalECPrivateKey(newKey)
	if err != nil {
		return time.Time{}, fmt.Errorf("marshal new key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	// A6: write the cert+key crash-atomically as a verified pair (stage both,
	// confirm the pair loads, then rename both). The previous key (if any) is
	// archived under <path>.prev and reaped after a successful reload — there
	// is no 7-day retention; reapOldKey removes it immediately.
	if err := writeCertKeyPair(cfg.Console.CertPath, resp.GetCertPem(), cfg.Console.KeyPath, keyPEM); err != nil {
		return time.Time{}, fmt.Errorf("persist cert/key pair: %w", err)
	}
	// A4: MERGE the CA chain into the pinned bundle rather than overwriting it.
	// During a CA rollover both the old and new CA must remain trusted; the
	// old overwrite could wipe a still-needed CA and break trust mid-rollover.
	// appendCAToFile is DER-dedup-aware, so re-pushing the same chain is a
	// no-op and the file does not grow.
	if chain := resp.GetCaChainPem(); len(chain) > 0 && cfg.Console.CAPath != "" {
		if err := appendCAToFile(cfg.Console.CAPath, chain); err != nil {
			return time.Time{}, fmt.Errorf("merge CA chain: %w", err)
		}
	}
	if err := store.Reload(); err != nil {
		return time.Time{}, fmt.Errorf("reload after rotation: %w", err)
	}
	// A10: securely drop the retired private key now that the new pair is live.
	reapOldKey(cfg.Console.KeyPath)
	leaf := store.Current()
	if leaf == nil {
		return time.Time{}, errors.New("rotate: store reloaded without a leaf")
	}
	deps.Logger.Info("agent cert rotated via CSR",
		"new_fingerprint", resp.GetFingerprint(),
		"not_after", leaf.NotAfter)
	return leaf.NotAfter, nil
}

// verifyLeafChainsToCA confirms that leafPEM validates against the CA the
// console wants us to trust after rotation. It prefers the chain returned
// in the rotation response (CA rollover case); when that's empty it falls
// back to the currently pinned CA on disk. It does not enforce a specific
// EKU — the goal is to prove the issued cert and the trusted CA are a
// self-consistent pair before we persist either.
func verifyLeafChainsToCA(leafPEM, caChainPEM []byte, currentCAPath string) error {
	caPEM := caChainPEM
	if len(caPEM) == 0 {
		if currentCAPath == "" {
			return errors.New("no CA chain in response and no pinned CA on disk")
		}
		// #nosec G304 -- currentCAPath is the agent's configured console CA path.
		b, err := os.ReadFile(currentCAPath)
		if err != nil {
			return fmt.Errorf("read current CA: %w", err)
		}
		caPEM = b
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return errors.New("no valid CA certificates in chain")
	}
	block, _ := pem.Decode(leafPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return errors.New("leaf is not a PEM CERTIFICATE")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("parse leaf: %w", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return err
	}
	return nil
}

// callRotateCertificate dials the console with the *current* mTLS
// material and invokes the unary RotateCertificate RPC. We deliberately
// open a fresh connection rather than piggy-backing on the long-lived
// Connect stream: rotation is a request/response interaction and the
// stream's bidi shape would force us to invent correlation IDs and a
// reply path, which is what a unary RPC already gives us for free.
func callRotateCertificate(ctx context.Context, cfg *config.Config, store *CertStore, csrPEM []byte) (*pb.RotateCertificateResponse, error) {
	tlsCfg, err := buildTLSConfig(cfg, store)
	if err != nil {
		return nil, err
	}
	addr, err := dialAddress(cfg.Console.URL)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		return nil, fmt.Errorf("rotate: dial console: %w", err)
	}
	defer func() { _ = conn.Close() }()
	client := pb.NewAgentServiceClient(conn)
	rpcCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := client.RotateCertificate(rpcCtx, &pb.RotateCertificateRequest{CsrPem: csrPEM})
	if err != nil {
		return nil, fmt.Errorf("rotate: RPC: %w", err)
	}
	return resp, nil
}
