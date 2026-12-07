package machinedb

import (
	"context"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// LoadByInstanceIDs is managed_host::load_by_instance_ids
// (crates/api-db/src/managed_host.rs:327): the snapshots of the managed hosts
// that own the given instances. An instance id that names no instance, or an
// instance whose machine has no snapshot, yields nothing.
//
// Core derives each snapshot's aggregate health afterwards
// (derive_aggregate_health); as for the other loaders here, AggregateHealth
// stays nil.
//
// sqlx binds a uuid[]. database/sql sends no bind type, so the ids go as the
// text form of a uuid[] value with a `::uuid[]` cast; without it Postgres
// answers "operator does not exist: uuid = text".
func LoadByInstanceIDs(ctx context.Context, q Querier, instanceIDs []string, options LoadSnapshotOptions) ([]*machinemodel.ManagedHostStateSnapshot, error) {
	b := newQueryBuilder(sqlLoadByInstanceIDsHead + managedHostSnapshotsQuery(options, HardwareInfoFull) + sqlLoadByInstanceIDsMiddle)
	b.pushBind("{" + strings.Join(instanceIDs, ",") + "}").push("::uuid[]").push(")))")
	return querySnapshots(ctx, q, "managed_host::load_by_instance_ids", b.sql.String(), b.args...)
}

// Core's format string is `SELECT m.* FROM ({}) m ... ANY(` and a newline.
const (
	sqlLoadByInstanceIDsHead   = `SELECT m.* FROM (`
	sqlLoadByInstanceIDsMiddle = `) m
        WHERE m.id = ANY(ARRAY(
            SELECT i.machine_id FROM instances i WHERE i.id = ANY(
    `
)
