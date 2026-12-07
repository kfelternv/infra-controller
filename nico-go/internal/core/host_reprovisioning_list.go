package core

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// hrlListSQLTail follows JSON_MACHINE_SNAPSHOT_QUERY in
// db::machine::list_machines_requested_for_host_reprovisioning
// (crates/api-db/src/machine.rs:3096).
const hrlListSQLTail = " WHERE m.host_reprovisioning_requested IS NOT NULL"

// ListHostsWaitingForReprovisioning is
// handlers::host_reprovisioning::list_hosts_waiting_for_reprovisioning
// (crates/api-core/src/handlers/host_reprovisioning.rs:109) with
// db::machine::list_machines_requested_for_host_reprovisioning
// (crates/api-db/src/machine.rs:3091).
func (s *Server) ListHostsWaitingForReprovisioning(ctx context.Context, _ *pb.HostReprovisioningListRequest) (*pb.HostReprovisioningListResponse, error) {
	query := machinedb.JSONMachineSnapshotQuery() + hrlListSQLTail
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.HostReprovisioningListResponse{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, dbErr(err)
		}
		machine, err := machinemodel.DecodeMachine(raw)
		if err != nil {
			return nil, dbErr(err)
		}
		// The rows decode as HostMachine: a DPU id fails the query.
		if _, err := machine.ID.AsHost(); err != nil {
			return nil, dbErr(fmt.Errorf("%w", err))
		}
		item := &pb.HostReprovisioningListResponse_HostReprovisioningListItem{
			Id: fmMachineIDProto(machine.ID),
			// x.current_state().to_string()
			State: machinemodel.Display(machine.State.Value),
		}
		if r := machine.Row.HostReprovisioningRequested; r != nil {
			item.RequestedAt = timestamppb.New(r.RequestedAt)
			item.Initiator = r.Initiator
			item.InitiatedAt = tsProto(r.StartedAt)
			item.UserApprovalReceived = r.UserApprovalReceived
		}
		out.Hosts = append(out.Hosts, item)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}
