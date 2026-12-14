package db

// SetUploadCleanupPending records permission to reconsider a stopped upload
// after a backup or schedule releases it. A failure write can still be in
// flight, so removal also requires a terminal outcome at collection time.
func (s *Store) SetUploadCleanupPending(id int64, pending bool) error {
	_, err := s.db.Exec(`UPDATE deployments SET upload_cleanup_pending = ? WHERE id = ?`, boolToInt(pending), id)
	return err
}

// RejectedUploads returns only a failed or blocked upload with exclusive
// ownership of its paths. Restores and rollbacks can reuse a bundle.
func (s *Store) RejectedUploads(appID int64) ([]Deployment, error) {
	rows, err := s.db.Query(`
		SELECT d.id, d.version, d.bundle_dir
		FROM deployments d JOIN apps a ON a.id = d.app_id
		WHERE d.app_id = ? AND d.upload_cleanup_pending = 1
		  AND d.status IN ('failed', 'blocked')
		  AND (a.active_deployment_id IS NULL OR a.active_deployment_id <> d.id)
		  AND NOT EXISTS (
		      SELECT 1 FROM deployments other
		      WHERE other.app_id = d.app_id AND other.id <> d.id
		        AND (other.bundle_dir = d.bundle_dir OR other.version = d.version)
		  )`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Deployment
	for rows.Next() {
		d := Deployment{AppID: appID}
		if err := rows.Scan(&d.ID, &d.Version, &d.BundleDir); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
