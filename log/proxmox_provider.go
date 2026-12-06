// Package log implements an OpsOrch log provider backed by the Proxmox VE
// task history: VM and container lifecycle actions, migrations, backups,
// console sessions and node maintenance, with who ran them and how they
// ended.
package log

import (
	"context"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corelog "github.com/opsorch/opsorch-core/log"
	"github.com/opsorch/opsorch-core/schema"

	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox"
)

// ProviderName is the name the provider registers under with OpsOrch Core.
const ProviderName = "proxmox"

const (
	defaultLimit           = 100
	maxLimit               = 1000
	defaultMaxTasksPerNode = 1000
	defaultRange           = time.Hour
	fetchConcurrency       = 8
)

// taskNames gives readable names to common Proxmox task types.
var taskNames = map[string]string{
	"qmstart": "Start VM", "qmstop": "Stop VM", "qmshutdown": "Shut down VM",
	"qmreboot": "Reboot VM", "qmreset": "Reset VM", "qmsuspend": "Suspend VM",
	"qmresume": "Resume VM", "qmigrate": "Migrate VM", "qmclone": "Clone VM",
	"qmcreate": "Create VM", "qmdestroy": "Destroy VM", "qmrestore": "Restore VM",
	"qmconfig": "Configure VM", "qmsnapshot": "Snapshot VM", "qmrollback": "Roll back VM",
	"qmdelsnapshot": "Delete VM snapshot", "qmmove": "Move VM disk",
	"vzstart": "Start CT", "vzstop": "Stop CT", "vzshutdown": "Shut down CT",
	"vzreboot": "Reboot CT", "vzmigrate": "Migrate CT", "vzcreate": "Create CT",
	"vzdestroy": "Destroy CT", "vzrestore": "Restore CT", "vzsnapshot": "Snapshot CT",
	"vzrollback": "Roll back CT", "vzdelsnapshot": "Delete CT snapshot",
	"vzdump": "Backup", "vncproxy": "Console", "vncshell": "Shell", "termproxy": "Console",
	"spiceproxy": "Console", "aptupdate": "Update package database",
	"srvstart": "Start service", "srvstop": "Stop service", "srvrestart": "Restart service",
	"srvreload": "Reload service", "startall": "Start all guests", "stopall": "Stop all guests",
	"migrateall": "Migrate all guests", "hamigrate": "HA migrate", "hastart": "HA start",
	"hastop": "HA stop", "download": "Download", "imgcopy": "Copy image",
}

// task is one entry of GET /nodes/{node}/tasks.
type task struct {
	UPID      string          `json:"upid"`
	Node      string          `json:"node"`
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	User      string          `json:"user"`
	TokenID   string          `json:"tokenid"`
	Status    string          `json:"status"`
	StartTime proxmox.FlexInt `json:"starttime"`
	EndTime   proxmox.FlexInt `json:"endtime"`
}

type node struct {
	Node   string `json:"node"`
	Status string `json:"status"`
}

// Provider serves Proxmox task history as logs.
type Provider struct {
	client          *proxmox.Client
	scope           proxmox.ScopeMapping
	maxTasksPerNode int
	now             func() time.Time
}

