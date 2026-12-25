package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker/api"
)

// containerLister is the subset of the worker DockerRuntime the inventory and
// re-adoption paths need. *process.DockerRuntime satisfies it.
type containerLister interface {
	ListByLabel(filter string) ([]process.ContainerInfo, error)
}

// Docker lists stopped containers too. A paused or restarting container
// still owns its slot, even though it cannot serve traffic.
func containerExited(state string) bool {
	return state == "exited" || state == "dead"
}

// handleInventory returns one item per managed container on this worker. The
// Only a serving container with a registered token advertises a tunnel URL.
func (s *replicaServer) handleInventory(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	lister, ok := s.runtime.(containerLister)
	if !ok {
		http.Error(w, "runtime inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	containers, err := lister.ListByLabel(`{"label":["shinyhub.managed=true"]}`)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	items := make([]api.InventoryItem, 0, len(containers))
	for _, c := range containers {
		rec, tracked := s.lookupContainer(c.ID)
		url := ""
		if tracked && (c.State == "running" || c.State == "") {
			url = fmt.Sprintf("https://%s/v1/data/%s", s.advertise, rec.token)
		}
		items = append(items, api.InventoryItem{
			ContainerID: c.ID,
			Labels:      c.Labels,
			Running:     !containerExited(c.State),
			URL:         url,
		})
	}
	_ = json.NewEncoder(w).Encode(items)
}

// Inventory aggregates the managed-container inventory of every up worker on the
// tier. Distinct-address workers coexist, so a replica can live on any of them;
// recovery reconciles each replica row against this combined inventory. It is
// best-effort: a per-worker dial or decode failure is skipped so the other
// workers' replicas still recover. It returns an error when there is no up
// worker, or when every up worker failed (so the caller does not mistake a
// total outage for an empty fleet and tear down healthy routes). When some
// workers succeed and others fail it returns the partial items alongside a
// *process.PartialInventoryError naming the unreachable workers, so recovery
// can avoid reconciling a replica owned by an unreachable worker as dead.
func (r *remoteRuntime) Inventory(ctx context.Context) ([]process.InventoryItem, error) {
	workers := r.lookup.WorkersForTier(r.tier)
	if len(workers) == 0 {
		return nil, fmt.Errorf("tier %q: %w", r.tier, process.ErrNoLiveWorker)
	}
	// Query every worker concurrently so one slow/hung worker adds only its own
	// latency, not the sum across the tier. Each goroutine writes its own slot,
	// so no mutex is needed; results are aggregated in worker order afterward to
	// keep output deterministic. The shared ctx bounds every request.
	type workerResult struct {
		items []process.InventoryItem
		err   error
	}
	results := make([]workerResult, len(workers))
	var wg sync.WaitGroup
	for i, w := range workers {
		wg.Add(1)
		go func(i int, w db.Worker) {
			defer wg.Done()
			wi, err := r.inventoryFromWorker(ctx, w)
			results[i] = workerResult{items: wi, err: err}
		}(i, w)
	}
	wg.Wait()

	var items []process.InventoryItem
	var errs []error
	var failed []string
	for i, res := range results {
		if res.err != nil {
			errs = append(errs, fmt.Errorf("worker %s: %w", workers[i].NodeID, res.err))
			failed = append(failed, workers[i].NodeID)
			continue
		}
		items = append(items, res.items...)
	}
	if len(errs) == len(workers) {
		return nil, errors.Join(errs...)
	}
	if len(errs) > 0 {
		for _, err := range errs {
			slog.Error("inventory: worker query failed", "tier", r.tier, "err", err)
		}
		return items, &process.PartialInventoryError{Workers: failed}
	}
	return items, nil
}

// InventoryForWorker checks the recorded owner directly. A successful
// tier inventory can omit a down worker whose containers are still running.
func (r *remoteRuntime) InventoryForWorker(ctx context.Context, nodeID string) ([]process.InventoryItem, error) {
	w, ok := r.lookup.Worker(nodeID)
	if !ok || w.Status != "up" || w.Tier != r.tier {
		return nil, fmt.Errorf("inventory for worker %q: %w", nodeID, process.ErrNoLiveWorker)
	}
	return r.inventoryFromWorker(ctx, w)
}

// inventoryFromWorker queries one worker's managed-container inventory.
func (r *remoteRuntime) inventoryFromWorker(ctx context.Context, w db.Worker) ([]process.InventoryItem, error) {
	client, base, err := r.dialer.DialWorker(w)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/inventory", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("worker inventory returned %d", resp.StatusCode)
	}
	// A missing running flag is not an exit, and only a complete array
	// can establish that a recorded worker no longer owns a replica.
	var wire []struct {
		api.InventoryItem
		Running *bool `json:"running"`
	}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(&wire); err != nil {
		return nil, err
	}
	if wire == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected a single inventory array")
	}
	items := make([]process.InventoryItem, 0, len(wire))
	for _, it := range wire {
		if strings.TrimSpace(it.ContainerID) == "" || it.Running == nil {
			return nil, errors.New("inventory missing container identity or running state")
		}
		if err := checkContainerID(it.ContainerID); err != nil {
			return nil, err
		}
		// No URL means the worker cannot route to the container.
		dataURL := ""
		if it.URL != "" {
			if dataURL, err = workerDataURL(w, it.URL); err != nil {
				return nil, err
			}
		}
		items = append(items, process.InventoryItem{
			ContainerID: it.ContainerID,
			Labels:      it.Labels,
			Running:     *it.Running,
			URL:         dataURL,
			WorkerID:    w.NodeID,
		})
	}
	return items, nil
}
