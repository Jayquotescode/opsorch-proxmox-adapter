package log

import (
	"context"
	"strings"
	"testing"
	"time"

	corelog "github.com/opsorch/opsorch-core/log"
	"github.com/opsorch/opsorch-core/schema"

	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox/proxmoxtest"
)

var now = time.Unix(1_700_000_100, 0).UTC()

func at(minAgo int) float64 { return float64(now.Add(-time.Duration(minAgo) * time.Minute).Unix()) }

func fakePVE() *proxmoxtest.Server {
	return proxmoxtest.New(map[string]any{
		"/nodes": []map[string]any{
			{"node": "pve1", "status": "online"},
			{"node": "pve2", "status": "online"},
			{"node": "pve3", "status": "offline"},
		},
		"/cluster/resources": []map[string]any{
			{"id": "qemu/100", "type": "qemu", "vmid": 100, "name": "web01", "node": "pve1", "status": "running", "tags": "prod", "pool": "netops"},
			{"id": "lxc/200", "type": "lxc", "vmid": 200, "name": "dns", "node": "pve2", "status": "running", "tags": "dev"},
		},
		"/nodes/pve1/tasks": []map[string]any{
			{"upid": "UPID:pve1:1", "node": "pve1", "type": "qmstart", "id": "100", "user": "alice@pve", "status": "OK", "starttime": at(5), "endtime": at(4)},
			{"upid": "UPID:pve1:2", "node": "pve1", "type": "vzdump", "id": "100", "user": "root@pam", "status": "job errors", "starttime": at(20), "endtime": at(15)},
			{"upid": "UPID:pve1:3", "node": "pve1", "type": "aptupdate", "id": "", "user": "root@pam", "status": "OK", "starttime": at(30), "endtime": at(29)},
			{"upid": "UPID:pve1:4", "node": "pve1", "type": "qmdestroy", "id": "150", "user": "bob@pve", "tokenid": "ci", "status": "OK", "starttime": at(45), "endtime": at(44)},
			{"upid": "UPID:pve1:old", "node": "pve1", "type": "qmstop", "id": "100", "user": "root@pam", "status": "OK", "starttime": at(600), "endtime": at(599)},
		},
		"/nodes/pve2/tasks": []map[string]any{
			{"upid": "UPID:pve2:1", "node": "pve2", "type": "vzmigrate", "id": "200", "user": "alice@pve", "status": "WARNINGS: 1", "starttime": at(10), "endtime": at(8)},
			{"upid": "UPID:pve2:2", "node": "pve2", "type": "termproxy", "id": "", "user": "bob@pve", "starttime": at(1)},
		},
	})
}

func newProvider(t *testing.T, srv *proxmoxtest.Server) *Provider {
	t.Helper()
	p, err := New(srv.Config(nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.now = func() time.Time { return now }
	return p
}

func TestRegisteredWithCore(t *testing.T) {
	if _, ok := corelog.LookupProvider(ProviderName); !ok {
		t.Fatal("proxmox log provider not registered")
	}
}

func TestQueryAllTasksNewestFirst(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv)

	res, err := p.Query(context.Background(), schema.LogQuery{Start: now.Add(-time.Hour), End: now})
	if err != nil {
		t.Fatal(err)
	}
	var upids []string
	for _, e := range res.Entries {
		upids = append(upids, e.Metadata["upid"].(string))
	}
	want := "UPID:pve2:2,UPID:pve1:1,UPID:pve2:1,UPID:pve1:2,UPID:pve1:3,UPID:pve1:4"
	if strings.Join(upids, ",") != want {
		t.Fatalf("order = %v, want %s (old task excluded)", upids, want)
	}
	if len(srv.Calls("/nodes/pve3/tasks")) != 0 {
		t.Error("offline node was queried")
	}
	q := srv.Calls("/nodes/pve1/tasks")[0].Query
	if q.Get("since") != "1699996500" || q.Get("until") != "1700000100" || q.Get("source") != "all" || q.Get("limit") != "1000" {
		t.Errorf("unexpected task params %v", q)
	}
}

func TestEntryContents(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv)
	res, err := p.Query(context.Background(), schema.LogQuery{Start: now.Add(-time.Hour), End: now})
	if err != nil {
		t.Fatal(err)
	}
	byUPID := map[string]schema.LogEntry{}
	for _, e := range res.Entries {
		byUPID[e.Metadata["upid"].(string)] = e
	}

	start := byUPID["UPID:pve1:1"]
	if start.Message != "Start VM 100 (web01) by alice@pve on pve1: OK" || start.Severity != "info" || start.Service != "web01" {
		t.Errorf("start entry %+v", start)
	}
	if start.Labels["pool"] != "netops" || start.Labels["guestType"] != "qemu" || start.Labels["status"] != "ok" || start.Labels["node"] != "pve1" {
		t.Errorf("start labels %+v", start.Labels)
	}
	if start.Fields["durationSeconds"] != int64(60) {
		t.Errorf("duration %v", start.Fields["durationSeconds"])
	}

	if e := byUPID["UPID:pve1:2"]; e.Severity != "error" || !strings.HasSuffix(e.Message, ": job errors") || !strings.HasPrefix(e.Message, "Backup") {
		t.Errorf("failed backup %+v", e)
	}
	if e := byUPID["UPID:pve2:1"]; e.Severity != "warning" || e.Labels["status"] != "warning" {
		t.Errorf("warning task %+v", e)
	}
	if e := byUPID["UPID:pve2:2"]; e.Labels["status"] != "running" || !strings.HasSuffix(e.Message, ": running") || e.Fields["endTime"] != nil {
		t.Errorf("running task %+v", e)
	}
	if e := byUPID["UPID:pve1:3"]; e.Service != "pve1" || e.Labels["name"] != "pve1" || e.Message != "Update package database by root@pam on pve1: OK" {
		t.Errorf("node task %+v", e)
	}
	// Guest 150 was destroyed: no name to resolve, but the vmid is kept.
	if e := byUPID["UPID:pve1:4"]; e.Labels["vmid"] != "150" || !strings.Contains(e.Message, "Destroy VM 150 by bob@pve!ci") {
		t.Errorf("destroyed guest task %+v", e)
	}
}

