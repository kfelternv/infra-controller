package statecontroller

import "context"

// QueueObjects is state_controller::controller::db::queue_objects
// (crates/state-controller/src/controller/db.rs:123) for callers outside the
// controller that enqueue inside their own transaction, as Core's
// RotateCredential handler does for switches. It returns how many rows were
// inserted.
func QueueObjects(ctx context.Context, q Querier, table string, objectIDs []string) (int, error) {
	return queueObjects(ctx, q, table, objectIDs)
}
