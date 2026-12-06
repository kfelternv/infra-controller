package exploredb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// These tests run Core's SQL against Core's migrated schema on a real
// Postgres server (NICO_GO_TEST_DATABASE_URL). All tests share one database
// created for this run, so each uses its own addresses and MACs.

var (
	poolOnce sync.Once
	testPool *sql.DB
	poolErr  error
)

func newPool(t *testing.T) *sql.DB {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	poolOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			poolErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		name := "nico_go_exploredb_" + hex.EncodeToString(suffix[:])
		if _, poolErr = admin.ExecContext(ctx, "CREATE DATABASE "+name); poolErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			poolErr = err
			return
		}
		u.Path = "/" + name
		pool, err := db.Open(ctx, u.String(), 8)
		if err != nil {
			poolErr = err
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		if _, poolErr = db.Migrate(ctx, pool, dir); poolErr != nil {
			return
		}
		testPool = pool
	})
	if poolErr != nil {
		t.Fatal(poolErr)
	}
	return testPool
}

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func mac(t *testing.T, s string) nettype.MAC {
	t.Helper()
	m, err := nettype.ParseMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func one(t *testing.T, pool *sql.DB, address netip.Addr) explorermodel.ExploredEndpoint {
	t.Helper()
	rows, err := FindAllByIP(context.Background(), pool, address)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("%s: %d rows, want 1", address, len(rows))
	}
	return rows[0]
}

func bmcReport() *explorermodel.EndpointExplorationReport {
	return &explorermodel.EndpointExplorationReport{
		EndpointType:  explorermodel.EndpointTypeBmc,
		HardwareClass: explorermodel.Ptr("vendor/model"),
	}
}

