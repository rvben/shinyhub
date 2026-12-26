package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/logstream"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/safego"
)

// defaultLogTail is the initial-burst line count when no ?tail= is given.
const defaultLogTail = 200

// maxLogTail caps user-requested ?tail= values to keep handler memory bounded.
// A LogReader.Tail call allocates a ring of up to N strings, so an unbounded
// query param would let an authenticated caller force the server to retain
// the entire (up to 5 MB rotated) log in memory per request.
const maxLogTail = 10000

// queryBool reads a boolean query parameter that accepts true/1 and false/0.
// An absent or empty parameter yields def. Any other value writes a 400 naming
// the parameter and reports ok=false, so the caller only has to return.
func queryBool(w http.ResponseWriter, q url.Values, name string, def bool) (value, ok bool) {
	switch q.Get(name) {
	case "":
		return def, true
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		writeError(w, http.StatusBadRequest, name+" must be true or false")
		return false, false
	}
}

type appLogReader interface {
	ReadAll() ([]byte, error)
	SnapshotTail(int) ([]logstream.Record, int64, error)
	FollowFrom(context.Context, int64, chan<- logstream.Record)
	Tail(int) ([]string, error)
}

type logSourceResponse struct {
	SourceID     string     `json:"source_id"`
	RunID        string     `json:"run_id,omitempty"`
	Replica      int        `json:"replica"`
	Current      bool       `json:"current"`
	Legacy       bool       `json:"legacy,omitempty"`
	Status       string     `json:"status"`
	Provider     string     `json:"provider,omitempty"`
	Tier         string     `json:"tier,omitempty"`
	AppVersion   string     `json:"app_version,omitempty"`
	DeploymentID *int64     `json:"deployment_id,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	OOMKilled    bool       `json:"oom_killed,omitempty"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	ExitSignal   string     `json:"exit_signal,omitempty"`
	ExitReason   string     `json:"exit_reason,omitempty"`
	LogUpdatedAt *time.Time `json:"log_updated_at,omitempty"`
	SizeBytes    int64      `json:"size_bytes"`
	HasLog       bool       `json:"has_log"`
	// StreamAvailable is false for runtimes whose application output is retained
	// by an external provider rather than copied into ShinyHub's local log file.
	StreamAvailable bool                  `json:"stream_available"`
	InlineAvailable bool                  `json:"inline_available"`
	ExternalLogs    *process.ExternalLogs `json:"external_logs,omitempty"`
}

