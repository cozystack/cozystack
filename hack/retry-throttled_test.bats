#!/usr/bin/env bats
# Unit tests for hack/retry-throttled.sh. Run from the repo root through
# `make bats-unit-tests`.
#
# The command under retry is a fake that plays one step of FAKE_PLAN per call:
# `ok` succeeds, `okthrottle` succeeds with throttle text in its output,
# `throttle` fails with status 7 like an OCIR push over the tenant rate,
# `blob429` fails like a throttled blob HEAD, `upper` with the spec's
# uppercase TOOMANYREQUESTS code, `status429` with a client's "status code
# 429", `bare429` with a 429 that is no throttle, `fail:<n>` with status n and
# no throttle text. Every attempt also prints the arguments it got. The
# sleep is a fake that records each delay.

load test_helper

setup() {
  strict_setup
  tmp="$BATS_TEST_TMPDIR"
  cat > "$tmp/fake-cmd" <<'EOF'
#!/usr/bin/env bash
n=$(( $(cat "$FAKE_COUNT" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "$FAKE_COUNT"
step=$(printf '%s' "$FAKE_PLAN" | cut -d, -f"$n")
echo "fake attempt $n: $step"
echo "args:$(printf ' <%s>' "$@")"
case "$step" in
  ok) exit 0 ;;
  okthrottle) echo "cache export: 429 Too Many Requests (ignored)"; exit 0 ;;
  throttle) echo "ERROR: failed to push iad.ocir.io/x/y:z: toomanyrequests: Tenant rate limit exceeded. reqRatePerScond: 50" >&2; exit 7 ;;
  blob429) echo "error writing layer blob: unexpected status from HEAD request to https://iad.ocir.io/v2/x/blobs/sha256:00: 429 Too Many Requests" >&2; exit 1 ;;
  upper) echo "PUT https://iad.ocir.io/v2/x/manifests/y: TOOMANYREQUESTS: Tenant rate limit exceeded" >&2; exit 1 ;;
  status429) echo "pushing artifact: unexpected status code 429" >&2; exit 1 ;;
  bare429) echo "main.go:429:2: undefined: foo" >&2; exit 2 ;;
  fail:*) echo "ERROR: something else broke" >&2; exit "${step#fail:}" ;;
esac
EOF
  cat > "$tmp/fake-sleep" <<'EOF'
#!/usr/bin/env bash
echo "$1" >> "$FAKE_SLEEPS"
EOF
  chmod +x "$tmp/fake-cmd" "$tmp/fake-sleep"
  export FAKE_COUNT="$tmp/count" FAKE_SLEEPS="$tmp/sleeps"
  export RETRY_THROTTLED_SLEEP="$tmp/fake-sleep"
  : > "$FAKE_SLEEPS"
}

attempts() { cat "$FAKE_COUNT"; }
sleeps() { wc -l < "$FAKE_SLEEPS" | tr -d ' '; }
# Delay i (1-based) must lie in [base, base + base/2].
delay_in_range() {
  local d base="$2"
  d=$(sed -n "${1}p" "$FAKE_SLEEPS")
  [ "$d" -ge "$base" ] && [ "$d" -le $((base + base / 2)) ] || { echo "FAIL: delay $1 is $d, want ${base}..$((base + base / 2))"; false; }
}

@test "a success returns 0 after one attempt with its output intact" {
  export FAKE_PLAN=ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 0 ]
  [ "$(attempts)" -eq 1 ]
  [ "$(sleeps)" -eq 0 ]
  [ "$output" = "fake attempt 1: ok
args: <>" ]
}

@test "the command gets its arguments as given, spaces included" {
  export FAKE_PLAN=throttle,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd" "a b" c
  [ "$status" -eq 0 ]
  [ "$(printf '%s\n' "$output" | grep -cxF 'args: <a b> <c>')" -eq 2 ]
}

@test "a success with throttle text in its output is not retried" {
  export FAKE_PLAN=okthrottle,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 0 ]
  [ "$(attempts)" -eq 1 ]
}

