package core

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindInstanceIds and FindInstancesByIds tests. Instances are inserted with
// SQL (instance allocation is not ported) on hosts created through
// machinedb.Create; every test uses its own tenant org.

func infTestInstance(t *testing.T, s *Server, machine machinemodel.MachineID, tenant, columns, values string, args ...any) string {
	t.Helper()
	id := newUUID()
	args = append([]any{id, machine.String(), tenant}, args...)
	scoutTestExec(t, s, `INSERT INTO instances (id, machine_id, tenant_org`+columns+`) VALUES ($1::uuid, $2, $3`+values+`)`, args...)
	return id
}

func infTestIDs(list *pb.InstanceIdList) []string {
	var out []string
	for _, id := range list.GetInstanceIds() {
		out = append(out, id.GetValue())
	}
	return out
}

func TestFindInstanceIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	tenant := "inf-" + swpsTestTag()
	other := "inf-other-" + swpsTestTag()
	hostA := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})
	hostB := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})
	hostC := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})

	vpcID := newUUID()
	scoutTestExec(t, s, `INSERT INTO instance_types (id, name) VALUES ($1, $1)`, "type-"+tenant)
	a := infTestInstance(t, s, hostA, tenant, `, labels, instance_type_id`, `, $4::jsonb, $5`, `{"env":"prod","team":"x"}`, "type-"+tenant)
	b := infTestInstance(t, s, hostB, tenant, `, labels, network_config`, `, $4::jsonb, $5::jsonb`, `{"env":"dev"}`,
		`{"interfaces":[{"vpc_id":"`+vpcID+`"}]}`)
	c := infTestInstance(t, s, hostC, other, "", "")

	find := func(f *pb.InstanceSearchFilter) []string {
		t.Helper()
		list, err := s.FindInstanceIds(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return infTestIDs(list)
	}

	// The probe's call: no filter returns every instance.
	all := strings.Join(find(&pb.InstanceSearchFilter{}), ",")
	for _, id := range []string{a, b, c} {
		if !strings.Contains(all, id) {
			t.Fatalf("unfiltered ids %s lack %s", all, id)
		}
	}
	swpsTestWantIDs(t, "tenant", find(&pb.InstanceSearchFilter{TenantOrgId: &tenant}), a, b)
	swpsTestWantIDs(t, "tenant+label key", find(&pb.InstanceSearchFilter{TenantOrgId: &tenant, Label: &pb.Label{Key: "team"}}), a)
	swpsTestWantIDs(t, "tenant+label key+value", find(&pb.InstanceSearchFilter{TenantOrgId: &tenant, Label: &pb.Label{Key: "env", Value: ptr("dev")}}), b)
	swpsTestWantIDs(t, "tenant+label value", find(&pb.InstanceSearchFilter{TenantOrgId: &tenant, Label: &pb.Label{Value: ptr("prod")}}), a)
	swpsTestWantIDs(t, "instance type", find(&pb.InstanceSearchFilter{InstanceTypeId: ptr("type-" + tenant)}), a)
	swpsTestWantIDs(t, "vpc", find(&pb.InstanceSearchFilter{VpcId: &vpcID}), b)
	swpsTestWantIDs(t, "unknown vpc", find(&pb.InstanceSearchFilter{VpcId: ptr(newUUID())}))
	swpsTestWantIDs(t, "unknown tenant", find(&pb.InstanceSearchFilter{TenantOrgId: ptr("inf-nobody-" + tenant)}))

	_, err := s.FindInstanceIds(ctx, &pb.InstanceSearchFilter{Label: &pb.Label{}})
	wantStatus(t, err, codes.InvalidArgument, "finding instances based on label needs either key or a value.")
	_, err = s.FindInstanceIds(ctx, &pb.InstanceSearchFilter{VpcId: ptr("nope")})
	wantStatus(t, err, codes.InvalidArgument, `uuid type conversion error: invalid UUID "nope"`)
}

