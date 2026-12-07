package core

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// ScoutStream and the registry of connected scout agents:
// crates/api-core/src/handlers/scout_stream.rs and
// crates/api-core/src/scout_stream.rs (ConnectionRegistry).
//
// Not ported: retaining MLX device observations
// (handlers::mlx_device_report::persist) and settling MLX admin commands
// (handlers::mlx_admin::dispatch::accept_reply). Core runs both only for a
// connection with an authenticated machine identity; here such a connection
// is ended with Unimplemented when the agent sends an MLX payload. Other
// payloads on an authenticated connection are forwarded without the
// accept_reply call.

// SCOUT_STREAM_INIT_TIMEOUT
const scoutstreamInitTimeout = 10 * time.Second

// scoutstreamChannelCapacity is the capacity of Core's mpsc channels.
const scoutstreamChannelCapacity = 100

// scoutstreamConnection is AgentConnection.
type scoutstreamConnection struct {
	machineID   machinemodel.MachineID
	connectedAt time.Time
	// out is `tx`: messages for the agent.
	out chan *pb.ScoutStreamScoutBoundMessage
	// closed is closed when the connection leaves the registry, which in
	// Core drops the registry's sender and ends the response stream.
	closed    chan struct{}
	closeOnce sync.Once

	mu    sync.Mutex
	flows map[string]chan *pb.ScoutStreamApiBoundMessage
	// ended is set when the agent's side has ended and the flows were cleared.
	ended bool
}

func (c *scoutstreamConnection) close() { c.closeOnce.Do(func() { close(c.closed) }) }

// deliver hands an agent message to the API caller waiting on its flow.
func (c *scoutstreamConnection) deliver(message *pb.ScoutStreamApiBoundMessage) {
	// extract_flow_uuid
	if message.GetFlowUuid() == nil {
		slog.Warn("Dropping Scout flow response with empty flow UUID", "machine_id", c.machineID.String())
		return
	}
	flowUUID, ok := parseUUID(message.GetFlowUuid().GetValue())
	if !ok {
		slog.Warn("Failed to decode Scout flow UUID", "machine_id", c.machineID.String(), "flow_uuid_pb", message.GetFlowUuid().GetValue())
		return
	}
	c.mu.Lock()
	waiter, found := c.flows[flowUUID]
	delete(c.flows, flowUUID)
	c.mu.Unlock()
	if !found {
		slog.Warn("No API caller consumed this Scout response", "machine_id", c.machineID.String(), "flow_uuid", flowUUID)
		return
	}
	waiter <- message
}

// endFlows is the end of the registry's forwarding task: every waiting flow
// loses its sender.
func (c *scoutstreamConnection) endFlows() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	for id, waiter := range c.flows {
		close(waiter)
		delete(c.flows, id)
	}
}

// scoutstreamRegistry is ConnectionRegistry. The zero value is ready.
type scoutstreamRegistry struct {
	mu          sync.RWMutex
	connections map[machinemodel.MachineID]*scoutstreamConnection
}

// register is ConnectionRegistry::register: a connection already registered
// for the machine is replaced, which ends its response stream.
func (r *scoutstreamRegistry) register(machineID machinemodel.MachineID) *scoutstreamConnection {
	connection := &scoutstreamConnection{
		machineID:   machineID,
		connectedAt: time.Now(),
		out:         make(chan *pb.ScoutStreamScoutBoundMessage, scoutstreamChannelCapacity),
		closed:      make(chan struct{}),
		flows:       map[string]chan *pb.ScoutStreamApiBoundMessage{},
	}
	r.mu.Lock()
	if r.connections == nil {
		r.connections = map[machinemodel.MachineID]*scoutstreamConnection{}
	}
	previous := r.connections[machineID]
	r.connections[machineID] = connection
	r.mu.Unlock()
	if previous != nil {
		previous.close()
	}
	slog.Info("Scout agent connection registered", "machine_id", machineID.String())
	return connection
}

// unregister is ConnectionRegistry::unregister: it removes whichever
// connection is registered for the machine.
func (r *scoutstreamRegistry) unregister(machineID machinemodel.MachineID) bool {
	r.mu.Lock()
	connection := r.connections[machineID]
	delete(r.connections, machineID)
	r.mu.Unlock()
	if connection == nil {
		slog.Info("Scout agent connection was not registered", "machine_id", machineID.String())
		return false
	}
	connection.close()
	slog.Info("Scout agent connection unregistered", "machine_id", machineID.String())
	return true
}

func (r *scoutstreamRegistry) get(machineID machinemodel.MachineID) *scoutstreamConnection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.connections[machineID]
}

