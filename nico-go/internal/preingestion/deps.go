package preingestion

// Collaborators the manager reaches through interfaces because their Core
// implementations are not ported, the upgrade-script runner, and the two
// paths (NVOS password rotation, rack firmware) that stop at an explicit
// error.

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os/exec"
	"sync"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// ArtifactStatus is carbide_firmware::ArtifactStatus.
type ArtifactStatus int

const (
	// ArtifactAvailable: the file is present and satisfies the checksum.
	ArtifactAvailable ArtifactStatus = iota
	// ArtifactDownloading: verification or download is active; poll again.
	ArtifactDownloading
	// ArtifactFailed: the artifact cannot be made available.
	ArtifactFailed
)

// FirmwareDownloader is carbide_firmware::FirmwareDownloader::available: make
// the remote artifact at url available at filename. cause is set for
// ArtifactFailed.
type FirmwareDownloader interface {
	Available(ctx context.Context, filename, url, sha256 string) (status ArtifactStatus, cause string)
}

// localOnlyDownloader is the default: Core's FirmwareDownloader (HTTP
// download, checksum verification, cache) is not ported.
type localOnlyDownloader struct{}

func (localOnlyDownloader) Available(context.Context, string, string, string) (ArtifactStatus, string) {
	return ArtifactFailed, "not ported to nico-go: carbide_firmware::FirmwareDownloader::available (remote firmware artifacts cannot be downloaded)"
}

// BfbCopier is Core's BfbRshimCopier and the SSH console marker check
// (carbide_ssh), both of which need an SSH client.
type BfbCopier interface {
	// CopyBfbToDpuRshim is BfbRshimCopier::copy_bfb_to_dpu_rshim: copy the
	// BFB to the rshim of the DPU whose BMC answers SSH at bmcAddr, with the
	// root credentials of the BMC with MAC dpuBmcMac.
	CopyBfbToDpuRshim(ctx context.Context, bmcAddr netip.AddrPort, dpuBmcMac nettype.MAC) error
	// CheckConsoleForMarkers is carbide_ssh::ssh::check_console_for_markers.
	CheckConsoleForMarkers(ctx context.Context, bmcAddr netip.AddrPort, username, password string, markers []string) (bool, error)
}

type unportedBfbCopier struct{}

func (unportedBfbCopier) CopyBfbToDpuRshim(context.Context, netip.AddrPort, nettype.MAC) error {
	return errors.New("not ported to nico-go: preingestion-manager BfbRshimCopier::copy_bfb_to_dpu_rshim (SSH)")
}

func (unportedBfbCopier) CheckConsoleForMarkers(context.Context, netip.AddrPort, string, string, []string) (bool, error) {
	return false, errors.New("not ported to nico-go: carbide_ssh::ssh::check_console_for_markers (SSH)")
}

// updateScriptManager is UpdateScriptManager: nil while a script runs, then
// its success.
type updateScriptManager struct {
	mu     sync.Mutex
	active map[netip.Addr]*bool
}

func (u *updateScriptManager) started(id netip.Addr) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.active[id] = nil
}

func (u *updateScriptManager) completed(id netip.Addr, success bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.active[id] = &success
}

func (u *updateScriptManager) clear(id netip.Addr) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.active, id)
}

func (u *updateScriptManager) state(id netip.Addr) *bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.active[id]
}

// byScript is by_script: run the firmware entry's upgrade script in the
// background with the BMC address and credentials in its environment, and
// move to ScriptRunning.
func (m *Manager) byScript(ctx context.Context, endpointAddress netip.Addr, toInstall *FirmwareEntry) error {
	m.upgradeScriptState.started(endpointAddress)

	address := endpointAddress.String()
	script := "/bin/false" // Script is always set at this point.
	if toInstall.Script != nil {
		script = *toInstall.Script
	}
	username, password := "Unknown", "Unknown"
	if m.credentials != nil {
		// The credentials are keyed on the MAC address; go back from the IP.
		mac, found, err := findInterfaceMacByIP(ctx, m.db, endpointAddress)
		if err != nil {
			return databaseError(err)
		}
		if !found {
			slog.Warn("Unable to run update script; MAC address not retrievable", "bmc_ip_address", address)
			return nil
		}
		creds, err := m.credentials.GetCredentials(ctx, secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: mac}})
		switch {
		case err != nil:
			slog.Warn("Unable to run update script; could not retrieve credentials", "bmc_ip_address", address, "error", err)
			return nil
		case creds == nil:
			slog.Warn("Unable to run update script; no credentials exist", "bmc_ip_address", address)
			return nil
		}
		username, password = creds.Username, creds.Password
	}

	state := m.upgradeScriptState
	go func() {
		// The script outlives the iteration that started it, as in Core.
		cmd := exec.Command(script)
		cmd.Env = append(cmd.Environ(), "BMC_IP="+address, "BMC_USERNAME="+username, "BMC_PASSWORD="+password)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			slog.Error("Upgrade script stdout creation failed", "bmc_ip_address", address)
			state.completed(endpointAddress, false)
			return
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			slog.Error("Upgrade script stderr creation failed", "bmc_ip_address", address)
			state.completed(endpointAddress, false)
			return
		}
		if err := cmd.Start(); err != nil {
			slog.Error("Upgrade script command creation failed", "bmc_ip_address", address, "error", err)
			state.completed(endpointAddress, false)
			return
		}
		// Write the script's stdout and stderr to the log with a searchable prefix.
		var wg sync.WaitGroup
		logLines := func(r io.Reader, prefix string) {
			defer wg.Done()
			scanner := bufio.NewScanner(r)
			scanner.Buffer(make([]byte, 64*1024), 1024*1024)
			for scanner.Scan() {
				slog.Info(prefix + scanner.Text())
			}
		}
		wg.Add(2)
		go logLines(stderr, fmt.Sprintf("Upgrade script %s STDERR ", address))
		go logLines(stdout, fmt.Sprintf("Upgrade script %s ", address))
		wg.Wait()

		err = cmd.Wait()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			slog.Info("Upgrade script completed successfully", "bmc_ip_address", address)
			state.completed(endpointAddress, true)
		case errors.As(err, &exitErr):
			slog.Warn("Upgrade script exited unsuccessfully", "bmc_ip_address", address, "exit_status", exitErr.String())
			state.completed(endpointAddress, false)
		default:
			slog.Info("Upgrade script failed while waiting", "bmc_ip_address", address, "error", err)
			state.completed(endpointAddress, false)
		}
	}()

	return m.withTxn(ctx, func(tx *sql.Tx) error {
		return exploredb.SetPreingestionScriptRunning(ctx, tx, endpointAddress)
	})
}

