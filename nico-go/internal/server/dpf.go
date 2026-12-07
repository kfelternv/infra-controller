package server

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/dpf"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinecontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/rackcontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// The Kubernetes API server the DPF SDK talks to. Core's kube client takes
// it from the pod's service account or a kubeconfig; this port reads the
// pod's service account, or these variables when dpfKubeURLEnv is set (a
// kubeconfig is not read).
const (
	dpfKubeURLEnv        = "NICO_GO_KUBERNETES_URL"
	dpfKubeTokenFileEnv  = "NICO_GO_KUBERNETES_TOKEN_FILE"
	dpfKubeCAFileEnv     = "NICO_GO_KUBERNETES_CA_FILE"
	dpfKubeClientCertEnv = "NICO_GO_KUBERNETES_CLIENT_CERT_FILE"
	dpfKubeClientKeyEnv  = "NICO_GO_KUBERNETES_CLIENT_KEY_FILE"
)

// dpfBmcSecretRetryInterval is the with_bmc_secret_retry_interval of
// initialize_dpf_resources (setup.rs:1418).
const dpfBmcSecretRetryInterval = 60 * time.Second

// dpfKubeClientConfig is the explicit configuration of the variables above,
// or the pod's service account.
func dpfKubeClientConfig() (dpf.ClientConfig, error) {
	if url := os.Getenv(dpfKubeURLEnv); url != "" {
		return dpf.ClientConfig{
			BaseURL:        url,
			TokenFile:      os.Getenv(dpfKubeTokenFileEnv),
			CAFile:         os.Getenv(dpfKubeCAFileEnv),
			ClientCertFile: os.Getenv(dpfKubeClientCertEnv),
			ClientKeyFile:  os.Getenv(dpfKubeClientKeyEnv),
		}, nil
	}
	return dpf.InClusterConfig()
}

// dpfInitSiteConfig is what Core's DPF initialization reads from the site
// configuration. `[vmaas_config]` and the service VPC keys of `[dpu_config]`
// are not keys of this port's config, so they are at Core's defaults.
//
// BuildHelmVersion and BuildImageTag are compile-time values of a Core
// binary (CARBIDE_BUILD_HELM_VERSION, CARBIDE_BUILD_GIT_TAG); here they are
// read from the environment of the process.
func (c *Config) dpfInitSiteConfig() *dpf.InitSiteConfig {
	out := dpf.DefaultInitSiteConfig()
	if c.Dpf != nil {
		out.Dpf = *c.Dpf
	}
	if c.DpuConfig != nil && c.DpuConfig.NumOfVfs != nil {
		out.NumOfVfs = *c.DpuConfig.NumOfVfs
	}
	if n := c.NodeAuth; n != nil {
		// NodeAuthConfig::fmds_use_node_tokens (cfg/file.rs:3234)
		out.FmdsUseNodeTokens = deref(n.FmdsUseNodeTokens, n.Enabled)
	}
	out.BuildHelmVersion = os.Getenv("CARBIDE_BUILD_HELM_VERSION")
	out.BuildImageTag = os.Getenv("CARBIDE_BUILD_GIT_TAG")
	return out
}

// initializeDpfSdk is initialize_dpf_sdk (setup.rs:1218) with
// initialize_dpf_resources (setup.rs:1267) up to the SDK and its startup
// objects: nil when DPF is disabled. The DPU watcher starts with the machine
// controller (dpfOperations).
//
// Not ported: the validations Core runs with DPF disabled
// (validate_service_interface_scoping, validate_service_vpc_slots), whose
// settings this port's config does not accept or does not build; and
// reconcile_platform_service_vpc_ipv4, which the DPF initialization refuses
// as not ported when the configuration asks for it.
func initializeDpfSdk(ctx context.Context, cfg *Config, pool *sql.DB, credentials secrets.CredentialReader, localV0Authoritative bool) (*dpf.SDK, error) {
	if !cfg.dpfEnabled() {
		slog.Warn("iPXE provisioning strategy (internally) is deprecated; enable DPF management for DPUs to migrate",
			"docs", "https://docs.nvidia.com/infra-controller/documentation/getting-started/installation-options/dpf-setup")
		return nil, nil
	}
	site := cfg.dpfInitSiteConfig()
	slog.Info("Initializing DPF SDK", "deployments", []string{"bf3", "bf3_gb200"})
	// Core validates the whole configuration before it writes the shared
	// BMC Secret.
	if err := site.Validate(); err != nil {
		return nil, err
	}
	clientConfig, err := dpfKubeClientConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize DPF SDK: kubernetes client: %w", err)
	}
	client, err := dpf.NewClient(clientConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize DPF SDK: %w", err)
	}
	if err := dpf.RejectUnscopedInitializationWithScopedInterfaces(ctx, client, dpf.Namespace); err != nil {
		return nil, err
	}
	sdk, err := dpf.Build(ctx, dpf.BuildOptions{
		Client: client,
		Labeler: &dpf.Labeler{
			NodeLabelKey:         site.Bf3NodeLabelKey(),
			DeploymentTypeLabels: dpf.BuildDeploymentTypeLabels(site),
		},
		PasswordProvider:       machinecontroller.NewDpfBmcPasswordProvider(credentials, pool, localV0Authoritative),
		BmcSecretRetryInterval: dpfBmcSecretRetryInterval,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize DPF SDK: %w", err)
	}
	if err := sdk.InitializeResources(ctx, site); err != nil {
		return nil, err
	}
	return sdk, nil
}

// dpfOperations is the DpfSdkOps::new of initialize_dpf_resources
// (setup.rs:1457): the machine controller's DPF operations with the DPU
// watcher, which runs until ctx is done. A nil sdk is Core's `None`.
func dpfOperations(ctx context.Context, sdk *dpf.SDK, pool *sql.DB, credentials secrets.CredentialReader) machinecontroller.DpfOperations {
	if sdk == nil {
		return nil
	}
	return machinecontroller.NewDpfSdkOps(ctx, sdk, pool, credentials)
}

// rackProfileProductFamilies is the product_family of every rack profile,
// by profile id, for the DPF deployment selection
// (dpf/deployment.rs host_product_family). A profile without one is in the
// map with an empty value.
func (c *Config) rackProfileProductFamilies() (map[string]string, error) {
	profiles := rackcontroller.DefaultRackProfiles()
	if c.RackProfiles != nil {
		parsed, err := rackcontroller.ParseRackProfiles(c.RackProfiles)
		if err != nil {
			return nil, err
		}
		profiles = parsed
	}
	out := make(map[string]string, len(profiles))
	for id, profile := range profiles {
		out[id] = deref(profile.ProductFamily, "")
	}
	return out, nil
}
