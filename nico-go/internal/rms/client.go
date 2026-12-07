package rms

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/dynamicpb"
)

// The SPIFFE mount librms falls back to (client_config.rs:23-25).
const (
	spiffeCert = "/var/run/secrets/spiffe.io/tls.crt"
	spiffeKey  = "/var/run/secrets/spiffe.io/tls.key"
	spiffeCA   = "/var/run/secrets/spiffe.io/ca.crt"
)

// Config is the `[rms]` section as librms::client_config::RmsClientConfig::new
// takes it (crates/api-core/src/setup.rs:400), with the API URL.
type Config struct {
	APIURL     string
	RootCAPath *string
	ClientCert *string
	ClientKey  *string
	EnforceTLS bool
}

// Error is librms::RackManagerError. Exactly one field is set: Status for
// ApiInvocationError (a gRPC status from RMS or from the connection), TLS
// for TlsError (the TLS material could not be used).
type Error struct {
	Status *status.Status
	TLS    error
}

// Error is RackManagerError's Display, with tonic::Status's Display
// (tonic 0.14 status.rs:751) for the status.
func (e *Error) Error() string {
	if e.Status == nil {
		return "TLS client error: " + e.TLS.Error()
	}
	text := "code: '" + codeDescription(e.Status.Code()) + "'"
	if message := e.Status.Message(); message != "" {
		text += ", message: " + strconv.Quote(message)
	}
	return "The connection or API call to the Rack Manager server returned " + text
}

// Code is the status code of an ApiInvocationError; ok is false for a
// TlsError.
func (e *Error) Code() (code codes.Code, ok bool) {
	if e.Status == nil {
		return codes.OK, false
	}
	return e.Status.Code(), true
}

// CodeOf is the gRPC code of err when it is an ApiInvocationError.
func CodeOf(err error) (codes.Code, bool) {
	var e *Error
	if !errors.As(err, &e) {
		return codes.OK, false
	}
	return e.Code()
}

// IsTLSError says whether err is RackManagerError::TlsError.
func IsTLSError(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == nil
}

// codeDescription is tonic::Code::description (status.rs:135).
func codeDescription(code codes.Code) string {
	switch code {
	case codes.OK:
		return "The operation completed successfully"
	case codes.Canceled:
		return "The operation was cancelled"
	case codes.Unknown:
		return "Unknown error"
	case codes.InvalidArgument:
		return "Client specified an invalid argument"
	case codes.DeadlineExceeded:
		return "Deadline expired before operation could complete"
	case codes.NotFound:
		return "Some requested entity was not found"
	case codes.AlreadyExists:
		return "Some entity that we attempted to create already exists"
	case codes.PermissionDenied:
		return "The caller does not have permission to execute the specified operation"
	case codes.ResourceExhausted:
		return "Some resource has been exhausted"
	case codes.FailedPrecondition:
		return "The system is not in a state required for the operation's execution"
	case codes.Aborted:
		return "The operation was aborted"
	case codes.OutOfRange:
		return "Operation was attempted past the valid range"
	case codes.Unimplemented:
		return "Operation is not implemented or not supported"
	case codes.Internal:
		return "Internal error"
	case codes.Unavailable:
		return "The service is currently unavailable"
	case codes.DataLoss:
		return "Unrecoverable data loss or corruption"
	case codes.Unauthenticated:
		return "The request does not have valid authentication credentials"
	}
	return "Unknown error"
}

// API is librms::RmsApi as far as the ported component manager calls it.
type API interface {
	GetVersion(ctx context.Context) (*GetVersionResponse, error)
	GetJobStatus(ctx context.Context, request *GetJobStatusRequest) (*GetJobStatusResponse, error)
	UpdateSwitchSystemPassword(ctx context.Context, request *UpdateSwitchSystemPasswordRequest) (*UpdateSwitchSystemPasswordResponse, error)
	BatchGetNodeDeviceInfo(ctx context.Context, request *BatchGetNodeDeviceInfoRequest) (*BatchGetNodeDeviceInfoResponse, error)
	ConfigureSwitchCertificate(ctx context.Context, request *ConfigureSwitchCertificateRequest) (*ConfigureSwitchCertificateResponse, error)
	GetConfigureSwitchCertificateJobStatus(ctx context.Context, request *GetConfigureSwitchCertificateJobStatusRequest) (*GetConfigureSwitchCertificateJobStatusResponse, error)
	BatchDisableSwitchMtls(ctx context.Context, request *BatchDisableSwitchMtlsRequest) (*BatchDisableSwitchMtlsResponse, error)
	GetScaleUpFabricStatus(ctx context.Context, request *GetScaleUpFabricStatusRequest) (*GetScaleUpFabricStatusResponse, error)
	BatchGetScaleUpFabricServiceStatus(ctx context.Context, request *BatchGetScaleUpFabricServiceStatusRequest) (*BatchGetScaleUpFabricServiceStatusResponse, error)
	// ConfigureScaleUpFabricManagerV2 is
	// rack_manager_v2.RackManagerV2/ConfigureScaleUpFabricManager.
	ConfigureScaleUpFabricManagerV2(ctx context.Context, request *ConfigureScaleUpFabricManagerRequest) (*ConfigureScaleUpFabricManagerResponse, error)
}

