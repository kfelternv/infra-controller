// Package e2e runs a simulated fleet against nico-go over real gRPC and HTTP
// and checks what machine-a-tron, the site health probe and the scale-test
// runner look at.
package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/fleet"
	"github.com/NVIDIA/infra-controller/nico-go/internal/harness"
	"github.com/NVIDIA/infra-controller/nico-go/internal/restapi"
)

const hosts = 2 * fleet.HostsPerRack

func start(t *testing.T) (*harness.Stack, []*fleet.Host) {
	t.Helper()
	stack, err := harness.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stack.Close)
	fleetHosts, err := stack.BringUp(context.Background(), hosts, 8)
	if err != nil {
		t.Fatal(err)
	}
	return stack, fleetHosts
}

func states(t *testing.T, stack *harness.Stack, ids []*pb.MachineId) map[string]string {
	t.Helper()
	list, err := stack.Forge.FindMachinesByIds(context.Background(), &pb.MachinesByIdsRequest{MachineIds: ids})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range list.GetMachines() {
		out[m.GetId().GetId()] = m.GetState()
	}
	return out
}

func TestFleetReachesReady(t *testing.T) {
	stack, fleetHosts := start(t)
	ctx := context.Background()

	all, err := stack.Forge.FindMachineIds(ctx, &pb.MachineSearchConfig{IncludeDpus: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(all.GetMachineIds()), hosts*3; got != want {
		t.Fatalf("machines = %d, want %d (each host has two DPUs)", got, want)
	}
	for id, state := range states(t, stack, all.GetMachineIds()) {
		if state != "Ready" {
			t.Errorf("machine %s is %q, want Ready", id, state)
		}
		if len(id) != 59 || id[:5] != "fm100" {
			t.Errorf("machine id %q is not a Core machine id", id)
		}
	}

	hostsOnly, err := stack.Forge.FindMachineIds(ctx, &pb.MachineSearchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	compact, err := stack.Forge.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: hostsOnly.GetMachineIds()})
	if err != nil {
		t.Fatal(err)
	}
	if len(compact.GetHosts()) != hosts {
		t.Fatalf("host states = %d, want %d", len(compact.GetHosts()), hosts)
	}
	for _, h := range compact.GetHosts() {
		if !h.GetAllocation().GetAllocatable() || len(h.GetDpuIds()) != 2 || h.GetRackId().GetId() == "" || h.GetBmcIp() == "" {
			t.Errorf("host %s: allocatable=%v dpus=%d rack=%q bmc=%q", h.GetId().GetId(),
				h.GetAllocation().GetAllocatable(), len(h.GetDpuIds()), h.GetRackId().GetId(), h.GetBmcIp())
		}
	}
	// The probe calls the compact read with no ids to learn whether Core has it.
	if _, err := stack.Forge.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty compact read: %v, want InvalidArgument", err)
	}

	linked, err := stack.Forge.GetAllExpectedMachinesLinked(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range linked.GetExpectedMachines() {
		if m.GetMachineId().GetId() == "" || m.GetExploredEndpointAddress() == "" {
			t.Errorf("expected machine %s is not linked", m.GetChassisSerialNumber())
		}
	}

	rackIDs, err := stack.Forge.FindRackIds(ctx, &pb.RackSearchFilter{})
	if err != nil {
		t.Fatal(err)
	}
	racks, err := stack.Forge.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: rackIDs.GetRackIds()})
	if err != nil {
		t.Fatal(err)
	}
	if len(racks.GetRacks()) != 2 {
		t.Fatalf("racks = %d, want 2", len(racks.GetRacks()))
	}
	for _, r := range racks.GetRacks() {
		if got := r.GetStatus().GetLifecycle().GetState(); got != `{"state":"ready"}` {
			t.Errorf("rack %s lifecycle = %s", r.GetId().GetId(), got)
		}
	}

	// A second expected record for the same BMC is the runner's "existed before".
	if err := fleetHosts[0].Register(ctx, stack.Forge); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate expected machine: %v, want AlreadyExists", err)
	}
	// A host nobody declared is machine-a-tron's "not ingested yet".
	stranger := fleet.NewHost(hosts + 100)
	if err := stranger.BMCDHCP(ctx, stack.Forge); err != nil {
		t.Fatal(err)
	}
	for i := range stranger.DPUs {
		if err := stranger.BootDPU(ctx, stack.Forge, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := stranger.BootHost(ctx, stack.Forge); status.Code(err) != codes.InvalidArgument {
		t.Errorf("undeclared host discovery: %v, want InvalidArgument", err)
	}
}

func TestRackWaitsForEveryHost(t *testing.T) {
	stack, err := harness.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stack.Close)
	ctx := context.Background()
	if err := fleet.RegisterRack(ctx, stack.Forge, 0); err != nil {
		t.Fatal(err)
	}
	rack := func() string {
		racks, err := stack.Forge.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: []*pb.RackId{{Id: "rack-00000"}}})
		if err != nil {
			t.Fatal(err)
		}
		return racks.GetRacks()[0].GetStatus().GetLifecycle().GetState()
	}
	for i := range fleet.HostsPerRack {
		if got := rack(); got != `{"state":"initializing"}` {
			t.Fatalf("rack with %d of %d hosts ready = %s", i, fleet.HostsPerRack, got)
		}
		if err := fleet.NewHost(i).BringUp(ctx, stack.Forge); err != nil {
			t.Fatal(err)
		}
	}
	if got := rack(); got != `{"state":"ready"}` {
		t.Fatalf("rack with every host ready = %s", got)
	}
}