func TestFiltersSeveritySearchAndScope(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv)
	ctx := context.Background()
	run := func(q schema.LogQuery) []string {
		t.Helper()
		q.Start, q.End = now.Add(-time.Hour), now
		res, err := p.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, e := range res.Entries {
			ids = append(ids, e.Metadata["upid"].(string))
		}
		return ids
	}
	expr := func(e schema.LogExpression) *schema.LogExpression { return &e }

	if got := run(schema.LogQuery{Expression: expr(schema.LogExpression{SeverityIn: []string{"ERROR", "warning"}})}); strings.Join(got, ",") != "UPID:pve2:1,UPID:pve1:2" {
		t.Errorf("severity filter = %v", got)
	}
	if got := run(schema.LogQuery{Expression: expr(schema.LogExpression{Search: "BACKUP"})}); strings.Join(got, ",") != "UPID:pve1:2" {
		t.Errorf("search = %v", got)
	}
	if got := run(schema.LogQuery{Scope: schema.QueryScope{Service: "web01"}}); strings.Join(got, ",") != "UPID:pve1:1,UPID:pve1:2" {
		t.Errorf("scope.service = %v", got)
	}
	if got := run(schema.LogQuery{Scope: schema.QueryScope{Team: "netops"}}); len(got) != 2 {
		t.Errorf("scope.team -> pool = %v", got)
	}
	got := run(schema.LogQuery{Expression: expr(schema.LogExpression{Filters: []schema.LogFilter{
		{Field: "user", Operator: "=", Value: "alice@pve"},
		{Field: "task", Operator: "!=", Value: "vzmigrate"},
	}})})
	if strings.Join(got, ",") != "UPID:pve1:1" {
		t.Errorf("user/task filters = %v", got)
	}
	if got := run(schema.LogQuery{Limit: 2}); len(got) != 2 || got[0] != "UPID:pve2:2" {
		t.Errorf("limit = %v", got)
	}
}

func TestEqualityFiltersNarrowAPICalls(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv)
	_, err := p.Query(context.Background(), schema.LogQuery{
		Start: now.Add(-time.Hour), End: now,
		Expression: &schema.LogExpression{Filters: []schema.LogFilter{
			{Field: "node", Operator: "=", Value: "pve1"},
			{Field: "vmid", Operator: "=", Value: "100"},
			{Field: "task", Operator: "=", Value: "qmstart"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.Calls("/nodes/pve2/tasks")) != 0 {
		t.Error("node=pve1 should skip pve2")
	}
	q := srv.Calls("/nodes/pve1/tasks")[0].Query
	if q.Get("vmid") != "100" || q.Get("typefilter") != "qmstart" {
		t.Errorf("server-side filters not passed: %v", q)
	}
}

func TestQueryErrors(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv)
	ctx := context.Background()
	if _, err := p.Query(ctx, schema.LogQuery{Start: now, End: now.Add(-time.Minute)}); err == nil {
		t.Error("expected start-after-end error")
	}
	bad := &schema.LogExpression{Filters: []schema.LogFilter{{Field: "user", Operator: "regex", Value: "("}}}
	if _, err := p.Query(ctx, schema.LogQuery{Expression: bad}); err == nil {
		t.Error("expected bad regex error")
	}
	delete(srv.Routes, "/nodes/pve2/tasks")
	if _, err := p.Query(ctx, schema.LogQuery{}); err == nil || !strings.Contains(err.Error(), "/nodes/pve2/tasks") {
		t.Errorf("a failing node should fail the query with its path, got %v", err)
	}
}
