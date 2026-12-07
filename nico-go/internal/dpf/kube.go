// Package dpf is the port of Core's DPF SDK (crates/dpf): the Kubernetes
// side of DPU provisioning through the DOCA Platform Framework operator.
//
// kube.go is a Kubernetes API client on the standard library only. It does
// what crates/dpf/src/repository/kube.rs asks of the kube crate: get, create,
// JSON merge patch, server-side apply, list, delete with preconditions and a
// watch stream.
package dpf

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The in-cluster service account files and environment variables
// (kube::Config::incluster).
const (
	inClusterTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	inClusterCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	inClusterHostEnv   = "KUBERNETES_SERVICE_HOST"
	inClusterPortEnv   = "KUBERNETES_SERVICE_PORT"
)

// Resource names one Kubernetes resource type. Group is empty for the core
// group (served under /api/v1).
type Resource struct {
	Group   string
	Version string
	Plural  string
	Kind    string
}

// APIVersion is the `apiVersion` of objects of this resource.
func (r Resource) APIVersion() string {
	if r.Group == "" {
		return r.Version
	}
	return r.Group + "/" + r.Version
}

// The resources the DPF SDK touches. Groups, versions and plurals are those
// of the CRDs in crates/dpf/crds.
var (
	ResourceDPU                     = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "dpus", "DPU"}
	ResourceDPUDevice               = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "dpudevices", "DPUDevice"}
	ResourceDPUNode                 = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "dpunodes", "DPUNode"}
	ResourceDPUNodeMaintenance      = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "dpunodemaintenances", "DPUNodeMaintenance"}
	ResourceBFB                     = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "bfbs", "BFB"}
	ResourceBlueFieldSoftware       = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "bluefieldsoftwares", "BlueFieldSoftware"}
	ResourceDPUFlavor               = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "dpuflavors", "DPUFlavor"}
	ResourceDPUFlavorTemplate       = Resource{"provisioning.dpu.nvidia.com", "v1alpha1", "dpuflavortemplates", "DPUFlavorTemplate"}
	ResourceDPUDeployment           = Resource{"svc.dpu.nvidia.com", "v1alpha1", "dpudeployments", "DPUDeployment"}
	ResourceDPUServiceTemplate      = Resource{"svc.dpu.nvidia.com", "v1alpha1", "dpuservicetemplates", "DPUServiceTemplate"}
	ResourceDPUServiceConfiguration = Resource{"svc.dpu.nvidia.com", "v1alpha1", "dpuserviceconfigurations", "DPUServiceConfiguration"}
	ResourceDPUServiceNAD           = Resource{"svc.dpu.nvidia.com", "v1alpha1", "dpuservicenads", "DPUServiceNAD"}
	ResourceDPUServiceInterface     = Resource{"svc.dpu.nvidia.com", "v1alpha1", "dpuserviceinterfaces", "DPUServiceInterface"}
	ResourceDPFOperatorConfig       = Resource{"operator.dpu.nvidia.com", "v1alpha1", "dpfoperatorconfigs", "DPFOperatorConfig"}
	ResourceSecret                  = Resource{"", "v1", "secrets", "Secret"}
	ResourceConfigMap               = Resource{"", "v1", "configmaps", "ConfigMap"}
)

// ClientConfig says how to reach an API server. BaseURL is required; the
// rest is optional.
type ClientConfig struct {
	// BaseURL is the API server, for example "https://10.0.0.1:443".
	BaseURL string
	// Token is a bearer token. TokenFile, when set, is read for every
	// request instead, because a projected service account token rotates.
	Token     string
	TokenFile string
	// CAData or CAFile is the PEM bundle the server certificate must chain
	// to. Neither set: the system roots.
	CAData []byte
	CAFile string
	// ClientCertFile and ClientKeyFile are a PEM client certificate for
	// mutual TLS.
	ClientCertFile string
	ClientKeyFile  string
	// ClientCertData and ClientKeyData are the same as PEM bytes.
	ClientCertData []byte
	ClientKeyData  []byte
	// Timeout bounds every request except a watch. Zero: 30 seconds.
	Timeout time.Duration
}

// Client is a Kubernetes API client.
type Client struct {
	base      *url.URL
	token     string
	tokenFile string
	http      *http.Client
	// watchHTTP has no overall timeout: a watch is a long-lived response.
	watchHTTP *http.Client
}

