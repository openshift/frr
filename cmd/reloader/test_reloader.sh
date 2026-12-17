#!/bin/bash
# Local test harness for frr-reloader.sh revision correlation (OPNET-838).
# Runs the real reloader script against a stubbed frr-reload.py and vtysh.
# The stub RECORDS the exact input it consumed (stamp + identities), and
# every case asserts the current-proof precondition - the applied stamp
# must equal the published stamp - not just the file contents:
#   boot, success, failed reload, interrupted reload, pending reload,
#   concurrent overwrite, delete-and-recreate with the same generation,
#   unchanged-VIP-revision apply (pending/failed), snapshot-copy failure
#   (fail closed), and reloader restart reconciliation: mismatched stamps
#   reapplies, matching valid stamps must NOT invoke a reload.
#
# Run: bash cmd/reloader/test_reloader.sh   (exit 0 = all cases pass)

set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SHARED_VOLUME="$(mktemp -d)"
BIN_DIR="$(mktemp -d)"
export SHARED_VOLUME

cleanup() {
  [ -n "${REL_PID:-}" ] && kill "$REL_PID" 2>/dev/null
  rm -rf "$SHARED_VOLUME" "$BIN_DIR"
}
trap cleanup EXIT

# Stub frr-reload.py: sleeps/fails/dies per control files, and records the
# stamp + identity header of the exact input file it consumed (--reload).
cat > "$BIN_DIR/python3" <<'STUB'
#!/bin/bash
if [ "$1" != "/usr/lib/frr/frr-reload.py" ]; then exec /usr/bin/python3 "$@"; fi
INPUT="${@: -1}"   # the config file is the last argument
if [ -f "$RELOAD_STUB_SLEEP" ]; then sleep "$(cat "$RELOAD_STUB_SLEEP")"; fi
if [ "$2" = "--reload" ]; then
  [ -n "${RELOAD_STUB_RELOADS:-}" ] && echo "reload $$" >> "$RELOAD_STUB_RELOADS"
  grep '^! frrk8s-' "$INPUT" | sed 's/^! //' > "$RELOAD_STUB_CONSUMED" || : > "$RELOAD_STUB_CONSUMED"
fi
if [ -f "$RELOAD_STUB_DIE" ]; then kill -TERM $$; sleep 5; fi
if [ -f "$RELOAD_STUB_FAIL" ] && [ "$2" = "--reload" ]; then
  echo "stub failure" >&2
  exit 1
fi
exit 0
STUB
cat > "$BIN_DIR/vtysh" <<'VSTUB'
#!/bin/bash
echo "stub running config"
VSTUB
chmod +x "$BIN_DIR/python3" "$BIN_DIR/vtysh"
export PATH="$BIN_DIR:$PATH"
export RELOAD_STUB_SLEEP="$SHARED_VOLUME/stub-sleep"
export RELOAD_STUB_FAIL="$SHARED_VOLUME/stub-fail"
export RELOAD_STUB_DIE="$SHARED_VOLUME/stub-die"
export RELOAD_STUB_CONSUMED="$SHARED_VOLUME/stub-consumed"
export RELOAD_STUB_RELOADS="$SHARED_VOLUME/stub-reloads"

INPUT="$SHARED_VOLUME/frr.conf"
APPLIED="$SHARED_VOLUME/applied-revisions"
CONSUMED="$SHARED_VOLUME/stub-consumed"
SNAPSHOT="$SHARED_VOLUME/reload-input.conf"

STAMP=1000
# publish <stamp> (content on stdin): atomic publish like the Go writer
# (temp + rename) with the caller-supplied fresh input stamp, mirroring
# the controller. The stamp is generated in the caller so pipeline
# subshells cannot reset it.
publish() {
  local stamp="$1"
  local tmp; tmp="$(mktemp "$SHARED_VOLUME/.frr.conf.tmp-XXXXXX")"
  { echo "! frrk8s-input $stamp"; cat; } > "$tmp"
  chmod 600 "$tmp"
  mv -f "$tmp" "$INPUT"
}
hdr() { echo "! frrk8s-revision $1 $2 $3"; }
hdr() { echo "! frrk8s-revision $1 $2 $3"; }

