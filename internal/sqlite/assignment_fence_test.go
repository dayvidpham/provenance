package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dayvidpham/provenance/internal/journal"
	"github.com/dayvidpham/provenance/pkg/ptypes"
	"github.com/google/uuid"
)

func TestAssignmentFenceMissingAfterActivationRefusesOpenWithoutWrites(t *testing.T) {
	for _, borrowed := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "borrowed"}[borrowed], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.db")
			store, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := store.bindScope(context.Background(), projectionTargetLive)
			if err != nil {
				t.Fatal(err)
			}
			current, err := scope.verifiedLedgerCurrent()
			scope.release()
			if err != nil || !current {
				t.Fatalf("fixture requires a current verified ledger: current=%v err=%v", current, err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			raw, err := sql.Open(sqliteDriverName, "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`DROP TRIGGER journal_assignment_start_fence; DROP TABLE journal_assignment_baseline_permits; DROP TABLE journal_assignment_fence; PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if borrowed {
				raw, err = sql.Open(sqliteDriverName, "file:"+path)
				if err != nil {
					t.Fatal(err)
				}
				store, err = OpenBorrowed(raw, nil)
				if store != nil {
					_ = store.Close()
				}
				_ = raw.Close()
			} else {
				store, err = Open(path, nil)
				if store != nil {
					_ = store.Close()
				}
			}
			if err == nil || !strings.Contains(err.Error(), "fence") {
				t.Fatalf("open error = %v; want missing fence refusal", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("refused open changed database bytes")
			}
		})
	}
}

func TestAssignmentFenceTamperRefusesNewWriteAndReplay(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"missing", `DROP TRIGGER journal_assignment_start_fence`},
		{"altered", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`},
		{"permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openPoolFileDB(t)
			actor := registerSoftwareActor(t, db, "fence-write")
			input := journal.OperationInput{OperationID: "fence-replay", ActorID: actor, CommandDigest: []byte("genesis"), Effects: []journal.Effect{{Sort: journal.EffectBootstrapAuthority, BootstrapLabel: "root", ResultSlot: "authority"}}}
			if _, err := db.Apply(input); err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.Exec(tc.mutation); err != nil {
				t.Fatal(err)
			}
			before := snapshotAllDurableTables(t, db)
			fresh := input
			fresh.OperationID = "fence-new"
			for _, operation := range []journal.OperationInput{input, fresh} {
				if _, err := db.Apply(operation); err == nil || !strings.Contains(err.Error(), "fence") {
					t.Fatalf("Apply(%s) error=%v; want fence refusal", operation.OperationID, err)
				}
				if _, err := db.ApplyBatch([]journal.OperationInput{operation}); err == nil || !strings.Contains(err.Error(), "fence") {
					t.Fatalf("ApplyBatch(%s) error=%v; want fence refusal", operation.OperationID, err)
				}
				if after := snapshotAllDurableTables(t, db); !reflect.DeepEqual(before, after) {
					t.Fatalf("Apply(%s) changed durable rows", operation.OperationID)
				}
			}
		})
	}
}

func TestAssignmentFenceTamperRefusesStartAndTransfer(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"missing", `DROP TRIGGER journal_assignment_start_fence`},
		{"altered", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`},
		{"permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openPoolFileDB(t)
			actor := registerSoftwareActor(t, db, "fence-assignment")
			boot := genesisBoot(t, db, actor)
			task := ptypes.TaskID{Namespace: "fence-assignment", UUID: uuid.New()}
			_, err := db.Apply(journal.OperationInput{OperationID: "fence-task", ActorID: actor, AuthorityJournalID: &boot, CommandDigest: []byte("create"), Effects: []journal.Effect{{Sort: journal.EffectTaskCreate, TaskID: task, Title: "task", Type: ptypes.TaskTypeTask, Priority: ptypes.PriorityMedium, Phase: ptypes.PhaseUnscoped}}})
			if err != nil {
				t.Fatal(err)
			}
			start := journal.OperationInput{OperationID: "fence-start", ActorID: actor, AuthorityJournalID: &boot, CommandDigest: []byte("start"), Effects: []journal.Effect{{Sort: journal.EffectAssignmentStart, ResultSlot: "start", TaskID: task, AssignmentID: "first", SlotID: journal.SlotOwnerResponsibility, Occupant: actor}}}
			started, err := db.ApplyInitialAssignment(start)
			if err != nil {
				t.Fatal(err)
			}
			authority := started.ResultSlots[0].ProducedJournalID
			transfer := journal.OperationInput{OperationID: "fence-transfer", ActorID: actor, AuthorityJournalID: &authority, CommandDigest: []byte("transfer"), Effects: []journal.Effect{
				{Sort: journal.EffectAssignmentEnd, TaskID: task, AssignmentID: "first", SlotID: journal.SlotOwnerResponsibility},
				{Sort: journal.EffectAssignmentStart, TaskID: task, AssignmentID: "second", Predecessor: "first", SlotID: journal.SlotOwnerResponsibility, Occupant: actor},
			}}
			if _, err := db.ApplyAssignmentTransfer(transfer); err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.Exec(tc.mutation); err != nil {
				t.Fatal(err)
			}
			before := snapshotAllDurableTables(t, db)
			freshStart, freshTransfer := start, transfer
			freshStart.OperationID, freshTransfer.OperationID = "fence-start-new", "fence-transfer-new"
			for _, call := range []struct {
				name string
				run  func() error
			}{
				{"start-replay", func() error { _, err := db.ApplyInitialAssignment(start); return err }},
				{"start-new", func() error { _, err := db.ApplyInitialAssignment(freshStart); return err }},
				{"transfer-replay", func() error { _, err := db.ApplyAssignmentTransfer(transfer); return err }},
				{"transfer-new", func() error { _, err := db.ApplyAssignmentTransfer(freshTransfer); return err }},
			} {
				if err := call.run(); err == nil || !strings.Contains(err.Error(), "fence") {
					t.Fatalf("%s error=%v; want fence refusal", call.name, err)
				}
				if after := snapshotAllDurableTables(t, db); !reflect.DeepEqual(before, after) {
					t.Fatalf("%s changed durable rows", call.name)
				}
			}
		})
	}
}

