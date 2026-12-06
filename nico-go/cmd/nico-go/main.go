// Command nico-go runs NICo Core and NICo REST in one process on an
// in-memory database. It serves the Forge gRPC API that machine-a-tron, the
// site health probe and the scale-test runner use, and the REST API the
// runner and probe use, with no Postgres, Temporal or site agent.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/NVIDIA/infra-controller/nico-go/internal/grpcapi"
	"github.com/NVIDIA/infra-controller/nico-go/internal/metrics"
	"github.com/NVIDIA/infra-controller/nico-go/internal/redfish"
	"github.com/NVIDIA/infra-controller/nico-go/internal/restapi"
	"github.com/NVIDIA/infra-controller/nico-go/internal/site"
)

func main() {
	if err := run(); err != nil {
		slog.Error("nico-go stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		grpcAddr    = flag.String("grpc-listen", ":1079", "address of the Forge gRPC API")
		restAddr    = flag.String("rest-listen", ":8388", "address of the REST API, the token endpoint and /metrics")
		version     = flag.String("version", "nico-go-dev", "build version the Version RPC reports")
		dhcpPrefix  = flag.String("dhcp-prefix", "10.0.0.0/8", "pool every DHCP address comes from")
		siteID      = flag.String("site-id", "", "id of the site in the REST API (default: a new UUID)")
		providerOrg = flag.String("provider-org", "nico-go-provider", "org that owns the site in the REST API")
		bmcMode     = flag.String("bmc", "direct", "how hosts are powered on: direct (dial each BMC on 443), proxy (dial -bmc-proxy), or off")
		bmcProxy    = flag.String("bmc-proxy", "", "host:port all BMCs are reached through, with -bmc=proxy")
		bmcPassword = flag.String("bmc-site-password", "nico-go-site-password", "password that replaces a BMC's factory password")
		powerers    = flag.Int("bmc-workers", 64, "hosts powered on at once")
		tlsCert     = flag.String("tls-cert", "", "server certificate for gRPC and REST; plaintext when empty")
		tlsKey      = flag.String("tls-key", "", "server key")
		clientCA    = flag.String("tls-client-ca", "", "CA that gRPC client certificates must chain to; none required when empty")
	)
	flag.Parse()

	prefix, err := netip.ParsePrefix(*dhcpPrefix)
	if err != nil || !prefix.Addr().Is4() {
		return fmt.Errorf("-dhcp-prefix must be an IPv4 prefix: %q", *dhcpPrefix)
	}
	cfg := site.Config{Version: *version, DHCPPrefix: prefix, PowerWorkers: *powerers}
	switch *bmcMode {
	case "direct":
		cfg.Power = redfish.New("", *bmcPassword)
	case "proxy":
		if *bmcProxy == "" {
			return errors.New("-bmc=proxy needs -bmc-proxy")
		}
		cfg.Power = redfish.New(*bmcProxy, *bmcPassword)
	case "off":
	default:
		return fmt.Errorf("-bmc must be direct, proxy or off: %q", *bmcMode)
	}
	if *siteID == "" {
		*siteID = site.NewUUID()
	}

	var tlsConfig *tls.Config
	if *tlsCert != "" {
		cert, err := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
		if err != nil {
			return fmt.Errorf("load TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	s := site.New(cfg)
	go s.Run(ctx)
	registry := &metrics.Registry{}

	options := []grpc.ServerOption{
		grpc.UnaryInterceptor(registry.UnaryInterceptor),
		grpc.MaxRecvMsgSize(64 << 20),
		grpc.MaxSendMsgSize(64 << 20),
	}
	if tlsConfig != nil {
		grpcTLS := tlsConfig.Clone()
		if *clientCA != "" {
			pem, err := os.ReadFile(*clientCA)
			if err != nil {
				return fmt.Errorf("read client CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return errors.New("client CA holds no certificate")
			}
			grpcTLS.ClientCAs, grpcTLS.ClientAuth = pool, tls.RequireAndVerifyClientCert
		}
		options = append(options, grpc.Creds(credentials.NewTLS(grpcTLS)))
	}
	grpcServer := grpc.NewServer(options...)
	pb.RegisterForgeServer(grpcServer, grpcapi.New(s))
	grpcListener, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		return err
	}

	api := restapi.New(s, *siteID, *providerOrg)
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		api.ServeHTTP(rec, r)
		registry.Observe("REST "+r.Method, time.Since(start), rec.code >= 500)
	})
	// Client-credentials token endpoint: any client gets a token, since the
	// REST API only checks that a bearer token is present.
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": site.NewUUID(), "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		registry.Write(w, map[string]float64{
			"nico_go_machines": float64(s.MachineCount()),
			// The scale-test runner reads this Core series to check that the
			// API is alive. nico-go has no database pool; the value is constant.
			"carbide_db_pool_idle_conns": 1,
		})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	restServer := &http.Server{Addr: *restAddr, Handler: mux, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}

	slog.Info("nico-go started", "grpc", *grpcAddr, "rest", *restAddr, "site", *siteID, "bmc", *bmcMode, "tls", tlsConfig != nil)
	errs := make(chan error, 2)
	go func() { errs <- grpcServer.Serve(grpcListener) }()
	go func() {
		if tlsConfig != nil {
			errs <- restServer.ListenAndServeTLS("", "")
			return
		}
		errs <- restServer.ListenAndServe()
	}()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	grpcServer.GracefulStop()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return restServer.Shutdown(shutdown)
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
