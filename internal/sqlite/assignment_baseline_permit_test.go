package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dayvidpham/provenance/internal/journal"
	"github.com/dayvidpham/provenance/pkg/ptypes"
	"github.com/google/uuid"
)

func TestClosedLegacyBaselinePermitLifecycle(t *testing.T) {
	for _, fault := range []bool{false, true} {
		t.Run(map[bool]string{false: "success-and-replay", true: "rollback"}[fault], func(t *testing.T) {
			db := openPoolFileDB(t)
			actor := registerSoftwareActor(t, db, "baseline-permit")
			bootstrap := genesisBoot(t, db, actor)
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			id := ptypes.TaskID{Namespace: "baseline-permit", UUID: uuid.New()}
			row := journal.LegacyTaskRow{ID: id, Status: journal.TaskStatusClosed, RawOwner: "legacy-owner", CreatedAt: now, UpdatedAt: now, ClosedAt: &now}
			if err := db.SeedLegacyTask(row); err != nil {
				t.Fatal(err)
			}
			input := journal.MigrationInput{System: actor, BootstrapAuthority: bootstrap, Legacy: []journal.LegacyTaskRow{row}, Owners: map[string]journal.ActorID{"legacy-owner": actor}}
			if fault {
				_, err := db.AdversarialMigrateWithFault(input, 0)
				if !errors.Is(err, journal.ErrMigrationFault) {
					t.Fatalf("fault: %v", err)
				}
			} else {
				result, err := db.MigrateLegacyBaseline(input)
				if err != nil || result.BaselineAnchorsCreated != 1 {
					t.Fatalf("migration=%+v err=%v", result, err)
				}
				replay, err := db.MigrateLegacyBaseline(input)
				if err != nil || replay.ShortCircuited != 1 {
					t.Fatalf("replay=%+v err=%v", replay, err)
				}
			}
			var permits int
			if err := db.db.QueryRow(`SELECT COUNT(*) FROM journal_assignment_baseline_permits`).Scan(&permits); err != nil || permits != 0 {
				t.Fatalf("permits=%d err=%v", permits, err)
			}
			active, err := db.EpisodeActive(journal.MigrationBaselineAssignmentID(id))
			if err != nil || active {
				t.Fatalf("legacy owner active=%v err=%v", active, err)
			}
		})
	}
}

func TestTasksRebuildFailureRestoresFence(t *testing.T) {
	db := openPoolFileDB(t)
	if _, err := db.db.Exec(`CREATE TABLE tasks_watermark_rebuild (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	scope, err := db.bindScope(context.Background(), projectionTargetLive)
	if err != nil {
		t.Fatal(err)
	}
	err = scope.rebuildTasksWatermark(tasksWatermarkNullable)
	if err == nil {
		scope.release()
		t.Fatal("conflicting rebuild table did not fail")
	}
	present, checkErr := scope.checkAssignmentFence()
	scope.release()
	if checkErr != nil || !present {
		t.Fatalf("fence after rollback present=%v err=%v", present, checkErr)
	}
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM tasks`).Scan(&count); err != nil {
		t.Fatalf("tasks missing after rollback: %v", err)
	}
}
