package statecontroller

import "time"

// StateChangeEvent is emitted when a state transition was committed.
type StateChangeEvent[ID ObjectID, CS any] struct {
	// ObjectID is the object that changed state.
	ObjectID ID
	// PreviousState is the state before the transition, if known.
	PreviousState *CS
	// NewState is the state after the transition.
	NewState CS
	// Timestamp is when the state change was emitted.
	Timestamp time.Time
}

// StateChangeHook handles state changes. Hooks are called synchronously for
// each event and should return quickly.
type StateChangeHook[ID ObjectID, CS any] interface {
	OnStateChanged(event *StateChangeEvent[ID, CS])
}

// StateChangeEmitter broadcasts state transitions to registered hooks.
type StateChangeEmitter[ID ObjectID, CS any] struct {
	hooks []StateChangeHook[ID, CS]
}

// NewStateChangeEmitter builds an emitter with the given hooks.
func NewStateChangeEmitter[ID ObjectID, CS any](hooks ...StateChangeHook[ID, CS]) *StateChangeEmitter[ID, CS] {
	return &StateChangeEmitter[ID, CS]{hooks: hooks}
}

// Emit calls each hook with the event.
func (e *StateChangeEmitter[ID, CS]) Emit(event StateChangeEvent[ID, CS]) {
	for _, hook := range e.hooks {
		hook.OnStateChanged(&event)
	}
}
