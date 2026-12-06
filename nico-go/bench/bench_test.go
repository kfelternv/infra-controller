// Package bench measures the calls a NICo scale test makes, against nico-go
// holding a full simulated fleet, over real gRPC and HTTP on loopback.
//
//	go test ./bench -bench . -benchtime 3s
//
// NICO_BENCH_HOSTS sets the fleet size (default 20016: the 1,112-rack fleet
// of 20,016 hosts and 40,032 DPUs).
package bench

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/NVIDIA/infra-controller/nico-go/internal/fleet"
	"github.com/NVIDIA/infra-controller/nico-go/internal/harness"
	"github.com/NVIDIA/infra-controller/nico-go/internal/restapi"
)

var (
	stack    *harness.Stack
	hosts    []*fleet.Host
	hostIDs  []*pb.MachineId
	fresh    atomic.Int64 // index of the next host no benchmark has used
	typeID   string
	fleetN   = 20016
	ctx      = context.Background()
	bringUpS float64
)

func TestMain(m *testing.M) {
	if v, err := strconv.Atoi(os.Getenv("NICO_BENCH_HOSTS")); err == nil && v > 0 {
		fleetN = v
	}
	var err error
	if stack, err = harness.Start(); err != nil {
		panic(err)
	}
	start := time.Now()
	if hosts, err = stack.BringUp(ctx, fleetN, 4*runtime.GOMAXPROCS(0)); err != nil {
		panic(err)
	}
	bringUpS = time.Since(start).Seconds()
	var mem runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mem)
	fmt.Printf("fleet: %d hosts + %d DPUs Ready in %.2fs (%.0f hosts/s, %d RPCs/host), heap %.0f MiB, GOMAXPROCS %d\n",
		fleetN, 2*fleetN, bringUpS, float64(fleetN)/bringUpS, rpcsPerHost, float64(mem.HeapAlloc)/(1<<20), runtime.GOMAXPROCS(0))
	fresh.Store(int64(fleetN) + 1000)
	for _, h := range hosts {
		hostIDs = append(hostIDs, &pb.MachineId{Id: h.MachineID})
	}

	// Instance fixture: every host in one instance type, allocated in full.
	var it map[string]any
	must(stack.Do(http.MethodPost, harness.ProviderOrg, "instance/type", map[string]any{"name": "bench", "siteId": harness.SiteID}, &it))
	typeID = it["id"].(string)
	for i := 0; i < len(hosts); i += 100 {
		var ids []string
		for _, h := range hosts[i:min(i+100, len(hosts))] {
			ids = append(ids, restapi.MachineRESTID(h.MachineID))
		}
		must(stack.Do(http.MethodPost, harness.ProviderOrg, "instance/type/"+typeID+"/machine", map[string]any{"machineIds": ids}, nil))
	}
	code := m.Run()
	stack.Close()
	os.Exit(code)
}

// rpcsPerHost is the number of gRPC calls fleet.Host.BringUp makes: 1 expected
// record, 3 BMC DHCP, 7 per DPU, and 7 for the host.
const rpcsPerHost = 1 + 3 + 2*7 + 7

func must(code int, _ http.Header, err error) {
	if err != nil || code >= 300 {
		panic(fmt.Sprintf("fixture request failed: %d %v", code, err))
	}
}

// parallel runs call from GOMAXPROCS goroutines. ns/op is wall time per call
// across all of them, so calls/s is the throughput at saturation; ms/call is
// the mean time one caller waited for one call under that load.
func parallel(b *testing.B, call func(i int) error) {
	b.Helper()
	var n, waited atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(p *testing.PB) {
		for p.Next() {
			start := time.Now()
			if err := call(int(n.Add(1))); err != nil {
				b.Error(err)
				return
			}
			waited.Add(int64(time.Since(start)))
		}
	})
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "calls/s")
	b.ReportMetric(float64(waited.Load())/float64(b.N)/1e6, "ms/call")
}

func slice(i, n int) []*pb.MachineId {
	start := (i * n) % (len(hostIDs) - n)
	return hostIDs[start : start+n]
}

// ---- machine-a-tron: bring-up ----

// machine-a-tron calls these at startup and, for the firmware list, every two
// seconds.
func BenchmarkVersion(b *testing.B) {
	parallel(b, func(int) error {
		_, err := stack.Forge.Version(ctx, &pb.VersionRequest{})
		return err
	})
}

