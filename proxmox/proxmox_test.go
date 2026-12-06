package proxmox_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/opsorch/opsorch-core/schema"

	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox"
	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox/proxmoxtest"
)

func TestParseConfigValidation(t *testing.T) {
	cases := map[string]map[string]any{
		"missing url":     {"tokenID": "a@pve!b", "tokenSecret": "s"},
		"relative url":    {"apiURL": "pve:8006", "tokenID": "a@pve!b", "tokenSecret": "s"},
		"missing secret":  {"apiURL": "https://pve:8006", "tokenID": "a@pve!b"},
		"token without !": {"apiURL": "https://pve:8006", "tokenID": "a@pve", "tokenSecret": "s"},
	}
	for name, raw := range cases {
		if _, err := proxmox.ParseConfig(raw); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	cfg, err := proxmox.ParseConfig(map[string]any{"apiURL": "https://pve:8006/", "tokenID": "a@pve!b", "tokenSecret": "s"})
	if err != nil || cfg.APIURL != "https://pve:8006" || cfg.Timeout == 0 {
		t.Fatalf("unexpected config %+v, %v", cfg, err)
	}
}

func TestResourcesSkipsTemplatesAndStorageAndParsesTypes(t *testing.T) {
	srv := proxmoxtest.New(map[string]any{"/cluster/resources": []map[string]any{
		{"id": "node/pve1", "type": "node", "node": "pve1", "status": "online"},
		{"id": "qemu/100", "type": "qemu", "vmid": 100, "name": "web01", "node": "pve1", "status": "running", "tags": "prod;web", "pool": "netops"},
		{"id": "lxc/200", "type": "lxc", "vmid": "200", "name": "dns", "node": "pve1", "template": 0},
		{"id": "qemu/900", "type": "qemu", "vmid": 900, "name": "tmpl", "node": "pve1", "template": 1},
		{"id": "storage/pve1/local", "type": "storage", "node": "pve1"},
	}})
	defer srv.Close()

	cfg, _ := proxmox.ParseConfig(srv.Config(nil))
	c, _ := proxmox.NewClient(cfg)
	res, err := c.Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("want node, VM and CT, got %+v", res)
	}
	l := res[1].Labels()
	want := map[string]string{"type": "qemu", "vmid": "100", "name": "web01", "node": "pve1", "pool": "netops", "tags": "prod;web", "status": "running"}
	for k, v := range want {
		if l[k] != v {
			t.Errorf("label %s = %q, want %q", k, l[k], v)
		}
	}
	if res[2].Labels()["vmid"] != "200" {
		t.Errorf("string vmid not parsed: %+v", res[2])
	}
	if res[0].Labels()["name"] != "pve1" {
		t.Errorf("node name label = %q", res[0].Labels()["name"])
	}
}

func TestAuthFailureIsReported(t *testing.T) {
	srv := proxmoxtest.New(map[string]any{})
	defer srv.Close()
	raw := srv.Config(map[string]any{"tokenSecret": "wrong"})
	cfg, _ := proxmox.ParseConfig(raw)
	c, _ := proxmox.NewClient(cfg)
	_, err := c.Resources(context.Background())
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
}

func TestFilters(t *testing.T) {
	labels := map[string]string{"name": "web01", "node": "pve1", "tags": "prod;web"}
	cases := []struct {
		label, op, value string
		want             bool
	}{
		{"name", "=", "WEB01", true},
		{"name", "!=", "web01", false},
		{"name", "=~", "web.*", true},
		{"name", "=~", "eb0", false}, // anchored
		{"name", "regex", "eb0", true},
		{"name", "contains", "EB", true},
		{"tag", "=", "web", true},
		{"tag", "=", "dev", false},
		{"tag", "!=", "prod", false},
		{"tag", "!~", "de.*", true},
		{"pool", "=", "x", false}, // missing label
		{"pool", "!=", "x", true},
	}
	for _, c := range cases {
		f, err := proxmox.NewFilter(c.label, c.op, c.value)
		if err != nil {
			t.Fatalf("%v: %v", c, err)
		}
		if got := f.Match(labels); got != c.want {
			t.Errorf("%s %s %s = %v, want %v", c.label, c.op, c.value, got, c.want)
		}
	}
	if _, err := proxmox.NewFilter("name", "like", "x"); err == nil {
		t.Error("expected unsupported operator error")
	}
	if _, err := proxmox.NewFilter("name", "=~", "("); err == nil {
		t.Error("expected bad regex error")
	}
}

func TestScopeFilters(t *testing.T) {
	m := proxmox.ParseScopeMapping(map[string]any{"environmentLabel": "node"})
	fs := m.ScopeFilters(schema.QueryScope{Service: "web01", Team: "netops", Environment: "pve1"})
	labels := map[string]string{"name": "web01", "pool": "netops", "node": "pve1"}
	if len(fs) != 3 || !proxmox.MatchAll(fs, labels) {
		t.Fatalf("scope filters %+v should match %v", fs, labels)
	}
	labels["pool"] = "other"
	if proxmox.MatchAll(fs, labels) {
		t.Error("team should map to pool by default")
	}
}

func TestToRPCError(t *testing.T) {
	bad := proxmox.ToRPCError(proxmox.BadRequest("proxmox: unknown metric %q", "cpu"))
	if bad.Code != "bad_request" || bad.Message != `proxmox: unknown metric "cpu"` {
		t.Errorf("bad request = %+v", bad)
	}
	if _, err := proxmox.NewFilter("name", "like", "x"); proxmox.ToRPCError(err).Code != "bad_request" {
		t.Error("filter errors should be bad requests")
	}
	plain := proxmox.ToRPCError(errors.New("proxmox: request failed"))
	if plain.Code != "" || plain.Message != "proxmox: request failed" {
		t.Errorf("plain error = %+v", plain)
	}
}
