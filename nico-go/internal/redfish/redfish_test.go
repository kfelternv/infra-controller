package redfish

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeBMC behaves like machine-a-tron's BMC mock for the calls PowerOn makes:
// it routes by Host header, refuses everything until the factory password is
// changed, and rejects "On" for a host that is already on.
type fakeBMC struct {
	mu       sync.Mutex
	password string
	rotated  bool
	on       bool
	hosts    []string
}

func (b *fakeBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hosts = append(b.hosts, r.Host)
	_, password, _ := r.BasicAuth()
	if password != b.password {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == "/redfish/v1/AccountService/Accounts/root":
		var body struct{ Password string }
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		b.password, b.rotated = body.Password, true
	case !b.rotated:
		w.WriteHeader(http.StatusForbidden)
	case r.URL.Path == "/redfish/v1/Systems":
		_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/System.Embedded.1"}]}`))
	case r.URL.Path == "/redfish/v1/Systems/System.Embedded.1/Actions/ComputerSystem.Reset":
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"ResetType":"On"`) || b.on {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.on = true
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestPowerOnThroughProxy(t *testing.T) {
	bmc := &fakeBMC{password: "factory_password"}
	server := httptest.NewTLSServer(bmc)
	defer server.Close()
	client := New(strings.TrimPrefix(server.URL, "https://"), "site-password")

	if err := client.PowerOn(context.Background(), "10.0.0.42", "root", "factory_password"); err != nil {
		t.Fatal(err)
	}
	if !bmc.on || bmc.password != "site-password" {
		t.Fatalf("on=%v password=%q, want the host on and the factory password replaced", bmc.on, bmc.password)
	}
	for _, host := range bmc.hosts {
		if host != "10.0.0.42" {
			t.Fatalf("request sent with Host %q, want the BMC address so the mock can route it", host)
		}
	}
	// A second power-on finds the host on and must use the rotated password.
	if err := client.PowerOn(context.Background(), "10.0.0.42", "root", "factory_password"); err != nil {
		t.Fatalf("power on a host that is already on: %v", err)
	}
}

func TestPowerOnReportsFailure(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	client := New(strings.TrimPrefix(server.URL, "https://"), "site-password")
	if err := client.PowerOn(context.Background(), "10.0.0.42", "root", "factory_password"); err == nil {
		t.Fatal("PowerOn succeeded against a BMC that answers 500")
	}
}
