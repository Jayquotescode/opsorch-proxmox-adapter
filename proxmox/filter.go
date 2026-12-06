package proxmox

import (
	"regexp"
	"strings"

	"github.com/opsorch/opsorch-core/schema"
)

// Filter is a label condition. Operators:
//
//	=, !=        case-insensitive equality
//	=~, !~       anchored regular expression (Prometheus style)
//	regex        unanchored regular expression search
//	contains     case-insensitive substring
//
// The label "tag" matches if any of the resource's tags matches; for the
// negative operators no tag may match.
type Filter struct {
	Label    string
	Operator string
	Value    string
	re       *regexp.Regexp
}

// NewFilter validates the operator and compiles regular expressions.
func NewFilter(label, op, value string) (Filter, error) {
	f := Filter{Label: label, Operator: op, Value: value}
	if f.Operator == "" {
		f.Operator = "="
	}
	switch f.Operator {
	case "=", "!=", "contains":
	case "=~", "!~":
		re, err := regexp.Compile("^(?:" + value + ")$")
		if err != nil {
			return f, BadRequest("proxmox: bad regex for %s: %v", label, err)
		}
		f.re = re
	case "regex":
		re, err := regexp.Compile(value)
		if err != nil {
			return f, BadRequest("proxmox: bad regex for %s: %v", label, err)
		}
		f.re = re
	default:
		return f, BadRequest("proxmox: unsupported operator %q on %s", f.Operator, label)
	}
	return f, nil
}

func (f Filter) negative() bool { return f.Operator == "!=" || f.Operator == "!~" }

func (f Filter) matchOne(v string) bool {
	switch f.Operator {
	case "=", "!=":
		return strings.EqualFold(v, f.Value)
	case "contains":
		return strings.Contains(strings.ToLower(v), strings.ToLower(f.Value))
	default:
		return f.re.MatchString(v)
	}
}

// Match applies the filter to a label set. A missing label never matches a
// positive operator and always matches a negative one.
func (f Filter) Match(labels map[string]string) bool {
	var values []string
	if f.Label == "tag" {
		values = strings.Split(labels["tags"], ";")
	} else if v, ok := labels[f.Label]; ok {
		values = []string{v}
	}
	hit := false
	for _, v := range values {
		if v != "" && f.matchOne(v) {
			hit = true
			break
		}
	}
	if f.negative() {
		return !hit
	}
	return hit
}

// MatchAll reports whether every filter matches.
func MatchAll(filters []Filter, labels map[string]string) bool {
	for _, f := range filters {
		if !f.Match(labels) {
			return false
		}
	}
	return true
}

// ScopeMapping says which label scope.team and scope.environment map to.
type ScopeMapping struct {
	TeamLabel        string // default "pool"
	EnvironmentLabel string // default "tag"
}

// ParseScopeMapping reads teamLabel/environmentLabel from a config map.
func ParseScopeMapping(raw map[string]any) ScopeMapping {
	m := ScopeMapping{TeamLabel: Str(raw, "teamLabel"), EnvironmentLabel: Str(raw, "environmentLabel")}
	if m.TeamLabel == "" {
		m.TeamLabel = "pool"
	}
	if m.EnvironmentLabel == "" {
		m.EnvironmentLabel = "tag"
	}
	return m
}

// ScopeFilters turns an OpsOrch scope into equality filters. scope.service
// matches the guest (or node) name, which is how NetBox names the same VM.
func (m ScopeMapping) ScopeFilters(s schema.QueryScope) []Filter {
	var out []Filter
	add := func(label, value string) {
		if value != "" {
			f, _ := NewFilter(label, "=", value) // "=" never fails
			out = append(out, f)
		}
	}
	add("name", s.Service)
	add(m.TeamLabel, s.Team)
	add(m.EnvironmentLabel, s.Environment)
	return out
}
