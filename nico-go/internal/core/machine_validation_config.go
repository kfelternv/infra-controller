package core

import "fmt"

// MachineValidationConfig is the part of Core's runtime config the machine-validation RPCs read.
// The zero value is Core's default config.
type MachineValidationConfig struct {
	// MaxFindByIDs is `max_find_by_ids`: the most ids one find-by-ids
	// request may carry. 0 is Core's default, 100.
	MaxFindByIDs uint32
	// AttemptLogs is `machine_validation_config.attempt_logs`. nil is Core's
	// default: enabled, 16 KiB a chunk, 1 MiB an attempt.
	AttemptLogs *MachineValidationAttemptLogConfig
}

// MachineValidationAttemptLogConfig is MachineValidationAttemptLogConfig
// (crates/machine-controller/src/config/machine_validation.rs) without
// `retention`, which only the log cleanup task reads.
type MachineValidationAttemptLogConfig struct {
	// Enabled is whether attempt log chunks are stored at all.
	Enabled bool
	// MaxChunkBytes is the most UTF-8 bytes one chunk may hold.
	MaxChunkBytes uint64
	// MaxAttemptBytes is the most UTF-8 bytes stored for one attempt.
	MaxAttemptBytes uint64
}

// Hard ceilings shared with the database schema.
const (
	mvLogMaxChunkBytes   uint64 = 16 * 1024
	mvLogMaxAttemptBytes uint64 = 1024 * 1024
)

func (c MachineValidationConfig) mvMaxFindByIDs() int {
	if c.MaxFindByIDs == 0 {
		return 100
	}
	return int(c.MaxFindByIDs)
}

func (c MachineValidationConfig) mvAttemptLogs() MachineValidationAttemptLogConfig {
	if c.AttemptLogs == nil {
		return MachineValidationAttemptLogConfig{Enabled: true, MaxChunkBytes: mvLogMaxChunkBytes, MaxAttemptBytes: mvLogMaxAttemptBytes}
	}
	return *c.AttemptLogs
}

// mvValidate is MachineValidationAttemptLogConfig::validate; "" is Ok.
func (c MachineValidationAttemptLogConfig) mvValidate() string {
	if !c.Enabled {
		return ""
	}
	if c.MaxChunkBytes == 0 || c.MaxAttemptBytes == 0 {
		return "attempt-log limits must be greater than zero"
	}
	if c.MaxChunkBytes > c.MaxAttemptBytes {
		return "attempt-log max_chunk_bytes must not exceed max_attempt_bytes"
	}
	if c.MaxChunkBytes > mvLogMaxChunkBytes || c.MaxAttemptBytes > mvLogMaxAttemptBytes {
		return fmt.Sprintf("attempt-log limits must not exceed %d bytes per chunk or %d bytes per attempt", mvLogMaxChunkBytes, mvLogMaxAttemptBytes)
	}
	return ""
}
