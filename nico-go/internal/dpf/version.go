package dpf

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// RequiredOperatorVersion is the `version` of helm-prereqs/dpf-versions.toml,
// which Core embeds (sdk/version.rs VERSION_MANIFEST). A Go module cannot
// embed a file outside its directory, so the value is repeated here;
// TestRequiredOperatorVersionMatchesManifest compares the two.
const RequiredOperatorVersion = "30.0.0"

// operatorVersionReadTimeout is OPERATOR_VERSION_READ_TIMEOUT
// (sdk/version.rs:16).
const operatorVersionReadTimeout = 10 * time.Second

// minPerDpuBmcCredentialsVersion is MIN_PER_DPU_BMC_CREDENTIALS_VERSION
// (sdk/version.rs:14).
var minPerDpuBmcCredentialsVersion = Version{Major: 26, Minor: 8, Patch: 0}

// Version is a semantic version (the semver crate's Version). Build metadata
// is parsed and ignored, as cmp_precedence ignores it.
type Version struct {
	Major, Minor, Patch uint64
	// Pre is the pre-release part, without the leading hyphen.
	Pre string
}

func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// ParseVersion is semver::Version::parse for MAJOR.MINOR.PATCH with optional
// -PRERELEASE and +BUILD.
func ParseVersion(s string) (Version, error) {
	var v Version
	rest := s
	if i := strings.IndexByte(rest, '+'); i >= 0 {
		if i == len(rest)-1 {
			return v, fmt.Errorf("empty identifier segment in build metadata")
		}
		rest = rest[:i]
	}
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		v.Pre = rest[i+1:]
		rest = rest[:i]
		if v.Pre == "" {
			return v, fmt.Errorf("empty identifier segment in pre-release identifier")
		}
		for _, ident := range strings.Split(v.Pre, ".") {
			if ident == "" {
				return v, fmt.Errorf("empty identifier segment in pre-release identifier")
			}
			for _, c := range ident {
				if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
					return v, fmt.Errorf("unexpected character %q in pre-release identifier", c)
				}
			}
		}
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("unexpected version format %q, expected MAJOR.MINOR.PATCH", s)
	}
	nums := make([]uint64, 3)
	for i, part := range parts {
		if part == "" {
			return v, fmt.Errorf("empty string, expected a semver version")
		}
		if len(part) > 1 && part[0] == '0' {
			return v, fmt.Errorf("invalid leading zero in version number %q", part)
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return v, fmt.Errorf("unexpected character in version number %q", part)
		}
		nums[i] = n
	}
	v.Major, v.Minor, v.Patch = nums[0], nums[1], nums[2]
	return v, nil
}

// ComparePrecedence is Version::cmp_precedence: -1, 0 or 1.
func (v Version) ComparePrecedence(o Version) int {
	for _, pair := range [][2]uint64{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.Pre == o.Pre:
		return 0
	case v.Pre == "":
		// A version without a pre-release is higher than one with.
		return 1
	case o.Pre == "":
		return -1
	}
	a, b := strings.Split(v.Pre, "."), strings.Split(o.Pre, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		an, aErr := strconv.ParseUint(a[i], 10, 64)
		bn, bErr := strconv.ParseUint(b[i], 10, 64)
		switch {
		case aErr == nil && bErr == nil:
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
		case aErr == nil:
			// Numeric identifiers are lower than alphanumeric ones.
			return -1
		case bErr == nil:
			return 1
		default:
			if c := strings.Compare(a[i], b[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// checkOperatorVersion is VersionRequirement::check_operator_version
// (sdk/version.rs:41).
func checkOperatorVersion(installed Version) error {
	required, err := ParseVersion(RequiredOperatorVersion)
	if err != nil {
		return ConfigError(fmt.Sprintf("invalid embedded DPF version manifest: %s", err))
	}
	if installed.ComparePrecedence(required) < 0 {
		return ConfigError(fmt.Sprintf(
			"installed DPF operator version %s is below the minimum %s required by NICo", installed, required))
	}
	return nil
}

// readOperatorVersion is read_operator_version (sdk/version.rs:71) over
// KubeRepository::get_version (repository/kube.rs:948).
func readOperatorVersion(ctx context.Context, client *Client, namespace string) (Version, error) {
	readCtx, cancel := context.WithTimeout(ctx, operatorVersionReadTimeout)
	defer cancel()
	var config struct {
		Status struct {
			Version *string `json:"version"`
		} `json:"status"`
	}
	// get_version uses Api::get, so a missing object is a Kubernetes 404.
	err := client.do(readCtx, "GET", client.path(ResourceDPFOperatorConfig, namespace, OperatorConfigName), nil, "", nil, &config)
	if err != nil {
		if readCtx.Err() != nil && ctx.Err() == nil {
			return Version{}, Timeout("read DPF operator version",
				fmt.Sprintf("startup lookup exceeded %d seconds", int(operatorVersionReadTimeout.Seconds())))
		}
		return Version{}, KubeError(err)
	}
	if config.Status.Version == nil {
		return Version{}, InvalidState(fmt.Sprintf("DPFOperatorConfig %s has no status.version", OperatorConfigName))
	}
	version := *config.Status.Version
	parsed, err := ParseVersion(strings.TrimPrefix(version, "v"))
	if err != nil {
		return Version{}, InvalidState(fmt.Sprintf(
			"DPFOperatorConfig %s has invalid status.version %q: %s", OperatorConfigName, version, err))
	}
	slog.Info("Cached installed DPF operator version", "version", parsed.String())
	return parsed, nil
}
