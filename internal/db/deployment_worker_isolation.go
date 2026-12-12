package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type ServingWorkerIsolationReader interface {
	GetServingDeployment(int64) (*Deployment, error)
	GetDeploymentWorkerIsolation(int64) (string, error)
}

// ResolveServingWorkerIsolation prefers the durable serving generation policy.
// Desired app settings may already describe a replacement that has not started.
func ResolveServingWorkerIsolation(reader ServingWorkerIsolationReader, app *App, defaultIsolation string) (string, error) {
	deployment, err := reader.GetServingDeployment(app.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	isolation := ""
	if err == nil && deployment != nil && deployment.Status == DeploymentSucceeded {
		isolation, err = reader.GetDeploymentWorkerIsolation(deployment.ID)
		if err != nil {
			return "", err
		}
	}
	return effectiveWorkerIsolation(isolation, app.WorkerIsolation, defaultIsolation)
}

// The serving deployment is the active generation when it succeeded,
// otherwise the newest succeeded release excluding serving-only activations.
// Keep the choice of deployment independent of its recorded policy. A blank
// policy on the serving generation must never pick an older deployment.
const servingWorkerJoinSQL = `
	FROM apps a
	JOIN deployments d ON d.id = COALESCE(
		(SELECT x.id FROM deployments x
		  WHERE x.id = a.active_deployment_id AND x.app_id = a.id AND x.status = 'succeeded'),
		(SELECT id FROM deployments
		  WHERE app_id = a.id AND status = 'succeeded' AND serving_activation_id IS NULL
		  ORDER BY id DESC LIMIT 1))`

// ServingWorkerIsolation resolves the same answer as
// ResolveServingWorkerIsolation over this store, in a single query.
func (s *Store) ServingWorkerIsolation(app *App, defaultIsolation string) (string, error) {
	var recorded string
	err := s.db.QueryRow("SELECT d.worker_isolation"+servingWorkerJoinSQL+" WHERE a.id = ?", app.ID).Scan(&recorded)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return effectiveWorkerIsolation(recorded, app.WorkerIsolation, defaultIsolation)
}

// ServingWorkerIsolationForApps resolves the serving policy for a page of
// apps. A missing deployment and a legacy deployment without a recorded mode
// both use the desired policy from the supplied app snapshot. An invalid
// mode leaves only that app out of the result and returns an error alongside
// the valid modes. A query failure returns no modes.
func (s *Store) ServingWorkerIsolationForApps(apps []*App, defaultIsolation string) (map[int64]string, error) {
	if len(apps) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(apps))
	for i, app := range apps {
		ids[i] = app.ID
	}
	ph, args := inPlaceholders(ids)
	rows, err := s.db.Query("SELECT a.id, d.worker_isolation"+servingWorkerJoinSQL+" WHERE a.id IN ("+ph+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	modes := make(map[int64]string, len(apps))
	for rows.Next() {
		var id int64
		var mode string
		if err := rows.Scan(&id, &mode); err != nil {
			return nil, err
		}
		modes[id] = mode
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var invalid []error
	for _, app := range apps {
		mode, err := effectiveWorkerIsolation(modes[app.ID], app.WorkerIsolation, defaultIsolation)
		if err != nil {
			invalid = append(invalid, fmt.Errorf("app %d: %w", app.ID, err))
			delete(modes, app.ID)
			continue
		}
		modes[app.ID] = mode
	}
	return modes, errors.Join(invalid...)
}

// effectiveWorkerIsolation applies the fallback chain to a serving deployment's
// recorded isolation: the app's desired setting, then the server default, then
// multiplex. It rejects a value that is not a known isolation mode.
func effectiveWorkerIsolation(recorded, desired, defaultIsolation string) (string, error) {
	isolation := recorded
	if isolation == "" {
		isolation = desired
	}
	if isolation == "" {
		isolation = defaultIsolation
	}
	if isolation == "" {
		isolation = "multiplex"
	}
	if !validDeploymentWorkerIsolation(isolation) {
		return "", fmt.Errorf("invalid serving worker isolation %q", isolation)
	}
	return isolation, nil
}

func validDeploymentWorkerIsolation(isolation string) bool {
	return isolation == "multiplex" || isolation == "grouped" || isolation == "per_session"
}

func (s *Store) GetDeploymentWorkerIsolation(id int64) (string, error) {
	var isolation string
	err := s.db.QueryRow("SELECT worker_isolation FROM deployments WHERE id=?", id).Scan(&isolation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return isolation, err
}

// RecordDeploymentWorkerIsolation initializes a legacy snapshot or confirms it.
// A live generation's policy can never silently change with desired settings.
func (s *Store) RecordDeploymentWorkerIsolation(appID, id int64, isolation string) error {
	return s.writeDeploymentWorkerIsolation(appID, id, isolation, false)
}

// ReplaceStoppedDeploymentWorkerIsolation requires the caller to confirm stop.
// Durable identities must be removed before a structural restart can proceed.
func (s *Store) ReplaceStoppedDeploymentWorkerIsolation(appID, id int64, isolation string) error {
	return s.writeDeploymentWorkerIsolation(appID, id, isolation, true)
}

func (s *Store) writeDeploymentWorkerIsolation(appID, id int64, isolation string, replace bool) error {
	if !validDeploymentWorkerIsolation(isolation) {
		return fmt.Errorf("invalid deployment worker isolation %q", isolation)
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), appID)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var owner int64
	var previous string
	if err := tx.QueryRow("SELECT app_id,worker_isolation FROM deployments WHERE id=?", id).Scan(&owner, &previous); err != nil {
		return err
	}
	if owner != appID {
		return fmt.Errorf("deployment %d belongs to another app", id)
	}
	if replace {
		var rows int
		if err := tx.QueryRow("SELECT COUNT(*) FROM deployment_replicas WHERE deployment_id=?", id).Scan(&rows); err != nil {
			return err
		}
		if rows != 0 {
			return fmt.Errorf("deployment %d still has recorded workers", id)
		}
		if err := tx.QueryRow("SELECT COUNT(*) FROM replicas WHERE app_id=? AND pid IS NOT NULL", appID).Scan(&rows); err != nil {
			return err
		}
		if rows != 0 {
			return fmt.Errorf("app %d still has recorded fixed processes", appID)
		}
		if isolation == "grouped" || isolation == "per_session" {
			if _, err := tx.Exec("DELETE FROM replicas WHERE app_id=? AND pid IS NULL", appID); err != nil {
				return err
			}
		}
	} else if previous != "" && previous != isolation {
		return fmt.Errorf("deployment %d isolation is %s, not %s", id, previous, isolation)
	}
	if _, err := tx.Exec("UPDATE deployments SET worker_isolation=? WHERE id=?", isolation, id); err != nil {
		return err
	}
	return tx.Commit()
}
