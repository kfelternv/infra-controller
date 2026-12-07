package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// FindInstanceIds and FindInstancesByIds:
// crates/api-core/src/handlers/instance.rs find_ids and find_by_ids, with the
// queries of crates/api-db/src/instance.rs and managed_host.rs.

// infFindIDsSQL opens db::instance::find_ids (instance.rs:72).
const infFindIDsSQL = "SELECT id FROM instances WHERE TRUE "

// infHostNetworkConfigRows is push_host_network_config_rows (instance.rs:117).
const infHostNetworkConfigRows = `jsonb_array_elements(jsonb_build_array(
            instances.network_config,
            instances.update_network_config_request->'old_config',
            instances.update_network_config_request->'new_config'
        )) AS configs(config)`

// infSQL holds the SQL literals push_search_filter, push_vpc_search_filter
// and push_network_config_vpc_reference_exists push, in the order they first
// appear (TestInfSQLMatchesCore compares each with Core's source).
var infSQL = []string{
	` AND EXISTS (
                        SELECT 1
                        FROM jsonb_each_text(labels) AS kv
                        WHERE kv.value = `,
	")",
	" AND labels ->> ",
	" IS NOT NULL",
	" = ",
	" AND tenant_org = ",
	" AND instance_type_id = ",
	` AND (
            EXISTS (
                SELECT 1
                FROM instance_addresses
                WHERE instance_addresses.instance_id = instances.id
                  AND instance_addresses.vpc_id = `,
	`
            )
            OR `,
	`EXISTS (
            SELECT 1
            FROM (SELECT `,
	`::uuid AS vpc_id) AS target
            WHERE EXISTS (
                SELECT 1
                FROM `,
	`
                WHERE EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(
                        COALESCE(configs.config->'interfaces', '[]'::jsonb)
                    ) AS interfaces(interface)
                    WHERE (interfaces.interface->>'vpc_id')::uuid = target.vpc_id
                    OR EXISTS (
                        SELECT 1
                        FROM network_segments
                        WHERE id = (interfaces.interface->>'network_segment_id')::uuid
                          AND vpc_id = target.vpc_id
                    )
                )
                OR (configs.config #>> '{auto_config,vpc_id}')::uuid = target.vpc_id
            )
            OR EXISTS (
                SELECT 1
                FROM jsonb_array_elements(
                    COALESCE(instances.network_config->'service_interfaces', '[]'::jsonb)
                ) AS service_interfaces(service_interface)
                WHERE (service_interfaces.service_interface->>'vpc_id')::uuid = target.vpc_id
                OR EXISTS (
                    SELECT 1
                    FROM network_segments
                    WHERE id =
                        (service_interfaces.service_interface->>'network_segment_id')::uuid
                      AND vpc_id = target.vpc_id
                )
            )
        )`,
}

// infPushSearchFilter is push_search_filter (api-db instance.rs:253) on a
// query that ends in "WHERE TRUE ".
func infPushSearchFilter(qb *findQuery, req *pb.InstanceSearchFilter) error {
	if label := req.GetLabel(); label != nil {
		switch {
		case label.Key == "" && label.Value != nil:
			qb.push(infSQL[0])
			qb.pushBind(*label.Value)
			qb.push(infSQL[1])
		case label.Key == "":
			return invalidArg("finding instances based on label needs either key or a value.")
		case label.Value == nil:
			qb.push(infSQL[2])
			qb.pushBind(label.Key)
			qb.push(infSQL[3])
		default:
			qb.push(infSQL[2])
			qb.pushBind(label.Key)
			qb.push(infSQL[4])
			qb.pushBind(*label.Value)
		}
	}
	if req.TenantOrgId != nil {
		qb.push(infSQL[5])
		qb.pushBind(*req.TenantOrgId)
	}
	if req.InstanceTypeId != nil {
		qb.push(infSQL[6])
		qb.pushBind(*req.InstanceTypeId)
	}
	if req.VpcId != nil {
		// VpcId::from_str(..).map_err(DatabaseError::from):
		// DatabaseError::UuidConversionError. The uuid crate's own error text
		// after the prefix is not reproduced.
		vpcID, ok := parseUUID(*req.VpcId)
		if !ok {
			return invalidArg("uuid type conversion error: invalid UUID %q", *req.VpcId)
		}
		// push_vpc_search_filter (:231)
		qb.push(infSQL[7])
		qb.pushBind(vpcID)
		qb.push(infSQL[8])
		// push_network_config_vpc_reference_exists (:172)
		qb.push(infSQL[9])
		qb.pushBind(vpcID)
		qb.push(infSQL[10])
		qb.push(infHostNetworkConfigRows)
		qb.push(infSQL[11])
		qb.push(infSQL[1])
	}
	return nil
}