@test "a throttled push is retried after the first delay and then succeeds" {
  export FAKE_PLAN=throttle,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 0 ]
  [ "$(attempts)" -eq 2 ]
  [ "$(sleeps)" -eq 1 ]
  delay_in_range 1 30
  # Both attempts reach the caller, the throttle error included.
  printf '%s\n' "$output" | grep -qxF 'fake attempt 1: throttle'
  printf '%s\n' "$output" | grep -qF 'toomanyrequests: Tenant rate limit exceeded'
  printf '%s\n' "$output" | grep -qxF 'fake attempt 2: ok'
}

@test "a throttled blob HEAD counts as a throttle too" {
  export FAKE_PLAN=blob429,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 0 ]
  [ "$(attempts)" -eq 2 ]
}

@test "the spec's uppercase TOOMANYREQUESTS code counts as a throttle" {
  export FAKE_PLAN=upper,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 0 ]
  [ "$(attempts)" -eq 2 ]
}

@test "a client's status code 429 counts as a throttle" {
  export FAKE_PLAN=status429,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 0 ]
  [ "$(attempts)" -eq 2 ]
}

@test "a 429 that is no throttle, a compiler line number say, is not retried" {
  export FAKE_PLAN=bare429,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 2 ]
  [ "$(attempts)" -eq 1 ]
}

@test "a failure without throttle text returns its own status at once" {
  export FAKE_PLAN=fail:3,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 3 ]
  [ "$(attempts)" -eq 1 ]
  [ "$(sleeps)" -eq 0 ]
}

@test "a throttle on an earlier attempt does not make a later plain failure retry" {
  export FAKE_PLAN=throttle,fail:4,ok
  run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 4 ]
  [ "$(attempts)" -eq 2 ]
}

@test "a command throttled every time stops after three retries with backing-off delays" {
  export FAKE_PLAN=throttle,throttle,throttle,throttle,ok
  # A seeded RANDOM makes the jitter the same on every run; unseeded, all three
  # draws are zero about once in 30000 runs.
  echo 'RANDOM=1' > "$tmp/seed"
  BASH_ENV="$tmp/seed" run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 7 ]
  [ "$(attempts)" -eq 4 ]
  [ "$(sleeps)" -eq 3 ]
  delay_in_range 1 30
  delay_in_range 2 60
  delay_in_range 3 120
  # The jitter puts at least one delay above its base.
  if [ "$(sed -n 1p "$FAKE_SLEEPS")" -eq 30 ] && [ "$(sed -n 2p "$FAKE_SLEEPS")" -eq 60 ] && [ "$(sed -n 3p "$FAKE_SLEEPS")" -eq 120 ]; then
    echo "FAIL: no delay got any jitter"; false
  fi
}

@test "delays given in RETRY_THROTTLED_DELAYS set the count and the waits" {
  export FAKE_PLAN=throttle,throttle,throttle,ok
  RETRY_THROTTLED_DELAYS="5 7" run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 7 ]
  [ "$(attempts)" -eq 3 ]
  [ "$(sleeps)" -eq 2 ]
  delay_in_range 1 5
  delay_in_range 2 7
}

@test "a sleep that fails ends the retries with the command's status" {
  export FAKE_PLAN=throttle,ok
  RETRY_THROTTLED_SLEEP=false run hack/retry-throttled.sh "$tmp/fake-cmd"
  [ "$status" -eq 7 ]
  [ "$(attempts)" -eq 1 ]
}

@test "delays that are not positive whole seconds are refused before the command runs" {
  export FAKE_PLAN=throttle,ok
  for bad in 08 oops -5 0 "1.5" $'30 60\nbad'; do
    RETRY_THROTTLED_DELAYS="$bad" run hack/retry-throttled.sh "$tmp/fake-cmd"
    [ "$status" -eq 2 ] || { echo "FAIL: RETRY_THROTTLED_DELAYS='$bad' gave status $status"; false; }
  done
  if [ -e "$FAKE_COUNT" ]; then echo "FAIL: the command ran with bad delays"; false; fi
}

@test "no command is a usage error" {
  run hack/retry-throttled.sh
  [ "$status" -eq 2 ]
}
