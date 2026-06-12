// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	pb "github.com/pgbelaycrew/agent/proto/pgbelaycrewv1"
)

// A7: agentMessageFor must decode with protojson so proto json_name / enum /
// oneof semantics are honoured instead of silently dropped by encoding/json.
func TestAgentMessageFor_protojson(t *testing.T) {
	// Build a real proto, marshal with protojson, and confirm the round-trip
	// preserves fields that plain encoding/json would mishandle.
	src := &pb.BackupCompleted{RunId: "run-123"}
	body, err := protojson.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := agentMessageFor("backup.completed", body)
	if err != nil {
		t.Fatalf("agentMessageFor: %v", err)
	}
	got := msg.GetBackupCompleted()
	if got == nil || got.GetRunId() != "run-123" {
		t.Fatalf("run_id not decoded via protojson: %+v", got)
	}
}

func TestAgentMessageFor_unknownKind(t *testing.T) {
	if _, err := agentMessageFor("nope", []byte(`{}`)); err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestUnmarshalProto_discardsUnknown(t *testing.T) {
	var bc pb.BackupCompleted
	// An unknown field must not fail the decode (forward compatibility).
	if err := unmarshalProto([]byte(`{"runId":"x","totallyUnknown":1}`), &bc); err != nil {
		t.Fatalf("unmarshalProto rejected unknown field: %v", err)
	}
	if bc.GetRunId() != "x" {
		t.Fatalf("run_id = %q", bc.GetRunId())
	}
}

func TestHostWithoutPort(t *testing.T) {
	cases := map[string]string{
		"console.example:8443": "console.example",
		"console.example":      "console.example",
		"127.0.0.1:443":        "127.0.0.1",
	}
	for in, want := range cases {
		if got := hostWithoutPort(in); got != want {
			t.Errorf("hostWithoutPort(%q) = %q, want %q", in, got, want)
		}
	}
}
