package provisioner

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"keycloak-provisioner/internal/config"
)

func TestEnsureRealmCreate(t *testing.T) {
	var mu sync.Mutex
	var createdBody map[string]any

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		},
		"POST /admin/realms": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			json.NewDecoder(r.Body).Decode(&createdBody)
			w.WriteHeader(http.StatusCreated)
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	enabled := true
	cfg := &config.Config{
		Realms: []config.Realm{
			{
				Realm:   "test-realm",
				Enabled: &enabled,
			},
		},
	}

	p := New(c, cfg)
	if err := p.ensureRealm(context.Background(), cfg.Realms[0], "update"); err != nil {
		t.Fatalf("ensureRealm: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if createdBody["realm"] != "test-realm" {
		t.Errorf("expected realm test-realm, got %v", createdBody["realm"])
	}
	if createdBody["enabled"] != true {
		t.Errorf("expected enabled true, got %v", createdBody["enabled"])
	}
}

func TestEnsureRealmCreateStrategySkipsExisting(t *testing.T) {
	var updateCalled atomic.Bool

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"realm": "test-realm"})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			updateCalled.Store(true)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	cfg := &config.Config{
		Realms: []config.Realm{
			{Realm: "test-realm"},
		},
	}

	p := New(c, cfg)
	if err := p.ensureRealm(context.Background(), cfg.Realms[0], "create"); err != nil {
		t.Fatalf("ensureRealm: %v", err)
	}

	if updateCalled.Load() {
		t.Error("expected PUT not to be called with strategy=create")
	}
}

func TestEnsureRealmUpdate(t *testing.T) {
	var mu sync.Mutex
	var updatedBody map[string]any

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"realm": "test-realm"})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			json.NewDecoder(r.Body).Decode(&updatedBody)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	cfg := &config.Config{
		Realms: []config.Realm{
			{
				Realm:       "test-realm",
				DisplayName: "Updated Realm",
			},
		},
	}

	p := New(c, cfg)
	if err := p.ensureRealm(context.Background(), cfg.Realms[0], "update"); err != nil {
		t.Fatalf("ensureRealm: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if updatedBody["displayName"] != "Updated Realm" {
		t.Errorf("expected displayName Updated Realm, got %v", updatedBody["displayName"])
	}
}

func TestBuildRealmBodyAllFields(t *testing.T) {
	enabled := true
	regAllowed := false
	resetPw := true
	loginWithEmail := true
	bruteForce := true

	realm := config.Realm{
		Realm:                 "test",
		DisplayName:           "Test Realm",
		Enabled:               &enabled,
		LoginTheme:            "keycloak",
		RegistrationAllowed:   &regAllowed,
		ResetPasswordAllowed:  &resetPw,
		LoginWithEmailAllowed: &loginWithEmail,
		BruteForceProtected:   &bruteForce,
	}

	body := buildRealmBody(realm, nil)

	checks := map[string]any{
		"realm":                 "test",
		"displayName":           "Test Realm",
		"enabled":               true,
		"loginTheme":            "keycloak",
		"registrationAllowed":   false,
		"resetPasswordAllowed":  true,
		"loginWithEmailAllowed": true,
		"bruteForceProtected":   true,
	}

	for key, want := range checks {
		got, ok := body[key]
		if !ok {
			t.Errorf("missing key %q", key)
			continue
		}
		if got != want {
			t.Errorf("key %q: got %v, want %v", key, got, want)
		}
	}
}

func TestBuildRealmBodyWithSslRequired(t *testing.T) {
	realm := config.Realm{
		Realm:       "test",
		SslRequired: "external",
	}

	body := buildRealmBody(realm, nil)

	if body["sslRequired"] != "external" {
		t.Errorf("expected sslRequired=external, got %v", body["sslRequired"])
	}
}

func TestBuildRealmBodyWithoutSslRequired(t *testing.T) {
	realm := config.Realm{
		Realm: "test",
	}

	body := buildRealmBody(realm, nil)

	if _, ok := body["sslRequired"]; ok {
		t.Error("sslRequired should not be set when empty")
	}
}

func TestEnsureMasterRealm(t *testing.T) {
	var mu sync.Mutex
	var updatedBody map[string]any

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"realm":       "master",
				"sslRequired": "none",
			})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			json.NewDecoder(r.Body).Decode(&updatedBody)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	mr := &config.MasterRealmConfig{
		SslRequired: "external",
	}

	p := New(c, &config.Config{MasterRealm: mr})
	if err := p.ensureMasterRealm(context.Background(), mr); err != nil {
		t.Fatalf("ensureMasterRealm: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if updatedBody["sslRequired"] != "external" {
		t.Errorf("expected sslRequired=external, got %v", updatedBody["sslRequired"])
	}
}

