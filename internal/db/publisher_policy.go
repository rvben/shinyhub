package db

import "context"

// Policies belong to a slug, including before its creation and after deletion.
func (s *Store) TrustedPublisherRequired(ctx context.Context, slug string) (bool, error) {
	var required bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM trusted_publisher_apps WHERE slug=?)", slug).Scan(&required)
	return required, err
}

func (s *Store) SetTrustedPublisherRequired(ctx context.Context, slug string, required bool, audit AuditEventParams) error {
	tx, err := s.d.beginWrite(ctx, s.rawDB(), 0)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	query := "DELETE FROM trusted_publisher_apps WHERE slug=?"
	if required {
		query = "INSERT INTO trusted_publisher_apps(slug) VALUES (?) ON CONFLICT(slug) DO NOTHING"
	}
	result, err := tx.ExecContext(ctx, query, slug)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return tx.Commit()
	}
	audit.Action = "publisher_policy.set"
	audit.ResourceType = "app"
	audit.ResourceID = slug
	audit.Detail = AuditDetail(map[string]any{"required": required})
	if err := insertAuditEvent(tx.Exec, audit); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emitAuditLog(audit, nil)
	return nil
}
