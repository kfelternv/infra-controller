package core

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/resourcepool"
)

// routeServerSourceConfigFile is RouteServerSourceType::ConfigFile
// (crates/api-model/src/route_server.rs), Postgres enum
// `route_server_source_type`.
const routeServerSourceConfigFile = "config_file"

// routeServersBindLimit is BIND_LIMIT (crates/api-db/src/lib.rs).
const routeServersBindLimit = 32768

// ReplaceConfigRouteServers is the route server step of Core's startup
// (crates/api-core/src/setup.rs:525): db::route_servers::replace
// (crates/api-db/src/route_servers.rs:28) with
// RouteServerSourceType::ConfigFile. The configured `route_servers` always
// replace the stored config-file ones; `enable_route_servers` only decides
// whether they are used. Core runs it in the transaction that reconciles the
// pools; here it is its own transaction, run right after that one.
//
// Binds: the address is bound as text and cast `::inet`, the source type is
// bound as text and cast `::route_server_source_type` (sqlx binds both with
// their Postgres types).
func (s *Server) ReplaceConfigRouteServers(ctx context.Context, addresses []netip.Addr) error {
	// len * 2 since we're going to be binding address + source_type
	// for each address when we do an insert below.
	if len(addresses)*2 > routeServersBindLimit {
		return fmt.Errorf("super::replace: %d addresses exceeds bind limit (%d)", len(addresses), routeServersBindLimit)
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// Delete all existing entries for this source type
		if _, err := tx.ExecContext(ctx, `DELETE FROM route_servers WHERE source_type = $1::route_server_source_type`, routeServerSourceConfigFile); err != nil {
			return internalf("Database Error: %v file=route_servers.rs query=super::replace delete.", err)
		}
		// Insert all new entries (if any)
		if len(addresses) == 0 {
			return nil
		}
		// sqlx::QueryBuilder::push_values.
		var query strings.Builder
		query.WriteString(`INSERT INTO route_servers (address, source_type) VALUES `)
		args := make([]any, 0, len(addresses)*2)
		for i, address := range addresses {
			if i > 0 {
				query.WriteString(", ")
			}
			fmt.Fprintf(&query, "($%d::inet, $%d::route_server_source_type)", 2*i+1, 2*i+2)
			args = append(args, address.String(), routeServerSourceConfigFile)
		}
		if _, err := tx.ExecContext(ctx, query.String(), args...); err != nil {
			return internalf("Database Error: %v file=route_servers.rs query=super::replace insert.", err)
		}
		return nil
	})
}

// commonMandatoryPools are the pools create_common_pools requires: LOOPBACK_IP,
// VLANID, VNI and VPC_VNI (crates/api-model/src/resource_pool/common.rs).
var commonMandatoryPools = []string{"lo-ip", "vlan-id", "vni", "vpc-vni"}

// CheckCommonPools is the readiness check of
// db::resource_pool::create_common_pools
// (crates/api-db/src/resource_pool.rs:1699), which setup.rs (:620) runs once
// the pools are reconciled: every mandatory pool must have a free value. All
// bindings are Integrated here (DefineResourcePools rejects gRPC bindings), so
// the remote-pool arm cannot be reached.
func (s *Server) CheckCommonPools(ctx context.Context) error {
	return s.checkPoolsHaveFreeValues(ctx, commonMandatoryPools)
}

func (s *Server) checkPoolsHaveFreeValues(ctx context.Context, names []string) error {
	for _, name := range names {
		stats, err := resourcepool.Stats(ctx, s.db, name)
		if err != nil {
			return err
		}
		if stats.Free == 0 {
			return fmt.Errorf("resource pool '%s' missing or full. edit config file and restart", name)
		}
	}
	return nil
}
