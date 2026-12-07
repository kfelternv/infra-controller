package rms

import (
	"bytes"
	"context"
	"net"
	"os"
	"reflect"
	"regexp"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// rpcs lists every RPC the client makes with the Go types of its messages.
var rpcs = []struct {
	service, method   string
	request, response any
}{
	{ServiceRackManager, "GetVersion", GetVersionRequest{}, GetVersionResponse{}},
	{ServiceRackManager, "GetJobStatus", GetJobStatusRequest{}, GetJobStatusResponse{}},
	{ServiceRackManager, "UpdateSwitchSystemPassword", UpdateSwitchSystemPasswordRequest{}, UpdateSwitchSystemPasswordResponse{}},
	{ServiceRackManager, "BatchGetNodeDeviceInfo", BatchGetNodeDeviceInfoRequest{}, BatchGetNodeDeviceInfoResponse{}},
	{ServiceRackManager, "ConfigureSwitchCertificate", ConfigureSwitchCertificateRequest{}, ConfigureSwitchCertificateResponse{}},
	{ServiceRackManager, "GetConfigureSwitchCertificateJobStatus", GetConfigureSwitchCertificateJobStatusRequest{}, GetConfigureSwitchCertificateJobStatusResponse{}},
	{ServiceRackManager, "BatchDisableSwitchMtls", BatchDisableSwitchMtlsRequest{}, BatchDisableSwitchMtlsResponse{}},
	{ServiceRackManager, "GetScaleUpFabricStatus", GetScaleUpFabricStatusRequest{}, GetScaleUpFabricStatusResponse{}},
	{ServiceRackManager, "BatchGetScaleUpFabricServiceStatus", BatchGetScaleUpFabricServiceStatusRequest{}, BatchGetScaleUpFabricServiceStatusResponse{}},
	{ServiceRackManagerV2, "ConfigureScaleUpFabricManager", ConfigureScaleUpFabricManagerRequest{}, ConfigureScaleUpFabricManagerResponse{}},
}

// The Go structs name only fields the descriptors have, with the Go shape
// the proto field requires, for the input and output of every RPC.
func TestStructsMatchDescriptors(t *testing.T) {
	for _, rpc := range rpcs {
		md, err := methodDescriptor(rpc.service, rpc.method)
		if err != nil {
			t.Fatal(err)
		}
		if md.IsStreamingClient() || md.IsStreamingServer() {
			t.Errorf("%s/%s is not unary", rpc.service, rpc.method)
		}
		if err := checkStruct(md.Input(), reflect.TypeOf(rpc.request)); err != nil {
			t.Errorf("%s request: %v", rpc.method, err)
		}
		if err := checkStruct(md.Output(), reflect.TypeOf(rpc.response)); err != nil {
			t.Errorf("%s response: %v", rpc.method, err)
		}
	}
}

// The descriptor set was built from the embedded proto text: every rpc and
// message the text declares is in the descriptors, and no other.
func TestDescriptorSetMatchesProtoText(t *testing.T) {
	registry, err := descriptors()
	if err != nil {
		t.Fatal(err)
	}
	rpc := regexp.MustCompile(`(?m)^\s*rpc\s+(\w+)\s*\(`)
	message := regexp.MustCompile(`(?m)^message\s+(\w+)\s*\{`)
	for _, file := range []struct{ name, text, service string }{
		{"rack_manager.proto", rackManagerProto, ServiceRackManager},
		{"rack_manager_v2.proto", rackManagerV2Proto, ServiceRackManagerV2},
	} {
		fd, err := registry.FindFileByPath(file.name)
		if err != nil {
			t.Fatal(err)
		}
		d, err := registry.FindDescriptorByName(protoreflect.FullName(file.service))
		if err != nil {
			t.Fatal(err)
		}
		methods := d.(protoreflect.ServiceDescriptor).Methods()
		names := rpc.FindAllStringSubmatch(file.text, -1)
		if len(names) == 0 || len(names) != methods.Len() {
			t.Errorf("%s: %d rpcs in the text, %d in the descriptor", file.name, len(names), methods.Len())
		}
		for _, m := range names {
			if methods.ByName(protoreflect.Name(m[1])) == nil {
				t.Errorf("%s: rpc %s is not in the descriptor", file.name, m[1])
			}
		}
		messages := message.FindAllStringSubmatch(file.text, -1)
		if len(messages) == 0 || len(messages) != fd.Messages().Len() {
			t.Errorf("%s: %d top-level messages in the text, %d in the descriptor", file.name, len(messages), fd.Messages().Len())
		}
		for _, m := range messages {
			if fd.Messages().ByName(protoreflect.Name(m[1])) == nil {
				t.Errorf("%s: message %s is not in the descriptor", file.name, m[1])
			}
		}
	}
}

// The bytes of an encoded request are the proto wire encoding written out
// by hand from the field numbers of rack_manager.proto: NodeSet.nodes = 1,
// NodeInfo{node_id = 1, rack_id = 2, type = 3, host_endpoint = 5,
// node_descriptor = 6}, Endpoint{interface = 1, port = 2, credentials = 3},
// NetworkInterface{ip_address = 1, mac_address = 2, host_name = 3},
// Credentials.user_pass = 1, UsernamePassword{username = 1, password = 2},
// NodeDescriptor.attributes = 1 (map entry key = 1, value = 2),
// UpdateSwitchSystemPasswordRequest{nodes = 2, username = 3, password = 4}.
func TestEncodeWireBytes(t *testing.T) {
	nodeType := NodeTypeSwitchGb200Nvidia
	host := "sw.example"
	request := UpdateSwitchSystemPasswordRequest{
		Nodes: &NodeSet{Nodes: []NodeInfo{{
			NodeID: "aa:bb:cc:dd:ee:ff",
			RackID: "rack-001",
			Type:   &nodeType,
			HostEndpoint: &Endpoint{
				Interface:   &NetworkInterface{IPAddress: "10.0.0.5", MacAddress: "02:00:00:00:00:01", HostName: &host},
				Credentials: &Credentials{UserPass: &UsernamePassword{Username: "admin", Password: "old"}},
			},
			NodeDescriptor: &NodeDescriptor{Attributes: map[string]string{"role": "switch"}},
		}}},
		Username: "admin",
		Password: "new",
	}
	md, err := messageDescriptor("rack_manager.UpdateSwitchSystemPasswordRequest")
	if err != nil {
		t.Fatal(err)
	}
	m, err := encode(md, reflect.ValueOf(request))
	if err != nil {
		t.Fatal(err)
	}
	got, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	str := func(b []byte, num protowire.Number, s string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), s)
	}
	sub := func(b []byte, num protowire.Number, body []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), body)
	}
	userPass := str(str(nil, 1, "admin"), 2, "old")
	iface := str(str(str(nil, 1, "10.0.0.5"), 2, "02:00:00:00:00:01"), 3, "sw.example")
	// port 0 is not sent (proto3 implicit presence)
	endpoint := sub(sub(nil, 1, iface), 3, sub(nil, 1, userPass))
	descriptor := sub(nil, 1, str(str(nil, 1, "role"), 2, "switch"))
	node := str(str(nil, 1, "aa:bb:cc:dd:ee:ff"), 2, "rack-001")
	node = protowire.AppendVarint(protowire.AppendTag(node, 3, protowire.VarintType), 3)
	node = sub(sub(node, 5, endpoint), 6, descriptor)
	want := str(str(sub(nil, 2, sub(nil, 1, node)), 3, "admin"), 4, "new")
	if !bytes.Equal(got, want) {
		t.Fatalf("wire bytes differ\n got %x\nwant %x", got, want)
	}

	// and back
	var decoded UpdateSwitchSystemPasswordRequest
	back := dynamicpb.NewMessage(md)
	if err := proto.Unmarshal(want, back); err != nil {
		t.Fatal(err)
	}
	if err := decode(back, reflect.ValueOf(&decoded).Elem()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, request) {
		t.Fatalf("decoded %+v, want %+v", decoded, request)
	}
}

