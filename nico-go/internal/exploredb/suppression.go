package exploredb

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file ports crates/api-db/src/bmc_suppression.rs: per-subsystem
// suppression requests for BMC MAC addresses.

// BmcSuppressionSubsystem is a subsystem that may suppress handling of a BMC
// MAC address; the value is the text stored in `bmc_suppressions.subsystem`.
type BmcSuppressionSubsystem string

const (
	SubsystemSiteExplorer BmcSuppressionSubsystem = "site_explorer"
	SubsystemDhcp         BmcSuppressionSubsystem = "dhcp"
)

// BmcSuppressionSource is the code path that owns a suppression row; the
// value is the text stored in `bmc_suppressions.source`.
type BmcSuppressionSource string

const (
	SourceDecommissioning       BmcSuppressionSource = "decommissioning"
	SourceBmcCredentialRotation BmcSuppressionSource = "bmc_credential_rotation"
	SourceFactoryResetBmc       BmcSuppressionSource = "factory_reset_bmc"
	SourceDpfProvisioning       BmcSuppressionSource = "dpf_provisioning"
)

// allocationTypeStatic is `AllocationType::Static` as stored.
const allocationTypeStatic = "static"

// BmcSuppression is an active suppression request for one BMC MAC address,
// subsystem and source.
type BmcSuppression struct {
	BmcMacAddress  nettype.MAC
	Subsystem      BmcSuppressionSubsystem
	Source         BmcSuppressionSource
	Reason         string
	RequestedAt    time.Time
	AcknowledgedAt *time.Time
}

// NewBmcSuppression is a new suppression request.
type NewBmcSuppression struct {
	BmcMacAddress nettype.MAC
	Subsystem     BmcSuppressionSubsystem
	Source        BmcSuppressionSource
	Reason        string
}

// bmcSuppressionColumns is `BmcSuppression::db_table_columns()`.
const bmcSuppressionColumns = "bmc_mac_address, subsystem, source, reason, requested_at, acknowledged_at"

type rowScanner interface{ Scan(dest ...any) error }

func scanSuppression(row rowScanner) (BmcSuppression, error) {
	var (
		s            BmcSuppression
		mac          string
		acknowledged sql.NullTime
	)
	if err := row.Scan(&mac, &s.Subsystem, &s.Source, &s.Reason, &s.RequestedAt, &acknowledged); err != nil {
		return s, err
	}
	parsed, err := nettype.ParseMAC(mac)
	if err != nil {
		return s, err
	}
	s.BmcMacAddress = parsed
	s.RequestedAt = s.RequestedAt.UTC()
	if acknowledged.Valid {
		t := acknowledged.Time.UTC()
		s.AcknowledgedAt = &t
	}
	return s, nil
}

