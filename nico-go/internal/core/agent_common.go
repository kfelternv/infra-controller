package core

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/statecontroller"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// Shared pieces of the handlers the on-machine agents (scout, the DPU agent)
// call: machine_discovery.go, machine_scout.go, machine_validation.go,
// dpu_network.go, scout_stream.go.

// machineQueuedObjectsTable is MachineStateControllerIO's queued objects
// table (crates/machine-controller/src/io.rs).
const machineQueuedObjectsTable = "machine_state_controller_queued_objects"

// enqueueMachine is `api.machine_state_handler_enqueuer.enqueue_object`: it
// asks the machine state controller to handle the machine now. It returns
// false when the machine was already queued.
func (s *Server) enqueueMachine(ctx context.Context, id machinemodel.MachineID) (bool, error) {
	return statecontroller.NewEnqueuer[machinemodel.MachineID](s.db, machineQueuedObjectsTable).EnqueueObject(ctx, id)
}

// --- errors -------------------------------------------------------------------

func missingArgument(name string) error {
	// CarbideError::MissingArgument maps to invalid_argument with the bare name.
	return status.Error(codes.InvalidArgument, name)
}

func permissionDenied(format string, a ...any) error {
	return status.Errorf(codes.PermissionDenied, format, a...)
}

func unavailable(format string, a ...any) error {
	return status.Errorf(codes.Unavailable, format, a...)
}

// machineStatus maps an error of the machinedb package to the status Core
// returns for the DatabaseError it stands for (`From<DatabaseError> for
// CarbideError`, then `From<CarbideError> for tonic::Status`,
// crates/api-core/src/errors.rs:465, :848). Other errors go through
// coreStatus.
func machineStatus(err error) error {
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown {
		return err
	}
	var (
		nf       *machinedb.NotFoundError
		internal *machinedb.InternalError
		conc     *machinedb.ConcurrentModificationError
		precond  *machinedb.FailedPreconditionError
	)
	switch {
	case errors.As(err, &nf):
		return notFound(nf.Kind, nf.ID)
	case errors.As(err, &internal):
		return internalf("%s", internal.Message)
	case errors.As(err, &precond):
		return status.Error(codes.FailedPrecondition, precond.Message)
	case errors.As(err, &conc):
		return status.Error(codes.FailedPrecondition, conc.Error())
	case errors.Is(err, machinedb.ErrOnePrimaryInterface), errors.Is(err, machinedb.ErrMaxOneInterfaceAssociation):
		return status.Error(codes.Internal, err.Error())
	}
	return coreStatus(err)
}

// --- machine ids --------------------------------------------------------------

// convertMachineID is utils::convert_and_log_machine_id for a MachineId
// target: a missing id is MissingArgument("machine ID"). In Core an
// unparsable id is rejected while the request is decoded, before the handler
// runs; here it is InvalidArgument with the parse error.
func convertMachineID(id *pb.MachineId) (machinemodel.MachineID, error) {
	if id == nil {
		return machinemodel.MachineID{}, missingArgument("machine ID")
	}
	parsed, err := machinemodel.ParseMachineID(id.GetId())
	if err != nil {
		return machinemodel.MachineID{}, invalidArg("%s", err)
	}
	return parsed, nil
}

// loadMachine is Api::load_machine (crates/api-core/src/api.rs): find the
// machine in the transaction, NotFound{kind:"machine"} when it is missing.
func loadMachine(ctx context.Context, q machinedb.Querier, id machinemodel.MachineID, cfg machinedb.MachineSearchConfig) (*machinemodel.Machine, error) {
	machine, err := machinedb.FindOne(ctx, q, id, cfg)
	if err != nil {
		return nil, machineStatus(err)
	}
	if machine == nil {
		return nil, notFound("machine", id.String())
	}
	return machine, nil
}

// --- the caller ---------------------------------------------------------------

// Caller is what Core's listener and authentication middleware attach to a
// request (carbide_authn::middleware::{ConnectionAttributes, AuthContext}):
// the peer address and the principals of the client certificate.
type Caller struct {
	// RemoteIP is ConnectionAttributes.peer_address.ip().to_canonical().
	RemoteIP *netip.Addr
	// SpiffeMachineID is Principal::SpiffeMachineIdentifier: the machine id
	// in the client certificate's SPIFFE URI. Empty when the certificate is
	// not a machine certificate.
	SpiffeMachineID string
	// ExternalUser is whether the principals hold a Principal::ExternalUser.
	ExternalUser bool
	// HasAuthContext is whether an AuthContext extension is present at all.
	// Core's handlers treat a request without one differently from a
	// request whose AuthContext names no machine.
	HasAuthContext bool
}

type callerKey struct{}

// WithCaller attaches caller to ctx. Tests and transports that already know
// the caller use it; otherwise callerFrom reads the gRPC peer.
func WithCaller(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// machineIDFromSpiffe returns the machine id of a machine certificate URI,
// `spiffe://<trust domain>/<machine base path>/<machine id>`
// (crates/authn/src/spiffe_id.rs): the last path element when it parses as a
// machine id.
func machineIDFromSpiffe(uri string) string {
	rest, ok := strings.CutPrefix(uri, "spiffe://")
	if !ok {
		return ""
	}
	i := strings.LastIndexByte(rest, '/')
	if i < 0 {
		return ""
	}
	if _, err := machinemodel.ParseMachineID(rest[i+1:]); err != nil {
		return ""
	}
	return rest[i+1:]
}

// callerFrom returns the caller set by WithCaller, or the one read from the
// gRPC peer: its address and the SPIFFE URI of its verified certificate.
func callerFrom(ctx context.Context) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	var c Caller
	p, ok := peer.FromContext(ctx)
	if !ok {
		return c
	}
	if tcp, ok := p.Addr.(*net.TCPAddr); ok {
		if a, ok := netip.AddrFromSlice(tcp.IP); ok {
			a = a.Unmap()
			c.RemoteIP = &a
		}
	}
	if tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo); ok {
		c.HasAuthContext = true
		var leaf *x509.Certificate
		if len(tlsInfo.State.VerifiedChains) > 0 && len(tlsInfo.State.VerifiedChains[0]) > 0 {
			leaf = tlsInfo.State.VerifiedChains[0][0]
		}
		if leaf != nil {
			for _, u := range leaf.URIs {
				if id := machineIDFromSpiffe(u.String()); id != "" {
					c.SpiffeMachineID = id
					break
				}
			}
		}
	}
	return c
}