// Client is librms::RackManagerApi over one grpc.ClientConn.
type Client struct {
	conn *grpc.ClientConn
	// tlsErr is the error of the TLS material when it could not be used
	// and TLS is enforced: every call returns it, as librms returns the
	// build error of its transport from every call.
	tlsErr error
}

var _ API = (*Client)(nil)

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// clientCertInfo is rms_client_cert_info (client_config.rs:61).
func clientCertInfo(clientCert, clientKey *string) (cert, key string, ok bool) {
	if clientCert != nil {
		if clientKey == nil {
			return "", "", false
		}
		return *clientCert, *clientKey, true
	}
	if exists(spiffeCert) && exists(spiffeKey) {
		return spiffeCert, spiffeKey, true
	}
	return "", "", false
}

// rootCAInfo is rms_root_ca_info (client_config.rs:86).
func rootCAInfo(rootCAPath *string) (string, bool) {
	if rootCAPath != nil && exists(*rootCAPath) {
		return *rootCAPath, true
	}
	if exists(spiffeCA) {
		return spiffeCA, true
	}
	return "", false
}

// transportCredentials is RmsClientConfig::new (client_config.rs:103) and the
// TLS part of RmsTlsClient::build_transport (client.rs:228): which
// credentials a URL and the TLS material give, or the error every call
// returns when TLS is enforced and the material cannot be used.
func transportCredentials(config Config, scheme string) (credentials.TransportCredentials, error) {
	certPath, keyPath, haveCert := clientCertInfo(config.ClientCert, config.ClientKey)
	rootPath, haveRoot := rootCAInfo(config.RootCAPath)
	enforce := config.EnforceTLS
	if enforce && (!haveCert || !haveRoot) {
		slog.Warn("TLS enforcing set but certs not provided, TLS enforcement will be disabled.")
		enforce = false
	}

	if scheme != "https" {
		// url was HTTP
		if enforce {
			return nil, fmt.Errorf("invalid HTTP URL %s: TLS is enforced", config.APIURL)
		}
		return insecure.NewCredentials(), nil
	}

	skipVerify := credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}) //nolint:gosec // librms's DummyTlsVerifier when TLS is not enforced

	// read_root_ca
	var roots *x509.CertPool
	var rootErr error
	if !haveRoot {
		rootErr = errors.New("no root CA specified or available")
	} else if pem, err := os.ReadFile(rootPath); err != nil {
		rootErr = fmt.Errorf("could not read root CA %s: %w", rootPath, err)
	} else {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			rootErr = fmt.Errorf("root CA %s holds no certificate", rootPath)
		}
	}
	if rootErr != nil {
		// no tls
		if enforce {
			return nil, rootErr
		}
		return skipVerify, nil
	}

	// read_client_cert
	if !haveCert {
		// no mtls (enforce is false here: it needs both)
		return credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}), nil
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		if enforce {
			return nil, fmt.Errorf("could not load client certificate %s: %w", certPath, err)
		}
		return credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}), nil
	}
	return credentials.NewTLS(&tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}), nil
}

// NewClient is librms::RmsClientPool::new followed by create_client
// (setup.rs:416): the client of the RMS at config.APIURL. Nothing is
// connected here; an RMS that is not up fails the calls, not the build. An
// API URL that does not parse is an error.
func NewClient(config Config) (*Client, error) {
	if _, err := descriptors(); err != nil {
		return nil, err
	}
	parsed, err := url.Parse(config.APIURL)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid RMS API URL %q", config.APIURL)
	}
	host := parsed.Host
	if parsed.Port() == "" {
		if parsed.Scheme == "https" {
			host += ":443"
		} else {
			host += ":80"
		}
	}

	creds, tlsErr := transportCredentials(config, parsed.Scheme)
	if tlsErr != nil {
		return &Client{tlsErr: tlsErr}, nil
	}
	conn, err := grpc.NewClient("passthrough:///"+host,
		grpc.WithTransportCredentials(creds),
		// client.rs:316-322: PING every 10 seconds, also when idle, and 15
		// seconds for the PONG.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time: 10 * time.Second, Timeout: 15 * time.Second, PermitWithoutStream: true,
		}),
		// connect_timeout (client_config.rs:128)
		grpc.WithConnectParams(grpc.ConnectParams{MinConnectTimeout: 10 * time.Second}),
	)
	if err != nil {
		return nil, fmt.Errorf("RMS client for %s: %w", config.APIURL, err)
	}
	return &Client{conn: conn}, nil
}