// handleLogSources lists both live replica rows and retained on-disk logs. A
// scaled-down replica no longer has a DB row, but its log remains useful and is
// surfaced as stopped. Conversely a just-starting replica can have metadata
// before it emits its first byte, so it is returned with has_log=false.
func (s *Server) handleLogSources(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	if s.manager == nil {
		writeError(w, http.StatusNotFound, "no log sources available")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid log source query")
		return
	}
	var deploymentID int64
	if values, ok := query["deployment_id"]; ok {
		deploymentID, err = strconv.ParseInt(values[0], 10, 64)
		if err != nil || deploymentID <= 0 || len(values) != 1 || query.Has("development_session_id") {
			writeError(w, http.StatusBadRequest, "specify one positive deployment_id without a development session")
			return
		}
	}
	deploymentIDs, filtered, filterErr := s.developmentDeploymentFilter(r, app.ID)
	if filterErr != nil {
		writeError(w, http.StatusBadRequest, filterErr.Error())
		return
	}

	replicas, err := s.store.ListReplicas(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	replicaByIndex := make(map[int]*db.Replica, len(replicas))
	for _, rep := range replicas {
		replicaByIndex[rep.Index] = rep
	}
	liveByIndex := make(map[int]*process.ProcessInfo)
	for _, live := range s.manager.AllForSlug(slug) {
		if live == nil {
			continue
		}
		liveByIndex[live.Index] = live
	}

	files, err := s.manager.LogRuns(slug)
	if err != nil {
		writeInternal(w, r, "could not list log sources", err)
		return
	}
	fileByRun := make(map[string]process.LogSource, len(files))
	for _, file := range files {
		fileByRun[file.RunID] = file
	}

	runs, err := s.logSourceRuns(app.ID, deploymentID, replicaByIndex, liveByIndex)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	runIDs := make([]string, len(runs))
	for i, run := range runs {
		runIDs[i] = run.RunID
	}
	sharedStats, err := s.store.AppLogStatsForRuns(runIDs)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	out := make([]*logSourceResponse, 0, len(runs)+len(replicas))
	seenCurrent := make(map[int]bool)
	for _, run := range runs {
		if filtered && (run.DeploymentID == nil || !deploymentIDs[*run.DeploymentID]) {
			continue
		}
		// Replica numbers are reused. Attempt history must retain the recorded
		// exit state even while a different deployment serves on this index.
		current := deploymentID == 0 && !seenCurrent[run.ReplicaIndex] &&
			matchesLogOwner(run, replicaByIndex[run.ReplicaIndex], liveByIndex[run.ReplicaIndex])
		if current {
			seenCurrent[run.ReplicaIndex] = true
		}
		started := run.StartedAt
		externalLogs := decodeExternalLogs(run.ExternalLogs)
		src := &logSourceResponse{
			SourceID: run.RunID, RunID: run.RunID, Replica: run.ReplicaIndex,
			Current: current, Status: run.Status, Provider: run.Provider,
			Tier: run.Tier, AppVersion: run.AppVersion,
			DeploymentID: run.DeploymentID, UpdatedAt: run.StartedAt,
			StartedAt: &started, FinishedAt: run.FinishedAt, OOMKilled: run.OOMKilled,
			ExitCode: run.ExitCode, ExitSignal: run.Signal, ExitReason: run.ExitReason,
			ExternalLogs:    externalLogs,
			InlineAvailable: s.providerLogs.available(externalLogs),
		}
		if file, ok := fileByRun[run.RunID]; ok {
			modified := file.ModifiedAt
			src.HasLog = true
			src.SizeBytes = file.SizeBytes
			src.LogUpdatedAt = &modified
		}
		if stats, ok := sharedStats[run.RunID]; ok {
			updated := stats.UpdatedAt
			src.HasLog = stats.SizeBytes > 0
			src.SizeBytes = stats.SizeBytes
			src.LogUpdatedAt = &updated
		}
		if current {
			applyCurrentLogSourceState(src, replicaByIndex[run.ReplicaIndex], liveByIndex[run.ReplicaIndex])
		}
		src.StreamAvailable = src.Provider != "fargate" && externalLogs == nil
		out = append(out, src)
	}

	if deploymentID > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"sources": out})
		return
	}

	legacy, err := s.manager.LogSources(slug)
	if err != nil {
		writeInternal(w, r, "could not list log sources", err)
		return
	}
	for _, log := range legacy {
		if filtered {
			continue
		}
		modified := log.ModifiedAt
		current := !seenCurrent[log.Index]
		src := &logSourceResponse{
			SourceID: fmt.Sprintf("legacy-%d", log.Index), Replica: log.Index,
			Current: current, Legacy: true, Status: "stopped", UpdatedAt: modified,
			LogUpdatedAt: &modified, SizeBytes: log.SizeBytes, HasLog: true,
			StreamAvailable: true,
		}
		if current {
			applyCurrentLogSourceState(src, replicaByIndex[log.Index], liveByIndex[log.Index])
		}
		out = append(out, src)
	}

	// A provider may expose a live replica before its first local byte or run
	// record (notably externally-retained Fargate output). Keep it visible.
	for index, rep := range replicaByIndex {
		if filtered && (rep.DeploymentID == nil || !deploymentIDs[*rep.DeploymentID]) {
			continue
		}
		if seenCurrent[index] {
			continue
		}
		foundLegacy := false
		for _, src := range out {
			if src.Replica == index && src.Current {
				foundLegacy = true
				break
			}
		}
		if foundLegacy {
			continue
		}
		src := &logSourceResponse{SourceID: fmt.Sprintf("replica-%d", index), Replica: index, Current: true}
		applyCurrentLogSourceState(src, rep, liveByIndex[index])
		src.StreamAvailable = src.Provider != "fargate"
		out = append(out, src)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Current != out[j].Current {
			return out[i].Current
		}
		if out[i].Current && out[i].Replica != out[j].Replica {
			return out[i].Replica < out[j].Replica
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

// History is bounded, but a long-lived serving run can predate the entire
// page. Include its identity so the viewer never falls back to a reused slot.
func (s *Server) logSourceRuns(appID, deploymentID int64, replicas map[int]*db.Replica, live map[int]*process.ProcessInfo) ([]*db.AppLogRun, error) {
	const limit = 100
	if deploymentID > 0 {
		return s.store.ListDeploymentLogRuns(appID, deploymentID, limit)
	}
	runs, err := s.store.ListAppLogRuns(appID, limit)
	if err != nil || len(runs) < limit {
		return runs, err
	}
	unfinished, err := s.store.ListUnfinishedAppLogRuns(appID)
	if err != nil {
		return nil, err
	}
	included := make(map[string]bool, len(runs))
	for _, run := range runs {
		included[run.RunID] = true
	}
	for _, run := range unfinished {
		idx := run.ReplicaIndex
		if !included[run.RunID] && (replicas[idx] != nil || live[idx] != nil) && matchesLogOwner(run, replicas[idx], live[idx]) {
			runs = append(runs, run)
		}
	}
	return runs, nil
}

func (s *Server) runLogReader(slug string, run *db.AppLogRun) (appLogReader, bool, error) {
	_, shared, err := s.store.AppLogEndOffset(run.RunID)
	if err != nil {
		return nil, false, err
	}
	if shared || (s.store.IsPostgres() && run.Provider != "fargate") {
		return s.store.NewAppLogReader(run.RunID), true, nil
	}
	reader, ok := s.manager.LogRunReader(slug, run.ReplicaIndex, run.RunID)
	return reader, ok, nil
}

func decodeExternalLogs(raw string) *process.ExternalLogs {
	if raw == "" || len(raw) > 16*1024 {
		return nil
	}
	var details process.ExternalLogs
	if json.Unmarshal([]byte(raw), &details) != nil || (details.Provider != "aws_ecs" && details.Provider != "systemd_journal") ||
		details.Resource == "" || len(details.Resource) > 2048 {
		return nil
	}
	if details.Provider == "systemd_journal" {
		return &process.ExternalLogs{Provider: details.Provider, Resource: details.Resource}
	}
	if details.ConsoleURL != "" {
		if !isSafeExternalLogURL(details.ConsoleURL,
			"console.aws.amazon.com",
			"console.amazonaws.cn",
			"console.amazonaws-us-gov.com",
		) {
			details.ConsoleURL = ""
		}
	}
	if details.LogURL != "" {
		host := cloudWatchConsoleHost(details.Resource, details.Region)
		if host == "" || !isSafeExternalLogURL(details.LogURL, host) {
			details.LogURL = ""
		}
	}
	return &details
}

func isSafeExternalLogURL(raw string, allowedHosts ...string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	for _, host := range allowedHosts {
		if u.Hostname() == host {
			return true
		}
	}
	return false
}

func cloudWatchConsoleHost(resource, region string) string {
	parts := strings.SplitN(resource, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "ecs" || parts[3] != region || region == "" {
		return ""
	}
	suffix := ""
	switch parts[1] {
	case "aws":
		suffix = ".console.aws.amazon.com"
	case "aws-cn":
		suffix = ".console.amazonaws.cn"
	case "aws-us-gov":
		suffix = ".console.amazonaws-us-gov.com"
	default:
		return ""
	}
	return region + suffix
}

// Prefer the concrete execution. Recovery may only have its deployment,
// and older runs without either identity rely on newest-first ordering.
func matchesLogOwner(run *db.AppLogRun, rep *db.Replica, live *process.ProcessInfo) bool {
	if live != nil {
		if live.LogRunID != "" {
			return live.LogRunID == run.RunID
		}
		if live.DeploymentID != 0 {
			return run.DeploymentID != nil && *run.DeploymentID == live.DeploymentID
		}
	}
	if rep != nil && rep.DeploymentID != nil {
		return run.DeploymentID != nil && *run.DeploymentID == *rep.DeploymentID
	}
	return true
}

func applyCurrentLogSourceState(src *logSourceResponse, rep *db.Replica, live *process.ProcessInfo) {
	if rep != nil {
		src.Status, src.Provider, src.Tier = rep.Status, rep.Provider, rep.Tier
		src.AppVersion, src.DeploymentID, src.UpdatedAt = rep.AppVersion, rep.DeploymentID, rep.UpdatedAt
	}
	if live != nil {
		src.Status = string(live.Status)
		if live.Provider != "" {
			src.Provider = live.Provider
		}
		if live.Tier != "" {
			src.Tier = live.Tier
		}
		if live.AppVersion != "" {
			src.AppVersion = live.AppVersion
		}
		if live.DeploymentID != 0 {
			id := live.DeploymentID
			src.DeploymentID = &id
		}
	}
	if src.Status == "" {
		src.Status = "unknown"
	}
}

// handleLogs returns log lines for the given app.
//
// The optional query params are:
//   - ?replica=N    (default 0) — which replica's latest log to read.
//   - ?run=UUID     — an immutable execution, or "legacy" for pre-upgrade logs.
//   - ?tail=N       (default 200, 1..10000) — initial-burst line count.
//   - ?follow=BOOL  (default true) — when true emits SSE and follows new
//     output; when false returns a single plain-text response containing
//     the tailed lines and closes the connection. The plain-text shape is
//     the kubectl/docker `--no-follow` style, suitable for one-shot
//     scripted fetches without an SSE parser.
//   - ?download=BOOL (default false) — when true returns every byte currently
//     retained for the selected run as an attachment. This takes precedence
//     over tail/follow and is intended for authoritative UI exports.
//
// Access is restricted to app managers (owners, admins, operators).
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}

	q := r.URL.Query()

	idx := 0
	if raw := q.Get("replica"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "replica index out of range")
			return
		}
		idx = n
	}

	tail := defaultLogTail
	if raw := q.Get("tail"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > maxLogTail {
			writeError(w, http.StatusBadRequest, "tail must be between 1 and "+strconv.Itoa(maxLogTail))
			return
		}
		tail = n
	}

	follow, ok := queryBool(w, q, "follow", true)
	if !ok {
		return
	}
	download, ok := queryBool(w, q, "download", false)
	if !ok {
		return
	}
	providerRead, ok := queryBool(w, q, "provider", false)
	if !ok {
		return
	}
	if providerRead {
		runID := q.Get("run")
		if runID == "" || runID == "legacy" {
			writeError(w, http.StatusBadRequest, "provider logs require an immutable run")
			return
		}
		run, err := s.store.GetAppLogRun(app.ID, runID)
		if err != nil || run.ReplicaIndex != idx {
			writeError(w, http.StatusNotFound, "no log available")
			return
		}
		details := decodeExternalLogs(run.ExternalLogs)
		if !s.providerLogs.available(details) {
			writeError(w, http.StatusServiceUnavailable, "provider logs are not available through ShinyHub")
			return
		}
		cursor := q.Get("cursor")
		if len(cursor) > 4096 {
			writeError(w, http.StatusBadRequest, "provider cursor is too long")
			return
		}
		started := time.Now()
		page, shared, err := s.providerLogs.read(r.Context(), *details, cursor, int32(tail))
		result := "ok"
		if shared {
			result = "shared"
		}
		if errors.Is(err, process.ErrExternalLogsThrottled) {
			result = "throttled"
		} else if err != nil {
			result = "error"
		}
		if s.metrics != nil {
			s.metrics.RecordProviderLogRead(result, time.Since(started))
		}
		if err != nil {
			slog.WarnContext(r.Context(), "read provider logs", "slug", slug, "run_id", runID, "err", err)
			if errors.Is(err, process.ErrExternalLogsThrottled) {
				w.Header().Set("Retry-After", "5")
				writeError(w, http.StatusTooManyRequests, "provider logs are busy; retry shortly")
				return
			}
			writeError(w, http.StatusBadGateway, "provider logs are temporarily unavailable")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, page)
		return
	}

	if s.manager == nil {
		writeError(w, http.StatusNotFound, "no log available")
		return
	}
	var lr appLogReader
	var hasReader bool
	if runID := q.Get("run"); runID != "" {
		if runID == "legacy" {
			lr, hasReader = s.manager.LegacyLogReader(slug, idx)
		} else {
			run, err := s.store.GetAppLogRun(app.ID, runID)
			if err != nil || run.ReplicaIndex != idx {
				writeError(w, http.StatusNotFound, "no log available")
				return
			}
			lr, hasReader, err = s.runLogReader(slug, run)
			if err != nil {
				writeInternal(w, r, "internal server error", err)
				return
			}
		}
	} else if s.store.IsPostgres() {
		runs, err := s.store.ListAppLogRuns(app.ID, 100)
		if err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
		for _, run := range runs {
			if run.ReplicaIndex == idx && run.Provider != "fargate" {
				lr, hasReader = s.store.NewAppLogReader(run.RunID), true
				break
			}
		}
	} else {
		lr, hasReader = s.manager.LogReader(slug, idx)
	}
	if !hasReader {
		writeError(w, http.StatusNotFound, "no log available")
		return
	}
	if download {
		runName := q.Get("run")
		if runName == "" {
			runName = "current"
		}
		writeLogsDownload(w, r, lr, fmt.Sprintf("%s-replica-%d-%s.log", slug, idx, runName))
		return
	}

	if !follow {
		writeLogsPlain(w, lr, tail)
		return
	}
	streamLogReader(w, r, lr, tail, s.followLog(r, app))
}

