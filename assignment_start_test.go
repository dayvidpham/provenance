package provenance

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func initialEffect(task TaskID, assignment AssignmentID, occupant ActorID) Effect {
	return Effect{Sort: EffectAssignmentStart, TaskID: task, SlotID: SlotOwnerResponsibility, AssignmentID: assignment, Occupant: occupant}
}

func TestInitialAssignmentReplayAndSupplement(t *testing.T) {
	r := newRaceTracker(t)
	task := r.createTask(t, "initial-success")
	session := r.tr.As(r.actorA, r.boot)
	start := initialEffect(task, "initial-success-episode", r.actorB)
	extra := []Effect{{Sort: EffectTaskEvent, TaskID: task, EventKind: EventKind("assignment.material"), Payload: []byte(`{"started":true}`)}}
	first, err := session.StartAssignment(start, extra, WithOperationID("initial-success-op"))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := session.StartAssignment(start, extra, WithOperationID("initial-success-op"))
	if err != nil || !replay.ShortCircuited || first.ShortCircuited {
		t.Fatalf("first=%+v replay=%+v err=%v", first, replay, err)
	}
	if _, err := session.StartAssignment(initialEffect(task, "different", r.actorB), extra, WithOperationID("initial-success-op")); err == nil {
		t.Fatal("changed replay unexpectedly succeeded")
	}
	assertEpisodeActive(t, r.tr, start.AssignmentID, true)
	if n := r.countTaskEventsOfKind(t, task, EventKind("assignment.material")); n != 1 {
		t.Fatalf("supplementary events = %d, want exactly one", n)
	}
	r.assertConverged(t)
}

func TestInitialAssignmentRefusesLegacyOwner(t *testing.T) {
	r := newRaceTracker(t)
	task := r.createTask(t, "initial-legacy")
	r.startEpisodeAuthority(t, "legacy-start", task, "legacy-owner", r.actorA)
	_, err := r.tr.As(r.actorA, r.boot).StartAssignment(initialEffect(task, "new-owner", r.actorB), nil, WithOperationID("initial-legacy-op"))
	if err == nil {
		t.Fatal("initial start accepted an existing legacy owner")
	}
	assertOperationAbsent(t, r.tr, "initial-legacy-op")
	assertEpisodeCount(t, r.tr, task, 1)
}

func TestInitialAssignmentRejectsUnsafeInputsAndGenericDuplicates(t *testing.T) {
	r := newRaceTracker(t)
	task := r.createTask(t, "initial-unsafe")
	session := r.tr.As(r.actorA, r.boot)
	start := initialEffect(task, "safe-owner", r.actorB)
	_, err := session.StartAssignment(initialEffect(task, "empty-owner", ActorID{}), nil, WithOperationID("empty-owner-op"))
	if err == nil {
		t.Fatal("empty occupant accepted")
	}
	assertOperationAbsent(t, r.tr, "empty-owner-op")
	_, err = session.Atomic(func(op *Operation) { op.StartEpisode("implicit-owner", task, ActorID{}) }, WithOperationID("implicit-owner-op"))
	if err == nil || !strings.Contains(err.Error(), "explicit registered occupant") {
		t.Fatalf("generic start with an implicit occupant: %v", err)
	}
	assertOperationAbsent(t, r.tr, "implicit-owner-op")
	assertEpisodeCount(t, r.tr, task, 0)
	_, err = session.StartAssignment(start, []Effect{{Sort: EffectBootstrapAuthority, BootstrapLabel: "forged"}}, WithOperationID("bootstrap-extra"))
	if err == nil {
		t.Fatal("bootstrap supplement accepted")
	}
	assertOperationAbsent(t, r.tr, "bootstrap-extra")
	if _, err := session.StartAssignment(start, nil, WithOperationID("safe-start")); err != nil {
		t.Fatal(err)
	}
	_, err = session.Atomic(func(op *Operation) { op.StartEpisode("generic-duplicate", task, r.actorA) }, WithOperationID("generic-duplicate-op"))
	if err == nil {
		t.Fatal("generic duplicate accepted")
	}
	assertOperationAbsent(t, r.tr, "generic-duplicate-op")
}

