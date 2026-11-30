package config

import (
	"slices"
	"strings"
	"testing"
)

func TestRealmPasswordPolicySmtpAndLocalizationParsing(t *testing.T) {
	t.Setenv("SMTP_USER", "AKIAEXAMPLE")
	t.Setenv("SMTP_PASSWORD", "s3cret")
	t.Setenv("SMTP_PORT", "587")

	yaml := `
realms:
  - realm: "portal"
    passwordPolicy: "hashAlgorithm(argon2)"
    smtpServer:
      host: "email-smtp.eu-central-1.amazonaws.com"
      port: ${SMTP_PORT}
      from: "iam@p4e.app"
      fromDisplayName: "IAM"
      replyTo: "no-reply@p4e.app"
      envelopeFrom: "bounce@p4e.app"
      starttls: true
      ssl: false
      auth: true
      user: "${SMTP_USER}"
      password: "${SMTP_PASSWORD}"
    internationalizationEnabled: true
    supportedLocales: ["de", "fr", "it"]
    defaultLocale: "de"
`
	cfg, err := Load(writeTempConfig(t, yaml))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	r := cfg.Realms[0]
	if r.PasswordPolicy != "hashAlgorithm(argon2)" {
		t.Errorf("passwordPolicy = %q", r.PasswordPolicy)
	}

	s := r.SmtpServer
	if s == nil {
		t.Fatal("smtpServer not parsed")
	}
	if s.Host != "email-smtp.eu-central-1.amazonaws.com" || s.Port != "587" || s.From != "iam@p4e.app" ||
		s.FromDisplayName != "IAM" || s.ReplyTo != "no-reply@p4e.app" || s.EnvelopeFrom != "bounce@p4e.app" {
		t.Errorf("unexpected smtpServer strings: %+v", s)
	}
	if s.Starttls == nil || !*s.Starttls || s.Ssl == nil || *s.Ssl || s.Auth == nil || !*s.Auth {
		t.Errorf("unexpected smtpServer flags: starttls=%v ssl=%v auth=%v", s.Starttls, s.Ssl, s.Auth)
	}
	if s.User != "AKIAEXAMPLE" || s.Password != "s3cret" {
		t.Errorf("credentials not expanded: user=%q password=%q", s.User, s.Password)
	}

	if r.InternationalizationEnabled == nil || !*r.InternationalizationEnabled {
		t.Errorf("internationalizationEnabled = %v", r.InternationalizationEnabled)
	}
	if !slices.Equal(r.SupportedLocales, []string{"de", "fr", "it"}) || r.DefaultLocale != "de" {
		t.Errorf("locales = %v default %q", r.SupportedLocales, r.DefaultLocale)
	}
}

func TestRealmSmtpPortAcceptsYAMLInteger(t *testing.T) {
	yaml := `
realms:
  - realm: "portal"
    smtpServer:
      port: 587
`
	cfg, err := Load(writeTempConfig(t, yaml))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got := cfg.Realms[0].SmtpServer.Port; got != "587" {
		t.Errorf("port = %q, want \"587\"", got)
	}
}

func TestRealmMailAndLocaleSettingsUnsetStayNil(t *testing.T) {
	cfg, err := Load(writeTempConfig(t, "realms:\n  - realm: \"portal\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	r := cfg.Realms[0]
	if r.SmtpServer != nil || r.InternationalizationEnabled != nil || r.SupportedLocales != nil {
		t.Errorf("undeclared settings must stay nil so the update omits them: %+v", r)
	}
}

func TestRealmMailAndLocaleValidation(t *testing.T) {
	tests := []struct {
		name    string
		realm   string
		wantErr string
	}{
		{
			name:    "port not a number",
			realm:   "smtpServer:\n      port: \"smtp\"",
			wantErr: `realms[0].smtpServer.port: "smtp" is not a TCP port number`,
		},
		{
			name:    "port out of range",
			realm:   "smtpServer:\n      port: 70000",
			wantErr: "realms[0].smtpServer.port",
		},
		{
			name:    "password is the mask",
			realm:   "smtpServer:\n      password: \"**********\"",
			wantErr: "realms[0].smtpServer.password: \"**********\" is the mask",
		},
		{
			name:    "default locale outside supported",
			realm:   "supportedLocales: [\"de\", \"fr\"]\n    defaultLocale: \"it\"",
			wantErr: `realms[0].defaultLocale: "it" is not in supportedLocales [de fr]`,
		},
		{
			name:    "default locale without supported locales",
			realm:   "defaultLocale: \"de\"",
			wantErr: `realms[0].defaultLocale: "de" is not in supportedLocales`,
		},
		{
			name:    "duplicate locale",
			realm:   "supportedLocales: [\"de\", \"de\"]",
			wantErr: `realms[0].supportedLocales[1]: duplicate locale "de"`,
		},
		{
			name:    "empty locale",
			realm:   "supportedLocales: [\"\"]",
			wantErr: "realms[0].supportedLocales[0]: is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			yaml := "realms:\n  - realm: \"portal\"\n    " + tt.realm + "\n"

			_, err := Load(writeTempConfig(t, yaml))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestInitialRequiredActionsParsing(t *testing.T) {
	yaml := `
realms:
  - realm: "portal"
    users:
      - username: "admin"
        initialRequiredActions: ["CONFIGURE_TOTP"]
      - username: "other"
`
	cfg, err := Load(writeTempConfig(t, yaml))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	users := cfg.Realms[0].Users
	if !slices.Equal(users[0].InitialRequiredActions, []string{"CONFIGURE_TOTP"}) {
		t.Errorf("initialRequiredActions = %v", users[0].InitialRequiredActions)
	}
	if users[0].RequiredActions != nil {
		t.Error("initialRequiredActions must not populate requiredActions")
	}
	if users[1].InitialRequiredActions != nil {
		t.Error("an undeclared initialRequiredActions must stay nil")
	}
}

func TestInitialRequiredActionsValidation(t *testing.T) {
	tests := []struct {
		name    string
		user    string
		wantErr string
	}{
		{
			name:    "exclusive with requiredActions",
			user:    "requiredActions: []\n        initialRequiredActions: [\"CONFIGURE_TOTP\"]",
			wantErr: "realms[0].users[0]: requiredActions and initialRequiredActions are mutually exclusive",
		},
		{
			name:    "duplicate",
			user:    "initialRequiredActions: [\"CONFIGURE_TOTP\", \"CONFIGURE_TOTP\"]",
			wantErr: `realms[0].users[0].initialRequiredActions[1]: duplicate required action "CONFIGURE_TOTP"`,
		},
		{
			name:    "empty",
			user:    "initialRequiredActions: [\"\"]",
			wantErr: "realms[0].users[0].initialRequiredActions[0]: is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			yaml := "realms:\n  - realm: \"portal\"\n    users:\n      - username: \"admin\"\n        " + tt.user + "\n"

			_, err := Load(writeTempConfig(t, yaml))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}