// writeLogsDownload emits a byte-exact retained snapshot. Unlike the plain
// one-shot endpoint, it neither normalizes line endings nor adds a trailing
// newline, and it is not constrained by the interactive tail limit.
func writeLogsDownload(w http.ResponseWriter, r *http.Request, lr appLogReader, filename string) {
	data, err := lr.ReadAll()
	if err != nil {
		writeInternal(w, r, "could not download log", err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// writeLogsPlain emits a one-shot, plain-text response: the last `tail` lines
// of the log, one per line, with a trailing newline. Suitable for scripted
// callers that pipe the output to tail/grep without parsing SSE frames.
func writeLogsPlain(w http.ResponseWriter, lr appLogReader, tail int) {
	lines, err := lr.Tail(tail)
	if err != nil {
		slog.Warn("logs tail", "err", err)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
}

// streamLogFile is a path-based wrapper used by per-run schedule log streaming.
func streamLogFile(w http.ResponseWriter, r *http.Request, path string, follow *logFollow) bool {
	return streamLogReader(w, r, process.NewLogReader(path), defaultLogTail, follow)
}

// writeLogFilePlain is a path-based wrapper for a one-shot plain-text dump of a
// log file, used by per-run schedule log fetches with follow=false.
func writeLogFilePlain(w http.ResponseWriter, path string, tail int) {
	writeLogsPlain(w, process.NewLogReader(path), tail)
}

// streamLogReader writes a cursor-bearing SSE response: an atomic initial tail,
// then output strictly after that snapshot. EventSource automatically sends the
// last received id as Last-Event-ID when reconnecting, so resumed requests skip
// the initial tail and continue without gaps or replay.
// When follow is nil, the tail is flushed and the connection is closed
// immediately, which suits completed schedule runs whose log files are static.
//
// It returns false when the response ended because the reader may no longer read
// the log. The reconnect of the client is then answered like any new request.
func streamLogReader(w http.ResponseWriter, r *http.Request, lr appLogReader, tail int, follow *logFollow) bool {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return true
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	cursor, resumed := lastEventCursor(r)
	if !resumed {
		records, snapshotEnd, err := lr.SnapshotTail(tail)
		if err != nil {
			slog.WarnContext(r.Context(), "logs snapshot tail", "err", err)
		} else {
			cursor = snapshotEnd
		}
		for _, record := range records {
			writeLogEvent(w, record)
		}
	}
	flusher.Flush()

	if follow == nil {
		return true
	}

	// Follow new output until the client disconnects or loses access.
	ch := make(chan logstream.Record, 64)
	// followDone ends the response if the follower stops on its own, which it
	// does only after a contained panic (on the normal path it returns when the
	// request context ends, and that case returns first). The client then
	// reconnects with Last-Event-ID instead of holding a stream that only ever
	// emits heartbeats.
	followDone := make(chan struct{})
	safego.Go("log follow", func() {
		defer close(followDone)
		lr.FollowFrom(r.Context(), cursor, ch)
	})

	heartbeat := time.NewTicker(follow.heartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return true
		case <-followDone:
			return true
		case record := <-ch:
			writeLogEvent(w, record)
			flusher.Flush()
		case <-heartbeat.C:
			if !follow.allowed() {
				return false
			}
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}

func lastEventCursor(r *http.Request) (int64, bool) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		return 0, false
	}
	cursor, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || cursor < 0 {
		return 0, false
	}
	return cursor, true
}

func writeLogEvent(w http.ResponseWriter, record logstream.Record) {
	switch record.StreamState {
	case logstream.StreamDegraded:
		fmt.Fprint(w, "event: stream-degraded\ndata: Live output is temporarily delayed while retained log storage recovers\n\n")
		return
	case logstream.StreamRecovered:
		fmt.Fprint(w, "event: stream-recovered\ndata: Live output delivery recovered\n\n")
		return
	}
	if record.GapBefore {
		fmt.Fprint(w, "event: retention-gap\ndata: Output before this point is no longer retained\n\n")
	}
	fmt.Fprintf(w, "id: %d\ndata: %s\n\n", record.EndOffset, record.Line)
}
