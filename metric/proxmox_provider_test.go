package metric

import (
	"context"
	"strings"
	"testing"
	"time"

	coremetric "github.com/opsorch/opsorch-core/metric"
	"github.com/opsorch/opsorch-core/schema"

	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox/proxmoxtest"
)

var now = time.Unix(1_700_000_100, 0).UTC() // 22:15:00, a 5-minute boundary

// rrd builds rows one minute apart ending at now, with fields computed per
// row index (0 = oldest).
func rrd(n int, fields func(i int) map[string]any) []map[string]any {
	rows := make([]map[string]any, n)
	for i := range rows {
		row := fields(i)
		row["time"] = float64(now.Add(time.Duration(i-n+1) * time.Minute).Unix())
		rows[i] = row
	}
	return rows
}

func fakePVE() *proxmoxtest.Server {
	return proxmoxtest.New(map[string]any{
		"/cluster/resources": []map[string]any{
			{"id": "node/pve1", "type": "node", "node": "pve1", "status": "online"},
			{"id": "node/pve2", "type": "node", "node": "pve2", "status": "online"},
			{"id": "qemu/100", "type": "qemu", "vmid": 100, "name": "web01", "node": "pve1", "status": "running", "tags": "prod;web", "pool": "netops"},
			{"id": "qemu/101", "type": "qemu", "vmid": 101, "name": "web02", "node": "pve2", "status": "running", "tags": "prod;web", "pool": "netops"},
			{"id": "lxc/200", "type": "lxc", "vmid": 200, "name": "dns", "node": "pve1", "status": "running", "tags": "dev"},
		},
		"/nodes/pve1/qemu/100/rrddata": rrd(70, func(i int) map[string]any {
			return map[string]any{"cpu": 0.10, "mem": float64(512), "maxmem": float64(1024), "diskread": float64(i)}
		}),
		"/nodes/pve2/qemu/101/rrddata": rrd(70, func(i int) map[string]any {
			return map[string]any{"cpu": 0.30, "mem": float64(256), "maxmem": float64(1024)}
		}),
		"/nodes/pve1/lxc/200/rrddata": rrd(70, func(i int) map[string]any {
			if i%2 == 0 {
				return map[string]any{} // gaps: no data for this minute
			}
			return map[string]any{"cpu": "0.5"}
		}),
		"/nodes/pve1/rrddata": rrd(70, func(i int) map[string]any {
			return map[string]any{"cpu": 0.2, "loadavg": 1.5, "memused": float64(8), "memtotal": float64(32)}
		}),
		"/nodes/pve2/rrddata": rrd(70, func(i int) map[string]any {
			return map[string]any{"cpu": 0.4, "loadavg": 0.5}
		}),
	})
}

func newProvider(t *testing.T, srv *proxmoxtest.Server, extra map[string]any) *Provider {
	t.Helper()
	p, err := New(srv.Config(extra))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.now = func() time.Time { return now }
	return p
}

func query(name string, filters ...schema.MetricFilter) schema.MetricQuery {
	return schema.MetricQuery{
		Expression: &schema.MetricExpression{MetricName: name, Filters: filters},
		Start:      now.Add(-10 * time.Minute),
		End:        now,
	}
}

func TestRegisteredWithCore(t *testing.T) {
	if _, ok := coremetric.LookupProvider(ProviderName); !ok {
		t.Fatal("proxmox metric provider not registered")
	}
}

func TestQuerySingleVM(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, nil)

	res, err := p.Query(context.Background(), query("proxmox_cpu_usage", schema.MetricFilter{Label: "name", Operator: "=", Value: "web01"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("want 1 series, got %d", len(res))
	}
	s := res[0]
	if s.Service != "web01" || s.Labels["vmid"] != "100" || s.Labels["node"] != "pve1" || s.Labels["pool"] != "netops" {
		t.Errorf("unexpected series identity %+v", s)
	}
	if len(s.Points) != 11 || !s.Points[0].Timestamp.Equal(now.Add(-10*time.Minute)) || s.Points[10].Value != 0.10 {
		t.Errorf("want 11 points trimmed to the last 10 minutes, got %d: %+v", len(s.Points), s.Points)
	}
	if s.URL != srv.URL+"/#v1:0:=qemu%2F100" {
		t.Errorf("url = %s", s.URL)
	}
	calls := srv.Calls("/nodes/pve1/qemu/100/rrddata")
	if len(calls) != 1 || calls[0].Query.Get("timeframe") != "hour" || calls[0].Query.Get("cf") != "AVERAGE" {
		t.Errorf("unexpected rrd calls %+v", calls)
	}
	if n := len(srv.Calls("/nodes/pve2/qemu/101/rrddata")); n != 0 {
		t.Errorf("filtered-out VM was fetched %d times", n)
	}
}

func TestTimeframeSelectionAndDefaults(t *testing.T) {
	cases := map[time.Duration]string{
		30 * time.Minute:         "hour",
		time.Hour:                "hour",
		3 * time.Hour:            "day",
		3 * 24 * time.Hour:       "week",
		20 * 24 * time.Hour:      "month",
		90 * 24 * time.Hour:      "year",
		5 * 365 * 24 * time.Hour: "year",
	}
	for age, want := range cases {
		if got := pickTimeframe(now.Add(-age), now); got != want {
			t.Errorf("age %s: got %s, want %s", age, got, want)
		}
	}

	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, nil)
	q := schema.MetricQuery{Expression: &schema.MetricExpression{
		MetricName: "proxmox_cpu_usage",
		Filters:    []schema.MetricFilter{{Label: "vmid", Operator: "=", Value: "100"}},
	}}
	res, err := p.Query(context.Background(), q) // no start/end: last hour
	if err != nil {
		t.Fatal(err)
	}
	if len(res[0].Points) != 61 {
		t.Errorf("default range should be the last hour (61 points), got %d", len(res[0].Points))
	}
}

