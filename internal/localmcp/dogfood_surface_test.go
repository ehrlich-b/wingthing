package localmcp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ehrlich-b/wingthing/internal/control"
)

func TestDogfoodRunListAlias(t *testing.T) {
	f := prepareListFixture(t)
	id := f.admit(t, "alias fixture prompt")
	<-f.submitted
	f.finish(t, id, "fixture result", "")
	f.wait(t, id)
	args := json.RawMessage(`{"limit":1}`)
	alias, denied, err := serializedInventoryCall(t, f.server, "agent_list", args)
	if err != nil || denied {
		t.Fatalf("legacy listing: %v %v", alias, err)
	}
	current, denied, err := serializedInventoryCall(t, f.server, "agent_runs", args)
	for _, result := range []map[string]any{alias, current} {
		delete(result, "observed_at")
		delete(result, "terminal_since")
		delete(result, "snapshot_revision")
	}
	if err != nil || denied || !reflect.DeepEqual(alias, current) || !reflect.DeepEqual(inventoryIDs(t, current), []string{id}) {
		t.Fatalf("run listing differs: old=%v new=%v error=%v", alias, current, err)
	}
	oldTool, _ := control.Lookup("agent_list")
	newTool, _ := control.Lookup("agent_runs")
	if !strings.Contains(oldTool.Description, "alias for agent_runs") || oldTool.Grant != newTool.Grant ||
		!reflect.DeepEqual(oldTool.InputSchema, newTool.InputSchema) {
		t.Fatalf("alias documentation or contract drift: %+v %+v", oldTool, newTool)
	}
}