func TestEnsureMasterRealmNoChange(t *testing.T) {
	var updateCalled atomic.Bool

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"realm":       "master",
				"sslRequired": "external",
			})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			updateCalled.Store(true)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	mr := &config.MasterRealmConfig{
		SslRequired: "external",
	}

	p := New(c, &config.Config{MasterRealm: mr})
	if err := p.ensureMasterRealm(context.Background(), mr); err != nil {
		t.Fatalf("ensureMasterRealm: %v", err)
	}

	if updateCalled.Load() {
		t.Error("expected PUT not to be called when sslRequired already matches")
	}
}

func TestEnsureMasterRealmGetError(t *testing.T) {
	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("error"))
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	mr := &config.MasterRealmConfig{SslRequired: "external"}

	p := New(c, &config.Config{MasterRealm: mr})
	err := p.ensureMasterRealm(context.Background(), mr)
	if err == nil {
		t.Fatal("expected error when GetRealm fails")
	}
}

func TestEnsureMasterRealmUpdateError(t *testing.T) {
	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"realm":       "master",
				"sslRequired": "none",
			})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("error"))
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	mr := &config.MasterRealmConfig{SslRequired: "external"}

	p := New(c, &config.Config{MasterRealm: mr})
	err := p.ensureMasterRealm(context.Background(), mr)
	if err == nil {
		t.Fatal("expected error when UpdateRealm fails")
	}
}

func TestEnsureMasterRealmEmptySslRequired(t *testing.T) {
	var getCalled atomic.Bool

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			getCalled.Store(true)
			json.NewEncoder(w).Encode(map[string]any{"realm": "master"})
		},
	})
	defer server.Close()

	c := newTestClient(t, server.URL)
	mr := &config.MasterRealmConfig{}

	p := New(c, &config.Config{MasterRealm: mr})
	if err := p.ensureMasterRealm(context.Background(), mr); err != nil {
		t.Fatalf("ensureMasterRealm: %v", err)
	}

	if getCalled.Load() {
		t.Error("expected GetRealm not to be called when sslRequired is empty")
	}
}

func TestBuildRealmBodyWithoutAttributesOmitsKey(t *testing.T) {
	realm := config.Realm{Realm: "test"}

	body := buildRealmBody(realm, nil)

	if _, ok := body["attributes"]; ok {
		t.Error("attributes should not be set when the config declares none")
	}
}

func TestBuildRealmBodyMergesExistingAttributes(t *testing.T) {
	realm := config.Realm{
		Realm:      "test",
		Attributes: map[string]string{"frontendUrl": "https://id.example.com"},
	}
	existing := map[string]any{
		"realm": "test",
		"attributes": map[string]any{
			"userProfileEnabled": "true",
			"frontendUrl":        "https://old.example.com",
		},
	}

	body := buildRealmBody(realm, existing)

	attrs, ok := body["attributes"].(map[string]string)
	if !ok {
		t.Fatalf("expected attributes map, got %T", body["attributes"])
	}
	if got := attrs["userProfileEnabled"]; got != "true" {
		t.Errorf("unmanaged attribute was dropped, got %q", got)
	}
	if got := attrs["frontendUrl"]; got != "https://id.example.com" {
		t.Errorf("configured attribute should win, got %q", got)
	}
}

func TestBuildRealmBodyAcrLoaMap(t *testing.T) {
	realm := config.Realm{
		Realm:     "test",
		AcrLoaMap: map[string]int{"gold": 2, "silver": 1},
	}

	body := buildRealmBody(realm, nil)

	attrs, ok := body["attributes"].(map[string]string)
	if !ok {
		t.Fatalf("expected attributes map, got %T", body["attributes"])
	}
	if got := attrs[acrLoaMapAttr]; got != `{"gold":2,"silver":1}` {
		t.Errorf("unexpected acr.loa.map: %q", got)
	}
}

func TestBuildRealmBodyAcrLoaMapWinsOverRawAttribute(t *testing.T) {
	realm := config.Realm{
		Realm:      "test",
		Attributes: map[string]string{acrLoaMapAttr: `{"bronze":0}`},
		AcrLoaMap:  map[string]int{"gold": 2},
	}

	body := buildRealmBody(realm, nil)

	attrs := body["attributes"].(map[string]string)
	if got := attrs[acrLoaMapAttr]; got != `{"gold":2}` {
		t.Errorf("typed acrLoaMap should win, got %q", got)
	}
}

