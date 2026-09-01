package orchestrator

import "testing"

func TestMappingStabilityRequiresTwoMatchingObservations(t *testing.T) {
	var s mappingStability

	if publish, withdraw, _ := s.observe("203.0.113.10:40000"); publish != "" || withdraw {
		t.Fatalf("first observation must not publish: publish=%q withdraw=%v", publish, withdraw)
	}
	if publish, withdraw, _ := s.observe("203.0.113.10:40001"); publish != "" || withdraw {
		t.Fatalf("changed candidate must not publish: publish=%q withdraw=%v", publish, withdraw)
	}
	if publish, withdraw, _ := s.observe("203.0.113.10:40001"); publish != "203.0.113.10:40001" || withdraw {
		t.Fatalf("second matching observation should publish: publish=%q withdraw=%v", publish, withdraw)
	}
	if publish, withdraw, _ := s.observe("203.0.113.10:40002"); publish != "" || !withdraw {
		t.Fatalf("a published mapping change should withdraw it: publish=%q withdraw=%v", publish, withdraw)
	}
}
