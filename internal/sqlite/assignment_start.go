package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/dayvidpham/provenance/internal/journal"
)

// ApplyInitialAssignment serializes admission with every other journal writer.
func (db *DB) ApplyInitialAssignment(in journal.OperationInput) (journal.CommittedResult, error) {
	normalized, prepared, digest, err := prepareApplyInput(in)
	if err != nil {
		return journal.CommittedResult{}, err
	}
	if len(normalized.Effects) == 0 || normalized.Effects[0].Sort != journal.EffectAssignmentStart {
		return journal.CommittedResult{}, fmt.Errorf("initial assignment: first effect must start the assignment; no operation was written")
	}
	start := normalized.Effects[0]
	if start.Occupant == (journal.ActorID{}) {
		return journal.CommittedResult{}, fmt.Errorf("initial assignment: an explicit registered occupant is required; no operation was written")
	}
	if start.SlotID != journal.SlotOwnerResponsibility || start.Predecessor != "" {
		return journal.CommittedResult{}, fmt.Errorf("initial assignment: use the owner-responsibility slot without a predecessor; no operation was written")
	}
	for _, effect := range normalized.Effects[1:] {
		if (effect.Sort != journal.EffectTaskEvent && effect.Sort != journal.EffectEvidence) || effect.TaskID != start.TaskID {
			return journal.CommittedResult{}, fmt.Errorf("initial assignment: supplementary effects must be task events or evidence on the assigned task; no operation was written")
		}
	}
	return db.applyPreparedOperation(context.Background(), normalized, prepared, digest, foldOptions{initialAssignment: &start})
}

func (scope *connScope) checkInitialAssignment(start journal.Effect) error {
	var status int
	err := scope.conn.QueryRowContext(scope.ctx, `SELECT status_id FROM tasks WHERE id=?1`, start.TaskID.String()).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("initial assignment: task %q does not exist; create it before starting an assignment", start.TaskID.String())
	}
	if err != nil {
		return fmt.Errorf("initial assignment: read task %q: %w", start.TaskID.String(), err)
	}
	if status == statusClosedID {
		return fmt.Errorf("initial assignment: task %q is closed; reopen it before starting an assignment", start.TaskID.String())
	}
	slot, err := slotDBID(start.SlotID)
	if err != nil {
		return err
	}
	var active int
	err = scope.conn.QueryRowContext(scope.ctx, `SELECT 1 FROM journal_authority_assignment_episodes e
		WHERE e.task_id=?1 AND e.slot_id=?2
		AND EXISTS (SELECT 1 FROM journal_authority_assignment_transitions s WHERE s.assignment_id=e.assignment_id AND s.transition_id=?3)
		AND NOT EXISTS (SELECT 1 FROM journal_authority_assignment_transitions x WHERE x.assignment_id=e.assignment_id AND x.transition_id=?4) LIMIT 1`, start.TaskID.String(), slot, transitionStartedID, transitionEndedID).Scan(&active)
	if err == nil {
		return fmt.Errorf("initial assignment: task %q already has an active owner; end or transfer that assignment first", start.TaskID.String())
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("initial assignment: inspect active owners of task %q: %w", start.TaskID.String(), err)
	}
	return nil
}