// sendRequest is ConnectionRegistry::send_request: send the request to the
// machine's agent and wait for the response with the same flow UUID. Core
// puts no deadline on the wait; ctx only bounds it for a caller that goes
// away.
func (r *scoutstreamRegistry) sendRequest(ctx context.Context, machineID machinemodel.MachineID, request *pb.ScoutStreamScoutBoundMessage) (*pb.ScoutStreamApiBoundMessage, error) {
	if request.GetFlowUuid() == nil {
		return nil, internalf("flow_uuid empty for flow with %s, unable to build flow", machineID)
	}
	flowUUID, ok := parseUUID(request.GetFlowUuid().GetValue())
	if !ok {
		return nil, internalf("failed to decode flow_uuid (machine_id=%s): %s", machineID, request.GetFlowUuid().GetValue())
	}
	connection := r.get(machineID)
	if connection == nil {
		return nil, notFound("scout stream connection", machineID.String())
	}
	waiter := make(chan *pb.ScoutStreamApiBoundMessage, 1)
	connection.mu.Lock()
	if connection.ended {
		connection.mu.Unlock()
		return nil, internalf("response channel error (machine_id=%s, flow_uuid=%s): channel closed", machineID, flowUUID)
	}
	connection.flows[flowUUID] = waiter
	connection.mu.Unlock()
	removeFlow := func() {
		connection.mu.Lock()
		delete(connection.flows, flowUUID)
		connection.mu.Unlock()
	}

	slog.Info("Sending request to Scout agent", "machine_id", machineID.String(), "flow_uuid", flowUUID)
	select {
	case connection.out <- request:
	case <-connection.closed:
		removeFlow()
		return nil, internalf("failed to send request to scout agent (machine_id=%s, flow_uuid=%s): channel closed", machineID, flowUUID)
	case <-ctx.Done():
		removeFlow()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	select {
	case response, ok := <-waiter:
		if !ok {
			return nil, internalf("response channel error (machine_id=%s, flow_uuid=%s): channel closed", machineID, flowUUID)
		}
		return response, nil
	case <-ctx.Done():
		removeFlow()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// scoutstreamAuthenticatedMachineID is auth::authenticated_machine_id.
func scoutstreamAuthenticatedMachineID(ctx context.Context) (*machinemodel.MachineID, error) {
	spiffe := callerFrom(ctx).SpiffeMachineID
	if spiffe == "" {
		return nil, nil
	}
	id, err := machinemodel.ParseMachineID(spiffe)
	if err != nil {
		return nil, permissionDenied("invalid authenticated machine identity: %s", err)
	}
	return &id, nil
}

type scoutstreamReceived struct {
	message *pb.ScoutStreamApiBoundMessage
	err     error
}

// ScoutStream is handlers::scout_stream::scout_stream (:44).
func (s *Server) ScoutStream(stream pb.Forge_ScoutStreamServer) error {
	ctx := stream.Context()
	authenticated, err := scoutstreamAuthenticatedMachineID(ctx)
	if err != nil {
		return err
	}

	// One goroutine reads the agent's messages for the life of the RPC.
	received := make(chan scoutstreamReceived)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			message, err := stream.Recv()
			select {
			case received <- scoutstreamReceived{message, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	// receive_initial_message (:162)
	var init scoutstreamReceived
	timer := time.NewTimer(scoutstreamInitTimeout)
	select {
	case init = <-received:
		timer.Stop()
	case <-timer.C:
		return status.Error(codes.DeadlineExceeded, "timed out waiting for initial ScoutStream init message")
	}
	if init.err != nil {
		if _, isStatus := status.FromError(init.err); isStatus {
			return init.err
		}
		// The stream ended without a message.
		return invalidArg("invalid message received")
	}
	initPayload, ok := init.message.GetPayload().(*pb.ScoutStreamApiBoundMessage_Init)
	if !ok {
		return invalidArg("first ScoutStream client message must be an init message")
	}
	machineID, err := convertMachineID(initPayload.Init.GetMachineId())
	if err != nil {
		return err
	}
	if authenticated != nil && *authenticated != machineID {
		return permissionDenied("ScoutStream init machine ID does not match the authenticated source")
	}
	slog.Info("Scout agent connected", "machine_id", machineID.String())

	connection := s.scoutStreams.register(machineID)
	// scout_stream returns its Response here (scout_stream.rs:43), so tonic
	// sends the response headers once the agent is registered. grpc-go would
	// hold them until the first message; an agent waits for them before it
	// treats the stream as established.
	if err := stream.SendHeader(nil); err != nil {
		slog.Info("Scout agent disconnected", "machine_id", machineID.String())
		connection.endFlows()
		s.scoutStreams.unregister(machineID)
		return err
	}
	disconnected := func() {
		slog.Info("Scout agent disconnected", "machine_id", machineID.String())
		connection.endFlows()
		s.scoutStreams.unregister(machineID)
	}

	for {
		select {
		case in := <-received:
			if in.err != nil || in.message == nil {
				disconnected()
				// The registry dropped its sender: the response stream ends.
				return nil
			}
			if authenticated != nil && strings.Contains(fmt.Sprintf("%T", in.message.GetPayload()), "_Mlx") {
				disconnected()
				return unimplemented("ScoutStream: MLX device payloads from an authenticated scout (mlx_device_report::persist, mlx_admin::dispatch::accept_reply) are not ported")
			}
			connection.deliver(in.message)
		case out := <-connection.out:
			if err := stream.Send(out); err != nil {
				disconnected()
				return err
			}
		case <-connection.closed:
			// Unregistered or replaced: flush what was already queued, then
			// end the response stream as the dropped sender does in Core.
			for {
				select {
				case out := <-connection.out:
					if err := stream.Send(out); err != nil {
						return err
					}
					continue
				default:
				}
				break
			}
			connection.endFlows()
			return nil
		}
	}
}

// ScoutStreamShowConnections is handlers::scout_stream::show_connections (:177).
func (s *Server) ScoutStreamShowConnections(_ context.Context, _ *pb.ScoutStreamShowConnectionsRequest) (*pb.ScoutStreamShowConnectionsResponse, error) {
	s.scoutStreams.mu.RLock()
	defer s.scoutStreams.mu.RUnlock()
	response := &pb.ScoutStreamShowConnectionsResponse{}
	for machineID, connection := range s.scoutStreams.connections {
		uptime := time.Since(connection.connectedAt)
		if uptime < 0 {
			uptime = 0
		}
		response.ScoutStreamConnections = append(response.ScoutStreamConnections, &pb.ScoutStreamConnectionInfo{
			MachineId: &pb.MachineId{Id: machineID.String()},
			// format_system_time: whole seconds, chrono to_rfc3339
			ConnectedAt:   connection.connectedAt.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05+00:00"),
			UptimeSeconds: uint64(uptime / time.Second),
		})
	}
	return response, nil
}

// ScoutStreamDisconnect is handlers::scout_stream::disconnect (:203).
func (s *Server) ScoutStreamDisconnect(_ context.Context, req *pb.ScoutStreamDisconnectRequest) (*pb.ScoutStreamDisconnectResponse, error) {
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	return &pb.ScoutStreamDisconnectResponse{
		MachineId: &pb.MachineId{Id: machineID.String()},
		Success:   s.scoutStreams.unregister(machineID),
	}, nil
}

// ScoutStreamPing is handlers::scout_stream::ping (:218).
func (s *Server) ScoutStreamPing(ctx context.Context, req *pb.ScoutStreamAdminPingRequest) (*pb.ScoutStreamAdminPingResponse, error) {
	machineID, err := convertMachineID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if s.scoutStreams.get(machineID) == nil {
		return nil, notFound("scout agent connection", machineID.String())
	}
	// ScoutStreamScoutBoundMessage::new_flow
	request := &pb.ScoutStreamScoutBoundMessage{
		FlowUuid: &pb.UUID{Value: newUUID()},
		Payload: &pb.ScoutStreamScoutBoundMessage_ScoutStreamAgentPingRequest{
			ScoutStreamAgentPingRequest: &pb.ScoutStreamAgentPingRequest{},
		},
	}
	response, err := s.scoutStreams.sendRequest(ctx, machineID, request)
	if err != nil {
		st, _ := status.FromError(err)
		return nil, internalf("error while attempting to send ping request to scout: %s", st.Message())
	}
	ping, ok := response.GetPayload().(*pb.ScoutStreamApiBoundMessage_ScoutStreamAgentPingResponse)
	if !ok {
		return nil, internalf("unexpected response type from scout agent for ping response (machine_id=%s)", machineID)
	}
	switch reply := ping.ScoutStreamAgentPingResponse.GetReply().(type) {
	case *pb.ScoutStreamAgentPingResponse_Pong:
		return &pb.ScoutStreamAdminPingResponse{Pong: reply.Pong}, nil
	case *pb.ScoutStreamAgentPingResponse_Error:
		return nil, internalf("scout agent returned error attempting to ping agent (machine_id=%s): %s", machineID, reply.Error.GetMessage())
	}
	return nil, internalf("scout agent returned empty ping reply (machine_id=%s)", machineID)
}