func querySuppressions(ctx context.Context, q Querier, query string, args ...any) ([]BmcSuppression, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := []BmcSuppression{}
	for rows.Next() {
		s, err := scanSuppression(rows)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

func hwList(macs []nettype.MAC) []net.HardwareAddr {
	out := make([]net.HardwareAddr, len(macs))
	for i, m := range macs {
		out[i] = m.HW()
	}
	return out
}

func scanMACs(ctx context.Context, q Querier, query string, args ...any) ([]nettype.MAC, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := []nettype.MAC{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, queryErr(query, err)
		}
		mac, err := nettype.ParseMAC(s)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, mac)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// SuppressionUpsert is `upsert`: inserts or updates a suppression request
// for this source, preserving the original request and acknowledgement
// timestamps.
func SuppressionUpsert(ctx context.Context, q Querier, input *NewBmcSuppression) (BmcSuppression, error) {
	query := `INSERT INTO bmc_suppressions (
        bmc_mac_address,
        subsystem,
        source,
        reason
    ) VALUES ($1, $2, $3, $4)
    ON CONFLICT (bmc_mac_address, subsystem, source) DO UPDATE SET
        reason = EXCLUDED.reason
    RETURNING ` + bmcSuppressionColumns
	s, err := scanSuppression(q.QueryRowContext(ctx, query,
		input.BmcMacAddress.HW(), string(input.Subsystem), string(input.Source), input.Reason))
	if err != nil {
		return s, queryErr(query, err)
	}
	return s, nil
}

// SuppressionFindMany is `find_many`.
func SuppressionFindMany(ctx context.Context, q Querier, bmcMacAddresses []nettype.MAC, subsystem BmcSuppressionSubsystem, source BmcSuppressionSource) ([]BmcSuppression, error) {
	query := `SELECT ` + bmcSuppressionColumns + `
    FROM bmc_suppressions
    WHERE bmc_mac_address = ANY($1) AND subsystem = $2 AND source = $3
    ORDER BY bmc_mac_address`
	return querySuppressions(ctx, q, query, hwList(bmcMacAddresses), string(subsystem), string(source))
}

// SuppressionFindForBmc is `find_for_bmc`: all suppression sources for a BMC
// in the subsystem.
func SuppressionFindForBmc(ctx context.Context, q Querier, bmcMacAddress nettype.MAC, subsystem BmcSuppressionSubsystem) ([]BmcSuppressionSource, error) {
	query := "SELECT source FROM bmc_suppressions WHERE bmc_mac_address = $1 AND subsystem = $2"
	rows, err := q.QueryContext(ctx, query, bmcMacAddress.HW(), string(subsystem))
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := []BmcSuppressionSource{}
	for rows.Next() {
		var s BmcSuppressionSource
		if err := rows.Scan(&s); err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// SuppressionDpfSuppressedIPs is `dpf_suppressed_ips`: endpoint IPs paused
// by DPF provisioning.
func SuppressionDpfSuppressedIPs(ctx context.Context, q Querier) ([]netip.Addr, error) {
	query := `SELECT DISTINCT mia.address FROM bmc_suppressions s
        JOIN machine_interfaces mi ON mi.mac_address = s.bmc_mac_address
        JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
        WHERE s.subsystem = $1 AND s.source = $2`
	return scanIPs(ctx, q, query, query, string(SubsystemSiteExplorer), string(SourceDpfProvisioning))
}

// SuppressionFind is `find`: the active request for this source, or nil.
func SuppressionFind(ctx context.Context, q Querier, bmcMacAddress nettype.MAC, subsystem BmcSuppressionSubsystem, source BmcSuppressionSource) (*BmcSuppression, error) {
	query := `SELECT ` + bmcSuppressionColumns + `
    FROM bmc_suppressions
    WHERE bmc_mac_address = $1 AND subsystem = $2 AND source = $3`
	s, err := scanSuppression(q.QueryRowContext(ctx, query, bmcMacAddress.HW(), string(subsystem), string(source)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, queryErr(query, err)
	}
	return &s, nil
}

// SuppressionIsDhcpAcknowledgementPending is
// `is_dhcp_acknowledgement_pending`.
func SuppressionIsDhcpAcknowledgementPending(ctx context.Context, q Querier, macAddress nettype.MAC) (bool, error) {
	query := `
        SELECT NOT EXISTS (
            SELECT 1 FROM bmc_suppressions
            WHERE bmc_mac_address = $1 AND subsystem = $2 AND source = $3
                AND acknowledged_at IS NOT NULL
        ) AND NOT COALESCE((
            SELECT bool_and(EXISTS (
                SELECT 1 FROM machine_interface_addresses address
                WHERE address.interface_id = interface.id AND address.allocation_type = $4
            ) AND NOT EXISTS (
                SELECT 1 FROM machine_interface_addresses address
                JOIN network_prefixes prefix ON address.address <<= prefix.prefix
                WHERE address.interface_id = interface.id
            ))
            FROM machine_interfaces interface
            WHERE interface.mac_address = $1
        ), false)`
	var pending bool
	if err := q.QueryRowContext(ctx, query, macAddress.HW(), string(SubsystemDhcp), string(SourceDecommissioning), allocationTypeStatic).Scan(&pending); err != nil {
		return false, queryErr(query, err)
	}
	return pending, nil
}

// SuppressionFindAllBySubsystem is `find_all_by_subsystem`.
func SuppressionFindAllBySubsystem(ctx context.Context, q Querier, subsystem BmcSuppressionSubsystem) ([]BmcSuppression, error) {
	query := `SELECT ` + bmcSuppressionColumns + `
    FROM bmc_suppressions
    WHERE subsystem = $1
    ORDER BY bmc_mac_address, source`
	return querySuppressions(ctx, q, query, string(subsystem))
}

// SuppressionAcknowledgeUnacknowledged is `acknowledge_unacknowledged`:
// acknowledges pending requests of every source for the MACs and returns the
// MACs that had at least one unacknowledged row.
func SuppressionAcknowledgeUnacknowledged(ctx context.Context, q Querier, bmcMacAddresses []nettype.MAC, subsystem BmcSuppressionSubsystem) ([]nettype.MAC, error) {
	query := `WITH updated AS (
        UPDATE bmc_suppressions
        SET acknowledged_at = statement_timestamp()
        WHERE bmc_mac_address = ANY($1)
            AND subsystem = $2
            AND acknowledged_at IS NULL
        RETURNING bmc_mac_address
    )
    SELECT DISTINCT bmc_mac_address FROM updated
    ORDER BY bmc_mac_address`
	return scanMACs(ctx, q, query, hwList(bmcMacAddresses), string(subsystem))
}

// SuppressionIsSuppressed is `is_suppressed`: whether any source suppresses
// the BMC MAC for the subsystem.
func SuppressionIsSuppressed(ctx context.Context, q Querier, bmcMacAddress nettype.MAC, subsystem BmcSuppressionSubsystem) (bool, error) {
	query := `SELECT EXISTS(
        SELECT 1
        FROM bmc_suppressions
        WHERE bmc_mac_address = $1 AND subsystem = $2
    )`
	var ok bool
	if err := q.QueryRowContext(ctx, query, bmcMacAddress.HW(), string(subsystem)).Scan(&ok); err != nil {
		return false, queryErr(query, err)
	}
	return ok, nil
}

// SuppressionAcknowledge is `acknowledge`: true when at least one row exists.
func SuppressionAcknowledge(ctx context.Context, q Querier, bmcMacAddress nettype.MAC, subsystem BmcSuppressionSubsystem) (bool, error) {
	query := `UPDATE bmc_suppressions SET
        acknowledged_at = COALESCE(acknowledged_at, statement_timestamp())
    WHERE bmc_mac_address = $1 AND subsystem = $2`
	n, err := execAffected(ctx, q, query, bmcMacAddress.HW(), string(subsystem))
	return n > 0, err
}

// SuppressionDelete is `delete`: true when a row was removed.
func SuppressionDelete(ctx context.Context, q Querier, bmcMacAddress nettype.MAC, subsystem BmcSuppressionSubsystem, source BmcSuppressionSource) (bool, error) {
	query := `DELETE FROM bmc_suppressions
        WHERE bmc_mac_address = $1 AND subsystem = $2 AND source = $3`
	n, err := execAffected(ctx, q, query, bmcMacAddress.HW(), string(subsystem), string(source))
	return n > 0, err
}

// SuppressionDeleteMany is `delete_many`: the number of rows removed.
func SuppressionDeleteMany(ctx context.Context, q Querier, bmcMacAddresses []nettype.MAC, subsystem BmcSuppressionSubsystem) (uint64, error) {
	query := `DELETE FROM bmc_suppressions
        WHERE bmc_mac_address = ANY($1) AND subsystem = $2`
	n, err := execAffected(ctx, q, query, hwList(bmcMacAddresses), string(subsystem))
	return uint64(n), err
}

// SuppressionDeleteManyForSource is `delete_many_for_source`.
func SuppressionDeleteManyForSource(ctx context.Context, q Querier, bmcMacAddresses []nettype.MAC, subsystem BmcSuppressionSubsystem, source BmcSuppressionSource) (uint64, error) {
	query := `DELETE FROM bmc_suppressions
        WHERE bmc_mac_address = ANY($1) AND subsystem = $2 AND source = $3`
	n, err := execAffected(ctx, q, query, hwList(bmcMacAddresses), string(subsystem), string(source))
	return uint64(n), err
}

// FindAllIngestedBmcIPs is `machine_topology::find_all_ingested_bmc_ips`:
// the BMC addresses of interfaces already attached to a machine.
func FindAllIngestedBmcIPs(ctx context.Context, q Querier) (map[netip.Addr]struct{}, error) {
	query := `
        SELECT mia.address
        FROM machine_interfaces mi
        JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
        WHERE mi.interface_type = 'Bmc'
            AND mi.machine_id IS NOT NULL
    `
	ips, err := scanIPs(ctx, q, query, query)
	if err != nil {
		return nil, err
	}
	out := make(map[netip.Addr]struct{}, len(ips))
	for _, ip := range ips {
		out[ip] = struct{}{}
	}
	return out, nil
}