func TestFindInstancesByIds(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	find := func(ids ...string) (*pb.InstanceList, error) {
		req := &pb.InstancesByIdsRequest{}
		for _, id := range ids {
			req.InstanceIds = append(req.InstanceIds, &pb.InstanceId{Value: id})
		}
		return s.FindInstancesByIds(ctx, req)
	}

	_, err := find()
	wantStatus(t, err, codes.InvalidArgument, "at least one ID must be provided")
	many := make([]string, 101)
	for i := range many {
		many[i] = newUUID()
	}
	_, err = find(many...)
	wantStatus(t, err, codes.InvalidArgument, "no more than 100 IDs can be accepted")
	_, err = find("not-a-uuid")
	wantStatus(t, err, codes.InvalidArgument, "invalid UUID: not-a-uuid")

	// No such instance: Core's query runs and returns nothing.
	list, err := find(newUUID(), newUUID())
	if err != nil || len(list.Instances) != 0 {
		t.Fatalf("unknown ids: %v, %v", list, err)
	}

	tenant := "inf-" + swpsTestTag()
	hostA := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})
	hostB := scoutTestMachine(t, s, machinemodel.MachineTypeHost, machinemodel.ManagedHostStateReady{})
	instanceType := "type-" + tenant
	scoutTestExec(t, s, `INSERT INTO instance_types (id, name) VALUES ($1, $1)`, instanceType)
	a := infTestInstance(t, s, hostA, tenant,
		`, name, description, labels, instance_type_id, hostname, keyset_ids, config_version, network_config_version, ib_config_version, extension_services_config_version, nvlink_config_version`,
		`, 'inst-a', 'first', '{"env":"prod","blank":""}'::jsonb, $4, 'host-a', '{ks1,ks2}'::text[], 'V4-T1700000000000001', 'V5-T1700000000000002', 'V6-T1700000000000003', 'V7-T1700000000000004', 'V8-T1700000000000005'`, instanceType)
	b := infTestInstance(t, s, hostB, tenant, `, deleted`, `, now()`)

	list, err = find(a, b, newUUID())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*pb.Instance{}
	for _, i := range list.Instances {
		byID[i.GetId().GetValue()] = i
	}
	if len(list.Instances) != 2 || byID[a] == nil || byID[b] == nil {
		t.Fatalf("instances = %v", list.Instances)
	}

	ia := byID[a]
	if ia.GetMachineId().GetId() != hostA.String() || ia.GetInstanceTypeId() != instanceType ||
		ia.ConfigVersion != "V4-T1700000000000001" || ia.NetworkConfigVersion != "V5-T1700000000000002" ||
		ia.IbConfigVersion != "V6-T1700000000000003" || ia.DpuExtensionServiceVersion != "V7-T1700000000000004" ||
		ia.NvlinkConfigVersion != "V8-T1700000000000005" || ia.TpmEkCertificate != nil {
		t.Fatalf("instance a = %v", ia)
	}
	md := ia.Metadata
	if md.GetName() != "inst-a" || md.GetDescription() != "first" || len(md.GetLabels()) != 2 ||
		md.Labels[0].Key != "blank" || md.Labels[0].Value != nil || md.Labels[1].Key != "env" || md.Labels[1].GetValue() != "prod" {
		t.Fatalf("metadata = %v", md)
	}
	tc := ia.Config.GetTenant()
	if tc.GetTenantOrganizationId() != tenant || tc.GetHostname() != "host-a" || strings.Join(tc.GetTenantKeysetIds(), ",") != "ks1,ks2" {
		t.Fatalf("tenant config = %v", tc)
	}
	// Not ported: the status of an instance that is not being deleted.
	if ia.Status != nil {
		t.Fatalf("status = %v, want unset", ia.Status)
	}

	ib := byID[b]
	if ib.GetMachineId().GetId() != hostB.String() || ib.InstanceTypeId != nil || ib.Metadata.GetName() != "" ||
		ib.Config.GetTenant().GetTenantOrganizationId() != tenant || ib.Config.GetTenant().Hostname != nil ||
		ib.ConfigVersion != "V1-T1666644937952268" || ib.NetworkConfigVersion != "V1-T1666644937952267" {
		t.Fatalf("instance b = %v", ib)
	}
	// A deletion request is always Terminating.
	if ib.Status.GetTenant() == nil || ib.Status.Tenant.State != pb.TenantState_TERMINATING || ib.Status.Tenant.StateDetails != "" {
		t.Fatalf("deleting status = %v", ib.Status)
	}
}

func TestInfSQLMatchesCore(t *testing.T) {
	const file = "api-db/src/instance.rs"
	for _, literal := range append([]string{infFindIDsSQL, infHostNetworkConfigRows}, infSQL...) {
		if literal == infHostNetworkConfigRows {
			continue
		}
		probeSQLWantInCore(t, file, "push_search_filter", literal)
	}
	probeSQLWantInCore(t, file, "push_host_network_config_rows", infHostNetworkConfigRows)
}
