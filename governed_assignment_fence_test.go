package provenance_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	p "github.com/dayvidpham/provenance"
)

func TestGovernedAssignmentFenceRejectsTamper(t *testing.T) {
	for _, mode := range []string{"standalone", "fused"} {
		for _, tamper := range []struct{ name, sql string }{
			{"missing", `DROP TRIGGER journal_assignment_start_fence`},
			{"altered", `DROP TRIGGER journal_assignment_start_fence; CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions BEGIN SELECT 1; END`},
			{"permit", `INSERT INTO journal_assignment_baseline_permits VALUES ('op','task','assignment')`},
		} {
			t.Run(mode+"/"+tamper.name, func(t *testing.T) {
				ctx := context.Background()
				fused, db := openFusedAllocatorWithDatabase(t, "governed-fence-"+mode+"-"+tamper.name)
				tr := fused.Tracker()
				actor := registerGovernedActor(t, tr, "governed-fence-"+mode+"-"+tamper.name)
				if mode == "fused" {
					if err := fused.Launch(); err != nil {
						t.Fatal(err)
					}
				}
				rootRequest := p.RootGenesisRequest{OperationID: "fence-root", ActorID: actor, Command: "genesis", Root: governedChild("fence-root", actor)}
				rootRun := func(workflow string, request p.RootGenesisRequest) (p.OperationClosure, error) {
					if mode == "fused" {
						return fused.RunInitializeRoot(ctx, workflow, request)
					}
					return tr.InitializeGovernedRoot(ctx, request)
				}
				root, err := rootRun("fence-root-flow", rootRequest)
				if err != nil {
					t.Fatal(err)
				}
				binding, ok := root.Root()
				if !ok {
					t.Fatal("missing root")
				}
				simple := governedRequest("fence-simple", actor, binding.AssignmentID, 1)
				simpleRun := func(workflow string, request p.GovernedAllocationRequest) (p.OperationClosure, error) {
					if mode == "fused" {
						return fused.RunAllocate(ctx, workflow, binding.AssignmentRow.JournalID, request)
					}
					return tr.As(actor, binding.AssignmentRow.JournalID).AllocateGoverned(ctx, request)
				}
				if _, err := simpleRun("fence-simple-flow", simple); err != nil {
					t.Fatal(err)
				}
				composed := composedGovernedRequest("fence-composed", actor, binding, 1)
				composedRun := func(workflow string, request p.GovernedAllocationComposedRequest) (p.GovernedAllocationComposedResult, error) {
					if mode == "fused" {
						return fused.RunAllocateComposed(ctx, workflow, binding.AssignmentRow.JournalID, request)
					}
					return tr.As(actor, binding.AssignmentRow.JournalID).AllocateGovernedComposedBatch(ctx, request)
				}
				if _, err := composedRun("fence-composed-flow", composed); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(tamper.sql); err != nil {
					t.Fatal(err)
				}
				before := p.SnapshotAuditedDurableTablesForTest(t, db)
				freshRoot := rootRequest
				freshRoot.OperationID = "fence-root-new"
				freshSimple := governedRequest("fence-simple-new", actor, binding.AssignmentID, 1)
				freshComposed := composedGovernedRequest("fence-composed-new", actor, binding, 1)
				for _, call := range []struct {
					name string
					run  func() error
				}{
					{"root-replay", func() error { _, err := rootRun("fence-root-flow", rootRequest); return err }},
					{"root-new", func() error { _, err := rootRun("fence-root-new-flow", freshRoot); return err }},
					{"simple-replay", func() error { _, err := simpleRun("fence-simple-flow", simple); return err }},
					{"simple-new", func() error { _, err := simpleRun("fence-simple-new-flow", freshSimple); return err }},
					{"composed-replay", func() error { _, err := composedRun("fence-composed-flow", composed); return err }},
					{"composed-new", func() error { _, err := composedRun("fence-composed-new-flow", freshComposed); return err }},
				} {
					if err := call.run(); err == nil || !strings.Contains(err.Error(), "fence") {
						t.Fatalf("%s: expected fence error, got %v", call.name, err)
					}
					if after := p.SnapshotAuditedDurableTablesForTest(t, db); !reflect.DeepEqual(before, after) {
						t.Fatalf("%s changed durable table values: before=%v after=%v", call.name, before, after)
					}
				}
			})
		}
	}
}