// InClusterConfig is the configuration of a pod's service account
// (kube::Config::incluster): the API server of KUBERNETES_SERVICE_HOST and
// KUBERNETES_SERVICE_PORT, the mounted token and the mounted CA.
func InClusterConfig() (ClientConfig, error) {
	host, port := os.Getenv(inClusterHostEnv), os.Getenv(inClusterPortEnv)
	if host == "" || port == "" {
		return ClientConfig{}, fmt.Errorf("not running in a Kubernetes pod: %s and %s must be set", inClusterHostEnv, inClusterPortEnv)
	}
	if _, err := os.Stat(inClusterTokenFile); err != nil {
		return ClientConfig{}, fmt.Errorf("service account token: %w", err)
	}
	return ClientConfig{
		BaseURL:   "https://" + net.JoinHostPort(host, port),
		TokenFile: inClusterTokenFile,
		CAFile:    inClusterCAFile,
	}, nil
}

// NewClient builds a client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("kubernetes client: base URL is required")
	}
	base, err := url.Parse(strings.TrimRight(cfg.BaseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("kubernetes client: base URL: %w", err)
	}
	if base.Scheme != "https" && base.Scheme != "http" {
		return nil, fmt.Errorf("kubernetes client: base URL %q must be http or https", cfg.BaseURL)
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	caData := cfg.CAData
	if len(caData) == 0 && cfg.CAFile != "" {
		if caData, err = os.ReadFile(cfg.CAFile); err != nil {
			return nil, fmt.Errorf("kubernetes client: CA: %w", err)
		}
	}
	if len(caData) > 0 {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(caData) {
			return nil, errors.New("kubernetes client: CA bundle holds no certificate")
		}
		tlsConfig.RootCAs = roots
	}
	certData, keyData := cfg.ClientCertData, cfg.ClientKeyData
	if len(certData) == 0 && cfg.ClientCertFile != "" {
		if certData, err = os.ReadFile(cfg.ClientCertFile); err != nil {
			return nil, fmt.Errorf("kubernetes client: client certificate: %w", err)
		}
		if keyData, err = os.ReadFile(cfg.ClientKeyFile); err != nil {
			return nil, fmt.Errorf("kubernetes client: client key: %w", err)
		}
	}
	if len(certData) > 0 {
		cert, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			return nil, fmt.Errorf("kubernetes client: client certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       tlsConfig,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &Client{
		base:      base,
		token:     cfg.Token,
		tokenFile: cfg.TokenFile,
		http:      &http.Client{Transport: transport, Timeout: timeout},
		watchHTTP: &http.Client{Transport: transport},
	}, nil
}

// APIError is a Kubernetes Status failure (kube::Error::Api).
type APIError struct {
	Code    int    `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

// Error follows the Display of kube::Error::Api, "ApiError: <message>:
// <reason>". The kube crate appends a debug rendering of the whole response
// after it; that part is not reproduced.
func (e *APIError) Error() string {
	return fmt.Sprintf("ApiError: %s: %s", e.Message, e.Reason)
}

// IsNotFound is Status::is_not_found.
func (e *APIError) IsNotFound() bool { return e.Code == http.StatusNotFound }

// IsAlreadyExists is Status::is_already_exists.
func (e *APIError) IsAlreadyExists() bool {
	return e.Code == http.StatusConflict && e.Reason == "AlreadyExists"
}

// IsConflict is Status::is_conflict.
func (e *APIError) IsConflict() bool {
	return e.Code == http.StatusConflict && e.Reason == "Conflict"
}

// asAPIError returns the API error in err's chain.
func asAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr, true
	}
	return nil, false
}

// Preconditions are delete preconditions (kube::api::Preconditions).
type Preconditions struct {
	UID             string `json:"uid,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

func (c *Client) path(res Resource, namespace, name string, sub ...string) string {
	var b strings.Builder
	if res.Group == "" {
		b.WriteString("/api/" + res.Version)
	} else {
		b.WriteString("/apis/" + res.Group + "/" + res.Version)
	}
	if namespace != "" {
		b.WriteString("/namespaces/" + url.PathEscape(namespace))
	}
	b.WriteString("/" + res.Plural)
	if name != "" {
		b.WriteString("/" + url.PathEscape(name))
	}
	for _, s := range sub {
		b.WriteString("/" + s)
	}
	return b.String()
}

func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, contentType string, body any) (*http.Request, error) {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	u.RawQuery = query.Encode()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	token := c.token
	if c.tokenFile != "" {
		data, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return nil, fmt.Errorf("service account token: %w", err)
		}
		token = strings.TrimSpace(string(data))
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

// responseError turns a non-2xx response into an APIError.
func responseError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	apiErr := &APIError{}
	if err := json.Unmarshal(data, apiErr); err != nil || apiErr.Code == 0 {
		apiErr = &APIError{Code: resp.StatusCode, Status: "Failure", Message: strings.TrimSpace(string(data)), Reason: http.StatusText(resp.StatusCode)}
	}
	return apiErr
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, contentType string, body, out any) error {
	req, err := c.newRequest(ctx, method, path, query, contentType, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("kubernetes %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("kubernetes %s %s: decode response: %w", method, path, err)
	}
	return nil
}

// Get reads one object into out. found is false, with no error, when the
// object does not exist (kube's Api::get_opt).
func (c *Client) Get(ctx context.Context, res Resource, namespace, name string, out any) (found bool, err error) {
	err = c.do(ctx, http.MethodGet, c.path(res, namespace, name), nil, "", nil, out)
	if apiErr, ok := asAPIError(err); ok && apiErr.IsNotFound() {
		return false, nil
	}
	return err == nil, err
}

// Create posts obj (Api::create with default PostParams). out, when not nil,
// receives the created object.
func (c *Client) Create(ctx context.Context, res Resource, namespace string, obj, out any) error {
	return c.do(ctx, http.MethodPost, c.path(res, namespace, ""), nil, "application/json", obj, out)
}

// MergePatch applies a JSON merge patch (Patch::Merge with default
// PatchParams).
func (c *Client) MergePatch(ctx context.Context, res Resource, namespace, name string, patch any) error {
	return c.do(ctx, http.MethodPatch, c.path(res, namespace, name), nil, "application/merge-patch+json", patch, nil)
}

// MergePatchStatus applies a JSON merge patch to the status subresource
// (Api::patch_status).
func (c *Client) MergePatchStatus(ctx context.Context, res Resource, namespace, name string, patch any) error {
	return c.do(ctx, http.MethodPatch, c.path(res, namespace, name, "status"), nil, "application/merge-patch+json", patch, nil)
}

// Apply is a server-side apply (Patch::Apply with
// PatchParams::apply(fieldManager), forced when force is set). obj must
// carry apiVersion, kind and metadata.name.
func (c *Client) Apply(ctx context.Context, res Resource, namespace, name string, obj any, fieldManager string, force bool) error {
	query := url.Values{"fieldManager": {fieldManager}}
	if force {
		query.Set("force", "true")
	}
	return c.do(ctx, http.MethodPatch, c.path(res, namespace, name), query, "application/apply-patch+yaml", obj, nil)
}

// List reads the objects of a namespace into out, a struct with an `items`
// field. labelSelector may be empty.
func (c *Client) List(ctx context.Context, res Resource, namespace, labelSelector string, out any) error {
	query := url.Values{}
	if labelSelector != "" {
		query.Set("labelSelector", labelSelector)
	}
	return c.do(ctx, http.MethodGet, c.path(res, namespace, ""), query, "", nil, out)
}

// Delete deletes one object (Api::delete). preconditions may be nil.
func (c *Client) Delete(ctx context.Context, res Resource, namespace, name string, preconditions *Preconditions) error {
	var body any
	if preconditions != nil {
		body = map[string]any{
			"kind":          "DeleteOptions",
			"apiVersion":    "v1",
			"preconditions": preconditions,
		}
	}
	return c.do(ctx, http.MethodDelete, c.path(res, namespace, name), nil, "application/json", body, nil)
}

// WatchEvent is one line of a watch stream.
type WatchEvent struct {
	// Type is ADDED, MODIFIED, DELETED, BOOKMARK or ERROR.
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

// ErrWatchExpired reports that the resource version a watch started from is
// too old (HTTP 410 Gone): list again and watch from the new version.
var ErrWatchExpired = errors.New("kubernetes watch: resource version expired")

// Watch streams the changes of a namespace's objects from resourceVersion
// and calls handle for each event until the stream ends, handle returns an
// error or ctx is done. A stream the server closes returns nil.
func (c *Client) Watch(ctx context.Context, res Resource, namespace, labelSelector, resourceVersion string, handle func(WatchEvent) error) error {
	query := url.Values{"watch": {"true"}, "allowWatchBookmarks": {"true"}}
	if labelSelector != "" {
		query.Set("labelSelector", labelSelector)
	}
	if resourceVersion != "" {
		query.Set("resourceVersion", resourceVersion)
	}
	path := c.path(res, namespace, "")
	req, err := c.newRequest(ctx, http.MethodGet, path, query, "", nil)
	if err != nil {
		return err
	}
	resp, err := c.watchHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("kubernetes watch %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return ErrWatchExpired
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(resp)
	}
	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var event WatchEvent
			if jsonErr := json.Unmarshal(line, &event); jsonErr != nil {
				return fmt.Errorf("kubernetes watch %s: decode event: %w", path, jsonErr)
			}
			if event.Type == "ERROR" {
				apiErr := &APIError{}
				_ = json.Unmarshal(event.Object, apiErr)
				if apiErr.Code == http.StatusGone {
					return ErrWatchExpired
				}
				return apiErr
			}
			if handleErr := handle(event); handleErr != nil {
				return handleErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("kubernetes watch %s: %w", path, err)
		}
	}
}