start_reloader() {
  bash "$SCRIPT_DIR/frr-reloader.sh" >/dev/null 2>&1 &
  REL_PID=$!
  for _ in $(seq 50); do [ -f "$SHARED_VOLUME/reloader.pid" ] && break; sleep 0.1; done
}

wait_applied() { # wait until applied-revisions contains "$1"
  local want="$1"
  for _ in $(seq 100); do
    [ -f "$APPLIED" ] && grep -qF "$want" "$APPLIED" && return 0
    sleep 0.2
  done
  return 1
}

fail=0
check() { # name expected-applied-content
  local name="$1" expected="$2" got
  if [ ! -f "$APPLIED" ]; then got="<absent>"; else got="$(cat "$APPLIED")"; fi
  if [ "$got" = "$expected" ]; then
    echo "PASS: $name"
  else
    echo "FAIL: $name (expected '$expected', got '$got')"
    fail=1
  fi
}
check_consumed() { # name expected-content
  local name="$1" expected="$2" got
  got="$(cat "$CONSUMED" 2>/dev/null || echo "<none>")"
  if [ "$got" = "$expected" ]; then
    echo "PASS: $name"
  else
    echo "FAIL: $name (consumed '$got', wanted '$expected')"
    fail=1
  fi
}
# The current-proof precondition: the applied advertisement must carry the
# stamp of the CURRENT published input. Asserting the stamps is asserting
# the externally visible validity signal, whose gauge is a mechanical
# function of exactly this equality (reloader.IsCurrentProof).
check_current() { # name published-stamp
  local name="$1" published="$2" applied
  applied="$(grep '^frrk8s-input ' "$APPLIED" 2>/dev/null | head -1)"
  if [ "$applied" = "frrk8s-input $published" ]; then
    echo "PASS: $name"
  else
    echo "FAIL: $name (applied '$applied', published stamp is $published - current proof unavailable)"
    fail=1
  fi
}
check_not_current() { # name published-stamp
  local name="$1" published="$2" applied
  applied="$(grep '^frrk8s-input ' "$APPLIED" 2>/dev/null | head -1)"
  if [ "$applied" = "frrk8s-input $published" ]; then
    echo "FAIL: $name (stale advertisement still matches published stamp $published)"
    fail=1
  else
    echo "PASS: $name (current proof unavailable, as required)"
  fi
}
hup() { kill -HUP "$(cat "$SHARED_VOLUME/reloader.pid")"; }
# reload_count: how many --reload invocations the stub has recorded.
reload_count() {
  if [ -f "$RELOAD_STUB_RELOADS" ]; then wc -l < "$RELOAD_STUB_RELOADS"; else echo 0; fi
}

start_reloader

# 1) BOOT: no publish, no advertisement - no current proof.
check "boot: advertisement absent" "<absent>"

# 2) SUCCESS: the stamped input reloads cleanly; the advertisement carries
#    the consumed snapshot's stamp and identities, matching the published
#    input - current proof available.
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-AAA 3; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
rm -f "$RELOAD_STUB_SLEEP" "$RELOAD_STUB_FAIL" "$RELOAD_STUB_DIE"
hup; wait_applied "frrk8s-input $S" || { echo "FAIL: success reload never recorded"; fail=1; }
check_current "success: current proof available" "$S"
check_consumed "success: consumed the stamped snapshot" "frrk8s-input $S
frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 3"

# 3) FAILED RELOAD: a new publish (new stamp) fails to apply. The old
#    advertisement survives as history but its stamp no longer matches
#    the published input - current proof unavailable, and the new input
#    was consumed but not advertised.
OLD_S=$S
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-AAA 4; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
touch "$RELOAD_STUB_FAIL"
hup; sleep 2
check_not_current "failed reload: current proof unavailable" "$S"
check_consumed "failed reload: consumed the new input without advertising it" "frrk8s-input $S
frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 4"
rm -f "$RELOAD_STUB_FAIL"

