package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// Lose only the acknowledgement. The real transaction still commits.
type lostScaleUpAck struct{ dialect }

func (d lostScaleUpAck) beginWrite(ctx context.Context, conn *sql.DB, lock int64) (writeTx, error) {
	tx, err := d.dialect.beginWrite(ctx, conn, lock)
	return lostScaleUpAckTx{tx}, err
}

type lostScaleUpAckTx struct{ writeTx }

func (tx lostScaleUpAckTx) Commit() error {
	if err := tx.writeTx.Commit(); err != nil {
		return err
	}
	return errors.New("lost commit acknowledgement")
}

func TestScaleUpLostCommitAcknowledgement(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUser(CreateUserParams{Username: "owner", PasswordHash: "h", Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateApp(CreateAppParams{Slug: "grow", Name: "Grow", OwnerID: 1}); err != nil {
		t.Fatal(err)
	}
	app, err := s.GetAppBySlug("grow")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertReplica(UpsertReplicaParams{AppID: app.ID, Index: 1, Status: "starting", DesiredState: ReplicaDesiredGrowing, WorkerID: "node"}); err != nil {
		t.Fatal(err)
	}
	s.d = lostScaleUpAck{s.d}
	slot := &Replica{AppID: app.ID, Index: 1, WorkerID: "node"}
	placement := ""
	if err := s.CommitScaleUp(slot, &placement); err != nil {
		t.Errorf("published worker would be stopped on rollback: %v", err)
	}
	got, err := s.GetAppBySlug("grow")
	if err != nil || got.Replicas != 2 {
		t.Fatalf("growth did not commit: app=%+v err=%v", got, err)
	}

	// Manual growth has already saved the target and must leave it intact.
	if err := s.UpdateAppReplicas(app.ID, 4); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertReplica(UpsertReplicaParams{AppID: app.ID, Index: 2, Status: "starting", DesiredState: ReplicaDesiredGrowing, WorkerID: "node"}); err != nil {
		t.Fatal(err)
	}
	slot.Index = 2
	if err := s.CommitScaleUp(slot, nil); err != nil {
		t.Errorf("manual publication would be rolled back: %v", err)
	}
	got, err = s.GetAppBySlug("grow")
	if err != nil || got.Replicas != 4 {
		t.Fatalf("manual target changed: app=%+v err=%v", got, err)
	}
}
