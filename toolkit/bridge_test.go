package toolkit

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestNonInteractiveBridgeLog(t *testing.T) {
	var bridge UIBridge = NonInteractiveBridge{}
	// This will fail to compile until Log is added to UIBridge and NonInteractiveBridge
	bridge.Log("test chunk")
}

func TestShellToolNilBridge(t *testing.T) {
	params, err := json.Marshal(ShellParams{Command: "echo hi"})
	if err != nil {
		t.Fatal(err)
	}

	res, err := makeShellExecutor(t.TempDir(), nil)(context.Background(), params, nil)
	if err != nil {
		t.Fatalf("executor returned a Go error: %v", err)
	}
	if res.IsError || !strings.Contains(res.Content, "hi") {
		t.Fatalf("unexpected result: %q", res.Content)
	}
}