// Close closes the connection.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// call makes one unary RPC: request and response are pointers to the Go
// structs of the method's input and output messages.
func (c *Client) call(ctx context.Context, service, method string, request, response any) error {
	if c.tlsErr != nil {
		return &Error{TLS: c.tlsErr}
	}
	md, err := methodDescriptor(service, method)
	if err != nil {
		return &Error{Status: status.New(codes.Internal, err.Error())}
	}
	in, err := encode(md.Input(), reflect.ValueOf(request).Elem())
	if err != nil {
		return &Error{Status: status.New(codes.Internal, err.Error())}
	}
	out := dynamicpb.NewMessage(md.Output())
	if err := c.conn.Invoke(ctx, "/"+service+"/"+method, in, out); err != nil {
		return &Error{Status: status.Convert(err)}
	}
	if err := decode(out, reflect.ValueOf(response).Elem()); err != nil {
		return &Error{Status: status.New(codes.Internal, err.Error())}
	}
	return nil
}

func (c *Client) GetVersion(ctx context.Context) (*GetVersionResponse, error) {
	response := &GetVersionResponse{}
	if err := c.call(ctx, ServiceRackManager, "GetVersion", &GetVersionRequest{}, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) GetJobStatus(ctx context.Context, request *GetJobStatusRequest) (*GetJobStatusResponse, error) {
	response := &GetJobStatusResponse{}
	if err := c.call(ctx, ServiceRackManager, "GetJobStatus", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) UpdateSwitchSystemPassword(ctx context.Context, request *UpdateSwitchSystemPasswordRequest) (*UpdateSwitchSystemPasswordResponse, error) {
	response := &UpdateSwitchSystemPasswordResponse{}
	if err := c.call(ctx, ServiceRackManager, "UpdateSwitchSystemPassword", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) BatchGetNodeDeviceInfo(ctx context.Context, request *BatchGetNodeDeviceInfoRequest) (*BatchGetNodeDeviceInfoResponse, error) {
	response := &BatchGetNodeDeviceInfoResponse{}
	if err := c.call(ctx, ServiceRackManager, "BatchGetNodeDeviceInfo", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) ConfigureSwitchCertificate(ctx context.Context, request *ConfigureSwitchCertificateRequest) (*ConfigureSwitchCertificateResponse, error) {
	response := &ConfigureSwitchCertificateResponse{}
	if err := c.call(ctx, ServiceRackManager, "ConfigureSwitchCertificate", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) GetConfigureSwitchCertificateJobStatus(ctx context.Context, request *GetConfigureSwitchCertificateJobStatusRequest) (*GetConfigureSwitchCertificateJobStatusResponse, error) {
	response := &GetConfigureSwitchCertificateJobStatusResponse{}
	if err := c.call(ctx, ServiceRackManager, "GetConfigureSwitchCertificateJobStatus", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) BatchDisableSwitchMtls(ctx context.Context, request *BatchDisableSwitchMtlsRequest) (*BatchDisableSwitchMtlsResponse, error) {
	response := &BatchDisableSwitchMtlsResponse{}
	if err := c.call(ctx, ServiceRackManager, "BatchDisableSwitchMtls", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) GetScaleUpFabricStatus(ctx context.Context, request *GetScaleUpFabricStatusRequest) (*GetScaleUpFabricStatusResponse, error) {
	response := &GetScaleUpFabricStatusResponse{}
	if err := c.call(ctx, ServiceRackManager, "GetScaleUpFabricStatus", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) BatchGetScaleUpFabricServiceStatus(ctx context.Context, request *BatchGetScaleUpFabricServiceStatusRequest) (*BatchGetScaleUpFabricServiceStatusResponse, error) {
	response := &BatchGetScaleUpFabricServiceStatusResponse{}
	if err := c.call(ctx, ServiceRackManager, "BatchGetScaleUpFabricServiceStatus", request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) ConfigureScaleUpFabricManagerV2(ctx context.Context, request *ConfigureScaleUpFabricManagerRequest) (*ConfigureScaleUpFabricManagerResponse, error) {
	response := &ConfigureScaleUpFabricManagerResponse{}
	if err := c.call(ctx, ServiceRackManagerV2, "ConfigureScaleUpFabricManager", request, response); err != nil {
		return nil, err
	}
	return response, nil
}
