//go:build integration

package provisioner_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"keycloak-provisioner/internal/client"
	"keycloak-provisioner/internal/config"
	"keycloak-provisioner/internal/provisioner"
)

// provisionYAML loads a config and runs it against kc.
func provisionYAML(t *testing.T, kc provisioner.KeycloakAPI, yaml string) error {
	t.Helper()

	cfg, err := config.Load(writeTestConfig(t, yaml))
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}

	return provisioner.New(kc, cfg).Run(context.Background())
}

func getRealm(t *testing.T, kc *client.Client, name string) map[string]any {
	t.Helper()

	realm, err := kc.GetRealm(context.Background(), name)
	if err != nil {
		t.Fatalf("getting realm %q: %v", name, err)
	}
	if realm == nil {
		t.Fatalf("realm %q not found", name)
	}

	return realm
}

func smtpOf(realm map[string]any) map[string]any {
	smtp, _ := realm["smtpServer"].(map[string]any)
	return smtp
}

func stringList(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, _ := item.(string)
		out = append(out, s)
	}
	slices.Sort(out)

	return out
}

func TestIntegrationRealmPasswordPolicySmtpAndLocalization(t *testing.T) {
	t.Setenv("DRC63_SMTP_USER", "AKIAEXAMPLE")
	t.Setenv("DRC63_SMTP_PASSWORD", "first-secret")

	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		create := `
realms:
  - realm: "mail-locale-realm"
    enabled: true
    passwordPolicy: "hashAlgorithm(argon2)"
    smtpServer:
      host: "email-smtp.eu-central-1.amazonaws.com"
      port: 587
      from: "iam@example.com"
      fromDisplayName: "IAM"
      replyTo: "no-reply@example.com"
      envelopeFrom: "bounce@example.com"
      starttls: true
      ssl: false
      auth: true
      user: "${DRC63_SMTP_USER}"
      password: "${DRC63_SMTP_PASSWORD}"
    internationalizationEnabled: true
    supportedLocales: ["de", "fr", "it"]
    defaultLocale: "de"
`
		if err := provisionYAML(t, kc, create); err != nil {
			t.Fatalf("create run: %v", err)
		}

		realm := getRealm(t, kc, "mail-locale-realm")
		if realm["passwordPolicy"] != "hashAlgorithm(argon2)" {
			t.Errorf("passwordPolicy = %v", realm["passwordPolicy"])
		}
		if realm["internationalizationEnabled"] != true {
			t.Errorf("internationalizationEnabled = %v", realm["internationalizationEnabled"])
		}
		if got := stringList(realm["supportedLocales"]); !slices.Equal(got, []string{"de", "fr", "it"}) {
			t.Errorf("supportedLocales = %v", got)
		}
		if realm["defaultLocale"] != "de" {
			t.Errorf("defaultLocale = %v", realm["defaultLocale"])
		}

		want := map[string]any{
			"host": "email-smtp.eu-central-1.amazonaws.com", "port": "587", "from": "iam@example.com",
			"fromDisplayName": "IAM", "replyTo": "no-reply@example.com", "envelopeFrom": "bounce@example.com",
			"starttls": "true", "ssl": "false", "auth": "true", "user": "AKIAEXAMPLE",
			"password": config.SmtpPasswordMask,
		}
		smtp := smtpOf(realm)
		for k, v := range want {
			if smtp[k] != v {
				t.Errorf("smtpServer.%s = %v, want %v", k, smtp[k], v)
			}
		}

		update := `
realms:
  - realm: "mail-locale-realm"
    passwordPolicy: "length(12) and hashAlgorithm(argon2)"
    smtpServer:
      host: "smtp.example.com"
      password: "${DRC63_SMTP_PASSWORD}"
    internationalizationEnabled: false
    supportedLocales: ["fr", "it"]
    defaultLocale: "fr"
`
		if err := provisionYAML(t, kc, update); err != nil {
			t.Fatalf("update run: %v", err)
		}

		realm = getRealm(t, kc, "mail-locale-realm")
		if realm["passwordPolicy"] != "length(12) and hashAlgorithm(argon2)" {
			t.Errorf("passwordPolicy after update = %v", realm["passwordPolicy"])
		}
		if realm["internationalizationEnabled"] != false {
			t.Errorf("internationalizationEnabled after update = %v", realm["internationalizationEnabled"])
		}
		if got := stringList(realm["supportedLocales"]); !slices.Equal(got, []string{"fr", "it"}) {
			t.Errorf("supportedLocales after update = %v", got)
		}
		if realm["defaultLocale"] != "fr" {
			t.Errorf("defaultLocale after update = %v", realm["defaultLocale"])
		}

		smtp = smtpOf(realm)
		if smtp["host"] != "smtp.example.com" {
			t.Errorf("smtpServer.host after update = %v", smtp["host"])
		}
		// Merged, not replaced: fields the update omitted keep their values.
		if smtp["from"] != "iam@example.com" || smtp["user"] != "AKIAEXAMPLE" || smtp["starttls"] != "true" {
			t.Errorf("omitted smtpServer fields were not kept: %v", smtp)
		}
		if smtp["password"] != config.SmtpPasswordMask {
			t.Errorf("smtpServer.password after update = %v, want it stored", smtp["password"])
		}
	})
}

