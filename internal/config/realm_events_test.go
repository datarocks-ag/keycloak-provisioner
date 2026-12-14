package config

import (
	"slices"
	"strings"
	"testing"
)

func TestRealmEventSettingsParsing(t *testing.T) {
	t.Setenv("EXTRA_EVENT", "VERIFY_EMAIL")

	yaml := `
realms:
  - realm: "portal"
    eventsEnabled: true
    eventsExpiration: 604800
    enabledEventTypes: ["LOGIN", "${EXTRA_EVENT}"]
    adminEventsEnabled: true
    adminEventsDetailsEnabled: false
`
	cfg, err := Load(writeTempConfig(t, yaml))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	r := cfg.Realms[0]
	if r.EventsEnabled == nil || !*r.EventsEnabled {
		t.Errorf("eventsEnabled = %v", r.EventsEnabled)
	}
	if r.EventsExpiration == nil || *r.EventsExpiration != 604800 {
		t.Errorf("eventsExpiration = %v", r.EventsExpiration)
	}
	if !slices.Equal(r.EnabledEventTypes, []string{"LOGIN", "VERIFY_EMAIL"}) {
		t.Errorf("enabledEventTypes = %v, want ${VAR} expanded", r.EnabledEventTypes)
	}
	if r.AdminEventsEnabled == nil || !*r.AdminEventsEnabled {
		t.Errorf("adminEventsEnabled = %v", r.AdminEventsEnabled)
	}
	if r.AdminEventsDetailsEnabled == nil || *r.AdminEventsDetailsEnabled {
		t.Errorf("adminEventsDetailsEnabled = %v", r.AdminEventsDetailsEnabled)
	}
}

func TestRealmEventSettingsLeftOutStayUnset(t *testing.T) {
	cfg, err := Load(writeTempConfig(t, "realms:\n  - realm: \"portal\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	r := cfg.Realms[0]
	if r.EventsEnabled != nil || r.EventsExpiration != nil || r.EnabledEventTypes != nil ||
		r.AdminEventsEnabled != nil || r.AdminEventsDetailsEnabled != nil {
		t.Errorf("undeclared event settings must stay unset: %+v", r)
	}
}

func TestRealmEventSettingsValidation(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "zero expiration",
			yaml: "realms:\n  - realm: portal\n    eventsExpiration: 0\n",
			want: "realms[0].eventsExpiration: must be a positive number of seconds",
		},
		{
			name: "negative expiration",
			yaml: "realms:\n  - realm: portal\n    eventsExpiration: -1\n",
			want: "realms[0].eventsExpiration: must be a positive number of seconds",
		},
		{
			name: "empty event type",
			yaml: "realms:\n  - realm: portal\n    enabledEventTypes: [\"LOGIN\", \" \"]\n",
			want: "realms[0].enabledEventTypes[1]: event type must not be empty",
		},
		{
			name: "duplicate event type",
			yaml: "realms:\n  - realm: portal\n    enabledEventTypes: [\"LOGIN\", \"LOGIN\"]\n",
			want: "realms[0].enabledEventTypes[1]: duplicate event type \"LOGIN\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeTempConfig(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}
