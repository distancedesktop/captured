package main

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"testing"

	"distancedesktop/captured/av"
	"distancedesktop/captured/pipelines"
)

type rpcTestSession struct {
	pipelines.Session
	info   pipelines.Info
	closed bool
}

func (s *rpcTestSession) Info() pipelines.Info { return s.info }
func (s *rpcTestSession) Close() error         { s.closed = true; return nil }

func requireInvalidParams(t *testing.T, s *server, method, params string) {
	t.Helper()
	_, err := s.call(method, json.RawMessage(params))
	if e, ok := err.(*rpcError); !ok || e.Code != -32602 {
		t.Fatalf("%s %s: got %v, want invalid params", method, params, err)
	}
}

func TestProcessorRPC(t *testing.T) {
	s := newServer(context.Background(), io.Discard, &writer{})
	got, err := s.call("get", json.RawMessage(`["video.processor","video.active_path"]`))
	if err != nil || !reflect.DeepEqual(got, map[string]any{"video.processor": "auto", "video.active_path": nil}) {
		t.Fatalf("idle: %v %v", got, err)
	}
	for _, v := range []string{"cpu", "opengl", "vaapi", "d3d11", "videotoolbox", "auto"} {
		got, err := s.call("set", json.RawMessage(`{"pipeline":"kms","video.processor":"`+v+`"}`))
		if err != nil || !reflect.DeepEqual(got, map[string]any{"pipeline": "kms", "video.processor": v}) {
			t.Fatalf("set %s: %v %v", v, got, err)
		}
	}
	requireInvalidParams(t, s, "set", `{"video.processor":"cuda"}`)
	requireInvalidParams(t, s, "set", `{"video.active_path":null}`)
	sess := &rpcTestSession{}
	s.sess = sess
	got, err = s.call("get", json.RawMessage(`["video.active_path"]`))
	if err != nil || !reflect.DeepEqual(got, map[string]any{"video.active_path": sess.info.Path}) {
		t.Fatalf("active: %v %v", got, err)
	}
}

func TestEncoderValidationRPC(t *testing.T) {
	s := newServer(context.Background(), io.Discard, &writer{})
	sess := &rpcTestSession{}
	s.sess = sess
	for _, method := range []string{"set", "start"} {
		requireInvalidParams(t, s, method, `{"video.processor":"cpu","video.encoder":"nonexistent_encoder","video.bitrate":123456}`)
		if sess.closed || s.sess != sess || s.props["video.encoder"] != "auto" || s.props["video.processor"] != "auto" || s.props["video.bitrate"] != int64(10000000) {
			t.Fatalf("%s changed session or properties", method)
		}
	}
}

func TestMergedEncoderRPC(t *testing.T) {
	names := av.Candidates("h264")
	if len(names) == 0 {
		t.Skip("no h264 encoder")
	}
	s := newServer(context.Background(), io.Discard, &writer{})
	if _, err := s.call("set", json.RawMessage(`{"video.encoder":"`+names[0]+`"}`)); err != nil {
		t.Fatal(err)
	}
	requireInvalidParams(t, s, "set", `{"video.codec":"hevc"}`)
	if s.props["video.codec"] != "h264" {
		t.Fatal("invalid codec change applied")
	}
	if _, err := s.call("set", json.RawMessage(`{"video.codec":"hevc","video.encoder":"auto"}`)); err != nil {
		t.Fatal(err)
	}
	requireInvalidParams(t, s, "set", `{"video.encoder":"`+names[0]+`"}`)
}
