package discovery

import (
	"encoding/json"
	"testing"
)

func TestHandoverServePlanPreservesOccupiedPorts(t *testing.T) {
	var s serveStatus
	if err := json.Unmarshal([]byte(`{"TCP":{"443":{"HTTPS":true}},"Web":{"aux-node.example.test:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:4310"}}}}}`), &s); err != nil {
		t.Fatal(err)
	}
	plan, err := s.plan("aux-node.example.test", "127.0.0.1:4310")
	if err != nil || plan.Port != 8443 || plan.Create {
		t.Fatalf("existing proxy %+v, %v", plan, err)
	}
	plan, err = s.plan("aux-node.example.test", "127.0.0.1:4321")
	if err != nil || plan.Port != 4443 || !plan.Create {
		t.Fatalf("unused port %+v, %v", plan, err)
	}
}