// waitingForScript is waiting_for_script.
func (m *Manager) waitingForScript(ctx context.Context, endpoint *explorermodel.ExploredEndpoint) error {
	return m.withTxn(ctx, func(tx *sql.Tx) error {
		success := m.upgradeScriptState.state(endpoint.Address)
		if success == nil {
			// Not yet completed, or we restarted (interrupted scripts need a
			// manual restart).
			return nil
		}
		m.upgradeScriptState.clear(endpoint.Address)
		if *success {
			return exploredb.SetPreingestionRecheckVersions(ctx, tx, endpoint.Address)
		}
		return exploredb.SetPreingestionFailed(ctx, tx, endpoint.Address, fmt.Sprintf(
			"The upgrade script failed.  Search the log for \"Upgrade script %s\" for script output.  Force delete the explored endpoint to retry.",
			endpoint.Address))
	})
}

// handleTransitionFromBmcTimeSync is handle_transition_from_bmc_time_sync:
// switches go to NVOS password handling, everything else to the firmware
// checks.
func (m *Manager) handleTransitionFromBmcTimeSync(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, repeatFirmwareCheck bool) (bool, error) {
	if endpoint.Report.IsSwitch() {
		// set_nvos_state
		return false, m.withTxn(ctx, func(tx *sql.Tx) error {
			return exploredb.SetPreingestionForAddresses(ctx, tx, []netip.Addr{endpoint.Address}, explorermodel.PreingestionState{
				State:         explorermodel.PreingestionNvosPasswordRotation,
				RotationState: explorermodel.NvosPasswordRotationState{Kind: explorermodel.NvosRotationCheck},
			})
		})
	}
	return m.checkFirmwareVersionsBelowPreingestion(ctx, endpoint, repeatFirmwareCheck)
}

// rotateSwitchNvosPassword is rotate_switch_nvos_password. Without
// Options.ComponentManager this manager is in Core's "no component manager
// configured" position and returns Core's error for it; with one, the claim,
// rotate and complete steps run (nvos_password_rotation.go).
func (m *Manager) rotateSwitchNvosPassword(ctx context.Context, endpoint *explorermodel.ExploredEndpoint, state explorermodel.NvosPasswordRotationState) error {
	bmcMac, found, err := findInterfaceMacByIP(ctx, m.db, endpoint.Address)
	if err != nil {
		return databaseError(err)
	}
	if !found {
		slog.Info("Waiting for switch BMC interface", "bmc_ip_address", endpoint.Address)
		return nil
	}
	// DHCP-discovered switch BMCs stay typed Data until switch creation; the
	// exploration report identifies this endpoint as a switch BMC.
	switchID, exists, err := findSwitchIDByBmcMac(ctx, m.db, bmcMac)
	if err != nil {
		return databaseError(err)
	}
	if exists {
		return internalError(fmt.Sprintf(
			"Switch %s already exists for BMC %s; NVOS password preingestion must finish before switch creation", switchID, bmcMac))
	}
	if m.componentManager == nil {
		return internalError("NVOS password rotation dependencies are unavailable")
	}
	return m.rotateSwitchNvosPasswordWith(ctx, m.componentManager, endpoint, bmcMac, state)
}

// startRackFirmware is start_rack_firmware with no rack firmware
// dependencies configured, which is the only configuration this port has:
// Core returns false there. The RMS compute-tray path is not ported.
func (m *Manager) startRackFirmware(context.Context, *explorermodel.ExploredEndpoint) (bool, error) {
	return false, nil
}

// waitForRackFirmware is wait_for_rack_firmware. An endpoint can only be in
// RackFirmwareUpdateWait if a Core instance with RMS support put it there;
// polling the RMS job is not ported, and the state is left untouched.
func (m *Manager) waitForRackFirmware(_ context.Context, endpoint *explorermodel.ExploredEndpoint) error {
	return internalError(fmt.Sprintf(
		"not ported to nico-go: preingestion-manager wait_for_rack_firmware (RMS compute-tray firmware job) for %s", endpoint.Address))
}