func BenchmarkGetDesiredFirmwareVersions(b *testing.B) {
	parallel(b, func(int) error {
		_, err := stack.Forge.GetDesiredFirmwareVersions(ctx, &pb.GetDesiredFirmwareVersionsRequest{})
		return err
	})
}

// The BMC DHCP renewal every simulated BMC sends each 15 minutes.
func BenchmarkDiscoverDhcpRenew(b *testing.B) {
	parallel(b, func(i int) error {
		_, err := stack.Forge.DiscoverDhcp(ctx, &pb.DhcpDiscovery{MacAddress: hosts[i%len(hosts)].BMCMac, RelayAddress: "10.0.0.1"})
		return err
	})
}

func BenchmarkGetPxeInstructions(b *testing.B) {
	parallel(b, func(i int) error {
		ip := hosts[i%len(hosts)].DPUs[0].AdminIP
		_, err := stack.Forge.GetPxeInstructions(ctx, &pb.PxeInstructionRequest{Arch: pb.MachineArchitecture_X86, ClientIp: &ip})
		return err
	})
}

// ---- machine-a-tron: steady state ----

// Scout's poll, once a minute per host.
func BenchmarkForgeAgentControl(b *testing.B) {
	parallel(b, func(i int) error {
		_, err := stack.Forge.ForgeAgentControl(ctx, &pb.ForgeAgentControlRequest{MachineId: hostIDs[i%len(hostIDs)]})
		return err
	})
}

// The DPU agent's loop, every 20 seconds per DPU: agent control, network
// config, network status. A call here is all three RPCs.
func BenchmarkDpuAgentCycle(b *testing.B) {
	parallel(b, func(i int) error { return hosts[i%len(hosts)].DPUCycle(ctx, stack.Forge, i%2, true) })
}

// ---- site health probe: device sweep ----

func BenchmarkFindMachineIds(b *testing.B) {
	parallel(b, func(int) error {
		_, err := stack.Forge.FindMachineIds(ctx, &pb.MachineSearchConfig{IncludeDpus: true})
		return err
	})
}

func BenchmarkFindHostStatesByIds100(b *testing.B) {
	parallel(b, func(i int) error {
		_, err := stack.Forge.FindHostStatesByIds(ctx, &pb.HostStatesByIdsRequest{HostIds: slice(i, 100)})
		return err
	})
}

func BenchmarkFindMachinesByIds100(b *testing.B) {
	parallel(b, func(i int) error {
		_, err := stack.Forge.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{MachineIds: slice(i, 100)})
		return err
	})
}

func BenchmarkGetAllExpectedMachinesLinked(b *testing.B) {
	parallel(b, func(int) error {
		_, err := stack.Forge.GetAllExpectedMachinesLinked(ctx, &emptypb.Empty{})
		return err
	})
}

func BenchmarkFindRacksByIds100(b *testing.B) {
	var ids []*pb.RackId
	for i := range 100 {
		ids = append(ids, &pb.RackId{Id: fmt.Sprintf("rack-%05d", i)})
	}
	parallel(b, func(int) error {
		_, err := stack.Forge.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: ids})
		return err
	})
}

