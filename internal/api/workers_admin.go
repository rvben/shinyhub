package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/lifecycle"
)

// workerResponse is the admin-facing view of a joined worker.
type workerResponse struct {
	NodeID        string `json:"node_id"`
	Name          string `json:"name"`
	Tier          string `json:"tier"`
	AdvertiseAddr string `json:"advertise_addr"`
	Status        string `json:"status"`
	Version       string `json:"version"`
	LastHeartbeat string `json:"last_heartbeat"`
	Revoked       bool   `json:"revoked"`
	RevokedAt     string `json:"revoked_at,omitempty"`
}

func toWorkerResponse(w db.Worker) workerResponse {
	return workerResponse{
		NodeID:        w.NodeID,
		Name:          w.Name,
		Tier:          w.Tier,
		AdvertiseAddr: w.AdvertiseAddr,
		Status:        w.Status,
		Version:       w.Version,
		LastHeartbeat: w.LastHeartbeat,
		Revoked:       w.Revoked(),
		RevokedAt:     w.RevokedAt,
	}
}

// handleListWorkers returns the joined-worker fleet, including down and revoked
// nodes, ordered by node id. Admin only. Returns an empty list when worker
// hosting is disabled. It reads from the store, the authoritative source for
// per-worker metadata such as last_heartbeat: the in-memory registry index
// tracks routing status but is not refreshed with the heartbeat timestamp the
// store writes server-side, so listing from it would report stale liveness.
func (s *Server) handleListWorkers(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	out := []workerResponse{}
	if s.workerReg != nil {
		workers, err := s.store.ListWorkers()
		if err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
		for _, wk := range workers {
			out = append(out, toWorkerResponse(*wk))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRevokeWorker administratively revokes a worker: its certificate is
// rejected by the worker API and excluded from control->worker dials
// immediately, independent of its short cert TTL. Admin only. Returns 404 for
// an unknown node (or when worker hosting is disabled).
func (s *Server) handleRevokeWorker(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	nodeID := chi.URLParam(r, "node_id")
	if s.workerReg == nil {
		writeError(w, http.StatusNotFound, "worker not found")
		return
	}
	if err := s.workerReg.Revoke(nodeID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "worker not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	// Revocation marks the worker down, but the down-timeout sweep skips workers
	// that are already down, so its running replicas would otherwise keep serving
	// user traffic. Evict them here: transition each to lost and drop its proxy
	// route, mirroring how the monitor handles a worker that went stale.
	var deregister func(slug string, index int, expectURL string)
	if s.proxy != nil {
		deregister = func(slug string, index int, expectURL string) {
			s.proxy.DeregisterReplicaIfTarget(slug, index, expectURL)
		}
	}
	// Drop each lost replica's process-manager entry so a re-placement Start at
	// the same slug+index is not rejected as already running.
	var evict func(slug string, index int, workerID string)
	if s.manager != nil {
		evict = s.manager.EvictReplicaIfWorker
	}
	// Counted before eviction, because afterwards the rows are gone and the
	// event could no longer say how much user traffic this revocation displaced.
	hosted := 0
	if reps, lerr := s.store.ListReplicasByWorker(nodeID); lerr == nil {
		hosted = len(reps)
	}
	evictionFailed := false
	if err := lifecycle.LoseWorkerReplicas(s.store, nodeID, deregister, evict); err != nil {
		evictionFailed = true
		slog.Error("revoke worker: evict replicas", "node", nodeID, "err", err)
	}
	// The rows above cover fixed replicas only: an elastic worker has none, and
	// removing a route leaves the responses and sessions already running on it.
	// The node is no longer trusted, so end those too. The connections go first,
	// so that nothing can be started over a route found just before it goes.
	routes, connections := 0, 0
	if s.workerCutter != nil {
		connections = s.workerCutter.CutWorker(nodeID)
	}
	if s.proxy != nil {
		routes = s.proxy.DropWorkerBackends(nodeID)
	}
	s.logAuditEvent(r, db.AuditEventParams{
		UserID:       callerID(r),
		Action:       "revoke_worker",
		ResourceType: "worker",
		ResourceID:   nodeID,
		// A revocation that could not evict is the case an incident review needs
		// to find: the certificate is rejected while replicas may still be
		// serving, and the failure otherwise exists only in the server log.
		Detail: db.AuditDetail(map[string]any{
			"replicas_hosted":    hosted,
			"eviction_failed":    evictionFailed,
			"routes_dropped":     routes,
			"connections_closed": connections,
		}),
		IPAddress: s.ClientIP(r),
	})
	w.WriteHeader(http.StatusNoContent)
}