// seedBmcInterface inserts a machine_interfaces row with one address for a
// BMC MAC. Only the columns the exploredb queries join on matter, so the
// segment (and optional machine) foreign keys are not materialized: the
// insert runs with replication-role triggers off.
func seedBmcInterface(t *testing.T, pool *sql.DB, m nettype.MAC, address netip.Addr, machineID *string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		t.Fatal(err)
	}
	association := "None"
	if machineID != nil {
		association = "Machine"
	}
	var id string
	if err := tx.QueryRowContext(ctx, `INSERT INTO machine_interfaces
            (machine_id, segment_id, mac_address, primary_interface, hostname, association_type, interface_type)
        VALUES ($1, gen_random_uuid(), $2, false, $3, $4, 'Bmc') RETURNING id`,
		machineID, m.HW(), "h"+hex.EncodeToString(m[:]), association).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO machine_interface_addresses (interface_id, address) VALUES ($1, $2)`, id, address); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestInsertAndTryUpdateCompareAndSwap(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	addr := ip("10.91.0.1")

	report := bmcReport()
	if err := Insert(ctx, pool, addr, report, true); err != nil {
		t.Fatal(err)
	}
	got := one(t, pool, addr)
	if got.ReportVersion.VersionNr() != 1 || got.PreingestionState.State != explorermodel.PreingestionInitial ||
		!got.PauseIngestionAndPoweron || got.ExplorationRequested || got.WaitingForExplorerRefresh {
		t.Fatalf("inserted row: %+v", got)
	}
	if got.Report.EndpointType != explorermodel.EndpointTypeBmc {
		t.Fatalf("report endpoint type %v", got.Report.EndpointType)
	}
	var class, digest sql.NullString
	if err := pool.QueryRow("SELECT hardware_class, attester_digest FROM explored_endpoints WHERE address = $1", addr).Scan(&class, &digest); err != nil {
		t.Fatal(err)
	}
	if class.String != "vendor/model" || digest.Valid {
		t.Fatalf("hardware_class=%v attester_digest=%v", class, digest)
	}

	// A second insert of the same address changes nothing.
	other := bmcReport()
	other.HardwareClass = explorermodel.Ptr("other")
	if err := Insert(ctx, pool, addr, other, false); err != nil {
		t.Fatal(err)
	}
	if again := one(t, pool, addr); again.ReportVersion != got.ReportVersion || !again.PauseIngestionAndPoweron {
		t.Fatalf("ON CONFLICT DO NOTHING changed the row: %+v", again)
	}

	// Mark the row as queued and waiting, then publish a report at the
	// current version: version advances, both flags clear.
	if _, err := pool.Exec("UPDATE explored_endpoints SET exploration_requested = true, waiting_for_explorer_refresh = true WHERE address = $1", addr); err != nil {
		t.Fatal(err)
	}
	next := bmcReport()
	next.Vendor = explorermodel.Ptr(explorermodel.BMCVendorDell)
	applied, err := TryUpdate(ctx, pool, addr, got.ReportVersion, next, false)
	if err != nil || !applied {
		t.Fatalf("TryUpdate at current version: applied=%v err=%v", applied, err)
	}
	updated := one(t, pool, addr)
	if updated.ReportVersion.VersionNr() != 2 || updated.ExplorationRequested || updated.WaitingForExplorerRefresh {
		t.Fatalf("after update: %+v", updated)
	}
	if updated.Report.Vendor == nil || *updated.Report.Vendor != explorermodel.BMCVendorDell {
		t.Fatalf("report not replaced: %+v", updated.Report.Vendor)
	}

	// The stale version loses and changes nothing.
	stale := bmcReport()
	applied, err = TryUpdate(ctx, pool, addr, got.ReportVersion, stale, true)
	if err != nil || applied {
		t.Fatalf("TryUpdate at stale version: applied=%v err=%v", applied, err)
	}
	if after := one(t, pool, addr); after.ReportVersion != updated.ReportVersion || after.Report.Vendor == nil {
		t.Fatalf("stale update changed the row: %+v", after)
	}

	// A missing endpoint is also not applied.
	applied, err = TryUpdate(ctx, pool, ip("10.91.0.250"), configversion.Initial(), stale, true)
	if err != nil || applied {
		t.Fatalf("TryUpdate on a missing row: applied=%v err=%v", applied, err)
	}
}

func TestTryUpdateLastExplorationErrorKeepsReport(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	addr := ip("10.91.0.2")
	report := bmcReport()
	report.Vendor = explorermodel.Ptr(explorermodel.BMCVendorDell)
	if err := Insert(ctx, pool, addr, report, false); err != nil {
		t.Fatal(err)
	}
	row := one(t, pool, addr)

	explorationErr := explorermodel.ErrConnectionTimeout("timed out", 2)
	applied, err := TryUpdateLastExplorationError(ctx, pool, addr, row.ReportVersion, explorationErr, 1500*time.Millisecond)
	if err != nil || !applied {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	got := one(t, pool, addr)
	if got.ReportVersion.VersionNr() != 2 || !got.WaitingForExplorerRefresh {
		t.Fatalf("row: %+v", got)
	}
	if got.Report.Vendor == nil || *got.Report.Vendor != explorermodel.BMCVendorDell {
		t.Fatal("the last successful report was replaced")
	}
	if e := got.Report.LastExplorationError; e == nil || e.Type != explorermodel.ErrTypeConnectionTimeout || e.ConsecutiveCount != 2 {
		t.Fatalf("LastExplorationError: %+v", e)
	}
	if l := got.Report.LastExplorationLatency; l == nil || l.Std() != 1500*time.Millisecond {
		t.Fatalf("LastExplorationLatency: %+v", l)
	}

	// Stale version: not applied.
	applied, err = TryUpdateLastExplorationError(ctx, pool, addr, row.ReportVersion, explorationErr, time.Second)
	if err != nil || applied {
		t.Fatalf("stale: applied=%v err=%v", applied, err)
	}

	// An endpoint with an error is not preingestion work; clearing the error
	// (in a transaction, it locks the row) makes it work again but parks it
	// for the explorer.
	work, err := FindPreingestNotWaitingNotError(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range work {
		if e.Address == addr {
			t.Fatal("an endpoint with LastExplorationError is listed as preingestion work")
		}
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ClearLastKnownError(ctx, tx, addr); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	cleared := one(t, pool, addr)
	if cleared.Report.LastExplorationError != nil || cleared.ReportVersion.VersionNr() != 3 || !cleared.WaitingForExplorerRefresh {
		t.Fatalf("after clear: %+v", cleared)
	}
}

func TestSuppressedEndpointKeepsExplorationRequest(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	addr := ip("10.91.0.3")
	m := mac(t, "02:91:00:00:00:03")
	seedBmcInterface(t, pool, m, addr, nil)
	if err := Insert(ctx, pool, addr, bmcReport(), false); err != nil {
		t.Fatal(err)
	}
	row := one(t, pool, addr)

	applied, err := ReExploreIfVersionMatches(ctx, pool, addr, row.ReportVersion.Increment())
	if err != nil || applied {
		t.Fatalf("re-explore at another version: applied=%v err=%v", applied, err)
	}
	applied, err = ReExploreIfVersionMatches(ctx, pool, addr, row.ReportVersion)
	if err != nil || !applied {
		t.Fatalf("re-explore: applied=%v err=%v", applied, err)
	}
	if got := one(t, pool, addr); !got.ExplorationRequested || got.ReportVersion != row.ReportVersion {
		t.Fatalf("after re-explore: %+v", got)
	}

	// While site explorer is suppressed for the BMC, a report write keeps
	// the queued request.
	created, err := SuppressionUpsert(ctx, pool, &NewBmcSuppression{m, SubsystemSiteExplorer, SourceBmcCredentialRotation, "rotating"})
	if err != nil {
		t.Fatal(err)
	}
	if created.AcknowledgedAt != nil || created.Reason != "rotating" || created.BmcMacAddress != m {
		t.Fatalf("upsert: %+v", created)
	}
	if applied, err := TryUpdate(ctx, pool, addr, row.ReportVersion, bmcReport(), false); err != nil || !applied {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	got := one(t, pool, addr)
	if !got.ExplorationRequested {
		t.Fatal("a suppressed endpoint lost its exploration request")
	}
	if applied, err := TryUpdateLastExplorationError(ctx, pool, addr, got.ReportVersion, explorermodel.ErrOther("x"), 0); err != nil || !applied {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	got = one(t, pool, addr)
	if !got.ExplorationRequested {
		t.Fatal("a suppressed endpoint lost its exploration request on an error write")
	}

	// Without the suppression the next write clears it.
	if removed, err := SuppressionDelete(ctx, pool, m, SubsystemSiteExplorer, SourceBmcCredentialRotation); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if applied, err := TryUpdate(ctx, pool, addr, got.ReportVersion, bmcReport(), false); err != nil || !applied {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	if got = one(t, pool, addr); got.ExplorationRequested {
		t.Fatal("exploration request survived an unsuppressed report write")
	}
}

func TestPreingestionStateSettersRoundTrip(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	addr := ip("10.91.0.4")
	if err := Insert(ctx, pool, addr, bmcReport(), false); err != nil {
		t.Fatal(err)
	}
	host := ip("10.91.9.9")
	dpuMac := mac(t, "02:91:00:00:09:09")
	setAt := time.Date(2026, 12, 6, 1, 2, 3, 456000000, time.UTC)
	delay := 90 * time.Second
	drain := explorermodel.PowerDrainPowercycle
	u32 := func(v uint32) *uint32 { return &v }

	cases := []struct {
		name  string
		set   func() error
		check func(s explorermodel.PreingestionState) bool
		// raw is the stored JSON text, when it is fully determined.
		raw string
	}{
		{"recheck", func() error { return SetPreingestionRecheckVersions(ctx, pool, addr) },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionRecheckVersions
			},
			`{"state": "recheckversions"}`},
		{"initial reset", func() error {
			return SetPreingestionInitialReset(ctx, pool, addr, explorermodel.InitialResetBMCWasReset)
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionInitialReset && s.InitialResetPhase == explorermodel.InitialResetBMCWasReset && time.Since(s.LastTime) < time.Minute
		}, ""},
		{"initial bmc reset start", func() error {
			return SetPreingestionInitialBmcReset(ctx, pool, addr, explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetStart, Attempts: 2})
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionInitialBMCReset && s.InitialBmcResetPhase == explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetStart, Attempts: 2}
		}, `{"phase": {"start": {"attempts": 2}}, "state": "initialbmcreset"}`},
		{"initial bmc reset wait", func() error {
			return SetPreingestionInitialBmcReset(ctx, pool, addr, explorermodel.InitialBmcResetPhase{Kind: explorermodel.InitialBmcResetWaitForExplorerRefresh})
		}, func(s explorermodel.PreingestionState) bool {
			return s.InitialBmcResetPhase.Kind == explorermodel.InitialBmcResetWaitForExplorerRefresh && s.ParksForExplorerRefresh()
		}, `{"phase": "waitforexplorerrefresh", "state": "initialbmcreset"}`},
		{"set ntp none", func() error { return SetPreingestionSetNtpServers(ctx, pool, addr, nil, 0) },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionSetNtpServers && s.SetAt == nil && s.Attempts == 0
			}, `{"state": "setntpservers", "set_at": null, "attempts": 0}`},
		{"set ntp at", func() error { return SetPreingestionSetNtpServers(ctx, pool, addr, &setAt, 3) },
			func(s explorermodel.PreingestionState) bool {
				return s.SetAt != nil && s.SetAt.Equal(setAt) && s.Attempts == 3
			},
			`{"state": "setntpservers", "set_at": "2026-12-06T01:02:03.456Z", "attempts": 3}`},
		{"time sync reset", func() error {
			return SetPreingestionTimeSyncReset(ctx, pool, addr, explorermodel.TimeSyncResetWaitHostBoot, 4)
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionTimeSyncReset && s.TimeSyncResetPhase == explorermodel.TimeSyncResetWaitHostBoot && s.Attempt == 4
		}, ""},
		{"firmware check refresh wait", func() error { return SetPreingestionFirmwareCheckRefreshWait(ctx, pool, addr) },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionFirmwareCheckRefreshWait && s.ParksForExplorerRefresh()
			}, `{"state": "firmwarecheckrefreshwait"}`},
		{"recheck after failure", func() error { return SetPreingestionRecheckVersionsReason(ctx, pool, addr, "why") },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionRecheckVersionsAfterFailure && s.Reason == "why"
			}, `{"state": "recheckversionsafterfailure", "reason": "why"}`},
		{"waittask", func() error {
			return SetPreingestionWaittask(ctx, pool, addr, "task-1", "1.2.3", explorermodel.FirmwareBmc, u32(2), 1)
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionUpgradeFirmwareWait && s.TaskID == "task-1" && s.FinalVersion == "1.2.3" &&
				s.UpgradeType == explorermodel.FirmwareBmc && *s.PowerDrainsNeeded == 2 && *s.FirmwareNumber == 1
		}, `{"state": "upgradefirmwarewait", "task_id": "task-1", "upgrade_type": "bmc", "final_version": "1.2.3", "firmware_number": 1, "power_drains_needed": 2}`},
		{"reset for new firmware", func() error {
			return SetPreingestionResetForNewFirmware(ctx, pool, addr, "1.2.3", explorermodel.FirmwareBmc, nil, &delay, &drain)
		}, func(s explorermodel.PreingestionState) bool {
			until := time.Now().Unix() + 90
			return s.State == explorermodel.PreingestionResetForNewFirmware && s.PowerDrainsNeeded == nil &&
				s.DelayUntil != nil && *s.DelayUntil <= until && *s.DelayUntil > until-30 &&
				*s.LastPowerDrainOperation == explorermodel.PowerDrainPowercycle
		}, ""},
		{"new reported wait", func() error {
			return SetPreingestionNewReportedWait(ctx, pool, addr, "1.2.3", explorermodel.FirmwareBmc)
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionNewFirmwareReportedWait && s.PreviousResetTime != nil && s.ParksForExplorerRefresh()
		}, ""},
		{"script running", func() error { return SetPreingestionScriptRunning(ctx, pool, addr) },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionScriptRunning
			},
			`{"state": "scriptrunning"}`},
		{"bfb recovery needed", func() error {
			return SetPreingestionBfbRecoveryNeeded(ctx, pool, addr, "r", host, true, &dpuMac)
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionBfbRecoveryNeeded && s.Reason == "r" && s.HostBmcIP == host && s.PreCopyPowercycle && *s.BfbTargetMac() == dpuMac
		}, `{"state": "bfbrecoveryneeded", "reason": "r", "dpu_bmc_mac": "02:91:00:00:09:09", "host_bmc_ip": "10.91.9.9", "pre_copy_powercycle": true}`},
		{"bfb powercycle legacy", func() error {
			return SetPreingestionBfbPlatformPowercycle(ctx, pool, addr, host, explorermodel.BfbPhaseWaitingForDpuBmc, true, nil)
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionBfbPlatformPowercycle && s.BfbPhase == explorermodel.BfbPhaseWaitingForDpuBmc && s.PostInstall && s.BfbTargetMac() == nil
		}, `{"phase": "waitingfordpubmc", "state": "bfbplatformpowercycle", "host_bmc_ip": "10.91.9.9", "post_install": true}`},
		{"bfb copy", func() error { return SetPreingestionBfbCopyInProgress(ctx, pool, addr, host, &dpuMac) },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionBfbCopyInProgress && time.Since(s.StartedAt) < time.Minute && s.HostBmcIP == host
			}, ""},
		{"bfb install wait", func() error { return SetPreingestionBfbInstallationWait(ctx, pool, addr, host, &dpuMac) },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionBfbInstallationWait && *s.DpuBmcMac == dpuMac
			}, ""},
		{"nvos rotate", func() error {
			return SetPreingestion(ctx, pool, addr, explorermodel.PreingestionState{
				State:         explorermodel.PreingestionNvosPasswordRotation,
				RotationState: explorermodel.NvosPasswordRotationState{Kind: explorermodel.NvosRotationRotate, TargetVersion: 7},
			})
		}, func(s explorermodel.PreingestionState) bool {
			return s.RotationState.Kind == explorermodel.NvosRotationRotate && s.RotationState.TargetVersion == 7 && s.RotationState.JobID == nil
		}, `{"state": "nvospasswordrotation", "rotation_state": {"rotate": {"job_id": null, "target_version": 7}}}`},
		{"nvos check", func() error {
			return SetPreingestion(ctx, pool, addr, explorermodel.PreingestionState{
				State:         explorermodel.PreingestionNvosPasswordRotation,
				RotationState: explorermodel.NvosPasswordRotationState{Kind: explorermodel.NvosRotationCheck},
			})
		}, func(s explorermodel.PreingestionState) bool {
			return s.RotationState.Kind == explorermodel.NvosRotationCheck
		},
			`{"state": "nvospasswordrotation", "rotation_state": "check"}`},
		{"rack firmware wait", func() error {
			return SetPreingestion(ctx, pool, addr, explorermodel.PreingestionState{State: explorermodel.PreingestionRackFirmwareUpdateWait})
		}, func(s explorermodel.PreingestionState) bool {
			return s.State == explorermodel.PreingestionRackFirmwareUpdateWait && s.BackendJobID == nil
		}, `{"state": "rackfirmwareupdatewait"}`},
		{"failed", func() error { return SetPreingestionFailed(ctx, pool, addr, "bad") },
			func(s explorermodel.PreingestionState) bool {
				return s.State == explorermodel.PreingestionFailed && s.Reason == "bad"
			}, `{"state": "failed", "reason": "bad"}`},
	}
	for _, c := range cases {
		if err := c.set(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := one(t, pool, addr)
		if !c.check(got.PreingestionState) {
			t.Errorf("%s: read back %+v", c.name, got.PreingestionState)
		}
		if c.raw != "" {
			var raw string
			if err := pool.QueryRow("SELECT preingestion_state::text FROM explored_endpoints WHERE address = $1", addr).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if raw != c.raw {
				t.Errorf("%s: stored %s, want %s", c.name, raw, c.raw)
			}
		}
	}

	// Failed resets to Initial; anything else is left alone.
	if applied, err := ResetFailedPreingestion(ctx, pool, addr); err != nil || !applied {
		t.Fatalf("reset failed: applied=%v err=%v", applied, err)
	}
	if got := one(t, pool, addr); got.PreingestionState.State != explorermodel.PreingestionInitial {
		t.Fatalf("after reset: %+v", got.PreingestionState)
	}
	if applied, err := ResetFailedPreingestion(ctx, pool, addr); err != nil || applied {
		t.Fatalf("reset of a non-failed endpoint: applied=%v err=%v", applied, err)
	}

	// The hostboot test hook ages last_time.
	if err := SetPreingestionInitialReset(ctx, pool, addr, explorermodel.InitialResetWaitHostBoot); err != nil {
		t.Fatal(err)
	}
	if err := PregestionHostbootTimeTest(ctx, pool, addr); err != nil {
		t.Fatal(err)
	}
	if got := one(t, pool, addr); got.PreingestionState.LastTime.Year() != 2020 || got.PreingestionState.LastTime.Nanosecond() != 150893548 {
		t.Fatalf("aged last_time: %v", got.PreingestionState.LastTime)
	}
}

func TestPreingestionWorkListsAndCompletion(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	work, waiting, done, installing := ip("10.91.1.1"), ip("10.91.1.2"), ip("10.91.1.3"), ip("10.91.1.4")
	for _, a := range []netip.Addr{work, waiting, done, installing} {
		if err := Insert(ctx, pool, a, bmcReport(), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetWaitingForExplorerRefresh(ctx, pool, waiting); err != nil {
		t.Fatal(err)
	}
	if err := SetPreingestionComplete(ctx, pool, done); err != nil {
		t.Fatal(err)
	}
	if err := SetPreingestionWaittask(ctx, pool, installing, "t", "v", explorermodel.FirmwareBmc, nil, 0); err != nil {
		t.Fatal(err)
	}
	has := func(list []explorermodel.ExploredEndpoint, a netip.Addr) bool {
		for _, e := range list {
			if e.Address == a {
				return true
			}
		}
		return false
	}

	list, err := FindPreingestNotWaitingNotError(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !has(list, work) || !has(list, installing) || has(list, waiting) || has(list, done) {
		t.Fatalf("work list membership wrong: work=%v installing=%v waiting=%v done=%v", has(list, work), has(list, installing), has(list, waiting), has(list, done))
	}
	n, err := CountPreingestNotWaitingNotError(ctx, pool)
	if err != nil || n != int64(len(list)) {
		t.Fatalf("count=%d err=%v, list has %d", n, err, len(list))
	}

	inst, err := FindPreingestInstalling(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !has(inst, installing) || has(inst, work) {
		t.Fatal("installing list membership wrong")
	}
	if n, err := CountPreingestInstalling(ctx, pool); err != nil || n != int64(len(inst)) {
		t.Fatalf("count=%d err=%v, list has %d", n, err, len(inst))
	}

	complete, err := FindAllPreingestionComplete(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !has(complete, done) || has(complete, work) || has(complete, waiting) {
		t.Fatal("complete list membership wrong")
	}

	all, err := FindAll(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []netip.Addr{work, waiting, done, installing} {
		if !has(all, a) {
			t.Fatalf("FindAll is missing %s", a)
		}
	}
	byIPs, err := FindByIPs(ctx, pool, []netip.Addr{work, done, ip("10.91.1.200")})
	if err != nil || len(byIPs) != 2 {
		t.Fatalf("FindByIPs: %d rows, err=%v", len(byIPs), err)
	}
	if r, err := FindReportByIP(ctx, pool, ip("10.91.1.200")); err != nil || r != nil {
		t.Fatalf("report of an unexplored address: %v %v", r, err)
	}
	ips, err := FindIPs(ctx, pool, nil)
	if err != nil || len(ips) != len(all) {
		t.Fatalf("FindIPs: %d, FindAll %d, err=%v", len(ips), len(all), err)
	}

	// Requests, timestamps, flags and the boot interface.
	if err := RequestExplorationForAddresses(ctx, pool, []netip.Addr{work, ip("10.91.1.200")}); err != nil {
		t.Fatal(err)
	}
	for _, set := range []func(context.Context, Querier, netip.Addr) error{
		SetLastRedfishBmcReset, SetLastIpmitoolBmcReset, SetLastRedfishReboot, SetLastRedfishPowercycle,
	} {
		if err := set(ctx, pool, work); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetPauseRemediation(ctx, pool, work, true); err != nil {
		t.Fatal(err)
	}
	if err := SetPauseIngestionAndPoweron(ctx, pool, work, true); err != nil {
		t.Fatal(err)
	}
	boot := explorermodel.MachineBootInterface{MacAddress: mac(t, "02:91:00:00:0b:01"), InterfaceID: "NIC.Slot.1-1"}
	if err := SetBootInterface(ctx, pool, work, &boot); err != nil {
		t.Fatal(err)
	}
	got := one(t, pool, work)
	if !got.ExplorationRequested || got.LastRedfishBmcReset == nil || got.LastIpmitoolBmcReset == nil ||
		got.LastRedfishReboot == nil || got.LastRedfishPowercycle == nil || !got.PauseRemediation || !got.PauseIngestionAndPoweron {
		t.Fatalf("row: %+v", got)
	}
	if b := got.BootInterface(); b == nil || *b != boot {
		t.Fatalf("boot interface: %+v", b)
	}
	if got.ExplorationTier(false, 3) != explorermodel.TierPriority {
		t.Fatal("a requested endpoint is not in the priority tier")
	}

	// Locking and deletion need a transaction.
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if locked, err := LockByAddress(ctx, tx, work); err != nil || !locked {
		t.Fatalf("locked=%v err=%v", locked, err)
	}
	if locked, err := LockByAddress(ctx, tx, ip("10.91.1.200")); err != nil || locked {
		t.Fatalf("lock of a missing row: locked=%v err=%v", locked, err)
	}
	if err := DeleteMany(ctx, tx, []netip.Addr{waiting, installing, ip("10.91.1.200")}); err != nil {
		t.Fatal(err)
	}
	if err := Delete(ctx, tx, done); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	left, err := FindByIPs(ctx, pool, []netip.Addr{work, waiting, done, installing})
	if err != nil || len(left) != 1 || left[0].Address != work {
		t.Fatalf("after delete: %d rows, err=%v", len(left), err)
	}
}

func TestFindByMacAndSerialAndMetadata(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	hostAddr, dpuAddr := ip("10.91.2.1"), ip("10.91.2.2")
	sysMac := mac(t, "02:91:00:00:02:0a")

	host := bmcReport()
	host.Vendor = explorermodel.Ptr(explorermodel.BMCVendorDell)
	host.Systems = []explorermodel.ComputerSystem{{
		ID:                 "System.Embedded.1",
		EthernetInterfaces: []explorermodel.EthernetInterface{{MACAddress: &sysMac}},
	}}
	host.Chassis = []explorermodel.Chassis{
		{ID: explorermodel.GpuChassisIDPrefix + "0", SerialNumber: explorermodel.Ptr("GPU-A"), SKU: explorermodel.Ptr("  ")},
		{ID: explorermodel.GpuChassisIDPrefix + "1", SerialNumber: explorermodel.Ptr("GPU-B"), SKU: explorermodel.Ptr("sku-b")},
		{ID: "Other", SerialNumber: explorermodel.Ptr("X")},
	}
	if err := Insert(ctx, pool, hostAddr, host, false); err != nil {
		t.Fatal(err)
	}
	dpu := bmcReport()
	dpu.Systems = []explorermodel.ComputerSystem{{ID: "Bluefield", SerialNumber: explorermodel.Ptr(" DPU-SERIAL-1 ")}}
	if err := Insert(ctx, pool, dpuAddr, dpu, false); err != nil {
		t.Fatal(err)
	}

	found, err := FindByMacAddress(ctx, pool, sysMac)
	if err != nil || len(found) != 1 || found[0].Address != hostAddr {
		t.Fatalf("FindByMacAddress: %d rows, err=%v", len(found), err)
	}
	if none, err := FindByMacAddress(ctx, pool, mac(t, "02:91:00:00:02:ff")); err != nil || len(none) != 0 {
		t.Fatalf("FindByMacAddress of an unknown MAC: %d rows, err=%v", len(none), err)
	}

	bySerial, err := FindByDpuSerialNumbers(ctx, pool, []string{"DPU-SERIAL-1", "X"})
	if err != nil || len(bySerial) != 1 || bySerial[0].Address != dpuAddr {
		t.Fatalf("FindByDpuSerialNumbers: %d rows, err=%v", len(bySerial), err)
	}
	if empty, err := FindByDpuSerialNumbers(ctx, pool, nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty serial list: %d rows, err=%v", len(empty), err)
	}

	skus, err := FindGpuChassisSkusByIPs(ctx, pool, []netip.Addr{hostAddr, dpuAddr})
	if err != nil {
		t.Fatal(err)
	}
	want := map[netip.Addr][]explorermodel.GpuChassisSku{hostAddr: {
		{SerialNumber: "GPU-A"}, {SerialNumber: "GPU-B", SKU: explorermodel.Ptr("sku-b")},
	}}
	if !reflect.DeepEqual(skus, want) {
		t.Fatalf("gpu chassis skus: %+v", skus)
	}

	meta, err := LookupBmcMetadataByIP(ctx, pool, hostAddr)
	if err != nil || meta.Vendor == nil || *meta.Vendor != "Dell" || meta.IpmiPort != nil {
		t.Fatalf("metadata: %+v err=%v", meta, err)
	}
	if meta, err := LookupBmcMetadataByIP(ctx, pool, ip("10.91.2.200")); err != nil || meta != (ExploredBmcMetadata{}) {
		t.Fatalf("metadata of a missing row: %+v err=%v", meta, err)
	}

	class, ok, err := LookupHardwareClassByIP(ctx, pool, hostAddr)
	if err != nil || !ok || class == nil || *class != "vendor/model" {
		t.Fatalf("hardware class: %v %v %v", class, ok, err)
	}
	if _, ok, err := LookupHardwareClassByIP(ctx, pool, ip("10.91.2.200")); err != nil || ok {
		t.Fatalf("hardware class of a missing row: ok=%v err=%v", ok, err)
	}
	if recorded, err := HardwareClassRecorded(ctx, pool, "vendor/model"); err != nil || !recorded {
		t.Fatalf("recorded=%v err=%v", recorded, err)
	}
	if recorded, err := HardwareClassRecorded(ctx, pool, "nobody/has-this"); err != nil || recorded {
		t.Fatalf("recorded=%v err=%v", recorded, err)
	}
	counts, err := HardwareClassCounts(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, c := range counts {
		if c.HardwareClass != nil && *c.HardwareClass == "vendor/model" && c.Endpoints >= 2 {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("hardware class counts: %+v", counts)
	}
}

func TestSuppressions(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	a, b := mac(t, "02:91:00:00:05:01"), mac(t, "02:91:00:00:05:02")

	for _, in := range []NewBmcSuppression{
		{a, SubsystemSiteExplorer, SourceDecommissioning, "one"},
		{a, SubsystemSiteExplorer, SourceFactoryResetBmc, "two"},
		{b, SubsystemSiteExplorer, SourceDpfProvisioning, "three"},
		{b, SubsystemDhcp, SourceDecommissioning, "four"},
	} {
		if _, err := SuppressionUpsert(ctx, pool, &in); err != nil {
			t.Fatal(err)
		}
	}
	// A repeated request updates the reason and keeps the timestamps.
	first, err := SuppressionFind(ctx, pool, a, SubsystemSiteExplorer, SourceDecommissioning)
	if err != nil || first == nil {
		t.Fatalf("find: %v %v", first, err)
	}
	again, err := SuppressionUpsert(ctx, pool, &NewBmcSuppression{a, SubsystemSiteExplorer, SourceDecommissioning, "one again"})
	if err != nil || again.Reason != "one again" || !again.RequestedAt.Equal(first.RequestedAt) {
		t.Fatalf("repeated upsert: %+v err=%v", again, err)
	}
	if missing, err := SuppressionFind(ctx, pool, a, SubsystemDhcp, SourceDecommissioning); err != nil || missing != nil {
		t.Fatalf("find of a missing request: %v %v", missing, err)
	}

	sources, err := SuppressionFindForBmc(ctx, pool, a, SubsystemSiteExplorer)
	if err != nil || len(sources) != 2 {
		t.Fatalf("sources: %v err=%v", sources, err)
	}
	many, err := SuppressionFindMany(ctx, pool, []nettype.MAC{a, b}, SubsystemSiteExplorer, SourceDecommissioning)
	if err != nil || len(many) != 1 || many[0].BmcMacAddress != a {
		t.Fatalf("find many: %+v err=%v", many, err)
	}
	all, err := SuppressionFindAllBySubsystem(ctx, pool, SubsystemSiteExplorer)
	if err != nil {
		t.Fatal(err)
	}
	var mine []BmcSuppression
	for _, s := range all {
		if s.BmcMacAddress == a || s.BmcMacAddress == b {
			mine = append(mine, s)
		}
	}
	if len(mine) != 3 || mine[0].BmcMacAddress != a || mine[0].Source != SourceDecommissioning || mine[1].Source != SourceFactoryResetBmc || mine[2].BmcMacAddress != b {
		t.Fatalf("all by subsystem (ordered by MAC, source): %+v", mine)
	}
	if ok, err := SuppressionIsSuppressed(ctx, pool, a, SubsystemSiteExplorer); err != nil || !ok {
		t.Fatalf("is suppressed: %v %v", ok, err)
	}
	if ok, err := SuppressionIsSuppressed(ctx, pool, a, SubsystemDhcp); err != nil || ok {
		t.Fatalf("is suppressed for dhcp: %v %v", ok, err)
	}

	// Acknowledge every source of both MACs once; the second pass finds
	// nothing unacknowledged.
	acked, err := SuppressionAcknowledgeUnacknowledged(ctx, pool, []nettype.MAC{b, a}, SubsystemSiteExplorer)
	if err != nil || !reflect.DeepEqual(acked, []nettype.MAC{a, b}) {
		t.Fatalf("acknowledged: %v err=%v", acked, err)
	}
	acked, err = SuppressionAcknowledgeUnacknowledged(ctx, pool, []nettype.MAC{a, b}, SubsystemSiteExplorer)
	if err != nil || len(acked) != 0 {
		t.Fatalf("second acknowledge: %v err=%v", acked, err)
	}
	stamped, err := SuppressionFind(ctx, pool, a, SubsystemSiteExplorer, SourceFactoryResetBmc)
	if err != nil || stamped == nil || stamped.AcknowledgedAt == nil {
		t.Fatalf("acknowledged_at not set: %+v err=%v", stamped, err)
	}
	// The single-MAC acknowledge keeps the first timestamp.
	if ok, err := SuppressionAcknowledge(ctx, pool, a, SubsystemSiteExplorer); err != nil || !ok {
		t.Fatalf("acknowledge: %v %v", ok, err)
	}
	kept, _ := SuppressionFind(ctx, pool, a, SubsystemSiteExplorer, SourceFactoryResetBmc)
	if !kept.AcknowledgedAt.Equal(*stamped.AcknowledgedAt) {
		t.Fatal("a repeated acknowledgement moved the timestamp")
	}
	if ok, err := SuppressionAcknowledge(ctx, pool, mac(t, "02:91:00:00:05:ff"), SubsystemSiteExplorer); err != nil || ok {
		t.Fatalf("acknowledge without a request: %v %v", ok, err)
	}

	// DHCP acknowledgement: b has a decommissioning DHCP request that is not
	// acknowledged and no interfaces, so the wait is pending; acknowledging
	// it ends the wait.
	if pending, err := SuppressionIsDhcpAcknowledgementPending(ctx, pool, b); err != nil || !pending {
		t.Fatalf("pending=%v err=%v", pending, err)
	}
	if _, err := SuppressionAcknowledge(ctx, pool, b, SubsystemDhcp); err != nil {
		t.Fatal(err)
	}
	if pending, err := SuppressionIsDhcpAcknowledgementPending(ctx, pool, b); err != nil || pending {
		t.Fatalf("pending after acknowledgement=%v err=%v", pending, err)
	}

	// DPF-suppressed endpoint addresses come from the BMC interface.
	seedBmcInterface(t, pool, b, ip("10.91.5.2"), nil)
	dpf, err := SuppressionDpfSuppressedIPs(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	foundDpf := false
	for _, a := range dpf {
		foundDpf = foundDpf || a == ip("10.91.5.2")
	}
	if !foundDpf {
		t.Fatalf("dpf suppressed ips: %v", dpf)
	}

	if n, err := SuppressionDeleteManyForSource(ctx, pool, []nettype.MAC{a, b}, SubsystemSiteExplorer, SourceDecommissioning); err != nil || n != 1 {
		t.Fatalf("delete for source: %d %v", n, err)
	}
	if ok, err := SuppressionDelete(ctx, pool, a, SubsystemSiteExplorer, SourceDecommissioning); err != nil || ok {
		t.Fatalf("delete of a removed request: %v %v", ok, err)
	}
	if n, err := SuppressionDeleteMany(ctx, pool, []nettype.MAC{a, b}, SubsystemSiteExplorer); err != nil || n != 2 {
		t.Fatalf("delete many: %d %v", n, err)
	}
	if ok, err := SuppressionIsSuppressed(ctx, pool, a, SubsystemSiteExplorer); err != nil || ok {
		t.Fatalf("still suppressed: %v %v", ok, err)
	}
}

func TestFindAllIngestedBmcIPs(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	ingested, free := ip("10.91.6.1"), ip("10.91.6.2")
	machineID := "fm100ht" + "exploredbtest0000000000000000000000000000000000000000"
	seedBmcInterface(t, pool, mac(t, "02:91:00:00:06:01"), ingested, &machineID)
	seedBmcInterface(t, pool, mac(t, "02:91:00:00:06:02"), free, nil)

	ips, err := FindAllIngestedBmcIPs(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ips[ingested]; !ok {
		t.Fatalf("%s is attached to a machine but not listed", ingested)
	}
	if _, ok := ips[free]; ok {
		t.Fatalf("%s has no machine but is listed", free)
	}

	// request_exploration_for_machine reaches the endpoint through the same
	// interface.
	if err := Insert(ctx, pool, ingested, bmcReport(), false); err != nil {
		t.Fatal(err)
	}
	if err := RequestExplorationForMachine(ctx, pool, machineID); err != nil {
		t.Fatal(err)
	}
	if got := one(t, pool, ingested); !got.ExplorationRequested {
		t.Fatal("the machine's BMC endpoint was not queued")
	}
}

func TestCredentialRotation(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	store := NewRotationStore(pool)
	device := mac(t, "02:91:00:00:07:01")

	// The migrations seed a version-0 target for the BMC families.
	for _, kind := range []bmcexplorer.CredentialRotationType{bmcexplorer.RotationBmc, bmcexplorer.RotationDpuBmcService} {
		v, found, err := store.CurrentTargetVersion(ctx, kind)
		if err != nil || !found || v != 0 {
			t.Fatalf("target of kind %d: version=%d found=%v err=%v", kind, v, found, err)
		}
	}

	current := func(kind CredentialRotationType) (version, rotating sql.NullInt32) {
		t.Helper()
		err := pool.QueryRow("SELECT current_version, rotating_to_version FROM device_credential_rotation WHERE device_mac = $1 AND credential_type = $2",
			device.HW(), string(kind)).Scan(&version, &rotating)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return version, rotating
	}

	// Enrollment records the applied version once; a later enrollment does
	// not overwrite it.
	v0, v5 := int32(0), int32(5)
	if err := store.RecordDeviceEnrolled(ctx, device, bmcexplorer.RotationBmc, &v0); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDeviceEnrolled(ctx, device, bmcexplorer.RotationBmc, &v5); err != nil {
		t.Fatal(err)
	}
	if v, _ := current(RotationTypeBmc); !v.Valid || v.Int32 != 0 {
		t.Fatalf("bmc current_version: %+v", v)
	}
	// A retained password has no proven version.
	if err := store.RecordDeviceEnrolled(ctx, device, bmcexplorer.RotationDpuBmcService, nil); err != nil {
		t.Fatal(err)
	}
	if v, _ := current(RotationTypeDpuBmcService); v.Valid {
		t.Fatalf("dpu_bmc_service current_version: %+v", v)
	}

	// Stage and promote.
	if applied, err := PromoteRotatingToCurrent(ctx, pool, device, RotationTypeBmc); err != nil || applied {
		t.Fatalf("promote with nothing staged: %v %v", applied, err)
	}
	if err := MarkDeviceRotatingToVersion(ctx, pool, device, RotationTypeBmc, 3); err != nil {
		t.Fatal(err)
	}
	if _, r := current(RotationTypeBmc); !r.Valid || r.Int32 != 3 {
		t.Fatalf("rotating_to_version: %+v", r)
	}
	if applied, err := PromoteRotatingToCurrent(ctx, pool, device, RotationTypeBmc); err != nil || !applied {
		t.Fatalf("promote: %v %v", applied, err)
	}
	if v, r := current(RotationTypeBmc); v.Int32 != 3 || r.Valid {
		t.Fatalf("after promote: current=%+v rotating=%+v", v, r)
	}

	// The NVOS preingestion record overwrites an unconfirmed row.
	if err := RecordDeviceEnrolled(ctx, pool, device, RotationTypeNvos, nil); err != nil {
		t.Fatal(err)
	}
	if err := RecordNvosPreingestionRotationSucceeded(ctx, pool, device, 2); err != nil {
		t.Fatal(err)
	}
	if v, _ := current(RotationTypeNvos); !v.Valid || v.Int32 != 2 {
		t.Fatalf("nvos current_version: %+v", v)
	}

	// Initial target publication is a compare-and-set on row absence.
	if _, err := pool.Exec("DELETE FROM sitewide_credential_rotation WHERE credential_type = 'lockdown_ikm'"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := CurrentTargetVersion(ctx, pool, RotationTypeLockdownIkm); err != nil || found {
		t.Fatalf("target after delete: found=%v err=%v", found, err)
	}
	staged, err := SetInitialTargetVersion(ctx, pool, RotationTypeLockdownIkm, `{"by":"test"}`)
	if err != nil || staged == nil || staged.TargetVersion != 0 {
		t.Fatalf("initial target: %+v err=%v", staged, err)
	}
	if staged, err := SetInitialTargetVersion(ctx, pool, RotationTypeLockdownIkm, `{"by":"test"}`); err != nil || staged != nil {
		t.Fatalf("second initial target: %+v err=%v", staged, err)
	}
}