// FindInstanceIds is handlers::instance::find_ids (instance.rs:1146) with
// db::instance::find_ids (api-db instance.rs:72).
func (s *Server) FindInstanceIds(ctx context.Context, req *pb.InstanceSearchFilter) (*pb.InstanceIdList, error) {
	qb := &findQuery{}
	qb.push(infFindIDsSQL)
	if err := infPushSearchFilter(qb, req); err != nil {
		return nil, err
	}
	ids, err := scanStrings(s.db.QueryContext(ctx, qb.sql.String(), qb.args...))
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.InstanceIdList{}
	for _, id := range ids {
		out.InstanceIds = append(out.InstanceIds, &pb.InstanceId{Value: id})
	}
	return out, nil
}

// FindInstancesByIds is handlers::instance::find_by_ids (instance.rs:1159)
// with db::managed_host::load_by_instance_ids (api-db managed_host.rs:327)
// and `RpcTryFrom<ManagedHostStateSnapshot> for Option<rpc::Instance>`
// (crates/rpc/src/model/machine/mod.rs:96).
//
// Core rejects an unparsable instance id while it decodes the request
// ("invalid UUID: {value}"); here it is InvalidArgument with that text.
//
// The conversion is partial, see infSnapshotToInstance.
func (s *Server) FindInstancesByIds(ctx context.Context, req *pb.InstancesByIdsRequest) (*pb.InstanceList, error) {
	ids := make([]string, 0, len(req.GetInstanceIds()))
	for _, id := range req.GetInstanceIds() {
		parsed, ok := parseUUID(id.GetValue())
		if !ok {
			return nil, invalidArg("invalid UUID: %s", id.GetValue())
		}
		ids = append(ids, parsed)
	}
	if err := s.checkFindByIDs(len(ids)); err != nil {
		return nil, err
	}

	// LoadSnapshotOptions::default(): no history, with instance data.
	snapshots, err := machinedb.LoadByInstanceIDs(ctx, s.db, ids, machinedb.LoadSnapshotOptions{IncludeInstanceData: true})
	if err != nil {
		return nil, dbErr(err)
	}
	out := &pb.InstanceList{}
	for _, snapshot := range snapshots {
		instance, err := infSnapshotToInstance(snapshot)
		if err != nil {
			return nil, err
		}
		out.Instances = append(out.Instances, instance)
	}
	return out, nil
}

// infInstanceRow is the part of InstanceSnapshotPgJson
// (crates/api-model/src/instance/snapshot.rs:199), the `row_to_json(i.*)`
// form of an instances row, that the ported conversion reads.
type infInstanceRow struct {
	ID                             string            `json:"id"`
	MachineID                      string            `json:"machine_id"`
	Name                           string            `json:"name"`
	Description                    string            `json:"description"`
	Labels                         map[string]string `json:"labels"`
	NetworkConfigVersion           string            `json:"network_config_version"`
	IbConfigVersion                string            `json:"ib_config_version"`
	NvlinkConfigVersion            string            `json:"nvlink_config_version"`
	ConfigVersion                  string            `json:"config_version"`
	ExtensionServicesConfigVersion string            `json:"extension_services_config_version"`
	TenantOrg                      *string           `json:"tenant_org"`
	KeysetIDs                      []string          `json:"keyset_ids"`
	Hostname                       *string           `json:"hostname"`
	InstanceTypeID                 *string           `json:"instance_type_id"`
	Deleted                        *string           `json:"deleted"`
}

// infVersionString is `value.parse::<ConfigVersion>()` followed by
// `version_string()`.
func infVersionString(column, value string) (string, error) {
	v, err := configversion.Parse(value)
	if err != nil {
		return "", fmt.Errorf("instances.%s: %w", column, err)
	}
	return v.VersionString(), nil
}