func init() {
	_ = corelog.RegisterProvider(ProviderName, func(cfg map[string]any) (corelog.Provider, error) {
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
	maxTasks := proxmox.Int(raw, "maxTasksPerNode")
	if maxTasks <= 0 {
		maxTasks = defaultMaxTasksPerNode
	}
	return &Provider{
		client:          client,
		scope:           proxmox.ParseScopeMapping(raw),
		maxTasksPerNode: maxTasks,
		now:             time.Now,
	}, nil
}

// Query returns tasks that started within [start, end], newest first.
func (p *Provider) Query(ctx context.Context, q schema.LogQuery) (schema.LogEntries, error) {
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
		return schema.LogEntries{}, proxmox.BadRequest("proxmox: start (%s) must be before end (%s)", start.Format(time.RFC3339), end.Format(time.RFC3339))
	}
	limit := q.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}

	filters := p.scope.ScopeFilters(q.Scope)
	var search string
	var severities map[string]bool
	if e := q.Expression; e != nil {
		for _, f := range e.Filters {
			nf, err := proxmox.NewFilter(f.Field, f.Operator, f.Value)
			if err != nil {
				return schema.LogEntries{}, err
			}
			filters = append(filters, nf)
		}
		search = strings.ToLower(strings.TrimSpace(e.Search))
		if len(e.SeverityIn) > 0 {
			severities = map[string]bool{}
			for _, s := range e.SeverityIn {
				severities[strings.ToLower(s)] = true
			}
		}
	}

	// Narrow the API calls where an equality filter allows it; every filter
	// is still applied to the results below.
	params := url.Values{
		"since":  {strconv.FormatInt(start.Unix(), 10)},
		"until":  {strconv.FormatInt(end.Unix(), 10)},
		"limit":  {strconv.Itoa(p.maxTasksPerNode)},
		"source": {"all"},
	}
	onlyNode := ""
	for _, f := range filters {
		if f.Operator != "=" {
			continue
		}
		switch f.Label {
		case "vmid":
			params.Set("vmid", f.Value)
		case "task":
			params.Set("typefilter", f.Value)
		case "node":
			onlyNode = f.Value
		}
	}

	var nodes []node
	if err := p.client.Get(ctx, "/nodes", nil, &nodes); err != nil {
		return schema.LogEntries{}, err
	}
	resources, err := p.client.Resources(ctx)
	if err != nil {
		return schema.LogEntries{}, err
	}
	guests := map[string]proxmox.Resource{}
	for _, r := range resources {
		if r.IsGuest() {
			guests[strconv.FormatInt(int64(r.VMID), 10)] = r
		}
	}

	var targets []string
	for _, n := range nodes {
		if n.Status != "" && n.Status != "online" {
			continue // offline nodes cannot answer
		}
		if onlyNode != "" && !strings.EqualFold(n.Node, onlyNode) {
			continue
		}
		targets = append(targets, n.Node)
	}

	results := make([][]task, len(targets))
	errs := make([]error, len(targets))
	sem := make(chan struct{}, fetchConcurrency)
	var wg sync.WaitGroup
	for i, n := range targets {
		wg.Add(1)
		go func(i int, n string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = p.client.Get(ctx, "/nodes/"+url.PathEscape(n)+"/tasks", params, &results[i])
		}(i, n)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return schema.LogEntries{}, err
		}
	}

	entries := []schema.LogEntry{}
	for _, tasks := range results {
		for _, t := range tasks {
			started := time.Unix(int64(t.StartTime), 0).UTC()
			if started.Before(start) || started.After(end) {
				continue
			}
			e := toEntry(t, guests)
			if severities != nil && !severities[e.Severity] {
				continue
			}
			if !proxmox.MatchAll(filters, e.Labels) {
				continue
			}
			if search != "" && !strings.Contains(strings.ToLower(e.Message), search) &&
				!strings.Contains(strings.ToLower(t.UPID), search) {
				continue
			}
			entries = append(entries, e)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.After(entries[j].Timestamp) })
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return schema.LogEntries{Entries: entries}, nil
}

// toEntry converts a task into a normalized log entry.
func toEntry(t task, guests map[string]proxmox.Resource) schema.LogEntry {
	outcome, severity := classify(t)
	labels := map[string]string{"node": t.Node, "task": t.Type, "status": outcome}
	if t.User != "" {
		labels["user"] = t.User
	}
	service := t.Node
	target := t.ID
	if g, ok := guests[t.ID]; ok && t.ID != "" {
		for k, v := range g.Labels() {
			switch k {
			case "type":
				labels["guestType"] = v
			case "status", "node":
				// keep the task's own status and node
			default:
				labels[k] = v
			}
		}
		service = g.DisplayName()
		target = t.ID + " (" + g.DisplayName() + ")"
	} else {
		labels["name"] = t.Node
		if _, err := strconv.Atoi(t.ID); err == nil {
			labels["vmid"] = t.ID // guest that no longer exists
		}
	}

	action := taskNames[t.Type]
	if action == "" {
		action = t.Type
	}
	msg := action
	if target != "" {
		msg += " " + target
	}
	who := t.User
	if t.TokenID != "" {
		who += "!" + t.TokenID
	}
	if who != "" {
		msg += " by " + who
	}
	msg += " on " + t.Node + ": " + statusText(t)

	fields := map[string]any{
		"upid":       t.UPID,
		"taskType":   t.Type,
		"startTime":  time.Unix(int64(t.StartTime), 0).UTC(),
		"statusText": statusText(t),
	}
	if t.ID != "" {
		fields["target"] = t.ID
	}
	if t.EndTime > 0 {
		fields["endTime"] = time.Unix(int64(t.EndTime), 0).UTC()
		fields["durationSeconds"] = int64(t.EndTime - t.StartTime)
	}

	return schema.LogEntry{
		Timestamp: time.Unix(int64(t.StartTime), 0).UTC(),
		Message:   msg,
		Severity:  severity,
		Service:   service,
		Labels:    labels,
		Fields:    fields,
		Metadata:  map[string]any{"source": "proxmox", "upid": t.UPID},
	}
}

func statusText(t task) string {
	if t.Status == "" {
		return "running"
	}
	return t.Status
}

// classify maps a task status to an outcome label and normalized severity.
func classify(t task) (outcome, severity string) {
	s := strings.TrimSpace(t.Status)
	switch {
	case s == "" || strings.EqualFold(s, "running"):
		return "running", "info"
	case s == "OK":
		return "ok", "info"
	case strings.HasPrefix(strings.ToUpper(s), "WARNINGS"):
		return "warning", "warning"
	default:
		return "error", "error"
	}
}
