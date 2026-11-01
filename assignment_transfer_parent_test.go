package provenance

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func parentTransferFixture(t *testing.T) (*raceTracker, TaskID, JournalID) {
	t.Helper()
	r := newRaceTracker(t)
	return prepareParentTransfer(t, r)
}

func prepareParentTransfer(t *testing.T, r *raceTracker) (*raceTracker, TaskID, JournalID) {
	t.Helper()
	parentTask := r.createTask(t, "transfer-parent")
	task := r.createTask(t, "transfer-child")
	r.startEpisodeAuthority(t, "parent-start", parentTask, "parent", r.actorA)
	result, err := r.tr.Journal().Apply(OperationInput{
		OperationID: "child-start", ActorID: r.actorA, AuthorityJournalID: &r.boot,
		CommandDigest: []byte("child-start"),
		Effects:       []Effect{{Sort: EffectAssignmentStart, TaskID: task, SlotID: SlotOwnerResponsibility, AssignmentID: "child", Occupant: r.actorA, Parent: "parent", ResultSlot: "authority"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	authority, ok := slotJournalID(result, "authority")
	if !ok {
		t.Fatal("missing child authority")
	}
	return r, task, authority
}

func TestTransferRaceParentEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "parent-race.db")
	r, task, authority := prepareParentTransfer(t, newFileAssignmentTransferTracker(t, path))
	other, err := OpenSQLite(path, WithModelRegistry(NewRegistry(nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	parentTask := rTaskForParent(t, r)
	request := transferRequest(task, "child", "successor", r.actorB)
	request.Parent = "parent"
	ready := make(chan struct{})
	var wg sync.WaitGroup
	var transferErr, endErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-ready
		_, transferErr = r.tr.As(r.actorA, authority).TransferAssignment(request, WithOperationID("parent-race-transfer"))
	}()
	go func() {
		defer wg.Done()
		<-ready
		_, endErr = other.As(r.actorA, r.boot).Atomic(func(op *Operation) { op.EndEpisode("parent", parentTask) }, WithOperationID("parent-race-end"))
	}()
	close(ready)
	wg.Wait()
	if endErr != nil {
		t.Fatal(endErr)
	}
	if transferErr != nil && !errors.Is(transferErr, ErrParentCitation) {
		t.Fatalf("unexpected transfer failure: %v", transferErr)
	}
	assertEpisodeActive(t, r.tr, "child", transferErr != nil)
	assertEpisodeActive(t, r.tr, "successor", transferErr == nil)
	if transferErr != nil {
		assertOperationAbsent(t, r.tr, "parent-race-transfer")
	}
	r.assertConverged(t)
}

func TestTransferPreservesParentAndReplay(t *testing.T) {
	r, task, authority := parentTransferFixture(t)
	request := transferRequest(task, "child", "successor", r.actorB)
	request.Parent = "parent"
	session := r.tr.As(r.actorA, authority)
	if _, err := session.TransferAssignment(request, WithOperationID("parent-transfer")); err != nil {
		t.Fatal(err)
	}
	page, err := r.tr.Journal().(AssignmentStartQueryAPI).QueryAssignmentStarts(AssignmentStartQuery{Page: AssignmentStartPageRequest{Limit: 10}, AssignmentIDs: []AssignmentID{"successor"}})
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("successor query: %+v %v", page, err)
	}
	if page.Rows[0].ParentAssignmentID == nil || *page.Rows[0].ParentAssignmentID != "parent" {
		t.Fatalf("parent = %v", page.Rows[0].ParentAssignmentID)
	}
	parentPage, err := r.tr.Journal().(AssignmentStartQueryAPI).QueryAssignmentStarts(AssignmentStartQuery{Page: AssignmentStartPageRequest{Limit: 10}, AssignmentIDs: []AssignmentID{"parent"}})
	if err != nil || len(parentPage.Rows) != 1 {
		t.Fatalf("parent query: %+v %v", parentPage, err)
	}
	governs, err := r.tr.Journal().AuthorityGovernsTaskAt(parentPage.Rows[0].AuthorityJournalID, task, JournalID(1<<63-1))
	if err != nil || !governs {
		t.Fatalf("parent authority does not govern successor: %v %v", governs, err)
	}
	_, err = r.tr.As(r.actorA, r.boot).Atomic(func(op *Operation) { op.EndEpisode("parent", parentPage.Rows[0].TaskID) }, WithOperationID("end-parent-after-transfer"))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := session.TransferAssignment(request, WithOperationID("parent-transfer"))
	if err != nil || !replay.Replayed {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	r.assertConverged(t)
}

func TestTransferRejectsEndedParentWithoutPartialWrites(t *testing.T) {
	r, task, authority := parentTransferFixture(t)
	_, err := r.tr.As(r.actorA, authority).TransferAssignment(transferRequest(task, "child", "successor", r.actorB), WithOperationID("omitted-parent-transfer"))
	if !errors.Is(err, ErrParentCitation) {
		t.Fatalf("omitted parent error=%v", err)
	}
	_, err = r.tr.As(r.actorA, r.boot).Atomic(func(op *Operation) {
		op.Add(Effect{Sort: EffectAssignmentEnd, TaskID: rTaskForParent(t, r), SlotID: SlotOwnerResponsibility, AssignmentID: "parent"})
	}, WithOperationID("end-parent"))
	if err != nil {
		t.Fatal(err)
	}
	request := transferRequest(task, "child", "successor", r.actorB)
	request.Parent = "parent"
	_, err = r.tr.As(r.actorA, authority).TransferAssignment(request, WithOperationID("stale-parent-transfer"))
	if !errors.Is(err, ErrParentCitation) {
		t.Fatalf("error=%v, want ErrParentCitation", err)
	}
	assertOperationAbsent(t, r.tr, "stale-parent-transfer")
	assertEpisodeActive(t, r.tr, "child", true)
	assertEpisodeActive(t, r.tr, "successor", false)
}

func rTaskForParent(t *testing.T, r *raceTracker) TaskID {
	t.Helper()
	page, err := r.tr.Journal().(AssignmentStartQueryAPI).QueryAssignmentStarts(AssignmentStartQuery{Page: AssignmentStartPageRequest{Limit: 10}, AssignmentIDs: []AssignmentID{"parent"}})
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("parent query: %+v %v", page, err)
	}
	return page.Rows[0].TaskID
}
