package provenance

import (
	"fmt"
	"time"
)

// StartAssignment starts an assignment on an existing open task only when its
// owner slot has no active episode. Additional effects are committed in the
// same operation and authorized normally. They cannot alter assignments.
// A parent citation is validated by the ordinary journal authority rules.
// A Session binds an actor and authority; it does not authenticate the caller.
func (s *Session) StartAssignment(start Effect, additional []Effect, opts ...ApplyOption) (CommittedResult, error) {
	if err := s.checkGate("StartAssignment"); err != nil {
		return CommittedResult{}, err
	}
	if err := s.requireInitialized("StartAssignment"); err != nil {
		return CommittedResult{}, err
	}
	effects := append([]Effect{start}, additional...)
	cfg := s.resolve(opts, "initial-assignment", atomicCanonical(effects))
	authority := s.authority
	result, err := s.tr.db.ApplyInitialAssignment(OperationInput{
		OperationID: cfg.opID, ActorID: s.actor, AuthorityJournalID: &authority,
		CommandDigest: cfg.commandDigest, MutationDigest: cfg.mutationDigest,
		RecordedAt: time.Now().UTC().UnixNano(), Effects: effects,
	})
	if err != nil {
		return CommittedResult{}, fmt.Errorf("provenance.Session.StartAssignment: %w", err)
	}
	return result, nil
}
