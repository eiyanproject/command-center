// Package actions loads actions.yaml, validates it, and renders argv with
// validated parameters. Commands are argv arrays; params are substituted per
// element; `sh -c` actions may not interpolate params (command injection, T3).
package actions

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Param struct {
	Name    string   `yaml:"name" json:"name"`
	Type    string   `yaml:"type" json:"type"` // string,int,enum,bool
	Pattern string   `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	Options []string `yaml:"options,omitempty" json:"options,omitempty"`
	Default string   `yaml:"default,omitempty" json:"default,omitempty"`
	Min     *int     `yaml:"min,omitempty" json:"min,omitempty"`
	Max     *int     `yaml:"max,omitempty" json:"max,omitempty"`
	re      *regexp.Regexp
}

// TargetRule restricts where an action may run. Empty fields match anything.
type TargetRule struct {
	Kind     string `yaml:"kind,omitempty" json:"kind,omitempty"` // lxc | vm | node
	OSFamily string `yaml:"os,omitempty" json:"os,omitempty"`
	Node     string `yaml:"node,omitempty" json:"node,omitempty"`
	Tag      string `yaml:"tag,omitempty" json:"tag,omitempty"`
	Running  bool   `yaml:"running,omitempty" json:"running,omitempty"`
}

type Action struct {
	Slug        string     `yaml:"slug" json:"slug"`
	Name        string     `yaml:"name" json:"name"`
	Icon        string     `yaml:"icon,omitempty" json:"icon,omitempty"`
	Color       string     `yaml:"color,omitempty" json:"color,omitempty"`
	Category    string     `yaml:"category,omitempty" json:"category,omitempty"`
	Executor    string     `yaml:"executor" json:"executor"` // pct_exec | qm_guest | host
	Command     []string   `yaml:"command" json:"command"`
	Targets     TargetRule `yaml:"targets,omitempty" json:"targets"`
	Danger      string     `yaml:"danger,omitempty" json:"danger"` // safe | confirm | type_to_confirm
	Timeout     int        `yaml:"timeout,omitempty" json:"timeout"`
	Parallelism int        `yaml:"parallelism,omitempty" json:"parallelism"`
	Params      []Param    `yaml:"params,omitempty" json:"params"`
}

var (
	slugRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	placeRe = regexp.MustCompile(`\{\{\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*\}\}`)
	shells  = map[string]bool{"sh": true, "bash": true, "ash": true, "dash": true, "zsh": true}
)

// Validate checks one action and compiles its param patterns.
func (a *Action) Validate() error {
	if !slugRe.MatchString(a.Slug) {
		return fmt.Errorf("slug %q must match %s", a.Slug, slugRe)
	}
	if a.Name == "" {
		return fmt.Errorf("%s: name is required", a.Slug)
	}
	switch a.Executor {
	case "pct_exec", "qm_guest", "host":
	default:
		return fmt.Errorf("%s: executor %q must be pct_exec, qm_guest or host", a.Slug, a.Executor)
	}
	if len(a.Command) == 0 || a.Command[0] == "" {
		return fmt.Errorf("%s: command must be a non-empty argv array", a.Slug)
	}
	switch a.Danger {
	case "":
		a.Danger = "safe"
	case "safe", "confirm", "type_to_confirm":
	default:
		return fmt.Errorf("%s: danger %q must be safe, confirm or type_to_confirm", a.Slug, a.Danger)
	}
	if a.Timeout <= 0 {
		a.Timeout = 300
	}
	if a.Timeout > 7200 {
		return fmt.Errorf("%s: timeout above 7200 s", a.Slug)
	}
	if a.Parallelism <= 0 {
		a.Parallelism = 1
	}
	if a.Parallelism > 8 {
		return fmt.Errorf("%s: parallelism above 8", a.Slug)
	}
	seen := map[string]bool{}
	for i := range a.Params {
		p := &a.Params[i]
		if p.Name == "" || seen[p.Name] {
			return fmt.Errorf("%s: param name empty or duplicated", a.Slug)
		}
		seen[p.Name] = true
		switch p.Type {
		case "string":
			if p.Pattern == "" {
				return fmt.Errorf("%s: string param %q needs a pattern", a.Slug, p.Name)
			}
			re, err := regexp.Compile(p.Pattern)
			if err != nil {
				return fmt.Errorf("%s: param %q pattern: %w", a.Slug, p.Name, err)
			}
			p.re = re
		case "int", "bool":
		case "enum":
			if len(p.Options) == 0 {
				return fmt.Errorf("%s: enum param %q needs options", a.Slug, p.Name)
			}
		default:
			return fmt.Errorf("%s: param %q type %q", a.Slug, p.Name, p.Type)
		}
	}
	isShell := len(a.Command) >= 2 && shells[baseName(a.Command[0])] && a.Command[1] == "-c"
	for _, el := range a.Command {
		for _, m := range placeRe.FindAllStringSubmatch(el, -1) {
			if !seen[m[1]] {
				return fmt.Errorf("%s: placeholder {{%s}} is not a declared param", a.Slug, m[1])
			}
			if isShell {
				return fmt.Errorf("%s: sh -c actions cannot interpolate params ({{%s}})", a.Slug, m[1])
			}
		}
	}
	return nil
}

func baseName(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

type Library struct {
	Actions []*Action
	bySlug  map[string]*Action
}

func Parse(b []byte) (*Library, error) {
	var list []*Action
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&list); err != nil && err.Error() != "EOF" {
		return nil, fmt.Errorf("actions.yaml: %w", err)
	}
	l := &Library{bySlug: map[string]*Action{}}
	for _, a := range list {
		if a == nil {
			continue
		}
		if err := a.Validate(); err != nil {
			return nil, err
		}
		if _, dup := l.bySlug[a.Slug]; dup {
			return nil, fmt.Errorf("duplicate slug %q", a.Slug)
		}
		l.bySlug[a.Slug] = a
		l.Actions = append(l.Actions, a)
	}
	return l, nil
}

func Load(path string) (*Library, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func (l *Library) Get(slug string) (*Action, bool) { a, ok := l.bySlug[slug]; return a, ok }

// Marshal renders the library back to YAML (export, N7).
func (l *Library) Marshal() ([]byte, error) { return yaml.Marshal(l.Actions) }

// Render validates params and returns the final argv.
func (a *Action) Render(values map[string]string) ([]string, error) {
	resolved := map[string]string{}
	for _, p := range a.Params {
		v, ok := values[p.Name]
		if !ok || v == "" {
			v = p.Default
		}
		if v == "" && p.Type != "bool" {
			return nil, fmt.Errorf("param %q is required", p.Name)
		}
		switch p.Type {
		case "string":
			if !p.re.MatchString(v) || len(v) > 256 {
				return nil, fmt.Errorf("param %q does not match %s", p.Name, p.Pattern)
			}
		case "int":
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("param %q must be an integer", p.Name)
			}
			if p.Min != nil && n < *p.Min || p.Max != nil && n > *p.Max {
				return nil, fmt.Errorf("param %q out of range", p.Name)
			}
			v = strconv.Itoa(n)
		case "bool":
			if v == "" {
				v = "false"
			}
			if v != "true" && v != "false" {
				return nil, fmt.Errorf("param %q must be true or false", p.Name)
			}
		case "enum":
			ok := false
			for _, o := range p.Options {
				if o == v {
					ok = true
				}
			}
			if !ok {
				return nil, fmt.Errorf("param %q must be one of %v", p.Name, p.Options)
			}
		}
		resolved[p.Name] = v
	}
	for k := range values {
		if _, ok := resolved[k]; !ok {
			return nil, fmt.Errorf("unknown param %q", k)
		}
	}
	argv := make([]string, len(a.Command))
	for i, el := range a.Command {
		argv[i] = placeRe.ReplaceAllStringFunc(el, func(m string) string {
			return resolved[placeRe.FindStringSubmatch(m)[1]]
		})
	}
	return argv, nil
}

// Target is the subset of a guest that rules need.
type Target struct {
	Kind, OSFamily, Node, Status string
	Tags                         []string
}

// Allows reports whether the action may run on t.
func (a *Action) Allows(t Target) bool {
	r := a.Targets
	if a.Executor == "host" {
		return t.Kind == "node"
	}
	if t.Kind == "node" {
		return false
	}
	if a.Executor == "pct_exec" && t.Kind != "lxc" {
		return false
	}
	if a.Executor == "qm_guest" && t.Kind != "vm" {
		return false
	}
	if r.Kind != "" && r.Kind != t.Kind {
		return false
	}
	if r.OSFamily != "" && r.OSFamily != t.OSFamily {
		return false
	}
	if r.Node != "" && r.Node != t.Node {
		return false
	}
	if r.Running && t.Status != "running" {
		return false
	}
	if r.Tag != "" {
		found := false
		for _, g := range t.Tags {
			if g == r.Tag {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}
