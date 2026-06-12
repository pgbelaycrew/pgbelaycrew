// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

// clusterScopedRoutes are representative cluster-scoped patterns the IDOR
// fuzz exercises. Each must reject a cluster-A actor targeting cluster B.
var clusterScopedRoutes = []struct {
	method  string
	pattern string
}{
	{http.MethodGet, "/api/v1/clusters/{id}/backups"},
	{http.MethodPost, "/api/v1/clusters/{id}/backups"},
	{http.MethodGet, "/api/v1/clusters/{id}/restores"},
	{http.MethodPost, "/api/v1/clusters/{id}/restores"},
	{http.MethodGet, "/api/v1/clusters/{id}/verifications"},
	{http.MethodPut, "/api/v1/clusters/{id}/policy"},
	{http.MethodGet, "/api/v1/clusters/{id}/restore-points"},
	{http.MethodPost, "/api/v1/clusters/{id}/configuration/apply"},
	{http.MethodGet, "/api/v1/clusters/{id}"},
	{http.MethodDelete, "/api/v1/clusters/{id}"},
}

// newEngine builds an operator policy: read+update on cluster.
func newEngine() *rbac.Engine {
	return rbac.NewStaticEngine(map[string][]rbac.Permission{
		"operator": {
			{Resource: "cluster", Action: "read"},
			{Resource: "cluster", Action: "update"},
		},
		"admin": {{Resource: "*", Action: "*"}},
	})
}

func mountAuthz(t *testing.T, eng *rbac.Engine, actor *rbac.Actor, method, pattern string) http.Handler {
	t.Helper()
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(withActor(req.Context(), actor)))
		})
	})
	r.Use(RequireClusterAuthz(AuthDeps{RBAC: eng}))
	h := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	r.MethodFunc(method, pattern, h)
	return r
}

func TestRequireClusterAuthz_CrossClusterIDOR(t *testing.T) {
	eng := newEngine()
	clusterA := uuid.New()
	clusterB := uuid.New()
	actorA := &rbac.Actor{
		UserID: uuid.New(), Email: "op-a@example.com",
		Grants: []rbac.Grant{{RoleName: "operator", ClusterID: &clusterA}},
	}

	for _, rt := range clusterScopedRoutes {
		h := mountAuthz(t, eng, actorA, rt.method, rt.pattern)

		// Cluster A actor → cluster A resource: allowed.
		urlA := "/api/v1/clusters/" + clusterA.String() + path(rt.pattern)
		recA := httptest.NewRecorder()
		h.ServeHTTP(recA, httptest.NewRequest(rt.method, urlA, nil))
		if recA.Code != http.StatusOK {
			t.Errorf("%s %s: own cluster expected 200, got %d", rt.method, rt.pattern, recA.Code)
		}

		// Cluster A actor → cluster B resource: must be 404 (IDOR blocked).
		// E4: we return 404, not 403, so the status code does not reveal
		// whether cluster B exists (the existence-oracle close).
		urlB := "/api/v1/clusters/" + clusterB.String() + path(rt.pattern)
		recB := httptest.NewRecorder()
		h.ServeHTTP(recB, httptest.NewRequest(rt.method, urlB, nil))
		if recB.Code != http.StatusNotFound {
			t.Errorf("%s %s: cross-cluster expected 404, got %d", rt.method, rt.pattern, recB.Code)
		}
	}
}

func TestRequireClusterAuthz_AdminAllowed(t *testing.T) {
	eng := newEngine()
	admin := &rbac.Actor{
		UserID: uuid.New(), Email: "admin@example.com",
		Grants: []rbac.Grant{{RoleName: "admin", ClusterID: nil}},
	}
	anyCluster := uuid.New()
	for _, rt := range clusterScopedRoutes {
		h := mountAuthz(t, eng, admin, rt.method, rt.pattern)
		url := "/api/v1/clusters/" + anyCluster.String() + path(rt.pattern)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(rt.method, url, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s: admin expected 200, got %d", rt.method, rt.pattern, rec.Code)
		}
	}
}

// path returns the suffix of a cluster pattern after "/clusters/{id}".
func path(pattern string) string {
	const prefix = "/api/v1/clusters/{id}"
	return pattern[len(prefix):]
}
