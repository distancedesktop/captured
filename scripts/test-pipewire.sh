#!/usr/bin/env bash
# Run from the module root. Both sources are synthetic and live on a private graph.
set -euo pipefail
export XDG_RUNTIME_DIR
XDG_RUNTIME_DIR=$(mktemp -d)
trap 'rm -rf "$XDG_RUNTIME_DIR"' EXIT
export PIPEWIRE_RUNTIME_DIR="$XDG_RUNTIME_DIR" PIPEWIRE_REMOTE=pipewire-0
export XDG_STATE_HOME="$XDG_RUNTIME_DIR/state" XDG_CONFIG_HOME="$XDG_RUNTIME_DIR/config"
unset DISPLAY WAYLAND_DISPLAY
dbus-run-session -- bash -eu <<'SESSION'
trap 'kill $(jobs -pr) 2>/dev/null || true; wait' EXIT
pipewire &
for i in {1..100}; do
    [[ -S "$XDG_RUNTIME_DIR/pipewire-0" ]] && break
    sleep .05
done
if wireplumber --help | grep -q -- --profile; then
    wireplumber -p policy &
else
    wireplumber &
fi

test_stream() {
    local name=$1 format=$2 node="" producer
    shift 2
    gst-launch-1.0 -q videotestsrc is-live=true pattern=red ! \
        "video/x-raw,format=$format,width=320,height=240,framerate=30/1" ! "$@" \
        pipewiresink mode=provide stream-properties="props,node.name=$name,media.class=Video/Source" &
    producer=$!
    for i in {1..100}; do
        node=$(pw-dump | jq -r --arg name "$name" '.[] | select(.info.props["node.name"] == $name) | .id')
        [[ -n "$node" ]] && break
        sleep .05
    done
    CAPTURED_TEST_PIPEWIRE_NODE=${node:?test source unavailable} \
        go test ./pipelines -run '^TestNativePipeWireIntegration$' -count=1 -timeout=15s -v
    kill "$producer"
    wait "$producer" || true
}

test_stream captured-fixed BGRA
# Keep the producer paced but advertise variable timing like Mutter.
test_stream captured-variable BGRx capssetter caps="video/x-raw,framerate=(fraction)0/1" !
SESSION
