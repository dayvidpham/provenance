package sqlite

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dayvidpham/provenance/internal/journal"
	"github.com/dayvidpham/provenance/pkg/ptypes"
	"github.com/google/uuid"
)

func TestLegacyMigrationRefusesDamagedFence(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"missing", `DROP TRIGGER journal_assignment_start_fence`},
		{"altered", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`},
		{"permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`},
	} {
		for _, replay := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/fresh", true: "/replay"}[replay], func(t *testing.T) {
				db := openPoolFileDB(t)
				actor := registerSoftwareActor(t, db, "migration-fence")
				boot := genesisBoot(t, db, actor)
				now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				row := journal.LegacyTaskRow{ID: ptypes.TaskID{Namespace: "migration-fence", UUID: uuid.New()}, Status: journal.TaskStatusClosed, RawOwner: "owner", CreatedAt: now, UpdatedAt: now, ClosedAt: &now}
				if err := db.SeedLegacyTask(row); err != nil {
					t.Fatal(err)
				}
				input := journal.MigrationInput{System: actor, BootstrapAuthority: boot, Legacy: []journal.LegacyTaskRow{row}, Owners: map[string]journal.ActorID{"owner": actor}}
				if replay {
					if _, err := db.MigrateLegacyBaseline(input); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := db.db.Exec(tc.mutation); err != nil {
					t.Fatal(err)
				}
				before := snapshotAllDurableTables(t, db)
				if _, err := db.MigrateLegacyBaseline(input); err == nil || !strings.Contains(err.Error(), "fence") {
					t.Fatalf("migration error=%v; want fence refusal", err)
				}
				if after := snapshotAllDurableTables(t, db); !reflect.DeepEqual(before, after) {
					t.Fatal("refused migration changed durable rows")
				}
			})
		}
	}
}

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
