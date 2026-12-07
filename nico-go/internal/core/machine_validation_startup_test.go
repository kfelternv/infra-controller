package core

import (
	"context"
	"testing"
)

// TestApplyMachineValidationConfigOnStartup drives apply_config_on_startup
// against the validation tests Core's migrations seed, in each selection
// mode, and reads the stored enabled flags back.
func TestApplyMachineValidationConfigOnStartup(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	enabled := func() map[string]bool {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, "SELECT test_id, is_enabled FROM machine_validation_tests WHERE plugin IS NULL")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			var on bool
			if err := rows.Scan(&id, &on); err != nil {
				t.Fatal(err)
			}
			out[id] = on
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := enabled()
	if len(before) < 2 {
		t.Fatalf("the migrations seeded %d validation tests, want at least 2", len(before))
	}
	var first, second string
	for id := range before {
		if first == "" || id < first {
			first = id
		}
	}
	for id := range before {
		if id != first && (second == "" || id < second) {
			second = id
		}
	}
	apply := func(cfg MachineValidationStartupConfig) map[string]bool {
		t.Helper()
		if err := s.ApplyMachineValidationConfigOnStartup(ctx, cfg); err != nil {
			t.Fatalf("ApplyMachineValidationConfigOnStartup(%+v): %v", cfg, err)
		}
		return enabled()
	}

	// EnableAll: every test on, except the one the config turns off.
	got := apply(MachineValidationStartupConfig{
		TestSelectionMode: MachineValidationTestSelectionEnableAll,
		Tests:             []MachineValidationTestConfig{{ID: first, Enable: false}},
	})
	for id, on := range got {
		if want := id != first; on != want {
			t.Errorf("EnableAll: %s is_enabled = %v, want %v", id, on, want)
		}
	}

	// Default: only the listed test changes.
	got = apply(MachineValidationStartupConfig{
		TestSelectionMode: MachineValidationTestSelectionDefault,
		Tests:             []MachineValidationTestConfig{{ID: first, Enable: true}, {ID: "no-such-test", Enable: true}},
	})
	for id, on := range got {
		if !on {
			t.Errorf("Default: %s is_enabled = false, want every test enabled", id)
		}
	}

	// The empty mode is Default; without tests it changes nothing.
	got = apply(MachineValidationStartupConfig{})
	for id, on := range got {
		if !on {
			t.Errorf("empty config: %s is_enabled = false, want unchanged", id)
		}
	}

	// DisableAll: every test off, except the one the config turns on.
	got = apply(MachineValidationStartupConfig{
		TestSelectionMode: MachineValidationTestSelectionDisableAll,
		Tests:             []MachineValidationTestConfig{{ID: second, Enable: true}},
	})
	for id, on := range got {
		if want := id == second; on != want {
			t.Errorf("DisableAll: %s is_enabled = %v, want %v", id, on, want)
		}
	}

	// Leave the shared test database as the migrations seeded it.
	var restore []MachineValidationTestConfig
	for id, on := range before {
		restore = append(restore, MachineValidationTestConfig{ID: id, Enable: on})
	}
	got = apply(MachineValidationStartupConfig{Tests: restore})
	for id, on := range got {
		if on != before[id] {
			t.Errorf("restore: %s is_enabled = %v, want %v", id, on, before[id])
		}
	}

	if _, err := ParseMachineValidationTestSelectionMode("enableall"); err == nil ||
		err.Error() != "unknown variant `enableall`, expected one of `Default`, `EnableAll`, `DisableAll`" {
		t.Errorf("ParseMachineValidationTestSelectionMode(enableall) error = %v", err)
	}
}