func TestBuildRealmBodyOrganizationsEnabled(t *testing.T) {
	enabled := true
	realm := config.Realm{Realm: "test", OrganizationsEnabled: &enabled}

	body := buildRealmBody(realm, nil)

	if body["organizationsEnabled"] != true {
		t.Errorf("expected organizationsEnabled=true, got %v", body["organizationsEnabled"])
	}
}

func TestBuildRealmBodyOrganizationsEnabledUnsetOmitsKey(t *testing.T) {
	body := buildRealmBody(config.Realm{Realm: "test"}, nil)

	if _, ok := body["organizationsEnabled"]; ok {
		t.Error("organizationsEnabled should not be set when unset")
	}
}

func TestBuildRealmBodyLoginAndBruteForceFalse(t *testing.T) {
	off := false
	realm := config.Realm{Realm: "test", LoginWithEmailAllowed: &off, BruteForceProtected: &off}

	body := buildRealmBody(realm, nil)

	if body["loginWithEmailAllowed"] != false {
		t.Errorf("expected loginWithEmailAllowed=false, got %v", body["loginWithEmailAllowed"])
	}
	if body["bruteForceProtected"] != false {
		t.Errorf("expected bruteForceProtected=false, got %v", body["bruteForceProtected"])
	}
}

func TestBuildRealmBodyLoginAndBruteForceUnsetOmitsKeys(t *testing.T) {
	body := buildRealmBody(config.Realm{Realm: "test"}, nil)

	if _, ok := body["loginWithEmailAllowed"]; ok {
		t.Error("loginWithEmailAllowed should not be set when unset")
	}
	if _, ok := body["bruteForceProtected"]; ok {
		t.Error("bruteForceProtected should not be set when unset")
	}
}

func TestEnsureRealmUpdateSendsMergedAttributes(t *testing.T) {
	var mu sync.Mutex
	var updatedBody map[string]any

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"realm":      "test",
				"attributes": map[string]any{"keptByKeycloak": "yes"},
			})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			json.NewDecoder(r.Body).Decode(&updatedBody)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	p := New(newTestClient(t, server.URL), &config.Config{})
	realm := config.Realm{
		Realm:      "test",
		Attributes: map[string]string{"frontendUrl": "https://id.example.com"},
	}

	if err := p.ensureRealm(context.Background(), realm, "update"); err != nil {
		t.Fatalf("ensureRealm: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	attrs, ok := updatedBody["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("expected attributes in update body, got %T", updatedBody["attributes"])
	}
	if attrs["keptByKeycloak"] != "yes" {
		t.Error("existing realm attribute was clobbered by the update")
	}
	if attrs["frontendUrl"] != "https://id.example.com" {
		t.Errorf("configured attribute missing, got %v", attrs["frontendUrl"])
	}
}

func TestBuildRealmBodyPasswordPolicyAndLocalization(t *testing.T) {
	on := true
	realm := config.Realm{
		Realm:                       "test",
		PasswordPolicy:              "hashAlgorithm(argon2)",
		InternationalizationEnabled: &on,
		SupportedLocales:            []string{"de", "fr", "it"},
		DefaultLocale:               "de",
	}

	body := buildRealmBody(realm, nil)

	if body["passwordPolicy"] != "hashAlgorithm(argon2)" {
		t.Errorf("passwordPolicy = %v", body["passwordPolicy"])
	}
	if body["internationalizationEnabled"] != true {
		t.Errorf("internationalizationEnabled = %v", body["internationalizationEnabled"])
	}
	if locales, _ := body["supportedLocales"].([]string); !slices.Equal(locales, []string{"de", "fr", "it"}) {
		t.Errorf("supportedLocales = %v", body["supportedLocales"])
	}
	if body["defaultLocale"] != "de" {
		t.Errorf("defaultLocale = %v", body["defaultLocale"])
	}
}

func TestBuildRealmBodyPasswordPolicyAndLocalizationUnsetOmitsKeys(t *testing.T) {
	body := buildRealmBody(config.Realm{Realm: "test"}, nil)

	for _, key := range []string{"passwordPolicy", "internationalizationEnabled", "supportedLocales", "defaultLocale", "smtpServer"} {
		if _, ok := body[key]; ok {
			t.Errorf("%s should not be set when unset", key)
		}
	}
}

