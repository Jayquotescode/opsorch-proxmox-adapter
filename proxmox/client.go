// Package proxmox is a minimal, read-only client for the Proxmox VE REST API,
// shared by the metric and log providers.
package proxmox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultTimeoutSecs = 15

// Config holds the connection settings common to every capability.
type Config struct {
	// APIURL is the Proxmox VE address, e.g. https://pve.example.com:8006.
	APIURL string
	// TokenID is the API token ID, e.g. "opsorch@pve!readonly".
	TokenID string
	// TokenSecret is the API token secret (a UUID).
	TokenSecret string
	// CACertFile is an optional PEM bundle, for Proxmox's self-signed or
	// private-CA certificates.
	CACertFile string
	// Timeout is the per-request HTTP timeout.
	Timeout time.Duration
}

// ParseConfig reads the connection settings from a decrypted config map.
func ParseConfig(raw map[string]any) (Config, error) {
	cfg := Config{
		APIURL:      strings.TrimRight(Str(raw, "apiURL"), "/"),
		TokenID:     Str(raw, "tokenID"),
		TokenSecret: Str(raw, "tokenSecret"),
		CACertFile:  Str(raw, "caCertFile"),
		Timeout:     time.Duration(Int(raw, "timeoutSeconds")) * time.Second,
	}
	if cfg.APIURL == "" {
		return cfg, errors.New("proxmox: apiURL is required")
	}
	if u, err := url.Parse(cfg.APIURL); err != nil || u.Scheme == "" || u.Host == "" {
		return cfg, fmt.Errorf("proxmox: apiURL %q is not an absolute URL", cfg.APIURL)
	}
	if cfg.TokenID == "" || cfg.TokenSecret == "" {
		return cfg, errors.New("proxmox: tokenID and tokenSecret are required")
	}
	if !strings.Contains(cfg.TokenID, "!") {
		return cfg, fmt.Errorf("proxmox: tokenID %q must look like user@realm!tokenname", cfg.TokenID)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeoutSecs * time.Second
	}
	return cfg, nil
}

// Client performs authenticated GET requests against the Proxmox API.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient builds a client, loading the optional CA bundle.
func NewClient(cfg Config) (*Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.CACertFile != "" {
		pem, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("proxmox: read caCertFile: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("proxmox: caCertFile contains no PEM certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout, Transport: transport}}, nil
}

// BaseURL returns the configured Proxmox address (for UI links).
func (c *Client) BaseURL() string { return c.cfg.APIURL }

// Get calls GET /api2/json<path> and decodes the response's "data" field
// into out.
func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	u := c.cfg.APIURL + "/api2/json" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("proxmox: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "PVEAPIToken="+c.cfg.TokenID+"="+c.cfg.TokenSecret)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("proxmox: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Proxmox puts the reason in the status line, e.g.
		// "401 authentication failure" or "403 Permission check failed".
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("proxmox: GET %s: %s %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return fmt.Errorf("proxmox: decode %s: %w", path, err)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("proxmox: decode %s data: %w", path, err)
	}
	return nil
}

// FlexInt decodes a JSON number or numeric string (Proxmox uses both).
type FlexInt int64

// UnmarshalJSON accepts 123, 123.0, "123" and null.
func (f *FlexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("proxmox: %q is not a number", s)
	}
	*f = FlexInt(n)
	return nil
}

// Resource is one entry of GET /cluster/resources.
type Resource struct {
	ID       string  `json:"id"`   // e.g. "qemu/100", "node/pve1"
	Type     string  `json:"type"` // "qemu", "lxc", "node", "storage", ...
	VMID     FlexInt `json:"vmid"`
	Name     string  `json:"name"`
	Node     string  `json:"node"`
	Status   string  `json:"status"`
	Tags     string  `json:"tags"` // semicolon-separated
	Pool     string  `json:"pool"`
	Template FlexInt `json:"template"`
}

// IsGuest reports whether the resource is a VM or container.
func (r Resource) IsGuest() bool { return r.Type == "qemu" || r.Type == "lxc" }

// DisplayName is the guest name, or the node name for nodes.
func (r Resource) DisplayName() string {
	if r.Name != "" {
		return r.Name
	}
	if r.Type == "node" {
		return r.Node
	}
	return r.ID
}

// TagList splits the tags field. Proxmox separates tags with ";" (and
// accepts "," and spaces on input).
func (r Resource) TagList() []string {
	return strings.FieldsFunc(r.Tags, func(c rune) bool { return c == ';' || c == ',' || c == ' ' })
}

// Labels are the filterable labels shared by metrics and logs.
func (r Resource) Labels() map[string]string {
	l := map[string]string{"type": r.Type, "node": r.Node, "name": r.DisplayName()}
	if r.IsGuest() {
		l["vmid"] = strconv.FormatInt(int64(r.VMID), 10)
	}
	if r.Status != "" {
		l["status"] = r.Status
	}
	if r.Pool != "" {
		l["pool"] = r.Pool
	}
	if tags := r.TagList(); len(tags) > 0 {
		l["tags"] = strings.Join(tags, ";")
	}
	return l
}

// UILink is a best-effort deep link to the resource in the Proxmox web UI.
func (c *Client) UILink(r Resource) string {
	return c.cfg.APIURL + "/#v1:0:=" + url.PathEscape(r.ID)
}

// Resources lists nodes, VMs and containers, skipping templates.
func (c *Client) Resources(ctx context.Context) ([]Resource, error) {
	var all []Resource
	if err := c.Get(ctx, "/cluster/resources", nil, &all); err != nil {
		return nil, err
	}
	out := all[:0]
	for _, r := range all {
		if (r.IsGuest() && r.Template == 0) || r.Type == "node" {
			out = append(out, r)
		}
	}
	return out, nil
}

// Str reads a trimmed string from a config map.
func Str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

// Int reads an integer from a config map (JSON number or string).
func Int(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	}
	return 0
}
