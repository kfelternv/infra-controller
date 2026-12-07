package core

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
)

// MachineValidationTestSelectionMode is `machine_validation_config.test_selection_mode`:
// MachineValidationTestSelectionMode
// (crates/machine-controller/src/config/machine_validation.rs:24).
type MachineValidationTestSelectionMode string

// The variants keep Core's spelling; the empty string is the default,
// `Default`.
const (
	MachineValidationTestSelectionDefault    MachineValidationTestSelectionMode = "Default"
	MachineValidationTestSelectionEnableAll  MachineValidationTestSelectionMode = "EnableAll"
	MachineValidationTestSelectionDisableAll MachineValidationTestSelectionMode = "DisableAll"
)

// ParseMachineValidationTestSelectionMode is the serde decoding of the enum:
// the variant name, case-sensitive.
func ParseMachineValidationTestSelectionMode(value string) (MachineValidationTestSelectionMode, error) {
	switch mode := MachineValidationTestSelectionMode(value); mode {
	case MachineValidationTestSelectionDefault, MachineValidationTestSelectionEnableAll, MachineValidationTestSelectionDisableAll:
		return mode, nil
	}
	return "", fmt.Errorf("unknown variant `%s`, expected one of `Default`, `EnableAll`, `DisableAll`", value)
}

// MachineValidationTestConfig is one entry of `machine_validation_config.tests`:
// MachineValidationTestConfig (machine_validation.rs:192).
type MachineValidationTestConfig struct {
	ID     string
	Enable bool
}

// MachineValidationStartupConfig is the part of `[machine_validation_config]`
// apply_config_on_startup reads.
type MachineValidationStartupConfig struct {
	TestSelectionMode MachineValidationTestSelectionMode
	Tests             []MachineValidationTestConfig
}

// ApplyMachineValidationConfigOnStartup is
// handlers::machine_validation::apply_config_on_startup
// (crates/api-core/src/handlers/machine_validation.rs:1714), which setup.rs
// (:2881) runs once the controllers are started: it sets the enabled flag of
// the stored validation tests from `test_selection_mode` and `tests`. Plugin
// tests are never touched.
func (s *Server) ApplyMachineValidationConfigOnStartup(ctx context.Context, cfg MachineValidationStartupConfig) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// Get all tests from DB
		tests, err := machinedb.MachineValidationFindTests(ctx, tx, machinedb.MachineValidationTestsGetRequest{})
		if err != nil {
			return mvStatus(err)
		}
		// The first config entry for a test id decides (`.iter().find`).
		configured := func(id string) (enable, found bool) {
			for _, t := range cfg.Tests {
				if t.ID == id {
					return t.Enable, true
				}
			}
			return false, false
		}
		set := func(test *machinedb.MachineValidationTest, enable bool) error {
			_, err := machinedb.MachineValidationEnableDisableTest(ctx, tx, test.TestID, test.Version, enable, test.Verified, test.Plugin != nil)
			if err != nil {
				return mvStatus(err)
			}
			return nil
		}

		switch cfg.TestSelectionMode {
		case MachineValidationTestSelectionEnableAll, MachineValidationTestSelectionDisableAll:
			// Enables (disables) all tests in DB, but allows config overrides.
			all := cfg.TestSelectionMode == MachineValidationTestSelectionEnableAll
			message := "Setting test to state (DisableAll mode)"
			if all {
				message = "Setting test to state (EnableAll mode)"
			}
			for i := range tests {
				test := &tests[i]
				if test.Plugin != nil {
					continue
				}
				enable := all
				if override, found := configured(test.TestID); found {
					// If test is in config, use config's enable state
					enable = override
				}
				slog.Info(message, "test_id", test.TestID, "test_enable_state", enable)
				if err := set(test, enable); err != nil {
					return err
				}
			}
		default:
			// Default: only update tests specified in config. Each entry
			// updates the first stored non-plugin revision of its test.
			for _, testConfig := range cfg.Tests {
				for i := range tests {
					test := &tests[i]
					if test.TestID != testConfig.ID || test.Plugin != nil {
						continue
					}
					slog.Info("Updating test to state from config", "test_id", test.TestID, "enable", testConfig.Enable)
					if err := set(test, testConfig.Enable); err != nil {
						return err
					}
					break
				}
			}
		}
		return nil
	})
}