// One full probe device sweep, as the probe does it: ids, then hosts in
// batches of 100, racks, and the linked expected records.
func BenchmarkProbeSweep(b *testing.B) {
	for b.Loop() {
		ids, err := stack.Forge.FindMachineIds(ctx, &pb.MachineSearchConfig{IncludeDpus: true})
		if err != nil {
			b.Fatal(err)
		}
		all := ids.GetMachineIds()
		for i := 0; i < len(all); i += 100 {
			if _, err := stack.Forge.FindMachinesByIds(ctx, &pb.MachinesByIdsRequest{MachineIds: all[i:min(i+100, len(all))]}); err != nil {
				b.Fatal(err)
			}
		}
		racks, err := stack.Forge.FindRackIds(ctx, &pb.RackSearchFilter{})
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < len(racks.GetRackIds()); i += 100 {
			if _, err := stack.Forge.FindRacksByIds(ctx, &pb.RacksByIdsRequest{RackIds: racks.GetRackIds()[i:min(i+100, len(racks.GetRackIds()))]}); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := stack.Forge.GetAllExpectedMachinesLinked(ctx, &emptypb.Empty{}); err != nil {
			b.Fatal(err)
		}
	}
}

// ---- firmware command ----

func BenchmarkSetFirmwareUpdateTimeWindow100(b *testing.B) {
	now := time.Now()
	parallel(b, func(i int) error {
		_, err := stack.Forge.SetFirmwareUpdateTimeWindow(ctx, &pb.SetFirmwareUpdateTimeWindowRequest{
			MachineIds: slice(i, 100), StartTimestamp: timestamppb.New(now), EndTimestamp: timestamppb.New(now.Add(2 * time.Hour)),
		})
		return err
	})
}

// ---- REST: probe reads ----

func rest(method, org, path string, body any) error {
	code, _, err := stack.Do(method, org, path, body, nil)
	if err == nil && code >= 300 {
		err = fmt.Errorf("%s %s: HTTP %d", method, path, code)
	}
	return err
}

func BenchmarkRESTMachineTotal(b *testing.B) {
	parallel(b, func(int) error {
		return rest(http.MethodGet, harness.ProviderOrg, "machine?siteId="+harness.SiteID+"&pageSize=1", nil)
	})
}

func BenchmarkRESTMachinePage100(b *testing.B) {
	pages := len(hosts) / 100
	parallel(b, func(i int) error {
		return rest(http.MethodGet, harness.ProviderOrg,
			fmt.Sprintf("machine?siteId=%s&pageSize=100&orderBy=ID_ASC&pageNumber=%d", harness.SiteID, 1+i%pages), nil)
	})
}

func BenchmarkRESTInstanceTypeAllocationStats(b *testing.B) {
	parallel(b, func(int) error {
		return rest(http.MethodGet, harness.TenantOrg, "instance/type/"+typeID+"?includeAllocationStats=true", nil)
	})
}

// ---- REST: the runner's instance commands ----

func BenchmarkRESTMachineLabelPatch(b *testing.B) {
	parallel(b, func(i int) error {
		h := hosts[i%len(hosts)]
		return rest(http.MethodPatch, harness.ProviderOrg, "machine/"+restapi.MachineRESTID(h.MachineID),
			map[string]any{"labels": map[string]string{"bench": strconv.Itoa(i)}})
	})
}

// One instance's whole life: a batch create of 18 (the runner's largest
// batch), then per instance a delete and the Scout cleanup that returns the
// host to Ready. Reported per instance.
func BenchmarkRESTInstanceLifecycle(b *testing.B) {
	const batch = 18
	byID := map[string]*fleet.Host{}
	for _, h := range hosts {
		byID[restapi.MachineRESTID(h.MachineID)] = h
	}
	b.ResetTimer()
	for done := 0; done < b.N; done += batch {
		var created []map[string]any
		code, _, err := stack.Do(http.MethodPost, harness.TenantOrg, "instance/batch",
			map[string]any{"namePrefix": "bench", "count": batch, "instanceTypeId": typeID}, &created)
		if err != nil || code != http.StatusCreated || len(created) != batch {
			b.Fatalf("batch create: %d %v (%d instances)", code, err, len(created))
		}
		for _, inst := range created {
			if err := rest(http.MethodDelete, harness.TenantOrg, "instance/"+inst["id"].(string), nil); err != nil {
				b.Fatal(err)
			}
			h := byID[inst["machineId"].(string)]
			for {
				idle, err := h.ScoutCycle(ctx, stack.Forge)
				if err != nil {
					b.Fatal(err)
				}
				if idle {
					break
				}
			}
		}
	}
}

// The benchmarks below add hosts to the site, so they run last and the
// reads above see exactly the configured fleet.

// ---- the runner's ingestion writes ----

func BenchmarkAddExpectedMachine(b *testing.B) {
	parallel(b, func(int) error { return fleet.NewHost(int(fresh.Add(1))).Register(ctx, stack.Forge) })
}

// One whole host: expected record, BMC DHCP, both DPUs, the host, to Ready.
// A call here is all 25 RPCs of one host.
func BenchmarkBringUpHost(b *testing.B) {
	parallel(b, func(int) error { return fleet.NewHost(int(fresh.Add(1))).BringUp(ctx, stack.Forge) })
}

// A call here is three first-time leases: the host BMC and both DPU BMCs.
func BenchmarkDiscoverDhcpNew(b *testing.B) {
	parallel(b, func(int) error { return fleet.NewHost(int(fresh.Add(1))).BMCDHCP(ctx, stack.Forge) })
}
