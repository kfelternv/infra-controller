// Package harness starts a nico-go site with its gRPC and REST servers on
// loopback TCP, for tests and benchmarks.
package harness

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/NVIDIA/infra-controller/nico-go/internal/fleet"
	"github.com/NVIDIA/infra-controller/nico-go/internal/grpcapi"
	"github.com/NVIDIA/infra-controller/nico-go/internal/restapi"
	"github.com/NVIDIA/infra-controller/nico-go/internal/site"
)

// Site IDs the REST API is started with.
const (
	SiteID      = "11111111-1111-4111-8111-111111111111"
	ProviderOrg = "provider-org"
	TenantOrg   = "tenant-org"
)

// Stack is a running site.
type Stack struct {
	Site    *site.Site
	Forge   pb.ForgeClient
	RESTURL string
	close   func()
}

// Start runs a site and its servers. Close stops them.
func Start() (*Stack, error) {
	s := site.New(site.Config{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	server := grpc.NewServer(grpc.MaxRecvMsgSize(64<<20), grpc.MaxSendMsgSize(64<<20))
	pb.RegisterForgeServer(server, grpcapi.New(s))
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient(listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		server.Stop()
		return nil, err
	}
	rest := httptest.NewServer(restapi.New(s, SiteID, ProviderOrg))
	return &Stack{
		Site: s, Forge: pb.NewForgeClient(conn), RESTURL: rest.URL,
		close: func() {
			rest.Close()
			_ = conn.Close()
			server.Stop()
		},
	}, nil
}

// Close stops the servers.
func (s *Stack) Close() { s.close() }

// BringUp registers the racks of hosts [0, n) and brings every host to
// Ready, workers hosts at a time. It returns the hosts.
func (s *Stack) BringUp(ctx context.Context, n, workers int) ([]*fleet.Host, error) {
	for rack := range (n + fleet.HostsPerRack - 1) / fleet.HostsPerRack {
		if err := fleet.RegisterRack(ctx, s.Forge, rack); err != nil {
			return nil, err
		}
	}
	hosts := make([]*fleet.Host, n)
	next := make(chan int)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				h := fleet.NewHost(i)
				hosts[i] = h
				if err := h.BringUp(ctx, s.Forge); err != nil {
					select {
					case errs <- err:
					default:
					}
				}
			}
		}()
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
	select {
	case err := <-errs:
		return nil, err
	default:
	}
	return hosts, nil
}

// Request returns a REST request for path under org, with a bearer token.
func (s *Stack) Request(method, org, path string, body any) (*http.Request, error) {
	return newRequest(method, s.RESTURL+"/v2/org/"+org+"/nico/"+path, body)
}