// TestIntegrationSmtpPasswordSurvivesWhenOmitted covers the case the ticket
// is about: a password set once (or in the console) and left out of the
// config afterwards.
func TestIntegrationSmtpPasswordSurvivesWhenOmitted(t *testing.T) {
	t.Setenv("DRC63_SMTP_PASSWORD", "console-secret")

	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		withPassword := `
realms:
  - realm: "smtp-keep-realm"
    smtpServer:
      host: "smtp.example.com"
      port: "587"
      from: "iam@example.com"
      auth: true
      user: "mailer"
      password: "${DRC63_SMTP_PASSWORD}"
`
		if err := provisionYAML(t, kc, withPassword); err != nil {
			t.Fatalf("first run: %v", err)
		}

		withoutPassword := `
realms:
  - realm: "smtp-keep-realm"
    displayName: "Second run"
    smtpServer:
      host: "smtp.example.com"
      port: "587"
      from: "iam@example.com"
      auth: true
      user: "mailer"
`
		if err := provisionYAML(t, kc, withoutPassword); err != nil {
			t.Fatalf("run without password: %v", err)
		}

		realm := getRealm(t, kc, "smtp-keep-realm")
		if realm["displayName"] != "Second run" {
			t.Errorf("the rest of the realm was not updated: displayName = %v", realm["displayName"])
		}
		if smtpOf(realm)["password"] != config.SmtpPasswordMask {
			t.Fatalf("stored SMTP password was lost: %v", smtpOf(realm))
		}

		// Changing a field while omitting the password would make Keycloak
		// 26.8 drop it, so the run is refused before anything is written.
		changedHost := `
realms:
  - realm: "smtp-keep-realm"
    displayName: "Third run"
    smtpServer:
      host: "smtp2.example.com"
`
		err := provisionYAML(t, kc, changedHost)
		if err == nil || !strings.Contains(err.Error(), "discard the stored SMTP password") {
			t.Fatalf("expected the run to be refused, got %v", err)
		}

		realm = getRealm(t, kc, "smtp-keep-realm")
		if realm["displayName"] != "Second run" {
			t.Errorf("a refused update must not write the realm: displayName = %v", realm["displayName"])
		}
		if smtp := smtpOf(realm); smtp["host"] != "smtp.example.com" || smtp["password"] != config.SmtpPasswordMask {
			t.Errorf("a refused update must leave smtpServer alone: %v", smtp)
		}
	})
}