func TestInitialAssignmentParentReplayAfterCloseAndUnauthorized(t *testing.T) {
	r := newRaceTracker(t)
	parentTask := r.createTask(t, "start-parent")
	task := r.createTask(t, "start-child")
	parentAuthority := r.startEpisodeAuthority(t, "initial-parent", parentTask, "initial-root", r.actorA)
	start := initialEffect(task, "initial-child", r.actorB)
	start.Parent = "initial-root"
	material := []Effect{{Sort: EffectTaskEvent, TaskID: task, EventKind: EventKind("assignment.material"), Payload: []byte(`{"started":true}`)}}
	_, err := r.tr.As(r.actorA, parentAuthority).StartAssignment(start, material, WithOperationID("unauthorized-start"))
	if err == nil {
		t.Fatal("unrelated authority accepted")
	}
	assertOperationAbsent(t, r.tr, "unauthorized-start")
	session := r.tr.As(r.actorA, r.boot)
	if _, err := session.StartAssignment(start, material, WithOperationID("parented-start")); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Atomic(func(op *Operation) { op.EndEpisode("initial-child", task) }, WithOperationID("end-initial-child")); err != nil {
		t.Fatal(err)
	}
	if _, err := session.CloseTask(task, "done", WithOperationID("close-initial-child")); err != nil {
		t.Fatal(err)
	}
	replay, err := session.StartAssignment(start, material, WithOperationID("parented-start"))
	if err != nil || !replay.ShortCircuited {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	if n := r.countTaskEventsOfKind(t, task, EventKind("assignment.material")); n != 1 {
		t.Fatalf("material events=%d", n)
	}
}

func TestInitialAssignmentInvalidParentRollsBackSupplement(t *testing.T) {
	r := newRaceTracker(t)
	task := r.createTask(t, "initial-parent")
	start := initialEffect(task, "invalid-parent-child", r.actorB)
	start.Parent = "missing-parent"
	extra := []Effect{{Sort: EffectTaskEvent, TaskID: task, EventKind: EventKind("assignment.material"), Payload: []byte(`{"started":true}`)}}
	if _, err := r.tr.As(r.actorA, r.boot).StartAssignment(start, extra, WithOperationID("invalid-parent-op")); err == nil {
		t.Fatal("missing parent unexpectedly accepted")
	}
	assertOperationAbsent(t, r.tr, "invalid-parent-op")
	assertEpisodeActive(t, r.tr, start.AssignmentID, false)
	if n := r.countTaskEventsOfKind(t, task, EventKind("assignment.material")); n != 0 {
		t.Fatalf("supplementary events after rollback = %d", n)
	}
}

func TestInitialAssignmentConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "start.db")
	r := newFileAssignmentTransferTracker(t, path)
	other, err := OpenSQLite(path, WithModelRegistry(NewRegistry(nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	task := r.createTask(t, "initial-race")
	ready := make(chan struct{})
	var wg sync.WaitGroup
	var errs [2]error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-ready
		_, errs[0] = r.tr.As(r.actorA, r.boot).StartAssignment(initialEffect(task, "race-a", r.actorA), nil, WithOperationID("race-a-op"))
	}()
	go func() {
		defer wg.Done()
		<-ready
		_, errs[1] = other.As(r.actorA, r.boot).Atomic(func(op *Operation) { op.StartEpisode("race-b", task, r.actorB) }, WithOperationID("race-b-op"))
	}()
	close(ready)
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("want one success: %v", errs)
	}
	assertEpisodeActive(t, r.tr, "race-a", errs[0] == nil)
	assertEpisodeActive(t, r.tr, "race-b", errs[1] == nil)
	assertEpisodeCount(t, r.tr, task, 1)
	r.assertConverged(t)
}

func TestInitialAssignmentConcurrentClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "close.db")
	r := newFileAssignmentTransferTracker(t, path)
	other, err := OpenSQLite(path, WithModelRegistry(NewRegistry(nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	task := r.createTask(t, "initial-close")
	ready := make(chan struct{})
	var wg sync.WaitGroup
	var startErr, closeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-ready
		_, startErr = r.tr.As(r.actorA, r.boot).StartAssignment(initialEffect(task, "close-race", r.actorB), nil, WithOperationID("close-race-start"))
	}()
	go func() {
		defer wg.Done()
		<-ready
		_, closeErr = other.As(r.actorA, r.boot).CloseTask(task, "done", WithOperationID("close-race-close"))
	}()
	close(ready)
	wg.Wait()
	if (startErr == nil) == (closeErr == nil) {
		t.Fatalf("want one success: start=%v close=%v", startErr, closeErr)
	}
	got, err := r.tr.Show(task)
	if err != nil {
		t.Fatal(err)
	}
	if (got.Status == StatusClosed) != (closeErr == nil) {
		t.Fatalf("task status=%v start=%v close=%v", got.Status, startErr, closeErr)
	}
	assertEpisodeActive(t, r.tr, "close-race", startErr == nil)
	r.assertConverged(t)
}
