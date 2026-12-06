package siteexplorer

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// machineAuditReport is the per-machine accumulator of
// `audit_exploration_results`.
type machineAuditReport struct {
	previous        *HealthReport
	report          HealthReport
	hostExpectation explorermodel.MachineExpectation
}

// pendingHealthReportUpdate is one machine's site explorer health report to
// write.
type pendingHealthReportUpdate struct {
	machineID string
	report    HealthReport
}

// auditExplorationResults is `SiteExplorer::audit_exploration_results`. It
// audits every explored endpoint, not only this run's, counts them in the
// metrics, and replaces the site explorer health report of each ingested
// machine whose report changed.
func (s *SiteExplorer) auditExplorationResults(
	ctx context.Context,
	metrics *Metrics,
	index *ExploredEndpointIndex,
	identifiedHosts []IdentifiedHost,
) error {
	auditLoadStart := time.Now()

	// Grab them all because we care about everything, not just the subset in
	// the current run.
	exploredEndpoints, err := exploredb.FindAll(ctx, s.db)
	if err != nil {
		return DatabaseError(err)
	}
	metrics.RecordPhaseLatency("audit_load", time.Since(auditLoadStart))

	bmcEndpointAddresses := []netip.Addr{}
	for i := range exploredEndpoints {
		if exploredEndpoints[i].Report.EndpointType == explorermodel.EndpointTypeBmc {
			bmcEndpointAddresses = append(bmcEndpointAddresses, exploredEndpoints[i].Address)
		}
	}
	auditStateLoadStart := time.Now()
	auditStates, err := findSiteExplorerMachineAuditStatesByBmcIPs(ctx, s.db, bmcEndpointAddresses)
	if err != nil {
		return DatabaseError(err)
	}
	metrics.RecordPhaseLatency("audit_state_load", time.Since(auditStateLoadStart))
	machineAuditStates := make(map[netip.Addr]*machineAuditState, len(auditStates))
	for i := range auditStates {
		machineAuditStates[auditStates[i].BmcIP] = &auditStates[i]
	}

	machineHealthReports := map[string]*machineAuditReport{}
	auditComputeStart := time.Now()

	// Metrics count individual endpoints. Health reports are replaced per
	// machine.
	for i := range exploredEndpoints {
		ep := &exploredEndpoints[i]
		if ep.Report.EndpointType != explorermodel.EndpointTypeBmc {
			// Skip anything that isn't a BMC.
			continue
		}

		auditState := machineAuditStates[ep.Address]
		newHealthReport := emptyHealthReport(siteExplorerSource)
		target := ep.Address.String()

		if e := ep.Report.LastExplorationError; e != nil {
			metrics.EndpointExplorationsFailuresOverallCount[explorationErrorToMetricLabel(e)]++
			// Despite the last exploration failing, there might still be
			// additional endpoint information available. There might even be
			// an ingested Machine that corresponds to that endpoint.
			transientTimeout := e.Type == explorermodel.ErrTypeConnectionTimeout &&
				e.ConsecutiveCount < s.config.ExplorationTimeoutsBeforePreventAllocations

			classifications := []string{classificationPreventAllocations}
			if transientTimeout {
				classifications = []string{}
			}
			// Keep the failing address as the target, even for aliases of the
			// same BMC.
			failureTarget := target
			newHealthReport.Alerts = append(newHealthReport.Alerts, HealthProbeAlert{
				ID:              "BmcExplorationFailure",
				Target:          &failureTarget,
				Message:         fmt.Sprintf("Endpoint exploration failed: %s", e.Error()),
				Classifications: classifications,
			})
		}

		if alert := ep.Report.PowerStateAlert(ep.Address); alert != nil {
			alertTarget := alert.Target
			newHealthReport.Alerts = append(newHealthReport.Alerts, HealthProbeAlert{
				ID:              alert.ID,
				Target:          &alertTarget,
				Message:         alert.Message,
				Classifications: append([]string{}, alert.Classifications...),
			})
		}

		expectedMachine := index.MatchedExpectedMachine(ep.Address)

		machineType := explorermodel.MachineTypeHost
		expected := explorermodel.MachineExpectationFromBool(expectedMachine != nil)
		if ep.Report.IsDpu() {
			machineType = explorermodel.MachineTypeDpu
			expected = explorermodel.MachineExpectationNotApplicable
		}
		key := ExpectationAndType{Expectation: expected, MachineType: machineType}

		// Track machines in a preingestion state.
		if ep.PreingestionState.State != explorermodel.PreingestionComplete {
			metrics.EndpointExplorationsPreingestionsIncompleteOverallCount[key]++
		}

		// Increment total exploration counts.
		metrics.EndpointExplorationsMachinesExploredOverallCount[key]++

		if expectedMachine != nil {
			expectedSN := expectedMachine.SerialNumber
			if !ep.Report.MatchesExpectedSerialNumber(expectedSN, s.config.HostSerialRules) {
				metrics.EndpointExplorationsExpectedSerialNumberMismatchesOverallCount[machineType]++

				mismatchTarget := target
				newHealthReport.Alerts = append(newHealthReport.Alerts, HealthProbeAlert{
					ID:              "SerialNumberMismatch",
					Target:          &mismatchTarget,
					Message:         fmt.Sprintf("Explored inventory does not match expected serial number %s", expectedSN),
					Classifications: []string{classificationPreventAllocations},
				})
			}
		}

		if auditState != nil {
			// Merge observations by (probe ID, target) so a healthy alias
			// cannot clear an unchanged failure on another address.
			if auditReport, ok := machineHealthReports[auditState.MachineID]; ok {
				auditReport.report.merge(&newHealthReport)
				auditReport.hostExpectation = mergeHostExpectations(auditReport.hostExpectation, expected)
			} else {
				machineHealthReports[auditState.MachineID] = &machineAuditReport{
					previous:        auditState.SiteExplorerHealthReport,
					report:          newHealthReport,
					hostExpectation: expected,
				}
			}
		}
	}

	var pending []pendingHealthReportUpdate
	// Compare once per machine, after collecting every address in this audit.
	for id, auditReport := range machineHealthReports {
		if auditReport.hostExpectation == explorermodel.MachineExpectationUnexpected {
			// Orphan hosts are still maintained but cannot be re-ingested
			// after force-deletion; this warning does not block allocations.
			auditReport.report.Alerts = append(auditReport.report.Alerts, HealthProbeAlert{
				ID:              "OrphanManagedHost",
				Message:         "This managed host is not listed in Expected Machines",
				Classifications: []string{},
			})
		}

		auditReport.report.updateInAlertSince(auditReport.previous)
		if siteExplorerHealthReportNeedsUpdate(auditReport.previous, &auditReport.report) {
			pending = append(pending, pendingHealthReportUpdate{machineID: id, report: auditReport.report})
		}
	}
	metrics.RecordPhaseLatency("audit_compute", time.Since(auditComputeStart))

	// Match other multi-machine health-report writers' row-lock order
	// (`MachineRowLockOrderIter`) to prevent PostgreSQL deadlocks when their
	// batches overlap. A machine ID string is a fixed prefix followed by the
	// type character, the source character and the hardware ID, which is the
	// order `MachineId` compares in.
	sort.Slice(pending, func(i, j int) bool { return pending[i].machineID < pending[j].machineID })
	auditWriteStart := time.Now()
	for start := 0; start < len(pending); start += healthReportWriteBatchSize {
		end := min(start+healthReportWriteBatchSize, len(pending))
		if err := s.writeHealthReportBatch(ctx, pending[start:end]); err != nil {
			return err
		}
	}
	metrics.RecordPhaseLatency("audit_write", time.Since(auditWriteStart))

	// Count the total number of explored managed hosts.
	for i := range identifiedHosts {
		expected := explorermodel.MachineExpectationFromBool(
			index.MatchedExpectedMachine(identifiedHosts[i].ExploredHost.HostBmcIP) != nil)
		metrics.EndpointExplorationsIdentifiedManagedHostsOverallCount[expected]++
	}

	return nil
}

// writeHealthReportBatch writes one batch of health reports in its own
// transaction.
func (s *SiteExplorer) writeHealthReportBatch(ctx context.Context, batch []pendingHealthReportUpdate) error {
	txn, err := s.begin(ctx)
	if err != nil {
		return err
	}
	for i := range batch {
		if err := updateSiteExplorerHealthReport(ctx, txn, batch[i].machineID, &batch[i].report); err != nil {
			_ = txn.Rollback()
			return DatabaseError(err)
		}
	}
	if err := txn.Commit(); err != nil {
		return DatabaseError(err)
	}
	return nil
}
