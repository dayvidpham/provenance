package sqlite

import (
	"context"
	"fmt"

	"github.com/dayvidpham/provenance/internal/fusedtx"
)

// This constant also supplies the trigger restored inside the locked tasks rebuild.
const assignmentStartFenceDDL = `CREATE TRIGGER journal_assignment_start_fence BEFORE INSERT ON journal_authority_assignment_transitions
	WHEN NEW.transition_id = 0
	BEGIN
	  SELECT RAISE(ABORT, 'assignment fence: duplicate active owner') WHERE EXISTS (
	    SELECT 1 FROM journal_authority_assignment_episodes candidate
	    JOIN journal_authority_assignment_episodes existing ON existing.task_id=candidate.task_id AND existing.slot_id=candidate.slot_id AND existing.assignment_id<>candidate.assignment_id
	    WHERE candidate.assignment_id=NEW.assignment_id
	      AND EXISTS (SELECT 1 FROM journal_authority_assignment_transitions started WHERE started.assignment_id=existing.assignment_id AND started.transition_id=0)
	      AND NOT EXISTS (SELECT 1 FROM journal_authority_assignment_transitions ended WHERE ended.assignment_id=existing.assignment_id AND ended.transition_id=1)
	  );
	  SELECT RAISE(ABORT, 'assignment fence: closed task') WHERE EXISTS (
	    SELECT 1 FROM journal_authority_assignment_episodes candidate JOIN tasks task ON task.id=candidate.task_id
	    WHERE candidate.assignment_id=NEW.assignment_id AND task.status_id=2
	      AND NOT EXISTS (SELECT 1 FROM journal_assignment_baseline_permits permit
	        JOIN journal j ON j.journal_id=NEW.journal_id
	        JOIN journal_operations op ON op.journal_id=j.produced_by_operation_journal_id
	        WHERE permit.operation_id=op.operation_id AND permit.task_id=candidate.task_id AND permit.assignment_id=candidate.assignment_id)
	  );
	  SELECT RAISE(ABORT, 'assignment fence: predecessor parent differs') WHERE EXISTS (
	    SELECT 1 FROM journal_authority_assignment_episodes candidate JOIN journal_authority_assignment_episodes predecessor ON predecessor.assignment_id=candidate.predecessor_assignment_id
	    WHERE candidate.assignment_id=NEW.assignment_id AND NOT (candidate.parent_assignment_id IS predecessor.parent_assignment_id)
	  );
	  SELECT RAISE(ABORT, 'assignment fence: parent not active') WHERE EXISTS (
	    SELECT 1 FROM journal_authority_assignment_episodes candidate WHERE candidate.assignment_id=NEW.assignment_id AND candidate.parent_assignment_id IS NOT NULL
	      AND (NOT EXISTS (SELECT 1 FROM journal_authority_assignment_transitions started WHERE started.assignment_id=candidate.parent_assignment_id AND started.transition_id=0)
	        OR EXISTS (SELECT 1 FROM journal_authority_assignment_transitions ended WHERE ended.assignment_id=candidate.parent_assignment_id AND ended.transition_id=1))
	  );
	END`

// assignmentFenceDDL enforces the start rules even for a connection opened
// by a previous writer. Only the legacy baseline transaction issues permits.
var assignmentFenceDDL = []string{
	`CREATE TABLE journal_assignment_fence (version INTEGER NOT NULL CHECK(version=1), historical_watermark INTEGER NOT NULL CHECK(historical_watermark>=0)) STRICT`,
	`CREATE TABLE journal_assignment_baseline_permits (operation_id TEXT NOT NULL, task_id TEXT NOT NULL, assignment_id TEXT NOT NULL, PRIMARY KEY(operation_id, task_id, assignment_id)) STRICT, WITHOUT ROWID`,
	assignmentStartFenceDDL,
}

// This independent empty table records installation without changing the
// released v3 verified-ledger shape or commandeering a borrowed DB's PRAGMAs.
const assignmentFenceMarkerDDL = `CREATE TABLE provenance_assignment_fence_installed (singleton INTEGER PRIMARY KEY CHECK(singleton=1)) STRICT`

const assignmentFenceDDLSelect = `
	COALESCE((SELECT sql FROM sqlite_master WHERE type='table' AND name='provenance_assignment_fence_installed'),''),
	COALESCE((SELECT sql FROM sqlite_master WHERE type='table' AND name='journal_assignment_fence'),''),
	COALESCE((SELECT sql FROM sqlite_master WHERE type='table' AND name='journal_assignment_baseline_permits'),''),
	COALESCE((SELECT sql FROM sqlite_master WHERE type='trigger' AND name='journal_assignment_start_fence'),'')`

const assignmentFenceStateSelect = `COUNT(*), COALESCE(MAX(version),0), COALESCE(MAX(historical_watermark),0),
	(SELECT COALESCE(MAX(journal_id),0) FROM journal),
	(SELECT COUNT(*) FROM journal_assignment_baseline_permits)`

type assignmentFenceInspection struct {
	present       bool
	markerPresent bool
}

