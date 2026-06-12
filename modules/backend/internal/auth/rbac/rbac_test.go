// SPDX-License-Identifier: AGPL-3.0-or-later
package rbac

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func newTestEngine() *Engine {
	return &Engine{roles: map[string][]Permission{
		"viewer": {
			{Resource: "cluster", Action: "read"},
			{Resource: "backup", Action: "read"},
		},
		"operator": {
			{Resource: "cluster", Action: "read"},
			{Resource: "backup", Action: "create"},
			{Resource: "restore", Action: "approve"},
		},
		"admin": {{Resource: Wildcard, Action: Wildcard}},
	}}
}

func TestAuthorize_admin_can_do_anything(t *testing.T) {
	e := newTestEngine()
	actor := &Actor{Grants: []Grant{{RoleName: "admin"}}}
	if err := e.Authorize(actor, "cluster", "delete", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.Authorize(actor, "team", "manage", nil); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorize_viewer_blocked_from_writes(t *testing.T) {
	e := newTestEngine()
	actor := &Actor{Grants: []Grant{{RoleName: "viewer"}}}
	if err := e.Authorize(actor, "cluster", "delete", nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected forbidden, got %v", err)
	}
}

func TestAuthorize_cluster_scope_enforced(t *testing.T) {
	e := newTestEngine()
	cl1 := uuid.New()
	cl2 := uuid.New()
	actor := &Actor{Grants: []Grant{{RoleName: "operator", ClusterID: &cl1}}}

	if err := e.Authorize(actor, "backup", "create", &cl1); err != nil {
		t.Fatalf("operator should manage cluster1: %v", err)
	}
	if err := e.Authorize(actor, "backup", "create", &cl2); !errors.Is(err, ErrForbidden) {
		t.Fatalf("operator should NOT manage cluster2: %v", err)
	}
}

func TestAuthorize_global_grant_covers_any_cluster(t *testing.T) {
	e := newTestEngine()
	cl := uuid.New()
	actor := &Actor{Grants: []Grant{{RoleName: "operator"}}}
	if err := e.Authorize(actor, "backup", "create", &cl); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorize_cluster_grant_does_not_authorize_global(t *testing.T) {
	e := newTestEngine()
	cl := uuid.New()
	actor := &Actor{Grants: []Grant{{RoleName: "admin", ClusterID: &cl}}}
	if err := e.Authorize(actor, "team", "manage", nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("cluster-scoped admin must not authorize global ops: %v", err)
	}
}

func TestAuthorize_nil_actor_forbidden(t *testing.T) {
	e := newTestEngine()
	if err := e.Authorize(nil, "cluster", "read", nil); !errors.Is(err, ErrForbidden) {
		t.Fatal("nil actor must be forbidden")
	}
}
