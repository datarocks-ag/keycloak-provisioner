package provisioner

import (
	"maps"
	"strings"
	"testing"

	"keycloak-provisioner/internal/config"
)

func smtpRealm(fields map[string]any) map[string]any {
	return map[string]any{"realm": "portal", "smtpServer": fields}
}

func TestBuildSmtpServerRendersEveryField(t *testing.T) {
	on, off := true, false
	cfg := &config.SmtpServer{
		Host: "smtp.example.com", Port: "587", From: "iam@example.com", FromDisplayName: "IAM",
		ReplyTo: "no-reply@example.com", EnvelopeFrom: "bounce@example.com",
		Starttls: &on, Ssl: &off, Auth: &on, User: "u", Password: "p",
	}

	got := buildSmtpServer(cfg, nil)
	want := map[string]string{
		"host": "smtp.example.com", "port": "587", "from": "iam@example.com", "fromDisplayName": "IAM",
		"replyTo": "no-reply@example.com", "envelopeFrom": "bounce@example.com",
		"starttls": "true", "ssl": "false", "auth": "true", "user": "u", "password": "p",
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestPlanSmtpServerUndeclaredLeavesRealmAlone(t *testing.T) {
	got, err := planSmtpServer(nil, smtpRealm(map[string]any{"host": "h"}))
	if err != nil || got != nil {
		t.Errorf("got %v, %v; want nil, nil", got, err)
	}
}

func TestPlanSmtpServerMergesOverServer(t *testing.T) {
	existing := smtpRealm(map[string]any{"host": "old", "from": "a@example.com", "allowutf8": "true"})

	got, err := planSmtpServer(&config.SmtpServer{Host: "new"}, existing)
	if err != nil {
		t.Fatalf("planSmtpServer: %v", err)
	}

	want := map[string]string{"host": "new", "from": "a@example.com", "allowutf8": "true"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Omitting the map entirely is what keeps a stored password on every
// Keycloak version, so an unchanged config must send nothing.
func TestPlanSmtpServerUnchangedWithoutPasswordSendsNothing(t *testing.T) {
	existing := smtpRealm(map[string]any{"host": "h", "user": "u", "password": config.SmtpPasswordMask})

	got, err := planSmtpServer(&config.SmtpServer{Host: "h", User: "u"}, existing)
	if err != nil {
		t.Fatalf("planSmtpServer: %v", err)
	}
	if got != nil {
		t.Errorf("expected no smtpServer in the update, got %v", got)
	}
}

func TestPlanSmtpServerRefusesChangeThatWouldDropStoredPassword(t *testing.T) {
	existing := smtpRealm(map[string]any{"host": "h", "from": "a@example.com", "password": config.SmtpPasswordMask})

	_, err := planSmtpServer(&config.SmtpServer{Host: "h2", From: "b@example.com"}, existing)
	if err == nil {
		t.Fatal("expected the update to be refused")
	}
	for _, want := range []string{"[from host]", "discard the stored SMTP password", "smtpServer.password"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestPlanSmtpServerChangeWithoutStoredPasswordIsSent(t *testing.T) {
	existing := smtpRealm(map[string]any{"host": "h"})

	got, err := planSmtpServer(&config.SmtpServer{Host: "h2"}, existing)
	if err != nil {
		t.Fatalf("planSmtpServer: %v", err)
	}
	if got["host"] != "h2" {
		t.Errorf("got %v", got)
	}
}

func TestPlanSmtpServerDeclaredPasswordReplacesMask(t *testing.T) {
	existing := smtpRealm(map[string]any{"host": "h", "password": config.SmtpPasswordMask})

	got, err := planSmtpServer(&config.SmtpServer{Host: "h2", Password: "new"}, existing)
	if err != nil {
		t.Fatalf("planSmtpServer: %v", err)
	}
	if got["password"] != "new" || got["host"] != "h2" {
		t.Errorf("got %v", got)
	}
}

// Keycloak masks the token-auth client secret like the password and, on
// 26.8.2, drops it the same way when another field changes.
func TestPlanSmtpServerRefusesChangeThatWouldDropTokenSecret(t *testing.T) {
	existing := smtpRealm(map[string]any{
		"host": "h", "auth": "true", "authType": "token", "authTokenClientSecret": config.SmtpPasswordMask,
	})

	_, err := planSmtpServer(&config.SmtpServer{Host: "h2"}, existing)
	if err == nil {
		t.Fatal("expected the update to be refused")
	}
	for _, want := range []string{"discard the stored SMTP authTokenClientSecret", "admin console"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// A declared password does not cover a token secret the server also holds.
func TestPlanSmtpServerDeclaredPasswordDoesNotCoverTokenSecret(t *testing.T) {
	existing := smtpRealm(map[string]any{"host": "h", "authTokenClientSecret": config.SmtpPasswordMask})

	if _, err := planSmtpServer(&config.SmtpServer{Host: "h2", Password: "p"}, existing); err == nil {
		t.Fatal("expected the update to be refused")
	}
}

func TestPlanSmtpServerTurningAuthOffDropsStoredSecrets(t *testing.T) {
	on := false
	existing := smtpRealm(map[string]any{
		"host": "h", "auth": "true", "user": "u", "password": config.SmtpPasswordMask,
		"authTokenClientSecret": config.SmtpPasswordMask,
	})

	got, err := planSmtpServer(&config.SmtpServer{Host: "relay", Auth: &on}, existing)
	if err != nil {
		t.Fatalf("planSmtpServer: %v", err)
	}

	want := map[string]string{"host": "relay", "auth": "false", "user": "u"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
