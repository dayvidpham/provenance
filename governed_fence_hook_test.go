//go:build provenance_testhooks

package provenance_test

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/dayvidpham/provenance"
)

func TestFusedFenceAfterAdmission(t *testing.T) {
	for _, path := range []string{"root", "allocation", "composed"} {
		for _, tamper := range []struct{ name, sql string }{
			{"missing", `DROP TRIGGER journal_assignment_start_fence`},
			{"altered", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`},
			{"permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`},
		} {
			t.Run(path+"/"+tamper.name, func(t *testing.T) {
				ctx := context.Background()
				fused, db := openFusedAllocatorWithDatabase(t, "fence-hook-"+path+"-"+tamper.name)
				tr := fused.Tracker()
				actor := registerGovernedActor(t, tr, "fence-hook")
				if err := fused.Launch(); err != nil {
					t.Fatal(err)
				}
				var root p.GovernedChildBinding
				if path != "root" {
					root = initializeFusedRoot(t, fused, actor, "fence-hook")
				}
				entered := make(chan string, 1)
				release := make(chan struct{})
				var releaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				defer unblock()
				done := make(chan error, 1)
				fused.SetFusedFenceObserverForTest(func(got string) {
					entered <- got
					<-release
				})
				go func() {
					switch path {
					case "root":
						_, err := fused.RunInitializeRoot(ctx, "fence-hook-root-flow", p.RootGenesisRequest{OperationID: "fence-hook-root", ActorID: actor, Command: "test.genesis", Root: governedChild("fence-hook-root", actor)})
						done <- err
					case "allocation":
						_, err := fused.RunAllocate(ctx, "fence-hook-allocation-flow", root.AssignmentRow.JournalID, governedRequest("fence-hook-allocation", actor, root.AssignmentID, 1))
						done <- err
					case "composed":
						_, err := fused.RunAllocateComposed(ctx, "fence-hook-composed-flow", root.AssignmentRow.JournalID, composedGovernedRequest("fence-hook-composed", actor, root, 1))
						done <- err
					}
				}()
				select {
				case got := <-entered:
					if got != path {
						unblock()
						t.Fatalf("entered %q, want %q", got, path)
					}
				case <-time.After(30 * time.Second):
					unblock()
					t.Fatal("workflow did not reach transaction hook")
				}
				if _, err := db.Exec(tamper.sql); err != nil {
					unblock()
					t.Fatal(err)
				}
				before := p.SnapshotAuditedDurableTablesForTest(t, db)
				unblock()
				select {
				case err := <-done:
					if err == nil || !strings.Contains(err.Error(), "fence") {
						t.Fatalf("expected fence error, got %v", err)
					}
				case <-time.After(30 * time.Second):
					t.Fatal("workflow did not finish")
				}
				after := p.SnapshotAuditedDurableTablesForTest(t, db)
				workflow := "fence-hook-" + path + "-flow"
				oldStatus := removeWorkflowRows(before, "workflow_status", workflow)
				newStatus := removeWorkflowRows(after, "workflow_status", workflow)
				oldOutputs := removeWorkflowRows(before, "operation_outputs", workflow)
				newOutputs := removeWorkflowRows(after, "operation_outputs", workflow)
				if len(oldStatus) != 1 || len(newStatus) != 1 || len(oldStatus[0]) <= 1 || len(newStatus[0]) <= 8 || oldStatus[0][1] != "string:PENDING" || newStatus[0][1] != "string:ERROR" || !strings.Contains(newStatus[0][8], "assignment fence") {
					t.Fatalf("DBOS status transition is not PENDING to the expected fence ERROR: before=%v after=%v", oldStatus, newStatus)
				}
				statusRows, err := db.Query(`SELECT * FROM workflow_status LIMIT 0`)
				if err != nil {
					t.Fatal(err)
				}
				columns, err := statusRows.Columns()
				if err != nil {
					t.Fatal(err)
				}
				if err := statusRows.Close(); err != nil {
					t.Fatal(err)
				}
				if len(columns) != len(oldStatus[0]) || len(columns) != len(newStatus[0]) {
					t.Fatal("DBOS workflow status column count changed")
				}
				for i, name := range columns {
					switch name {
					case "status", "output", "error", "updated_at", "completed_at":
						continue
					}
					if oldStatus[0][i] != newStatus[0][i] {
						t.Errorf("DBOS workflow field %s changed: before=%s after=%s", name, oldStatus[0][i], newStatus[0][i])
					}
				}
				if len(oldOutputs) != 0 || len(newOutputs) != 1 || len(newOutputs[0]) <= 4 || !strings.Contains(newOutputs[0][2], "fusedtx.Run") || !strings.Contains(newOutputs[0][4], "assignment fence") {
					t.Fatalf("DBOS transaction checkpoint is not the single expected error: before=%v after=%v", oldOutputs, newOutputs)
				}
				if !reflect.DeepEqual(before, after) {
					t.Fatalf("durable state outside the admitted workflow's DBOS failure record changed: before=%v after=%v", before, after)
				}
			})
		}
	}
}

// removeWorkflowRows returns just this workflow's rows, preserving all other
// classified DBOS rows in the exhaustive before/after comparison.
func removeWorkflowRows(snapshot map[string][][]string, table, workflow string) [][]string {
	var selected, retained [][]string
	for _, row := range snapshot[table] {
		if len(row) > 0 && row[0] == "string:"+workflow {
			selected = append(selected, row)
		} else {
			retained = append(retained, row)
		}
	}
	if len(retained) == 0 {
		delete(snapshot, table)
	} else {
		snapshot[table] = retained
	}
	return selected
}
