package actions

import (
	"strings"
	"testing"
)

const good = `
- slug: restart-service
  name: Restart service
  executor: pct_exec
  command: ["systemctl", "restart", "{{ service }}"]
  danger: confirm
  params:
    - name: service
      type: string
      pattern: '^[a-zA-Z0-9@._-]+$'
- slug: apt-upgrade
  name: Update packages
  executor: pct_exec
  command: ["sh", "-c", "apt-get update && apt-get -y upgrade"]
  targets: { kind: lxc, os: debian, running: true }
  parallelism: 3
  timeout: 900
`

func TestParseAndRender(t *testing.T) {
	l, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := l.Get("restart-service")
	argv, err := a.Render(map[string]string{"service": "nginx"})
	if err != nil || strings.Join(argv, " ") != "systemctl restart nginx" {
		t.Fatalf("argv=%v err=%v", argv, err)
	}
	u, _ := l.Get("apt-upgrade")
	if u.Parallelism != 3 || u.Timeout != 900 || u.Danger != "safe" {
		t.Fatalf("defaults wrong: %+v", u)
	}
}

func TestInjectionRejected(t *testing.T) {
	l, _ := Parse([]byte(good))
	a, _ := l.Get("restart-service")
	for _, bad := range []string{"nginx; rm -rf /", "$(reboot)", "a b", "`id`", "x\nid", ""} {
		if _, err := a.Render(map[string]string{"service": bad}); err == nil {
			t.Errorf("value %q must be rejected", bad)
		}
	}
	if _, err := a.Render(map[string]string{"service": "nginx", "extra": "1"}); err == nil {
		t.Error("unknown param must be rejected")
	}
}

func TestShellActionsCannotInterpolate(t *testing.T) {
	_, err := Parse([]byte(`
- slug: bad
  name: bad
  executor: pct_exec
  command: ["sh", "-c", "echo {{ x }}"]
  params: [{name: x, type: string, pattern: '^a$'}]
`))
	if err == nil || !strings.Contains(err.Error(), "cannot interpolate") {
		t.Fatalf("want interpolation error, got %v", err)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]string{
		"undeclared placeholder": `[{slug: a, name: a, executor: host, command: ["echo","{{ q }}"]}]`,
		"bad executor":           `[{slug: a, name: a, executor: ssh, command: ["x"]}]`,
		"bad slug":               `[{slug: "A b", name: a, executor: host, command: ["x"]}]`,
		"string without pattern": `[{slug: a, name: a, executor: host, command: ["x"], params: [{name: p, type: string}]}]`,
		"bad danger":             `[{slug: a, name: a, executor: host, command: ["x"], danger: nuclear}]`,
		"duplicate slug":         `[{slug: a, name: a, executor: host, command: ["x"]},{slug: a, name: b, executor: host, command: ["y"]}]`,
		"unknown field":          `[{slug: a, name: a, executor: host, command: ["x"], sudo: true}]`,
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestTypedParams(t *testing.T) {
	one, ten := 1, 10
	a := &Action{Slug: "a", Name: "a", Executor: "host", Command: []string{"x", "{{n}}", "{{m}}", "{{b}}"},
		Params: []Param{{Name: "n", Type: "int", Min: &one, Max: &ten}, {Name: "m", Type: "enum", Options: []string{"fast", "slow"}}, {Name: "b", Type: "bool"}}}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	argv, err := a.Render(map[string]string{"n": "5", "m": "fast"})
	if err != nil || strings.Join(argv, ",") != "x,5,fast,false" {
		t.Fatalf("%v %v", argv, err)
	}
	if _, err := a.Render(map[string]string{"n": "11", "m": "fast"}); err == nil {
		t.Error("range")
	}
	if _, err := a.Render(map[string]string{"n": "5", "m": "other"}); err == nil {
		t.Error("enum")
	}
}

func TestAllowsAndRoundTrip(t *testing.T) {
	l, _ := Parse([]byte(good))
	u, _ := l.Get("apt-upgrade")
	if !u.Allows(Target{Kind: "lxc", OSFamily: "debian", Status: "running"}) {
		t.Error("should allow debian running lxc")
	}
	if u.Allows(Target{Kind: "lxc", OSFamily: "alpine", Status: "running"}) {
		t.Error("alpine not allowed")
	}
	if u.Allows(Target{Kind: "lxc", OSFamily: "debian", Status: "stopped"}) {
		t.Error("stopped not allowed")
	}
	if u.Allows(Target{Kind: "vm", OSFamily: "debian", Status: "running"}) {
		t.Error("pct_exec never on a vm")
	}
	b, err := l.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	l2, err := Parse(b)
	if err != nil || len(l2.Actions) != 2 {
		t.Fatalf("round trip: %v", err)
	}
}

// The shipped library must always load and lint (F3).
func TestShippedActionsYAMLIsValid(t *testing.T) {
	l, err := Load("../../deploy/actions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Actions) < 8 {
		t.Fatalf("only %d actions", len(l.Actions))
	}
	if a, ok := l.Get("expected-votes-1"); !ok || a.Danger != "type_to_confirm" || a.Executor != "host" {
		t.Fatalf("cluster action missing or unsafe: %+v", a)
	}
	j, _ := l.Get("journal-tail")
	if argv, err := j.Render(nil); err != nil || argv[2] != "50" {
		t.Fatalf("default int param: %v %v", argv, err)
	}
}

// "Update systems" runs homelab's update playbook on eiyan2, the node with
// the homelab checkout and Ansible (homelab docs/UPDATES.md). The choices
// are ansible/update-systems.json's names plus "all".
func TestShippedUpdateSystemsAction(t *testing.T) {
	l, err := Load("../../deploy/actions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	a, ok := l.Get("update-systems")
	if !ok {
		t.Fatal("update-systems action missing")
	}
	if a.Executor != "host" || a.Danger != "confirm" || a.Targets.Kind != "node" || a.Targets.Node != "eiyan2" || a.Timeout != 3600 {
		t.Fatalf("wrong shape: %+v", a)
	}
	want := []string{"all", "learnbox", "recipe-catalog", "homelab-monitoring", "homelab"}
	if len(a.Params) != 1 || strings.Join(a.Params[0].Options, ",") != strings.Join(want, ",") {
		t.Fatalf("choices: %+v", a.Params)
	}
	argv, err := a.Render(map[string]string{"system": "learnbox"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(argv, " "); got != "/home/scripts/homelab/scripts/ansible.sh update --yes -e only=learnbox" {
		t.Fatalf("argv: %s", got)
	}
	if _, err := a.Render(map[string]string{"system": "command-center"}); err == nil {
		t.Fatal("a system outside the list must be refused")
	}
}