func inspectAssignmentFence(ctx context.Context, reader fusedtx.SQLReader, requirePresent bool) (assignmentFenceInspection, error) {
	const writeRefusal = "assignment fence definition or state is missing, altered, or contains a leftover permit; no result was committed; restore a consistent backup"
	var marker, fence, permitsDDL, trigger string
	var count, version, watermark, maximum, permits int64
	if requirePresent {
		err := reader.QueryRow(ctx, `SELECT `+assignmentFenceDDLSelect+`, `+assignmentFenceStateSelect+` FROM journal_assignment_fence`).
			Scan(&marker, &fence, &permitsDDL, &trigger, &count, &version, &watermark, &maximum, &permits)
		if err != nil {
			return assignmentFenceInspection{}, fmt.Errorf("assignment fence cannot be inspected before write or replay; no result was committed; restore a consistent backup: %w", err)
		}
	} else {
		if err := reader.QueryRow(ctx, `SELECT `+assignmentFenceDDLSelect).Scan(&marker, &fence, &permitsDDL, &trigger); err != nil {
			return assignmentFenceInspection{}, fmt.Errorf("inspect assignment fence installation marker: %w", err)
		}
	}

	if marker != "" && marker != assignmentFenceMarkerDDL {
		if requirePresent {
			return assignmentFenceInspection{}, fmt.Errorf(writeRefusal)
		}
		return assignmentFenceInspection{}, fmt.Errorf("assignment fence installation marker is altered; refusing store — restore a consistent backup")
	}

	names := []string{"journal_assignment_fence", "journal_assignment_baseline_permits", "journal_assignment_start_fence"}
	definitions := []string{fence, permitsDDL, trigger}
	presentCount := 0
	for _, definition := range definitions {
		if definition != "" {
			presentCount++
		}
	}
	if presentCount == 0 {
		if requirePresent {
			return assignmentFenceInspection{}, fmt.Errorf(writeRefusal)
		}
		if marker != "" {
			return assignmentFenceInspection{}, fmt.Errorf("assignment fence was installed but all its objects are missing; refusing store without repair — restore a consistent backup")
		}
		return assignmentFenceInspection{}, nil
	}
	for i, name := range names {
		if definitions[i] != assignmentFenceDDL[i] {
			if requirePresent {
				return assignmentFenceInspection{}, fmt.Errorf(writeRefusal)
			}
			return assignmentFenceInspection{}, fmt.Errorf("assignment fence %q is missing or altered; refusing store without repairing it — restore the complete fence from a consistent backup", name)
		}
	}
	if requirePresent && marker != assignmentFenceMarkerDDL {
		return assignmentFenceInspection{}, fmt.Errorf(writeRefusal)
	}

	if !requirePresent {
		if err := reader.QueryRow(ctx, `SELECT `+assignmentFenceStateSelect+` FROM journal_assignment_fence`).
			Scan(&count, &version, &watermark, &maximum, &permits); err != nil {
			return assignmentFenceInspection{}, fmt.Errorf("inspect assignment fence state: %w", err)
		}
	}
	if count != 1 || version != 1 || watermark > maximum || permits != 0 {
		if requirePresent {
			return assignmentFenceInspection{}, fmt.Errorf(writeRefusal)
		}
		return assignmentFenceInspection{}, fmt.Errorf("assignment fence state is invalid or contains a leftover baseline permit; refusing store — restore a consistent backup")
	}
	return assignmentFenceInspection{present: true, markerPresent: marker != ""}, nil
}

// RequireAssignmentFence checks the complete fence inside the caller's
// transaction. Unlike activation, a write or replay must not accept absence.
func RequireAssignmentFence(ctx context.Context, tx fusedtx.SQLReader) error {
	_, err := inspectAssignmentFence(ctx, tx, true)
	return err
}

func (scope *connScope) requireAssignmentFence() error {
	if err := RequireAssignmentFence(scope.ctx, allocationSQLTx{conn: scope.conn}); err != nil {
		return err
	}
	scope.assignmentFenceVerified = true
	return nil
}

func (scope *connScope) installAssignmentFence() error {
	var watermark int64
	if err := scope.conn.QueryRowContext(scope.ctx, `SELECT COALESCE(MAX(journal_id),0) FROM journal`).Scan(&watermark); err != nil {
		return fmt.Errorf("read assignment fence historical watermark: %w", err)
	}
	for _, statement := range assignmentFenceDDL {
		if _, err := scope.conn.ExecContext(scope.ctx, statement); err != nil {
			return fmt.Errorf("install assignment fence: %w", err)
		}
	}
	if _, err := scope.conn.ExecContext(scope.ctx, `INSERT INTO journal_assignment_fence VALUES (1, ?1)`, watermark); err != nil {
		return fmt.Errorf("record assignment fence watermark: %w", err)
	}
	if _, err := scope.conn.ExecContext(scope.ctx, assignmentFenceMarkerDDL); err != nil {
		return fmt.Errorf("record assignment fence installation: %w", err)
	}
	return nil
}

// checkAssignmentFence distinguishes a pre-fence store from a damaged fence.
// A caller holding the writer transaction may install only the former.
func (scope *connScope) checkAssignmentFence() (bool, error) {
	status, err := inspectAssignmentFence(scope.ctx, allocationSQLTx{conn: scope.conn}, false)
	return status.present, err
}

func (scope *connScope) ensureAssignmentFence() error {
	status, err := inspectAssignmentFence(scope.ctx, allocationSQLTx{conn: scope.conn}, false)
	if err != nil {
		return err
	}
	if status.present {
		if !status.markerPresent {
			_, err = scope.conn.ExecContext(scope.ctx, assignmentFenceMarkerDDL)
		}
		return err
	}
	return scope.installAssignmentFence()
}