func TestInstanceLifecycleOverREST(t *testing.T) {
	stack, fleetHosts := start(t)
	ctx := context.Background()

	// The probe's totals read: only the header is used.
	var page []map[string]any
	code, header, err := stack.Do(http.MethodGet, harness.ProviderOrg, "machine?siteId="+harness.SiteID+"&pageSize=1", nil, &page)
	if err != nil || code != http.StatusOK {
		t.Fatalf("list machines: %d %v", code, err)
	}
	var pagination struct{ Total, PageSize int }
	if err := json.Unmarshal([]byte(header.Get("X-Pagination")), &pagination); err != nil {
		t.Fatal(err)
	}
	if pagination.Total != hosts || len(page) != 1 {
		t.Fatalf("machine total = %d (page of %d), want %d hosts and no DPUs", pagination.Total, len(page), hosts)
	}

	// Fixture: an instance type holding four hosts, and an allocation of three.
	var instanceType map[string]any
	if code, _, err = stack.Do(http.MethodPost, harness.ProviderOrg, "instance/type", map[string]any{"name": "st", "siteId": harness.SiteID}, &instanceType); err != nil || code != http.StatusCreated {
		t.Fatalf("create instance type: %d %v", code, err)
	}
	typeID := instanceType["id"].(string)
	var restIDs []string
	for _, h := range fleetHosts[:4] {
		restIDs = append(restIDs, restapi.MachineRESTID(h.MachineID))
	}
	if code, _, err = stack.Do(http.MethodPost, harness.ProviderOrg, "instance/type/"+typeID+"/machine", map[string]any{"machineIds": restIDs}, nil); err != nil || code != http.StatusCreated {
		t.Fatalf("assign machines: %d %v", code, err)
	}
	if code, _, err = stack.Do(http.MethodPost, harness.ProviderOrg, "allocation", map[string]any{
		"name": "st", "siteId": harness.SiteID,
		"allocationConstraints": []map[string]any{{"resourceType": "InstanceType", "resourceTypeId": typeID, "constraintType": "Reserved", "constraintValue": 3}},
	}, nil); err != nil || code != http.StatusCreated {
		t.Fatalf("create allocation: %d %v", code, err)
	}
	stats := func() map[string]any {
		var got struct{ AllocationStats map[string]any }
		code, _, err := stack.Do(http.MethodGet, harness.TenantOrg, "instance/type/"+typeID+"?includeAllocationStats=true", nil, &got)
		if err != nil || code != http.StatusOK {
			t.Fatalf("read instance type: %d %v", code, err)
		}
		return got.AllocationStats
	}
	if s := stats(); s["assigned"] != 4.0 || s["total"] != 3.0 || s["used"] != 0.0 || s["unusedUsable"] != 3.0 {
		t.Fatalf("allocation stats before create = %v", s)
	}

	// The runner labels two hosts, then asks for a batch of two on that label.
	for _, id := range restIDs[:2] {
		if code, _, err = stack.Do(http.MethodPatch, harness.ProviderOrg, "machine/"+id, map[string]any{"labels": map[string]string{"scale-test-instance": "b1"}}, nil); err != nil || code != http.StatusOK {
			t.Fatalf("label machine: %d %v", code, err)
		}
	}
	batch := map[string]any{
		"namePrefix": "st-run-b1-c1", "count": 2, "instanceTypeId": typeID,
		"machineLabelSelector": map[string]string{"scale-test-instance": "b1"},
	}
	var created []map[string]any
	if code, _, err = stack.Do(http.MethodPost, harness.TenantOrg, "instance/batch", batch, &created); err != nil || code != http.StatusCreated {
		t.Fatalf("create batch: %d %v", code, err)
	}
	if len(created) != 2 {
		t.Fatalf("batch created %d instances, want 2", len(created))
	}
	onLabelled := map[string]bool{restIDs[0]: true, restIDs[1]: true}
	for _, inst := range created {
		if !onLabelled[inst["machineId"].(string)] || inst["status"] != "Ready" {
			t.Errorf("instance %v is not Ready on a labelled host", inst)
		}
	}
	// No labelled host is left, so the same batch must create nothing.
	if code, _, _ = stack.Do(http.MethodPost, harness.TenantOrg, "instance/batch", batch, nil); code != http.StatusConflict {
		t.Fatalf("second batch = %d, want 409", code)
	}
	if s := stats(); s["used"] != 2.0 || s["unusedUsable"] != 1.0 {
		t.Fatalf("allocation stats after create = %v", s)
	}

	assigned := []*pb.MachineId{{Id: fleetHosts[0].MachineID}, {Id: fleetHosts[1].MachineID}}
	for id, state := range states(t, stack, assigned) {
		if state != "Assigned/Ready" {
			t.Errorf("host %s with an instance is %q", id, state)
		}
	}
	instances, err := stack.Forge.FindInstanceIds(ctx, &pb.InstanceSearchFilter{})
	if err != nil || len(instances.GetInstanceIds()) != 2 {
		t.Fatalf("Core instances = %d %v, want 2", len(instances.GetInstanceIds()), err)
	}
	// Another tenant must not see them.
	var other []map[string]any
	if _, _, err = stack.Do(http.MethodGet, "someone-else", "instance", nil, &other); err != nil || len(other) != 0 {
		t.Fatalf("another org sees %d instances (%v)", len(other), err)
	}

	// Delete: the host is not Ready again until Scout has run its cleanup.
	for _, inst := range created {
		if code, _, err = stack.Do(http.MethodDelete, harness.TenantOrg, "instance/"+inst["id"].(string), nil, nil); err != nil || code != http.StatusAccepted {
			t.Fatalf("delete instance: %d %v", code, err)
		}
	}
	for id, state := range states(t, stack, assigned) {
		if state == "Ready" || state == "Assigned/Ready" {
			t.Errorf("host %s is %q right after delete, before cleanup", id, state)
		}
	}
	for _, h := range fleetHosts[:2] {
		for {
			done, err := h.ScoutCycle(ctx, stack.Forge)
			if err != nil {
				t.Fatal(err)
			}
			if done {
				break
			}
		}
	}
	for id, state := range states(t, stack, assigned) {
		if state != "Ready" {
			t.Errorf("host %s is %q after cleanup, want Ready", id, state)
		}
	}
	if s := stats(); s["used"] != 0.0 || s["unusedUsable"] != 3.0 {
		t.Fatalf("allocation stats after delete = %v", s)
	}
}

// Scout opens this stream once it is polling; a refusal makes it reconnect
// every ten seconds, per host.
func TestScoutStreamStaysOpen(t *testing.T) {
	stack, err := harness.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stack.Close)
	stream, err := stack.Forge.ScoutStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := stream.Send(&pb.ScoutStreamApiBoundMessage{}); err != nil {
			t.Fatalf("send on Scout stream: %v", err)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Scout stream ended with %v, want a clean end", err)
	}
}
