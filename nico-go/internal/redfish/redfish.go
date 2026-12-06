// Package redfish makes the one BMC call a simulated host needs before it
// boots: power on. machine-a-tron creates hosts powered off, and nothing past
// BMC DHCP happens until Core turns them on.
package redfish

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Client powers hosts on over Redfish.
type Client struct {
	// Proxy, when set, is the host:port every BMC is reached through, with the
	// BMC address sent as the Host header. This is machine-a-tron's override
	// mode. When empty each BMC is dialled directly on port 443.
	Proxy string
	// SitePassword replaces a BMC's factory password, which the simulated
	// BMCs insist on before they serve anything else.
	SitePassword string

	http      *http.Client
	mu        sync.Mutex
	passwords map[string]string // BMC address -> password that works
}

// New returns a client. BMC certificates are not verified: simulated BMCs
// present a certificate for a name that is not their address.
func New(proxy, sitePassword string) *Client {
	return &Client{
		Proxy:        proxy,
		SitePassword: sitePassword,
		passwords:    make(map[string]string),
		http: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // simulated BMCs
				MaxIdleConnsPerHost: 64,
				IdleConnTimeout:     30 * time.Second,
			},
		},
	}
}

func (c *Client) do(ctx context.Context, method, bmcIP, path, user, password string, body any) (int, []byte, error) {
	target := net.JoinHostPort(bmcIP, "443")
	if c.Proxy != "" {
		target = c.Proxy
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+target+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Host = bmcIP
	req.SetBasicAuth(user, password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// PowerOn turns the host behind bmcIP on. A host that is already on counts as
// success.
func (c *Client) PowerOn(ctx context.Context, bmcIP, user, factoryPassword string) error {
	c.mu.Lock()
	password, known := c.passwords[bmcIP]
	c.mu.Unlock()
	if !known {
		password = factoryPassword
	}
	code, raw, err := c.do(ctx, http.MethodGet, bmcIP, "/redfish/v1/Systems", user, password, nil)
	if err != nil {
		return err
	}
	if code == http.StatusForbidden || code == http.StatusUnauthorized {
		if password, err = c.rotate(ctx, bmcIP, user, factoryPassword); err != nil {
			return err
		}
		if code, raw, err = c.do(ctx, http.MethodGet, bmcIP, "/redfish/v1/Systems", user, password, nil); err != nil {
			return err
		}
	}
	if code != http.StatusOK {
		return fmt.Errorf("list systems on %s: HTTP %d", bmcIP, code)
	}
	c.mu.Lock()
	c.passwords[bmcIP] = password
	c.mu.Unlock()

	var systems struct {
		Members []struct {
			ID string `json:"@odata.id"`
		} `json:"Members"`
	}
	if err := json.Unmarshal(raw, &systems); err != nil || len(systems.Members) == 0 {
		return fmt.Errorf("list systems on %s: no members", bmcIP)
	}
	code, _, err = c.do(ctx, http.MethodPost, bmcIP, systems.Members[0].ID+"/Actions/ComputerSystem.Reset",
		user, password, map[string]string{"ResetType": "On"})
	if err != nil {
		return err
	}
	// 400 is the simulated BMC's answer to "On" for a host that is already on.
	if code/100 != 2 && code != http.StatusBadRequest {
		return fmt.Errorf("power on %s: HTTP %d", bmcIP, code)
	}
	return nil
}

// rotate replaces the factory password, trying the account ids the simulated
// vendors use.
func (c *Client) rotate(ctx context.Context, bmcIP, user, factoryPassword string) (string, error) {
	var last int
	for _, account := range []string{user, "2", "1"} {
		code, _, err := c.do(ctx, http.MethodPatch, bmcIP, "/redfish/v1/AccountService/Accounts/"+account,
			user, factoryPassword, map[string]string{"Password": c.SitePassword})
		if err != nil {
			return "", err
		}
		if code/100 == 2 {
			return c.SitePassword, nil
		}
		last = code
	}
	return "", fmt.Errorf("rotate password on %s: HTTP %d", bmcIP, last)
}