func TestBuildRealmBodyEmptySupportedLocalesClears(t *testing.T) {
	body := buildRealmBody(config.Realm{Realm: "test", SupportedLocales: []string{}}, nil)

	if locales, ok := body["supportedLocales"].([]string); !ok || len(locales) != 0 {
		t.Errorf("expected an empty supportedLocales to be sent, got %v", body["supportedLocales"])
	}
}

func TestRealmChangesReportsOnlyDifferences(t *testing.T) {
	existing := map[string]any{
		"realm":            "portal",
		"enabled":          true,
		"passwordPolicy":   "length(8)",
		"supportedLocales": []any{"de", "it", "fr"}, // Keycloak's order is not the config's
		"attributes":       map[string]any{"a": "1", "b": "2"},
		"smtpServer":       map[string]any{"host": "h", "password": config.SmtpPasswordMask},
	}
	body := map[string]any{
		"realm":            "portal",
		"enabled":          true,
		"passwordPolicy":   "hashAlgorithm(argon2)",
		"supportedLocales": []string{"de", "fr", "it"},
		"defaultLocale":    "de",
		"attributes":       map[string]string{"a": "1", "b": "3"},
		"smtpServer":       map[string]string{"host": "h", "password": "secret"},
	}

	got := realmChanges(body, existing)
	want := []string{"attributes.b", "defaultLocale", "passwordPolicy", "smtpServer.password"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestRealmChangesReportsRemovedSmtpKeys(t *testing.T) {
	existing := map[string]any{
		"realm":      "portal",
		"attributes": map[string]any{"a": "1", "b": "2"},
		"smtpServer": map[string]any{"host": "h", "auth": "true", "password": config.SmtpPasswordMask},
	}
	body := map[string]any{
		"realm":      "portal",
		"attributes": map[string]string{"a": "1"},
		"smtpServer": map[string]string{"host": "h", "auth": "false"},
	}

	got := realmChanges(body, existing)
	want := []string{"smtpServer.auth", "smtpServer.password (removed)"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestEnsureRealmUpdateSendsMergedSmtpServer(t *testing.T) {
	var mu sync.Mutex
	var updatedBody map[string]any

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"realm":      "test-realm",
				"smtpServer": map[string]any{"host": "old", "from": "a@example.com"},
			})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			json.NewDecoder(r.Body).Decode(&updatedBody)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	realm := config.Realm{Realm: "test-realm", SmtpServer: &config.SmtpServer{Host: "new"}}
	p := New(newTestClient(t, server.URL), &config.Config{Realms: []config.Realm{realm}})

	if err := p.ensureRealm(context.Background(), realm, "update"); err != nil {
		t.Fatalf("ensureRealm: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	smtp, _ := updatedBody["smtpServer"].(map[string]any)
	if smtp["host"] != "new" || smtp["from"] != "a@example.com" {
		t.Errorf("expected merged smtpServer, got %v", updatedBody["smtpServer"])
	}
}

func TestEnsureRealmRefusesSmtpChangeThatDropsPasswordBeforeWriting(t *testing.T) {
	var updateCalled atomic.Bool

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"realm":      "test-realm",
				"smtpServer": map[string]any{"host": "old", "password": "**********"},
			})
		},
		"PUT /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			updateCalled.Store(true)
			w.WriteHeader(http.StatusNoContent)
		},
	})
	defer server.Close()

	realm := config.Realm{Realm: "test-realm", SmtpServer: &config.SmtpServer{Host: "new"}}
	p := New(newTestClient(t, server.URL), &config.Config{Realms: []config.Realm{realm}})

	err := p.ensureRealm(context.Background(), realm, "update")
	if err == nil || !strings.Contains(err.Error(), `realm "test-realm": smtpServer`) {
		t.Fatalf("expected the update to be refused, got %v", err)
	}
	if updateCalled.Load() {
		t.Error("the realm must not be written when the update is refused")
	}
}