// Presence: an optional field that is set to its zero value is sent, an
// unset one decodes to nil, and a scalar zero is not sent.
func TestOptionalPresence(t *testing.T) {
	md, err := messageDescriptor("rack_manager.NodeDeviceInfo")
	if err != nil {
		t.Fatal(err)
	}
	zero := uint32(0)
	m, err := encode(md, reflect.ValueOf(NodeDeviceInfo{NodeID: "n", SlotNumber: &zero}))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := proto.Marshal(m)
	back := dynamicpb.NewMessage(md)
	if err := proto.Unmarshal(raw, back); err != nil {
		t.Fatal(err)
	}
	var got NodeDeviceInfo
	if err := decode(back, reflect.ValueOf(&got).Elem()); err != nil {
		t.Fatal(err)
	}
	if got.SlotNumber == nil || *got.SlotNumber != 0 || got.TrayIndex != nil || got.ChassisSN != nil {
		t.Fatalf("presence lost: %+v", got)
	}
}

func TestCheckStructRejectsWrongShape(t *testing.T) {
	md, _ := messageDescriptor("rack_manager.NodeDeviceInfo")
	for name, typ := range map[string]any{
		"unknown field": struct {
			X string `pb:"nope"`
		}{},
		"optional without a pointer": struct {
			X uint32 `pb:"slot_number"`
		}{},
		"wrong kind": struct {
			X int32 `pb:"node_id"`
		}{},
	} {
		if err := checkStruct(md, reflect.TypeOf(typ)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestErrorText(t *testing.T) {
	err := &Error{Status: status.New(codes.NotFound, `job "x" not found`)}
	want := `The connection or API call to the Rack Manager server returned code: 'Some requested entity was not found', message: "job \"x\" not found"`
	if err.Error() != want {
		t.Fatalf("got %s", err.Error())
	}
	if code, ok := CodeOf(err); !ok || code != codes.NotFound {
		t.Fatalf("code %v %v", code, ok)
	}
	if name, ok := JobErrorName(13); !ok || name != "JOB_ERROR_TIMEOUT" {
		t.Fatalf("JobErrorName: %q %v", name, ok)
	}
	if _, ok := JobExecutionStateName(99); ok {
		t.Fatal("unknown state has a name")
	}
}

// A call goes out on the wire under the full method name of the service
// descriptor and its response is decoded: a gRPC server answers
// GetJobStatus with messages built from the same descriptors.
func TestClientCallsServer(t *testing.T) {
	md, err := methodDescriptor(ServiceRackManager, "GetJobStatus")
	if err != nil {
		t.Fatal(err)
	}
	var seen GetJobStatusRequest
	handler := func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		in := dynamicpb.NewMessage(md.Input())
		if err := dec(in); err != nil {
			return nil, err
		}
		if err := decode(in, reflect.ValueOf(&seen).Elem()); err != nil {
			return nil, err
		}
		if seen.JobID == "missing" {
			return nil, status.Error(codes.NotFound, "no such job")
		}
		parent := "p"
		return encode(md.Output(), reflect.ValueOf(GetJobStatusResponse{JobStates: []JobStatus{
			{JobID: seen.JobID, ExecutionState: JobExecutionStateCompleted, ChildJobIDs: []string{"c"}},
			{JobID: "c", ParentJobID: &parent, ExecutionState: JobExecutionStateRunning},
		}}))
	}
	server := grpc.NewServer()
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: ServiceRackManager,
		HandlerType: (*any)(nil),
		Methods:     []grpc.MethodDesc{{MethodName: "GetJobStatus", Handler: handler}},
	}, struct{}{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	enforce := false
	client, err := NewClient(Config{APIURL: "http://" + listener.Addr().String(), EnforceTLS: enforce})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	response, err := client.GetJobStatus(context.Background(), &GetJobStatusRequest{JobID: "j1", IncludeChildJobStates: true})
	if err != nil {
		t.Fatal(err)
	}
	if !seen.IncludeChildJobStates || len(response.JobStates) != 2 || response.JobStates[0].JobID != "j1" ||
		response.JobStates[1].ParentJobID == nil || *response.JobStates[1].ParentJobID != "p" ||
		response.JobStates[0].ParentJobID != nil || response.JobStates[1].ExecutionState != JobExecutionStateRunning {
		t.Fatalf("response %+v", response)
	}
	if _, err := client.GetJobStatus(context.Background(), &GetJobStatusRequest{JobID: "missing"}); err == nil {
		t.Fatal("no error")
	} else if code, ok := CodeOf(err); !ok || code != codes.NotFound {
		t.Fatalf("error %v", err)
	}
	// An RPC the server does not serve is UNIMPLEMENTED.
	if _, err := client.GetVersion(context.Background()); err == nil {
		t.Fatal("no error")
	} else if code, _ := CodeOf(err); code != codes.Unimplemented {
		t.Fatalf("error %v", err)
	}
}

// An http URL with TLS enforced and usable TLS material is librms's
// InvalidHTTPURL: every call fails with a TLS error.
func TestEnforcedTLSRejectsHTTP(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/x.pem"
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(Config{APIURL: "http://127.0.0.1:1", EnforceTLS: true, RootCAPath: &path, ClientCert: &path, ClientKey: &path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetVersion(context.Background()); !IsTLSError(err) {
		t.Fatalf("error %v", err)
	}
}

// Against a real RMS (machine-a-tron's RMS mock): set
// NICO_GO_TEST_RMS_URL to its URL. The mock serves GetVersion, answers
// GetJobStatus for an unknown job with NOT_FOUND, reports a node that
// matches no simulated device as a per-node failure, and answers an RPC it
// does not serve with UNIMPLEMENTED (docs/development/machine-a-tron-rms-mock.md).
func TestLiveRmsMock(t *testing.T) {
	apiURL := os.Getenv("NICO_GO_TEST_RMS_URL")
	if apiURL == "" {
		t.Skip("NICO_GO_TEST_RMS_URL is not set")
	}
	client, err := NewClient(Config{APIURL: apiURL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx := context.Background()

	version, err := client.GetVersion(ctx)
	if err != nil {
		t.Fatalf("GetVersion: %v", err)
	}
	t.Logf("GetVersion: %q", version.Version)

	if _, err := client.GetJobStatus(ctx, &GetJobStatusRequest{JobID: "nico-go-rms-no-such-job", IncludeChildJobStates: true}); err == nil {
		t.Error("GetJobStatus of an unknown job: no error")
	} else if code, _ := CodeOf(err); code != codes.NotFound {
		t.Errorf("GetJobStatus of an unknown job: %v", err)
	} else {
		t.Logf("GetJobStatus unknown job: %v", err)
	}

	nodeType := NodeTypeSwitchGb200Nvidia
	node := NodeInfo{
		NodeID: "nico-go-rms-wire-check", RackID: "nico-go-rms-no-such-rack", Type: &nodeType,
		BmcEndpoint: &Endpoint{
			Interface:   &NetworkInterface{IPAddress: "192.0.2.1", MacAddress: "02:00:00:ff:ff:01"},
			Port:        443,
			Credentials: &Credentials{UserPass: &UsernamePassword{Username: "u", Password: "p"}},
		},
		NodeDescriptor: &NodeDescriptor{Attributes: map[string]string{"role": "switch", "vendor": "NVIDIA", "product_family": "gb200"}},
	}
	info, err := client.BatchGetNodeDeviceInfo(ctx, &BatchGetNodeDeviceInfoRequest{Nodes: &NodeSet{Nodes: []NodeInfo{node}}})
	if err != nil {
		t.Fatalf("BatchGetNodeDeviceInfo: %v", err)
	}
	t.Logf("BatchGetNodeDeviceInfo: %+v stats %+v", *info, info.Stats)
	if info.Status != ReturnCodeFailure || len(info.NodeDeviceDetails) != 0 {
		t.Errorf("a node that matches no device: %+v", *info)
	}

	password, err := client.UpdateSwitchSystemPassword(ctx, &UpdateSwitchSystemPasswordRequest{
		Nodes: &NodeSet{Nodes: []NodeInfo{node}}, Username: "admin", Password: "nico-go-rms-wire-check"})
	if err != nil {
		t.Fatalf("UpdateSwitchSystemPassword: %v", err)
	}
	if password.Response == nil {
		t.Fatal("UpdateSwitchSystemPassword: no response")
	}
	t.Logf("UpdateSwitchSystemPassword: %+v", *password.Response)
	if len(password.Response.NodeResults) != 1 || password.Response.NodeResults[0].NodeID != node.NodeID ||
		password.Response.NodeResults[0].Status != ReturnCodeFailure {
		t.Errorf("the mock did not echo the node as a per-node failure: %+v", *password.Response)
	}

	if _, err := client.BatchDisableSwitchMtls(ctx, &BatchDisableSwitchMtlsRequest{Nodes: &NodeSet{Nodes: []NodeInfo{node}}, Services: []int32{SwitchServiceNvueAPI}}); err == nil {
		t.Log("BatchDisableSwitchMtls is served")
	} else if code, _ := CodeOf(err); code != codes.Unimplemented {
		t.Errorf("BatchDisableSwitchMtls: %v", err)
	}

	// The mock admits a V2 fabric configuration for a node it does not
	// simulate and returns its job; the job is what fails.
	fabric, err := client.ConfigureScaleUpFabricManagerV2(ctx, &ConfigureScaleUpFabricManagerRequest{
		Nodes: &NodeSet{Nodes: []NodeInfo{node}}, Config: &ScaleUpFabricConfig{TopologyType: "gb200_nvl72r1_c2g4_topology"}})
	if err != nil {
		t.Fatalf("ConfigureScaleUpFabricManager (V2): %v", err)
	}
	if fabric.JobID == "" {
		t.Fatal("ConfigureScaleUpFabricManager (V2): no job id")
	}
	job, err := client.GetJobStatus(ctx, &GetJobStatusRequest{JobID: fabric.JobID, IncludeChildJobStates: true})
	if err != nil {
		t.Fatalf("GetJobStatus of the fabric job: %v", err)
	}
	if len(job.JobStates) == 0 || job.JobStates[0].JobID != fabric.JobID {
		t.Fatalf("GetJobStatus of the fabric job: %+v", job.JobStates)
	}
	t.Logf("fabric job: %+v", job.JobStates)
}
