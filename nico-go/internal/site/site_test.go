package site

import (
	"context"
	"sync"
	"testing"
	"time"
)

type recordingPower struct {
	mu    sync.Mutex
	calls []string
	done  chan struct{}
}

func (p *recordingPower) PowerOn(_ context.Context, bmcIP, user, password string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, bmcIP+" "+user+" "+password)
	p.done <- struct{}{}
	return nil
}

// A host is powered on once its BMC has an address and an expected record,
// whichever arrives first, and only once.
func TestHostIsPoweredOnOnceLinked(t *testing.T) {
	for _, order := range []string{"dhcp first", "expected first"} {
		t.Run(order, func(t *testing.T) {
			power := &recordingPower{done: make(chan struct{}, 4)}
			s := New(Config{Power: power, PowerWorkers: 2})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go s.Run(ctx)

			expected := ExpectedMachine{BMCMac: "02:01:00:00:00:01", BMCUser: "root", BMCPassword: "factory_password", Serial: "SER1"}
			var lease Lease
			var err error
			if order == "dhcp first" {
				if lease, err = s.DiscoverDHCP("02:01:00:00:00:01", ""); err != nil {
					t.Fatal(err)
				}
				// An unrelated BMC must not be powered on.
				if _, err = s.DiscoverDHCP("02:01:00:00:00:99", ""); err != nil {
					t.Fatal(err)
				}
				if err = s.AddExpectedMachine(expected); err != nil {
					t.Fatal(err)
				}
			} else {
				if err = s.AddExpectedMachine(expected); err != nil {
					t.Fatal(err)
				}
				if lease, err = s.DiscoverDHCP("02:01:00:00:00:01", ""); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-power.done:
			case <-time.After(5 * time.Second):
				t.Fatal("host was never powered on")
			}
			// A DHCP renewal must not power it on again.
			renewed, err := s.DiscoverDHCP("02:01:00:00:00:01", "")
			if err != nil || renewed.IP != lease.IP {
				t.Fatalf("renewal = %q %v, want the same address %q", renewed.IP, err, lease.IP)
			}
			time.Sleep(50 * time.Millisecond)
			power.mu.Lock()
			defer power.mu.Unlock()
			if want := lease.IP + " root factory_password"; len(power.calls) != 1 || power.calls[0] != want {
				t.Fatalf("power calls = %q, want exactly %q", power.calls, want)
			}
		})
	}
}

func TestDHCPAddressesAreUniqueUnderConcurrency(t *testing.T) {
	s := New(Config{})
	const macs, callers = 2000, 8
	results := make([][]string, callers)
	var wg sync.WaitGroup
	for c := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[c] = make([]string, macs)
			for i := range macs {
				lease, err := s.DiscoverDHCP(testMAC(i), "")
				if err != nil {
					t.Error(err)
					return
				}
				results[c][i] = lease.IP
			}
		}()
	}
	wg.Wait()
	seen := map[string]int{}
	for i := range macs {
		for c := range callers {
			if results[c][i] != results[0][i] {
				t.Fatalf("mac %d got %q and %q from concurrent requests", i, results[0][i], results[c][i])
			}
		}
		if other, dup := seen[results[0][i]]; dup {
			t.Fatalf("macs %d and %d share address %s", other, i, results[0][i])
		}
		seen[results[0][i]] = i
	}
}

func testMAC(i int) string {
	const hex = "0123456789abcdef"
	b := []byte("02:aa:00:00:00:00")
	b[12], b[13] = hex[(i>>12)&15], hex[(i>>8)&15]
	b[15], b[16] = hex[(i>>4)&15], hex[i&15]
	return string(b)
}