func TestEnsureRealmCreateSendsSmtpServer(t *testing.T) {
	var mu sync.Mutex
	var createdBody map[string]any

	server := testServer(t, map[string]http.HandlerFunc{
		"GET /admin/realms/{realm}": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		},
		"POST /admin/realms": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			json.NewDecoder(r.Body).Decode(&createdBody)
			w.WriteHeader(http.StatusCreated)
		},
	})
	defer server.Close()

	realm := config.Realm{Realm: "test-realm", SmtpServer: &config.SmtpServer{Host: "h", Password: "p"}}
	p := New(newTestClient(t, server.URL), &config.Config{Realms: []config.Realm{realm}})

	if err := p.ensureRealm(context.Background(), realm, "update"); err != nil {
		t.Fatalf("ensureRealm: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	smtp, _ := createdBody["smtpServer"].(map[string]any)
	if smtp["host"] != "h" || smtp["password"] != "p" {
		t.Errorf("expected smtpServer on create, got %v", createdBody["smtpServer"])
	}
}

func TestCheckDefaultLocaleKept(t *testing.T) {
	existing := map[string]any{"realm": "r", "defaultLocale": "de", "supportedLocales": []any{"de", "fr", "it"}}

	tests := []struct {
		name    string
		realm   config.Realm
		wantErr bool
	}{
		{"locales not declared", config.Realm{Realm: "r"}, false},
		{"current default still supported", config.Realm{Realm: "r", SupportedLocales: []string{"de", "fr"}}, false},
		{"new default declared", config.Realm{Realm: "r", SupportedLocales: []string{"fr"}, DefaultLocale: "fr"}, false},
		{"current default dropped", config.Realm{Realm: "r", SupportedLocales: []string{"fr", "it"}}, true},
		{"locales cleared", config.Realm{Realm: "r", SupportedLocales: []string{}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkDefaultLocaleKept(tt.realm, existing)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), `the current defaultLocale "de"`) {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestCheckDefaultLocaleKeptWithoutCurrentDefault(t *testing.T) {
	realm := config.Realm{Realm: "r", SupportedLocales: []string{"fr"}}

	if err := checkDefaultLocaleKept(realm, map[string]any{"realm": "r"}); err != nil {
		t.Errorf("a realm without a default must not be refused: %v", err)
	}
}

func TestBuildRealmBodyEventSettings(t *testing.T) {
	on := true
	off := false
	expiration := int64(604800)

	realm := config.Realm{
		Realm:                     "test",
		EventsEnabled:             &on,
		EventsExpiration:          &expiration,
		EnabledEventTypes:         []string{"LOGIN", "VERIFY_EMAIL"},
		AdminEventsEnabled:        &on,
		AdminEventsDetailsEnabled: &off,
	}

	body := buildRealmBody(realm, nil)

	if body["eventsEnabled"] != true || body["adminEventsEnabled"] != true || body["adminEventsDetailsEnabled"] != false {
		t.Errorf("event toggles not sent as declared: %v", body)
	}
	if body["eventsExpiration"] != int64(604800) {
		t.Errorf("eventsExpiration: got %v", body["eventsExpiration"])
	}
	if got, _ := body["enabledEventTypes"].([]string); !slices.Equal(got, []string{"LOGIN", "VERIFY_EMAIL"}) {
		t.Errorf("enabledEventTypes: got %v", body["enabledEventTypes"])
	}
}

// Keycloak changes an event setting only when the body carries it, so leaving
// one out of the config must leave it out of the body.
func TestBuildRealmBodyOmitsUndeclaredEventSettings(t *testing.T) {
	body := buildRealmBody(config.Realm{Realm: "test"}, nil)

	for _, key := range []string{"eventsEnabled", "eventsExpiration", "enabledEventTypes", "adminEventsEnabled", "adminEventsDetailsEnabled"} {
		if _, ok := body[key]; ok {
			t.Errorf("%s sent although not declared", key)
		}
	}
}

func TestBuildRealmBodySendsAnEmptyEventTypeList(t *testing.T) {
	body := buildRealmBody(config.Realm{Realm: "test", EnabledEventTypes: []string{}}, nil)

	got, ok := body["enabledEventTypes"].([]string)
	if !ok || len(got) != 0 {
		t.Errorf("an empty enabledEventTypes must be sent to reset the list, got %v", body["enabledEventTypes"])
	}
}

func TestRealmChangesComparesEventTypesAsASet(t *testing.T) {
	existing := map[string]any{
		"realm":             "portal",
		"eventsEnabled":     true,
		"eventsExpiration":  float64(604800), // JSON numbers decode as float64
		"enabledEventTypes": []any{"VERIFY_EMAIL", "LOGIN"},
	}
	unchanged := map[string]any{
		"realm":             "portal",
		"eventsEnabled":     true,
		"eventsExpiration":  int64(604800),
		"enabledEventTypes": []string{"LOGIN", "VERIFY_EMAIL"},
	}

	if got := realmChanges(unchanged, existing); len(got) != 0 {
		t.Errorf("unchanged event settings reported as changes: %v", got)
	}

	changed := map[string]any{
		"realm":              "portal",
		"enabledEventTypes":  []string{"LOGIN"},
		"adminEventsEnabled": true,
	}

	got := realmChanges(changed, existing)
	want := []string{"adminEventsEnabled", "enabledEventTypes"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
