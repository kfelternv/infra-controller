package core

import (
	"context"
	"crypto/sha256"
	"io"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// scoutstreamTestClient serves s over gRPC on a loopback port and returns a
// client: the stream is exercised through the real transport. ScoutStream
// reads no database.
func scoutstreamTestClient(t *testing.T) pb.ForgeClient {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	pb.RegisterForgeServer(server, New(nil, DefaultConfig()))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewForgeClient(conn)
}

func scoutstreamTestID(tag string) *pb.MachineId {
	return &pb.MachineId{Id: machinemodel.NewMachineID(machinemodel.MachineIDSourceTpm, sha256.Sum256([]byte("scoutstream-"+tag)), machinemodel.MachineTypeHost).String()}
}

func scoutstreamTestInit(id *pb.MachineId) *pb.ScoutStreamApiBoundMessage {
	// crates/machine-a-tron/src/scout_stream.rs:177: no flow UUID, Init payload.
	return &pb.ScoutStreamApiBoundMessage{Payload: &pb.ScoutStreamApiBoundMessage_Init{Init: &pb.ScoutStreamInitRequest{MachineId: id}}}
}

// scoutstreamTestWaitConnected waits until the server has registered n
// connections: registration follows the Init message asynchronously.
func scoutstreamTestWaitConnected(t *testing.T, client pb.ForgeClient, n int) []*pb.ScoutStreamConnectionInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.ScoutStreamShowConnections(context.Background(), &pb.ScoutStreamShowConnectionsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.ScoutStreamConnections) == n {
			return resp.ScoutStreamConnections
		}
		if time.Now().After(deadline) {
			t.Fatalf("connections = %d, want %d", len(resp.ScoutStreamConnections), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScoutStreamPingAndDisconnect(t *testing.T) {
	client := scoutstreamTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id := scoutstreamTestID("ping")

	// Nothing is connected yet.
	_, err := client.ScoutStreamPing(ctx, &pb.ScoutStreamAdminPingRequest{MachineId: id})
	wantStatus(t, err, codes.NotFound, "scout agent connection not found: "+id.Id)
	_, err = client.ScoutStreamPing(ctx, &pb.ScoutStreamAdminPingRequest{})
	wantStatus(t, err, codes.InvalidArgument, "machine ID")

	stream, err := client.ScoutStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(scoutstreamTestInit(id)); err != nil {
		t.Fatal(err)
	}
	connections := scoutstreamTestWaitConnected(t, client, 1)
	if connections[0].GetMachineId().GetId() != id.Id {
		t.Fatalf("connection = %v", connections[0])
	}
	// The response headers arrive once the agent is registered, before any
	// message for the agent exists: machine-a-tron waits for them.
	headers := make(chan error, 1)
	go func() { _, err := stream.Header(); headers <- err }()
	select {
	case err := <-headers:
		if err != nil {
			t.Fatalf("response headers: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no response headers after the agent registered")
	}
	if _, err := time.Parse(time.RFC3339, connections[0].ConnectedAt); err != nil {
		t.Fatalf("connected_at = %q: %v", connections[0].ConnectedAt, err)
	}

	// The agent answers each ping request on its flow, as machine-a-tron
	// does; first with a pong, then with an error, then with nothing.
	replies := []*pb.ScoutStreamAgentPingResponse{
		{Reply: &pb.ScoutStreamAgentPingResponse_Pong{Pong: "pong from scout"}},
		{Reply: &pb.ScoutStreamAgentPingResponse_Error{Error: &pb.ScoutStreamError{Message: "agent is busy"}}},
		{},
	}
	agentDone := make(chan error, 1)
	go func() {
		for _, reply := range replies {
			request, err := stream.Recv()
			if err != nil {
				agentDone <- err
				return
			}
			if _, isPing := request.GetPayload().(*pb.ScoutStreamScoutBoundMessage_ScoutStreamAgentPingRequest); !isPing || request.GetFlowUuid() == nil {
				agentDone <- io.ErrUnexpectedEOF
				return
			}
			// A response on an unknown flow is dropped by the registry.
			_ = stream.Send(&pb.ScoutStreamApiBoundMessage{
				FlowUuid: &pb.UUID{Value: "00000000-0000-4000-8000-000000000001"},
				Payload:  &pb.ScoutStreamApiBoundMessage_ScoutStreamAgentPingResponse{ScoutStreamAgentPingResponse: reply},
			})
			if err := stream.Send(&pb.ScoutStreamApiBoundMessage{
				FlowUuid: request.GetFlowUuid(),
				Payload:  &pb.ScoutStreamApiBoundMessage_ScoutStreamAgentPingResponse{ScoutStreamAgentPingResponse: reply},
			}); err != nil {
				agentDone <- err
				return
			}
		}
		// After the disconnect the response stream ends without an error.
		_, err := stream.Recv()
		agentDone <- err
	}()

	pong, err := client.ScoutStreamPing(ctx, &pb.ScoutStreamAdminPingRequest{MachineId: id})
	if err != nil {
		t.Fatal(err)
	}
	if pong.Pong != "pong from scout" {
		t.Fatalf("pong = %q", pong.Pong)
	}
	_, err = client.ScoutStreamPing(ctx, &pb.ScoutStreamAdminPingRequest{MachineId: id})
	wantStatus(t, err, codes.Internal,
		"internal error: scout agent returned error attempting to ping agent (machine_id="+id.Id+"): agent is busy")
	_, err = client.ScoutStreamPing(ctx, &pb.ScoutStreamAdminPingRequest{MachineId: id})
	wantStatus(t, err, codes.Internal, "internal error: scout agent returned empty ping reply (machine_id="+id.Id+")")

	disconnected, err := client.ScoutStreamDisconnect(ctx, &pb.ScoutStreamDisconnectRequest{MachineId: id})
	if err != nil {
		t.Fatal(err)
	}
	if !disconnected.Success || disconnected.GetMachineId().GetId() != id.Id {
		t.Fatalf("disconnect = %v", disconnected)
	}
	if err := <-agentDone; err != io.EOF {
		t.Fatalf("agent stream ended with %v, want io.EOF", err)
	}
	scoutstreamTestWaitConnected(t, client, 0)
	again, err := client.ScoutStreamDisconnect(ctx, &pb.ScoutStreamDisconnectRequest{MachineId: id})
	if err != nil {
		t.Fatal(err)
	}
	if again.Success {
		t.Fatal("a second disconnect reported success")
	}
	_, err = client.ScoutStreamPing(ctx, &pb.ScoutStreamAdminPingRequest{MachineId: id})
	wantStatus(t, err, codes.NotFound, "scout agent connection not found: "+id.Id)
}

func TestScoutStreamInitAndClientClose(t *testing.T) {
	client := scoutstreamTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id := scoutstreamTestID("init")

	// The first message must be Init.
	stream, err := client.ScoutStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.ScoutStreamApiBoundMessage{Payload: &pb.ScoutStreamApiBoundMessage_ScoutStreamAgentPingResponse{}}); err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	wantStatus(t, err, codes.InvalidArgument, "first ScoutStream client message must be an init message")

	// Init without a machine id.
	if stream, err = client.ScoutStream(ctx); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(scoutstreamTestInit(nil)); err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	wantStatus(t, err, codes.InvalidArgument, "machine ID")

	// A stream closed before any message.
	if stream, err = client.ScoutStream(ctx); err != nil {
		t.Fatal(err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	wantStatus(t, err, codes.InvalidArgument, "invalid message received")
	scoutstreamTestWaitConnected(t, client, 0)

	// A connected agent that closes its side is unregistered, and a second
	// connection for the same machine replaces the first.
	first, err := client.ScoutStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Send(scoutstreamTestInit(id)); err != nil {
		t.Fatal(err)
	}
	scoutstreamTestWaitConnected(t, client, 1)
	second, err := client.ScoutStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Send(scoutstreamTestInit(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Recv(); err != io.EOF {
		t.Fatalf("replaced stream ended with %v, want io.EOF", err)
	}
	scoutstreamTestWaitConnected(t, client, 1)
	if err := second.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Recv(); err != io.EOF {
		t.Fatalf("closed stream ended with %v, want io.EOF", err)
	}
	scoutstreamTestWaitConnected(t, client, 0)
}
