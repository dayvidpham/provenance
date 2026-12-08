package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dayvidpham/provenance/internal/journal"
	"github.com/dayvidpham/provenance/pkg/ptypes"
	"github.com/google/uuid"
)

func TestHistoricalFixtureDowngradeChecksFence(t *testing.T) {
	for _, tc := range []struct {
		name, mutation string
		wantError      bool
	}{
		{"valid", "", false},
		{"absent", `DROP TRIGGER journal_assignment_start_fence; DROP TABLE journal_assignment_baseline_permits; DROP TABLE journal_assignment_fence; DROP TABLE provenance_assignment_fence_installed`, false},
		{"missing", `DROP TRIGGER journal_assignment_start_fence`, true},
		{"altered", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`, true},
		{"permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`, true},
		{"invalid-state", `DELETE FROM journal_assignment_fence`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, downgrade := range []struct {
				name string
				run  func(*DB) error
			}{
				{"journal", (*DB).AdversarialRemoveJournalOperationFK},
				{"operations", (*DB).AdversarialInstallV1OperationConstraint},
			} {
				t.Run(downgrade.name, func(t *testing.T) {
					db := openPoolFileDB(t)
					if tc.mutation != "" {
						if _, err := db.db.Exec(tc.mutation); err != nil {
							t.Fatal(err)
						}
					}
					var before string
					if err := db.db.QueryRow(`SELECT COALESCE(group_concat(type || ':' || name || ':' || sql, '|'),'') FROM (SELECT type,name,sql FROM sqlite_master WHERE name IN ('journal_assignment_fence','journal_assignment_baseline_permits','journal_assignment_start_fence') ORDER BY name)`).Scan(&before); err != nil {
						t.Fatal(err)
					}
					err := downgrade.run(db)
					if (err != nil) != tc.wantError {
						t.Fatalf("downgrade error=%v, want error=%v", err, tc.wantError)
					}
					if tc.wantError {
						var after string
						if err := db.db.QueryRow(`SELECT group_concat(type || ':' || name || ':' || sql, '|') FROM (SELECT type,name,sql FROM sqlite_master WHERE name IN ('journal_assignment_fence','journal_assignment_baseline_permits','journal_assignment_start_fence') ORDER BY name)`).Scan(&after); err != nil {
							t.Fatal(err)
						}
						if before != after {
							t.Fatal("failed downgrade changed fence objects")
						}
					}
				})
			}
		})
	}
}

// The prior generic writer allowed two starts without a predecessor. Here the
// same generic operation shape is folded with the fence absent; this does not
// claim to execute an old binary. The real reducer makes the journal, canonical
// receipts and projections, rather than manufacturing raw journal rows.
func TestHistoricalOverlappingAssignmentsSurviveActivation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overlap.db")
	db, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := db.RegisterSoftwareAgent("overlap", "writer", "1", "test")
	if err != nil {
		t.Fatal(err)
	}
	actor := agent.ID
	authority := genesisBoot(t, db, actor)
	task := ptypes.TaskID{Namespace: "overlap", UUID: uuid.New()}
	_, err = db.Apply(journal.OperationInput{OperationID: "overlap-create", ActorID: actor, AuthorityJournalID: &authority, CommandDigest: []byte("create"), RecordedAt: time.Now().UnixNano(), Effects: []journal.Effect{{Sort: journal.EffectTaskCreate, TaskID: task, Title: "overlap", Type: ptypes.TaskTypeTask, Priority: ptypes.PriorityMedium, Phase: ptypes.PhaseUnscoped}}})
	if err != nil {
		t.Fatal(err)
	}
	scope, err := db.bindScope(context.Background(), projectionTargetLive)
	if err != nil {
		t.Fatal(err)
	}
	err = runImmediateTransaction(scope.ctx, scope.conn, scope.removeAssignmentFenceForHistoricalFixture)
	scope.release()
	if err != nil {
		t.Fatal(err)
	}
	start := func(id string) journal.OperationInput {
		return journal.OperationInput{OperationID: journal.OperationID("overlap-" + id), ActorID: actor, AuthorityJournalID: &authority, CommandDigest: []byte(id), RecordedAt: time.Now().UnixNano(), Effects: []journal.Effect{{Sort: journal.EffectAssignmentStart, TaskID: task, AssignmentID: journal.AssignmentID(id), SlotID: journal.SlotOwnerResponsibility, Occupant: actor}}}
	}
	for _, id := range []string{"first", "second"} {
		if _, err := db.AdversarialApplyPreFence(start(id)); err != nil {
			t.Fatalf("create pre-fence %s: %v", id, err)
		}
	}
	before := overlapSnapshot(t, db, task)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, nil)
	if err != nil {
		t.Fatalf("activate historical overlap: %v", err)
	}
	defer db.Close()
	if err := db.VerifyIntegrity(); err != nil {
		t.Fatalf("integrity after activation: %v", err)
	}
	if _, err := db.ReplayProjections(); err != nil {
		t.Fatalf("replay historical overlap: %v", err)
	}
	if after := overlapSnapshot(t, db, task); !reflect.DeepEqual(before, after) {
		t.Fatalf("activation or replay changed history: before=%v after=%v", before, after)
	}
	if _, err := db.Apply(start("third")); err == nil || !strings.Contains(err.Error(), "duplicate active owner") {
		t.Fatalf("competing generic start error=%v", err)
	}
	if after := overlapSnapshot(t, db, task); !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected start changed state: before=%v after=%v", before, after)
	}
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM journal_operations WHERE operation_id='overlap-third'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rejected operation count=%d error=%v", count, err)
	}
}

func overlapSnapshot(t *testing.T, db *DB, task ptypes.TaskID) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT e.assignment_id,e.actor_id,t.journal_id,t.transition_id FROM journal_authority_assignment_episodes e JOIN journal_authority_assignment_transitions t ON t.assignment_id=e.assignment_id WHERE e.task_id=?1 ORDER BY t.journal_id`, task.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var assignment, actor string
		var jid, transition int64
		if err := rows.Scan(&assignment, &actor, &jid, &transition); err != nil {
			t.Fatal(err)
		}
		result = append(result, fmt.Sprintf("%s:%s:%d:%d", assignment, actor, jid, transition))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 {
		t.Fatalf("historical transitions=%v, want two", result)
	}
	for _, query := range []string{
		`SELECT COALESCE(group_concat(printf('%d:%d:%s:%d:%s',journal_id,kind_id,quote(actor_id),recorded_at,quote(produced_by_operation_journal_id)),'|'),'') FROM (SELECT * FROM journal ORDER BY journal_id)`,
		`SELECT COALESCE(group_concat(printf('%d:%s:%s:%s:%s:%s:%s',journal_id,quote(operation_id),quote(authority_journal_id),hex(command_digest),hex(mutation_digest),quote(mutation_encoding_version),hex(canonical_mutation)),'|'),'') FROM (SELECT * FROM journal_operations ORDER BY journal_id)`,
		`SELECT printf('%s:%s:%s:%s:%s:%s:%s:%s',quote(owner_id),quote(status_id),quote(last_journal_id),quote(title),quote(description),quote(updated_at),quote(closed_at),quote(close_reason)) FROM tasks WHERE id=?1`,
	} {
		var value string
		var err error
		if strings.Contains(query, "?1") {
			err = db.db.QueryRow(query, task.String()).Scan(&value)
		} else {
			err = db.db.QueryRow(query).Scan(&value)
		}
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, value)
	}
	return result
}