func TestAssignmentFenceOldBinaryFreshOpen(t *testing.T) {
	binary := os.Getenv("PROVENANCE_OLD_OPEN_BINARY")
	if binary == "" {
		t.Skip("supply the separately built previous-version opener")
	}
	path := filepath.Join(t.TempDir(), "fenced.db")
	store, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(binary, path).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "unexpected extra table journal_assignment_") {
		t.Fatalf("previous-version opener: error=%v output=%s", err, output)
	}
}

func TestAssignmentFenceSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE tasks (id TEXT PRIMARY KEY, status_id INTEGER NOT NULL)`,
		`CREATE TABLE journal (journal_id INTEGER PRIMARY KEY, produced_by_operation_journal_id INTEGER)`,
		`CREATE TABLE journal_operations (journal_id INTEGER PRIMARY KEY, operation_id TEXT NOT NULL)`,
		`CREATE TABLE journal_authority_assignment_episodes (assignment_id TEXT PRIMARY KEY, task_id TEXT NOT NULL, slot_id INTEGER NOT NULL, parent_assignment_id TEXT, predecessor_assignment_id TEXT)`,
		`CREATE TABLE journal_authority_assignment_transitions (journal_id INTEGER PRIMARY KEY, assignment_id TEXT NOT NULL, transition_id INTEGER NOT NULL)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	scope := &connScope{conn: conn, ctx: context.Background()}
	if err := scope.installAssignmentFence(); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO tasks VALUES ('open',0),('closed',2)`,
		`INSERT INTO journal_operations VALUES (1,'ordinary'),(2,'baseline')`,
		`INSERT INTO journal VALUES (11,1),(12,1),(13,2)`,
		`INSERT INTO journal_authority_assignment_episodes VALUES ('first','open',0,NULL,NULL),('second','open',0,NULL,NULL),('legacy','closed',0,NULL,NULL)`,
		`INSERT INTO journal_authority_assignment_transitions VALUES (11,'first',0)`,
	} {
		if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	_, err = conn.ExecContext(context.Background(), `INSERT INTO journal_authority_assignment_transitions VALUES (12,'second',0)`)
	if err == nil || !strings.Contains(err.Error(), "duplicate active owner") {
		t.Fatalf("duplicate error: %v", err)
	}
	_, err = conn.ExecContext(context.Background(), `INSERT INTO journal_authority_assignment_transitions VALUES (13,'legacy',0)`)
	if err == nil || !strings.Contains(err.Error(), "closed task") {
		t.Fatalf("closed error: %v", err)
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO journal_assignment_baseline_permits VALUES ('ordinary','closed','legacy')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO journal_authority_assignment_transitions VALUES (13,'legacy',0)`); err == nil {
		t.Fatal("permit for a different operation was accepted")
	}
	if _, err := tx.Exec(`INSERT INTO journal_assignment_baseline_permits VALUES ('baseline','closed','legacy')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO journal_authority_assignment_transitions VALUES (13,'legacy',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM journal_assignment_baseline_permits`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The retained connection uses the episode/transition INSERT shape of the
// previous writer. It is not an execution of a previous-version binary.
func TestAssignmentFenceRejectsPreopenedSQLiteWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-handle.db")
	store, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	actor := registerSoftwareActor(t, store, "old-handle")
	authority := genesisBoot(t, store, actor)
	task := journal.TaskID{Namespace: "old-handle", UUID: uuid.New()}
	_, err = store.Apply(journal.OperationInput{OperationID: "old-handle-seed", ActorID: actor, AuthorityJournalID: &authority, CommandDigest: []byte("seed"), RecordedAt: time.Now().UnixNano(), Effects: []journal.Effect{
		{Sort: journal.EffectTaskCreate, TaskID: task, Title: "owner", Type: ptypes.TaskTypeTask, Priority: ptypes.PriorityMedium, Phase: ptypes.PhaseUnscoped},
		{Sort: journal.EffectAssignmentStart, TaskID: task, AssignmentID: "existing", SlotID: journal.SlotOwnerResponsibility, Occupant: actor},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open(sqliteDriverName, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	old.SetMaxOpenConns(1)
	conn, err := old.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `DROP TRIGGER journal_assignment_start_fence; DROP TABLE journal_assignment_baseline_permits; DROP TABLE journal_assignment_fence; DROP TABLE provenance_assignment_fence_installed`); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO journal_authority_assignment_episodes (assignment_id,task_id,slot_id,actor_id,predecessor_assignment_id,parent_assignment_id) VALUES ('old-writer',?1,0,?2,NULL,NULL)`, task.String(), actor.String()); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(`INSERT INTO journal_authority_assignment_transitions (journal_id,assignment_id,transition_id) VALUES (9223372036854775807,'old-writer',0)`)
	if err == nil || !strings.Contains(err.Error(), "duplicate active owner") {
		t.Fatalf("old-shaped write: %v", err)
	}
}

func TestAssignmentFenceActivationAndTamper(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutation  string
		wantError bool
	}{
		{"reopen", "", false},
		{"old-store", `DROP TRIGGER journal_assignment_start_fence; DROP TABLE journal_assignment_baseline_permits; DROP TABLE journal_assignment_fence; DROP TABLE provenance_assignment_fence_installed`, false},
		{"all-fence-objects-removed", `DROP TRIGGER journal_assignment_start_fence; DROP TABLE journal_assignment_baseline_permits; DROP TABLE journal_assignment_fence`, true},
		{"missing-trigger", `DROP TRIGGER journal_assignment_start_fence`, true},
		{"altered-trigger", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`, true},
		{"leftover-permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.db")
			store, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.mutation != "" {
				raw, err := sql.Open(sqliteDriverName, "file:"+path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := raw.Exec(tc.mutation); err != nil {
					raw.Close()
					t.Fatal(err)
				}
				if err := raw.Close(); err != nil {
					t.Fatal(err)
				}
			}
			store, err = Open(path, nil)
			if tc.wantError {
				if err == nil {
					store.Close()
					t.Fatal("tampered fence accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
