package compat

import (
	"strings"
	"testing"

	"keycloak-provisioner/internal/config"
)

func eventTypesConfig(types ...string) *config.Config {
	return &config.Config{Realms: []config.Realm{{
		Realm:             "test",
		EnabledEventTypes: types,
	}}}
}

func eventTypeCapabilities() Capabilities {
	caps := testCapabilities()
	caps.EventTypes = map[string]bool{"LOGIN": true, "UPDATE_PROFILE": true, "VERIFY_EMAIL": true}

	return caps
}

func TestCheckCapabilitiesAcceptsKnownEventTypes(t *testing.T) {
	cfg := eventTypesConfig("LOGIN", "VERIFY_EMAIL")

	if problems := CheckCapabilities(cfg, eventTypeCapabilities()); len(problems) != 0 {
		t.Errorf("expected no problems, got %v", problems)
	}
}

// Keycloak stores an unknown event type without complaint (verified on 26.6.4
// and 26.8.2) and then never records an event of it, so the check is the only
// place a typo shows.
func TestCheckCapabilitiesRejectsAnUnknownEventTypeWithASuggestion(t *testing.T) {
	cfg := eventTypesConfig("LOGIN", "VERIFY_EMIAL")

	problems := CheckCapabilities(cfg, eventTypeCapabilities())
	if len(problems) != 1 {
		t.Fatalf("expected one problem, got %v", problems)
	}

	msg := problems[0].Error()
	for _, want := range []string{`event type "VERIFY_EMIAL"`, `did you mean "VERIFY_EMAIL"`, "realms[0].enabledEventTypes[1]"} {
		if !strings.Contains(msg, want) {
			t.Errorf("problem %q does not contain %q", msg, want)
		}
	}
}

func TestCheckCapabilitiesSkipsEventTypesWhenServerSilent(t *testing.T) {
	if problems := CheckCapabilities(eventTypesConfig("ANYTHING"), testCapabilities()); len(problems) != 0 {
		t.Errorf("an empty server list must not reject anything, got %v", problems)
	}
}

func TestReadServerInfoParsesEventTypes(t *testing.T) {
	info, err := ReadServerInfo(t.Context(), fakeServerInfo{doc: map[string]any{
		"systemInfo": map[string]any{"version": "26.8.2"},
		"enums": map[string]any{
			"eventType":     []any{"LOGIN", "VERIFY_EMAIL", 42},
			"operationType": []any{"CREATE"},
		},
	}})
	if err != nil {
		t.Fatalf("ReadServerInfo: %v", err)
	}

	if len(info.EventTypes) != 2 || !info.EventTypes["LOGIN"] || !info.EventTypes["VERIFY_EMAIL"] {
		t.Errorf("expected LOGIN and VERIFY_EMAIL only, got %v", info.EventTypes)
	}
}

func TestReadServerInfoToleratesMissingEventTypes(t *testing.T) {
	info, err := ReadServerInfo(t.Context(), fakeServerInfo{doc: map[string]any{
		"systemInfo": map[string]any{"version": "26.6.0"},
	}})
	if err != nil {
		t.Fatalf("ReadServerInfo: %v", err)
	}

	if len(info.EventTypes) != 0 {
		t.Errorf("expected no event types, got %v", info.EventTypes)
	}
}