func TestIntegrationInitialRequiredActionsOnlyOnCreate(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		ctx := context.Background()

		configYAML := `
realms:
  - realm: "initial-actions-realm"
    users:
      - username: "admin1"
        email: "admin1@example.com"
        initialRequiredActions: ["CONFIGURE_TOTP"]
      - username: "admin2"
        id: "5d2a3c1e-7a1b-4c8e-9f00-0000000063a2"
        initialRequiredActions: ["CONFIGURE_TOTP", "UPDATE_PASSWORD"]
`
		if err := provisionYAML(t, kc, configYAML); err != nil {
			t.Fatalf("first run: %v", err)
		}

		user := func(username string) map[string]any {
			t.Helper()

			users, err := kc.GetUsers(ctx, "initial-actions-realm", username)
			if err != nil || len(users) != 1 {
				t.Fatalf("getting user %q: %v (%d found)", username, err, len(users))
			}

			return users[0]
		}

		if got := stringList(user("admin1")["requiredActions"]); !slices.Equal(got, []string{"CONFIGURE_TOTP"}) {
			t.Errorf("admin1 requiredActions on create = %v", got)
		}
		// Fixed ids are created through partial import, which must carry them too.
		if got := stringList(user("admin2")["requiredActions"]); !slices.Equal(got, []string{"CONFIGURE_TOTP", "UPDATE_PASSWORD"}) {
			t.Errorf("admin2 requiredActions on create = %v", got)
		}

		// The user enrols TOTP; Keycloak clears the action.
		admin1 := user("admin1")
		admin1["requiredActions"] = []string{}
		if err := kc.UpdateUser(ctx, "initial-actions-realm", admin1["id"].(string), admin1); err != nil {
			t.Fatalf("clearing required actions: %v", err)
		}

		if err := provisionYAML(t, kc, configYAML); err != nil {
			t.Fatalf("second run: %v", err)
		}

		if got := stringList(user("admin1")["requiredActions"]); len(got) != 0 {
			t.Errorf("second run set required actions again: %v", got)
		}
	})
}

// changesHandler records the changes attribute of "Updating realm" lines.
type changesHandler struct {
	mu      sync.Mutex
	changes [][]string
	dryRun  []string
}

func (h *changesHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *changesHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if strings.HasPrefix(r.Message, "DRY-RUN: ") {
		h.dryRun = append(h.dryRun, r.Message)
	}

	if r.Message != "Updating realm" {
		return nil
	}

	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "changes" {
			if c, ok := a.Value.Any().([]string); ok {
				h.changes = append(h.changes, c)
			}
		}

		return true
	})

	return nil
}

func (h *changesHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *changesHandler) WithGroup(string) slog.Handler      { return h }

func TestIntegrationDryRunReportsRealmChanges(t *testing.T) {
	t.Setenv("DRC63_SMTP_PASSWORD", "dry-secret")

	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		initial := `
realms:
  - realm: "dryrun-changes-realm"
    passwordPolicy: "length(8)"
    supportedLocales: ["de", "fr"]
    smtpServer:
      host: "smtp.example.com"
      from: "iam@example.com"
`
		if err := provisionYAML(t, kc, initial); err != nil {
			t.Fatalf("first run: %v", err)
		}

		changed := `
realms:
  - realm: "dryrun-changes-realm"
    passwordPolicy: "hashAlgorithm(argon2)"
    internationalizationEnabled: true
    supportedLocales: ["fr", "de"]
    defaultLocale: "de"
    smtpServer:
      host: "smtp.example.com"
      replyTo: "no-reply@example.com"
      password: "${DRC63_SMTP_PASSWORD}"
`
		handler := &changesHandler{}
		previous := slog.Default()
		slog.SetDefault(slog.New(handler))
		err := provisionYAML(t, provisioner.NewDryRunAdapter(kc), changed)
		slog.SetDefault(previous)

		if err != nil {
			t.Fatalf("dry run: %v", err)
		}

		handler.mu.Lock()
		defer handler.mu.Unlock()

		if len(handler.changes) != 1 {
			t.Fatalf("expected one realm update, got %v", handler.changes)
		}
		// supportedLocales is the same set in another order: not a change.
		want := []string{
			"defaultLocale", "internationalizationEnabled", "passwordPolicy",
			"smtpServer.password", "smtpServer.replyTo",
		}
		if !slices.Equal(handler.changes[0], want) {
			t.Errorf("changes = %v, want %v", handler.changes[0], want)
		}
		if !slices.Contains(handler.dryRun, "DRY-RUN: would update realm") {
			t.Errorf("no dry-run update line: %v", handler.dryRun)
		}

		realm := getRealm(t, kc, "dryrun-changes-realm")
		if realm["passwordPolicy"] != "length(8)" {
			t.Errorf("dry run changed the realm: passwordPolicy = %v", realm["passwordPolicy"])
		}
		if _, held := smtpOf(realm)["password"]; held {
			t.Errorf("dry run set the SMTP password: %v", smtpOf(realm))
		}
	})
}

