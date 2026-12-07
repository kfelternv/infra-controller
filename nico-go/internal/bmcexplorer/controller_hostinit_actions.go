package bmcexplorer

// Additions the HostInit states of the machine controller need.

// IsUnreachable is `matches!(err, PlatformError::Unreachable)`.
func (e *ActionError) IsUnreachable() bool {
	return e.Kind != ActionErrUnported && e.platform != nil && e.platform.kind == platUnreachable
}