# 4) INTERRUPTED RELOAD: the reload process dies mid-apply; the
#    advertisement keeps the old stamp - not current proof.
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-AAA 5; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
touch "$RELOAD_STUB_DIE"
hup; sleep 2
check_not_current "interrupted reload: current proof unavailable" "$S"
rm -f "$RELOAD_STUB_DIE"

# 5) PENDING RELOAD: while the reload is in flight, the advertisement
#    keeps the old stamp - current proof unavailable even though the
#    VIP identity in the pending input is unchanged.
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-AAA 5; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
echo 3 > "$RELOAD_STUB_SLEEP"
hup; sleep 1
check_not_current "pending reload: current proof unavailable (identity unchanged)" "$S"
rm -f "$RELOAD_STUB_SLEEP"
wait_applied "frrk8s-input $S" || { echo "FAIL: pending reload never completed"; fail=1; }
check_current "completed pending reload: current proof restored" "$S"

# 6) CONCURRENT OVERWRITE: a reload starts on input A; the writer
#    publishes input B mid-flight. The reload consumed and advertises A;
#    with B published, current proof is unavailable until B is applied.
SA=$S
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-AAA 7; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); SA=$STAMP; publish "$SA" <<< "$body"
echo 3 > "$RELOAD_STUB_SLEEP"
hup; sleep 1
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-AAA 8; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); SB=$STAMP; publish "$SB" <<< "$body"
rm -f "$RELOAD_STUB_SLEEP"
wait_applied "frrk8s-input $SA" || { echo "FAIL: overwrite reload never completed"; fail=1; }
check_consumed "concurrent overwrite: consumed the snapshot (A)" "frrk8s-input $SA
frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 7"
check_not_current "concurrent overwrite: proof unavailable for B until applied" "$SB"
hup; wait_applied "frrk8s-input $SB" || { echo "FAIL: B never applied"; fail=1; }
check_current "concurrent overwrite: B applied, proof restored" "$SB"

# 7) RECREATE WITH THE SAME GENERATION: the new object keeps generation 7
#    but has a new UID; the identity - and the stamp - change together.
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-BBB 7; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
hup; wait_applied "frrk8s-input $S" || { echo "FAIL: recreate reload never completed"; fail=1; }
check_current "recreated object: current proof with the new UID" "$S"

# 8) UNCHANGED VIP REVISION, OTHER SOURCE CHANGED: a new publish keeps
#    bgp-vip at (uid-BBB, 7) but changes metallb; the apply fails.
#    Nothing may look current even though the VIP identity is unchanged.
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-BBB 7; hdr "openshift-frr-k8s/metallb" uid-CCC 2; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
touch "$RELOAD_STUB_FAIL"
hup; sleep 2
check_not_current "failed apply, unchanged VIP revision: current proof unavailable" "$S"
rm -f "$RELOAD_STUB_FAIL"
hup; wait_applied "frrk8s-input $S" || { echo "FAIL: retry never completed"; fail=1; }
check_current "successful retry: proof restored" "$S"
S8=$S

# 9) SNAPSHOT-COPY FAILURE FAILS CLOSED: the snapshot cannot be written;
#    no reload runs, the failure is reported, and the advertisement keeps
#    its previous - now stale - stamp (current proof unavailable).
rm -f "$SNAPSHOT"
mkdir -p "$SNAPSHOT"    # cat into a directory fails
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-BBB 8; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
hup; sleep 2
check_not_current "snapshot-copy failure: current proof unavailable" "$S"
# The reload never ran: the consumed record keeps the previous input
# (case 8's), proving no reload consumed the new one.
check_consumed "snapshot-copy failure: nothing consumed the new input" "frrk8s-input $S8
frrk8s-revision openshift-frr-k8s/bgp-vip uid-BBB 7
frrk8s-revision openshift-frr-k8s/metallb uid-CCC 2"
rmdir "$SNAPSHOT"