// TestIntegrationSmtpTokenSecretIsGuarded: OAuth2 token auth stores a client
// secret that Keycloak masks and, on 26.8, drops like the password. The
// config cannot supply it, so a change is refused and the secret survives.
func TestIntegrationSmtpTokenSecretIsGuarded(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		ctx := context.Background()

		if err := provisionYAML(t, kc, "realms:\n  - realm: \"smtp-token-realm\"\n"); err != nil {
			t.Fatalf("creating realm: %v", err)
		}

		// Token auth is set in the console, outside the config.
		if err := kc.UpdateRealm(ctx, "smtp-token-realm", map[string]any{
			"realm": "smtp-token-realm",
			"smtpServer": map[string]any{
				"host": "smtp.example.com", "from": "iam@example.com", "auth": "true", "user": "mailer",
				"authType": "token", "authTokenUrl": "https://idp.example.com/token",
				"authTokenScope": "smtp", "authTokenClientId": "mailer", "authTokenClientSecret": "token-secret",
			},
		}); err != nil {
			t.Fatalf("setting token auth: %v", err)
		}

		if smtpOf(getRealm(t, kc, "smtp-token-realm"))["authTokenClientSecret"] != config.SmtpPasswordMask {
			t.Skip("this Keycloak does not store a masked authTokenClientSecret")
		}

		err := provisionYAML(t, kc, `
realms:
  - realm: "smtp-token-realm"
    smtpServer:
      host: "smtp2.example.com"
`)
		if err == nil || !strings.Contains(err.Error(), "discard the stored SMTP authTokenClientSecret") {
			t.Fatalf("expected the run to be refused, got %v", err)
		}

		if smtp := smtpOf(getRealm(t, kc, "smtp-token-realm")); smtp["host"] != "smtp.example.com" ||
			smtp["authTokenClientSecret"] != config.SmtpPasswordMask {
			t.Errorf("a refused update must leave smtpServer alone: %v", smtp)
		}
	})
}

func TestIntegrationSmtpAuthCanBeTurnedOff(t *testing.T) {
	t.Setenv("DRC63_SMTP_PASSWORD", "relay-secret")

	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		if err := provisionYAML(t, kc, `
realms:
  - realm: "smtp-auth-off-realm"
    smtpServer:
      host: "smtp.example.com"
      from: "iam@example.com"
      auth: true
      user: "mailer"
      password: "${DRC63_SMTP_PASSWORD}"
`); err != nil {
			t.Fatalf("first run: %v", err)
		}

		if err := provisionYAML(t, kc, `
realms:
  - realm: "smtp-auth-off-realm"
    smtpServer:
      host: "relay.internal"
      auth: false
`); err != nil {
			t.Fatalf("turning auth off: %v", err)
		}

		smtp := smtpOf(getRealm(t, kc, "smtp-auth-off-realm"))
		if smtp["host"] != "relay.internal" || smtp["auth"] != "false" {
			t.Errorf("smtpServer not updated: %v", smtp)
		}
		if _, held := smtp["password"]; held {
			t.Errorf("the password should be gone once auth is off: %v", smtp)
		}
	})
}

func TestIntegrationNarrowingLocalesKeepsADefault(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		if err := provisionYAML(t, kc, `
realms:
  - realm: "locale-narrow-realm"
    internationalizationEnabled: true
    supportedLocales: ["de", "fr", "it"]
    defaultLocale: "de"
`); err != nil {
			t.Fatalf("first run: %v", err)
		}

		err := provisionYAML(t, kc, `
realms:
  - realm: "locale-narrow-realm"
    displayName: "Narrowed"
    supportedLocales: ["fr", "it"]
`)
		if err == nil || !strings.Contains(err.Error(), `the current defaultLocale "de"`) {
			t.Fatalf("expected the run to be refused, got %v", err)
		}

		realm := getRealm(t, kc, "locale-narrow-realm")
		if realm["displayName"] == "Narrowed" || realm["defaultLocale"] != "de" {
			t.Errorf("a refused update must not write the realm: %v / %v", realm["displayName"], realm["defaultLocale"])
		}
		if got := stringList(realm["supportedLocales"]); !slices.Equal(got, []string{"de", "fr", "it"}) {
			t.Errorf("supportedLocales changed: %v", got)
		}

		if err := provisionYAML(t, kc, `
realms:
  - realm: "locale-narrow-realm"
    supportedLocales: []
`); err != nil {
			t.Fatalf("clearing the locales: %v", err)
		}
		if got := stringList(getRealm(t, kc, "locale-narrow-realm")["supportedLocales"]); len(got) != 0 {
			t.Errorf("supportedLocales not cleared: %v", got)
		}
	})
}
