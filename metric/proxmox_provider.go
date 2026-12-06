// Package metric implements an OpsOrch metric provider backed by the Proxmox
// VE RRD statistics of nodes, VMs and containers (the data behind the graphs
// in the Proxmox UI).
package metric

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coremetric "github.com/opsorch/opsorch-core/metric"
	"github.com/opsorch/opsorch-core/schema"

	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox"
)

// ProviderName is the name the provider registers under with OpsOrch Core.
const ProviderName = "proxmox"

const (
	defaultMaxSeries = 50
	defaultRange     = time.Hour
	fetchConcurrency = 8
)

// metricDef maps an OpsOrch metric name to Proxmox RRD fields. A field left
// empty means the metric does not exist for that resource kind. Ratio
// metrics are computed as numerator/denominator.
type metricDef struct {
	Name, Description, Unit string
	GuestField, NodeField   string
	GuestRatio, NodeRatio   [2]string
}

var metricDefs = []metricDef{
	{Name: "proxmox_cpu_usage", Unit: "ratio", GuestField: "cpu", NodeField: "cpu",
		Description: "CPU usage as a fraction of the allocated or physical cores (0-1)"},
	{Name: "proxmox_memory_used_bytes", Unit: "bytes", GuestField: "mem", NodeField: "memused",
		Description: "Memory in use"},
	{Name: "proxmox_memory_total_bytes", Unit: "bytes", GuestField: "maxmem", NodeField: "memtotal",
		Description: "Memory allocated (guests) or installed (nodes)"},
	{Name: "proxmox_memory_usage", Unit: "ratio",
		GuestRatio: [2]string{"mem", "maxmem"}, NodeRatio: [2]string{"memused", "memtotal"},
		Description: "Memory used as a fraction of the total (0-1)"},
	{Name: "proxmox_network_in_bytes_per_second", Unit: "bytes/s", GuestField: "netin", NodeField: "netin",
		Description: "Network traffic received"},
	{Name: "proxmox_network_out_bytes_per_second", Unit: "bytes/s", GuestField: "netout", NodeField: "netout",
		Description: "Network traffic sent"},
	{Name: "proxmox_disk_read_bytes_per_second", Unit: "bytes/s", GuestField: "diskread",
		Description: "Disk read throughput (VMs and containers only)"},
	{Name: "proxmox_disk_write_bytes_per_second", Unit: "bytes/s", GuestField: "diskwrite",
		Description: "Disk write throughput (VMs and containers only)"},
	{Name: "proxmox_load_average", Unit: "load", NodeField: "loadavg",
		Description: "1-minute load average (nodes only)"},
	{Name: "proxmox_io_wait", Unit: "ratio", NodeField: "iowait",
		Description: "Fraction of CPU time waiting on I/O (nodes only)"},
}

func (d metricDef) forGuests() bool { return d.GuestField != "" || d.GuestRatio[0] != "" }
func (d metricDef) forNodes() bool  { return d.NodeField != "" || d.NodeRatio[0] != "" }

// value extracts this metric from one RRD row.
func (d metricDef) value(isNode bool, row map[string]any) (float64, bool) {
	field, ratio := d.GuestField, d.GuestRatio
	if isNode {
		field, ratio = d.NodeField, d.NodeRatio
	}
	if ratio[0] != "" {
		num, ok1 := number(row[ratio[0]])
		den, ok2 := number(row[ratio[1]])
		if !ok1 || !ok2 || den == 0 {
			return 0, false
		}
		return num / den, true
	}
	return number(row[field])
}

func lookupDef(name string) (metricDef, bool) {
	for _, d := range metricDefs {
		if d.Name == name {
			return d, true
		}
	}
	return metricDef{}, false
}

// Proxmox keeps RRD archives for these fixed windows, measured back from now.
var timeframes = []struct {
	name string
	span time.Duration
}{
	{"hour", time.Hour},
	{"day", 24 * time.Hour},
	{"week", 7 * 24 * time.Hour},
	{"month", 30 * 24 * time.Hour},
	{"year", 365 * 24 * time.Hour},
}

// pickTimeframe returns the shortest (highest-resolution) archive that still
// reaches back to start.
func pickTimeframe(start, now time.Time) string {
	age := now.Sub(start)
	for _, tf := range timeframes {
		if age <= tf.span {
			return tf.name
		}
	}
	return "year"
}

// Provider serves metrics from Proxmox.
type Provider struct {
	client    *proxmox.Client
	scope     proxmox.ScopeMapping
	maxSeries int
	now       func() time.Time
}

func init() {
	_ = coremetric.RegisterProvider(ProviderName, func(cfg map[string]any) (coremetric.Provider, error) {
		return New(cfg)
	})
}

// New builds a provider from the decrypted config map.
func New(raw map[string]any) (*Provider, error) {
	cfg, err := proxmox.ParseConfig(raw)
	if err != nil {
		return nil, err
	}
	client, err := proxmox.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	maxSeries := proxmox.Int(raw, "maxSeries")
	if maxSeries <= 0 {
		maxSeries = defaultMaxSeries
	}
	return &Provider{
		client:    client,
		scope:     proxmox.ParseScopeMapping(raw),
		maxSeries: maxSeries,
		now:       time.Now,
	}, nil
}