// infSnapshotToInstance is snapshot_to_instance (handlers/instance.rs:2570)
// with `RpcTryFrom<ManagedHostStateSnapshot> for Option<rpc::Instance>`
// (crates/rpc/src/model/machine/mod.rs:96).
//
// Ported: id, machine_id, metadata, instance_type_id, tpm_ek_certificate, the
// five version strings, config.tenant, and status.tenant for an instance
// whose deletion was requested (always Terminating).
//
// Not ported, left unset:
//   - config.os, config.network, config.infiniband,
//     config.network_security_group_id, config.dpu_extension_services,
//     config.nvlink, config.spxconfig and config.power_profile
//     (`TryFrom<InstanceConfig> for rpc::InstanceConfig` and the operating
//     system lookup of the instance loader);
//   - status for an instance that is not being deleted, and status.network,
//     .infiniband, .dpu_extension_services, .nvlink, .spx_status,
//     .configs_synced and .update for every instance: they come from
//     instance_status_from_config_and_observation
//     (crates/rpc/src/model/instance/status.rs), whose tenant state needs the
//     network, InfiniBand, extension service, NVLink and SPX sync derivations.
//
// Core also fails the row on validate_extension_service_identities and on a
// DPU device mapping error; neither check is ported.
func infSnapshotToInstance(snapshot *machinemodel.ManagedHostStateSnapshot) (*pb.Instance, error) {
	machineID := snapshot.HostSnapshot.ID.String()
	if snapshot.Instance == nil {
		return nil, internalf("snapshot for machine %s does not contain an instance", machineID)
	}
	var row infInstanceRow
	if err := json.Unmarshal(snapshot.Instance, &row); err != nil {
		return nil, dbErr(err)
	}

	// machine_id: MachineId -> HostMachineId at decode, then
	// StableHostMachineId::try_from.
	hostID, err := machinemodel.ParseMachineID(row.MachineID)
	if err != nil {
		return nil, dbErr(err)
	}
	if !hostID.MachineType().IsHost() {
		return nil, internalf("failed to convert managed-host snapshot for machine %s to an instance response: machine_id", machineID)
	}

	out := &pb.Instance{
		Id:             &pb.InstanceId{Value: row.ID},
		MachineId:      &pb.MachineId{Id: hostID.String()},
		InstanceTypeId: row.InstanceTypeID,
	}
	for _, v := range []struct {
		column, value string
		dst           *string
	}{
		{"config_version", row.ConfigVersion, &out.ConfigVersion},
		{"network_config_version", row.NetworkConfigVersion, &out.NetworkConfigVersion},
		{"ib_config_version", row.IbConfigVersion, &out.IbConfigVersion},
		{"extension_services_config_version", row.ExtensionServicesConfigVersion, &out.DpuExtensionServiceVersion},
		{"nvlink_config_version", row.NvlinkConfigVersion, &out.NvlinkConfigVersion},
	} {
		if *v.dst, err = infVersionString(v.column, v.value); err != nil {
			return nil, dbErr(err)
		}
	}

	labels, err := json.Marshal(row.Labels)
	if err != nil {
		return nil, dbErr(err)
	}
	if out.Metadata, err = metadataToProto(row.Name, row.Description, string(labels)); err != nil {
		return nil, dbErr(err)
	}

	// TenantOrganizationId::try_from(value.tenant_org.unwrap_or_default())
	tenantOrg := ""
	if row.TenantOrg != nil {
		tenantOrg = *row.TenantOrg
	}
	out.Config = &pb.InstanceConfig{Tenant: &pb.TenantConfig{
		TenantOrganizationId: tenantOrg,
		TenantKeysetIds:      row.KeysetIDs,
		Hostname:             row.Hostname,
	}}

	if row.Deleted != nil {
		// delete_requested: the tenant state is Terminating whatever the
		// other derivations say (status.rs).
		out.Status = &pb.InstanceStatus{Tenant: &pb.InstanceTenantStatus{State: pb.TenantState_TERMINATING}}
	}

	// hardware_info.tpm_ek_certificate, base64.
	if raw := snapshot.HostSnapshot.HardwareInfo; len(raw) > 0 && string(raw) != "null" {
		var info explorermodel.HardwareInfo
		if err := json.Unmarshal(raw, &info); err != nil {
			return nil, dbErr(err)
		}
		if info.TpmEkCertificate != nil {
			cert := base64.StdEncoding.EncodeToString(info.TpmEkCertificate)
			out.TpmEkCertificate = &cert
		}
	}
	return out, nil
}
