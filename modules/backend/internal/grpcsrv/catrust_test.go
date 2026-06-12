// SPDX-License-Identifier: AGPL-3.0-or-later
package grpcsrv

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	pb "github.com/pgbelaycrew/console/proto/pgbelaycrewv1"
)

// caPEM returns the PEM bytes from a ca-trust-update ConsoleMessage.
func caPEM(t *testing.T, msg *pb.ConsoleMessage) []byte {
	t.Helper()
	p, ok := msg.Payload.(*pb.ConsoleMessage_CaTrustUpdate)
	if !ok {
		t.Fatalf("payload is %T, want *ConsoleMessage_CaTrustUpdate", msg.Payload)
	}
	return p.CaTrustUpdate.CaPem
}

// TestCATrustPEMRoundTrip guards #8: the CA-trust PEM must decode to the exact
// same bytes on both the live send and the reconnect-replay path. Before the
// fix the replay path shipped base64 text as if it were PEM, handing offline
// agents a corrupt trust anchor during a CA rotation.
func TestCATrustPEMRoundTrip(t *testing.T) {
	pem := []byte("-----BEGIN CERTIFICATE-----\nMIIBfakeCAcertbytes==\n-----END CERTIFICATE-----\n")

	// Mirror BroadcastCATrustUpdate: PEM is carried as base64.
	payload := map[string]any{
		"pem":   base64.StdEncoding.EncodeToString(pem),
		"spki":  "deadbeef",
		"ca_id": uuid.New().String(),
	}

	// Live path: the in-memory payload is consumed directly.
	liveMsg, err := commandToConsoleMessage(pgbcagents.Command{
		ID: uuid.New(), Kind: "ca-trust-update", Payload: payload,
	})
	if err != nil {
		t.Fatalf("live commandToConsoleMessage: %v", err)
	}
	if got := caPEM(t, liveMsg); !bytes.Equal(got, pem) {
		t.Fatalf("live path: got %q, want %q", got, pem)
	}

	// Reconnect-replay path: the payload is persisted as JSON (Enqueue) and
	// reloaded (Pending) before being translated.
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var reloaded map[string]any
	if err := json.Unmarshal(body, &reloaded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	replayMsg, err := commandToConsoleMessage(pgbcagents.Command{
		ID: uuid.New(), Kind: "ca-trust-update", Payload: reloaded,
	})
	if err != nil {
		t.Fatalf("replay commandToConsoleMessage: %v", err)
	}
	if got := caPEM(t, replayMsg); !bytes.Equal(got, pem) {
		t.Fatalf("replay path: got %q, want %q", got, pem)
	}
}
