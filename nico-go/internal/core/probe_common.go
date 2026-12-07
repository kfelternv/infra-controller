package core

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Helpers shared by the find-by-ids read handlers the site health probe
// calls (find_machines.go, find_host_states.go, find_switches.go, ...).

// checkFindByIDs is the guard every `find_*_by_ids` handler starts with:
//
//	let max_find_by_ids = api.runtime_config.max_find_by_ids as usize;
//	if ids.len() > max_find_by_ids { InvalidArgument("no more than {max} IDs can be accepted") }
//	else if ids.is_empty() { InvalidArgument("at least one ID must be provided") }
//
// `max_find_by_ids` is one runtime-config value in Core (default 100); the Go
// config carries it as MachineValidation.MaxFindByIDs.
func (s *Server) checkFindByIDs(n int) error {
	maxFindByIDs := s.cfg.MachineValidation.mvMaxFindByIDs()
	if n > maxFindByIDs {
		return invalidArg("no more than %d IDs can be accepted", maxFindByIDs)
	}
	if n == 0 {
		return invalidArg("at least one ID must be provided")
	}
	return nil
}

// tsProto is `Option<DateTime<Utc>>.map(Timestamp::from)`.
func tsProto(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

// healthReportToProto is `impl From<health_report::HealthReport> for
// health::HealthReport` (crates/rpc/src/lib.rs:523) with the alert and
// success conversions above it.
func healthReportToProto(r machinemodel.HealthReport) *pb.HealthReport {
	out := &pb.HealthReport{
		Source:      r.Source,
		TriggeredBy: r.TriggeredBy,
		ObservedAt:  tsProto(r.ObservedAt),
	}
	for _, s := range r.Successes {
		out.Successes = append(out.Successes, &pb.HealthProbeSuccess{Id: s.ID, Target: s.Target})
	}
	for _, a := range r.Alerts {
		out.Alerts = append(out.Alerts, &pb.HealthProbeAlert{
			Id:              a.ID,
			Target:          a.Target,
			InAlertSince:    tsProto(a.InAlertSince),
			Message:         a.Message,
			TenantMessage:   a.TenantMessage,
			Classifications: append([]string(nil), a.Classifications...),
		})
	}
	return out
}
