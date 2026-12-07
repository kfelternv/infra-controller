// Package bmcexplorer ports the part of NICo Core's site explorer that crawls
// one BMC over Redfish and produces an endpoint exploration report:
// crates/bmc-explorer, the report/credential paths of crates/site-explorer
// (redfish.rs, bmc_endpoint_explorer.rs, credentials.rs), the libredfish
// account path of crates/bmc-backend, and the two Redfish client pools of
// crates/redfish.
package bmcexplorer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// HostPortPair is carbide_utils::HostPortPair, the type of Core's
// `site_explorer.bmc_proxy` override. At least one of Host and Port is set.
type HostPortPair struct {
	Host    string
	HasHost bool
	Port    uint16
	HasPort bool
}

// ProxySetting is Core's `dynamic_settings.bmc_proxy`
// (`Arc<ArcSwap<Option<HostPortPair>>>`): the `site_explorer.bmc_proxy`
// override as SetDynamicConfig can replace it while the server runs. The
// zero value is no override.
type ProxySetting struct{ value atomic.Pointer[HostPortPair] }

// NewProxySetting returns a setting holding initial (nil for none).
func NewProxySetting(initial *HostPortPair) *ProxySetting {
	s := &ProxySetting{}
	s.Store(initial)
	return s
}

// Load returns the current override, nil for none.
func (s *ProxySetting) Load() *HostPortPair { return s.value.Load() }

// Store replaces the override; nil removes it.
func (s *ProxySetting) Store(proxy *HostPortPair) { s.value.Store(proxy) }

// currentProxy is the override a client is built with: the dynamic setting
// when there is one, else the fixed value.
func currentProxy(fixed *HostPortPair, dynamic *ProxySetting) *HostPortPair {
	if dynamic != nil {
		return dynamic.Load()
	}
	return fixed
}

// HostOnly, PortOnly and HostAndPort build the three Rust variants.
func HostOnly(host string) *HostPortPair { return &HostPortPair{Host: host, HasHost: true} }
func PortOnly(port uint16) *HostPortPair { return &HostPortPair{Port: port, HasPort: true} }
func HostAndPort(host string, port uint16) *HostPortPair {
	return &HostPortPair{Host: host, HasHost: true, Port: port, HasPort: true}
}

// ParseHostPortPair is HostPortPair::from_str: "host", ":port", "host:port",
// "[v6]", "[v6]:port". A scheme is rejected.
func ParseHostPortPair(s string) (*HostPortPair, error) {
	if strings.Contains(s, "://") {
		return nil, errors.New("URIs are not supported, expected host:port")
	}
	parsePort := func(p string) (uint16, error) {
		v, err := strconv.ParseUint(p, 10, 16)
		if err != nil {
			return 0, fmt.Errorf("invalid port %q", p)
		}
		return uint16(v), nil
	}
	if rest, ok := strings.CutPrefix(s, "["); ok {
		host, after, ok := strings.Cut(rest, "]")
		if !ok || host == "" {
			return nil, fmt.Errorf("invalid bracketed host %q", s)
		}
		if after == "" {
			return HostOnly(host), nil
		}
		p, ok := strings.CutPrefix(after, ":")
		if !ok {
			return nil, fmt.Errorf("invalid host:port %q", s)
		}
		port, err := parsePort(p)
		if err != nil {
			return nil, err
		}
		return HostAndPort(host, port), nil
	}
	if strings.Count(s, ":") > 1 {
		// An unbracketed IPv6 literal carries no port.
		if _, err := netip.ParseAddr(s); err == nil {
			return HostOnly(s), nil
		}
		return nil, fmt.Errorf("invalid host:port %q", s)
	}
	host, p, hasPort := strings.Cut(s, ":")
	switch {
	case !hasPort && host == "":
		return nil, errors.New("empty host:port")
	case !hasPort:
		return HostOnly(host), nil
	}
	port, err := parsePort(p)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return PortOnly(port), nil
	}
	return HostAndPort(host, port), nil
}

