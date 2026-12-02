package home

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSchedulerProtocolAdvertisementIsHostOwned(t *testing.T) {
	for _, available := range []bool{false, true} {
		payload, errSanitize := sanitizeConfigYAMLForDownstream([]byte("home-scheduler-protocol: 99\nhome-copilot-decisions: false\n"), available)
		if errSanitize != nil {
			t.Fatal(errSanitize)
		}
		var decoded struct {
			Protocol         int  `yaml:"home-scheduler-protocol"`
			CopilotDecisions bool `yaml:"home-copilot-decisions"`
		}
		if errDecode := yaml.Unmarshal(payload, &decoded); errDecode != nil {
			t.Fatal(errDecode)
		}
		if !decoded.CopilotDecisions {
			t.Fatal("missing Home Decisions capability")
		}
		want := 0
		if available {
			want = 1
		}
		if decoded.Protocol != want {
			t.Fatalf("available=%t protocol=%d, want %d", available, decoded.Protocol, want)
		}
	}
}