# 10) RESTART RECONCILIATION: the reloader restarts while the applied
#     advertisement lags the published input (died between apply and
#     record, or a pending apply). The startup reconcile reapplies the
#     published input and restores current proof.
body="$( {  hdr "openshift-frr-k8s/bgp-vip" uid-BBB 9; echo "router bgp 64512";  } )"; STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "$body"
kill "$REL_PID" 2>/dev/null; wait "$REL_PID" 2>/dev/null
start_reloader
wait_applied "frrk8s-input $S" || { echo "FAIL: restart reconcile never completed"; fail=1; }
check_current "restart reconciliation: current proof restored" "$S"

# 11) RESTART WITH MATCHING STAMPS: the advertisement already proves the
#     published input was applied. The startup branch must NOT invoke a
#     reload: an unchanged configuration is never reapplied. clean_files
#     removes the snapshot at startup and only reload_frr recreates it,
#     so the invocation counter staying flat AND the snapshot staying
#     absent together prove no reload ran.
before="$(reload_count)"
kill "$REL_PID" 2>/dev/null; wait "$REL_PID" 2>/dev/null
start_reloader
sleep 2
after="$(reload_count)"
if [ "$before" = "$after" ] && [ ! -f "$SNAPSHOT" ]; then
  echo "PASS: restart with matching stamps: no reload invoked"
else
  echo "FAIL: restart with matching stamps invoked a reload (invocations $before -> $after, snapshot $([ -f "$SNAPSHOT" ] && echo present || echo absent))"
  fail=1
fi
check_current "restart with matching stamps: proof stays current" "$S"

# 12) EMPTY SOURCES: a successful reload of an unstamped-source input
#     resets the identities while current proof tracks the stamp.
STAMP=$((STAMP+1)); S=$STAMP; publish "$S" <<< "router bgp 64512"
hup; wait_applied "frrk8s-input $S" || { echo "FAIL: empty reload never completed"; fail=1; }
check_current "empty sources: proof tracks the stamp, not identities" "$S"


# 13) STATUS-TO-METRIC PATH: exercise the shipped Go poll logic
#     (reloader.ReadStatus + ShouldExport/ExportOnFetchError, the exact
#     functions frr.go's pollStatus calls) against THESE harness files.
#     a) A new input is published with NO reload: .status is unchanged,
#        so the pre-fix poll would have skipped the update and kept the
#        valid gauge set. The shipped read must report proof withdrawn.
#     b) The status files become unreadable: the read fails, and the
#        poll's error decision withdraws proof.
#     c) A matching successful apply restores proof.
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
poll_check() { # <expect>
  ( cd "$REPO_ROOT" && POLL_STATUS_DIR="$SHARED_VOLUME" POLL_STATUS_EXPECT="$1" \
      go test ./internal/reloader/ -run TestReadStatusFromEnv -count=1 ) >/dev/null 2>&1
  local rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "PASS: status-to-metric ($1)"
  else
    echo "FAIL: status-to-metric ($1) - go test exited $rc"
    fail=1
  fi
}

# a) new input, unchanged .status
STAMP=$((STAMP+1)); S=$STAMP
publish "$S" <<< "$( { hdr "openshift-frr-k8s/bgp-vip" uid-BBB 10; echo "router bgp 64512"; } )"
poll_check invalid
check_not_current "status-to-metric: harness stamp view agrees (unavailable)" "$S"

# b) status-read error
mv "$APPLIED" "$APPLIED.save"
mkdir -p "$APPLIED"
poll_check error
rmdir "$APPLIED"
mv "$APPLIED.save" "$APPLIED"

# c) matching successful apply restores proof
hup; wait_applied "frrk8s-input $S" || { echo "FAIL: restore reload never completed"; fail=1; }
poll_check valid
check_current "status-to-metric: proof restored after apply" "$S"

kill "$REL_PID" 2>/dev/null
if [ "$fail" = 0 ]; then echo "ALL PASS"; exit 0; fi
echo "FAILURES"; exit 1
