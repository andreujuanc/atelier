package sandbox

import "testing"

// TestControlCheckHarness: a hook request's harness must name one atl
// knows (aliases too), and nested is for an Antigravity hook only.
func TestControlCheckHarness(t *testing.T) {
	c := &Control{}
	for _, tc := range []struct {
		req ControlRequest
		ok  bool
	}{
		{ControlRequest{Op: OpHook, Event: "Stop"}, true},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "antigravity"}, true},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "agy"}, true},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "claude"}, true},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "antigravity", Nested: true}, true},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "agy", Nested: true}, true},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "gemini"}, false},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "../x"}, false},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "anti gravity"}, false},
		{ControlRequest{Op: OpHook, Event: "Stop", Nested: true}, false},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "claude", Nested: true}, false},
		{ControlRequest{Op: OpHook, Event: "Stop", Harness: "gemini", Nested: true}, false},
		{ControlRequest{Op: OpStatusLine, Nested: true}, false},
		{ControlRequest{Op: OpNote, Harness: "antigravity"}, false},
		{ControlRequest{Op: OpPush, Harness: "antigravity", Nested: true}, false},
	} {
		if err := c.check(tc.req); (err == nil) != tc.ok {
			t.Errorf("%+v: %v, want ok=%v", tc.req, err, tc.ok)
		}
	}
}