func TestMetricKindsAndGaps(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, nil)

	// Node-only metric skips guests.
	res, err := p.Query(context.Background(), query("proxmox_load_average"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 || res[0].Labels["type"] != "node" || res[1].Labels["type"] != "node" {
		t.Errorf("load average should only cover the 2 nodes, got %+v", res)
	}

	// Ratio metric, and pve2 lacks memory fields entirely.
	res, err = p.Query(context.Background(), query("proxmox_memory_usage", schema.MetricFilter{Label: "type", Operator: "=", Value: "node"}))
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Service != "pve1" || res[0].Points[0].Value != 0.25 || len(res[1].Points) != 0 {
		t.Errorf("unexpected ratio series %+v", res)
	}

	// Missing rows are skipped and string values parsed.
	res, err = p.Query(context.Background(), query("proxmox_cpu_usage", schema.MetricFilter{Label: "type", Operator: "=", Value: "lxc"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || len(res[0].Points) != 6 || res[0].Points[0].Value != 0.5 {
		t.Errorf("want 6 non-empty points of 0.5 (odd rows 59..69), got %+v", res)
	}
}

func TestAggregationAndGroupBy(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, nil)

	q := query("proxmox_cpu_usage", schema.MetricFilter{Label: "tag", Operator: "=", Value: "prod"})
	q.Expression.Aggregation = "sum"
	res, err := p.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || len(res[0].Points) != 11 || abs(res[0].Points[0].Value-0.40) > 1e-9 {
		t.Fatalf("sum over web01+web02 should be 0.40, got %+v", res)
	}
	if res[0].Metadata["seriesCount"] != 2 {
		t.Errorf("metadata %+v", res[0].Metadata)
	}

	q = query("proxmox_cpu_usage")
	q.Expression.Aggregation = "max"
	q.Expression.GroupBy = []string{"node"}
	res, err = p.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, s := range res {
		got[s.Labels["node"].(string)] = s.Points[len(s.Points)-1].Value
	}
	// pve1: node 0.2, web01 0.1, dns 0.5 -> 0.5; pve2: node 0.4, web02 0.3 -> 0.4
	if len(res) != 2 || got["pve1"] != 0.5 || got["pve2"] != 0.4 {
		t.Errorf("max by node = %v", got)
	}
	if c := srv.Calls("/nodes/pve1/rrddata"); c[len(c)-1].Query.Get("cf") != "MAX" {
		t.Error("max aggregation should read the MAX archive")
	}
}

func TestStepResampling(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, nil)

	q := query("proxmox_disk_read_bytes_per_second", schema.MetricFilter{Label: "name", Operator: "=", Value: "web01"})
	q.Start = now.Add(-9 * time.Minute)
	q.Step = 300
	res, err := p.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	pts := res[0].Points
	// diskread = row index (60..69); now is on a 5-minute boundary, so
	// buckets are [-9m..-5m) = 60..63 -> 61.5, [-5m..-1m] = 64..68 -> 66, [now] = 69.
	if len(pts) != 3 || pts[0].Value != 61.5 || pts[1].Value != 66 || pts[2].Value != 69 {
		t.Errorf("unexpected resampled points %+v", pts)
	}
}

func TestQueryErrors(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, map[string]any{"maxSeries": 2})
	ctx := context.Background()

	if _, err := p.Query(ctx, schema.MetricQuery{}); err == nil || !strings.Contains(err.Error(), "metricName") {
		t.Errorf("missing expression: %v", err)
	}
	if _, err := p.Query(ctx, query("cpu")); err == nil || !strings.Contains(err.Error(), "proxmox_cpu_usage") {
		t.Errorf("unknown metric should list names: %v", err)
	}
	if _, err := p.Query(ctx, query("proxmox_cpu_usage")); err == nil || !strings.Contains(err.Error(), "maxSeries") {
		t.Errorf("5 resources > maxSeries 2: %v", err)
	}
	q := query("proxmox_cpu_usage", schema.MetricFilter{Label: "vmid", Operator: "=", Value: "100"})
	q.Expression.Aggregation = "p99"
	if _, err := p.Query(ctx, q); err == nil {
		t.Error("expected unsupported aggregation error")
	}
	q = query("proxmox_cpu_usage")
	q.Start, q.End = now, now.Add(-time.Hour)
	if _, err := p.Query(ctx, q); err == nil {
		t.Error("expected start-after-end error")
	}
}

func TestDescribe(t *testing.T) {
	srv := fakePVE()
	defer srv.Close()
	p := newProvider(t, srv, nil)
	ds, err := p.Describe(context.Background(), schema.QueryScope{})
	if err != nil || len(ds) != len(metricDefs) {
		t.Fatalf("describe: %v %d", err, len(ds))
	}
	for _, d := range ds {
		if d.Type != "gauge" || d.Unit == "" || len(d.Labels) == 0 || len(d.Metadata["appliesTo"].([]string)) == 0 {
			t.Errorf("incomplete descriptor %+v", d)
		}
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