// bracketIPv6 is carbide_utils bracket_ipv6: an IPv6 literal gets brackets so
// it can sit in a URL authority.
func bracketIPv6(host string) string {
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() && !strings.Contains(host, "%") {
		return "[" + host + "]"
	}
	return host
}

// formatForwardedHostParameter is carbide_utils::redfish::
// format_forwarded_host_parameter: RFC 7239 wants a bracketed, quoted IPv6.
func formatForwardedHostParameter(host string) string {
	h := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if a, err := netip.ParseAddr(h); err == nil && a.Is6() {
		return `host="[` + a.String() + `]"`
	}
	return "host=" + host
}

// connectError marks a failure to establish the connection (TCP dial or TLS
// handshake). It is the Go counterpart of reqwest's `is_connect()`.
type connectError struct{ err error }

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

// newHTTPClient builds a client that, like both Rust pools, accepts any BMC
// certificate. connectTimeout bounds dial plus TLS handshake, timeout the
// whole request. sameOriginRedirects is nv-redfish-bmc-http's redirect
// policy; libredfish keeps reqwest's default (follow up to ten).
func newHTTPClient(connectTimeout, timeout time.Duration, sameOriginRedirects bool) *http.Client {
	dialer := &net.Dialer{Timeout: connectTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			raw, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, &connectError{err}
			}
			conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // Core does not verify BMC certificates.
			if err := conn.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, &connectError{err}
			}
			return conn, nil
		},
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
	client := &http.Client{Transport: transport, Timeout: timeout}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if sameOriginRedirects && (req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return client
}

// isConnectErr and isTimeoutErr are reqwest's is_connect()/is_timeout().
func isConnectErr(err error) bool {
	var ce *connectError
	return errors.As(err, &ce)
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// errSource renders the innermost cause, standing in for the `source()` Rust
// prints next to a reqwest error.
func errSource(err error) string {
	inner := err
	for {
		next := errors.Unwrap(inner)
		if next == nil {
			break
		}
		inner = next
	}
	if inner == err {
		return "None"
	}
	return inner.Error()
}

// Credentials is a BMC username and password.
type Credentials struct {
	Username string
	Password string
}

// endpoint is where one BMC's Redfish service is reached: the URL authority
// to connect to and the header that tells a BMC proxy (or the BMC mock) which
// BMC is meant.
type endpoint struct {
	// urlHost is ready for a URL authority (IPv6 bracketed).
	urlHost string
	port    uint16
	hasPort bool
	// forwarded is the `Forwarded` header value, empty when none is sent.
	forwarded string
}

func (e endpoint) authority() string {
	if e.hasPort {
		return e.urlHost + ":" + strconv.Itoa(int(e.port))
	}
	return e.urlHost
}

// libredfishEndpoint is RedfishClientPoolImpl::create_client's override
// handling: HostAndPort and HostOnly replace the host and add the
// `forwarded` header with the BMC's own host; PortOnly only swaps the port.
func libredfishEndpoint(bmc netip.AddrPort, proxy *HostPortPair) endpoint {
	host := bmc.Addr().String()
	e := endpoint{urlHost: bracketIPv6(host), port: bmc.Port(), hasPort: true}
	if proxy == nil {
		return e
	}
	if proxy.HasHost {
		e.urlHost = bracketIPv6(proxy.Host)
		e.forwarded = formatForwardedHostParameter(host)
	}
	if proxy.HasPort {
		e.port = proxy.Port
	}
	return e
}

// nvEndpoint is NvRedfishClientPool's build_bmc_url plus its header rule: the
// `Forwarded` header is sent whenever any proxy override is configured.
func nvEndpoint(bmc netip.AddrPort, proxy *HostPortPair) endpoint {
	host := bmc.Addr().String()
	e := endpoint{urlHost: bracketIPv6(host), port: bmc.Port(), hasPort: true}
	if proxy == nil {
		return e
	}
	if proxy.HasHost {
		e.urlHost = bracketIPv6(proxy.Host)
	}
	if proxy.HasPort {
		e.port = proxy.Port
	}
	e.forwarded = formatForwardedHostParameter(host)
	return e
}
