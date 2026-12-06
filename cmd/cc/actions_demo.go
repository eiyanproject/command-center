package main

// demoActions is a small library for `cc demo`; the real one is actions.yaml.
const demoActions = `
- slug: uptime
  name: Uptime
  icon: clock
  category: Status
  executor: pct_exec
  command: ["uptime"]
  targets: { running: true }
- slug: apt-upgrade
  name: Update packages
  icon: package
  color: blue
  category: Maintenance
  executor: pct_exec
  command: ["sh", "-c", "apt-get update && DEBIAN_FRONTEND=noninteractive apt-get -y upgrade"]
  targets: { kind: lxc, os: debian, running: true }
  danger: confirm
  timeout: 900
  parallelism: 3
- slug: apk-upgrade
  name: Update packages (Alpine)
  icon: package
  color: blue
  category: Maintenance
  executor: pct_exec
  command: ["sh", "-c", "apk update && apk upgrade"]
  targets: { kind: lxc, os: alpine, running: true }
  danger: confirm
  timeout: 600
- slug: restart-service
  name: Restart service
  icon: rotate-cw
  category: Maintenance
  executor: pct_exec
  command: ["systemctl", "restart", "{{ service }}"]
  danger: confirm
  targets: { kind: lxc, running: true }
  params:
    - name: service
      type: string
      pattern: '^[a-zA-Z0-9@._-]+$'
- slug: failing-demo
  name: Failing command (demo)
  category: Status
  executor: pct_exec
  command: ["false-fail"]
  targets: { running: true }
`