// Describe lists the metrics this provider serves.
func (p *Provider) Describe(ctx context.Context, _ schema.QueryScope) ([]schema.MetricDescriptor, error) {
	labels := []string{"type", "node", "name", "vmid", "status", "pool", "tag"}
	out := make([]schema.MetricDescriptor, 0, len(metricDefs))
	for _, d := range metricDefs {
		var applies []string
		if d.forGuests() {
			applies = append(applies, "qemu", "lxc")
		}
		if d.forNodes() {
			applies = append(applies, "node")
		}
		out = append(out, schema.MetricDescriptor{
			Name:        d.Name,
			Type:        "gauge",
			Description: d.Description,
			Labels:      labels,
			Unit:        d.Unit,
			Metadata:    map[string]any{"source": "proxmox", "appliesTo": applies},
		})
	}
	return out, nil
}

// Query returns one series per matching node, VM or container, or
// aggregated series when expression.aggregation is set.
func (p *Provider) Query(ctx context.Context, q schema.MetricQuery) ([]schema.MetricSeries, error) {
	if q.Expression == nil || q.Expression.MetricName == "" {
		return nil, proxmox.BadRequest("proxmox: expression.metricName is required (GET /metrics/describe lists them)")
	}
	def, ok := lookupDef(q.Expression.MetricName)
	if !ok {
		names := make([]string, len(metricDefs))
		for i, d := range metricDefs {
			names[i] = d.Name
		}
		return nil, proxmox.BadRequest("proxmox: unknown metric %q; available: %s", q.Expression.MetricName, strings.Join(names, ", "))
	}
	agg := strings.ToLower(q.Expression.Aggregation)
	if agg != "" && reducers[agg] == nil {
		return nil, proxmox.BadRequest("proxmox: unsupported aggregation %q (use avg, sum, min, max or count)", q.Expression.Aggregation)
	}

	now := p.now()
	end := q.End
	if end.IsZero() || end.After(now) {
		end = now
	}
	start := q.Start
	if start.IsZero() {
		start = end.Add(-defaultRange)
	}
	if !start.Before(end) {
		return nil, proxmox.BadRequest("proxmox: start (%s) must be before end (%s)", start.Format(time.RFC3339), end.Format(time.RFC3339))
	}

	filters := p.scope.ScopeFilters(q.Scope)
	for _, f := range q.Expression.Filters {
		nf, err := proxmox.NewFilter(f.Label, f.Operator, f.Value)
		if err != nil {
			return nil, err
		}
		filters = append(filters, nf)
	}

	resources, err := p.client.Resources(ctx)
	if err != nil {
		return nil, err
	}
	var targets []proxmox.Resource
	for _, r := range resources {
		if (r.IsGuest() && !def.forGuests()) || (r.Type == "node" && !def.forNodes()) {
			continue
		}
		if proxmox.MatchAll(filters, r.Labels()) {
			targets = append(targets, r)
		}
	}
	if len(targets) > p.maxSeries {
		return nil, proxmox.BadRequest("proxmox: query matches %d resources, more than maxSeries (%d); add filters (e.g. name, node, pool, tag) or raise maxSeries", len(targets), p.maxSeries)
	}

	timeframe := pickTimeframe(start, now)
	cf := "AVERAGE"
	if agg == "max" {
		cf = "MAX"
	}
	bucketReduce := reducers["avg"]
	if agg == "max" || agg == "min" {
		bucketReduce = reducers[agg]
	}

	series := make([]schema.MetricSeries, len(targets))
	errs := make([]error, len(targets))
	sem := make(chan struct{}, fetchConcurrency)
	var wg sync.WaitGroup
	for i, r := range targets {
		wg.Add(1)
		go func(i int, r proxmox.Resource) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			points, err := p.fetch(ctx, r, def, timeframe, cf, start, end)
			if err != nil {
				errs[i] = err
				return
			}
			labels := map[string]any{}
			for k, v := range r.Labels() {
				labels[k] = v
			}
			series[i] = schema.MetricSeries{
				Name:     def.Name,
				Service:  r.DisplayName(),
				Labels:   labels,
				Points:   resample(points, q.Step, bucketReduce),
				URL:      p.client.UILink(r),
				Metadata: map[string]any{"source": "proxmox", "timeframe": timeframe, "cf": cf},
			}
		}(i, r)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	if agg != "" {
		series = aggregate(series, agg, q.Expression.GroupBy)
	}
	sort.Slice(series, func(i, j int) bool { return seriesKey(series[i]) < seriesKey(series[j]) })
	return series, nil
}

