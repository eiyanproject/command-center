# Tests for scripts/update-lxc.sh. Sourced by run.sh (uses its t/has/expect).
# shellcheck shell=bash

update() { bash "$REPO/scripts/update-lxc.sh" --no-self-pull "$@"; }

test_update_dry_run_changes_nothing() {
  make_ct 202 cc-a 192.0.2.202
  update > "$T/run"
  has "$T/run" "old0000 -> abc1234"; has "$T/run" "Dry run"
  hasnt "$STUB_LOG" "pct push"; hasnt "$STUB_LOG" "rc-service"
}

test_update_installs_new_version() {
  make_ct 202 cc-a 192.0.2.202
  update --yes > "$T/run" 2>&1
  has "$STUB_CT_ROOT/202/opt/cc/cc" "abc1234"
  has "$STUB_CT_ROOT/202/opt/cc/cc.prev" "old0000"
  has "$STUB_LOG" "rc-service cc restart"
}

test_update_aborts_on_bad_hash() {
  make_ct 202 cc-a 192.0.2.202
  echo tampered >> "$STUB_RELEASE_DIR/cc-linux-amd64"
  if update --yes > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  hasnt "$STUB_LOG" "/opt/cc/cc.new"; has "$STUB_CT_ROOT/202/opt/cc/cc" "old0000"
}

test_update_rolls_back_when_not_ready() {
  make_ct 202 cc-a 192.0.2.202
  export STUB_READY=0
  if update --yes > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$STUB_CT_ROOT/202/opt/cc/cc" "old0000"
  has "$T/run" "rolled back"
}

test_update_never_touches_config() {
  make_ct 202 cc-a 192.0.2.202
  cp "$STUB_CT_ROOT/202/etc/cc/env" "$T/env.before"; cp "$STUB_CT_ROOT/202/etc/cc/actions.yaml" "$T/act.before"
  update --yes > "$T/run" 2>&1
  expect cmp -s "$STUB_CT_ROOT/202/etc/cc/env" "$T/env.before"
  expect cmp -s "$STUB_CT_ROOT/202/etc/cc/actions.yaml" "$T/act.before"
}

test_update_needs_ctid_when_ambiguous() {
  make_ct 202 cc-a 192.0.2.202; make_ct 203 cc-b 192.0.2.203
  if update > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$T/run" "--ctid"
  update --ctid 203 > "$T/run2"; has "$T/run2" "cc-b"
}

test_update_snapshot_and_missing_keys() {
  make_ct 202 cc-a 192.0.2.202
  sed -i '/^CC_SESSION_TTL_MIN=/d' "$STUB_CT_ROOT/202/etc/cc/env"
  update --yes --snapshot > "$T/run" 2>&1
  has "$STUB_LOG" "pct snapshot 202 pre_cc_update_"
  has "$T/run" "CC_SESSION_TTL_MIN"; has "$T/run" "pct rollback 202 pre_cc_update_"
}

t update_dry_run_changes_nothing   test_update_dry_run_changes_nothing
t update_installs_new_version      test_update_installs_new_version
t update_aborts_on_bad_hash        test_update_aborts_on_bad_hash

test_update_runs_the_after_update_check() {
  make_ct 202 cc-a 192.0.2.202
  update --yes > "$T/run" 2>&1
  has "$STUB_LOG" "smoke http://192.0.2.202:8090"
  has "$T/run" "smoke: 4 ok"
}

test_update_failed_check_keeps_the_update_and_points_back() {
  make_ct 202 cc-a 192.0.2.202
  export STUB_SMOKE_OK=0
  if update --yes --snapshot > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$T/run" "FAIL main-page"
  has "$T/run" "after-update check failed"
  has "$T/run" "pct rollback 202"
  # No automatic rollback: the new binary stays.
  has "$STUB_CT_ROOT/202/opt/cc/cc" "abc1234"
}
t update_runs_the_after_update_check test_update_runs_the_after_update_check
t update_failed_check_points_back test_update_failed_check_keeps_the_update_and_points_back
t update_rolls_back_when_not_ready test_update_rolls_back_when_not_ready
t update_never_touches_config      test_update_never_touches_config
t update_needs_ctid_when_ambiguous test_update_needs_ctid_when_ambiguous
t update_snapshot_and_missing_keys test_update_snapshot_and_missing_keys

test_update_standalone_download() {
  make_ct 202 cc-a 192.0.2.202
  mkdir -p "$T/command-center"; cp "$REPO/scripts/update-lxc.sh" "$T/command-center/"
  cp "$REPO/scripts/lib.sh" "$STUB_RELEASE_DIR/lib.sh"
  export CC_RAW_BASE="https://example.invalid/raw" CC_REPO_URL="$REPO"
  bash "$T/command-center/update-lxc.sh" > "$T/run" 2>&1 || { cat "$T/run"; return 1; }
  has "$T/run" "Dry run"; expect [ -e "$T/command-center/.git" ]
}
t update_standalone_download       test_update_standalone_download
