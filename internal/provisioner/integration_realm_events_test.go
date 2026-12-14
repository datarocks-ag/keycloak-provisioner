//go:build integration

package provisioner_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"keycloak-provisioner/internal/client"
	"keycloak-provisioner/internal/compat"
	"keycloak-provisioner/internal/config"
)

// TestIntegrationRealmEventSettings proves against both supported versions
// that the event settings are created, updated, and kept when a later run
// leaves them out: Keycloak changes each one only when the body carries it.
func TestIntegrationRealmEventSettings(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		create := `
realms:
  - realm: "events-realm"
    enabled: true
    eventsEnabled: true
    eventsExpiration: 604800
    enabledEventTypes: ["LOGIN", "UPDATE_PROFILE", "VERIFY_EMAIL"]
    adminEventsEnabled: true
    adminEventsDetailsEnabled: false
`
		if err := provisionYAML(t, kc, create); err != nil {
			t.Fatalf("create run: %v", err)
		}

		realm := getRealm(t, kc, "events-realm")
		if realm["eventsEnabled"] != true || realm["adminEventsEnabled"] != true || realm["adminEventsDetailsEnabled"] != false {
			t.Errorf("event toggles after create: events=%v admin=%v details=%v",
				realm["eventsEnabled"], realm["adminEventsEnabled"], realm["adminEventsDetailsEnabled"])
		}
		if realm["eventsExpiration"] != float64(604800) {
			t.Errorf("eventsExpiration after create = %v", realm["eventsExpiration"])
		}
		if got := sorted(stringList(realm["enabledEventTypes"])); !slices.Equal(got, []string{"LOGIN", "UPDATE_PROFILE", "VERIFY_EMAIL"}) {
			t.Errorf("enabledEventTypes after create = %v", got)
		}

		update := `
realms:
  - realm: "events-realm"
    enabled: true
    enabledEventTypes: ["LOGIN"]
    adminEventsDetailsEnabled: true
`
		if err := provisionYAML(t, kc, update); err != nil {
			t.Fatalf("update run: %v", err)
		}

		realm = getRealm(t, kc, "events-realm")
		if got := stringList(realm["enabledEventTypes"]); !slices.Equal(got, []string{"LOGIN"}) {
			t.Errorf("enabledEventTypes must be replaced, got %v", got)
		}
		if realm["adminEventsDetailsEnabled"] != true {
			t.Errorf("adminEventsDetailsEnabled after update = %v", realm["adminEventsDetailsEnabled"])
		}
		// Left out of the update, so kept.
		if realm["eventsEnabled"] != true || realm["adminEventsEnabled"] != true || realm["eventsExpiration"] != float64(604800) {
			t.Errorf("undeclared settings changed: events=%v admin=%v expiration=%v",
				realm["eventsEnabled"], realm["adminEventsEnabled"], realm["eventsExpiration"])
		}
	})
}

// TestIntegrationUnknownEventTypeIsRejectedBeforeWriting covers why the check
// exists: Keycloak itself stores "VERIFY_EMIAL" without complaint.
func TestIntegrationUnknownEventTypeIsRejectedBeforeWriting(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		cfg, err := config.Load(writeTestConfig(t, `
realms:
  - realm: "events-typo-realm"
    enabled: true
    eventsEnabled: true
    enabledEventTypes: ["LOGIN", "VERIFY_EMIAL"]
`))
		if err != nil {
			t.Fatalf("loading config: %v", err)
		}

		err = compat.Verify(context.Background(), kc, cfg)
		if err == nil || !strings.Contains(err.Error(), `did you mean "VERIFY_EMAIL"`) {
			t.Fatalf("expected the typo to be rejected with a suggestion, got %v", err)
		}
	})
}

func sorted(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)

	return out
}