// fetch reads one resource's RRD data and returns points within [start, end].
func (p *Provider) fetch(ctx context.Context, r proxmox.Resource, def metricDef, timeframe, cf string, start, end time.Time) ([]schema.MetricPoint, error) {
	path := "/nodes/" + url.PathEscape(r.Node) + "/rrddata"
	if r.IsGuest() {
		path = "/nodes/" + url.PathEscape(r.Node) + "/" + r.Type + "/" + strconv.FormatInt(int64(r.VMID), 10) + "/rrddata"
	}
	var rows []map[string]any
	if err := p.client.Get(ctx, path, url.Values{"timeframe": {timeframe}, "cf": {cf}}, &rows); err != nil {
		return nil, err
	}
	points := []schema.MetricPoint{}
	for _, row := range rows {
		ts, ok := number(row["time"])
		if !ok {
			continue
		}
		t := time.Unix(int64(ts), 0).UTC()
		if t.Before(start) || t.After(end) {
			continue
		}
		if v, ok := def.value(r.Type == "node", row); ok {
			points = append(points, schema.MetricPoint{Timestamp: t, Value: v})
		}
	}
	sort.Slice(points, func(i, j int) bool { return points[i].Timestamp.Before(points[j].Timestamp) })
	return points, nil
}

type reducer func([]float64) float64

var reducers = map[string]reducer{
	"avg": func(v []float64) float64 {
		s := 0.0
		for _, x := range v {
			s += x
		}
		return s / float64(len(v))
	},
	"sum": func(v []float64) float64 {
		s := 0.0
		for _, x := range v {
			s += x
		}
		return s
	},
	"min": func(v []float64) float64 {
		m := v[0]
		for _, x := range v[1:] {
			m = math.Min(m, x)
		}
		return m
	},
	"max": func(v []float64) float64 {
		m := v[0]
		for _, x := range v[1:] {
			m = math.Max(m, x)
		}
		return m
	},
	"count": func(v []float64) float64 { return float64(len(v)) },
}

// resample groups points into step-second buckets. Steps finer than the RRD
// resolution leave the data unchanged, since there is nothing to split.
func resample(points []schema.MetricPoint, step int, reduce reducer) []schema.MetricPoint {
	if step <= 0 || len(points) == 0 {
		return points
	}
	buckets := map[int64][]float64{}
	var keys []int64
	for _, pt := range points {
		k := pt.Timestamp.Unix() / int64(step) * int64(step)
		if _, seen := buckets[k]; !seen {
			keys = append(keys, k)
		}
		buckets[k] = append(buckets[k], pt.Value)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]schema.MetricPoint, len(keys))
	for i, k := range keys {
		out[i] = schema.MetricPoint{Timestamp: time.Unix(k, 0).UTC(), Value: reduce(buckets[k])}
	}
	return out
}

// aggregate combines series that share the groupBy label values, point by
// point on matching timestamps. With no groupBy, everything becomes one
// series (like PromQL's sum(x) versus sum by (node) (x)).
func aggregate(in []schema.MetricSeries, agg string, groupBy []string) []schema.MetricSeries {
	type group struct {
		labels map[string]any
		values map[time.Time][]float64
		names  map[string]bool
		count  int
	}
	groups := map[string]*group{}
	var order []string
	for _, s := range in {
		labels := map[string]any{}
		var keyParts []string
		for _, g := range groupBy {
			v := fmt.Sprint(s.Labels[g])
			if g == "tag" {
				v = fmt.Sprint(s.Labels["tags"])
			}
			labels[g] = v
			keyParts = append(keyParts, g+"="+v)
		}
		key := strings.Join(keyParts, ",")
		gr, ok := groups[key]
		if !ok {
			gr = &group{labels: labels, values: map[time.Time][]float64{}, names: map[string]bool{}}
			groups[key] = gr
			order = append(order, key)
		}
		gr.count++
		gr.names[s.Service] = true
		for _, pt := range s.Points {
			gr.values[pt.Timestamp] = append(gr.values[pt.Timestamp], pt.Value)
		}
	}
	reduce := reducers[agg]
	out := make([]schema.MetricSeries, 0, len(groups))
	for _, key := range order {
		gr := groups[key]
		times := make([]time.Time, 0, len(gr.values))
		for t := range gr.values {
			times = append(times, t)
		}
		sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
		points := make([]schema.MetricPoint, len(times))
		for i, t := range times {
			points[i] = schema.MetricPoint{Timestamp: t, Value: reduce(gr.values[t])}
		}
		service := ""
		if len(gr.names) == 1 {
			for n := range gr.names {
				service = n
			}
		}
		name := ""
		if len(in) > 0 {
			name = in[0].Name
		}
		out = append(out, schema.MetricSeries{
			Name:     name,
			Service:  service,
			Labels:   gr.labels,
			Points:   points,
			Metadata: map[string]any{"source": "proxmox", "aggregation": agg, "seriesCount": gr.count},
		})
	}
	return out
}

func seriesKey(s schema.MetricSeries) string {
	keys := make([]string, 0, len(s.Labels))
	for k := range s.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(s.Service)
	for _, k := range keys {
		fmt.Fprintf(&b, "|%s=%v", k, s.Labels[k])
	}
	return b.String()
}

// number reads an RRD value, which may be a JSON number or numeric string.
func number(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case string:
		var err error
		if f, err = strconv.ParseFloat(x, 64); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}
