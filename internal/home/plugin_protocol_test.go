package home

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSchedulerProtocolAdvertisementIsHostOwned(t *testing.T) {
	const config = "home-scheduler-protocol: 99\nhome-heartbeat-protocol: 0\nhome-decisions: false\nhome-copilot-decisions: true\n"
	for _, available := range []bool{false, true} {
		payload, errSanitize := sanitizeConfigYAMLForDownstream([]byte(config), available)
		if errSanitize != nil {
			t.Fatal(errSanitize)
		}
		var decoded map[string]any
		if errDecode := yaml.Unmarshal(payload, &decoded); errDecode != nil {
			t.Fatal(errDecode)
		}
		if decoded["home-decisions"] != true {
			t.Fatal("missing Home Decisions capability")
		}
		if decoded["home-heartbeat-protocol"] != 1 {
			t.Fatal("missing client heartbeat capability")
		}
		if _, exists := decoded["home-copilot-decisions"]; exists {
			t.Fatal("Home forwarded the obsolete Decisions key")
		}
		want := 0
		if available {
			want = 1
		}
		if protocol := decoded["home-scheduler-protocol"]; protocol != want {
			t.Fatalf("available=%t protocol=%v, want %d", available, protocol, want)
		}
	}
}
